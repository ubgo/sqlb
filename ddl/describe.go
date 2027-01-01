package ddl

import (
	"errors"
	"fmt"
	"slices"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// ErrNotDescribable is returned by an engine's CREATE INDEX Describe when the
// index has a part schema.Index has no place for, an expression key, rather
// than a description that calls it something it is not.
var ErrNotDescribable = errors.New("sqlb/ddl: the index has a part schema.Index cannot describe")

// Describer is implemented by an engine clause that adds to a table's
// description: a primary key sets schema.Table.PrimaryKey, a unique key adds a
// unique schema.Index, a foreign key a schema.ForeignKey, an auto-increment key
// its column as the key. A clause schema.Table has no field for, UNLOGGED or
// STRICT, does not implement it: Describe has it in Settings.
type Describer interface {
	DescribeInto(t *schema.Table)
}

// RenderingDescriber is implemented by a table clause or constraint whose
// description holds SQL text, a CHECK and its predicate. The text is the one
// Build writes: the statement hands over the Args it renders through, in its
// dialect and with columns bare, and an error recorded on them fails Describe.
// A key or a reference has no text to render and implements Describer.
type RenderingDescriber interface {
	DescribeRendered(t *schema.Table, a *render.Args)
}

// ColumnClauseDescriber is implemented by a column clause that adds to the
// description of the column it names: an identity, a generated expression, a
// collation. The statement finds the column by the clause's Target, as it
// does to render the clause, and hands it over with the Args it renders
// through, in bare mode, so a generated expression is described in the text
// Build writes. A column clause that describes the table rather than its
// column, SQLite's AUTOINCREMENT key, implements Describer instead.
type ColumnClauseDescriber interface {
	DescribeColumnClause(c *schema.Column, a *render.Args)
}

// ColumnDescriber is implemented by a ColumnSpec that can describe itself as a
// schema.Column for a dialect. ColumnDef does; a ColumnSpec written outside
// this package that does not is described by name alone.
type ColumnDescriber interface {
	DescribeColumn(d render.Dialect) (schema.Column, error)
}

// DescribeColumn describes the definition: its name, its type as a portable
// schema.Type when it has one and as the dialect's spelling in Raw when it
// does not, its nullability and its default as the dialect writes it.
func (c ColumnDef[T]) DescribeColumn(d render.Dialect) (schema.Column, error) {
	col := schema.Column{Name: c.col.Name(), Nullable: c.nullable()}
	switch t := c.typ.(type) {
	case nil:
		pt, err := inferType[T]()
		if err != nil {
			return schema.Column{}, err
		}
		col.Type = pt
	case portable[T]:
		col.Type = t.t
	default:
		s, err := c.typ.Spelling(d)
		if err != nil {
			return schema.Column{}, err
		}
		col.Raw = s
	}
	if vs, ok := c.typ.(ValueSourceType); ok {
		if c.def != nil {
			return schema.Column{}, fmt.Errorf("%w: %s", ErrDefaultOnGenerated, col.Name)
		}
		col.Raw = ""
		vs.DescribeValueSource(&col)
	}
	if c.def != nil {
		a, err := inlineArgs(d)
		if err != nil {
			return schema.Column{}, err
		}
		col.Default = a.Bare(func() string { return c.def(a, c.typ) })
		if err := a.Err(); err != nil {
			return schema.Column{}, err
		}
	}
	return col, nil
}

// Describe is the schema.Table this statement creates, derived from the
// statement rather than declared beside it, so the description a migration
// planner orders and a drift check compares cannot disagree with the DDL that
// made the table. Columns come from their definitions, with what each column
// clause that implements ColumnClauseDescriber adds to its column; the keys
// and references from each engine clause that implements Describer; the
// checks from ddl.Check and each engine clause that implements
// RenderingDescriber; and the indexes from the keys written inside the
// statement followed by each index it carries through Index, in that order. A
// carried index whose own Describe reports ErrNotDescribable, an expression
// key or a MySQL FULLTEXT index, is named in EngineIndexes, because schema.Index
// has no place for its definition. Whatever else the statement says, that index's
// keys, UNLOGGED, a storage parameter, is in Settings, read from the statement
// itself, so a clause that describes nothing is in the description all the same.
//
// A statement Build refuses is not described: the error is Build's. Without
// that, a key on a column the table does not define, or a column declared on
// another table, described cleanly and was ordered by migrate.Install and
// compared by the vet as if the DDL existed.
func (c *CreateTableReady[D]) Describe() (schema.Table, error) {
	script, err := c.Build()
	if err != nil {
		return schema.Table{}, err
	}
	t, err := c.core.describe()
	if err != nil {
		return schema.Table{}, err
	}
	if err := c.core.describeIndexes(&t); err != nil {
		return schema.Table{}, err
	}
	t.Settings = ScriptSettings(c.core.dialect, script)
	return t, nil
}

// ScriptSettings is every schema.Setting the statements of script state, in
// order: what a CREATE TABLE and the CREATE INDEXes it carries say that no
// field of schema.Table holds. Describe fills Table.Settings with it, and a
// tool that describes an index apart from its table gives it that index's own
// script.
func ScriptSettings(d render.Dialect, script Script) []schema.Setting {
	var out []schema.Setting
	for _, st := range script {
		if s, ok := schema.ReadStatement(render.DialectName(d), st.SQL); ok {
			out = append(out, s.Settings()...)
		}
	}
	return out
}

// TableChecker is a table clause whose validity depends on the rest of the
// table: MySQL's PARTITION BY needs every primary and unique key to include
// the partition columns, and no foreign key at all. CREATE TABLE describes
// itself, as Describe does, and hands the description to each such clause; an
// error fails Build. A clause that checks only itself does not need it.
type TableChecker interface {
	CheckTable(t schema.Table) error
}

// describe builds the description Describe returns, without building the
// statement first, so the render can call it for a TableChecker. It describes
// in the order the statement is written: the columns with their clauses, the
// universal constraints, then the engine clauses.
func (c createCore[D]) describe() (schema.Table, error) {
	t := schema.Table{Name: c.table.Name, Schema: c.table.Schema, Alias: c.table.Alias}
	for _, spec := range c.columns {
		if cd, ok := spec.(ColumnDescriber); ok {
			col, err := cd.DescribeColumn(c.dialect)
			if err != nil {
				return schema.Table{}, err
			}
			t.Columns = append(t.Columns, col)
			continue
		}
		t.Columns = append(t.Columns, schema.Column{Name: spec.ColumnName()})
	}
	a, err := inlineArgs(c.dialect)
	if err != nil {
		return schema.Table{}, err
	}
	for _, cl := range c.clauses {
		if cc, ok := cl.(ColumnClause[D]); ok {
			describeColumnClause(&t, a, cc)
		}
	}
	for _, con := range c.constraints {
		if d, ok := con.(RenderingDescriber); ok {
			bare(a, func() { d.DescribeRendered(&t, a) })
		}
	}
	for _, cl := range c.clauses {
		if d, ok := cl.(Describer); ok {
			d.DescribeInto(&t)
		}
		if d, ok := cl.(RenderingDescriber); ok {
			bare(a, func() { d.DescribeRendered(&t, a) })
		}
	}
	if err := a.Err(); err != nil {
		return schema.Table{}, err
	}
	return t, nil
}

// describeColumnClause applies one column clause to the description of the
// column it names. A computed column is described nullable whatever its
// definition says, because the statement writes no NOT NULL on one (see
// PartComputed), and the description is of the statement. A clause naming a
// column the statement does not define fails, as it fails Build.
func describeColumnClause[D render.Dialect](t *schema.Table, a *render.Args, cc ColumnClause[D]) {
	if cc.Target() == nil {
		a.Fail(ErrNoColumnTarget)
		return
	}
	i := slices.IndexFunc(t.Columns, func(c schema.Column) bool { return c.Name == cc.Target().Name() })
	if i < 0 {
		a.Fail(fmt.Errorf("%w: %s", ErrUnknownColumn, cc.Target().Name()))
		return
	}
	if cc.Part() == PartComputed {
		t.Columns[i].Nullable = true
	}
	if d, ok := cc.(ColumnClauseDescriber); ok {
		bare(a, func() { d.DescribeColumnClause(&t.Columns[i], a) })
	}
}

// bare runs fn with a in bare-column mode, as the statement renders its
// clauses, so a description's SQL text is the text Build writes.
func bare(a *render.Args, fn func()) {
	a.Bare(func() string { fn(); return "" })
}

// RefTableName is how a schema.ForeignKey names the table it references: the
// key schema.Set stores a table under, schema-qualified when it has a schema.
// An engine clause describing a foreign key uses it so the Set can resolve it.
func RefTableName(schemaName, name string) string {
	if schemaName == "" {
		return name
	}
	return schemaName + "." + name
}
