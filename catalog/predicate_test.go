package catalog_test

import (
	"context"
	"database/sql/driver"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/schema"
)

var widgets = schema.Table{Schema: "shop", Name: "widgets"}

// viewdefs answers pg_get_viewdef for the views a comparison creates: the
// declared predicate's, the live one's, and the declared one's printing read
// again when those differ.
func viewdefs(defs ...string) []fakeQuery {
	var out []fakeQuery
	for i, d := range defs {
		out = append(out, fakeQuery{match: fmt.Sprintf("sqlb_catalog_predicate_%d'::regclass", i), cols: []string{"d"}, rows: [][]driver.Value{{d}}})
	}
	return out
}

// savepointStatements are the statements one Postgres comparison runs, in
// order, when nothing fails.
var savepointStatements = []string{
	"SAVEPOINT sqlb_catalog_predicate",
	`CREATE TEMP VIEW sqlb_catalog_predicate_0 AS SELECT 1 AS one FROM "shop"."widgets" WHERE (a = 'x')`,
	"SELECT pg_get_viewdef('sqlb_catalog_predicate_0'::regclass)",
	`CREATE TEMP VIEW sqlb_catalog_predicate_1 AS SELECT 1 AS one FROM "shop"."widgets" WHERE ((a = 'x'::text))`,
	"SELECT pg_get_viewdef('sqlb_catalog_predicate_1'::regclass)",
	"ROLLBACK TO SAVEPOINT sqlb_catalog_predicate",
	"RELEASE SAVEPOINT sqlb_catalog_predicate",
}

func acceptAll() []fakeExec {
	return []fakeExec{{match: "SAVEPOINT"}, {match: "CREATE TEMP VIEW"}}
}

// TestPredicatesOn_PostgresAsksInASavepoint pins A8: the comparison runs on
// the handle it is given, inside a savepoint it always rolls back to and
// releases, so a migration can compare on its change's own transaction; the
// engine's canonical texts decide same or different, the declared one's
// printed a second time when the first printings differ, since Postgres prints
// its own text of an IN over a varchar otherwise; equal normal forms ask
// nothing.
func TestPredicatesOn_PostgresAsksInASavepoint(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		defs []string
		want catalog.PredicateMatch
	}{
		{"same canonical text", []string{" WHERE (a = 'x'::text);", " WHERE (a = 'x'::text);"}, catalog.PredicateSame},
		{"same once printed again", []string{"declared", "live", "live"}, catalog.PredicateSame},
		{"different canonical text", []string{"declared", "live", "declared"}, catalog.PredicateDifferent},
	} {
		want := savepointStatements
		if len(c.defs) == 3 {
			want = slices.Insert(slices.Clone(want), 5, "CREATE TEMP VIEW sqlb_catalog_predicate_2 AS declared", "SELECT pg_get_viewdef('sqlb_catalog_predicate_2'::regclass)")
		}
		f := &faultDB{queries: viewdefs(c.defs...), execs: acceptAll()}
		cmp := catalog.PredicatesOn(ctx, f.open(), postgres.Dialect{})
		if got, why := cmp(widgets, "a = 'x'", "(a = 'x'::text)"); got != c.want {
			t.Errorf("%s: %v (%s)", c.name, got, why)
		}
		if got := f.statements(); !slices.Equal(got, want) {
			t.Errorf("%s: statements\n got %q\nwant %q", c.name, got, want)
		}
	}
	f := &faultDB{}
	if got, _ := catalog.PredicatesOn(ctx, f.open(), postgres.Dialect{})(widgets, `"a" IS NULL`, "(a IS NULL)"); got != catalog.PredicateSame || len(f.seen) != 0 {
		t.Errorf("equal normal forms: %v, asked %q", got, f.statements())
	}
}

// TestPredicatesOn_PostgresRestoresTheTransactionOnEveryFailure pins that a
// refused view still rolls back to the savepoint, which is what recovers a
// Postgres transaction the refusal aborted, and that every failure is
// PredicateNotCompared with its reason, never the same.
func TestPredicatesOn_PostgresRestoresTheTransactionOnEveryFailure(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		execs   []fakeExec
		queries []fakeQuery
		ran     []string // the statements, in order
		reason  string
	}{
		{
			name:  "no transaction: the savepoint is refused",
			execs: []fakeExec{{match: "SAVEPOINT", err: errBoom}},
			ran:   savepointStatements[:1], reason: "boom",
		},
		{
			name:  "the view is refused",
			execs: []fakeExec{{match: "ROLLBACK TO"}, {match: "RELEASE"}, {match: "SAVEPOINT"}, {match: "CREATE TEMP VIEW", err: errBoom}},
			ran:   []string{savepointStatements[0], savepointStatements[1], savepointStatements[5], savepointStatements[6]}, reason: "boom",
		},
		{
			name: "the definition is not read", execs: acceptAll(),
			queries: []fakeQuery{{match: "pg_get_viewdef", err: errBoom}},
			ran:     []string{savepointStatements[0], savepointStatements[1], savepointStatements[2], savepointStatements[5], savepointStatements[6]}, reason: "boom",
		},
		{
			name: "the definition has no row", execs: acceptAll(),
			queries: []fakeQuery{{match: "pg_get_viewdef", cols: []string{"d"}}},
			ran:     []string{savepointStatements[0], savepointStatements[1], savepointStatements[2], savepointStatements[5], savepointStatements[6]}, reason: "no rows",
		},
		{
			name: "the second printing is not read", execs: acceptAll(),
			queries: append(viewdefs("a", "b"), fakeQuery{match: "pg_get_viewdef", err: errBoom}),
			ran: slices.Insert(slices.Clone(savepointStatements), 5,
				"CREATE TEMP VIEW sqlb_catalog_predicate_2 AS a", "SELECT pg_get_viewdef('sqlb_catalog_predicate_2'::regclass)"), reason: "boom",
		},
		{
			name:    "rolling back to the savepoint fails",
			execs:   []fakeExec{{match: "ROLLBACK TO", err: errBoom}, {match: "SAVEPOINT"}, {match: "CREATE TEMP VIEW"}},
			queries: viewdefs("a", "a"),
			ran:     savepointStatements[:6], reason: "boom",
		},
		{
			name:    "releasing the savepoint fails",
			execs:   []fakeExec{{match: "RELEASE", err: errBoom}, {match: "SAVEPOINT"}, {match: "CREATE TEMP VIEW"}},
			queries: viewdefs("a", "a"),
			ran:     savepointStatements, reason: "boom",
		},
	} {
		f := &faultDB{queries: c.queries, execs: c.execs}
		got, why := catalog.PredicatesOn(ctx, f.open(), postgres.Dialect{})(widgets, "a = 'x'", "(a = 'x'::text)")
		if got != catalog.PredicateNotCompared || !strings.Contains(why, c.reason) || strings.Contains(why, errUnexpected.Error()) {
			t.Errorf("%s: %v (%s)", c.name, got, why)
		}
		if ran := f.statements(); !slices.Equal(ran, c.ran) {
			t.Errorf("%s: statements\n got %q\nwant %q", c.name, ran, c.ran)
		}
	}
}

// TestPredicatesOn_OtherEngines pins SQLite's strict text rule, the text-only
// rule everywhere else, and that neither asks the database anything.
func TestPredicatesOn_OtherEngines(t *testing.T) {
	ctx := context.Background()
	f := &faultDB{}
	lite := catalog.PredicatesOn(ctx, f.open(), sqlite.Dialect{})
	if got, _ := lite(widgets, "a = 'x'", "a = 'y'"); got != catalog.PredicateDifferent {
		t.Errorf("sqlite different text: %v", got)
	}
	if got, _ := lite(widgets, "A = 'x'", "(a  =  'x')"); got != catalog.PredicateSame {
		t.Errorf("sqlite same normal form: %v", got)
	}
	my := catalog.PredicatesOn(ctx, f.open(), mysql.Dialect{})
	if got, why := my(widgets, "a = 'x'", "a = 'y'"); got != catalog.PredicateNotCompared || why == "" {
		t.Errorf("mysql: %v %q", got, why)
	}
	if got, _ := catalog.PredicatesByText(widgets, `"a" IS NULL`, "(a IS NULL)"); got != catalog.PredicateSame {
		t.Errorf("by text, same normal form: %v", got)
	}
	if len(f.seen) != 0 {
		t.Errorf("asked the database: %q", f.statements())
	}
}
