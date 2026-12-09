package vet

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// CheckEnums is the boot check for native Postgres enums: it reads the types
// it is given, and only those, with catalog.Enums, and compares each with its
// description, the schema.Enum pg.CreateEnum's Describe returns. Each finding
// is positioned at the type's name, "status" or "auth.status". A type the
// database lacks, a type of another kind under the name, a declared label the
// type lacks and labels in another order than declared are errors: an insert
// of the missing label fails, and comparing two values follows the type's
// order. A label the type has and the description does not is a warning, as
// a column nothing declares is: a newer release may have added it, and an
// older one still works beside it. Labels are compared as written, case
// included. Postgres only: any other dialect is an error, since no other
// engine here has a named enum type.
func CheckEnums(ctx context.Context, db *sql.DB, dialect string, enums []schema.Enum) ([]Finding, error) {
	if dialect != render.DialectPostgres {
		return nil, fmt.Errorf("sqlb vet: native enums are Postgres's, and the dialect is %q", dialect)
	}
	d, err := engineDialect(dialect)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(enums))
	for i, e := range enums {
		names[i] = catalog.Key(e.Schema, e.Name)
	}
	live, err := catalog.Enums(ctx, db, d, names)
	if err != nil {
		return nil, err
	}
	return compareEnums(enums, live), nil
}

// compareEnums is CheckEnums's comparison of what catalog.Enums read.
func compareEnums(enums []schema.Enum, live map[string]catalog.Enum) []Finding {
	var out []Finding
	for _, e := range enums {
		pos := catalog.Key(e.Schema, e.Name)
		finding := func(msg string, warn bool) {
			out = append(out, Finding{Pos: pos, Analyzer: schemaAnalyzer, Message: msg, Warning: warn})
		}
		got, ok := live[pos]
		switch {
		case !ok:
			finding(fmt.Sprintf("enum %q is not in the database", pos), false)
			continue
		case got.Kind != catalog.KindEnum:
			finding(fmt.Sprintf("the database's %q is a %s, not an enum", pos, got.Kind), false)
			continue
		}
		c := catalog.CompareEnumLabels(e.Labels, got.Labels)
		if len(c.Added) > 0 {
			missing := make([]string, len(c.Added))
			for i, a := range c.Added {
				missing[i] = a.Label
			}
			finding("the database's type lacks the labels "+quoted(missing), false)
		}
		if c.Reordered {
			finding(fmt.Sprintf("the description orders the labels %s and the database %s", quoted(e.Labels), quoted(got.Labels)), false)
		}
		if len(c.Undeclared) > 0 {
			finding("the database's type has the labels "+quoted(c.Undeclared)+", which the description does not", true)
		}
	}
	return out
}

// quoted is a list of labels, each quoted, comma separated.
func quoted(ls []string) string {
	q := make([]string, len(ls))
	for i, l := range ls {
		q[i] = strconv.Quote(l)
	}
	return strings.Join(q, ", ")
}
