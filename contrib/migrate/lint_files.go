package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
)

// Lint over versioned files, and the stale-hint report. A versioned file's
// operations are the planner's changes written down, so they are linted by
// the same kind table as a plan (lintKinds), each turned back into its
// change; the floors the SB3xx codes read come from the rows the files
// before it fold to, the ledger it meets on every database that applied the
// directory in order. A stale rename hint is SB501, judged over the planner's
// source, so a database and a directory are judged alike.

// LintStaleHint (SB501) is a rename hint (RenameTable, RenameColumn,
// RenameIndex, RenameConstraint) the database read no longer needs: it has
// the declared name and none of the old ones, so the rename ran here. The
// hint goes once every database has run the rename; removing it changes the
// owner's definitions, so it needs a new Generation. A move (MovedFrom) is
// stale the same way once the owner's state declares the table and the
// previous owner's no longer does; a move is not part of the state, so
// removing it needs no new Generation. Reported by StaleHints and
// StaleHintsFiles, which judge one database or the state a directory folds
// to, never every database.
const LintStaleHint LintCode = "SB501"

// LintFiles is every Diagnostic the operations of dir's files of the given
// versions raise, in order; no version given lints the newest file, the
// change set under review. It reads no database: the SB3xx codes read the
// rows the files before each linted one fold to, and SB402, which needs a
// table's row estimate, is not raised for files. SB401 follows an
// operation's Rewrites, which a file records ("not measured" for a Postgres
// default). State operations and statements recorded without running raise
// nothing, as in Lint. It returns ErrBadDirectory for a directory that is not
// as Diff writes one, and ErrInvalid for a version the directory lacks or for
// Config.Legacy.
func LintFiles(_ context.Context, cfg Config, dir Directory, versions ...string) ([]Diagnostic, error) {
	if len(cfg.Legacy) > 0 {
		return nil, errVersionedLegacy
	}
	if err := dir.valid(cfg.Dialect); err != nil {
		return nil, err
	}
	if len(versions) == 0 && len(dir.Files) > 0 {
		versions = []string{dir.Files[len(dir.Files)-1].Version}
	}
	for _, v := range versions {
		if !dir.has(v) {
			return nil, invalid(fmt.Sprintf("migrate: lint: the directory has no file of version %q", v))
		}
	}
	var out []Diagnostic
	for i, f := range dir.Files {
		if !slices.Contains(versions, f.Version) {
			continue
		}
		st, err := Fold(Directory{Engine: dir.Engine, Files: dir.Files[:i]})
		if err != nil {
			return nil, err
		}
		floors := map[string]lintFloor{}
		byOwner := map[string][]AppliedMigration{}
		for _, r := range st.rows {
			byOwner[r.Owner] = append(byOwner[r.Owner], r)
		}
		for owner, rows := range byOwner {
			floors[owner] = floorOf(rows)
		}
		var changes []change
		for _, op := range f.Ops {
			c := op.planned()
			if c.kind != RowState && !c.recordOnly() {
				changes = append(changes, c)
			}
		}
		out = append(out, lint(changes, render.DialectName(cfg.Dialect), cfg.Newer, floors, nil)...)
	}
	return out, nil
}

// StaleHints is an SB501 Diagnostic for every rename hint and every move
// (Contribution.Moves) of cs the database no longer needs (LintStaleHint),
// read-only, in owner order. A table or object the database has under
// neither name is not reported: the rename has not run here, or the table
// was never made; nor is a move whose previous owner's state still declares
// the table.
func StaleHints(ctx context.Context, db *sql.DB, cfg Config, cs ...Contribution) ([]Diagnostic, error) {
	s, err := open(ctx, db, cfg, cs)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var out []Diagnostic
	err = s.snapshot(ctx, func(q execQuerier) (err error) {
		out, err = s.staleHints(ctx, s.live(q))
		return err
	})
	return out, err
}

// StaleHintsFiles is StaleHints judged against the state dir's files fold
// to, with no database: a hint no file still needs to plan a rename.
func StaleHintsFiles(ctx context.Context, cfg Config, dir Directory, cs ...Contribution) ([]Diagnostic, error) {
	s, src, err := versionedSession(cfg, dir, cs)
	if err != nil {
		return nil, err
	}
	return s.staleHints(ctx, src)
}

// staleHints is the SB501 diagnostics of every owner's rename hints and
// moves against what src reads.
func (s *session) staleHints(ctx context.Context, src source) ([]Diagnostic, error) {
	var out []Diagnostic
	for _, o := range s.owners {
		h, err := newHints(o.hintTables(), o.c.Renames, o.c.Retired)
		if err != nil {
			return nil, fmt.Errorf("%w (owner %s)", err, o.c.Owner)
		}
		moved, err := staleMoves(ctx, src, o, h)
		if err != nil {
			return nil, err
		}
		out = append(out, moved...)
		if len(h.renamedFrom) == 0 {
			continue
		}
		live, err := src.read(ctx, liveNames(o, h, references{}))
		if err != nil {
			return nil, fmt.Errorf("migrate: %s: reading the catalogue: %w", o.c.Owner, err)
		}
		for _, path := range sortedKeys(h.renamedFrom) {
			old := h.renamedFrom[path]
			stale, err := hintStale(live, path, old)
			if err != nil {
				return nil, err
			}
			if stale {
				out = append(out, Diagnostic{Code: LintStaleHint, Owner: o.c.Owner, Object: path, Message: fmt.Sprintf(
					"the rename from %s ran here: the database has the declared name and none of the old; remove the hint once every database has run it (a change of definitions: raise the Generation)", quoteNames(old))})
			}
		}
	}
	return out, nil
}

// staleMoves is the SB501 diagnostics of o's moves (Contribution.Moves)
// that ran where src reads: o's last state declares the table and the
// previous owner's last state no longer does, so no run moves anything
// again. A move made by adoption before the hint was written, whose previous
// owner still declares the table, is not stale: the hint still writes that
// owner's state.
func staleMoves(ctx context.Context, src source, o owned, h hints) ([]Diagnostic, error) {
	moves := o.moves(h)
	if len(moves) == 0 {
		return nil, nil
	}
	text, _, _, err := src.lastState(ctx, o.c.Owner)
	if err != nil {
		return nil, err
	}
	var out []Diagnostic
	for _, m := range moves {
		if _, ok := heldUnder(text, m.paths); !ok {
			continue
		}
		from, _, _, err := src.lastState(ctx, m.from)
		if err != nil {
			return nil, err
		}
		if _, ok := heldUnder(from, m.paths); ok {
			continue
		}
		out = append(out, Diagnostic{Code: LintStaleHint, Owner: o.c.Owner, Object: m.paths[0], Message: fmt.Sprintf(
			"the move from %s ran here: the owner's state declares the table and %s's does not; remove the hint once every database has run it (not part of the state: no new Generation)", quote(m.from), quote(m.from))})
	}
	return out, nil
}

// hintStale reports whether live has the object at path under its declared
// name and none of old.
func hintStale(live catalog.Snapshot, path string, old []string) (bool, error) {
	prefixes, _, _, err := splitPath(path + " field value")
	if err != nil {
		return false, err
	}
	st, ok, err := tableOf(prefixes)
	if err != nil || !ok {
		return false, err
	}
	t := st.table
	lt, has := live.Tables[catalog.Key(t.Schema, t.Name)]
	if !has {
		return false, nil
	}
	if st.path == path {
		for _, o := range old {
			if _, ok := live.Tables[catalog.Key(t.Schema, o)]; ok {
				return false, nil
			}
		}
		return true, nil
	}
	word, quoted := lastSegment(path)
	name, err := strconv.Unquote(quoted)
	if err != nil {
		return false, fmt.Errorf("migrate: a hint's object name that is not quoted: %q", quoted)
	}
	names := objectNames(lt, word)
	if !names[name] {
		return false, nil
	}
	for _, o := range old {
		if names[o] {
			return false, nil
		}
	}
	return true, nil
}

// objectNames is the names of lt's objects of the kind word names: its
// columns, its indexes, or its constraints (foreign keys, checks and unique
// indexes).
func objectNames(lt catalog.Table, word string) map[string]bool {
	out := map[string]bool{}
	switch word {
	case "column":
		for _, c := range lt.Columns {
			out[c.Name] = true
		}
	case "index", "engine_index":
		for _, ix := range lt.Indexes {
			out[ix.Name] = true
		}
		for _, ix := range lt.EngineIndexes {
			out[ix.Name] = true
		}
	default:
		for _, fk := range lt.ForeignKeys {
			out[fk.Name] = true
		}
		for _, c := range lt.Checks {
			out[c.Name] = true
		}
		for _, ix := range lt.Indexes {
			if ix.Unique {
				out[ix.Name] = true
			}
		}
	}
	return out
}

// quoteNames is names, each quoted, comma-separated.
func quoteNames(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	return strings.Join(q, ", ")
}
