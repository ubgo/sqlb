package pg_test

import (
	"errors"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/pg"
)

// TestCollateWith_WritesAQualifiedCollationAsTwoIdentifiers pins the query
// operator for a collation in a schema of its own: "schema"."name", a name
// holding a dot staying one identifier, and bare for a Collation with no
// schema, which is what Collate writes. Collate("acme.ci") is one identifier
// with a dot, a collation that does not exist (42704), which was the only
// spelling until 2026-12-12. Both fail Build on an empty name, which Collate
// rendered as COLLATE "", a zero-length identifier Postgres refuses.
func TestCollateWith_WritesAQualifiedCollationAsTwoIdentifiers(t *testing.T) {
	for _, c := range []struct {
		e    sqlb.Expr[string]
		want string
	}{
		{pg.CollateWith(tEmail, pg.Collation{Schema: "acme", Name: "ci"}), `"u"."email" COLLATE "acme"."ci"`},
		{pg.CollateWith(tEmail, pg.Collation{Schema: "acme", Name: "en_US.utf8"}), `"u"."email" COLLATE "acme"."en_US.utf8"`},
		{pg.CollateWith(tEmail, pg.Collation{Name: "en_US.utf8"}), `"u"."email" COLLATE "en_US.utf8"`},
		{pg.Collate(tEmail, "acme.ci"), `"u"."email" COLLATE "acme.ci"`},
		{pg.Collate(tEmail, "C"), `"u"."email" COLLATE "C"`},
	} {
		q, err := pg.Select().Exprs(c.e).From(tUsers).Build()
		if err != nil {
			t.Fatalf("%s: %v", c.want, err)
		}
		if want := `SELECT ` + c.want + ` FROM "auth"."users" AS "u"`; q.SQL != want {
			t.Errorf("got  %s\nwant %s", q.SQL, want)
		}
	}
	for _, e := range []sqlb.Expr[string]{pg.CollateWith(tEmail, pg.Collation{Schema: "acme"}), pg.CollateWith(tEmail, pg.Collation{}), pg.Collate(tEmail, "")} {
		if _, err := pg.Select().Exprs(e).From(tUsers).Build(); !errors.Is(err, pg.ErrEmptyName) {
			t.Errorf("a collation with no name: %v, want ErrEmptyName", err)
		}
	}
}

// TestCollateWith_ComposesWhereAQueryUsesIt places the qualified operator
// where a query uses a collation: a comparison, whose bound value takes the
// collation from the column it meets, and an ordering term. COLLATE binds
// tighter than every comparison operator and applies to the expression it
// follows, so the operator writes no parentheses of its own; the comparison
// writes its own, as every comparison does.
func TestCollateWith_ComposesWhereAQueryUsesIt(t *testing.T) {
	ci := pg.Collation{Schema: "acme", Name: "ci"}
	q, err := pg.Select().Exprs(tUserID).From(tUsers).
		Where(sqlb.Eq(pg.CollateWith(tEmail, ci), "Alice@example.com")).
		Order(sqlb.OrderBy(pg.CollateWith(sqlb.Lower(tEmail), ci), sqlb.SortAsc)).Build()
	if err != nil {
		t.Fatal(err)
	}
	want := `SELECT "u"."id" FROM "auth"."users" AS "u" WHERE ("u"."email" COLLATE "acme"."ci" = $1) ORDER BY lower("u"."email") COLLATE "acme"."ci" ASC`
	if q.SQL != want {
		t.Errorf("got  %s\nwant %s", q.SQL, want)
	}
}
