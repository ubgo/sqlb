package migrate

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The diff compares one owner's table definitions with what the catalogue read
// of the same tables, and returns the changes that bring the database to the
// definitions and the findings it will not act on. It is pure: everything it
// needs from the database was read before it (catalog.Read) or asked of the
// engine in a transaction that was rolled back (canonicalise), so the same
// definitions, snapshot and recorded state always give the same changes and
// findings in the same order, and it is tested byte for byte without a
// database.
//
// Objects are matched by name (spec 7.3): a table, a column, an index, a
// check and a foreign key by their declared name, an engine index by its name
// and validity, a primary key by its columns. The snapshot the diff reads is
// the one planRenames returns, the catalogue as it reads once the owner's
// renames ran, so an object a rename hint names is met under its declared
// name, and the state the owner last recorded is read through the same hints. Two engines report no name for a constraint, so SQLite's foreign
// keys are matched by columns and referenced table and its unique constraints
// by columns, and the objects an engine makes on its own, MySQL's index for a
// foreign key and Postgres 18's NOT NULL constraints, are never compared.
//
// Every difference is either a change, a refusal or a finding:
//
//   - A change is a kind the engine makes (changeEngines): creating a table
//     and adding a column on every engine, on SQLite every other kind but
//     adding an index, most of them folded into one rebuild of the table
//     (plan_sqlite.go), and on Postgres adding,
//     rebuilding and replacing an index (plan_index.go), changing a type
//     (plan_type.go), a default or a nullability (plan_default_null.go),
//     setting a comment (plan_pg.go), and adding and validating a foreign
//     key or check (plan_constraint.go). Renames are planned before the
//     diff, by planRenames (plan_rename.go).
//   - A refusal stops the owner's plan: a NOT NULL column with no default,
//     an object declared for the first time whose live shape differs, an
//     index that would duplicate an undeclared one, a change of identity,
//     a collation no definition declared, a column that is generated on one
//     side only, or a kind the engine does not make
//     (ErrNotInPhase1) or this release does not write yet.
//   - A finding reports an object the database has and no definition
//     declares, a comment included, or one the owner retired while
//     Config.AllowDrop is not set, and leaves it in place. With AllowDrop, or
//     retired Always, a retired object is the drop phase's (drop.go), which runs after every
//     owner, and the diff says nothing of it.

// Finding is one thing a plan found that is not a change: an object left in
// place and reported, or a refusal that stops the owner's plan. Owner and
// Object say where, Object being the path of the object in the canonical
// encoding's form (table "widgets" column "sku"), migration "<name>" for a
// hand-written migration, and empty for the owner as a whole. Message says
// what was found and, for a refusal, what to do.
type Finding struct {
	// Owner is the contribution the finding is about.
	Owner string
	// Object is the object's path, as the canonical encoding writes it.
	Object string
	// Refused is true for a refusal: nothing of the owner's plan may run
	// until it is resolved. False is a report: the object is left as it is,
	// and the plan runs.
	Refused bool
	// Message says what was found.
	Message string
	// Err is the sentinel a refusal is an instance of, ErrNotInPhase1 for a
	// change the engine does not make in phase 1, so errors.Is finds it in
	// the error a run returns; nil for any other finding.
	Err error
}

// String is the finding in one line: the owner, the object and the message,
// a refusal starting "refused".
func (f Finding) String() string {
	var b strings.Builder
	if f.Refused {
		b.WriteString("refused ")
	}
	b.WriteString(f.Owner)
	b.WriteString(": ")
	if f.Object != "" {
		b.WriteString(f.Object)
		b.WriteString(": ")
	}
	b.WriteString(f.Message)
	return b.String()
}

// engineReads is what the catalogue reads on an engine beyond columns, keys,
// indexes and foreign keys (catalog's package documentation): a difference in
// something the engine's catalogue does not read cannot be seen, so it is
// never judged, rather than judged against an empty value.
type engineReads struct {
	// identity is a column's identity.
	identity bool
	// generated is a column's generated expression and whether it is stored.
	generated bool
	// collations are column collations, which SQLite's catalogue reads from
	// the CREATE TABLE text.
	collations bool
	// checks are CHECK constraints.
	checks bool
	// comments are table and column comments.
	comments bool
}

// catalogReads is engineReads per engine.
var catalogReads = map[string]engineReads{
	render.DialectPostgres: {identity: true, generated: true, collations: true, checks: true, comments: true},
	render.DialectMySQL:    {identity: true, generated: true, collations: true, checks: true, comments: true},
	render.DialectSQLite:   {generated: true, collations: true, checks: true},
}

// planner holds one owner's diff as it is made.
type planner struct {
	engine  string
	reads   engineReads
	cfg     Config
	o       owned
	h       hints
	live    catalog.Snapshot
	canon   canonical
	prev    recordedState
	changes []change
	// constraintChanges are the foreign key and check changes, which run
	// after every other change of the owner (diff says why).
	constraintChanges []change
	findings          []Finding
	// renaming is the name each object a planned rename is of has now, by its
	// path (planRenames).
	renaming map[string]string
	// rebuild is every difference of the SQLite table being compared that
	// only a rebuild makes (plan_sqlite.go).
	rebuild []rebuildDifference
	// replacedKeys are the unique keys and indexes of the SQLite table being
	// compared, by name, that a difference of rebuild replaces or renames, so
	// the rebuild leaves them out.
	replacedKeys []string
	// tableBeingCompared is the declared table compareTable is comparing.
	tableBeingCompared schema.Table
	// modify is every difference of the MySQL column being compared that
	// only MODIFY COLUMN makes, and defaultDiff its default's difference,
	// both folded into the column's one change (plan_mysql.go).
	modify      []columnDifference
	defaultDiff *columnDifference
	// collation is the planned collation change of the column being
	// compared, nil for none (plan_collation.go), and rebuildCollations
	// every one of the SQLite table being compared, by column, which its
	// rebuild makes.
	collation         *collationChange
	rebuildCollations map[string]collationChange
	// mysqlGroup is the columns foreign keys join to the MySQL column being
	// compared, whose collation changes with it, nil for none; groupsPlanned
	// is every group whose change the plan holds, by its id, so a second
	// column of one group plans nothing (plan_collation_fk.go).
	mysqlGroup    *mysqlGroup
	groupsPlanned map[string]bool
	// collationChanging is every column whose collation the plan changes,
	// by collationColumnKey, which createAfterCollationChanges reads.
	collationChanging map[string]bool
}

// diff plans one owner: o's tables against live, the catalogue's snapshot of
// them, with canon the engine's answers canonicalise gathered and prev the
// paths the owner's last recorded state declared. It returns the changes in
// the order they run, tables created first in foreign-key order, then each
// existing table's changes by table name, then the foreign key and check
// changes in the same table order, and every finding in the order found. A
// constraint runs last because it may name what an earlier change makes: a
// foreign key the column or unique key of another of the owner's tables, a
// check a column just added. Any refused finding means none of the changes
// may run.
func diff(o owned, live catalog.Snapshot, canon canonical, prev recordedState, cfg Config) ([]change, []Finding) {
	p := &planner{engine: render.DialectName(cfg.Dialect), cfg: cfg, o: o, live: live, canon: canon, prev: prev, groupsPlanned: map[string]bool{}}
	p.reads = catalogReads[p.engine]
	h, err := newHints(o.hintTables(), o.c.Renames, o.c.Retired)
	if err != nil {
		p.refuse("", err.Error(), nil)
		return nil, p.findings
	}
	p.h = h
	p.prev = prev.renamed(h)
	var create, existing []ownedTable
	for _, t := range o.tables {
		if _, ok := live.Tables[catalog.Key(t.desc.Schema, t.desc.Name)]; ok {
			existing = append(existing, t)
		} else {
			create = append(create, t)
		}
	}
	// An extended table is never created by its extension: the owner's view
	// holds it, empty when its owner has not created it yet (claims.view).
	existing = append(existing, o.extends...)
	var made []createdTable
	for _, t := range creationOrder(create) {
		from := len(p.changes)
		p.createTable(t)
		made = append(made, createdTable{t: t, from: from, to: len(p.changes)})
	}
	slices.SortFunc(existing, func(a, b ownedTable) int {
		return cmp.Or(strings.Compare(a.desc.Schema, b.desc.Schema), strings.Compare(a.desc.Name, b.desc.Name))
	})
	for _, t := range existing {
		p.compareTable(t, live.Tables[catalog.Key(t.desc.Schema, t.desc.Name)])
	}
	p.createAfterCollationChanges(made)
	for _, rt := range h.retiredTables {
		if _, ok := live.Tables[catalog.Key(rt.Schema, rt.Name)]; ok {
			p.retiredLeft(tablePath(schema.Table{Schema: rt.Schema, Name: rt.Name}))
		}
	}
	return append(p.changes, p.constraintChanges...), p.findings
}

// liveNames is every table name an owner's plan reads from the catalogue:
// each declared or extended table, each name a rename hint says one had (an
// extended table's from another owner's hint, refs), and each retired table, as catalog.Key writes them, sorted and without repeats.
// Nothing else is read, so a table no definition names is never judged.
func liveNames(o owned, h hints, refs references) []string {
	var names []string
	for _, t := range slices.Concat(o.tables, o.extends) {
		names = append(names, catalog.Key(t.desc.Schema, t.desc.Name))
		for _, old := range h.renamedFrom[tablePath(t.desc)] {
			names = append(names, catalog.Key(t.desc.Schema, old))
		}
	}
	// An extended table another owner renames is read under its old name
	// too, for a plan made before that rename ran (readExtendedRenamed).
	for _, t := range o.extends {
		names = append(names, extendedOldNames(t, refs)...)
	}
	for _, t := range h.retiredTables {
		names = append(names, catalog.Key(t.Schema, t.Name))
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// refuse records a refusal at the object path.
func (p *planner) refuse(object, message string, err error) {
	p.findings = append(p.findings, Finding{Owner: p.o.c.Owner, Object: object, Refused: true, Message: message, Err: err})
}

// report records a finding that leaves the object in place.
func (p *planner) report(object, message string) {
	p.findings = append(p.findings, Finding{Owner: p.o.c.Owner, Object: object, Message: message})
}

// retiredLeft handles a retired object the database still has: without
// Config.AllowDrop it is reported and left in place; with it, or retired
// Always, the run's drop phase drops it or refuses (drop.go), so the diff says
// nothing. object is the object's path, and retirements every path a
// retirement may name it by, for what one can retire Always.
func (p *planner) retiredLeft(object string, retirements ...string) {
	if p.cfg.AllowDrop || slices.ContainsFunc(retirements, func(path string) bool { return p.h.always[path] }) {
		return
	}
	p.report(object, "retired; left in place, since Config.AllowDrop is not set")
}

// notPlanned handles a difference of kind k the planner does not write as a
// change: nothing when the engine has no such object, otherwise a refusal
// naming the kind as not built yet. A kind the engine runs never reaches it.
func (p *planner) notPlanned(k ChangeKind, object, why string) {
	if f, ok := notMade(k, p.engine, p.o.c.Owner, object, why); ok {
		p.findings = append(p.findings, f)
	}
}

// notMade is the refusal of a difference of kind k at object, owner's, that
// the engine does not make, and whether there is one: none when the engine
// runs the kind or has no such object.
func notMade(k ChangeKind, engine, owner, object, why string) (Finding, bool) {
	f := Finding{Owner: owner, Object: object, Refused: true}
	switch changeEngines[k].on(engine) {
	case supportSkipped, supportRuns:
		return Finding{}, false
	default:
		f.Message = fmt.Sprintf("%s (%s) is not built yet in this version of contrib/migrate; change the database by hand, or declare what it has", k, why)
	}
	return f, true
}

// compareTable compares a declared table the database has with its live
// shape.
func (p *planner) compareTable(t ownedTable, lt catalog.Table) {
	tp := tablePath(t.desc)
	p.tableBeingCompared = t.desc
	if p.engine == render.DialectSQLite {
		changesAt, constraintsAt := len(p.changes), len(p.constraintChanges)
		defer p.planSQLiteRebuild(t, lt, changesAt, constraintsAt)
	}
	if !slices.Equal(t.desc.PrimaryKey, lt.PrimaryKey) {
		p.refuse(tp, fmt.Sprintf("the primary key is %s in the database and %s declared; migrate never changes a primary key", cols(lt.PrimaryKey), cols(t.desc.PrimaryKey)), nil)
	} else if d, l := catalog.KeyCollationDifference(lt.PrimaryKey, t.desc.PrimaryKeyCollations, lt.PrimaryKeyCollations, lt); d != nil {
		// A key part's own collation is part of what the key enforces
		// (SQLite's PRIMARY KEY (code COLLATE NOCASE)).
		p.refuse(tp, fmt.Sprintf("the primary key is %s in the database and %s declared; migrate never changes a primary key", cols(l), cols(d)), nil)
	}
	// A table's default charset and collation (MySQL's table options) are
	// compared where the definition states them: a table adopted, or one
	// drifted, with another default would give every column added later
	// another collation than the definition means. No plan changes one
	// (CONVERT TO rewrites every column), so a difference is refused.
	if !catalog.SameCharset(t.desc.Charset, lt) {
		p.refuse(tp, fmt.Sprintf("default charset: live %s, declared %s; a table's default charset is not changed by a plan", lt.Charset, t.desc.Charset), nil)
	}
	if !catalog.SameTableCollation(t.desc.Collation, lt) {
		p.refuse(tp, fmt.Sprintf("default collation: live %s, declared %s; a table's default collation is not changed by a plan", lt.Collation, t.desc.Collation), nil)
	}
	for _, d := range []struct {
		field, declared, live, usual string
		same                         func(string, catalog.Table) bool
	}{
		{"charset", t.desc.Charset, lt.Charset, "utf8mb4", catalog.SameCharset},
		{"collation", t.desc.Collation, lt.Collation, "utf8mb4_0900_ai_ci", catalog.SameTableCollation},
	} {
		// One the definition stated before and no longer does is its change
		// too, but for the one MySQL gives a table that states none.
		was := p.prev.tableDefaults[tp+" "+d.field]
		if d.declared == "" && was != "" && d.live != "" && d.same(was, lt) && !strings.EqualFold(was, d.usual) {
			p.refuse(tp, fmt.Sprintf("default %s: live %s, declared none, which the definition stated before; a table's default %s is not changed by a plan: state it, or change the table by hand", d.field, d.live, d.field), nil)
		}
	}
	p.compareColumns(t, lt)
	p.compareIndexes(t, lt)
	p.compareForeignKeys(t, lt)
	if p.reads.checks {
		p.compareChecks(t, p.withoutNotNullLeftovers(t.desc, lt))
	}
	p.compareTableSettings(t, lt)
	p.compareComment(t.desc, "", tp, t.desc.Comment, lt.Comment)
}

// bareType is a raw type without its spaces and in one case, but for a label in
// quotes.
func bareType(raw string) string {
	parts := strings.Split(raw, "'")
	for i := 0; i < len(parts); i += 2 {
		parts[i] = bareText(parts[i])
	}
	return strings.Join(parts, "'")
}

// compareComment compares the declared comment of table t, or of its column
// when column is not empty, with the live one. A declared comment the
// database lacks or has otherwise is a change, even on an object declared for
// the first time: a comment holds no data and changes no behaviour, so the
// rule that refuses adopting an object of another shape has nothing to
// protect, and setting it is what declaring it means. A comment the database
// has that the definition declared before and no longer does is taken away;
// one no definition ever declared is reported and left in place, as every
// undeclared object is. An engine whose catalogue reads no comments, SQLite,
// which has none, judges nothing, so a description carrying one is never
// drift there.
func (p *planner) compareComment(t schema.Table, column, path, declared, live string) {
	switch {
	case !p.reads.comments || declared == live:
		return
	case declared == "" && p.prev.comments[path] == "":
		p.report(path, fmt.Sprintf("the database has the comment %q and no definition declares one; left in place", live))
		return
	}
	what := fmt.Sprintf("comment: live %q, declared %q", live, declared)
	switch {
	case changeEngines[ChangeComment].on(p.engine) != supportRuns:
		p.notPlanned(ChangeComment, path, what)
		return
	case p.engine == render.DialectMySQL && column != "":
		p.needModify(columnDifference{kind: ChangeComment, what: what, effect: EffectAdditive})
		return
	case p.engine == render.DialectMySQL:
		p.mysqlTableComment(t, path, declared, what)
		return
	}
	script, err := postgresComment(t, column, declared)
	if err != nil {
		p.refuse(path, "the comment does not build as a COMMENT ON: "+err.Error(), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeComment, path: path, table: tableRef(t).Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: what, script: script,
	})
}

// differs handles one difference of an object both sides have: on an
// object the owner's recorded state never declared it is adopting one whose
// shape differs, which is refused (spec 7.3); on one it declared, it is a
// change of kind k.
func (p *planner) differs(object string, k ChangeKind, what string) {
	if !p.prev.declares(object) {
		p.adopting(object, what)
		return
	}
	p.notPlanned(k, object, what)
}

// adopting refuses to adopt an object declared for the first time whose
// live shape differs: the plan never converts an object no definition owned.
func (p *planner) adopting(object, what string) {
	p.refuse(object, "adopting it, the database's differs: "+what+"; declare it as the database has it, or change the database first", nil)
}

// compareColumns matches the declared columns by name, adding the missing
// ones and comparing the rest, and reports the database's undeclared ones.
func (p *planner) compareColumns(t ownedTable, lt catalog.Table) {
	tp := tablePath(t.desc)
	liveCols := make(map[string]catalog.Column, len(lt.Columns))
	for _, c := range lt.Columns {
		liveCols[c.Name] = c
	}
	matched := map[string]bool{}
	// added is every declared column the table lacks, which an undeclared
	// live column of its type may be under an old name.
	var added []schema.Column
	for _, c := range inComparedOrder(t.desc, lt) {
		cp := tp + " column " + quote(c.Name)
		lc, ok := liveCols[c.Name]
		if !ok {
			added = append(added, c)
			p.addColumn(t, c, cp)
			continue
		}
		matched[c.Name] = true
		p.compareColumn(t, lt, c, lc, cp)
	}
	retired := p.h.retired[tp+" column"]
	for _, c := range lt.Columns {
		if matched[c.Name] {
			continue
		}
		cp := tp + " column " + quote(c.Name)
		if slices.Contains(retired, c.Name) {
			p.retiredLeft(cp)
			p.relaxRetired(t, lt, c, cp)
			continue
		}
		p.report(cp, "the database has this column and no definition declares it; left in place"+p.renameSuggestion(c, added))
	}
}

// renameSuggestion is what a report on the undeclared live column lc adds
// when a declared column the table lacks has its type: the two may be one
// column renamed, which a plan never guesses (spec 12.2), so it says how to
// tell it so. Empty when no added column has the type.
func (p *planner) renameSuggestion(lc catalog.Column, added []schema.Column) string {
	var names []string
	for _, c := range added {
		if catalog.CompareType(p.engine, c, lc) == catalog.TypeSame {
			names = append(names, quote(c.Name))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("; if it is the declared column %s under its old name, say so with RenameColumn(<the column>, %q), or the column is added empty beside it", strings.Join(names, " or "), lc.Name)
}

// compareColumn compares one declared column of t with the live one of its
// name, of lt. A type is compared whether it is portable or a raw spelling; a
// different one is refused when the owner adopts the column and changed
// (alterType) when it declared it before, and one the catalogue cannot
// compare is reported. Its nullability and default are compared as
// plan_default_null.go says. A change of identity is refused
// whether or not the owner declared the column before: no engine changes one
// in place, and dropping and adding the column is not a change a plan makes.
// A generated column is compared as plan_generated.go says. A collation is changed when the definition's changed since the
// owner's recorded state, and refused or reported otherwise, as
// plan_collation.go says.
func (p *planner) compareColumn(t ownedTable, lt catalog.Table, c schema.Column, lc catalog.Column, cp string) {
	var coll collationDecision
	p.collation, p.mysqlGroup = nil, nil
	if p.reads.collations {
		coll = p.decideCollation(lt, c, lc, cp)
		p.collation = coll.change
	}
	if p.engine == render.DialectMySQL {
		defer p.planMySQLColumn(t, lt, c, lc, cp)
	}
	planned := len(p.changes)
	verdict := catalog.CompareType(p.engine, c, lc)
	if verdict == catalog.TypeNotCompared && c.Raw != "" && p.prev.declares(cp) && bareType(p.prev.raws[cp]) != bareType(c.Raw) {
		// An ENUM spelled otherwise than column_type prints it, or a type
		// without the length it then has: the definition changed it.
		verdict = catalog.TypeDiffers
	}
	switch verdict {
	case catalog.TypeDiffers:
		what := fmt.Sprintf("type: live %s, declared %s", liveType(lc), declaredType(p.engine, c))
		if p.prev.declares(cp) && changeEngines[ChangeAlterType].on(p.engine) == supportRuns {
			p.alterType(t, c, lc, lt, cp, what)
		} else {
			p.differs(cp, ChangeAlterType, what)
		}
	case catalog.TypeNotCompared:
		// Only a MySQL raw spelling column_type prints otherwise reaches
		// here, with the spelling its recorded state has. It is reported on
		// every run.
		if c.Raw != "" {
			p.report(cp, fmt.Sprintf("its type is not compared (%s compares this raw type only as the catalogue prints it): live %s, declared %s; declare it as the database prints it to have it compared", p.engine, liveType(lc), c.Raw))
		}
	case catalog.TypeSame:
	}
	p.compareNullability(t.desc, lt, c, lc, cp)
	p.compareDefault(t.desc, c, lc, cp)
	if p.reads.identity && c.Identity != lc.Identity {
		p.refuse(cp, fmt.Sprintf("identity: live %s, declared %s; an identity is not changed in place, it needs the column dropped and added, which a plan never does", identityText(lc.Identity), identityText(c.Identity)), nil)
	}
	if p.reads.generated {
		p.compareGenerated(t, c, lc, cp)
	}
	if p.reads.collations {
		switch {
		case coll.refuse != "":
			p.refuse(cp, coll.refuse, nil)
		case coll.report != "":
			p.report(cp, coll.report)
		case coll.change != nil:
			p.planCollation(t, lt, c, cp, coll.change)
		}
	}
	retyped := slices.ContainsFunc(p.changes[planned:], func(ch change) bool { return ch.changeKind == ChangeAlterType })
	p.compareColumnSettings(t, lt, c, cp, retyped)
	p.compareComment(t.desc, c.Name, cp, c.Comment, lc.Comment)
}

// defaultCollationText names, for a message, the collation a column that
// states none takes: the table's default on MySQL, the database's on
// Postgres, BINARY on SQLite.
func defaultCollationText(engine string, lt catalog.Table) string {
	switch engine {
	case render.DialectMySQL:
		return "table's default, " + lt.Collation
	case render.DialectSQLite:
		return "default, " + catalog.SQLiteDefaultCollation
	}
	return "database's default, or its type's for a domain declared with a COLLATE"
}

// declaredNullable is whether the declared column holds NULL as the engine
// will have it: Postgres and MySQL make every primary-key column NOT NULL
// whatever its definition says; SQLite does not.
func declaredNullable(engine string, t schema.Table, c schema.Column) bool {
	if c.Nullable && engine != render.DialectSQLite && slices.Contains(t.PrimaryKey, c.Name) {
		return false
	}
	return c.Nullable
}

// liveType is the live column's type as a message names it: with its length
// and precision where the catalogue reads them (Postgres, MySQL), otherwise
// the declared type SQLite keeps.
func liveType(lc catalog.Column) string {
	if lc.ColumnType != "" {
		return lc.ColumnType
	}
	return lc.Type
}

// declaredType is the declared column's type as the engine spells it.
func declaredType(engine string, c schema.Column) string {
	if c.Raw != "" {
		return c.Raw
	}
	if s, ok := schema.EngineType(engine, c.Type); ok {
		return strings.ToLower(s)
	}
	return string(c.Type)
}

// defaultText is a default for a message, "none" for none.
func defaultText(s string) string {
	if !catalog.HasDefault(s) {
		return "none"
	}
	return s
}

// identityText is an identity kind for a message, "none" for none.
func identityText(k schema.IdentityKind) string {
	if k == schema.IdentityNone {
		return "none"
	}
	return string(k)
}

// deref is the string p points to, empty for nil.
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// cols is a column list for a message.
func cols(c []string) string { return "(" + strings.Join(c, ", ") + ")" }

// compareIndexes matches the declared indexes and engine indexes by name and
// the database's by what it reports. A missing index is added, an invalid one
// rebuilt, and one that differs from the owner's last declaration replaced
// (plan_index.go); a temporary index an interrupted replace left is dropped
// by the change of the index it was built for.
func (p *planner) compareIndexes(t ownedTable, lt catalog.Table) {
	tp := tablePath(t.desc)
	liveByName := map[string]schema.Index{}
	for _, ix := range lt.Indexes {
		liveByName[ix.Name] = ix
	}
	engineNames := map[string]bool{}
	for _, ix := range lt.EngineIndexes {
		engineNames[ix.Name] = true
	}
	invalid := map[string]bool{}
	for _, ix := range lt.InvalidIndexes {
		invalid[ix.Name] = true
	}
	exists := func(name string) bool { _, ok := liveByName[name]; return ok || engineNames[name] }
	matched := map[string]bool{}
	// leftover is the temporary index an interrupted replace of the index
	// named name left, if the database has one; it is matched, so it is never
	// judged undeclared, only dropped by the index's own change.
	leftover := func(name string) string {
		tmp := identifierLimits[p.engine].temporaryIndexName(name)
		if !exists(tmp) || p.engine == render.DialectSQLite {
			return ""
		}
		matched[tmp] = true
		return tmp
	}
	// MySQL names an unnamed key after its first column, numbered _2, _3
	// when that is taken, so such a one is matched by its columns.
	autoIndexFor := func(ix schema.Index) (string, bool) {
		if !ix.Unique || p.engine != render.DialectMySQL || ix.Name != "" {
			return "", false
		}
		for _, li := range lt.Indexes {
			if isMySQLKeyName(li.Name, ix.Columns[0]) && !matched[li.Name] && li.Unique && slices.Equal(li.Columns, ix.Columns) {
				return li.Name, true
			}
		}
		return "", false
	}
	claimed := map[string]bool{}
	if p.engine == render.DialectSQLite {
		claimed = claimedKeys(t.desc, lt)
	}
	var missing []indexChange
	for _, ix := range sortedIndexes(t.desc.Indexes) {
		ip := indexPath(tp, ix)
		name, held := ix.Name, uniqueNamed(lt, ix.Name)
		li, plain := liveByName[name]
		found := exists(name)
		renaming := false
		if p.engine == render.DialectSQLite && !engineNames[name] {
			k := p.findSQLiteKey(t, lt, ix, ip, matched, claimed)
			if k.refused {
				continue
			}
			li, plain, found, held = k.index, k.found, k.found, k.constraint
			if k.found {
				name = k.index.Name
			}
			if renaming = k.renamedFrom != ""; renaming {
				matched[k.renamedFrom] = true
				p.renameSQLiteKey(k, ip)
			}
		} else if auto, ok := autoIndexFor(ix); !found && ok {
			name, found = auto, true
			li, plain = liveByName[name]
		}
		if !found {
			missing = append(missing, indexChange{kind: ChangeAddIndex, t: t, name: ix.Name, desc: &ix, path: ip, why: "the database does not have it", leftover: leftover(ix.Name)})
			continue
		}
		matched[ix.Name], matched[name] = true, true
		if invalid[name] {
			p.planIndex(indexChange{kind: ChangeRebuildIndex, t: t, name: ix.Name, desc: &ix, path: ip, why: "the database holds it invalid, left by a failed concurrent build", leftover: leftover(ix.Name)})
			continue
		}
		what, differs := "the database's index has an expression key", true
		if plain {
			what, differs = p.indexDifference(t.desc, lt, ix, li, ip)
		}
		switch {
		case !differs:
			of, live := ix.Name, name
			if held != nil {
				live = held.Name
			}
			if of == "" {
				of = unnamedKeyName(p.engine, t.desc, ix)
			}
			p.compareIndexSettings(t, indexChange{t: t, name: ix.Name, desc: &ix, path: ip, leftover: leftover(ix.Name), held: held, live: live}, tp,
				p.objectSettings(t.desc, lt, schema.SettingOfIndex, of, live, ip))
		case !p.declaresIndex(tp, ix.Name, ip):
			p.adopting(ip, what)
		case plain && keyCollationDrift(ix, li, lt, p.prev.keyCollationsOf(ip)):
			p.refuse(ip, fmt.Sprintf("%s; the owner's recorded state declared the same key collations, so the index was changed outside the definitions: declare the collations it has to keep it, or change it back by hand", what), nil)
		default:
			p.planIndex(indexChange{kind: ChangeReplaceIndex, t: t, name: ix.Name, desc: &ix, path: ip, why: what, leftover: leftover(ix.Name), held: held})
		}
	}
	for _, ix := range sortedEngineIndexes(t.desc.EngineIndexes) {
		ip := tp + " engine_index " + quote(ix.Name)
		held := uniqueNamed(lt, ix.Name)
		if !exists(ix.Name) && held == nil {
			p.planIndex(indexChange{kind: ChangeAddIndex, t: t, name: ix.Name, path: ip, why: "the database does not have it", leftover: leftover(ix.Name)})
			continue
		}
		matched[ix.Name] = true
		if invalid[ix.Name] {
			p.planIndex(indexChange{kind: ChangeRebuildIndex, t: t, name: ix.Name, path: ip, why: "the database holds it invalid, left by a failed concurrent build", leftover: leftover(ix.Name)})
			continue
		}
		c := indexChange{t: t, name: ix.Name, path: ip, leftover: leftover(ix.Name), held: held, live: ix.Name}
		if engineNames[ix.Name] {
			p.compareIndexSettings(t, c, tp, p.objectSettings(t.desc, lt, schema.SettingOfIndex, ix.Name, ix.Name, ip))
			continue
		}
		li := liveByName[ix.Name]
		if held != nil {
			li = keyOf(lt, *held)
			matched[li.Name] = true
		}
		if _, kind := settingsOf(lt.Settings, schema.SettingOfIndex, ix.Name)[schema.SettingKind]; kind && held == nil {
			// A FULLTEXT or SPATIAL index, whose keys are columns too.
			p.compareIndexSettings(t, c, tp, p.objectSettings(t.desc, lt, schema.SettingOfIndex, ix.Name, ix.Name, ip))
			continue
		}
		if held == nil && p.keysAreColumns(t, ix.Name, li.Columns) {
			p.compareColumnKeys(t, lt, li, c, tp)
			continue
		}
		what := "the database's index is on " + cols(li.Columns) + ", with no expression among its keys"
		if !p.declaresIndex(tp, ix.Name, ip) {
			p.adopting(ip, what)
			continue
		}
		p.planIndex(indexChange{kind: ChangeReplaceIndex, t: t, name: ix.Name, path: ip, why: what, leftover: leftover(ix.Name), held: held})
	}
	for _, name := range exclusions(t.desc) {
		// The index of an exclusion constraint, which the table's settings
		// declare (compareExclusions).
		matched[name] = true
	}
	// A UNIQUE constraint is listed as its index, so one retired with
	// RetireConstraint is found here too.
	retired := slices.Concat(p.h.retired[tp+" index"], p.h.retired[tp+" constraint"])
	undeclared := p.undeclaredIndexes(lt, matched)
	// One its owner retires is spoken for: what is declared beside it takes
	// its place, or has more to it than the catalogue says, as a retired
	// index's INCLUDE.
	nobodys := slices.DeleteFunc(slices.Clone(undeclared), func(li schema.Index) bool { return slices.Contains(retired, li.Name) })
	for _, c := range missing {
		dup, ok := p.sameShape(t.desc, lt, *c.desc, nobodys)
		switch {
		case ok && c.name == "":
			p.refuse(c.path, fmt.Sprintf("the database has index %q with the same shape and no definition declares it; declaring this key would make a second copy. Declare that index by its name instead", dup), nil)
			continue
		case ok:
			p.refuse(c.path, fmt.Sprintf("the database has index %q with the same shape and no definition declares it; building %q would make a second copy. If it is the same index under its old name, say so with RenameIndex(<the index>, %q)", dup, c.name, dup), nil)
			continue
		}
		p.planIndex(c)
	}
	left := map[string]bool{}
	if p.engine == render.DialectSQLite {
		// Its index has a name of SQLite's own, and may be another
		// constraint's too.
		for _, name := range sortedNames(retired) {
			if u := uniqueNamed(lt, name); u != nil {
				left[u.Index] = true
				ip := tp + " index " + quote(name)
				p.retiredLeft(ip, ip, tp+" constraint "+quote(name))
			}
		}
	}
	for _, name := range undeclaredNames(lt, undeclared, matched) {
		ip := tp + " index " + quote(name)
		if slices.Contains(retired, name) {
			p.retiredLeft(ip, ip, tp+" constraint "+quote(name))
			continue
		}
		if left[name] {
			continue
		}
		p.report(ip, "the database has this index and no definition declares it; left in place")
	}
}

// keysAreColumns reports whether the CREATE INDEX t's builder carries for name
// has the columns given for its keys, in their order, though it writes them as
// expressions: Postgres and SQLite keep ("name") as the column it is, with a
// COLLATE inside the parentheses too, so the index the database has is the one
// declared. False when a key is more than a column, and true, nothing being
// known against the index, when no builder carries it.
func (p *planner) keysAreColumns(t ownedTable, name string, columns []string) bool {
	var build func() (ddl.Script, error)
	var err error
	switch p.engine {
	case render.DialectPostgres:
		build, _, err = carriedIndex[pg.Dialect](t.def, name, false)
	case render.DialectSQLite:
		build, _, err = carriedIndex[sqliteddl.Dialect](t.def, name, false)
	default:
		// MySQL refuses a column written as an expression.
		return false
	}
	if err != nil {
		return true
	}
	script, err := build()
	if err != nil || len(script) != 1 {
		return false
	}
	keys := make([]string, len(columns))
	for i, c := range columns {
		keys[i] = `\(*(?:` + regexp.QuoteMeta(p.cfg.Dialect.QuoteIdent(c)) + `|` + regexp.QuoteMeta(c) + `)(?: COLLATE [^,()]+)?\)*(?: [^,()]*)?`
	}
	on := regexp.QuoteMeta(" ON ") + `(?:\S+\.)?` + regexp.QuoteMeta(p.cfg.Dialect.QuoteIdent(t.desc.Name)) + `(?: USING \S+)? \(`
	is, err := regexp.MatchString(on+strings.Join(keys, ", ")+`\)(?: |$)`, script[0].SQL)
	return err == nil && is
}

// keyPath is the path an unnamed key, which only MySQL declares, has in a
// plan and a finding: its table's path, the word key, and its columns as the
// encoding lists them. The encoding numbers unnamed indexes (index #1) in
// the order of their lines, so a key's number moves when another is
// declared before it; its columns do not, and they are its identity.
func keyPath(table string, columns []string) string { return table + " key " + listText(columns) }

// indexPath is a declared index's path in a plan: under its name, or for an
// unnamed key under its columns (keyPath).
func indexPath(table string, ix schema.Index) string {
	if ix.Name == "" {
		return keyPath(table, ix.Columns)
	}
	return table + " index " + quote(ix.Name)
}

// unnamedKeyName is the name MySQL gives the unnamed key ix of t, which is the
// one its settings are under.
func unnamedKeyName(engine string, t schema.Table, ix schema.Index) string {
	i := slices.IndexFunc(t.Indexes, func(d schema.Index) bool { return d.Name == "" && slices.Equal(d.Columns, ix.Columns) })
	return namedIndexes(engine, t)[i].Name
}

// isMySQLKeyName reports whether name is one MySQL gives an unnamed key whose
// first column is first: first itself, or first_<n> for a number n of 2 or
// more, which it uses when the name is taken on the table (measured on 8.4).
func isMySQLKeyName(name, first string) bool {
	if name == first {
		return true
	}
	n, ok := strings.CutPrefix(name, first+"_")
	if !ok || n == "" || n[0] == '0' {
		return false
	}
	v, err := strconv.Atoi(n)
	return err == nil && v >= 2
}

// isSQLiteAutoIndex reports whether a SQLite index is one the engine made for
// a UNIQUE or PRIMARY KEY constraint.
func isSQLiteAutoIndex(name string) bool { return strings.HasPrefix(name, "sqlite_autoindex_") }

// sortedIndexes is indexes sorted by name, a copy.
func sortedIndexes(ixs []schema.Index) []schema.Index {
	out := slices.Clone(ixs)
	slices.SortFunc(out, func(a, b schema.Index) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// sortedEngineIndexes is engine indexes sorted by name, a copy.
func sortedEngineIndexes(ixs []schema.EngineIndexRef) []schema.EngineIndexRef {
	out := slices.Clone(ixs)
	slices.SortFunc(out, func(a, b schema.EngineIndexRef) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// undeclaredIndexes is the database's plain indexes no declaration matched,
// leaving out the ones the engine made itself: MySQL's index for a foreign
// key, named after the constraint or, for an unnamed one, its first column.
func (p *planner) undeclaredIndexes(lt catalog.Table, matched map[string]bool) []schema.Index {
	var out []schema.Index
	for _, li := range lt.Indexes {
		if matched[li.Name] || p.engineMade(li, lt) {
			continue
		}
		out = append(out, li)
	}
	return out
}

// engineMade reports whether a live index is one the engine made for a
// foreign key, which nobody declares (spec 7.3).
func (p *planner) engineMade(li schema.Index, lt catalog.Table) bool {
	if p.engine != render.DialectMySQL {
		return false
	}
	for _, fk := range lt.ForeignKeys {
		if li.Name == fk.Name || len(fk.Columns) > 0 && li.Name == fk.Columns[0] && slices.Equal(li.Columns, fk.Columns) {
			return true
		}
	}
	return false
}

// undeclaredNames is the names of the undeclared plain indexes and of the
// engine indexes no declaration matched, sorted.
func undeclaredNames(lt catalog.Table, undeclared []schema.Index, matched map[string]bool) []string {
	var names []string
	for _, ix := range undeclared {
		names = append(names, ix.Name)
	}
	for _, ix := range lt.EngineIndexes {
		if !matched[ix.Name] {
			names = append(names, ix.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// sameShape is the name of the first of undeclared, live indexes, with the shape of
// the declared ix, its columns, uniqueness, key orders and predicate, and
// whether there is one: building ix would make a second copy of it (decision
// A12). A predicate the engine could not compare is not the same shape. What
// the index is beside its keys (factsDifference) is not looked at: another
// method or another INCLUDE still reads as the index under its old name.
func (p *planner) sameShape(t schema.Table, lt catalog.Table, ix schema.Index, undeclared []schema.Index) (string, bool) {
	ix.Method = ""
	for _, li := range undeclared {
		if _, differ := p.indexDifference(t, lt, ix, li, ""); !differ {
			return li.Name, true
		}
	}
	return "", false
}

// indexDifference says how a declared index differs from a live one of lt,
// and whether it does: its columns, its uniqueness and whether a unique one
// counts NULL as a value (NULLS NOT DISTINCT), the key orders it states,
// the collations its keys state of their own (catalog.KeyCollationDifference),
// what it is beside its keys (factsDifference) and its predicate. Two predicates whose texts differ are judged by the
// engine's answer canonicalise gathered; one it could not give is reported
// once, when the owner adopts the index (path not empty and not declared
// before), and otherwise not judged.
func (p *planner) indexDifference(t schema.Table, lt catalog.Table, ix, li schema.Index, path string) (string, bool) {
	var what []string
	if !slices.Equal(ix.Columns, li.Columns) {
		what = append(what, fmt.Sprintf("columns: live %s, declared %s", cols(li.Columns), cols(ix.Columns)))
	} else if d, l := catalog.KeyCollationDifference(ix.Columns, ix.Collations, li.Collations, lt); d != nil {
		what = append(what, fmt.Sprintf("key collations: live %s, declared %s", strings.Join(l, ", "), strings.Join(d, ", ")))
	}
	if ix.Unique != li.Unique {
		what = append(what, fmt.Sprintf("unique: live %t, declared %t", li.Unique, ix.Unique))
	} else if ix.Unique && ix.NullsNotDistinct != li.NullsNotDistinct {
		what = append(what, fmt.Sprintf("nulls not distinct: live %t, declared %t", li.NullsNotDistinct, ix.NullsNotDistinct))
	}
	if d, l := catalog.OrderDifference(ix, li); d != nil {
		what = append(what, fmt.Sprintf("order: live %s, declared %s", strings.Join(l, ", "), strings.Join(d, ", ")))
	}
	what = append(what, factsDifference(ix, li)...)
	switch {
	case (ix.Where == "") != (li.Where == ""):
		what = append(what, fmt.Sprintf("predicate: live %s, declared %s", whereText(li.Where), whereText(ix.Where)))
	case ix.Where != "":
		switch m, why := p.canon.predicate(t, ix.Where, li.Where); m {
		case catalog.PredicateDifferent:
			what = append(what, fmt.Sprintf("predicate: live WHERE %s, declared WHERE %s", li.Where, ix.Where))
		case catalog.PredicateNotCompared:
			if path == "" {
				return "the predicates could not be compared", true
			}
			if !p.prev.declares(path) {
				p.report(path, fmt.Sprintf("adopted without comparing its predicate (%s): live WHERE %s, declared WHERE %s; check it by eye", why, li.Where, ix.Where))
			}
		case catalog.PredicateSame:
		}
	}
	return strings.Join(what, "; "), len(what) > 0
}

// factsDifference says how a declared index differs from a live one in its
// access method, its INCLUDE columns and its keys' operator classes, when both
// state them (schema.Index.Method): MySQL and SQLite never do, nor a
// description written by hand before there was a place for them. A key that
// names no class has the default one for its type, which the catalogue names
// and marks. The classes of another method or of other keys are not compared.
// What else an index is, its storage parameters among them, is settings.go's.
func factsDifference(ix, li schema.Index) []string {
	if ix.Method == "" || li.Method == "" {
		return nil
	}
	var what []string
	if ix.Method != li.Method {
		what = append(what, fmt.Sprintf("method: live %s, declared %s", li.Method, ix.Method))
	}
	if !slices.Equal(ix.Include, li.Include) {
		what = append(what, fmt.Sprintf("included columns: live %s, declared %s", cols(li.Include), cols(ix.Include)))
	}
	if ix.Method != li.Method || !slices.Equal(ix.Columns, li.Columns) {
		return what
	}
	for i, c := range ix.Columns {
		d, l := opClassAt(ix, i), opClassAt(li, i)
		if d.Name != l.Name && (d.Name != "" || !l.Default) {
			what = append(what, fmt.Sprintf("operator class of %s: live %s, declared %s", c, cmp.Or(l.Name, "the default"), cmp.Or(d.Name, "the default")))
		}
	}
	return what
}

// opClassAt is the operator class of key i of ix, the zero value, the default
// one, when it states none.
func opClassAt(ix schema.Index, i int) schema.OpClass {
	if i < len(ix.OpClasses) {
		return ix.OpClasses[i]
	}
	return schema.OpClass{}
}

// keyCollationDrift reports whether the declared index ix differs from the
// live li of lt in its keys' own collations while its declaration states the
// same ones the owner's recorded state did, recorded, in the encoding's list
// form: the database's index was changed outside the definitions. Such a
// difference is refused, never rebuilt away, as a column's collation drift
// is (decision K2): the collation a unique key compares under is what it
// enforces. A state written before key collations were encoded recorded
// none, which reads as the definition having stated none.
func keyCollationDrift(ix, li schema.Index, lt catalog.Table, recorded string) bool {
	if !slices.Equal(ix.Columns, li.Columns) {
		return false
	}
	if d, _ := catalog.KeyCollationDifference(ix.Columns, ix.Collations, li.Collations, lt); d == nil {
		return false
	}
	declared := ""
	if slices.ContainsFunc(ix.Collations, func(c string) bool { return c != "" }) {
		declared = listText(ix.Collations)
	}
	return declared == recorded
}

// whereText is a predicate for a message, "none" for none.
func whereText(w string) string {
	if w == "" {
		return "none"
	}
	return "WHERE " + w
}

// compareForeignKeys matches the declared foreign keys by name, and on SQLite
// one the database has under no such name by a rename hint, or by columns and
// referenced table, since a table an older release or another tool made may
// give it another name or none. A missing one is added and one the database holds NOT VALID validated (plan_constraint.go);
// one whose shape differs is refused, since a foreign key is not changed in
// place.
func (p *planner) compareForeignKeys(ot ownedTable, lt catalog.Table) {
	t := ot.desc
	tp := tablePath(t)
	notValid := map[string]bool{}
	for _, n := range lt.NotValid {
		notValid[n] = true
	}
	used := map[int]bool{}
	byName := func(name string) int {
		return slices.IndexFunc(lt.ForeignKeys, func(g schema.ForeignKey) bool { return name != "" && g.Name == name })
	}
	find := func(fk schema.ForeignKey) int {
		i := byName(fk.Name)
		if i >= 0 || p.engine != render.DialectSQLite {
			return i
		}
		for _, old := range p.h.renamedFrom[tp+" foreign_key "+quote(fk.Name)] {
			if i := byName(old); i >= 0 {
				return i
			}
		}
		return slices.IndexFunc(lt.ForeignKeys, func(g schema.ForeignKey) bool {
			return !slices.ContainsFunc(t.ForeignKeys, func(o schema.ForeignKey) bool { return o.Name == g.Name }) &&
				slices.Equal(g.Columns, fk.Columns) && catalog.SameReference(fk.RefTable, g.RefTable, p.live.DefaultSchema)
		})
	}
	fks := slices.Clone(t.ForeignKeys)
	slices.SortFunc(fks, func(a, b schema.ForeignKey) int { return strings.Compare(a.Name, b.Name) })
	for _, fk := range fks {
		fp := tp + " foreign_key " + quote(fk.Name)
		i := find(fk)
		if i < 0 {
			p.planConstraint(constraintChange{kind: ChangeAddForeignKey, t: ot, name: fk.Name, path: fp, why: "the database does not have it", fk: &fk})
			continue
		}
		used[i] = true
		g := lt.ForeignKeys[i]
		if what, ok := foreignKeyDifference(fk, g, p.live.DefaultSchema); ok {
			if p.prev.declares(fp) {
				p.refuse(fp, what+"; a foreign key is not changed in place: declare the new one under a new name", nil)
			} else {
				p.adopting(fp, what)
			}
			continue
		}
		p.compareConstraintSettings(ot, lt, constraintChange{t: ot, name: fk.Name, path: fp, fk: &fk}, g.Name)
		if p.engine == render.DialectSQLite && g.Name != fk.Name && slices.Contains(p.h.renamedFrom[fp], g.Name) {
			p.needRename(fp, g.Name, nil)
			continue
		}
		if notValid[g.Name] {
			p.planConstraint(constraintChange{kind: ChangeValidateConstraint, t: ot, name: fk.Name, path: fp, why: "the database holds it NOT VALID", fk: &fk})
		}
	}
	retired := p.h.retired[tp+" constraint"]
	for i, g := range lt.ForeignKeys {
		if used[i] {
			continue
		}
		name := g.Name
		if name == "" {
			name = "on " + cols(g.Columns)
		}
		fp := tp + " foreign_key " + quote(name)
		if slices.Contains(retired, g.Name) {
			p.retiredLeft(fp, tp+" constraint "+quote(g.Name))
			continue
		}
		p.report(fp, fmt.Sprintf("the database has a foreign key %s to %s and no definition declares it; left in place", cols(g.Columns), g.RefTable))
	}
}

// sqliteRenamedCheck is the old name a rename hint gives the declared check
// at path, when the run is on SQLite and the live table has a check of that
// name, and whether it does.
func (p *planner) sqliteRenamedCheck(path string, live map[string]schema.Check) (string, bool) {
	if p.engine != render.DialectSQLite {
		return "", false
	}
	for _, old := range p.h.renamedFrom[path] {
		if _, ok := live[old]; ok {
			return old, true
		}
	}
	return "", false
}

// foreignKeyDifference says how a declared foreign key differs from the live
// one, and whether it does.
func foreignKeyDifference(fk, g schema.ForeignKey, defaultSchema string) (string, bool) {
	var what []string
	if !slices.Equal(fk.Columns, g.Columns) {
		what = append(what, fmt.Sprintf("columns: live %s, declared %s", cols(g.Columns), cols(fk.Columns)))
	}
	if !catalog.SameReference(fk.RefTable, g.RefTable, defaultSchema) || !slices.Equal(fk.RefColumns, g.RefColumns) {
		what = append(what, fmt.Sprintf("references: live %s%s, declared %s%s", g.RefTable, cols(g.RefColumns), fk.RefTable, cols(fk.RefColumns)))
	}
	if a, b := catalog.NormalAction(fk.OnDelete), catalog.NormalAction(g.OnDelete); a != b {
		what = append(what, fmt.Sprintf("on delete: live %s, declared %s", b, a))
	}
	if a, b := catalog.NormalAction(fk.OnUpdate), catalog.NormalAction(g.OnUpdate); a != b {
		what = append(what, fmt.Sprintf("on update: live %s, declared %s", b, a))
	}
	return strings.Join(what, "; "), len(what) > 0
}

// compareChecks matches the declared checks by name. Two predicates whose
// texts differ are judged by the engine's answer canonicalise gathered; one
// it could not give is reported once, when the owner adopts the check. A
// missing check is added, one whose predicate changed since the owner last
// declared it replaced, and one the database holds NOT VALID validated
// (plan_constraint.go); adopting a check whose predicate differs is refused.
func (p *planner) compareChecks(ot ownedTable, lt catalog.Table) {
	t := ot.desc
	tp := tablePath(t)
	liveByName := map[string]schema.Check{}
	for _, c := range lt.Checks {
		liveByName[c.Name] = c
	}
	notValid := map[string]bool{}
	for _, n := range lt.NotValid {
		notValid[n] = true
	}
	matched := map[string]bool{}
	checks := slices.Clone(t.Checks)
	slices.SortFunc(checks, func(a, b schema.Check) int { return strings.Compare(a.Name, b.Name) })
	for _, c := range checks {
		cp := tp + " check " + quote(c.Name)
		lc, ok := liveByName[c.Name]
		if !ok {
			if old, renamed := p.sqliteRenamedCheck(cp, liveByName); renamed {
				// SQLite renames a check only by rebuilding the table, so
				// the rename is the rebuild's, not a change of the rename
				// phase (plan_rename.go).
				matched[old] = true
				p.needRename(cp, old, violationsCheck(tableRef(t).Qualified(p.cfg.Dialect), t.PrimaryKey, c))
				if m, _ := catalog.PredicatesByText(t, c.Expr, liveByName[old].Expr); m != catalog.PredicateSame {
					// A rule that may have changed with its name is not put
					// off as a name is.
					p.rebuild[len(p.rebuild)-1].nameOnly = false
				}
				continue
			}
			if addedWithItsColumn(ot.def, c.Name, lt) {
				// The column's ADD COLUMN, or the rebuild that adds it,
				// writes the check inside the column (ddl.ColumnChecker).
				continue
			}
			p.planConstraint(constraintChange{kind: ChangeAddCheck, t: ot, name: c.Name, path: cp, why: "the database does not have it", check: &c})
			continue
		}
		matched[c.Name] = true
		switch m, why := p.canon.predicate(t, c.Expr, lc.Expr); m {
		case catalog.PredicateDifferent:
			what := fmt.Sprintf("predicate: live %s, declared %s", lc.Expr, c.Expr)
			if !p.prev.declares(cp) {
				p.adopting(cp, what)
				continue
			}
			p.planConstraint(constraintChange{kind: ChangeReplaceCheck, t: ot, name: c.Name, path: cp, why: what, check: &c, widens: checkWidens(p.prev.checkOf(cp), c.Expr)})
			continue
		case catalog.PredicateNotCompared:
			switch recorded := p.prev.checkOf(cp); {
			case !p.prev.declares(cp):
				p.report(cp, fmt.Sprintf("adopted without comparing its predicate (%s): live %s, declared %s; check it by eye", why, lc.Expr, c.Expr))
			case p.engine == render.DialectMySQL && recorded != "" && recorded != c.Expr:
				// MySQL reprints a predicate (parentheses, backticks,
				// character sets), so the text cannot judge it; a
				// definition changed since the recorded state is the
				// change, as for an expression default (decision A5).
				p.planConstraint(constraintChange{kind: ChangeReplaceCheck, t: ot, name: c.Name, path: cp,
					why: fmt.Sprintf("predicate: live %s, declared %s; the definition changed since the recorded state", lc.Expr, c.Expr), check: &c, widens: checkWidens(recorded, c.Expr)})
				continue
			}
		case catalog.PredicateSame:
		}
		planned := len(p.constraintChanges)
		p.compareConstraintSettings(ot, lt, constraintChange{t: ot, name: c.Name, path: cp, check: &c}, lc.Name)
		if notValid[c.Name] && len(p.constraintChanges) == planned {
			p.planConstraint(constraintChange{kind: ChangeValidateConstraint, t: ot, name: c.Name, path: cp, why: "the database holds it NOT VALID", check: &c})
		}
	}
	retired := p.h.retired[tp+" constraint"]
	names := make([]string, 0, len(lt.Checks))
	for _, c := range lt.Checks {
		if !matched[c.Name] {
			names = append(names, c.Name)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		cp := tp + " check " + quote(n)
		if slices.Contains(retired, n) {
			p.retiredLeft(cp, tp+" constraint "+quote(n))
			continue
		}
		p.report(cp, "the database has this check and no definition declares it; left in place")
	}
}
