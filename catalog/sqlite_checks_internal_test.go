package catalog

import (
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/schema"
)

// TestSQLiteChecks_ReadsTheElementListOnly reads the checks of CREATE TABLE
// texts written the ways SQLite keeps them: named table and column checks,
// an unnamed one, quoted names, and the word CHECK, a parenthesis and a comma
// inside strings, names, defaults and comments, none of which is a check.
func TestSQLiteChecks_ReadsTheElementListOnly(t *testing.T) {
	cases := []struct {
		name, create string
		want         []schema.Check
	}{
		{"none", `CREATE TABLE "w" ("id" INTEGER NOT NULL, PRIMARY KEY ("id"))`, nil},
		{"table check", `CREATE TABLE "w" ("qty" INTEGER, CONSTRAINT "w_qty" CHECK ("qty" > 0))`,
			[]schema.Check{{Name: "w_qty", Expr: `"qty" > 0`}}},
		{"column and unnamed", "CREATE TABLE w (a TEXT CONSTRAINT [a ok] CHECK (length(a) > 0) DEFAULT 'CHECK (x)', b INT CHECK(b <> 0) -- CHECK (c)\n, /* CHECK (d) */ \"CHECK\" TEXT)",
			[]schema.Check{{Name: "a ok", Expr: "length(a) > 0"}, {Name: "", Expr: "b <> 0"}}},
		{"nested and quoted", `CREATE TABLE "a ""b""" (s TEXT, CONSTRAINT "x""y" CHECK (s IN ('(', ')', ',')) )`,
			[]schema.Check{{Name: `x"y`, Expr: `s IN ('(', ')', ',')`}}},
		{"no element list", ``, nil},
	}
	for _, c := range cases {
		if got := sqliteChecks(c.create); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.name, got, c.want)
		}
	}
}
