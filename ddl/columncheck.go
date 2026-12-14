package ddl

import (
	"fmt"
	"strings"

	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// ColumnChecker is implemented by a column clause that is a named CHECK
// written inside its column's definition (NewColumnCheck). ColumnCheck is the
// same check as a table constraint, Check or OneOf with the same name and
// predicate, which is how an engine restates it in its own ALTER TABLE form
// on a table that exists (pg.CheckOf, mysql.CheckOf), to replace or validate
// it, and how contrib/migrate tells a check that arrives with its column from
// one it has to add. Every engine stores a column's CHECK as a check of the
// table, so the two spellings are one constraint once created.
type ColumnChecker interface {
	ColumnCheck() Constraint
}

// ColumnCheckClause is what NewColumnCheck and NewColumnOneOf return: a
// column clause that is also a ColumnChecker, so a caller holding one, a
// contrib/migrate TableExtension's Checks above all, reaches the check
// without a type assertion, and every place a ColumnClause goes takes it.
type ColumnCheckClause[D render.Dialect] interface {
	ColumnClause[D]
	ColumnChecker
}

// NewColumnCheck makes a named CHECK that is written inside the definition
// of col, for an engine package: pg.ColumnCheck, sqlite.ColumnCheck and
// mysql.ColumnCheck are this with their dialect. It exists for the column
// added to a table that exists already: ALTER TABLE ... ADD COLUMN carries a
// column's own constraints and no table constraint, and SQLite cannot add a
// constraint to a table afterwards, so without it a column one library adds
// to another's table goes unchecked there. In CREATE TABLE it is the same
// constraint as Check with the same name and predicate.
//
// It renders as CONSTRAINT name CHECK (p) after every other part of the
// column, with p's columns bare, and is described as a schema.Check exactly
// as Check is. c must be a constraint of col's table, or Build fails with
// ErrForeignColumn; a zero c or a nil p fails with ErrZeroValue.
//
// Two engine rules a caller meets. MySQL refuses a column's CHECK that names
// another column (3813), so p should name col alone; SQLite and Postgres
// accept one. And adding a column with a CHECK tests it against the rows
// already there, on every engine: the new column holds its default in them,
// or NULL, which a CHECK passes, so a check the default fails is refused on a
// table with rows and accepted on an empty one, measured on SQLite 3.50.3,
// Postgres 17 and MySQL 8.4.
func NewColumnCheck[D render.Dialect](c TableConstraint, col ColumnRef, p expr.Predicate) ColumnCheckClause[D] {
	return columnCheck[D]{c: c, col: col, pred: p}
}

// NewColumnOneOf is NewColumnCheck constraining col to a closed set of values
// of its own Go type, CHECK (col IN (...)), as OneOf is for a table. It is
// the portable enum of a column added to a table that exists. No values
// fails Build with ErrEmptyOneOf, as OneOf does.
func NewColumnOneOf[D render.Dialect, T any](c TableConstraint, col expr.Expr[T], values ...T) ColumnCheckClause[D] {
	if len(values) == 0 {
		return columnCheck[D]{c: c, col: col, err: ErrEmptyOneOf}
	}
	return columnCheck[D]{c: c, col: col, pred: expr.In(col, values...)}
}

// columnCheck is the clause NewColumnCheck makes.
type columnCheck[D render.Dialect] struct {
	c    TableConstraint
	col  ColumnRef
	pred expr.Predicate
	// err is a refusal found when the clause was made, reported at Build.
	err error
}

func (columnCheck[D]) Position() Position  { return PositionColumn }
func (columnCheck[D]) TableClauseOf(D)     {}
func (x columnCheck[D]) Target() ColumnRef { return x.col }
func (columnCheck[D]) Part() ColumnPart    { return PartCheck }

// ClauseTable is the constraint's table, which ALTER TABLE checks against its
// own.
func (x columnCheck[D]) ClauseTable() expr.Table { return x.c.Table }

// ColumnCheck is the check as a table constraint (ColumnChecker).
func (x columnCheck[D]) ColumnCheck() Constraint {
	if x.err != nil {
		return failed{x.err}
	}
	return check{c: x.c, pred: x.pred}
}

// valid fails a for a refusal found when the clause was made, a zero
// constraint or predicate, and a constraint of another table than its
// column's.
func (x columnCheck[D]) valid(a *render.Args) bool {
	switch {
	case x.err != nil:
		a.Fail(x.err)
	case !x.c.Valid() || x.pred == nil || x.col == nil:
		a.Fail(ErrZeroValue)
	case !sameTable(x.c.Table, x.col.Table()):
		a.Fail(fmt.Errorf("%w: the check %s of %s on the column %s of %s", ErrForeignColumn, x.c.Name, x.c.Table.Name, x.col.Name(), x.col.Table().Name))
	default:
		return true
	}
	return false
}

// WriteSQL renders CONSTRAINT name CHECK (p), as Check writes it.
func (x columnCheck[D]) WriteSQL(b *strings.Builder, a *render.Args) {
	if x.valid(a) {
		check{c: x.c, pred: x.pred}.WriteConstraint(b, a)
	}
}

// DescribeRendered adds the check to the table's description, as Check does.
func (x columnCheck[D]) DescribeRendered(t *schema.Table, a *render.Args) {
	if x.valid(a) {
		check{c: x.c, pred: x.pred}.DescribeRendered(t, a)
	}
}
