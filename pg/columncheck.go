package pg

import (
	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
)

// ColumnCheck is a named CHECK written inside col's definition, CONSTRAINT
// name CHECK (p) after the rest of the column: ddl.NewColumnCheck with this
// engine's dialect, which says why it exists and what it refuses. It is how a
// column added to a table that exists is checked, a column one library adds
// to another's table above all. Postgres takes a column's CHECK anywhere a column is defined: CREATE TABLE, AddColumn and AddColumnIfNotExists.
func ColumnCheck[T any](c TableConstraint, col sqlb.Expr[T], p sqlb.Predicate) ddl.ColumnCheckClause[Dialect] {
	return ddl.NewColumnCheck[Dialect](c, col, p)
}

// ColumnOneOf is ColumnCheck constraining col to a closed set of values of its
// own Go type, CHECK (col IN (...)), the portable enum of an added column, as
// ddl.OneOf is for a table. No values fails Build with ddl.ErrEmptyOneOf.
func ColumnOneOf[T any](c TableConstraint, col sqlb.Expr[T], values ...T) ddl.ColumnCheckClause[Dialect] {
	return ddl.NewColumnOneOf[Dialect](c, col, values...)
}
