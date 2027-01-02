package migrate

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The drop phase is the end of a run (spec D3: "retired drops last"): every
// object an owner retired (Contribution.Retired) that the database still has
// is dropped under Config.AllowDrop, and every index and constraint retired
// Always without it, after every owner's other changes,
// so a drop never runs before the change of another owner that stops using
// what it drops. It is planned from one snapshot of the catalogue, over every
// owner the run did not leave as a newer release made it, and is pure, as
// the diff is:
//
//   - Order: constraints first, then indexes, then columns, then tables,
//     each kind by table and name, a generated column before what it is
//     computed from, and a table only after every retired table
//     whose foreign key references it (reverse foreign-key order), so a drop
//     finds nothing an earlier one of the phase removes still in its way.
//   - Never CASCADE. A drop is refused while an object it does not drop
//     itself depends on what it drops, read from pg_depend by the catalogue
//     (catalog.Dependent), each named: for a table, a view on it or a foreign
//     key from another table; for a column, a view, an index, a check or a
//     foreign key using it, whose silent loss (an index on (a, b) when b is
//     dropped) is what never cascading prevents; for a unique index or
//     UNIQUE constraint, a foreign key referencing its columns, which needs
//     it. A dependent an earlier drop of the phase removes, or that belongs to
//     the table being dropped, does not refuse: retiring an index with the
//     column it is on drops both.
//   - Any refusal means no drop runs (refusedDrops), since a drop cannot be
//     undone and a half-dropped set is harder to reason about than none.
//   - On SQLite a retired foreign key or UNIQUE constraint whose rebuild cannot
//     be made waits instead (mayStay), reported, and the other drops run.
//   - A retired object the database does not have is nothing to do and no
//     finding; one it has that the run may not drop is the diff's report.
//
// Each drop is a change of its own, breaking, recorded under the owner that
// retired the object. A table's or column's drop says the table's estimated
// rows (reltuples), for whoever reads the plan; it decides nothing. An index
// is dropped by a plain DROP INDEX in the change's transaction, a brief lock
// on the table under the change's lock_timeout, unless its retirement says
// Concurrently, which makes it DROP INDEX CONCURRENTLY, run alone on
// Config.Direct. SQLite drops through sqliteChange (plan_sqlite.go), with its
// own checks, since its catalogue reads no dependents. MySQL drops through
// mysqlChange (plan_mysql.go), its dependents put together by the catalogue
// from view_table_usage and its keys, since MySQL has no pg_depend: a view
// is on the table as a whole, so it refuses the drop of any column, since
// MySQL names no column a view uses and a dropped one leaves it broken.

// dropTarget is one retired object a run may drop.
type dropTarget struct {
	owner      string
	generation int64
	kind       ChangeKind
	// table is the table the object is on, or the retired table itself, as
	// the retirement names it.
	table sqlb.Table
	// name is the object's name, the table's own for a table.
	name string
	// path is the retirement's path, as the encoding writes it.
	path string
	// concurrently is an index whose drop runs CONCURRENTLY.
	concurrently bool
	// always is an index or a constraint every run drops, Config.AllowDrop or
	// not (Retirement.Always), and all whether this run drops everything
	// retired.
	always, all bool
	// on is the owner's declared table the object is on, for a SQLite drop
	// that rebuilds it; zero for a retired table, and for a table the owner
	// does not declare.
	on ownedTable
	// shared is the table the object is on when several owners of a SQLite
	// run declare or extend it, which a rebuild makes from every owner's
	// declaration (plan_sqlite_shared.go); nil otherwise.
	shared *sharedTable
	// pending is every column and check the run's owners retired on the
	// table: what a SQLite rebuild for one drop carries for the drops after
	// it (plan_sqlite_carry.go).
	pending carriedNames
	// own is what of pending the target's own owner retired, whose foreign
	// keys a SQLite rebuild for this drop leaves out too when the run drops
	// them (goesWith, droppable).
	own carriedNames
	// pruned is a table Prune drops: one its owner's recorded states name
	// and no contribution declares, rather than one an owner retired.
	pruned bool
}

// why is the reason a drop's detail and refusal give: "retired" for an
// object an owner retired, "pruned" for a table Prune drops.
func (t dropTarget) why() string {
	if t.pruned {
		return "pruned"
	}
	return "retired"
}

// dropKinds is the change that drops each kind of retired object, and
// dropRank the order the kinds drop in.
var (
	dropKinds = map[objectKind]ChangeKind{
		kindConstraint: ChangeDropConstraint, kindIndex: ChangeDropIndex, kindColumn: ChangeDropColumn, kindTable: ChangeDropTable,
	}
	dropRank = map[ChangeKind]int{ChangeDropConstraint: 0, ChangeDropIndex: 1, ChangeDropColumn: 2, ChangeDropTable: 3}
)

// retiredTargets is every retirement of owners as a drop target, once each:
// an object retired twice is dropped CONCURRENTLY, or Always, when either says
// so.
func retiredTargets(owners []owned) []dropTarget {
	var out []dropTarget
	at := map[string]int{}
	for _, o := range owners {
		for _, r := range o.c.Retired {
			t := dropTarget{
				owner: o.c.Owner, generation: int64(o.c.Generation), kind: dropKinds[r.kind],
				table: r.table, name: r.name, path: retirementPath(r), concurrently: r.concurrently, always: r.always,
			}
			for _, ot := range o.tables {
				if r.kind != kindTable && ot.desc.Schema == r.table.Schema && ot.desc.Name == r.table.Name {
					t.on = ot
				}
			}
			if i, ok := at[t.path]; ok {
				out[i].concurrently = out[i].concurrently || t.concurrently
				out[i].always = out[i].always || t.always
				continue
			}
			at[t.path] = len(out)
			out = append(out, t)
		}
	}
	for i, t := range out {
		for _, o := range owners {
			names := o.retiredNames(t.key())
			if o.label == t.owner {
				out[i].own = names
				names = names.relaxing()
			}
			out[i].pending = out[i].pending.and(names)
		}
	}
	return out
}

// dropTables is the catalogue names of the tables the targets are on or are,
// sorted and without repeats: all the drop phase reads.
func dropTables(targets []dropTarget) []string {
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.key())
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// key is the catalogue name of the target's table.
func (t dropTarget) key() string { return catalog.Key(t.table.Schema, t.table.Name) }

// planDrops is the drop phase on dialect d: the changes that drop every
// target the snapshot live holds, in the order they run, and a refusal for
// each that may not be dropped, or a report for one that waits (mayStay). Any
// refusal means none of the changes may run.
func planDrops(d render.Dialect, targets []dropTarget, live catalog.Snapshot) ([]change, []Finding) {
	engine := render.DialectName(d)
	present := make([]dropTarget, 0, len(targets))
	for _, t := range targets {
		if lt, ok := live.Tables[t.key()]; ok && t.presentIn(lt) {
			present = append(present, t)
		}
	}
	gone := dropped{tables: map[string]bool{}, objects: map[string]bool{}}
	var changes []change
	var findings []Finding
	// On SQLite a rebuild writes the whole table, so each drop is planned
	// from the table as the drops before it leave it.
	left := map[string]catalog.Table{}
	// A key something refers to is tried again after every other drop, which
	// may take the reference away.
	queue := dropOrder(present, live)
	for i, again := 0, len(queue); i < len(queue); i++ {
		t := queue[i]
		if f, ok := notMade(t.kind, engine, t.owner, t.path, t.why()); ok {
			findings = append(findings, f)
			continue
		}
		lt := live.Tables[t.key()]
		if after, ok := left[t.key()]; ok {
			lt = after
			if !t.presentIn(lt) {
				// A foreign key an earlier rebuild of the table left out.
				continue
			}
			if t.shared != nil {
				shared := *t.shared
				shared.live = after
				t.shared = &shared
			}
		}
		var blocking []string
		for _, dep := range t.dependents(lt, engine) {
			if !gone.covers(dep) {
				blocking = append(blocking, dependentText(dep))
			}
		}
		if t.kind == ChangeDropColumn && engine == render.DialectSQLite {
			// Postgres and MySQL refuse it themselves, naming the column;
			// SQLite's rebuild would write a table that does not build.
			for _, c := range computedFrom(lt, t.name) {
				blocking = append(blocking, "generated column "+quote(c))
			}
		}
		if len(blocking) > 0 {
			remedy := "retire that too, or remove it first"
			if t.pruned {
				remedy = "remove it first, or stop declaring it and prune its owner"
			}
			findings = append(findings, Finding{Owner: t.owner, Object: t.path, Refused: true, Message: fmt.Sprintf(
				"%s: %s depends on it, and a drop never cascades; %s", t.kind, strings.Join(blocking, ", "), remedy)})
			continue
		}
		c, err := t.change(d, lt)
		waits := engine == render.DialectSQLite && t.mayStay(lt)
		if err == nil && engine == render.DialectSQLite {
			if err = t.referred(lt, live, left); err != nil && i < again {
				queue = append(queue, t)
				continue
			}
			waits = true
		}
		if err != nil && waits {
			findings = append(findings, Finding{Owner: t.owner, Object: t.path, Message: fmt.Sprintf("%s waits, and it is left in place: %v; once that is not so, the next run drops it", t.kind, err)})
			continue
		}
		if err != nil {
			findings = append(findings, Finding{Owner: t.owner, Object: t.path, Refused: true, Message: fmt.Sprintf("%s: the drop does not build: %v", t.kind, err)})
			continue
		}
		changes = append(changes, c)
		gone.add(t, lt)
		if engine == render.DialectSQLite {
			after := afterDrop(t, lt)
			if c.rebuild != nil {
				after = withoutForeignKeys(after, c.rebuild.drops)
			}
			if t.kind == ChangeDropTable {
				after = catalog.Table{Schema: lt.Schema, Name: lt.Name}
			}
			left[t.key()] = after
		}
	}
	return changes, findings
}

// mayStay reports whether a drop SQLite cannot make is left for a later run
// instead of refused: that of a retired foreign key or UNIQUE constraint of
// lt. Before contrib/migrate 0.1.41 neither was found by its name on SQLite, so
// both stayed under AllowDrop and the run went on. A database it left so
// has to start with nothing but the library changed, and nothing is lost by the
// constraint staying. A retired check or column was always found, and refuses.
func (t dropTarget) mayStay(lt catalog.Table) bool {
	return (t.kind == ChangeDropConstraint || t.kind == ChangeDropIndex) && uniqueNamed(lt, t.name) != nil ||
		t.kind == ChangeDropConstraint && slices.ContainsFunc(lt.ForeignKeys, func(fk schema.ForeignKey) bool { return fk.Name == t.name })
}

// referred is the error naming the foreign keys the drop of the SQLite target,
// a UNIQUE constraint or a unique index, would leave with no key of lt to refer
// to: every write of their tables would fail with a foreign key mismatch, and
// so would lt's rebuild. One that no key serves as it is stands in the way of
// nothing. Nil when there is none. live has the tables that refer to lt, and left those the drops
// before this one changed.
func (t dropTarget) referred(lt catalog.Table, live catalog.Snapshot, left map[string]catalog.Table) error {
	if t.kind != ChangeDropConstraint && t.kind != ChangeDropIndex {
		return nil
	}
	after := afterDrop(t, lt)
	var by []string
	for _, key := range sortedKeys(live.Tables) {
		other := live.Tables[key]
		if l, ok := left[key]; ok {
			other = l
		}
		if other.Name == lt.Name {
			other = lt
		}
		for _, fk := range other.ForeignKeys {
			if !refersTo(fk, lt.Name) || !serves(lt, fk.RefColumns) || serves(after, fk.RefColumns) {
				continue
			}
			name := "a foreign key"
			if fk.Name != "" {
				name = "foreign key " + quote(fk.Name)
			}
			if s := fmt.Sprintf("%s %s of table %s", name, cols(fk.Columns), quote(other.Name)); !slices.Contains(by, s) {
				by = append(by, s)
			}
		}
	}
	if len(by) == 0 {
		return nil
	}
	return fmt.Errorf("%s refers to it", strings.Join(by, " and "))
}

// serves reports whether a foreign key can refer to the columns of the SQLite
// table lt: they are its primary key, or a unique index's that is not partial
// and compares each as its column does, in any order.
func serves(lt catalog.Table, columns []string) bool {
	same := func(key, collations []string) bool {
		if slices.ContainsFunc(collations, func(c string) bool { return c != "" }) {
			return false
		}
		sorted := func(names []string) []string {
			out := make([]string, len(names))
			for i, n := range names {
				out[i] = strings.ToLower(n)
			}
			slices.Sort(out)
			return out
		}
		return slices.Equal(sorted(key), sorted(columns))
	}
	return same(lt.PrimaryKey, lt.PrimaryKeyCollations) || slices.ContainsFunc(lt.Indexes, func(ix schema.Index) bool {
		return ix.Unique && ix.Where == "" && same(ix.Columns, ix.Collations)
	})
}

// refersTo reports whether the SQLite foreign key fk refers to table: a pragma
// says its name as the CREATE TABLE has it, in any letters, and the files with
// the schema.
func refersTo(fk schema.ForeignKey, table string) bool {
	return strings.EqualFold(strings.TrimPrefix(fk.RefTable, "main."), table)
}

// presentIn reports whether the live table lt, the target's table, has the
// target: the table itself, a column, an index of either list, an invalid one
// or a UNIQUE constraint's, or a foreign key, check or unique index of the
// constraint's name.
func (t dropTarget) presentIn(lt catalog.Table) bool {
	named := func(n string) bool { return n == t.name }
	switch t.kind {
	case ChangeDropTable:
		return true
	case ChangeDropColumn:
		return slices.ContainsFunc(lt.Columns, func(c catalog.Column) bool { return named(c.Name) })
	case ChangeDropIndex:
		return liveIndexNamed(lt, t.name) || uniqueNamed(lt, t.name) != nil
	}
	_, unique := uniqueIndex(lt, t.name)
	return unique || uniqueNamed(lt, t.name) != nil ||
		slices.ContainsFunc(lt.ForeignKeys, func(fk schema.ForeignKey) bool { return named(fk.Name) }) ||
		slices.ContainsFunc(lt.Checks, func(c schema.Check) bool { return named(c.Name) })
}

// liveIndexNamed reports whether lt has an index named name, plain, engine
// or invalid.
func liveIndexNamed(lt catalog.Table, name string) bool {
	return slices.ContainsFunc(lt.Indexes, func(ix schema.Index) bool { return ix.Name == name }) ||
		slices.ContainsFunc(lt.EngineIndexes, func(ix schema.EngineIndexRef) bool { return ix.Name == name }) ||
		slices.ContainsFunc(lt.InvalidIndexes, func(ix catalog.InvalidIndex) bool { return ix.Name == name })
}

// uniqueIndex is lt's unique plain index named name, a CREATE UNIQUE INDEX
// or the index behind a UNIQUE constraint, and whether it has one.
func uniqueIndex(lt catalog.Table, name string) (schema.Index, bool) {
	i := slices.IndexFunc(lt.Indexes, func(ix schema.Index) bool { return ix.Unique && ix.Name == name })
	if i < 0 {
		return schema.Index{}, false
	}
	return lt.Indexes[i], true
}

// columnsByDepth orders two retired columns of one table: a generated column
// before the columns it is computed from (generatedDepth), which every engine
// refuses to drop while it is there.
func columnsByDepth(a, b dropTarget, live catalog.Snapshot) int {
	if a.kind != ChangeDropColumn || b.kind != ChangeDropColumn || a.key() != b.key() {
		return 0
	}
	return byDepth(live.Tables[a.key()], a.name, b.name)
}

// dropOrder is targets in the order they drop: by kind (dropRank), then by
// table and name, a generated column before the columns it is computed from,
// with each table after every other target table whose
// foreign key references it, so a child is dropped before its parent. A cycle
// is broken at the first table by name, whose drop the dependents check then
// refuses unless a retired constraint of the cycle went first.
func dropOrder(targets []dropTarget, live catalog.Snapshot) []dropTarget {
	out := slices.Clone(targets)
	slices.SortFunc(out, func(a, b dropTarget) int {
		return cmp.Or(cmp.Compare(dropRank[a.kind], dropRank[b.kind]), strings.Compare(a.key(), b.key()), columnsByDepth(a, b, live), strings.Compare(a.name, b.name))
	})
	first := slices.IndexFunc(out, func(t dropTarget) bool { return t.kind == ChangeDropTable })
	if first < 0 {
		return out
	}
	tables := out[first:]
	ordered := make([]dropTarget, 0, len(tables))
	for len(tables) > 0 {
		next := 0
		for i, t := range tables {
			if !referencedByAnother(t, tables, live) {
				next = i
				break
			}
		}
		ordered = append(ordered, tables[next])
		tables = slices.Delete(slices.Clone(tables), next, next+1)
	}
	return append(out[:first:first], ordered...)
}

// referencedByAnother reports whether a live foreign key of another of the
// tables references t, so t must wait for it.
func referencedByAnother(t dropTarget, tables []dropTarget, live catalog.Snapshot) bool {
	lt := live.Tables[t.key()]
	self := catalog.Key(lt.Schema, lt.Name)
	for _, other := range tables {
		if other.key() == t.key() {
			continue
		}
		for _, fk := range live.Tables[other.key()].ForeignKeys {
			if fk.RefTable == self {
				return true
			}
		}
	}
	return false
}

// dependents is what in lt's catalogue depends on the target, before the
// drops of the phase are counted (dropped.covers): for a table, everything
// that is not the table's own; for a column, everything using it; for a
// unique index or UNIQUE constraint, the foreign keys that reference one of
// its columns, from another table or the table itself. A plain index, a
// foreign key and a check have nothing depending on them.
func (t dropTarget) dependents(lt catalog.Table, engine string) []catalog.Dependent {
	self := catalog.Key(lt.Schema, lt.Name)
	var out []catalog.Dependent
	for _, d := range lt.Dependents {
		var depends bool
		switch t.kind {
		case ChangeDropTable:
			depends = d.Table != self
		case ChangeDropColumn:
			// MySQL does not say which columns a view or an expression
			// index uses, so one on the table as a whole may use any.
			depends = d.Column == t.name || engine == render.DialectMySQL && d.Column == ""
		default:
			if engine == render.DialectSQLite {
				// It waits for them instead (referred).
				continue
			}
			ix, unique := uniqueIndex(lt, t.name)
			depends = unique && d.Kind == catalog.DependentForeignKey && slices.Contains(ix.Columns, d.Column) && !outgoing(lt, self, d)
		}
		if depends && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// outgoing reports whether the foreign-key dependent d is one of lt's own
// keys to another table, which depends on its own column without needing
// any index of lt.
func outgoing(lt catalog.Table, self string, d catalog.Dependent) bool {
	if d.Table != self {
		return false
	}
	return slices.ContainsFunc(lt.ForeignKeys, func(fk schema.ForeignKey) bool { return fk.Name == d.Name && fk.RefTable != self })
}

// dependentText names a dependent in a refusal: a view by its name, anything
// else by its kind, name and table.
func dependentText(d catalog.Dependent) string {
	if d.Kind == catalog.DependentView {
		return fmt.Sprintf("view %s", d.Table)
	}
	return fmt.Sprintf("%s %q on %s", d.Kind, d.Name, d.Table)
}

// dropped is what the drops planned so far remove: whole tables, and indexes
// and constraints by table and name.
type dropped struct {
	tables, objects map[string]bool
}

// add counts target t, on or being the live table lt, as dropped.
func (g dropped) add(t dropTarget, lt catalog.Table) {
	self := catalog.Key(lt.Schema, lt.Name)
	switch t.kind {
	case ChangeDropTable:
		g.tables[self] = true
	case ChangeDropIndex, ChangeDropConstraint:
		g.objects[self+" "+t.name] = true
	}
}

// covers reports whether a drop planned earlier removes the dependent d.
func (g dropped) covers(d catalog.Dependent) bool {
	return g.tables[d.Table] || g.objects[d.Table+" "+d.Name]
}

// change is the change that drops the target from lt, on Postgres, or on
// SQLite through sqliteChange.
func (t dropTarget) change(d render.Dialect, lt catalog.Table) (change, error) {
	switch render.DialectName(d) {
	case render.DialectSQLite:
		return t.sqliteChange(d, lt)
	case render.DialectMySQL:
		return t.mysqlChange(d, lt)
	}
	var script ddl.Script
	var err error
	detail := t.kind.String()
	switch t.kind {
	case ChangeDropTable:
		script, err = pg.DropTable(t.table).Build()
		detail += ", " + t.why() + "; " + rowsText(lt.EstimatedRows)
	case ChangeDropColumn:
		script, err = pg.AlterTable(t.table).Action(ddl.DropColumn(sqlb.Col[any](t.table, t.name))).Build()
		detail += ", " + t.why() + "; the table holds " + rowsText(lt.EstimatedRows)
	case ChangeDropIndex:
		if uniqueNamed(lt, t.name) != nil {
			// Postgres drops a constraint's index only with it.
			script, err = pg.AlterTable(t.table).Clause(pg.DropConstraint(pg.TableConstraint{Table: t.table, Name: t.name})).Build()
			detail += ", " + t.why() + ", with the UNIQUE constraint it is of"
			break
		}
		s := pg.DropIndex(pg.Index{Schema: t.table.Schema, Name: t.name})
		if t.concurrently {
			s = s.Concurrently()
			detail += ", concurrently"
		}
		script, err = s.Build()
		detail += ", " + t.why()
	case ChangeDropConstraint:
		script, err = pg.AlterTable(t.table).Clause(pg.DropConstraint(pg.TableConstraint{Table: t.table, Name: t.name})).Build()
		detail += ", " + t.why() + " " + constraintWord(lt, t.name)
	default:
		return change{}, fmt.Errorf("migrate: %s is not a drop", t.kind)
	}
	if err != nil {
		return change{}, err
	}
	return change{
		owner: t.owner, kind: RowChange, changeKind: t.kind, path: t.path, table: t.table.Qualified(d),
		effect: EffectBreaking, generation: t.generation, detail: detail, script: script,
	}, nil
}

// estimateNotRead is the row estimate of a table a versioned diff planned
// from its migration files, where no catalogue was read.
const estimateNotRead = -2

// rowsText is a table's estimated row count for a drop's detail.
func rowsText(estimate int64) string {
	switch {
	case estimate == estimateNotRead:
		return "no row estimate, planned from migration files without the database"
	case estimate < 0:
		return "no row estimate, the table was never analysed"
	}
	return fmt.Sprintf("about %d rows, estimated", estimate)
}

// constraintWord is what kind of constraint lt holds under name, for a
// drop's detail.
func constraintWord(lt catalog.Table, name string) string {
	switch {
	case slices.ContainsFunc(lt.ForeignKeys, func(fk schema.ForeignKey) bool { return fk.Name == name }):
		return "foreign key"
	case slices.ContainsFunc(lt.Checks, func(c schema.Check) bool { return c.Name == name }):
		return "check"
	}
	return "unique constraint"
}

// dropPhase is the drop phase as one snapshot planned it.
type dropPhase struct {
	// at is where the ledger stood when the phase was planned.
	at fingerprint
	// changes are the drops, in the order they run.
	changes []change
	// findings are the refusals, any of which means none of the changes run,
	// and the drops that wait (mayStay).
	findings []Finding
	// stop is the error the run stops with, refusedDrops, nil when the
	// drops may run.
	stop error
}

// beside is p as a read-only call reports it while an owner of plans has
// hand-written migrations pending: its refusals are judged again once they ran
// (afterMigrations), as Auto plans the drops after them.
func (p dropPhase) beside(plans []ownerPlan) dropPhase {
	if !slices.ContainsFunc(plans, func(o ownerPlan) bool { return len(o.migrations) > 0 }) {
		return p
	}
	p.findings, p.stop = afterMigrations(p.findings), nil
	if refused := onlyRefused(p.findings); len(refused) > 0 {
		p.stop = refusedDrops(refused)
	}
	return p
}

// current is the owners of plans this release is not older for: the ones
// whose retirements the drop phase drops.
func current(plans []ownerPlan) []owned {
	var out []owned
	for _, p := range plans {
		if !p.older {
			out = append(out, p.o)
		}
	}
	return out
}

// toDrop is what the run may drop for owners: their retirements under
// Config.AllowDrop, and without it the ones retired Always. With none the
// phase reads nothing and opens no snapshot.
func (s *session) toDrop(owners []owned) []dropTarget {
	targets := retiredTargets(owners)
	if !s.cfg.AllowDrop {
		return slices.DeleteFunc(targets, func(t dropTarget) bool { return !t.always })
	}
	for i := range targets {
		targets[i].all = true
	}
	return targets
}

// dropPlan plans the drop phase for owners from what q sees: nothing unless an
// owner retired something the run may drop (toDrop).
func (s *session) dropPlan(ctx context.Context, src source, owners []owned) (dropPhase, error) {
	targets := s.toDrop(owners)
	if len(targets) == 0 {
		return dropPhase{}, nil
	}
	rows, err := src.applied(ctx)
	if err != nil {
		return dropPhase{}, err
	}
	names := dropTables(targets)
	if render.DialectName(s.cfg.Dialect) == render.DialectSQLite {
		for _, t := range targets {
			if t.kind != ChangeDropConstraint && t.kind != ChangeDropIndex {
				continue
			}
			more, err := src.referencing(ctx, t.table.Name)
			if err != nil {
				return dropPhase{}, err
			}
			names = append(names, more...)
		}
		slices.Sort(names)
		names = slices.Compact(names)
	}
	live, err := src.read(ctx, names)
	if err != nil {
		return dropPhase{}, fmt.Errorf("migrate: reading the catalogue for the drops: %w", err)
	}
	for i, t := range targets {
		for _, o := range s.owners {
			if o.c.Owner != t.owner {
				continue
			}
			if st, ok := sharedTables(render.DialectName(s.cfg.Dialect), s.owners, o, live)[t.key()]; ok {
				targets[i].shared = &st
			}
		}
	}
	changes, findings := planDrops(s.cfg.Dialect, targets, live)
	findings = append(findings, s.withoutDirect(changes)...)
	p := dropPhase{at: fingerprintOf(rows), changes: changes, findings: findings}
	if refused := onlyRefused(findings); len(refused) > 0 {
		p.stop = refusedDrops(refused)
	}
	return p, nil
}

// onlyRefused is the findings that refuse.
func onlyRefused(findings []Finding) []Finding {
	return slices.DeleteFunc(slices.Clone(findings), func(f Finding) bool { return !f.Refused })
}

// applyDrops is the drop phase of a run under the lock: planned, then applied
// a change at a time, and planned again when the ledger moved since the plan,
// as an owner's changes are. A refusal stops the run before any drop; a drop
// that fails stops it with its error, every drop before it applied and
// recorded.
func (s *session) applyDrops(ctx context.Context, res *Result, owners []owned) error {
	if len(s.toDrop(owners)) == 0 {
		return nil
	}
	again := s.runner.replans()
planning:
	for {
		var p dropPhase
		err := s.snapshot(ctx, func(q execQuerier) (err error) {
			p, err = s.dropPlan(ctx, s.live(q), owners)
			return err
		})
		if err != nil {
			return err
		}
		if p.stop != nil {
			s.found(ctx, res, p.findings)
			return p.stop
		}
		at := p.at
		for _, c := range p.changes {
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
			applied := c.export()
			res.Applied = append(res.Applied, applied)
			s.report.applied(ctx, applied)
		}
		s.found(ctx, res, p.findings)
		return nil
	}
}

// into adds what the drop phase holds for st's owner to st: its drops to
// Pending, its refusals to Findings, and, when nothing else refused for the
// owner, the drops' refusal as its Refusal.
func (p dropPhase) into(st *OwnerStatus) {
	var refused []Finding
	for _, c := range p.changes {
		if c.owner == st.Owner {
			st.Pending = append(st.Pending, c.export())
		}
	}
	for _, f := range p.findings {
		if f.Owner == st.Owner {
			st.Findings = append(st.Findings, f)
			refused = append(refused, f)
		}
	}
	refused = onlyRefused(refused)
	if len(refused) > 0 && st.Refusal == nil {
		st.Refusal = refusedDrops(refused)
	}
}

// refusedDrops is ErrRefused for the drop phase, with every refusal it
// holds, across owners: nothing was dropped. Known before the run's first change,
// nothing was changed either; else every owner's other changes are applied.
type refusedDrops []Finding

// Error lists each refusal on a line of its own, by owner and object.
func (e refusedDrops) Error() string {
	var b strings.Builder
	b.WriteString("migrate: refused, nothing dropped:")
	for _, f := range e {
		b.WriteString("\n  ")
		b.WriteString(f.Owner)
		b.WriteString(": ")
		b.WriteString(f.Object)
		b.WriteString(": ")
		b.WriteString(f.Message)
	}
	return b.String()
}

// Unwrap makes the error ErrRefused and every sentinel a refusal carries,
// ErrNotInPhase1 and ErrPoolerNeedsDirect among them.
func (e refusedDrops) Unwrap() []error {
	out := []error{ErrRefused}
	for _, f := range e {
		if f.Err != nil {
			out = append(out, f.Err)
		}
	}
	return out
}
