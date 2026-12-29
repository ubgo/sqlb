package migrate

import (
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// TestCheckNames is which columns a check's text, as SQLite keeps it, names:
// quoted in every way SQLite takes, bare in any case, and never from inside
// a string, a comment or a longer name.
func TestCheckNames(t *testing.T) {
	for text, want := range map[string]bool{
		`"size" IN ('a')`: true, "`size` > 1": true, `[size] > 1`: true, `SIZE > 1`: true, `length(size)>1`: true, `1<size`: true,
		`"size_unit" > 1`: false, `resize > 1`: false, `"a" = 'size'`: false, `"a" = 'it''s size'`: false, `"si""ze" > 1`: false,
		"a > 1 -- size\n": false, `a > /* size */ 1`: false, `a > 1 -- size`: false, `[size`: false,
		`size(a) > 1`: false, `size (a) > 1`: false, `size IN (1)`: true, `"size"(1)`: true, `x'00' < a`: false,
	} {
		if got := checkNames(text, "size"); got != want {
			t.Errorf("checkNames(%s) = %v, want %v", text, got, want)
		}
	}
}

// TestRenameInCheck is a check's text after its column was renamed, as
// SQLite's RENAME COLUMN leaves it.
func TestRenameInCheck(t *testing.T) {
	for text, want := range map[string]string{
		`"size" IN ('size') OR SIZE > 1`: `"wi""de" IN ('size') OR "wi""de" > 1`,
		"[size]>`size`":                  `"wi""de">"wi""de"`,
		`size(size)`:                     `size("wi""de")`,
		`"size_unit" > 1`:                `"size_unit" > 1`,
		``:                               ``,
	} {
		if got := renameInCheck(text, "size", quoteSQLite(`wi"de`)); got != want {
			t.Errorf("%s became %s, want %s", text, got, want)
		}
	}
}

// TestCarryLive is what a rebuild carries of a live table: the columns and
// checks named, exactly as the catalogue has them, and a check on a carried
// column with it. What is not named, and what cannot be restated, stays out,
// for the rebuild to refuse: above all a check whose text names a column the
// table no longer has, which SQLite would read as a string and never refuse
// a row for.
func TestCarryLive(t *testing.T) {
	table := sqlb.Table{Name: "widgets"}
	id := sqlb.Col[int64](table, "id")
	ct := sqliteddl.CreateTable(table).Column(ddl.Column(id)).Clause(sqliteddl.PrimaryKey(id))
	desc, err := ct.Describe()
	if err != nil {
		t.Fatal(err)
	}
	def := "lower('A')"
	lt := catalog.Table{Name: "widgets", Collation: catalog.SQLiteDefaultCollation, PrimaryKey: []string{"id", "part"}, Columns: []catalog.Column{
		{Name: "id", Type: "INTEGER"}, {Name: "part", Type: "TEXT"}, {Name: "untyped", Nullable: true},
		{Name: "size", Type: "VARCHAR(9)", Default: &def, Collation: "NOCASE"}, {Name: "note", Type: "TEXT", Nullable: true, Collation: "BINARY"},
		{Name: "odd", Type: "TEXT", Collation: "MINE"}, {Name: "stranger", Type: "TEXT"},
	}, Checks: []schema.Check{
		{Name: "size_known", Expr: `"size" IN ('a', 'b')`}, {Name: "retired", Expr: `"id" > 0`}, {Name: "stale", Expr: `"gone" > 0`}, {Name: "undeclared", Expr: `"id" < 9`}, {Expr: `"size" <> ''`},
	}}
	out, got := carryLive(ct, desc, lt, carriedNames{columns: []string{"part", "untyped", "size", "note", "odd", "missing"}, checks: []string{"retired", "stale"}})
	if names := columnNames(&got); !slices.Equal(names, []string{"id", "size", "note"}) {
		t.Errorf("columns %q", names)
	}
	var checks []string
	for _, c := range got.Checks {
		checks = append(checks, c.Name)
	}
	if !slices.Equal(checks, []string{"size_known", "retired"}) {
		t.Errorf("checks %q", checks)
	}
	script, err := out.Build()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"size" VARCHAR(9) COLLATE NOCASE NOT NULL DEFAULT (lower('A'))`, `"note" TEXT,`, `CONSTRAINT "size_known" CHECK ("size" IN ('a', 'b'))`, `CONSTRAINT "retired" CHECK ("id" > 0)`} {
		if !strings.Contains(script[0].SQL, want) {
			t.Errorf("the rebuild does not write %s:\n%s", want, script[0].SQL)
		}
	}
	if len(desc.Columns) != 1 || len(desc.Checks) != 0 {
		t.Error("carryLive changed the description it was given")
	}
}
