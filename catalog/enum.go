package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/render"
)

// Enum is a named Postgres type as [Enums] found it: the schema it lives in,
// what kind of type it is, and, for an enum, its labels in the order the type
// sorts them (pg_enum's enumsortorder), which is the order comparing two of
// its values follows. Kind is "enum" for an enum and otherwise the kind of
// type the name resolved to, "domain", "composite" (a table's row type
// included), "base", "range", "multirange" or "pseudo", so a caller that
// declared an enum can say what holds the name instead of comparing labels
// it does not have.
type Enum struct {
	Schema string
	Kind   string
	Labels []string
}

// KindEnum is Enum.Kind for an enum.
const KindEnum = "enum"

// typeKinds maps pg_type's typtype letter to Enum.Kind.
var typeKinds = map[string]string{
	"e": KindEnum, "d": "domain", "c": "composite", "b": "base", "r": "range", "m": "multirange", "p": "pseudo",
}

// enumQuery reads the type a quoted spelling resolves to, with its labels in
// order: one row per label, or one row with a NULL label for a type with no
// labels or one that is not an enum. to_regtype resolves the spelling the way
// a CREATE TABLE naming the type does, through the search path when it is
// unqualified, and is NULL, not an error, for a name or schema that does not
// exist.
const enumQuery = `SELECT n.nspname::text, t.typtype::text, e.enumlabel::text
		FROM pg_type t
		JOIN pg_namespace n ON n.oid = t.typnamespace
		LEFT JOIN pg_enum e ON e.enumtypid = t.oid
		WHERE t.oid = to_regtype($1)
		ORDER BY e.enumsortorder`

// Enums reads the named types from the Postgres database q reaches. Each name
// is "type", meaning the type the connection's search path finds, as an
// unqualified type in a CREATE TABLE is found, or "schema.type", the first
// dot separating the two; [Key] builds one. The result holds an entry for
// each name the database has, keyed by the name exactly as given; a name it
// does not have is absent. Nothing but the named types is read, so a type no
// declaration names is never judged. Postgres only: SQLite has no named
// types and MySQL's ENUM is a column's type, so any other dialect fails with
// render.ErrUnsupportedDialect.
func Enums(ctx context.Context, q Querier, d render.Dialect, names []string) (map[string]Enum, error) {
	if engine := render.DialectName(d); engine != render.DialectPostgres {
		return nil, fmt.Errorf("%w: named enum types are Postgres's, and this is %q", render.ErrUnsupportedDialect, engine)
	}
	out := map[string]Enum{}
	for _, name := range names {
		spelling := d.QuoteIdent(name)
		if sch, typ, ok := strings.Cut(name, "."); ok {
			spelling = d.QuoteIdent(sch) + "." + d.QuoteIdent(typ)
		}
		var e Enum
		found := false
		err := eachRow(ctx, q, enumQuery, []any{spelling}, func(rows *sql.Rows) error {
			var typtype string
			var label sql.NullString
			if err := rows.Scan(&e.Schema, &typtype, &label); err != nil {
				return err
			}
			kind, ok := typeKinds[typtype]
			if !ok {
				return fmt.Errorf("type %q has typtype %q, which this package has no name for", name, typtype)
			}
			e.Kind, found = kind, true
			if label.Valid {
				e.Labels = append(e.Labels, label.String)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if found {
			out[name] = e
		}
	}
	return out, nil
}

// EnumComparison is how a declared enum's labels compare with the labels a
// database's type has, as [CompareEnumLabels] finds it. Added is every
// declared label the type lacks, in declared order, each with the place that
// keeps the declared order once the ones before it are added. Undeclared is
// every label the type has that the declaration does not, in the type's
// order. Reordered is true when labels both have are in another order. Only
// Added can be made by adding to the type: Postgres can neither remove a
// label nor move one, so a comparison with Undeclared labels or Reordered
// describes a type that adding labels cannot bring to the declaration.
type EnumComparison struct {
	Added      []EnumLabel
	Undeclared []string
	Reordered  bool
}

// EnumLabel is one label to add and where: after the declared label before
// it (After), or, for the first declared label, before the first declared
// label the type already has (Before). Both empty means the type has no
// label to place it beside, so it goes at the end, ALTER TYPE ... ADD VALUE
// with neither BEFORE nor AFTER.
type EnumLabel struct {
	Label  string
	After  string
	Before string
}

// CompareEnumLabels compares declared, a declaration's labels in order, with
// live, a type's labels in its order. Each label is compared as written, case
// and spaces included, as Postgres compares them. The declaration's labels
// are taken to be distinct, which a CREATE TYPE requires.
func CompareEnumLabels(declared, live []string) EnumComparison {
	var c EnumComparison
	for _, l := range live {
		if !slices.Contains(declared, l) {
			c.Undeclared = append(c.Undeclared, l)
		}
	}
	var liveShared, declaredShared []string
	for _, l := range live {
		if slices.Contains(declared, l) {
			liveShared = append(liveShared, l)
		}
	}
	for _, l := range declared {
		if slices.Contains(live, l) {
			declaredShared = append(declaredShared, l)
		}
	}
	c.Reordered = !slices.Equal(liveShared, declaredShared)
	for i, l := range declared {
		if slices.Contains(live, l) {
			continue
		}
		a := EnumLabel{Label: l}
		if i > 0 {
			a.After = declared[i-1]
		} else if len(declaredShared) > 0 {
			a.Before = declaredShared[0]
		}
		c.Added = append(c.Added, a)
	}
	return c
}
