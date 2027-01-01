package migrate

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// A collation change of a column a foreign key joins changes, where the
// engine needs it, every column the keys join to it, together, in one
// change: the way Django changes a referenced column, and the referencing
// ones with it, where Laravel, Rails and Atlas leave the engine to refuse.
// What each engine does, measured on 2026-12-12 (MySQL 8.4, Postgres 17 and
// 18, SQLite 3.50):
//
//   - MySQL refuses a MODIFY COLUMN of either side that leaves the two with
//     different collations (3780), so no order of single changes works. With
//     foreign_key_checks off it accepts each, but enforces the key loosely
//     while the two differ (a row whose value matches only under the old
//     collation is accepted) and never validates the rows afterwards, so a
//     row that matched under the old collation and not under the new one is
//     left referencing nothing. The change is therefore one series of
//     statements on the run's pinned connection: LOCK TABLES over every
//     joined table, foreign_key_checks off, the orphan and duplicate checks
//     under that lock, a MODIFY COLUMN of each joined column, then
//     foreign_key_checks on and UNLOCK TABLES, which the runner runs whatever
//     happened before (runner.go). No other session writes to the tables
//     between the checks and the last MODIFY. Each column joined is planned
//     only when its declaration states the new collation too and differs
//     from the live column in nothing else, since its MODIFY restates it
//     from that declaration, whichever owner declares it.
//   - Postgres 17 accepts either side alone and looks a referencing row up
//     under the referenced column's collation, so changing that column from
//     a case-insensitive collation to a deterministic one leaves a row that
//     matched only under the old one referencing nothing, unvalidated.
//     Postgres 18 refuses any statement that leaves a nondeterministic
//     collation on one side and another on the other, even inside one
//     transaction. When every joined column is declared with the new
//     collation, the change is one transaction: every joining key dropped,
//     every column changed, every key added again, which validates the rows;
//     otherwise the column changes alone and the engine judges the key.
//   - SQLite looks a referencing row up under the referenced column's
//     collation, and the rebuild's foreign_key_check refuses a row the
//     change leaves referencing nothing; the other side needs nothing.
//
// On every engine a change of a referenced column carries
// CheckCollationOrphans for each key that references it, which names a row
// the new collation leaves referencing nothing before anything runs.

// groupColumn is one column of a collation group: a column, and where the
// run declares it, its declaration.
type groupColumn struct {
	// table is the column's table, qualified (schema.table).
	table, column string
	// ot is the run's declaration of the table, and owner its owner; nil
	// when no owner of the run declares it.
	ot    *ownedTable
	owner string
	col   schema.Column
	// lt and lc are the live table and column; live is false when the
	// database does not have the column yet.
	lt   catalog.Table
	lc   catalog.Column
	live bool
}

// groupKey is one foreign key joining columns of a collation group.
type groupKey struct {
	// child is the referencing table, qualified, and fk the key, its
	// RefTable qualified.
	child string
	fk    schema.ForeignKey
	// declared is the declaration of the referencing table that declares
	// the key, nil for a key only the database has; live is the database's
	// key, nil for one it does not have yet.
	declared *ownedTable
	live     *schema.ForeignKey
}

// collationGroup is the columns foreign keys join to one column, that
// column first, and the keys joining them.
type collationGroup struct {
	columns []groupColumn
	keys    []groupKey
}

// id names the group by its columns, the same whichever of them it was
// gathered from.
func (g collationGroup) id() string {
	names := make([]string, len(g.columns))
	for i, c := range g.columns {
		names[i] = c.table + "." + c.column
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// qualify is a catalogue key with its schema, the default for a bare one.
func (p *planner) qualify(key string) string {
	if strings.Contains(key, ".") || p.live.DefaultSchema == "" {
		return key
	}
	return p.live.DefaultSchema + "." + key
}

// gatherGroup is the columns the foreign keys of the run's declarations and
// of the database join, directly or through one another, to column c of t,
// and the keys joining them; a refusal when a table could not be read.
func (p *planner) gatherGroup(t ownedTable, c schema.Column) (collationGroup, string) {
	type declaredTable struct {
		ot    *ownedTable
		owner string
	}
	declared := map[string]declaredTable{}
	owners := p.o.run
	if owners == nil {
		owners = []owned{p.o}
	}
	for _, o := range owners {
		for i := range o.tables {
			ot := &o.tables[i]
			key := p.qualify(catalog.Key(ot.desc.Schema, ot.desc.Name))
			if _, ok := declared[key]; !ok || o.label == p.o.label {
				declared[key] = declaredTable{ot: ot, owner: o.c.Owner}
			}
		}
	}
	live := map[string]catalog.Table{}
	for k, lt := range p.live.Tables {
		live[p.qualify(k)] = lt
	}
	read := func(keys []string) string {
		var missing []string
		for _, k := range keys {
			if _, ok := live[k]; !ok && !slices.Contains(missing, k) {
				missing = append(missing, k)
			}
		}
		if len(missing) == 0 || p.o.readMore == nil {
			return ""
		}
		snap, err := p.o.readMore(missing)
		if err != nil {
			return "reading the tables its foreign keys join (" + strings.Join(missing, ", ") + "): " + err.Error()
		}
		for k, lt := range snap.Tables {
			live[p.qualify(k)] = lt
		}
		for _, k := range missing {
			if _, ok := live[k]; !ok {
				// Read and absent: not in the database yet.
				live[k] = catalog.Table{}
			}
		}
		return ""
	}
	type node struct{ table, column string }
	start := node{p.qualify(catalog.Key(t.desc.Schema, t.desc.Name)), c.Name}
	seen := map[node]bool{start: true}
	queue := []node{start}
	var g collationGroup
	keys := map[string]int{}
	addKey := func(child string, fk schema.ForeignKey) *groupKey {
		id := child + "\x00" + fk.Name
		if i, ok := keys[id]; ok {
			return &g.keys[i]
		}
		fk.RefTable = p.qualify(fk.RefTable)
		keys[id] = len(g.keys)
		g.keys = append(g.keys, groupKey{child: child, fk: fk})
		return &g.keys[len(g.keys)-1]
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if why := read([]string{n.table}); why != "" {
			return g, why
		}
		lt := live[n.table]
		// The database's keys on the column, both sides: its own, and
		// another table's that reference it, read for their columns.
		var children []string
		for _, d := range lt.Dependents {
			if d.Kind == catalog.DependentForeignKey && d.Column == n.column {
				children = append(children, p.qualify(d.Table))
			}
		}
		if why := read(children); why != "" {
			return g, why
		}
		var found []groupKey
		for _, k := range append([]string{n.table}, children...) {
			for _, fk := range live[k].ForeignKeys {
				fk := fk
				found = append(found, groupKey{child: k, fk: fk, live: &fk})
			}
		}
		for k, dt := range declared {
			for _, fk := range dt.ot.desc.ForeignKeys {
				fk.RefTable = refKey(dt.ot.desc.Schema, fk.RefTable)
				found = append(found, groupKey{child: k, fk: fk, declared: dt.ot})
			}
		}
		for _, f := range found {
			ref := p.qualify(f.fk.RefTable)
			for i, col := range f.fk.Columns {
				if i >= len(f.fk.RefColumns) {
					break
				}
				var other node
				switch {
				case f.child == n.table && col == n.column:
					other = node{ref, f.fk.RefColumns[i]}
				case ref == n.table && f.fk.RefColumns[i] == n.column:
					other = node{f.child, col}
				default:
					continue
				}
				k := addKey(f.child, f.fk)
				if f.declared != nil {
					k.declared = f.declared
				}
				if f.live != nil {
					k.live = f.live
				}
				if !seen[other] {
					seen[other] = true
					queue = append(queue, other)
				}
			}
		}
	}
	for n := range seen {
		gc := groupColumn{table: n.table, column: n.column}
		if dt, ok := declared[n.table]; ok {
			if col, ok := dt.ot.desc.Column(n.column); ok {
				gc.ot, gc.owner, gc.col = dt.ot, dt.owner, col
			}
		}
		gc.lt = live[n.table]
		if i := slices.IndexFunc(gc.lt.Columns, func(lc catalog.Column) bool { return lc.Name == n.column }); i >= 0 {
			gc.lc, gc.live = gc.lt.Columns[i], true
		}
		g.columns = append(g.columns, gc)
	}
	slices.SortFunc(g.columns, func(a, b groupColumn) int {
		switch {
		case a.table == start.table && a.column == start.column:
			return -1
		case b.table == start.table && b.column == start.column:
			return 1
		}
		return cmp.Or(strings.Compare(a.table, b.table), strings.Compare(a.column, b.column))
	})
	slices.SortFunc(g.keys, func(a, b groupKey) int {
		return cmp.Or(strings.Compare(a.child, b.child), strings.Compare(a.fk.Name, b.fk.Name))
	})
	return g, ""
}

// columnName names a group's column for a message.
func (gc groupColumn) columnName() string { return gc.table + "." + gc.column }

// keyName names a group's key for a message.
func (k groupKey) keyName() string { return "foreign key " + quote(k.fk.Name) + " of " + k.child }

// orphanChecks is a CheckCollationOrphans for every key of g that references
// one of changing, comparing under collation (empty: the one a column that
// states none takes) each pair whose referenced column is among changing;
// only a key the database has, whose rows can exist.
func (p *planner) orphanChecks(g collationGroup, changing []groupColumn, collation string) checks {
	var out checks
	for _, k := range g.keys {
		if k.live == nil {
			continue
		}
		var collated []string
		for _, rc := range k.fk.RefColumns {
			if slices.ContainsFunc(changing, func(gc groupColumn) bool { return gc.table == k.fk.RefTable && gc.column == rc }) {
				collated = append(collated, rc)
			}
		}
		if len(collated) > 0 {
			out = append(out, collationOrphansCheck(p.catalogKey(k.child), k.fk, p.catalogKey(k.fk.RefTable), collated, collation))
		}
	}
	return out
}

// catalogKey is a qualified table as catalog.Read names it in this run: bare
// in the default schema, as a declaration names it.
func (p *planner) catalogKey(qualified string) string {
	if sch, name, ok := strings.Cut(qualified, "."); ok && sch == p.live.DefaultSchema {
		return name
	}
	return qualified
}

// sameResolvedCollation reports whether the columns a, of the live table at,
// and b, of bt, both declared, have one collation once their declarations
// are applied: catalog.SameDeclaredCollation, a Postgres collation an
// identifier whose bare name is resolved to pg_catalog or the run's default
// schema, so a partner declared bare "ci" and a column declared "public.ci"
// are one collation and change together. On MySQL a column declaring none
// has its table's default, which is resolved first, since the two may be
// in tables with different defaults; elsewhere none is the default and
// equals only none. Until 2026-12-12 the two texts were compared lower-cased,
// so the two spellings of one Postgres collation were judged two and the
// column changed alone, which Postgres 18 refuses where the collation is
// nondeterministic (42P21).
func (p *planner) sameResolvedCollation(a schema.Column, at catalog.Table, b schema.Column, bt catalog.Table) bool {
	if p.engine == render.DialectMySQL {
		if a.Collation == "" {
			a.Collation = at.Collation
		}
		if b.Collation == "" {
			b.Collation = bt.Collation
		}
	}
	return catalog.SameDeclaredCollation(p.engine, p.live.DefaultSchema, a, b)
}

// partnerRefusal is why a group's column other than the one being planned
// cannot change with it, to the collation the planned one, to of the live
// table toTable, is declared with, from the one it has (from, the live
// column), or "" when it can: no owner of the run declares it, its
// declaration states another collation, or it differs from the live column
// in more than its collation, which the change, restating it from its
// declaration, would change too unchecked.
func (p *planner) partnerRefusal(gc groupColumn, to schema.Column, toTable catalog.Table, from catalog.Column, why string) string {
	switch {
	case gc.ot == nil:
		return fmt.Sprintf("%s, which no owner of this run declares, so it cannot be changed with it (%s): declare it, or change the columns by hand", gc.columnName(), why)
	case !p.sameResolvedCollation(gc.col, gc.lt, to, toTable):
		return fmt.Sprintf("%s, declared by %s with the collation %s (%s): declare the new collation on it too, so both change together", gc.columnName(), gc.owner, declaredCollation(gc.col.Collation), why)
	}
	var what []string
	if catalog.CompareType(p.engine, gc.col, gc.lc) != catalog.TypeSame {
		what = append(what, "type")
	}
	if p.engine == render.DialectMySQL {
		if declaredNullable(p.engine, gc.ot.desc, gc.col) != gc.lc.Nullable {
			what = append(what, "nullability")
		}
		if catalog.CompareDefault(gc.col, gc.lc.Default) != catalog.DefaultsEqual {
			what = append(what, "default")
		}
		if gc.col.Comment != gc.lc.Comment {
			what = append(what, "comment")
		}
		if others := otherColumnSettings(gc.lt, gc.lc, p.statedColumnSettings(gc.ot.desc, gc.lt, gc.column)); others != "" {
			what = append(what, others+", which no definition states")
		}
	}
	if len(what) > 0 {
		return fmt.Sprintf("%s, whose %s also differs from its declaration, which a change restating it with the new collation would change unchecked: change that first, in a run of its own", gc.columnName(), strings.Join(what, ", "))
	}
	if !p.declaredCollationIs(gc.col, gc.lc, gc.lt) && !sameLiveCollation(gc.lc, from) {
		return fmt.Sprintf("%s, whose collation is %s, neither the column's (%s) nor the new one, so it was changed outside the definitions: change it back by hand", gc.columnName(), gc.lc.Collation, from.Collation)
	}
	return ""
}

// mysqlPartners plans, for the MySQL collation change cc of column c of t,
// the columns foreign keys join to it: their MODIFY COLUMN statements and
// checks, the orphan checks of the keys, and the LOCK TABLES around them,
// folded into c's one change by planMySQLColumn. It reports false, having
// refused, when the change cannot be made; true with a nil group when no
// key joins the column.
func (p *planner) mysqlPartners(t ownedTable, c schema.Column, cp string, cc *collationChange) (*mysqlGroup, bool) {
	g, why := p.gatherGroup(t, c)
	if why != "" {
		p.refuse(cp, cc.what+"; "+why, nil)
		return nil, false
	}
	if len(g.keys) == 0 {
		return nil, true
	}
	if p.groupsPlanned[g.id()] {
		return &mysqlGroup{done: true}, true
	}
	var refusals []string
	mg := &mysqlGroup{id: g.id()}
	for _, k := range g.keys {
		if k.fk.Name == "" {
			refusals = append(refusals, "an unnamed foreign key of "+k.child)
		}
	}
	changing := []groupColumn{g.columns[0]}
	for _, gc := range g.columns[1:] {
		if !gc.live {
			continue
		}
		if r := p.partnerRefusal(gc, c, g.columns[0].lt, g.columns[0].lc, "MySQL refuses a foreign key whose two sides differ in collation, 3780"); r != "" {
			refusals = append(refusals, r)
			continue
		}
		changing = append(changing, gc)
		p.markCollationChange(gc.table, gc.column)
		if collationIs(gc.col.Collation, gc.lc, gc.lt) {
			continue
		}
		ct, ok := gc.ot.def.(*ddl.CreateTableReady[mysql.Dialect])
		if !ok {
			refusals = append(refusals, fmt.Sprintf("%s, whose table is a %T, not %s, so it cannot be restated", gc.columnName(), gc.ot.def, builderName(p.engine)))
			continue
		}
		spec, with, err := declaredColumn(ct, gc.column)
		with = withoutColumnChecks(with) // kept by the table; see planMySQLColumn
		var script ddl.Script
		if err == nil {
			script, err = mysql.AlterTable(ct.Table()).Clause(mysql.ModifyColumn(spec, with...)).Build()
		}
		if err != nil {
			refusals = append(refusals, fmt.Sprintf("%s: its MODIFY COLUMN does not build: %v", gc.columnName(), err))
			continue
		}
		key := catalog.Key(gc.ot.desc.Schema, gc.ot.desc.Name)
		from := ""
		if catalog.HasStatedCollation(gc.lc, gc.lt) {
			from = gc.lc.Collation
		}
		mg.script = append(mg.script, script...)
		mg.check = append(mg.check, unmodelledCheck(key, gc.column, p.statedColumnSettings(gc.ot.desc, gc.lt, gc.column)), collationChangeCheck(key, gc.column, from, gc.col.Collation))
		mg.keys = append(mg.keys, collationKeyChecks(gc.ot.desc, gc.column, gc.col.Collation)...)
		if gc.col.Collation != "" && mysqlCharset(gc.col.Collation) != mysqlCharset(cmp.Or(from, gc.lt.Collation)) {
			spelling := declaredType(p.engine, gc.col) + " COLLATE " + p.cfg.Dialect.QuoteIdent(gc.col.Collation)
			mg.keys = append(mg.keys, mysqlValuesConvert(ct.Table().Qualified(p.cfg.Dialect), p.cfg.Dialect.QuoteIdent(gc.column), spelling)...)
		}
		mg.names = append(mg.names, gc.columnName())
	}
	if len(refusals) > 0 {
		var ks []string
		for _, k := range g.keys {
			ks = append(ks, k.keyName())
		}
		p.refuse(cp, fmt.Sprintf("%s; MySQL changes the collation of a column a foreign key joins only together with every column the keys join to it (%s), and this one cannot be: %s", cc.what, strings.Join(ks, ", "), strings.Join(refusals, "; ")), nil)
		return nil, false
	}
	mg.keys = append(mg.keys, p.orphanChecks(g, changing, cc.to)...)
	mg.setup, mg.teardown = mysqlGroupLock(p.cfg.Dialect, g, p.catalogKey)
	for _, k := range g.keys {
		mg.keyNames = append(mg.keyNames, k.keyName())
	}
	return mg, true
}

// mysqlGroup is what the columns foreign keys join to a MySQL column add to
// the column's collation change.
type mysqlGroup struct {
	id string
	// done is set when an earlier column of the owner's plan already planned
	// the group's change, which makes this one's collation too.
	done bool
	// setup and teardown are the LOCK TABLES and foreign_key_checks
	// statements around the change's statements; script the other columns'
	// MODIFY COLUMN statements; check their checks, run before keys, the
	// duplicate, conversion and orphan checks.
	setup, teardown, script ddl.Script
	check, keys             checks
	// names and keyNames name the other columns changed and the keys, for
	// the detail.
	names, keyNames []string
}

// mysqlGroupLock is the session statements around a MySQL group's change:
// LOCK TABLES over every table of g the database has, written, and every
// live key's two tables under the aliases its orphan check reads them by, then foreign_key_checks
// off; and after, foreign_key_checks on and UNLOCK TABLES. Each is a
// statement of its own that runs outside any transaction, which is what
// makes the runner run the first two before the checks and the last two
// whatever happened (applyAlone). name gives each table as the run names
// it, bare in the default schema, which a versioned file does not know.
func mysqlGroupLock(d render.Dialect, g collationGroup, name func(string) string) (setup, teardown ddl.Script) {
	var locks []string
	seen := map[string]bool{}
	for _, gc := range g.columns {
		// A table the run creates is not there to lock yet; it is created
		// after the change, already alike (createAfterCollationChanges).
		if !seen[gc.table] && gc.live {
			seen[gc.table] = true
			locks = append(locks, tableRef(keyTable(name(gc.table))).Qualified(d)+" WRITE")
		}
	}
	for _, k := range g.keys {
		if k.live == nil {
			// A key the run adds has no rows to check, and its tables
			// may not exist yet.
			continue
		}
		child, parent := orphanAliases(k.fk.Name)
		locks = append(locks,
			tableRef(keyTable(name(k.child))).Qualified(d)+" AS "+d.QuoteIdent(child)+" READ",
			tableRef(keyTable(name(k.fk.RefTable))).Qualified(d)+" AS "+d.QuoteIdent(parent)+" READ")
	}
	setup = ddl.Script{
		{SQL: "LOCK TABLES " + strings.Join(locks, ", "), OutsideTransaction: true},
		{SQL: "SET SESSION foreign_key_checks = 0", OutsideTransaction: true},
	}
	teardown = ddl.Script{
		{SQL: "SET SESSION foreign_key_checks = 1", OutsideTransaction: true},
		{SQL: "UNLOCK TABLES", OutsideTransaction: true},
	}
	return setup, teardown
}

// postgresPartners plans the Postgres collation change cc of column c of t
// when a foreign key joins it. When every column the keys join to it is
// declared with the new collation, it plans one change making all of them,
// the keys dropped first and added after, and reports true; when none is
// joined, or one is not declared so, it reports false and the column changes
// alone, with the orphan checks of the keys referencing it, which it
// returns.
func (p *planner) postgresPartners(t ownedTable, lt catalog.Table, c schema.Column, cp string, cc *collationChange, keyChecks checks) (bool, checks) {
	g, why := p.gatherGroup(t, c)
	if why != "" {
		p.refuse(cp, cc.what+"; "+why, nil)
		return true, nil
	}
	if len(g.keys) == 0 {
		return false, nil
	}
	if p.groupsPlanned[g.id()] {
		return true, nil
	}
	orphans := p.orphanChecks(g, g.columns[:1], cc.to)
	var refusals []string
	for _, gc := range g.columns[1:] {
		if gc.live && (gc.ot == nil || !p.sameResolvedCollation(gc.col, gc.lt, c, lt)) {
			// A partner keeping its collation: the column changes alone,
			// which Postgres 17 accepts and 18 refuses where a side is
			// nondeterministic, rolling the change back.
			return false, orphans
		}
	}
	if cc.folded {
		p.refuse(cp, cc.what+"; the column's type changes too, and a foreign key joins it to columns declared with the new collation, which change with it only on their own: change the type and the collation in separate runs", nil)
		return true, nil
	}
	changing := []groupColumn{g.columns[0]}
	var alters ddl.Script
	chk := append(checks{collationChangeCheck(catalog.Key(t.desc.Schema, t.desc.Name), c.Name, cc.from, cc.to)}, keyChecks...)
	for i, gc := range g.columns {
		if !gc.live {
			continue
		}
		if i > 0 {
			if r := p.partnerRefusal(gc, c, lt, g.columns[0].lc, "Postgres 18 refuses a foreign key whose sides differ in collation where one is nondeterministic"); r != "" {
				refusals = append(refusals, r)
				continue
			}
			changing = append(changing, gc)
			p.markCollationChange(gc.table, gc.column)
			if views := viewsOn(gc.lt, gc.column); len(views) > 0 {
				refusals = append(refusals, fmt.Sprintf("%s, which a view uses (%s)", gc.columnName(), strings.Join(views, ", ")))
				continue
			}
		}
		def, col := t.def, c
		if i > 0 {
			def, col = gc.ot.def, gc.col
			key := catalog.Key(gc.ot.desc.Schema, gc.ot.desc.Name)
			from := ""
			if catalog.HasStatedCollation(gc.lc, gc.lt) {
				from = gc.lc.Collation
			}
			chk = append(chk, collationChangeCheck(key, gc.column, from, gc.col.Collation))
			chk = append(chk, collationKeyChecks(gc.ot.desc, gc.column, gc.col.Collation)...)
		}
		script, _, _, err := alterPostgresType(def, col, false, p.cfg.Dialect)
		if err != nil {
			refusals = append(refusals, fmt.Sprintf("%s: its ALTER COLUMN does not build: %v", gc.columnName(), err))
			continue
		}
		alters = append(alters, script...)
	}
	var drops, adds ddl.Script
	for _, k := range g.keys {
		if k.live == nil {
			continue
		}
		if k.declared == nil {
			refusals = append(refusals, k.keyName()+", which no owner of this run declares, so it cannot be added again")
			continue
		}
		if what, differs := foreignKeyDifference(declaredKey(k), *k.live, p.live.DefaultSchema); differs {
			refusals = append(refusals, fmt.Sprintf("%s, which differs from its declaration (%s): change it first, in a run of its own", k.keyName(), what))
			continue
		}
		pc, err := findPostgresConstraint(k.declared.def, k.fk.Name)
		var drop, add ddl.Script
		if err == nil {
			drop, err = pg.AlterTable(pc.table).Clause(pg.DropConstraint(pg.TableConstraint{Table: pc.table, Name: k.fk.Name})).Build()
		}
		if err == nil {
			add, err = pg.AlterTable(pc.table).Clause(pg.AddConstraint(pc.clause)).Build()
		}
		if err != nil {
			refusals = append(refusals, fmt.Sprintf("%s cannot be dropped and added again: %v", k.keyName(), err))
			continue
		}
		drops, adds = append(drops, drop...), append(adds, add...)
	}
	if len(refusals) > 0 {
		p.refuse(cp, fmt.Sprintf("%s; a foreign key joins the column to columns declared with the new collation, which change with it in one transaction, and this one cannot: %s", cc.what, strings.Join(refusals, "; ")), nil)
		return true, nil
	}
	if views := viewsOn(lt, c.Name); len(views) > 0 {
		p.refuse(cp, fmt.Sprintf("%s; Postgres refuses to change the collation of a column a view uses (%s): change it by hand, dropping and creating the view around it", cc.what, strings.Join(views, ", ")), nil)
		return true, nil
	}
	p.groupsPlanned[g.id()] = true
	var names, ks []string
	for _, gc := range changing[1:] {
		names = append(names, gc.columnName())
	}
	for _, k := range g.keys {
		ks = append(ks, k.keyName())
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeAlterCollation, path: cp, table: tableRef(t.desc).Qualified(p.cfg.Dialect),
		effect: EffectBreaking, generation: int64(p.o.c.Generation), script: slices.Concat(drops, alters, adds),
		detail: fmt.Sprintf("%s, with %s, in one transaction: %s dropped, every column changed, the keys added again and validated; builds every index on the columns again, the rows are not rewritten; %s",
			ChangeAlterCollation, strings.Join(names, ", "), strings.Join(ks, ", "), cc.what),
		check: append(chk, p.orphanChecks(g, changing, cc.to)...),
	})
	return true, nil
}

// declaredKey is a group key's declaration with its reference qualified as
// the catalogue's.
func declaredKey(k groupKey) schema.ForeignKey {
	for _, fk := range k.declared.desc.ForeignKeys {
		if fk.Name == k.fk.Name {
			fk.RefTable = refKey(k.declared.desc.Schema, fk.RefTable)
			return fk
		}
	}
	return k.fk
}

// orphanAliases are the names a CheckCollationOrphans reads the key named
// name's two tables by: distinct for every key, since a MySQL group's LOCK
// TABLES must lock each table under every alias the checks read it by, and
// refuses one alias for two tables (1066).
func orphanAliases(name string) (child, parent string) {
	return "sqlb_child_" + name, "sqlb_parent_" + name
}
