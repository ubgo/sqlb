package ddl

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// ErrForeignColumn is returned when a statement is given a column declared on
// another table. CREATE TABLE users with Column(sessions.UserID) would create
// a column the queries read from a different table, which is the drift this
// package exists to prevent.
var ErrForeignColumn = errors.New("sqlb/ddl: column belongs to another table")

// ErrDuplicateColumn is returned when a CREATE TABLE defines one column twice.
var ErrDuplicateColumn = errors.New("sqlb/ddl: column defined twice")

// ErrNoColumns is returned by Build for a CREATE TABLE given an empty list
// through Columns. Column takes at least one column, so the empty table does
// not compile there; a list's length is only known when the statement is
// built, and an empty one is refused rather than rendered as a table SQLite
// rejects and Postgres creates with no columns at all.
var ErrNoColumns = errors.New("sqlb/ddl: CREATE TABLE needs at least one column")

// ErrUnknownPosition is returned for an engine clause aimed at a position the
// statement does not render; the clause would otherwise vanish.
var ErrUnknownPosition = errors.New("sqlb/ddl: clause asks for a position this statement does not render")

// createCore is what CREATE TABLE and its complete form share.
type createCore[D render.Dialect] struct {
	dialect     D
	table       expr.Table
	ifNotExists bool
	columns     []ColumnSpec
	constraints []Constraint
	clauses     []TableClause[D]
	indexes     []CarriedIndex[D]
	// under is the name the CREATE TABLE writes when it is not the table's
	// own, set only by BuildUnder; every check is still made against table.
	under expr.Table
}

func (c createCore[D]) derive() createCore[D] {
	c.columns = slices.Clone(c.columns)
	c.constraints = slices.Clone(c.constraints)
	c.clauses = slices.Clone(c.clauses)
	c.indexes = slices.Clone(c.indexes)
	return c
}

// CreateTable is a CREATE TABLE with no column yet. It has no Build: a table
// with no column is rejected by SQLite and useless on Postgres, so the
// statement is not complete until Column has been called, and the incomplete
// form cannot be built. That is a type, not a check.
type CreateTable[D render.Dialect] struct{ core createCore[D] }

// CreateTableReady is a CREATE TABLE with at least one column. It is the only
// form with Build.
type CreateTableReady[D render.Dialect] struct{ core createCore[D] }

// NewCreateTable starts a CREATE TABLE of t for d. The dialect is in the type,
// so an engine's table clause for another engine does not compile; an engine
// package spells this pg.CreateTable(t) or sqlite.CreateTable(t).
func NewCreateTable[D render.Dialect](d D, t expr.Table) *CreateTable[D] {
	return &CreateTable[D]{core: createCore[D]{dialect: d, table: t}}
}

// IfNotExists makes the statement do nothing when the table exists. It checks
// the name only, not the shape: a table that exists with other columns is left
// as it is.
func (c *CreateTable[D]) IfNotExists() *CreateTable[D] {
	n := c.core.derive()
	n.ifNotExists = true
	return &CreateTable[D]{core: n}
}

// Constraint adds universal table constraints.
func (c *CreateTable[D]) Constraint(cs ...Constraint) *CreateTable[D] {
	n := c.core.derive()
	n.constraints = append(n.constraints, cs...)
	return &CreateTable[D]{core: n}
}

// Clause adds engine clauses typed to this statement's dialect.
func (c *CreateTable[D]) Clause(cs ...TableClause[D]) *CreateTable[D] {
	n := c.core.derive()
	n.clauses = append(n.clauses, cs...)
	return &CreateTable[D]{core: n}
}

// Column adds the first columns, and so completes the statement. It takes at
// least one, so an empty call does not compile.
func (c *CreateTable[D]) Column(first ColumnSpec, more ...ColumnSpec) *CreateTableReady[D] {
	n := c.core.derive()
	n.columns = append(append(n.columns, first), more...)
	return &CreateTableReady[D]{core: n}
}

// Columns adds the columns of a list, for a caller that holds its column
// definitions in a slice, and so completes the statement:
// Columns(defs) is Column(defs[0], defs[1:]...) without the indexing.
//
// The guarantee Column gives as a type, that a CREATE TABLE has a column, a
// slice cannot give, because its length is a value. So it is kept at the one
// place a value can be checked: an empty list fails Build, and Describe, with
// ErrNoColumns, and no statement with no column is ever rendered. The method
// takes a slice and not a variadic list on purpose, so Columns() with nothing
// in it is not a spelling anyone writes by accident; Column stays the form for
// columns written out, where an empty call does not compile.
func (c *CreateTable[D]) Columns(cols []ColumnSpec) *CreateTableReady[D] {
	n := c.core.derive()
	n.columns = append(n.columns, cols...)
	return &CreateTableReady[D]{core: n}
}

// IfNotExists makes the statement do nothing when the table exists.
func (c *CreateTableReady[D]) IfNotExists() *CreateTableReady[D] {
	n := c.core.derive()
	n.ifNotExists = true
	return &CreateTableReady[D]{core: n}
}

// Column adds columns.
func (c *CreateTableReady[D]) Column(cols ...ColumnSpec) *CreateTableReady[D] {
	n := c.core.derive()
	n.columns = append(n.columns, cols...)
	return &CreateTableReady[D]{core: n}
}

// Constraint adds universal table constraints.
func (c *CreateTableReady[D]) Constraint(cs ...Constraint) *CreateTableReady[D] {
	n := c.core.derive()
	n.constraints = append(n.constraints, cs...)
	return &CreateTableReady[D]{core: n}
}

// Clause adds engine clauses typed to this statement's dialect.
func (c *CreateTableReady[D]) Clause(cs ...TableClause[D]) *CreateTableReady[D] {
	n := c.core.derive()
	n.clauses = append(n.clauses, cs...)
	return &CreateTableReady[D]{core: n}
}

// Table is the table the statement creates, for a builder that composes a
// CREATE TABLE into a larger script, as SQLite's table rebuild does.
func (c *CreateTableReady[D]) Table() expr.Table { return c.core.table }

// Dialect is the dialect the statement was started with, the value NewCreateTable
// (or an engine's CreateTable) was given. It returns render.Dialect rather than
// D because its caller holds the statement behind an interface that cannot name
// D: contrib/migrate takes every table as a Build-and-Describe value and refuses
// one written for another engine than the database it runs against, since its
// defaults and predicates are text in this dialect. A statement started with a
// runtime dialect (D is render.Dialect) gives back the value it was given; a
// zero statement gives back D's zero value, nil for that form.
func (c *CreateTableReady[D]) Dialect() render.Dialect { return c.core.dialect }

// The four readers below give back the parts of the statement, so a caller
// that must render other statements from what the author declared, such as
// contrib/migrate's planner writing ADD COLUMN or ADD CONSTRAINT for a table
// that already exists, uses the author's own typed values instead of
// re-deriving SQL text. They decide nothing: what to emit stays with the
// caller (ADR-0003).
//
// Each is named for the type it returns rather than for the method that adds
// the part. CreateTable.Columns(list) is a builder, so a reader called Columns
// on this type would mean "add" on one form of the statement and "read" on the
// other.

// ColumnSpecs is the statement's columns, in the order they were given. The
// slice is a copy: changing it never changes the statement, which stays the
// immutable value every method here derives from. The specs themselves are
// shared, which is safe because the definitions this module makes, Column's
// ColumnDef and the engines' own, are values.
func (c *CreateTableReady[D]) ColumnSpecs() []ColumnSpec { return slices.Clone(c.core.columns) }

// Constraints is the statement's universal table constraints, given through
// Constraint, in the order they were given. The slice is a copy: changing it
// never changes the statement.
func (c *CreateTableReady[D]) Constraints() []Constraint { return slices.Clone(c.core.constraints) }

// TableClauses is the statement's engine clauses, given through Clause, in the
// order they were given. It includes the column clauses, an identity, a
// generated expression or a collation, each a ColumnClause naming its column
// through Target, which is how a caller finds the clauses of one column to add
// it with. The slice is a copy: changing it never changes the statement.
func (c *CreateTableReady[D]) TableClauses() []TableClause[D] { return slices.Clone(c.core.clauses) }

// CarriedIndexes is the indexes the statement carries, given through Index, in
// the order they were given, each able to build and describe itself. The slice
// is a copy: changing it never changes the statement. The indexes themselves
// are shared, which is safe because an index statement, like this one, derives
// a new value from every method rather than changing itself.
func (c *CreateTableReady[D]) CarriedIndexes() []CarriedIndex[D] { return slices.Clone(c.core.indexes) }

// Build renders the statement, then each clause at PositionAfter as a
// statement of its own, then one CREATE INDEX per index it carries, each in
// the order given: the CREATE TABLE is always the first statement of the
// Script, which a builder composing it into a larger script, SQLite's table
// rebuild, relies on. Every value in it is a literal, so the Script carries
// no arguments.
func (c *CreateTableReady[D]) Build() (Script, error) {
	return c.core.build()
}

// ErrUnderOwnName is returned by BuildUnder for a name that is the table's
// own or empty: the statement is meant to create the table beside the one it
// replaces, which a single schema cannot hold under one name.
var ErrUnderOwnName = errors.New("sqlb/ddl: BuildUnder needs a name other than the table's own")

// BuildUnder renders the statement as Build does, with one difference: the
// CREATE TABLE creates the table named t instead of its own. It exists for a
// table rebuild, which creates the declared table beside the old one, copies
// the rows, drops the old one and renames the new one into its place, so the
// table ends with exactly the definition its author declared. Every check
// Build makes is still made against the declared table, so a column or
// constraint of another table fails as it does there, and the statements
// after the CREATE TABLE and the indexes it carries still name the declared
// table: they are meant to run once t has been renamed to it. A name that is
// empty or the table's own is ErrUnderOwnName.
func (c *CreateTableReady[D]) BuildUnder(t expr.Table) (Script, error) {
	if t.Name == "" || t.Name == c.core.table.Name && t.Schema == c.core.table.Schema {
		return nil, ErrUnderOwnName
	}
	core := c.core
	core.under = t
	return core.build()
}

// build renders the statement, the CREATE TABLE under core.under when it is
// set; Build and BuildUnder say what the Script holds.
func (c createCore[D]) build() (Script, error) {
	if c.table.Name == "" {
		return nil, ErrZeroValue
	}
	if len(c.columns) == 0 {
		return nil, ErrNoColumns
	}
	indexes, err := c.buildIndexes()
	if err != nil {
		return nil, err
	}
	a, err := inlineArgs(c.dialect)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	c.write(&b, a)
	if err := a.Err(); err != nil {
		return nil, err
	}
	after := c.writeAfter(a)
	if err := a.Err(); err != nil {
		return nil, err
	}
	script := Script{{SQL: b.String(), Transactional: true}}
	for _, sql := range after {
		script = append(script, Statement{SQL: sql, Transactional: true})
	}
	return append(script, indexes...), nil
}

// writeAfter renders each clause at PositionAfter, in the order given, as the
// text of a statement of its own. write has already checked them, and it
// renders them bare, as every clause of the statement is: the statement
// declares no alias, so a column one names cannot go through one either.
func (c createCore[D]) writeAfter(a *render.Args) []string {
	var out []string
	for _, cl := range c.clauses {
		if cl.Position() != PositionAfter {
			continue
		}
		var b strings.Builder
		writeBare(&b, a, cl)
		out = append(out, b.String())
	}
	return out
}

func (c createCore[D]) write(b *strings.Builder, a *render.Args) {
	d := a.Dialect()
	byPos := map[Position][]TableClause[D]{}
	for _, cl := range c.clauses {
		if !slices.Contains(PositionValues, cl.Position()) {
			a.Fail(fmt.Errorf("%w: %d", ErrUnknownPosition, cl.Position()))
			return
		}
		byPos[cl.Position()] = append(byPos[cl.Position()], cl)
	}

	b.WriteString(kwCreate)
	for _, cl := range byPos[PositionModifier] {
		b.WriteString(sepSpace)
		writeBare(b, a, cl)
	}
	b.WriteString(sepSpace)
	b.WriteString(kwTable)
	b.WriteString(sepSpace)
	if c.ifNotExists {
		b.WriteString(kwIfNotExists)
		b.WriteString(sepSpace)
	}
	written := c.table
	if c.under.Name != "" {
		written = c.under
	}
	b.WriteString(written.Qualified(d))
	b.WriteString(sepSpace)
	b.WriteString(parOpen)

	seen := map[string]bool{}
	for _, col := range c.columns {
		seen[col.ColumnName()] = true
	}
	extras, ok := c.columnExtras(a, byPos[PositionColumn], seen)
	if !ok {
		return
	}
	// Every position but the column one, which columnExtras checked: a
	// PARTITION BY key names columns from the option position, and a clause
	// is checked wherever it renders, a statement of its own after the table
	// included.
	for _, pos := range []Position{PositionModifier, PositionElement, PositionOption, PositionAfter} {
		for _, cl := range byPos[pos] {
			if !c.checkNamed(a, cl, seen) {
				return
			}
		}
	}
	defined := map[string]bool{}
	n := 0
	sep := func() {
		if n > 0 {
			b.WriteString(sepComma)
		}
		n++
	}
	for _, col := range c.columns {
		if !sameTable(col.ColumnTable(), c.table) {
			a.Fail(fmt.Errorf("%w: %s is declared on %s, not %s", ErrForeignColumn, col.ColumnName(), col.ColumnTable().Name, c.table.Name))
			return
		}
		if defined[col.ColumnName()] {
			a.Fail(fmt.Errorf("%w: %s", ErrDuplicateColumn, col.ColumnName()))
			return
		}
		defined[col.ColumnName()] = true
		sep()
		col.WriteColumn(b, a, extras[col.ColumnName()])
	}
	for _, con := range c.constraints {
		if !c.checkTable(a, con) {
			return
		}
		sep()
		con.WriteConstraint(b, a)
	}
	for _, cl := range byPos[PositionElement] {
		sep()
		writeBare(b, a, cl)
	}
	b.WriteString(parClose)
	prevListed := false
	if !c.checkWhole(a) {
		return
	}
	for _, cl := range orderOptions(byPos[PositionOption]) {
		_, listed := cl.(ListedOption)
		if listed && prevListed {
			b.WriteString(sepComma)
		} else {
			b.WriteString(sepSpace)
		}
		writeBare(b, a, cl)
		prevListed = listed
	}
}

// columnExtras renders every column clause and files it under the column it
// names. A clause naming no column, a column of another table, or one the
// statement does not define fails Build rather than vanishing.
func (c createCore[D]) columnExtras(a *render.Args, cls []TableClause[D], defined map[string]bool) (map[string]ColumnExtras, bool) {
	out := map[string]ColumnExtras{}
	// Ranked column clauses are sorted by the same rule as table options, so
	// clauses sharing a part render in the order the engine's grammar
	// requires. Sorting the whole list rather than each column's is correct
	// because the sort is stable: every column's own clauses keep their
	// relative rank order, and clauses for different columns land in
	// different entries of out. See OptionRank.
	for _, cl := range orderOptions(cls) {
		cc, ok := cl.(ColumnClause[D])
		if !ok || cc.Target() == nil {
			a.Fail(ErrNoColumnTarget)
			return nil, false
		}
		name := cc.Target().Name()
		if !c.checkRef(a, cc.Target(), defined) {
			return nil, false
		}
		x := out[name]
		if !x.add(a, cc) {
			return nil, false
		}
		out[name] = x
	}
	return out, true
}

// checkNamed checks the columns a table-level clause names, when it says.
func (c createCore[D]) checkNamed(a *render.Args, cl TableClause[D], defined map[string]bool) bool {
	if !c.checkTable(a, cl) {
		return false
	}
	n, ok := cl.(ColumnNamer)
	if !ok {
		return true
	}
	for _, r := range n.NamedColumns() {
		if !c.checkRef(a, r, defined) {
			return false
		}
	}
	return true
}

// checkWhole hands the statement's own description to every clause that
// checks the whole table, a TableChecker, and fails Build on its error.
func (c createCore[D]) checkWhole(a *render.Args) bool {
	var desc *schema.Table
	for _, cl := range c.clauses {
		tc, ok := cl.(TableChecker)
		if !ok {
			continue
		}
		if desc == nil {
			d, err := c.describe()
			if err == nil {
				err = c.describeIndexes(&d)
			}
			if err != nil {
				a.Fail(err)
				return false
			}
			desc = &d
		}
		if err := tc.CheckTable(*desc); err != nil {
			a.Fail(err)
			return false
		}
	}
	return true
}

// checkTable fails Build for a clause or constraint that says which table it
// belongs to, a TableConstraint's, and names another: a key declared on one
// table and placed in another's CREATE TABLE would otherwise be created there.
func (c createCore[D]) checkTable(a *render.Args, x any) bool {
	tn, ok := x.(TableNamer)
	// An unnamed key or an inline reference declares no table of its own.
	if !ok || tn.ClauseTable().Name == "" || sameTable(tn.ClauseTable(), c.table) {
		return true
	}
	a.Fail(fmt.Errorf("%w: a constraint of %s in CREATE TABLE %s", ErrForeignColumn, tn.ClauseTable().Name, c.table.Name))
	return false
}

// checkRef fails Build for a column that is not a column, is declared on
// another table, or is not defined by this statement.
func (c createCore[D]) checkRef(a *render.Args, r ColumnRef, defined map[string]bool) bool {
	switch {
	case r == nil || r.Name() == "":
		a.Fail(ErrNotAColumn)
	case !sameTable(r.Table(), c.table):
		a.Fail(fmt.Errorf("%w: %s is declared on %s, not %s", ErrForeignColumn, r.Name(), r.Table().Name, c.table.Name))
	case !defined[r.Name()]:
		a.Fail(fmt.Errorf("%w: %s", ErrUnknownColumn, r.Name()))
	default:
		return true
	}
	return false
}

// sameTable compares by schema and name. The alias is not part of a table's
// identity: two declarations of one table under different aliases, which a
// plugin makes when it borrows a table, are the same table here.
func sameTable(x, y expr.Table) bool { return x.Name == y.Name && x.Schema == y.Schema }

// inlineArgs returns the Args every DDL statement renders through. A dialect
// that cannot write a literal cannot render DDL, because every value in DDL is
// one, so it fails here, before any statement text exists.
func inlineArgs(d render.Dialect) (*render.Args, error) {
	if _, ok := d.(render.LiteralQuoting); !ok {
		return nil, fmt.Errorf("%w: %q", render.ErrNoLiteralQuoting, render.DialectName(d))
	}
	return render.NewInlineArgs(d), nil
}

// clauseWriter is what every DDL clause is, whatever its position.
type clauseWriter interface {
	WriteSQL(b *strings.Builder, a *render.Args)
}

// writeBare renders a table or ALTER clause with every column written by its
// bare name. Nothing inside CREATE TABLE or ALTER TABLE can name a column
// through an alias, because the statement declares none, so a qualified
// column there is always an error at the server. Doing it here rather than in
// each clause means a raw clause from ddl.NewTableClause or NewAlterClause is
// right without knowing the rule: "i"."name" in a raw CHECK was a real
// failure, found by the raw recipe that now pins it.
func writeBare(b *strings.Builder, a *render.Args, cl clauseWriter) {
	b.WriteString(a.Bare(func() string {
		var sb strings.Builder
		cl.WriteSQL(&sb, a)
		return sb.String()
	}))
}

// orderOptions returns the options at PositionOption in the order the engine's
// grammar requires: the ranked ones sorted by OptionRank, each into a position
// a ranked option already held, and every unranked one left exactly where the
// caller put it. See OptionRank for why the statement sorts rather than
// refusing, and why an unranked option does not move.
//
// The sort is stable, so two options of one rank keep the caller's order,
// which is what MySQL needs: its table options are one rank because it takes
// them in any order, and only PARTITION BY must follow them.
//
// It returns a copy rather than reordering its argument. That copy is
// defensive, not load-bearing, and the difference was measured: Build groups
// the clauses into a map it creates afresh on every call, so the slice passed
// here belongs to one Build and reordering it in place would reorder nothing
// a template or a derived statement can see — removing the copy leaves
// TestOptionRank_SortingDoesNotReorderTheTemplate green. It stays because the
// rule in this repository is that a function taking a slice it did not make
// does not write to it, and orderOptions should remain safe if a later caller
// passes it a statement's own slice.
func orderOptions[D render.Dialect](cls []TableClause[D]) []TableClause[D] {
	var slots []int
	var ranked []TableClause[D]
	for i, cl := range cls {
		if rankOf(cl) > 0 {
			slots = append(slots, i)
			ranked = append(ranked, cl)
		}
	}
	if len(ranked) < 2 {
		return cls
	}
	sort.SliceStable(ranked, func(i, j int) bool { return rankOf(ranked[i]) < rankOf(ranked[j]) })
	out := slices.Clone(cls)
	for k, i := range slots {
		out[i] = ranked[k]
	}
	return out
}

// rankOf is a clause's OptionRank, or zero for one that has none. It takes the
// clause type rather than any, so nothing but a clause can be asked.
func rankOf[D render.Dialect](cl TableClause[D]) OptionRank {
	if r, ok := cl.(OptionRanker); ok {
		return r.OptionRank()
	}
	return 0
}
