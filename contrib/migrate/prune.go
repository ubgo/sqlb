package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// Pruning drops what an owner no longer contributes: the tables a library
// made before the application stopped using it (a plugin removed, spec 3.6),
// which Auto only reports. The catalogue does not know owners and the
// ledger does not know what exists now, so the drop list is made from both
// and from the contributions (spec 9.6):
//
//   - the tables the owner's recorded state rows name, every one of them, so
//     a table it stopped declaring two releases ago is found too;
//   - that the live catalogue still has, since a recorded table the database
//     lacks is nothing to drop;
//   - minus every table any current contribution declares, extends, retires
//     or renamed from (an owner renamed, or a table moved to another owner,
//     is declared by its new owner);
//   - minus every table another owner's last state names as its own (it
//     moved there, and is that owner's to prune);
//   - minus every table the owner only extended, which is another owner's.
//
// Never from ledger rows alone, and never anything no state of the owner
// names: a hand-made table, another application's or one a numbered release
// made before any state was recorded is never a candidate. An owner whose
// ledger holds no state row at all is refused for that reason.
//
// Whole tables are dropped, each with its indexes and constraints, by the
// drop phase's own machinery (drop.go): reverse foreign-key order, never
// CASCADE, refused, with every drop, while anything outside the prune depends
// on a table (a view, a foreign key from a table kept). A column or index an
// owner stopped declaring is RetireColumn's and RetireIndex's under
// Config.AllowDrop, because a state cannot tell a column its owner dropped
// from one another owner's Contribution.Extend added.
//
// Extensions are the application's (ledger owner "app"): pruning "app" with
// DropExtensions drops each extension a run created (its extension row)
// that the database still has and neither Config.Extensions nor any
// contribution's Requires names. One made by hand has no row and is never a
// candidate. DROP EXTENSION never cascades, so an object using one makes
// Postgres refuse it, and the change rolls back.
//
// PlanPrune reads; Prune drops exactly what a PlanPrune returned, planned
// again under the ledger's lock and refused when the list moved, so what is
// dropped is what the operator read and confirmed. Each drop is a change with
// its ledger row, breaking, under the owner's highest recorded generation.

// Pruning names what PlanPrune lists and Prune drops.
type Pruning struct {
	// Owner is the owner whose leftover tables are dropped: usually one no
	// contribution has any more, possibly one that still contributes and
	// stopped declaring a table. "app" names the application's extensions
	// and needs DropExtensions. Required.
	Owner string
	// DropExtensions drops the extensions a run created that nothing
	// declares or requires any more. Only with Owner "app", and only on
	// Postgres, the one engine with extensions.
	DropExtensions bool
}

// PrunePlan is what Prune would drop, and what it keeps and why.
type PrunePlan struct {
	// Drops are the changes that drop the owner's leftovers, in the order
	// they run, each Detail saying the table's estimated rows (or the
	// extension's version): the list an operator confirms.
	Drops Changes
	// Kept is every table a state of the owner names and the database
	// has, left in place, each Message saying who declares or records it:
	// a table that moved to another owner or an owner that was renamed is
	// here, never in Drops.
	Kept []Finding
}

// ErrPruneChanged is Prune finding, under the ledger's lock, a drop list
// other than the one it was given: a run, another prune or a hand-written
// change moved the ledger or the catalogue since PlanPrune read them.
// Nothing more is dropped; plan and confirm again.
var ErrPruneChanged = errors.New("migrate: what prune would drop changed since it was planned")

// errBadPruning is a Pruning that names no owner, or asks for extensions of
// an owner other than "app", or for "app" without them.
var errBadPruning error = invalid("migrate: a Pruning names one owner; extensions are the application's, so DropExtensions goes with Owner \"app\" and \"app\" with DropExtensions")

// valid refuses a Pruning before anything is read.
func (p Pruning) valid(d render.Dialect) error {
	switch {
	case p.Owner == "":
		return fmt.Errorf("%w: no owner", errBadPruning)
	case p.DropExtensions && p.Owner != appOwner:
		return fmt.Errorf("%w: DropExtensions with owner %q", errBadPruning, p.Owner)
	case p.Owner == appOwner && !p.DropExtensions:
		return fmt.Errorf("%w: owner %q owns only extensions; pass DropExtensions", errBadPruning, appOwner)
	case p.DropExtensions && render.DialectName(d) != render.DialectPostgres:
		return fmt.Errorf("%w: only Postgres has extensions, and this run is on %s", errBadPruning, render.DialectName(d))
	}
	return nil
}

// PlanPrune is what Prune would drop for p, read-only: no lock, no ledger
// upgrade, no row. It validates every contribution as Auto does, since what
// they declare is what is kept. It returns ErrRefused when a drop may not run
// (something outside the prune depends on a table), naming each, or when the
// owner has no state row to attribute a table by; ErrInvalid for a Pruning
// or a contribution that cannot be used.
func PlanPrune(ctx context.Context, db *sql.DB, cfg Config, p Pruning, cs ...Contribution) (PrunePlan, error) {
	s, err := openPrune(ctx, db, cfg, p, cs)
	if err != nil {
		return PrunePlan{}, err
	}
	defer s.close()
	var pp prunePhase
	err = s.snapshot(ctx, func(q execQuerier) (err error) {
		pp, err = s.prunePlan(ctx, q, p)
		return err
	})
	if err != nil {
		return PrunePlan{}, err
	}
	if pp.stop != nil {
		return PrunePlan{Kept: pp.kept}, pp.stop
	}
	return PrunePlan{Drops: exportAll(pp.changes), Kept: pp.kept}, nil
}

// Prune drops what PlanPrune listed: confirmed is the plan's Drops as the
// operator confirmed them. Under the ledger's lock it plans again and drops
// a change at a time, each in its own transaction with its ledger row; when
// what it would drop is not what confirmed lists (minus what this call
// already dropped) it stops with ErrPruneChanged. It returns the drops it
// made, with its error when it stopped part-way: every drop before is
// applied and recorded. An empty confirmed drops nothing and reads nothing
// beyond validation. Config.DryRun does not apply: PlanPrune is the dry run.
func Prune(ctx context.Context, db *sql.DB, cfg Config, p Pruning, confirmed Changes, cs ...Contribution) (Changes, error) {
	s, err := openPrune(ctx, db, cfg, p, cs)
	if err != nil {
		return nil, err
	}
	defer s.close()
	if len(confirmed) == 0 {
		return Changes{}, nil
	}
	dropped := Changes{}
	err = s.runner.hold(ctx, func() error {
		if err := s.ledger.upgrade(ctx, s.conn); err != nil {
			return err
		}
		again := s.runner.replans()
	planning:
		for {
			var pp prunePhase
			err := s.snapshot(ctx, func(q execQuerier) (err error) {
				pp, err = s.prunePlan(ctx, q, p)
				return err
			})
			if err != nil {
				return err
			}
			if pp.stop != nil {
				return pp.stop
			}
			if want := confirmed[len(dropped):]; !sameDrops(pp.changes, want) {
				return fmt.Errorf("%w: confirmed\n%sto drop now\n%s", ErrPruneChanged, indent(want.Text()), indent(exportAll(pp.changes).Text()))
			}
			at := pp.at
			for _, c := range pp.changes {
				out, err := s.runner.apply(ctx, c, at)
				if err != nil {
					return err
				}
				if out == replan {
					if err := again.count(at, c); err != nil {
						return err
					}
					continue planning
				}
				at = at.after(c)
				ch := c.export()
				dropped = append(dropped, ch)
				s.report.applied(ctx, ch)
			}
			return nil
		}
	})
	return dropped, err
}

// openPrune is open for a prune: p is checked first, nothing being read
// when either refuses.
func openPrune(ctx context.Context, db *sql.DB, cfg Config, p Pruning, cs []Contribution) (*session, error) {
	if err := p.valid(cfg.Dialect); err != nil {
		return nil, err
	}
	return open(ctx, db, cfg, cs)
}

// exportAll is changes as a caller sees them.
func exportAll(changes []change) Changes {
	out := make(Changes, 0, len(changes))
	for _, c := range changes {
		out = append(out, c.export())
	}
	return out
}

// sameDrops reports whether planned drops the objects want lists, in the
// same order and by the same owner.
func sameDrops(planned []change, want Changes) bool {
	return slices.EqualFunc(planned, want, func(c change, w Change) bool {
		return c.owner == w.Owner && c.changeKind == w.Kind && c.path == w.Object
	})
}

// indent is text with every line indented, for an error.
func indent(text string) string {
	return "  " + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n  ") + "\n"
}

// prunePhase is a prune planned from one snapshot.
type prunePhase struct {
	// at is where the ledger stood.
	at fingerprint
	// changes are the drops, in the order they run.
	changes []change
	// kept is every candidate left in place, with who keeps it.
	kept []Finding
	// stop is the error the prune stops with, nil when the drops may run.
	stop error
}

// prunePlan plans p from what q sees.
func (s *session) prunePlan(ctx context.Context, q execQuerier, p Pruning) (prunePhase, error) {
	rows, err := s.ledger.applied(ctx, q)
	if err != nil {
		return prunePhase{}, err
	}
	pp := prunePhase{at: fingerprintOf(rows)}
	if p.DropExtensions {
		live, err := catalog.Read(ctx, q, s.cfg.Dialect, nil)
		if err != nil {
			return prunePhase{}, fmt.Errorf("migrate: reading the extensions: %w", err)
		}
		pp.changes, err = s.extensionDrops(rows, live.Extensions)
		return pp, err
	}
	states, err := s.ledger.states(ctx, q)
	if err != nil {
		return prunePhase{}, err
	}
	candidates, err := pruneCandidates(p.Owner, states)
	if err != nil {
		return prunePhase{}, err
	}
	keys := make([]string, 0, len(candidates))
	for _, c := range candidates {
		keys = append(keys, c.key())
	}
	live, err := catalog.Read(ctx, q, s.cfg.Dialect, keys)
	if err != nil {
		return prunePhase{}, fmt.Errorf("migrate: reading the catalogue for the prune: %w", err)
	}
	keep := keptTables(s.owners, p.Owner, states)
	var gen int64
	for _, r := range rows {
		if r.Owner == p.Owner {
			gen = max(gen, r.Generation)
		}
	}
	var targets []dropTarget
	for _, c := range candidates {
		if _, ok := live.Tables[c.key()]; !ok {
			continue
		}
		if why, ok := keep[c.key()]; ok {
			pp.kept = append(pp.kept, Finding{Owner: p.Owner, Object: c.path, Message: "kept: " + why})
			continue
		}
		targets = append(targets, dropTarget{owner: p.Owner, generation: gen, kind: ChangeDropTable, table: c.table, name: c.table.Name, path: c.path, pruned: true})
	}
	changes, findings := planDrops(s.cfg.Dialect, targets, live)
	pp.changes = changes
	if len(findings) > 0 {
		pp.stop = refusedDrops(findings)
	}
	return pp, nil
}

// stateTable is a table a state row names.
type stateTable struct {
	table sqlb.Table
	// path is the table's path in the encoding.
	path string
}

// key is the table's catalogue name.
func (t stateTable) key() string { return catalog.Key(t.table.Schema, t.table.Name) }

// pruneCandidates is every table owner's state rows name as its own, once
// each, sorted by path: the tables it may have made. An owner with no state
// row is refused, since nothing it made can be told from anyone else's.
func pruneCandidates(owner string, states []stateRow) ([]stateTable, error) {
	found := false
	byPath := map[string]stateTable{}
	for _, st := range states {
		if st.owner != owner {
			continue
		}
		found = true
		tables, err := ownTables(st.state)
		if err != nil {
			return nil, fmt.Errorf("migrate: %s's state row %s: %w", owner, st.name, err)
		}
		for _, t := range tables {
			byPath[t.path] = t
		}
	}
	if !found {
		return nil, fmt.Errorf("%w: %s: the ledger records no state of this owner, so nothing it made can be told from anyone else's; prune drops only what a recorded state names", ErrRefused, owner)
	}
	out := make([]stateTable, 0, len(byPath))
	for _, t := range byPath {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b stateTable) int { return strings.Compare(a.path, b.path) })
	return out, nil
}

// keptTables is every table the prune of owner keeps, by catalogue name,
// with why: one a current contribution declares, extends, retires or renamed
// from, and one another owner's last state names as its own.
func keptTables(owners []owned, owner string, states []stateRow) map[string]string {
	keep := map[string]string{}
	add := func(key, why string) {
		if _, ok := keep[key]; !ok {
			keep[key] = why
		}
	}
	for _, o := range owners {
		for _, t := range o.tables {
			add(catalog.Key(t.desc.Schema, t.desc.Name), o.c.Owner+" declares it")
		}
		for _, t := range o.extends {
			add(catalog.Key(t.desc.Schema, t.desc.Name), o.c.Owner+" extends it")
		}
		for _, r := range o.c.Retired {
			if r.kind == kindTable {
				add(catalog.Key(r.table.Schema, r.table.Name), o.c.Owner+" retires it, so Auto drops it under AllowDrop")
			}
		}
		for _, r := range o.c.Renames {
			if r.kind == kindTable {
				add(catalog.Key(r.table.Schema, r.from), o.c.Owner+" renames it to "+r.table.Name)
			}
		}
	}
	last := map[string]string{}
	for _, st := range states {
		if st.owner != owner {
			last[st.owner] = st.state
		}
	}
	others := make([]string, 0, len(last))
	for o := range last {
		others = append(others, o)
	}
	slices.Sort(others)
	for _, o := range others {
		tables, err := ownTables(last[o])
		if err != nil {
			// A state this release cannot read keeps nothing it might name
			// from being dropped: its every table line is read again below.
			tables = looseTables(last[o])
		}
		for _, t := range tables {
			add(t.key(), "the last state of "+o+" names it as its own")
		}
	}
	return keep
}

// ownTables is every table the state text names as its owner's own: every
// table path a line names, the retired ones included, except a table it
// only extends (`extends true`), which is another owner's.
func ownTables(text string) ([]stateTable, error) {
	if text == "" {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 2 || lines[0] != canonicalHeader || !strings.HasPrefix(lines[1], "engine ") {
		return nil, fmt.Errorf("%w: it starts %q", errBadState, firstLine(text))
	}
	named := map[string]stateTable{}
	extended := map[string]bool{}
	for i, line := range lines[2:] {
		prefixes, field, _, err := splitPath(line)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", errBadState, i+3, err)
		}
		t, ok, err := tableOf(prefixes)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", errBadState, i+3, err)
		}
		if !ok {
			continue
		}
		named[t.path] = t
		if field == "extends" && prefixes[len(prefixes)-1] == t.path {
			extended[t.path] = true
		}
	}
	var out []stateTable
	for p, t := range named {
		if !extended[p] {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b stateTable) int { return strings.Compare(a.path, b.path) })
	return out, nil
}

// looseTables is every table path a text names, read line by line with
// whatever lines read, for a state ownTables refuses: what keeps a table
// another owner may own from being dropped is better too much than too
// little.
func looseTables(text string) []stateTable {
	var out []stateTable
	for _, line := range strings.Split(text, "\n") {
		if prefixes, _, _, err := splitPath(line); err == nil {
			if t, ok, err := tableOf(prefixes); err == nil && ok {
				out = append(out, t)
			}
		}
	}
	return out
}

// tableOf is the table a line's paths are in: its schema segment, when the
// first is one, and its table segment; false for a statement's or step's
// line, which is in no table.
func tableOf(prefixes []string) (stateTable, bool, error) {
	var schemaName string
	for _, p := range prefixes {
		word, name := lastSegment(p)
		switch word {
		case "schema":
			n, err := strconv.Unquote(name)
			if err != nil {
				return stateTable{}, false, fmt.Errorf("a schema name that is not quoted: %q", name)
			}
			schemaName = n
		case "table":
			n, err := strconv.Unquote(name)
			if err != nil {
				return stateTable{}, false, fmt.Errorf("a table name that is not quoted: %q", name)
			}
			return stateTable{table: sqlb.Table{Schema: schemaName, Name: n}, path: p}, true, nil
		default:
			return stateTable{}, false, nil
		}
	}
	return stateTable{}, false, nil
}

// lastSegment is a path's last segment's word and name: `schema "app"
// table "orders"` is table and "orders", quoted.
func lastSegment(path string) (word, name string) {
	rest := path
	for {
		w, after, _ := strings.Cut(rest, " ")
		n, after2, err := segmentName(after)
		if err != nil || after2 == "" {
			return w, n
		}
		rest = after2
	}
}

// stateRow is one state row of the ledger: its owner, its name and its
// encoding.
type stateRow struct {
	owner, name, state string
}

// states is every state row of the ledger, by seq: none for a ledger with no
// table, or one no release has upgraded and so with no state column.
func (l Ledger) states(ctx context.Context, q execQuerier) ([]stateRow, error) {
	exists, err := l.exists(ctx, q)
	if err != nil || !exists {
		return nil, err
	}
	present, err := l.presentColumns(ctx, q)
	if err != nil || !present[colState] {
		return nil, err
	}
	d := l.dialect
	query := "SELECT " + d.QuoteIdent(colOwner) + ", " + d.QuoteIdent(colName) + ", " + d.QuoteIdent(colState) +
		" FROM " + l.relation().Qualified(d) + " WHERE " + d.QuoteIdent(colKind) + " = " + d.Placeholder(1) +
		" ORDER BY " + d.QuoteIdent(colSeq)
	rows, err := q.QueryContext(ctx, query, string(RowState))
	if err != nil {
		return nil, fmt.Errorf("migrate: reading the state rows of the ledger %s: %w", l.label(), err)
	}
	var out []stateRow
	for rows.Next() {
		var r stateRow
		var state sql.NullString
		if err := rows.Scan(&r.owner, &r.name, &state); err != nil {
			return nil, errors.Join(fmt.Errorf("migrate: reading the state rows of the ledger %s: %w", l.label(), err), rows.Close())
		}
		r.state = state.String
		out = append(out, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("migrate: reading the state rows of the ledger %s: %w", l.label(), err)
	}
	return out, nil
}

// extensionDrops is the change that drops each extension a run created
// (an extension row of the app's) that the database still has and nothing
// declares or requires, sorted by name.
func (s *session) extensionDrops(rows []AppliedMigration, live map[string]catalog.Extension) ([]change, error) {
	needed := map[string]bool{}
	for _, x := range s.cfg.Extensions {
		needed[x.Name] = true
	}
	for _, o := range s.owners {
		for _, r := range o.c.Requires {
			needed[r] = true
		}
	}
	var names []string
	for _, r := range rows {
		name, ok := strings.CutPrefix(r.Name, extensionRowName(""))
		if r.Owner != appOwner || r.Kind != RowExtension || !ok {
			continue
		}
		if _, have := live[name]; have && !needed[name] && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	out := make([]change, 0, len(names))
	for _, name := range names {
		script, err := pg.DropExtension(pg.Extension{Name: name}).Build()
		if err != nil {
			return nil, fmt.Errorf("migrate: %s: %w", extensionPath(name), err)
		}
		out = append(out, change{
			owner: appOwner, kind: RowChange, changeKind: ChangeDropExtension, path: extensionPath(name),
			effect: EffectBreaking, detail: ChangeDropExtension.String() + ", pruned; version " + live[name].Version, script: script,
			moved: extensionIs(name, false),
		})
	}
	return out, nil
}
