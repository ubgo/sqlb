package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
)

// Up applies a versioned directory: the files the ledger does not record as
// complete, in version order, each operation as Auto applies a change, in a
// transaction of its own with its ledger row (a statement Postgres refuses in
// a transaction, and on MySQL every DDL statement, alone with its row right
// after), under the migration lock. Each operation's transaction also writes
// the file's row (RowFile), counting the operations done, so a run stopped
// in the middle of a file resumes after the last one it counts. What runs is
// the SQL the file stores, never a fresh render. An operation the ledger
// records already, because Auto finished what a failed file left, is counted
// and not run again (alreadyDone).

// UpOptions is what Up may do beyond applying pending files in order.
type UpOptions struct {
	// AllowOutOfOrder applies a pending file older than the newest the
	// database records, which Up otherwise refuses with ErrOutOfOrder.
	AllowOutOfOrder bool
	// Baseline, a file version, records every file up to and including it
	// as applied, every operation's row written and none of its SQL run, on
	// a database that records no file: one made by hand or by another tool,
	// whose tables are already what those files make. The files after it
	// are applied as usual.
	Baseline string
}

// UpResult is what Up did.
type UpResult struct {
	// Applied is every file applied, by its name on disk without .go, in
	// order; a file resumed is listed once.
	Applied []string
	// Recorded is every file recorded without running: up to
	// UpOptions.Baseline, or a baseline file on a database Auto brought to
	// its states.
	Recorded []string
	// Pending is, under Config.DryRun, every file Up would apply; empty
	// otherwise.
	Pending []string
	// Changes is every operation applied, as Auto's Result.Applied lists
	// changes; a state row is not listed.
	Changes Changes
}

// fileProgress is a file an operation belongs to, and how many of its
// operations are done once that one is.
type fileProgress struct {
	version, base, hash string
	done, total         int
	// recorded is true for a file recorded without running, which its row
	// says, so a run stopped in the middle of recording it goes on
	// recording rather than running the rest.
	recorded bool
	// noted is true for an operation the ledger already records, which runs
	// nothing and writes no row but the file's (alreadyDone), at since, where
	// the last file row is: what Auto wrote after it is still newer than it for
	// the operations that follow.
	noted bool
	since int64
}

// recordedSuffix ends the detail of a file row recorded without running.
const recordedSuffix = ", recorded without running"

// detail is a file row's detail.
func (p fileProgress) detail() string {
	d := fmt.Sprintf("file %s: %d of %d operations", quote(p.base), p.done, p.total)
	if p.recorded {
		d += recordedSuffix
	}
	return d
}

// recordFile writes the file row of p at seq: inserted with the file's first
// operation, updated with each later one.
func (r runner) recordFile(ctx context.Context, q execQuerier, p fileProgress, seq int64) error {
	c := change{owner: appOwner, kind: RowFile, replaces: p.done > 1}
	name := fileRowName(p.version)
	if c.replaces {
		return r.rerecord(ctx, q, c, name, p.hash, p.detail(), seq)
	}
	d := r.ledger.dialect
	cols := []string{colOwner, colName, colChecksum, colAppliedAt, colSeq, colKind, colDetail, colAppliedBy}
	quoted := make([]string, len(cols))
	marks := make([]string, len(cols))
	for i, col := range cols {
		quoted[i] = d.QuoteIdent(col)
		marks[i] = d.Placeholder(i + 1)
	}
	_, err := q.ExecContext(ctx,
		"INSERT INTO "+r.ledger.relation().Qualified(d)+" ("+strings.Join(quoted, ", ")+") VALUES ("+strings.Join(marks, ", ")+")",
		appOwner, name, p.hash, r.ledger.now().UTC().Format(appliedAtLayout), seq, string(RowFile), p.detail(), nullable(r.appliedBy))
	if err != nil {
		return fmt.Errorf("recording %s in the ledger: %w", name, err)
	}
	return nil
}

// fileRowName is a file's ledger row name.
func fileRowName(version string) string { return "file/" + version }

// recordedFile is a file row read back.
type recordedFile struct {
	version, hash string
	done, total   int
	recorded      bool
}

// errBadFileRow is a file row whose detail is not the form Up writes.
var errBadFileRow = errors.New("migrate: a file row in the ledger is not in the form Up writes")

// recordedFiles is every file row of rows, by version.
func recordedFiles(rows []AppliedMigration) (map[string]recordedFile, error) {
	out := map[string]recordedFile{}
	for _, r := range rows {
		if r.Owner != appOwner || r.Kind != RowFile {
			continue
		}
		version, ok := strings.CutPrefix(r.Name, "file/")
		_, counts, found := strings.Cut(r.Detail, ": ")
		var rf recordedFile
		if n, err := fmt.Sscanf(counts, "%d of %d operations", &rf.done, &rf.total); !ok || !found || err != nil || n != 2 {
			return nil, fmt.Errorf("%w: %s: %q", errBadFileRow, r.Name, r.Detail)
		}
		rf.version, rf.hash, rf.recorded = version, r.Checksum, strings.HasSuffix(r.Detail, recordedSuffix)
		out[version] = rf
	}
	return out, nil
}

// Up applies dir to the database: see the top of this file. With
// contributions given it also looks up each Go step's function in them and,
// once every file is applied, plans them against the database as Auto would
// and fails with ErrPending when that plan is not empty: the files do not
// hold every change the definitions need (run Diff), or a hand-written
// migration made other tables than its owner declares (V4). Without
// contributions a file holding a Go step fails at that step.
//
// It returns ErrChecksumMismatch for a recorded file whose hash differs from
// the compiled one, ErrNewerDatabase for a recorded file the directory does
// not have, ErrOutOfOrder, ErrNotClean, ErrBadDirectory, ErrLocked, and a
// failed operation's error naming its file, owner and object; every
// operation before it is applied and recorded. Before the first operation it
// asks the data checks of every pending one that reads nothing an earlier one
// makes or writes, and a check that refuses ends it with nothing applied. Under Config.DryRun it reads
// and lists the pending files in UpResult.Pending, and writes nothing.
func Up(ctx context.Context, db *sql.DB, cfg Config, dir Directory, opt UpOptions, cs ...Contribution) (UpResult, error) {
	if len(cfg.Legacy) > 0 {
		return UpResult{}, errVersionedLegacy
	}
	if err := dir.valid(cfg.Dialect); err != nil {
		return UpResult{}, err
	}
	if opt.Baseline != "" && !dir.has(opt.Baseline) {
		return UpResult{}, invalid(fmt.Sprintf("migrate: UpOptions.Baseline %q is the version of no file of the directory", opt.Baseline))
	}
	s, err := open(ctx, db, cfg, cs)
	if err != nil {
		return UpResult{}, err
	}
	var res UpResult
	if cfg.DryRun {
		err = s.snapshot(ctx, func(q execQuerier) error {
			rows, err := s.ledger.applied(ctx, q)
			if err != nil {
				return err
			}
			next, err := s.pendingFiles(ctx, q, dir, opt, rows)
			for _, f := range next {
				res.Pending = append(res.Pending, f.file.base())
			}
			return err
		})
		s.close()
		return res, err
	}
	err = s.runner.hold(ctx, func() error { return s.up(ctx, dir, opt, &res) })
	s.close()
	if err != nil || len(cs) == 0 {
		return res, err
	}
	if err := Check(ctx, db, cfg, cs...); err != nil {
		return res, fmt.Errorf("migrate: every migration file is applied, and the database is not what the definitions declare: the files do not hold every change (run migrate diff), or a library's hand-written migration made other tables than its definitions declare (run migrate apply once, which makes the difference, then migrate diff): %w", err)
	}
	return res, nil
}

// has reports whether the directory has a file of version.
func (dir Directory) has(version string) bool {
	for _, f := range dir.Files {
		if f.Version == version {
			return true
		}
	}
	return false
}

// pendingFile is a file Up has still to apply or record, from operation from
// on.
type pendingFile struct {
	file File
	from int
	// record is true when the file is recorded without running.
	record bool
}

// pendingFiles is every file of dir the ledger rows do not record as
// complete, in order, each with where it resumes and whether it is recorded
// rather than run, judged as the top of Up says. q reads the catalogue for
// a first Up.
func (s *session) pendingFiles(ctx context.Context, q execQuerier, dir Directory, opt UpOptions, rows []AppliedMigration) ([]pendingFile, error) {
	recorded, err := recordedFiles(rows)
	if err != nil {
		return nil, err
	}
	newest := ""
	for v := range recorded {
		if !dir.has(v) {
			return nil, fmt.Errorf("%w: the ledger records migration file %s, which this directory does not have: a newer release migrated the database", ErrNewerDatabase, v)
		}
		newest = max(newest, v)
	}
	var out []pendingFile
	for _, f := range dir.Files {
		r, ok := recorded[f.Version]
		switch {
		case ok && r.hash != f.Hash():
			return nil, fmt.Errorf("%w: migration file %s was recorded with hash %s and is %s now; a file is never edited once applied", ErrChecksumMismatch, f.base(), r.hash, f.Hash())
		case ok && r.done >= len(f.Ops):
			continue
		case ok:
			out = append(out, pendingFile{file: f, from: r.done, record: r.recorded})
		case len(recorded) == 0 && opt.Baseline != "" && f.Version <= opt.Baseline:
			out = append(out, pendingFile{file: f, record: true})
		case f.Version < newest && !opt.AllowOutOfOrder:
			return nil, fmt.Errorf("%w: %s is pending and %s is applied; rebase the file (migrate rebase %s) or allow it (UpOptions.AllowOutOfOrder)", ErrOutOfOrder, f.base(), newest, f.Version)
		default:
			out = append(out, pendingFile{file: f})
		}
	}
	if len(recorded) > 0 || len(out) == 0 || out[0].record {
		return out, nil
	}
	// A first Up that runs its first file: the database must not hold what
	// the files create, unless the first file is a baseline Auto already
	// reached.
	first := out[0].file
	st, err := Fold(Directory{Engine: dir.Engine, Files: []File{first}})
	if err != nil {
		return nil, err
	}
	var names []string
	for _, o := range st.Owners {
		for _, t := range o.Tables {
			names = append(names, catalog.Key(t.Schema, t.Name))
		}
	}
	live, err := catalog.Read(ctx, q, s.cfg.Dialect, names)
	if err != nil {
		return nil, fmt.Errorf("migrate: reading the catalogue before the first migration file: %w", err)
	}
	if len(live.Tables) == 0 {
		return out, nil
	}
	if first.Baseline {
		reached := true
		for _, o := range st.Owners {
			text, _, found, err := s.ledger.lastState(ctx, q, o.Owner)
			if err != nil {
				return nil, err
			}
			reached = reached && found && text == o.Encoding
		}
		if reached {
			out[0].record = true
			return out, nil
		}
	}
	held := sortedKeys(live.Tables)
	return nil, fmt.Errorf("%w: it has %s; if they are what the files up to some version make, record those files without running them (UpOptions.Baseline, migrate up --baseline <version>)", ErrNotClean, strings.Join(held, ", "))
}

// alreadyDone reports whether rows, the ledger's, record operation i of f
// already, so Up counts it and runs nothing: Auto run after a file stopped in
// the middle does what is left of the file and writes the rows it would have
// written, and the operation run again would fail, on a second row of one
// name or on a column that is there.
//
//   - A hand-written migration, a statement, a step and an extension have one
//     row each, under a name of their own: with the operation's checksum it is
//     done, whenever it was; with another it is ErrChecksumMismatch, unless the
//     operation replaces the row.
//   - A state is done when the owner's newest state row is it, and was written
//     since Up last wrote a file's row.
//   - A change is done when such a state is the next the file has for its
//     owner, since a run writes an owner's state after every change that leads
//     to it; or when a row since then records the same change of the same
//     object, by the same statements or, for a drop, whatever they were.
//
// since is the sequence of the last file row (lastFileRow), where Up stopped:
// what is newer, Auto wrote. With none, 0, Up never ran, and only the first
// rule holds.
func alreadyDone(f File, i int, rows []AppliedMigration, since int64) (bool, error) {
	op := f.Ops[i]
	switch op.Row {
	case RowMigration, RowStatement, RowStep, RowExtension:
		want := rowOf(op, 0)
		for _, r := range rows {
			switch {
			case r.Owner != want.Owner || r.Name != want.Name:
			case op.Row == RowExtension:
				// Its checksum is the version the database had.
				return !op.Replaces, nil
			case r.Checksum == want.Checksum:
				return true, nil
			case !op.Replaces:
				return false, fmt.Errorf("%w: %s/%s is recorded with another checksum than the file's", ErrChecksumMismatch, r.Owner, r.Name)
			}
		}
		return false, nil
	}
	if since == 0 {
		return false, nil
	}
	for _, later := range f.Ops[i:] {
		if later.Row != RowState || later.Owner != op.Owner {
			continue
		}
		var newest AppliedMigration
		for _, r := range rows {
			if r.Owner == op.Owner && r.Kind == RowState && r.Seq > max(since, newest.Seq) {
				newest = r
			}
		}
		if newest.Seq > 0 && newest.Checksum == checksumD1(later.State) {
			return true, nil
		}
		break
	}
	if op.Row != RowChange {
		return false, nil
	}
	return slices.ContainsFunc(rows, func(r AppliedMigration) bool {
		return r.Owner == op.Owner && r.Kind == RowChange && r.Seq > since && strings.HasPrefix(r.Detail, op.Object+": "+op.Kind.String()) &&
			(dropChangeKinds[op.Kind] || r.Checksum == Checksum(op.SQL))
	}), nil
}

// lastFileRow is the highest sequence of a file row of rows, 0 for none.
func lastFileRow(rows []AppliedMigration) int64 {
	var seq int64
	for _, r := range rows {
		if r.Kind == RowFile {
			seq = max(seq, r.Seq)
		}
	}
	return seq
}

// up is Up under the lock: the ledger brought to its shape, then each
// pending operation, the ledger read again before each one.
func (s *session) up(ctx context.Context, dir Directory, opt UpOptions, res *UpResult) error {
	if err := s.ledger.upgrade(ctx, s.conn); err != nil {
		return err
	}
	seen := map[string]bool{}
	again := s.runner.replans()
	for {
		rows, err := s.ledger.applied(ctx, s.conn)
		if err != nil {
			return err
		}
		next, err := s.pendingFiles(ctx, s.conn, dir, opt, rows)
		if err != nil {
			return err
		}
		if len(next) == 0 {
			return nil
		}
		p := next[0]
		f, op := p.file, p.file.Ops[p.from]
		c, err := op.change(s.cfg, s.owners)
		if err != nil {
			return fmt.Errorf("migrate: %s operation %d: %w", f.base(), p.from+1, err)
		}
		since := lastFileRow(rows)
		noted, err := alreadyDone(f, p.from, rows, since)
		if err != nil {
			return fmt.Errorf("migrate: %s operation %d: %w", f.base(), p.from+1, err)
		}
		if p.record || noted {
			c.script, c.check, c.step, c.rebuild = nil, nil, nil, nil
		}
		if !p.record && !noted {
			if err := s.beforeFiles(ctx, next, rows); err != nil {
				return err
			}
		}
		c.file = &fileProgress{version: f.Version, base: f.base(), hash: f.Hash(), done: p.from + 1, total: len(f.Ops), recorded: p.record, noted: noted, since: since}
		out, err := s.runner.apply(ctx, c, fingerprintOf(rows))
		if err != nil {
			return fmt.Errorf("migrate: %s operation %d: %w", f.base(), p.from+1, err)
		}
		if out == replan {
			if err := again.count(fingerprintOf(rows), c); err != nil {
				return err
			}
			continue
		}
		s.ahead.ran(c)
		if !seen[f.Version] {
			seen[f.Version] = true
			if p.record {
				res.Recorded = append(res.Recorded, f.base())
			} else {
				res.Applied = append(res.Applied, f.base())
			}
		}
		if c.kind != RowState && !p.record && !noted {
			applied := c.export()
			res.Changes = append(res.Changes, applied)
			s.report.applied(ctx, applied)
		}
	}
}
