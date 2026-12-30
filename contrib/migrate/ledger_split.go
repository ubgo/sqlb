package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
)

// The way back after adoption, and the end of it (spec 9.6, 10.6). Adopting
// only reads an old ledger, so while its table is there an older release
// that reads it finds it complete up to the day of the move. Splitting
// writes the table back from the central ledger, for a database whose old
// table is gone and that must run an older release again. Dropping the
// source ends the way back once the rollback window is over: it removes the
// old table, and refuses while the table holds a row the central ledger
// does not record, since that row would then be recorded nowhere.

// ErrLedgerSourceNotRecorded is an old ledger DropLedgerSource will not
// drop: it holds a row the central ledger does not record, and dropping it
// would lose that row. The error lists every such row: one still to adopt
// (run Auto or AdoptLedger first), a migration a newer release ran that
// LegacyLedger.Known does not list, a row a Translate gives an owner no
// entry of Config.Legacy names. Nothing was dropped.
var ErrLedgerSourceNotRecorded = errors.New("migrate: the old ledger holds rows the central ledger does not record")

// SourceLedger is what DropLedgerSource found: the old ledger table and the
// rows it held.
type SourceLedger struct {
	// Table is the table, schema-qualified when its LegacyLedger names a
	// schema, as LegacyLedger entries spell it.
	Table string
	// There is whether the table was there. A table that is not there has
	// nothing to drop, and DropLedgerSource returns it with no error.
	There bool
	// Rows is how many rows it held, each one recorded in the central ledger.
	Rows int
}

// SplitLedger writes back into the old ledger tables of cfg.Legacy the rows
// the central ledger records for them, so a database whose old table was
// dropped (by DropLedgerSource after the rollback window, or by hand) can
// run an older release that reads it again: the way back after adoption.
// from names the tables to write, spelt as AdoptedRow.From spells them
// (schema-qualified when the entry names a schema); empty writes every
// entry with a Table. An entry in place, with no Table, has none to write.
//
// Into each entry's table it writes every central row of the entry's Owner
// adopted from that table and, when the entry gives Known, every other
// migration or baseline row of the Owner whose name Known lists, each with
// the applied_at the central ledger records. A row is written as the old
// releases wrote it: through LegacyCompletion.Row when the entry's Complete
// has one, which an entry with a Translate needs (Translate rewrote the
// rows, so only its inverse can write them back), and as the central ledger
// holds it otherwise. A row the table already records (through Translate) is
// skipped, so splitting again writes nothing; one it records with another
// checksum is ErrChecksumMismatch, and nothing is written. A table that is
// not there is created first: LegacyCompletion.Create, else as Ledger.Apply
// creates its ledger. The central ledger is only read, so adopting again
// afterwards records nothing.
//
// Everything is done under the ledger's lock and the legacy ledgers' locks,
// in one transaction, so a numbered release that takes a legacy lock reads
// its table before the split or after it, never half of it. On MySQL a
// CREATE TABLE commits as it runs; a split stopped after it is finished by
// the next. With cfg.DryRun nothing is written and no lock is taken. It
// returns every row it wrote, or would write, in the order of cfg.Legacy.
func SplitLedger(ctx context.Context, db *sql.DB, cfg Config, from ...string) ([]CompletedRow, error) {
	if db == nil {
		return nil, errNoDatabase
	}
	l, err := cfg.ledger()
	if err != nil {
		return nil, err
	}
	if err := validLegacyLedgers(cfg.Legacy, l); err != nil {
		return nil, err
	}
	entries, err := splitEntries(cfg.Legacy, from)
	if err != nil {
		return nil, err
	}
	if cfg.DryRun {
		ss, _, err := l.judgeSplit(ctx, db, entries)
		if err != nil {
			return nil, err
		}
		return exportSplit(ss), nil
	}
	l, conn, err := l.runConn(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("migrate: a connection for the split: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var done []splitting
	r := newRunner(l, conn, cfg)
	err = r.hold(ctx, func() error {
		return l.inTxUnderLock(ctx, conn, func(tx txn) error {
			ss, sources, err := l.judgeSplit(ctx, tx, entries)
			if err != nil {
				return err
			}
			created := map[string]bool{}
			for _, s := range sources {
				if s.there || created[s.f.source()] || !slices.ContainsFunc(ss, func(x splitting) bool { return x.f.source() == s.f.source() }) {
					continue
				}
				if err := l.createLegacy(ctx, tx, s.f); err != nil {
					return err
				}
				created[s.f.source()] = true
			}
			for _, s := range ss {
				if err := l.insertLegacyRow(ctx, tx, s.f, s.row); err != nil {
					return fmt.Errorf("migrate: splitting %s/%s into %s: %w", s.f.Owner, s.row.Name, s.f.source(), err)
				}
			}
			done = ss
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return exportSplit(done), nil
}

// splitting is one row a split writes: the entry whose table it goes into
// and the row as the old releases wrote it.
type splitting struct {
	f   LegacyLedger
	row LegacyRow
}

// exportSplit is ss as CompletedRows, in order.
func exportSplit(ss []splitting) []CompletedRow {
	out := make([]CompletedRow, 0, len(ss))
	for _, s := range ss {
		out = append(out, CompletedRow{Owner: s.f.Owner, Name: s.row.Name, Into: s.f.source()})
	}
	return out
}

// splitEntries is the entries of legacy a split writes: those with a Table
// that from names, every one with a Table when from is empty. It refuses a
// name in from no entry with a Table spells, and an entry with a Translate
// whose Complete gives no Row, since the rows Translate rewrote can only be
// written back by its inverse.
func splitEntries(legacy []LegacyLedger, from []string) ([]LegacyLedger, error) {
	var out []LegacyLedger
	for _, name := range from {
		if !slices.ContainsFunc(legacy, func(f LegacyLedger) bool { return f.Table != "" && f.source() == name }) {
			return nil, fmt.Errorf("%w: %q: no entry of Config.Legacy names this table", errBadLegacyLedger, name)
		}
	}
	for _, f := range legacy {
		if f.Table == "" || (len(from) > 0 && !slices.Contains(from, f.source())) {
			continue
		}
		if f.Translate != nil && (f.Complete == nil || f.Complete.Row == nil) {
			return nil, fmt.Errorf("%w: %s: splitting into %s needs Complete.Row: Translate rewrote that table's rows, and only its inverse writes them back as the old releases wrote them", errBadLegacyLedger, f.Owner, f.source())
		}
		out = append(out, f)
	}
	return out, nil
}

// judgeSplit reads the central ledger and each entry's table on q and
// returns what splitting into them writes, with the tables as read. A
// missing central ledger has nothing to split.
func (l Ledger) judgeSplit(ctx context.Context, q execQuerier, entries []LegacyLedger) ([]splitting, []legacySource, error) {
	there, err := l.exists(ctx, q)
	if err != nil || !there {
		return nil, nil, err
	}
	rows, err := l.rows(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	sources, err := l.readLegacy(ctx, q, entries)
	if err != nil {
		return nil, nil, err
	}
	ss, err := split(rows, sources)
	return ss, sources, err
}

// split is what splitting rows, the central ledger's every row, into
// sources writes, in the order of sources and, within one, of the ledger:
// for each source, every row of its Owner adopted from its table and, when
// it gives Known, every migration or baseline row of the Owner Known names,
// leaving out what the table already records. It reads and writes nothing.
// Its error is a row the table records with another checksum
// (ErrChecksumMismatch), a row Translate refuses, or a row whose written
// form would not adopt back as the central ledger records it.
func split(rows []AppliedMigration, sources []legacySource) ([]splitting, error) {
	var out []splitting
	for _, s := range sources {
		has := map[string]string{}
		for _, row := range s.rows {
			a, ok, err := s.f.adoptable(row)
			if err != nil {
				return nil, err
			}
			if ok {
				has[a.Name] = a.Checksum
			}
		}
		known := map[string]Migration{}
		for _, m := range s.f.Known {
			known[m.Name] = m
		}
		for _, r := range rows {
			if r.Owner != s.f.Owner {
				continue
			}
			_, listed := known[r.Name]
			adopted := r.Kind == RowBaseline && r.Detail == adoptedFromTable+s.f.source()
			if !adopted && (!listed || (r.Kind != RowMigration && r.Kind != RowBaseline)) {
				continue
			}
			if sum, ok := has[r.Name]; ok {
				if sum != r.Checksum {
					return nil, fmt.Errorf("%w: %s/%s: the central ledger records checksum %s and %s holds %s; nothing was split",
						ErrChecksumMismatch, r.Owner, r.Name, r.Checksum, s.f.source(), sum)
				}
				continue
			}
			row, err := s.f.splitRow(r, known)
			if err != nil {
				return nil, err
			}
			has[r.Name] = r.Checksum
			out = append(out, splitting{f: s.f, row: row})
		}
	}
	return out, nil
}

// splitRow is central row r as f's table records it: LegacyCompletion.Row's
// row for the migration Known names, or r's own four columns. It refuses a
// row whose written form would not adopt back as r, so a split followed by
// an adoption records nothing.
func (f LegacyLedger) splitRow(r AppliedMigration, known map[string]Migration) (LegacyRow, error) {
	row := LegacyRow{Owner: r.Owner, Name: r.Name, Checksum: r.Checksum, AppliedAt: r.AppliedAt.UTC().Format(appliedAtLayout)}
	if f.Complete != nil && f.Complete.Row != nil {
		m, ok := known[r.Name]
		if !ok {
			return LegacyRow{}, fmt.Errorf("%w: %s: splitting %s into %s: Known does not list it, and Complete.Row needs its script", errBadLegacyLedger, f.Owner, r.Name, f.source())
		}
		var err error
		if row, err = f.Complete.Row(m, r.AppliedAt); err != nil {
			return LegacyRow{}, fmt.Errorf("migrate: splitting %s/%s into %s: %w", f.Owner, r.Name, f.source(), err)
		}
	}
	a, ok, err := f.adoptable(row)
	switch {
	case err != nil:
		return LegacyRow{}, err
	case !ok || a.Name != r.Name || a.Checksum != r.Checksum:
		return LegacyRow{}, fmt.Errorf("%w: %s: splitting %s into %s writes %+v, which adopts as %s/%s with checksum %s, not as the central ledger records it (checksum %s)",
			errBadLegacyLedger, f.Owner, r.Name, f.source(), row, a.Owner, a.Name, a.Checksum, r.Checksum)
	}
	return row, nil
}

// DropLedgerSource drops table, an old ledger an entry of cfg.Legacy names,
// spelt as AdoptedRow.From spells it, once every row it holds is recorded
// in the central ledger: the end of the way back, after the rollback window
// in which an older release may still read it. Naming the table is the
// confirmation; the command line asks for it to be typed again.
//
// A row is recorded when an entry naming table adopts it, through its
// Translate, as a central row of the same owner, name and checksum. Any
// other row (one still to adopt, a migration a newer release ran that Known
// does not list, a row Translate gives an owner no entry names) stops the
// drop with ErrLedgerSourceNotRecorded listing each, since dropping the
// table would leave it recorded nowhere. A table no entry names is refused,
// since nothing says how to judge its rows, and so is one an entry keeps
// complete (LegacyLedger.Complete): the next Auto would create it again for
// the numbered releases that still read it. Remove Complete first. Only the
// table is dropped; on SQLite the table of its lock is left for the entry's
// Lock, which may still take it.
//
// A table that is not there has nothing to drop, which is not an error. The
// judgement and the drop run under the ledger's lock and the legacy
// ledgers' locks, in one transaction. With cfg.DryRun it judges, takes no
// lock and drops nothing. It returns what it found.
func DropLedgerSource(ctx context.Context, db *sql.DB, cfg Config, table string) (SourceLedger, error) {
	if db == nil {
		return SourceLedger{}, errNoDatabase
	}
	l, err := cfg.ledger()
	if err != nil {
		return SourceLedger{}, err
	}
	if err := validLegacyLedgers(cfg.Legacy, l); err != nil {
		return SourceLedger{}, err
	}
	entries, err := dropEntries(cfg.Legacy, table)
	if err != nil {
		return SourceLedger{}, err
	}
	if cfg.DryRun {
		return l.judgeDrop(ctx, db, entries, table)
	}
	l, conn, err := l.runConn(ctx, db)
	if err != nil {
		return SourceLedger{}, fmt.Errorf("migrate: a connection to drop %s: %w", table, err)
	}
	defer func() { _ = conn.Close() }()
	var found SourceLedger
	r := newRunner(l, conn, cfg)
	err = r.hold(ctx, func() error {
		return l.inTxUnderLock(ctx, conn, func(tx txn) error {
			found, err = l.judgeDrop(ctx, tx, entries, table)
			if err != nil || !found.There {
				return err
			}
			f := entries[0]
			source := sqlb.Table{Schema: f.Schema, Name: f.Table}
			if _, err := tx.ExecContext(ctx, "DROP TABLE "+source.Qualified(l.dialect)); err != nil {
				return fmt.Errorf("migrate: dropping the old ledger %s: %w", table, err)
			}
			return nil
		})
	})
	if err != nil {
		return SourceLedger{}, err
	}
	return found, nil
}

// dropEntries is every entry of legacy whose table is table, refusing a
// table no entry names and one an entry keeps complete.
func dropEntries(legacy []LegacyLedger, table string) ([]LegacyLedger, error) {
	var out []LegacyLedger
	for _, f := range legacy {
		if f.Table == "" || f.source() != table {
			continue
		}
		if f.Complete != nil {
			return nil, fmt.Errorf("%w: %s: %s is kept complete for the numbered releases (Complete), so the next Auto would create it again; remove Complete before dropping it", errBadLegacyLedger, f.Owner, table)
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %q: no entry of Config.Legacy names this table, so whether its rows are recorded cannot be judged", errBadLegacyLedger, table)
	}
	return out, nil
}

// judgeDrop reads table and the central ledger on q and returns what was
// found, or ErrLedgerSourceNotRecorded naming every row of table the central
// ledger does not record, as an entry of entries adopts it.
func (l Ledger) judgeDrop(ctx context.Context, q execQuerier, entries []LegacyLedger, table string) (SourceLedger, error) {
	found := SourceLedger{Table: table}
	sources, err := l.readLegacy(ctx, q, entries[:1])
	if err != nil {
		return SourceLedger{}, err
	}
	if found.There = sources[0].there; !found.There {
		return found, nil
	}
	found.Rows = len(sources[0].rows)
	var rows []AppliedMigration
	if there, err := l.exists(ctx, q); err != nil {
		return SourceLedger{}, err
	} else if there {
		if rows, err = l.rows(ctx, q); err != nil {
			return SourceLedger{}, err
		}
	}
	held := make(map[[2]string]string, len(rows))
	for _, r := range rows {
		held[[2]string{r.Owner, r.Name}] = r.Checksum
	}
	var missing []string
	for _, row := range sources[0].rows {
		recorded := false
		for _, f := range entries {
			a, ok, err := f.adoptable(row)
			if err != nil {
				return SourceLedger{}, err
			}
			if sum, there := held[[2]string{a.Owner, a.Name}]; ok && there && sum == a.Checksum {
				recorded = true
				break
			}
		}
		if !recorded {
			missing = append(missing, row.Owner+"/"+row.Name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return SourceLedger{}, fmt.Errorf("%w: %s holds %d rows the ledger %s does not record, so dropping it would lose them; adopt them first (Auto or AdoptLedger), or name their owner in Config.Legacy: %s",
			ErrLedgerSourceNotRecorded, table, len(missing), l.label(), strings.Join(missing, ", "))
	}
	return found, nil
}
