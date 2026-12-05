package migrate

import (
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// TestNotNullCheckName_FitsPostgres pins the temporary check's name: readable
// while it fits Postgres's 63 bytes, and a hash of the column that fits
// whatever the names' lengths otherwise, one per column of a table, the same
// on every run, so a later run finds the check an earlier one left.
func TestNotNullCheckName_FitsPostgres(t *testing.T) {
	if got := notNullCheckName("widgets", "sku"); got != "widgets_sku_sqlb_nn" {
		t.Errorf("a short name: %q, want widgets_sku_sqlb_nn", got)
	}
	table := strings.Repeat("w", 40)
	a, b := notNullCheckName(table, strings.Repeat("a", 30)), notNullCheckName(table, strings.Repeat("b", 30))
	for _, n := range []string{a, b} {
		if len(n) > 63 || !strings.HasPrefix(n, "sqlb_nn_") {
			t.Errorf("a long name: %q (%d bytes), want sqlb_nn_<hash> within 63 bytes", n, len(n))
		}
	}
	if a == b {
		t.Errorf("two columns of one table share the temporary check name %q", a)
	}
	if again := notNullCheckName(table, strings.Repeat("a", 30)); again != a {
		t.Errorf("the name moved between calls: %q, then %q", a, again)
	}
}

// TestParseState_Defaults pins that the recorded state keeps each column's
// default exactly as the definition wrote it, a quote inside a literal and an
// expression's parentheses included, and none for a column without one: the
// text an expression default is compared against (decision A5).
func TestParseState_Defaults(t *testing.T) {
	status, expires := sqlb.Col[string](widgetsT, "status"), sqlb.Col[string](widgetsT, "expires_at")
	c := widgetsOwner(pg.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName), ddl.Column(status).Default("it's new"),
		ddl.Column(expires).DefaultExpr(sqlb.Literal[string]("now() + interval '1 day'"))).Clause(pg.PrimaryKey(wID)))
	r := recordedOf(t, pg.Dialect{}, c)
	for path, want := range map[string]string{
		`table "widgets" column "status"`:     `'it''s new'`,
		`table "widgets" column "expires_at"`: `(now() + interval '1 day')`,
		`table "widgets" column "name"`:       ``,
	} {
		if got := r.defaultOf(path); got != want {
			t.Errorf("%s: recorded default %q, want %q", path, got, want)
		}
	}
	if got := (recordedState{}).defaultOf(`table "widgets" column "status"`); got != "" {
		t.Errorf("no state recorded: default %q, want none", got)
	}
}
