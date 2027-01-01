package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// SQLite's ALTER TABLE adds a column (within limits), renames a table or a
// column, and drops a column no key, index or check uses. Every other change
// to a table is the rebuild SQLite's documentation gives (spec 7.5), which
// sqlite.Rebuild writes: the declared table is created under a temporary
// name, the rows are copied, the old table is dropped and the new one renamed
// into its place, then the indexes the declaration carries are built. A
// rebuild makes the table exactly what its CREATE TABLE declares, so one
// rebuild brings every difference of the table at once, and the planner
// makes at most one per table and plan: every difference that needs it, a
// default, a nullability, a type, a foreign key, a check, a check renamed, a
// column SQLite's ADD COLUMN cannot add, is folded into it, and so is every
// other change the table would have had in the plan, an index added or
// replaced, a column added, which the rebuild makes too. Its kind is the
// first difference's, its detail lists every one, its checks are every
// difference's data check, and it runs after the owner's other changes when
// it adds a foreign key or a check, as a Postgres constraint change does.
//
// A rebuild drops what the declaration does not hold. What an owner retired
// and what another owner of the table declares it carries as the live table
// has it (plan_sqlite_carry.go); for a column, a check, a foreign key or a
// UNIQUE constraint nobody accounts for it is refused, naming it: declare
// it, retire it, or drop it first. A column's
// collation is the same: one the column has and its definition does not
// state (COLLATE NOCASE added by hand or by an older release) would be
// dropped, and every comparison on the column would silently change, so the
// rebuild is refused naming it; declare it with sqlite.ColumnCollate. The
// rebuild carries a CheckCollation for every column it restates, as a MySQL
// MODIFY COLUMN and a Postgres type change do, so the same rebuild written
// into a versioned file, which never read the column, refuses a collation
// given after the file was made with ErrColumnDrifted instead of dropping
// it. Indexes no definition declares, and every view and trigger, are kept
// by the runner, which saves their text from sqlite_master, drops the views
// and triggers before the rebuild (a view naming the table makes the final
// RENAME fail, measured on SQLite 3.50.3) and creates every one of them
// again after it (runner_sqlite.go).

// sqliteRebuildSuffix ends the temporary name a rebuild creates the declared
// table under beside the old one.
const sqliteRebuildSuffix = "_sqlb_new"

// rebuildDifference is one difference of a SQLite table a rebuild makes.
type rebuildDifference struct {
	kind ChangeKind
	// path is the object's path; what says what differs.
	path, what string
	// effect is what the difference does to a release that does not know
	// it.
	effect Effect
	// check is the difference's data check, nil for none.
	check checks
	// nameOnly is true for a constraint's new name and nothing else, which
	// may wait for a later run: every rule and row is as declared without it.
	nameOnly bool
}

// rebuildSpec is what the runner needs to know of a rebuild beyond its
// statements (runner_sqlite.go).
type rebuildSpec struct {
	// table is the rebuilt table's name.
	table string
	// declaredIndexes are the indexes the rebuild builds from the
	// declaration; every other index of the table is saved and created
	// again.
	declaredIndexes []string
	// loses are the columns the rebuild drops on purpose, a retired column
	// under Config.AllowDrop; losing any other is a failure.
	loses []string
	// drops are the paths of the retired foreign keys the rebuild leaves
	// out beside its own object, under Config.AllowDrop or retired Always.
	drops []string
	// adds are the declared columns the live table lacks, set when a data
	// check of the change reads the rows (sqliteAddedColumns).
	adds []RebuildColumn
}

// sqliteAddedColumns is every column of desc the live table lt does not
// list, which a rebuild adds, the ones that are not generated first: a data
// check may name one, a check over it, a key, a foreign key, and the runner
// gives the old table those columns, filled as the declaration fills them,
// before the checks read its rows (addForChecks).
func sqliteAddedColumns(desc schema.Table, lt catalog.Table) []RebuildColumn {
	var plain, generated []RebuildColumn
	for _, c := range desc.Columns {
		if slices.ContainsFunc(lt.Columns, func(l catalog.Column) bool { return l.Name == c.Name }) {
			continue
		}
		add := RebuildColumn{Name: c.Name, Definition: declaredType(render.DialectSQLite, c)}
		if c.Collation != "" {
			add.Definition += " COLLATE " + quoteSQLite(c.Collation)
		}
		if c.Generated.Expr != "" {
			// VIRTUAL whatever the declaration says: ADD COLUMN takes no
			// STORED column, and both read the same.
			add.Definition += " GENERATED ALWAYS AS (" + c.Generated.Expr + ") VIRTUAL"
			generated = append(generated, add)
			continue
		}
		if catalog.HasDefault(c.Default) {
			add.Default = c.Default
		}
		plain = append(plain, add)
	}
	return append(plain, generated...)
}

// needRebuild records a difference of the table being compared that only a
// rebuild makes on SQLite.
func (p *planner) needRebuild(k ChangeKind, path, what string, effect Effect, check checks) {
	p.rebuild = append(p.rebuild, rebuildDifference{kind: k, path: path, what: what, effect: effect, check: check})
}

// needRename is needRebuild for a difference that is a constraint's new name
// and nothing else, from being the name it has.
func (p *planner) needRename(path, from string, check checks) {
	p.rebuild = append(p.rebuild, rebuildDifference{
		kind: ChangeRenameConstraint, path: path, what: fmt.Sprintf("from %q; breaking: a release from before it still uses %q", from, from),
		effect: EffectBreaking, check: check, nameOnly: true,
	})
}

// planSQLiteRebuild ends the comparison of an existing SQLite table: when a
// difference needs a rebuild, the changes planned for the table since
// changesAt and constraintsAt are folded into one rebuild change with it, as
// the top of this file says; with none, the plain changes stay as planned.
func (p *planner) planSQLiteRebuild(t ownedTable, lt catalog.Table, changesAt, constraintsAt int) {
	diffs, collations, replaced := p.rebuild, p.rebuildCollations, p.replacedKeys
	p.rebuild, p.rebuildCollations, p.replacedKeys = nil, nil, nil
	if len(diffs) == 0 {
		return
	}
	mayWait := !slices.ContainsFunc(diffs, func(d rebuildDifference) bool { return !d.nameOnly })
	for _, c := range slices.Concat(p.changes[changesAt:], p.constraintChanges[constraintsAt:]) {
		diffs = append(diffs, rebuildDifference{kind: c.changeKind, path: c.path, what: c.detail, effect: c.effect, check: c.check})
	}
	tp := tablePath(t.desc)
	ct, ok := t.def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	whole := t
	own := p.o.retiredNames(catalog.Key(t.desc.Schema, t.desc.Name))
	carry := own.relaxing()
	alone, constraintsAlone := slices.Clone(p.changes), slices.Clone(p.constraintChanges)
	p.changes, p.constraintChanges = p.changes[:changesAt], p.constraintChanges[:constraintsAt]
	if st, shared := p.o.shared[catalog.Key(t.desc.Schema, t.desc.Name)]; shared {
		sct, desc, slive, carried, why := sharedRebuild(st, p.o.label, p.cfg.Dialect)
		if why != "" {
			p.refuse(tp, fmt.Sprintf("%s needs the table rebuilt: %s", rebuildWhat(diffs), why), nil)
			return
		}
		ct, ok, lt = sct, true, slive
		carry = carry.and(st.carried)
		diffs = append(diffs, carried...)
		whole = ownedTable{def: ct, desc: desc}
	}
	if !ok {
		p.refuse(tp, fmt.Sprintf("%s: the table can be created but not altered: SQLite changes it by rebuilding it from its declaration, which needs sqlite.CreateTable's builder, and this table is a %T", rebuildWhat(diffs), t.def), nil)
		return
	}
	ct, whole.desc = carryLive(ct, whole.desc, lt, carry)
	lost, retired := p.rebuildLoses(whole, lt, collations, replaced, own)
	// kept are the retired foreign keys this run may not drop.
	kept := slices.DeleteFunc(slices.Clone(retired), own.droppable(p.cfg.AllowDrop).goesWith)
	switch {
	case mayWait && (len(lost) > 0 || len(kept) > 0):
		// The names wait, and what else changes the table is as it was
		// planned without a rebuild.
		p.changes, p.constraintChanges = alone, constraintsAlone
		for _, d := range waitingNames(diffs) {
			p.report(d.path, fmt.Sprintf("%s (%s) waits: SQLite makes it by rebuilding the table, %s", d.kind, d.what, whyWaits(lost, kept)))
		}
		return
	case len(lost) > 0:
		p.refuse(tp, fmt.Sprintf("%s needs the table rebuilt from its declaration, which would drop what no definition declares: %s; declare it, or drop it first", rebuildWhat(diffs), strings.Join(lost, ", ")), nil)
		return
	case len(kept) > 0:
		p.refuse(tp, fmt.Sprintf("%s needs the table rebuilt from its declaration, which cannot keep the retired %s; run it with Config.AllowDrop, which drops that with it, or retire that with Always", rebuildWhat(diffs), lostTexts(kept)), nil)
		return
	}
	for _, l := range retired {
		diffs = append(diffs, rebuildDifference{kind: ChangeDropConstraint, path: l.foreignKeyPath(tp), what: "retired", effect: EffectBreaking})
	}
	script, err := sqliteRebuildScript(ct, whole.desc, lt)
	if err != nil {
		p.refuse(tp, fmt.Sprintf("%s: the rebuild does not build: %v", rebuildWhat(diffs), err), nil)
		return
	}
	p.addRebuild(t, ct, whole.desc, lt, diffs, script, replaced, collations)
}

// waitingNames is the differences among diffs that are a name alone.
func waitingNames(diffs []rebuildDifference) []rebuildDifference {
	return slices.DeleteFunc(slices.Clone(diffs), func(d rebuildDifference) bool { return !d.nameOnly })
}

// whyWaits is what a rebuild that a constraint's new name alone asks for
// waits for: lost, which no definition declares and nothing drops, and the
// foreign keys retired and kept, which a run that may drop takes with it.
func whyWaits(lost []string, kept []lostObject) string {
	var why []string
	if len(lost) > 0 {
		why = append(why, fmt.Sprintf("which would drop what no definition declares: %s; declare it, or drop it, and the next run makes the name", strings.Join(lost, ", ")))
	}
	if len(kept) > 0 {
		why = append(why, fmt.Sprintf("which cannot keep the retired %s; a run with Config.AllowDrop makes the name and drops that", lostTexts(kept)))
	}
	return strings.Join(why, "; and ")
}

// rebuildCollationChecks is a CheckCollation for every column a rebuild of
// the table desc describes restates, stating the collation its definition
// states, empty for none: the rebuild writes each column from its
// declaration, so a collation the live column has and the declaration does
// not state is refused, never dropped. A column whose collation the rebuild
// changes, in changing, has a CheckCollationChange instead, and after every
// column's check the duplicate checks of the keys on it. A generated column
// is not checked: it is computed, so a collation it had is one no value was
// written under.
func rebuildCollationChecks(desc schema.Table, changing map[string]collationChange) checks {
	var out, keys checks
	key := catalog.Key(desc.Schema, desc.Name)
	for _, c := range desc.Columns {
		if c.Generated.Expr != "" {
			continue
		}
		if cc, ok := changing[c.Name]; ok {
			out = append(out, collationChangeCheck(key, c.Name, cc.from, cc.to))
			keys = append(keys, collationKeyChecks(desc, c.Name, cc.to)...)
			continue
		}
		out = append(out, collationCheck(key, c.Name, c.Collation))
	}
	return append(out, keys...)
}

// addRebuild appends the rebuild change of t making diffs, with script its
// statements, restated the table it writes (every owner's declaration of a
// shared one), lt the live one and replaced the keys and indexes it leaves
// out: one difference names its own object, several the table.
func (p *planner) addRebuild(t ownedTable, ct *ddl.CreateTableReady[sqliteddl.Dialect], restated schema.Table, lt catalog.Table, diffs []rebuildDifference, script ddl.Script, replaced []string, collations map[string]collationChange) {
	path := tablePath(t.desc)
	if len(diffs) == 1 {
		path = diffs[0].path
	}
	kinds := make([]ChangeKind, len(diffs))
	for i, d := range diffs {
		kinds[i] = d.kind
	}
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: foldedKind(kinds...), path: path, table: ct.Table().Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), script: script, rewrites: true,
		detail:  "rebuilds the table from its declaration: " + rebuildWhat(diffs),
		rebuild: &rebuildSpec{table: ct.Table().Name, declaredIndexes: append(rebuiltIndexes(ct, restated, lt), replaced...)},
	}
	constraint := false
	for _, d := range diffs {
		if d.effect == EffectBreaking {
			ch.effect = EffectBreaking
		}
		if d.kind == ChangeDropConstraint {
			ch.rebuild.drops = append(ch.rebuild.drops, d.path)
		}
		ch.check = append(ch.check, d.check...)
		switch d.kind {
		case ChangeAddForeignKey, ChangeAddCheck, ChangeReplaceCheck:
			constraint = true
		}
	}
	ch.check = append(ch.check, rebuildCollationChecks(restated, collations)...)
	if ch.check.has(CheckViolations, CheckOrphans, CheckDuplicates, CheckCollationDuplicates, CheckCollationOrphans) {
		ch.rebuild.adds = sqliteAddedColumns(restated, lt)
	}
	if constraint {
		p.constraintChanges = append(p.constraintChanges, ch)
		return
	}
	p.changes = append(p.changes, ch)
}

// rebuiltIndexes is every index name a rebuild into ct, described by desc,
// makes the object of: the indexes ct carries, and an index of the live table
// lt with the name of a UNIQUE constraint, which is the same key.
func rebuiltIndexes(ct *ddl.CreateTableReady[sqliteddl.Dialect], desc schema.Table, lt catalog.Table) []string {
	var out []string
	for _, ix := range ct.CarriedIndexes() {
		out = append(out, ix.IndexName())
	}
	for _, ix := range desc.Indexes {
		if ix.Name != "" && !slices.Contains(out, ix.Name) && liveIndexNamed(lt, ix.Name) {
			out = append(out, ix.Name)
		}
	}
	return out
}

// rebuildWhat is the differences a rebuild makes, for its detail and a
// refusal: each kind with its object's path and what differs.
func rebuildWhat(diffs []rebuildDifference) string {
	parts := make([]string, len(diffs))
	for i, d := range diffs {
		parts[i] = fmt.Sprintf("%s %s (%s)", d.kind, d.path, d.what)
	}
	return strings.Join(parts, "; ")
}

// rebuildLoses is what a rebuild of t from its declaration would drop from
// the live table lt: lost, for a message and sorted, what no definition
// declares (a check a rename hint gives the declared one's old name is
// renamed, not lost, nor is a UNIQUE constraint the rebuild replaces, in
// replaced), and retired, the foreign keys the owner retired, own being its
// retirements on the table.
func (p *planner) rebuildLoses(t ownedTable, lt catalog.Table, changing map[string]collationChange, replaced []string, own carriedNames) (lost []string, retired []lostObject) {
	renamed := map[string]bool{}
	for _, c := range t.desc.Checks {
		for _, old := range p.h.renamedFrom[tablePath(t.desc)+" check "+quote(c.Name)] {
			renamed[old] = true
		}
	}
	for _, l := range undeclaredInRebuild(t.desc, lt, p.live.DefaultSchema) {
		_, changed := changing[l.name]
		switch {
		case l.kind == lostCheck && renamed[l.name]:
		case l.kind == lostUnique && l.only(replaced...):
		case l.kind == lostCollation && changed:
			// The definition removed the collation it declared, which
			// is the change the rebuild makes.
		case own.goesWith(l):
			retired = append(retired, l)
		default:
			lost = append(lost, l.text)
		}
	}
	slices.Sort(lost)
	return lost, retired
}

// lostKind is what kind of object a rebuild would lose.
type lostKind uint8

const (
	lostColumn lostKind = iota + 1
	lostCheck
	lostForeignKey
	lostUnique
	lostCollation
)

// lostObject is one object of a live table its declaration lacks, which a
// rebuild from the declaration drops: its kind, its name where the
// catalogue has one, and how a message names it.
type lostObject struct {
	kind       lostKind
	name, text string
	// names are the UNIQUE constraints on one key that go with it, empty for
	// one that has no name.
	names []string
	// columns are the columns a foreign key or UNIQUE constraint is on.
	columns []string
	// expr is a check's text.
	expr string
}

// uses reports whether the lost object is on the column named column, or,
// for a check, whether its text names it (checkNames): a name that only
// holds the column's within it is another column's, and its check is not lost
// with this one.
func (l lostObject) uses(column string) bool {
	return slices.Contains(l.columns, column) || l.kind == lostCheck && checkNames(l.expr, column)
}

// only reports whether every constraint lost with a unique key is one of
// names, and there is one.
func (l lostObject) only(names ...string) bool {
	return len(l.names) > 0 && !slices.ContainsFunc(l.names, func(n string) bool { return n == "" || !slices.Contains(names, n) })
}

// foreignKeyPath is the path of the lost foreign key l on the table at tp, as
// a definition of it has it.
func (l lostObject) foreignKeyPath(tp string) string {
	name := l.name
	if name == "" {
		name = "on " + cols(l.columns)
	}
	return tp + " foreign_key " + quote(name)
}

// lostTexts is how a message names each of ls.
func lostTexts(ls []lostObject) string {
	parts := make([]string, len(ls))
	for i, l := range ls {
		parts[i] = strings.TrimPrefix(l.text, "a ")
	}
	return strings.Join(parts, ", ")
}

// undeclaredInRebuild is every column, check, foreign key and UNIQUE
// constraint of the live table lt that the declaration desc does not hold,
// and every collation a declared column has that its definition does not
// state, in the catalogue's order: what rebuilding lt into desc would drop.
func undeclaredInRebuild(desc schema.Table, lt catalog.Table, defaultSchema string) []lostObject {
	var out []lostObject
	for _, c := range lt.Columns {
		i := slices.IndexFunc(desc.Columns, func(d schema.Column) bool { return d.Name == c.Name })
		switch {
		case i < 0:
			out = append(out, lostObject{kind: lostColumn, name: c.Name, text: "column " + quote(c.Name)})
		case desc.Columns[i].Collation == "" && catalog.HasStatedCollation(c, lt):
			out = append(out, lostObject{kind: lostCollation, name: c.Name, text: "the collation " + c.Collation + " of column " + quote(c.Name), columns: []string{c.Name}})
		}
	}
	for _, c := range lt.Checks {
		switch {
		case c.Name == "":
			out = append(out, lostObject{kind: lostCheck, text: "an unnamed check (" + c.Expr + ")", expr: c.Expr})
		case !slices.ContainsFunc(desc.Checks, func(d schema.Check) bool { return d.Name == c.Name }):
			out = append(out, lostObject{kind: lostCheck, name: c.Name, text: "check " + quote(c.Name), expr: c.Expr})
		}
	}
	for _, g := range lt.ForeignKeys {
		if !slices.ContainsFunc(desc.ForeignKeys, func(fk schema.ForeignKey) bool {
			return slices.Equal(fk.Columns, g.Columns) && catalog.SameReference(fk.RefTable, g.RefTable, defaultSchema)
		}) {
			out = append(out, lostObject{kind: lostForeignKey, name: g.Name, text: fmt.Sprintf("a foreign key %s to %s", cols(g.Columns), g.RefTable), columns: g.Columns})
		}
	}
	for _, li := range lt.Indexes {
		if isSQLiteAutoIndex(li.Name) && !slices.ContainsFunc(desc.Indexes, func(ix schema.Index) bool {
			return sameKey(ix, li, lt)
		}) {
			l := lostObject{kind: lostUnique, text: "a UNIQUE constraint on " + cols(li.Columns), columns: li.Columns}
			for _, u := range uniquesOn(lt, li.Name) {
				l.names = append(l.names, u.Name)
			}
			out = append(out, l)
		}
	}
	return out
}

// sameKey reports whether the declared ix refuses every double the live
// unique index li of lt does.
func sameKey(ix, li schema.Index, lt catalog.Table) bool {
	if !ix.Unique || ix.Where != "" || !slices.Equal(ix.Columns, li.Columns) {
		return false
	}
	d, _ := catalog.KeyCollationDifference(ix.Columns, ix.Collations, li.Collations, lt)
	return d == nil
}

// sqliteRebuildScript is the rebuild of the live table lt into its
// declaration ct, whose description is desc: every declared column the live
// table has is copied by name, the declared type's affinity converting the
// value as SQLite stores it; a column the table lacks takes its default, and
// a generated column is computed.
func sqliteRebuildScript(ct *ddl.CreateTableReady[sqliteddl.Dialect], desc schema.Table, lt catalog.Table) (ddl.Script, error) {
	table := ct.Table()
	live := map[string]bool{}
	for _, c := range lt.Columns {
		live[c.Name] = true
	}
	var copies []sqliteddl.CopyPair
	for _, c := range desc.Columns {
		if c.Generated.Expr != "" || !live[c.Name] {
			continue
		}
		col := sqlb.Col[any](table, c.Name)
		copies = append(copies, sqliteddl.CopyAs(col, col))
	}
	if len(copies) == 0 {
		return nil, errors.New("migrate: no declared column is in the live table, so there is nothing to copy")
	}
	tmp := sqlb.Table{Schema: table.Schema, Name: table.Name + sqliteRebuildSuffix}
	return sqliteddl.Rebuild(table).IntoDeclared(ct, tmp).Copy(copies[0], copies[1:]...).Build()
}

// addSQLiteColumn is the SQLite columnAdder: ALTER TABLE ... ADD COLUMN
// through sqlite.AddColumn, under SQLite's limits on it, which sqlite and ddl
// refuse at Build; a column past them is added by a rebuild.
func addSQLiteColumn(def Table, c schema.Column, d render.Dialect) (ddl.Script, string, error) {
	ct, ok := def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	if !ok {
		return nil, "", errNotAlterable
	}
	spec, with, err := declaredColumn(ct, c.Name)
	if err != nil {
		return nil, "", err
	}
	script, err := sqliteddl.AlterTable(ct.Table()).Clause(sqliteddl.AddColumn(spec, with...)).Build()
	return script, ct.Table().Qualified(d), err
}

// planSQLiteIndex plans an index change on SQLite, where every statement
// runs in the change's one transaction: an index the CREATE TABLE carries is
// built by its own CREATE INDEX, and replaced by DROP INDEX and that build,
// so no temporary name is needed; a UNIQUE constraint is part of the table's
// definition, so adding or changing one is a difference for the rebuild. A
// unique index's rows are checked for duplicates first.
func (p *planner) planSQLiteIndex(c indexChange) {
	ct, ok := c.t.def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	if !ok {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table can be created but not altered: changing an index needs the engine's own CREATE TABLE builder (%s), which carries the index's statement, and this table is a %T", c.kind, c.why, builderName(p.engine), c.t.def), nil)
		return
	}
	table := ct.Table().Qualified(p.cfg.Dialect)
	effect, detail := EffectAdditive, indexDetail(c, false)
	var check checks
	if c.desc != nil && c.desc.Unique {
		// A unique index refuses the writes of a release that does not
		// know it, so it is breaking (Effect's own definition).
		effect, check = EffectBreaking, duplicatesCheck(table, *c.desc)
	} else if c.desc == nil {
		check = uniqueExprCheck(ct, table, c.name)
	}
	var carried ddl.CarriedIndex[sqliteddl.Dialect]
	for _, ix := range ct.CarriedIndexes() {
		if ix != nil && ix.IndexName() == c.name {
			carried = ix
		}
	}
	if carried == nil || c.held != nil {
		if c.kind == ChangeReplaceIndex {
			p.replacedKeys = append(p.replacedKeys, c.name)
		}
		p.needRebuild(c.kind, c.path, c.why, effect, check)
		return
	}
	script, err := carried.BuildIndex(false)
	if err == nil && c.kind == ChangeReplaceIndex {
		var drop ddl.Script
		drop, err = sqliteddl.DropIndex(sqliteddl.Index{Schema: ct.Table().Schema, Name: c.name}).Build()
		script = append(drop, script...)
	}
	if err != nil {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the index does not build: %v", c.kind, c.why, err), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: c.kind, path: c.path, table: table,
		effect: effect, generation: int64(p.o.c.Generation), detail: detail, script: script, check: check,
	})
}

// errNoCarriedIndex is a declared SQLite index its CREATE TABLE does not
// carry, a UNIQUE constraint's: SQLite names that index itself, so it has no
// name to rename.
var errNoCarriedIndex = errors.New("migrate: the CREATE TABLE carries no CREATE INDEX of this name; SQLite names a UNIQUE constraint's index itself, so it is not renamed")

// renameSQLiteIndex renames the index from to the declared index named to on
// SQLite, which has no ALTER INDEX: DROP INDEX of the old name and the
// declared CREATE INDEX, in the change's one transaction, so the table is
// never without it once the change commits.
func renameSQLiteIndex(def Table, from, to string) (ddl.Script, error) {
	ct, ok := def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	if !ok {
		return nil, errNotAlterable
	}
	for _, ix := range ct.CarriedIndexes() {
		if ix == nil || ix.IndexName() != to {
			continue
		}
		drop, err := sqliteddl.DropIndex(sqliteddl.Index{Schema: ct.Table().Schema, Name: from}).Build()
		if err != nil {
			return nil, err
		}
		build, err := ix.BuildIndex(false)
		return append(drop, build...), err
	}
	return nil, errNoCarriedIndex
}

// sqliteChange is the change that drops the target from lt on SQLite. A
// table, an index, and a column nothing else of the table uses are dropped
// by their own statements, each checked after it ran: every view must still
// prepare, since SQLite drops a table a view names, or a column one uses,
// and leaves the view broken; and a table is not dropped while another
// table's foreign key references it, which SQLite would answer by deleting
// its rows or cascading into the other table's. A column a key, an index,
// a foreign key or a check uses, which SQLite's DROP COLUMN refuses, and a
// retired constraint, which only a CREATE TABLE holds, are dropped by rebuilding
// the table from its declaration, with the keys, foreign keys and checks on
// the retired column; it is refused when the owner does not declare the
// table with sqlite.CreateTable or the rebuild would drop anything else the
// declaration lacks, except what the owners account for, the table's other
// retired columns and checks above all, which it carries
// (plan_sqlite_carry.go), each dropped by its own change. A foreign key the
// target's owner retired too, which no rebuild can carry, goes with it.
func (t dropTarget) sqliteChange(d render.Dialect, lt catalog.Table) (change, error) {
	c := change{
		owner: t.owner, kind: RowChange, changeKind: t.kind, path: t.path, table: t.table.Qualified(d),
		effect: EffectBreaking, generation: t.generation, detail: t.kind.String() + ", " + t.why(),
	}
	var err error
	switch {
	case t.kind == ChangeDropTable:
		c.script, err = sqliteddl.DropTable(t.table).Build()
		c.check = notReferenced(t.table.Name)
		c.step, c.checkViews = viewsPrepare, true
	case (t.kind == ChangeDropIndex || t.kind == ChangeDropConstraint) && liveIndexNamed(lt, t.name):
		// A unique index retired as a constraint is an index all the same.
		c.script, err = sqliteddl.DropIndex(sqliteddl.Index{Schema: t.table.Schema, Name: t.name}).Build()
	case t.kind == ChangeDropColumn && !columnInUse(lt, t.name):
		c.script, err = sqliteddl.AlterTable(t.table).Action(ddl.DropColumn(sqlb.Col[any](t.table, t.name))).Build()
		c.step, c.checkViews = viewsPrepare, true
	default:
		return t.sqliteRebuild(d, lt, c)
	}
	return c, err
}

// sqliteRebuild is a drop made by rebuilding the target's table from its
// declaration, c being the change so far.
//
// On a table another owner extends, or that the target's owner extends, the
// rebuild is made from every owner's declaration of it (sharedRebuild), so
// it keeps the other owners' columns; it is refused when one of them differs
// from its declaration, which a drop does not change, and when a check
// another owner declares names the column being dropped.
func (t dropTarget) sqliteRebuild(d render.Dialect, lt catalog.Table, c change) (change, error) {
	ct, ok := t.on.def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	desc := t.on.desc
	carry := t.pending
	var declared []string
	if t.shared != nil {
		sct, sdesc, slive, carried, why := sharedRebuild(*t.shared, t.owner, d)
		if why == "" && len(carried) > 0 {
			why = "the rebuild writes every owner's declaration of the table, and would change what another owner left as it is: " + rebuildWhat(carried)
		}
		if why != "" {
			return change{}, fmt.Errorf("SQLite drops it only by rebuilding the table: %s", why)
		}
		ct, ok, desc, lt = sct, true, sdesc, slive
		carry, declared = carry.and(t.shared.carried), t.shared.declaredChecks
	}
	if !ok {
		return change{}, fmt.Errorf("SQLite drops it only by rebuilding the table from its declaration, which needs the owner's sqlite.CreateTable builder of %s", t.table.Name)
	}
	// The table as the drop leaves it holds neither the target nor, for a
	// column, the checks on it, so none of them is carried.
	ct, desc = carryLive(ct, desc, afterDrop(t, lt), carry)
	var lost, with, drops []string
	var kept []lostObject
	for _, l := range undeclaredInRebuild(desc, lt, sqliteMainSchema) {
		switch {
		case t.kind == ChangeDropColumn && l.kind == lostColumn && l.name == t.name:
		case t.kind == ChangeDropColumn && l.kind != lostColumn && !(l.kind == lostCheck && slices.Contains(declared, l.name)) && l.uses(t.name):
			// A key, foreign key or check on the retired column goes with
			// it, as SQLite's own DROP COLUMN would have it go.
		case t.kind == ChangeDropConstraint && (l.kind == lostCheck || l.kind == lostForeignKey) && l.name == t.name:
		case (t.kind == ChangeDropConstraint || t.kind == ChangeDropIndex) && l.kind == lostUnique && l.only(t.name):
		case t.own.droppable(t.all).goesWith(l):
			with, drops = append(with, l.text), append(drops, l.foreignKeyPath(tablePath(desc)))
		case t.own.goesWith(l):
			kept = append(kept, l)
		default:
			lost = append(lost, l.text)
		}
	}
	if len(lost) > 0 {
		slices.Sort(lost)
		return change{}, fmt.Errorf("SQLite drops it only by rebuilding the table from its declaration, which would also drop what no definition declares: %s", strings.Join(lost, ", "))
	}
	if len(kept) > 0 {
		return change{}, fmt.Errorf("SQLite drops it only by rebuilding the table from its declaration, which cannot keep the retired %s: retire that with Always too, or run with Config.AllowDrop", lostTexts(kept))
	}
	script, err := sqliteRebuildScript(ct, desc, lt)
	if err != nil {
		return change{}, err
	}
	c.script, c.rewrites = script, true
	c.check = append(c.check, rebuildCollationChecks(desc, nil)...)
	c.detail += ", by rebuilding the table from its declaration"
	if len(with) > 0 {
		c.detail += ", and with it what is retired too and no rebuild can keep: " + strings.Join(with, ", ")
	}
	c.rebuild = &rebuildSpec{table: ct.Table().Name, drops: drops}
	if t.kind == ChangeDropColumn {
		c.rebuild.loses = []string{t.name}
	}
	c.rebuild.declaredIndexes = rebuiltIndexes(ct, desc, lt)
	return c, nil
}

// sqliteMainSchema is the schema SQLite's own database file is read under.
const sqliteMainSchema = "main"

// columnInUse reports whether a key, an index, a foreign key or a check of
// lt uses the column named name, which SQLite's DROP COLUMN refuses. A check
// is judged by whether its text names the column, quoted or bare, which may
// find a use that is not one and send the drop through a rebuild, never the
// other way.
func columnInUse(lt catalog.Table, name string) bool {
	if slices.Contains(lt.PrimaryKey, name) {
		return true
	}
	for _, ix := range lt.Indexes {
		if slices.Contains(ix.Columns, name) || strings.Contains(ix.Where, name) {
			return true
		}
	}
	if len(lt.EngineIndexes) > 0 {
		return true
	}
	for _, fk := range lt.ForeignKeys {
		if slices.Contains(fk.Columns, name) {
			return true
		}
	}
	return slices.ContainsFunc(lt.Checks, func(c schema.Check) bool { return strings.Contains(c.Expr, name) })
}

// ErrDropReferenced is a SQLite table drop refused because another table's
// foreign key references the table: with enforcement on, SQLite would delete
// the table's rows first and fail, or cascade into the other table's. The
// error names the other table; retire it too, or drop its key first.
var ErrDropReferenced = errors.New("migrate: another table's foreign key references a table being dropped")

// ErrBrokenView is a SQLite drop after which a view no longer prepares,
// because it names what was dropped: SQLite drops it and leaves the view
// broken. The change is rolled back; the error names the view.
var ErrBrokenView = errors.New("migrate: a drop would leave a view naming what it dropped")

// viewsPrepare runs after a SQLite drop, in its transaction: every view of
// the schema must still prepare, or the drop is ErrBrokenView.
func viewsPrepare(ctx context.Context, q sqlb.DBTX) error {
	rows, err := q.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'view' ORDER BY name")
	if err != nil {
		return err
	}
	var views []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return err
		}
		views = append(views, v)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, v := range views {
		r, err := q.QueryContext(ctx, "SELECT * FROM "+quoteSQLite(v)+" LIMIT 0")
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrBrokenView, v, err)
		}
		if err := r.Close(); err != nil {
			return err
		}
	}
	return nil
}
