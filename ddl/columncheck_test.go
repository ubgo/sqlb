package ddl_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestColumnCheck_RendersInsideItsColumnAndDescribesAsACheck pins the
// column's CHECK: written last in its column, after a key the caller passed
// later, with its columns bare and its values as literals, and described as
// the schema.Check a table Check of the same name and predicate gives.
func TestColumnCheck_RendersInsideItsColumnAndDescribesAsACheck(t *testing.T) {
	known := ddl.TableConstraint{Table: users, Name: "users_status_known"}
	positive := ddl.TableConstraint{Table: users, Name: "users_id_positive"}
	ct := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id), ddl.Column(stat).Default("active")).
		Clause(ddl.NewColumnOneOf[postgres.Dialect](known, stat, "active", "banned"),
			ddl.NewColumnCheck[postgres.Dialect](positive, id, expr.Greater(id, int64(0))),
			ddl.NewColumnClause[postgres.Dialect](id, ddl.PartConstraint, func(*render.Args) string { return "UNIQUE" }))
	want := `CREATE TABLE "users" ("id" BIGINT NOT NULL UNIQUE CONSTRAINT "users_id_positive" CHECK ("id" > 0), ` +
		`"status" TEXT NOT NULL DEFAULT 'active' CONSTRAINT "users_status_known" CHECK ("status" IN ('active', 'banned')))`
	if got := one(t)(ct.Build()); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	desc, err := ct.Describe()
	if err != nil {
		t.Fatal(err)
	}
	tableForm, err := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id), ddl.Column(stat).Default("active")).
		Constraint(ddl.OneOf(known, stat, "active", "banned"), ddl.Check(positive, expr.Greater(id, int64(0)))).Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(desc.Checks) != 2 || !sameChecks(desc.Checks, tableForm.Checks) {
		t.Errorf("described %v, the table form %v", desc.Checks, tableForm.Checks)
	}
}

// sameChecks reports whether a and b hold the same checks, in any order.
func sameChecks(a, b []schema.Check) bool {
	if len(a) != len(b) {
		return false
	}
	for _, c := range a {
		found := false
		for _, d := range b {
			found = found || c == d
		}
		if !found {
			return false
		}
	}
	return true
}

// TestColumnCheck_IsTheTableCheckForAnAlter pins ColumnChecker: the clause
// hands over the same check as a table constraint, by the name it was made
// with, which is how an engine restates it to replace or validate it.
func TestColumnCheck_IsTheTableCheckForAnAlter(t *testing.T) {
	known := ddl.TableConstraint{Table: users, Name: "users_status_known"}
	cc := ddl.NewColumnOneOf[postgres.Dialect](known, stat, "active", "banned")
	ref, ok := ddl.ConstraintRef(cc.ColumnCheck())
	if !ok || ref != known {
		t.Fatalf("ConstraintRef = %v, %v", ref, ok)
	}
	var b strings.Builder
	a := render.NewInlineArgs(postgres.Dialect{})
	a.Bare(func() string { cc.ColumnCheck().WriteConstraint(&b, a); return "" })
	if want := `CONSTRAINT "users_status_known" CHECK ("status" IN ('active', 'banned'))`; b.String() != want || a.Err() != nil {
		t.Errorf("got %s, %v", b.String(), a.Err())
	}
	empty := ddl.NewColumnOneOf[postgres.Dialect, status](known, stat).ColumnCheck()
	a = render.NewInlineArgs(postgres.Dialect{})
	empty.WriteConstraint(&b, a)
	if !errors.Is(a.Err(), ddl.ErrEmptyOneOf) {
		t.Errorf("an empty OneOf restated: %v", a.Err())
	}
}

// TestColumnCheck_Refusals pins what Build refuses: no values, a constraint
// of another table, a zero constraint, a nil predicate, and a check on a
// column the statement does not define; each also refuses Describe.
func TestColumnCheck_Refusals(t *testing.T) {
	other := expr.Table{Name: "teams"}
	known := ddl.TableConstraint{Table: users, Name: "users_status_known"}
	for _, c := range []struct {
		name string
		cl   ddl.ColumnClause[postgres.Dialect]
		want error
	}{
		{"no values", ddl.NewColumnOneOf[postgres.Dialect, status](known, stat), ddl.ErrEmptyOneOf},
		{"another table's constraint", ddl.NewColumnOneOf[postgres.Dialect](ddl.TableConstraint{Table: other, Name: "x"}, stat, "active"), ddl.ErrForeignColumn},
		{"zero constraint", ddl.NewColumnOneOf[postgres.Dialect](ddl.TableConstraint{}, stat, "active"), ddl.ErrZeroValue},
		{"nil predicate", ddl.NewColumnCheck[postgres.Dialect](known, stat, nil), ddl.ErrZeroValue},
		{"an undefined column", ddl.NewColumnCheck[postgres.Dialect](known, email, expr.Eq(email, "x")), ddl.ErrUnknownColumn},
	} {
		ct := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id), ddl.Column(stat)).Clause(c.cl)
		if _, err := ct.Build(); !errors.Is(err, c.want) {
			t.Errorf("%s: Build %v, want %v", c.name, err, c.want)
		}
		if _, err := ct.Describe(); !errors.Is(err, c.want) {
			t.Errorf("%s: Describe %v, want %v", c.name, err, c.want)
		}
	}
}

// TestColumnCheck_IsAddedWhereAKeyIsRefused pins the restricted ADD COLUMN:
// SQLite takes a CHECK on an added column and refuses a key, so a CHECK
// passes checkAddColumn and a key beside it still fails with
// ErrAddConstraint. contrib/driver-sqlite executes both.
func TestColumnCheck_IsAddedWhereAKeyIsRefused(t *testing.T) {
	known := ddl.TableConstraint{Table: users, Name: "users_status_known"}
	a, b := "a", "b"
	check := ddl.NewColumnOneOf[sqlite.Dialect](known, nick, &a, &b)
	key := ddl.NewColumnClause[sqlite.Dialect](nick, ddl.PartConstraint, func(*render.Args) string { return "UNIQUE" })
	add := func(clauses ...ddl.ColumnClause[sqlite.Dialect]) (string, error) {
		var b strings.Builder
		a := render.NewInlineArgs(sqlite.Dialect{})
		ddl.WriteAddColumn(&b, a, ddl.Column(nick), clauses)
		return b.String(), a.Err()
	}
	got, err := add(check)
	if want := `"nick" TEXT CONSTRAINT "users_status_known" CHECK ("nick" IN ('a', 'b'))`; err != nil || got != want {
		t.Errorf("got %s, %v\nwant %s", got, err, want)
	}
	if _, err := add(check, key); !errors.Is(err, ddl.ErrAddConstraint) {
		t.Errorf("a key beside the check: %v", err)
	}
}
