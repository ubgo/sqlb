package catalog_test

import (
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestSameCollation_ComparesInOneForm pins engine fact 4 without a server: a
// declaration names a collation bare or qualified, Postgres reports it
// qualified with whether search_path finds it by its bare name, and MySQL
// reports a name with no schema whose case does not matter. A bare name
// with a dot in it, a libc collation's, is never split.
func TestSameCollation_ComparesInOneForm(t *testing.T) {
	visible := catalog.Column{Collation: "public.widgets_ci", CollationVisible: true}
	hidden := catalog.Column{Collation: "shop.widgets_ci"}
	libc := catalog.Column{Collation: "pg_catalog.en_US.utf8", CollationVisible: true}
	mysqlBin := catalog.Column{Collation: "utf8mb4_bin"}
	for _, c := range []struct {
		declared string
		live     catalog.Column
		want     bool
	}{
		{"", hidden, true},                   // a definition stating none is not judged
		{"widgets_ci", visible, true},        // bare, and search_path finds it
		{"public.widgets_ci", visible, true}, // qualified, the same collation
		{"widgets_ci", hidden, false},        // bare, but search_path finds another one or none
		{"shop.widgets_ci", hidden, true},    // qualified, not on the path
		{"other.widgets_ci", visible, false}, // another schema's collation of the same name
		{"Widgets_CI", visible, false},       // Postgres names are case-sensitive
		{"en_US.utf8", libc, true},           // a bare name holding a dot
		{"pg_catalog.en_US.utf8", libc, true},
		{"en_US", libc, false},
		{"UTF8MB4_BIN", mysqlBin, true}, // MySQL names are not case-sensitive
		{"utf8mb4_0900_ai_ci", mysqlBin, false},
		{"utf8_bin", catalog.Column{Collation: "utf8mb3_bin"}, true}, // MySQL 8.4 reads utf8_bin back as utf8mb3_bin
		{"UTF8_BIN", catalog.Column{Collation: "utf8mb3_bin"}, true},
		{"utf8_bin", mysqlBin, false},                         // utf8 is utf8mb3, never utf8mb4
		{"NOCASE", catalog.Column{Collation: "NOCASE"}, true}, // SQLite
		{"nocase", catalog.Column{Collation: "NOCASE"}, true},
		{"C", catalog.Column{}, false}, // a column that takes no collation
	} {
		if got := catalog.SameCollation(c.declared, c.live); got != c.want {
			t.Errorf("SameCollation(%q, %+v) = %v, want %v", c.declared, c.live, got, c.want)
		}
	}
}

// TestSameDeclaredCollation_ComparesIdentifiers pins how two declarations'
// collations are compared, the question a migration asks of two columns a
// foreign key joins: on Postgres as identifiers, a bare name resolved to
// pg_catalog or the default schema and never split at a dot, the name
// case-sensitive; elsewhere by name without case. Until 2026-12-12 the
// migration lower-cased both texts, so a bare "widgets_ci" and
// "public.widgets_ci" were two collations and a Postgres column changed
// alone, which Postgres 18 refuses for a nondeterministic one.
func TestSameDeclaredCollation_ComparesIdentifiers(t *testing.T) {
	bare := func(name string) schema.Column { return schema.Column{Collation: name} }
	in := func(sch, name string) schema.Column {
		return schema.Column{Collation: sch + "." + name, CollationSchema: sch}
	}
	for _, c := range []struct {
		engine string
		a, b   schema.Column
		want   bool
	}{
		{render.DialectPostgres, bare(""), bare(""), true},
		{render.DialectPostgres, bare(""), bare("widgets_ci"), false},
		{render.DialectPostgres, bare("widgets_ci"), bare("widgets_ci"), true},
		{render.DialectPostgres, bare("widgets_ci"), in("public", "widgets_ci"), true}, // the default schema
		{render.DialectPostgres, in("public", "widgets_ci"), bare("widgets_ci"), true},
		{render.DialectPostgres, bare("widgets_ci"), in("shop", "widgets_ci"), false}, // not the default schema
		{render.DialectPostgres, in("shop", "widgets_ci"), in("shop", "widgets_ci"), true},
		{render.DialectPostgres, in("shop", "widgets_ci"), in("other", "widgets_ci"), false},
		{render.DialectPostgres, bare("C"), in("pg_catalog", "C"), true},                // searched first
		{render.DialectPostgres, bare("Widgets_CI"), in("public", "widgets_ci"), false}, // names are case-sensitive
		{render.DialectPostgres, bare("widgets_ci"), bare("WIDGETS_CI"), false},
		{render.DialectPostgres, bare("public.widgets_ci"), in("public", "widgets_ci"), false}, // one identifier holding a dot
		{render.DialectPostgres, bare("en_US.utf8"), in("pg_catalog", "en_US.utf8"), true},     // never split at the dot
		{render.DialectPostgres, in("app", "ci.v1"), in("app", "ci.v1"), true},
		{render.DialectPostgres, in("app", "ci.v1"), bare("ci.v1"), false},
		{render.DialectMySQL, bare("utf8mb4_bin"), bare("UTF8MB4_BIN"), true},
		{render.DialectMySQL, bare("utf8_bin"), bare("utf8mb3_bin"), true},
		{render.DialectMySQL, bare("utf8_bin"), bare("utf8mb4_bin"), false},
		{render.DialectSQLite, bare("NOCASE"), bare("nocase"), true},
		{render.DialectSQLite, bare("NOCASE"), bare("RTRIM"), false},
	} {
		if got := catalog.SameDeclaredCollation(c.engine, "public", c.a, c.b); got != c.want {
			t.Errorf("SameDeclaredCollation(%s, %+v, %+v) = %v, want %v", c.engine, c.a, c.b, got, c.want)
		}
	}
}

// TestCollationIs_JudgesTheDefault pins the comparer a check of a live
// database asks of every column: a declared collation as SameCollation
// compares it, and an empty one as the collation a column stating none
// takes on each engine, so a collation only a definition or a hand change
// gives is not it. SameCollation calls every live collation the same as an
// empty declaration, which is the case this comparer exists for.
func TestCollationIs_JudgesTheDefault(t *testing.T) {
	pgTable := catalog.Table{}
	pgDefault := catalog.Column{Collation: "pg_catalog.default", CollationVisible: true}
	pgC := catalog.Column{Collation: "pg_catalog.C", CollationVisible: true}
	mysqlTable := catalog.Table{Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci"}
	mysqlOldTable := catalog.Table{Charset: "utf8mb3", Collation: "utf8mb3_general_ci"}
	sqliteTable := catalog.Table{Collation: catalog.SQLiteDefaultCollation}
	for _, c := range []struct {
		name     string
		declared string
		live     catalog.Column
		table    catalog.Table
		want     bool
	}{
		{"postgres none, default", "", pgDefault, pgTable, true},
		{"postgres none, made C", "", pgC, pgTable, false},
		{"postgres none, a type with no collation", "", catalog.Column{}, pgTable, true},
		{"postgres C, has C", "C", pgC, pgTable, true},
		{"postgres C qualified, has C", "pg_catalog.C", pgC, pgTable, true},
		{"postgres C, has the default", "C", pgDefault, pgTable, false},
		{"postgres default by name", "default", pgDefault, pgTable, true},
		{"mysql none, the table's default", "", catalog.Column{Collation: "utf8mb4_0900_ai_ci"}, mysqlTable, true},
		{"mysql none, made bin", "", catalog.Column{Collation: "utf8mb4_bin"}, mysqlTable, false},
		{"mysql none, utf8 table read as utf8mb3", "", catalog.Column{Collation: "utf8mb3_general_ci"}, mysqlOldTable, true},
		{"mysql bin, has bin in capitals", "UTF8MB4_BIN", catalog.Column{Collation: "utf8mb4_bin"}, mysqlTable, true},
		{"mysql bin, has the default", "utf8mb4_bin", catalog.Column{Collation: "utf8mb4_0900_ai_ci"}, mysqlTable, false},
		{"mysql the default stated, has it", "utf8mb4_0900_ai_ci", catalog.Column{Collation: "utf8mb4_0900_ai_ci"}, mysqlTable, true},
		{"mysql none, a type with no collation", "", catalog.Column{}, mysqlTable, true},
		{"sqlite none, BINARY", "", catalog.Column{Collation: "BINARY"}, sqliteTable, true},
		{"sqlite none, made NOCASE", "", catalog.Column{Collation: "NOCASE"}, sqliteTable, false},
		{"sqlite BINARY stated, has BINARY", "BINARY", catalog.Column{Collation: "BINARY"}, sqliteTable, true},
		{"sqlite NOCASE, has BINARY", "NOCASE", catalog.Column{Collation: "BINARY"}, sqliteTable, false},
	} {
		if got := catalog.CollationIs(c.declared, c.live, c.table); got != c.want {
			t.Errorf("%s: CollationIs(%q, %+v, %+v) = %v, want %v", c.name, c.declared, c.live, c.table, got, c.want)
		}
	}
}
