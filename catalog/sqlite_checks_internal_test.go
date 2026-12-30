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

// TestSQLiteUniques_ReadsTheElementListOnly reads the UNIQUE constraints of
// CREATE TABLE texts written the ways SQLite keeps them: a table's and a
// column's, named and not, with a conflict action, a collation in a key part,
// without the comma SQLite does not ask for between two constraints, and the
// word UNIQUE where it is a name, a string or a comment.
func TestSQLiteUniques_ReadsTheElementListOnly(t *testing.T) {
	cases := []struct {
		name, create string
		want         []UniqueConstraint
	}{
		{"none", `CREATE TABLE "w" ("id" INTEGER NOT NULL, PRIMARY KEY ("id"))`, nil},
		{"table's", `CREATE TABLE "w" ("a" TEXT, "b" TEXT, CONSTRAINT "w_ab" UNIQUE ("a", "b"), UNIQUE ("b" COLLATE NOCASE DESC) ON CONFLICT ignore)`,
			[]UniqueConstraint{{Name: "w_ab", Columns: []string{"a", "b"}}, {Columns: []string{"b"}, Conflict: "IGNORE"}}},
		{"column's", "CREATE TABLE w ([a b] TEXT CONSTRAINT a_u UNIQUE ON CONFLICT REPLACE NOT NULL, c INT DEFAULT 1 unique)",
			[]UniqueConstraint{{Name: "a_u", Columns: []string{"a b"}, Conflict: "REPLACE"}, {Columns: []string{"c"}}}},
		{"no comma between", `CREATE TABLE w (a, b, CONSTRAINT x UNIQUE (a) CONSTRAINT "y""z" UNIQUE (b))`,
			[]UniqueConstraint{{Name: "x", Columns: []string{"a"}}, {Name: `y"z`, Columns: []string{"b"}}}},
		{"not one", "CREATE TABLE w (\"UNIQUE\" TEXT DEFAULT 'UNIQUE (a)' CHECK (a <> 'UNIQUE') -- UNIQUE (a)\n)", nil},
		{"no element list", ``, nil},
	}
	for _, c := range cases {
		if got := sqliteUniques(c.create); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.name, got, c.want)
		}
	}
}

// TestSQLiteForeignKeyNames_ReadsTheElementListOnly reads the names of the
// foreign keys of a CREATE TABLE, a table's and a column's, named and not, in
// the order written, and none from a name, a string or a comment.
func TestSQLiteForeignKeyNames_ReadsTheElementListOnly(t *testing.T) {
	for create, want := range map[string][]string{
		`CREATE TABLE "o" ("a" INT, "b" INT, CONSTRAINT "o_a" FOREIGN KEY ("a") REFERENCES "w" ("id") ON DELETE CASCADE, FOREIGN KEY (b) REFERENCES w)`: {"o_a", ""},
		"CREATE TABLE o ([a b] INT CONSTRAINT [x y] REFERENCES w (id) NOT NULL, c INT CONSTRAINT c_ok CHECK (c > 0) references w)":                      {"x y", ""},
		"CREATE TABLE o (\"REFERENCES\" TEXT DEFAULT 'REFERENCES w' -- REFERENCES w\n)":                                                                 nil,
		``: nil,
	} {
		if got := sqliteForeignKeyNames(create); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %q, want %q", create, got, want)
		}
	}
}

// TestSQLiteCollations_ReadsEachColumnsOwn reads the collations of CREATE
// TABLE texts written the ways SQLite keeps them: a COLLATE on a column with
// a quoted or a bare name, after other constraints and a named CONSTRAINT,
// two on one column (the last applies, measured on 3.50.3), a quoted and a
// custom name, and the word COLLATE inside a CHECK, a DEFAULT, a generated
// expression, a key's column list, a string, a quoted name and a comment,
// none of which is a column's.
func TestSQLiteCollations_ReadsEachColumnsOwn(t *testing.T) {
	cases := []struct {
		name, create string
		want         map[string]string
	}{
		{"none", `CREATE TABLE "w" ("id" INTEGER NOT NULL, PRIMARY KEY ("id"))`, map[string]string{}},
		{"sqlb's spelling", `CREATE TABLE "w" ("id" INTEGER NOT NULL, "title" TEXT COLLATE NOCASE NOT NULL, PRIMARY KEY ("id"))`,
			map[string]string{"title": "NOCASE"}},
		{"by hand", "CREATE TABLE w (A text not null constraint a_ok collate nocase, [b c] TEXT COLLATE rtrim COLLATE \"binary\", d TEXT collate widgets_ci, \"e\"\"f\" TEXT COLLATE \"Widgets Ci\")",
			map[string]string{"a": "NOCASE", "b c": "BINARY", "d": "widgets_ci", `e"f`: "Widgets Ci"}},
		{"not a column's", "CREATE TABLE w (a TEXT CHECK (a COLLATE NOCASE <> '') DEFAULT ('x' COLLATE NOCASE), b TEXT AS (a COLLATE RTRIM), \"COLLATE\" TEXT, c TEXT DEFAULT 'COLLATE NOCASE' -- COLLATE NOCASE\n, /* COLLATE NOCASE */ d TEXT, PRIMARY KEY (a COLLATE NOCASE), UNIQUE (b COLLATE NOCASE), CHECK (d COLLATE NOCASE > ''))",
			map[string]string{}},
		{"no element list", ``, map[string]string{}},
	}
	for _, c := range cases {
		if got := sqliteCollations(c.create); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.name, got, c.want)
		}
	}
}

// TestSQLiteGenerated_ReadsEachColumnsExpression: the expression is what stands
// after a definition's own AS, with GENERATED ALWAYS or without, and an AS
// inside a CAST, a default or a constraint is not one.
func TestSQLiteGenerated_ReadsEachColumnsExpression(t *testing.T) {
	const create = `CREATE TABLE t (
		id INTEGER PRIMARY KEY, name TEXT DEFAULT (CAST(1 AS TEXT)), -- AS (no)
		"Upper" TEXT GENERATED ALWAYS AS ( upper("name") ) VIRTUAL,
		n INTEGER NOT NULL as (CAST(length(name) AS INTEGER)) STORED,
		w TEXT COLLATE NOCASE AS (name || ' AS (x)'),
		c TEXT CHECK (CAST(c AS TEXT) <> ''),
		CHECK (CAST(id AS TEXT) <> ''))`
	want := map[string]string{"upper": `upper("name")`, "n": "CAST(length(name) AS INTEGER)", "w": "name || ' AS (x)'"}
	if got := sqliteGenerated(create); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
