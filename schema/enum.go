package schema

// Enum is a named enum type as a database holds it: its schema, empty for
// the connection's default, its name, and its labels in the order the type
// sorts them. It describes a native Postgres enum, made by pg.CreateEnum,
// whose Describe returns one; no other engine here has a named enum type
// (MySQL's ENUM is a column's type, and a CHECK is how the other engines
// constrain a column to a set). The order is part of the description,
// because comparing two values of the type follows it, so two Enums with
// the same labels in another order describe different types.
type Enum struct {
	Schema string
	Name   string
	Labels []string
}
