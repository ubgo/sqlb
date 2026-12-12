package vet

import (
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestCompareTables_Collations pins the column collation comparison on
// catalogue literals, on every engine's spelling: a collation the DDL states
// is compared by meaning, so a bare Postgres name the search path finds, a
// MySQL name in capitals or in the old utf8 spelling and a SQLite name in
// lower case are the same; a stated collation the column lacks is an error;
// a collation the column has and the DDL states none of is a warning; and a
// column that states none is held to the table's default as the DDL states
// it, else as the database has it.
func TestCompareTables_Collations(t *testing.T) {
	pgDefault := CatalogueColumn{Type: "text", Collation: "pg_catalog.default", CollationVisible: true}
	pgC := CatalogueColumn{Type: "text", Collation: "pg_catalog.C", CollationVisible: true}
	pgHidden := CatalogueColumn{Type: "text", Collation: "shop.widgets_ci"}
	my := func(coll, table string) CatalogueColumn {
		return CatalogueColumn{Type: "varchar", Collation: coll, TableCollation: table}
	}
	lite := func(coll string) CatalogueColumn {
		return CatalogueColumn{Type: "TEXT", Collation: coll, TableCollation: catalog.SQLiteDefaultCollation}
	}
	for _, c := range []struct {
		name      string
		dialect   string
		table     schema.Table // the table's default collation, MySQL's
		declared  string
		live      CatalogueColumn
		want      string // a substring of the one finding, empty for none
		isWarning bool
	}{
		{"postgres none, default", render.DialectPostgres, schema.Table{}, "", pgDefault, "", false},
		{"postgres bare C", render.DialectPostgres, schema.Table{}, "C", pgC, "", false},
		{"postgres qualified C", render.DialectPostgres, schema.Table{}, "pg_catalog.C", pgC, "", false},
		{"postgres none, not collatable", render.DialectPostgres, schema.Table{}, "", CatalogueColumn{Type: "bigint"}, "", false},
		{"postgres C, has default", render.DialectPostgres, schema.Table{}, "C", pgDefault,
			"the DDL's collation is C, the database's is pg_catalog.default, the database's default", false},
		{"postgres bare name off the path", render.DialectPostgres, schema.Table{}, "widgets_ci", pgHidden,
			"the DDL's collation is widgets_ci, the database's is shop.widgets_ci", false},
		{"postgres none, made C", render.DialectPostgres, schema.Table{}, "", pgC,
			"the database's collation is pg_catalog.C and the DDL states none (a column that states none has the database's default, or its type's for a domain declared with a COLLATE)", true},
		{"mysql none, table default", render.DialectMySQL, schema.Table{}, "", my("utf8mb4_0900_ai_ci", "utf8mb4_0900_ai_ci"), "", false},
		{"mysql bin in capitals", render.DialectMySQL, schema.Table{}, "UTF8MB4_BIN", my("utf8mb4_bin", "utf8mb4_0900_ai_ci"), "", false},
		{"mysql old utf8 spelling", render.DialectMySQL, schema.Table{}, "utf8_bin", my("utf8mb3_bin", "utf8mb4_0900_ai_ci"), "", false},
		{"mysql bin, has default", render.DialectMySQL, schema.Table{}, "utf8mb4_bin", my("utf8mb4_0900_ai_ci", "utf8mb4_0900_ai_ci"),
			"the DDL's collation is utf8mb4_bin, the database's is utf8mb4_0900_ai_ci, the table's default, utf8mb4_0900_ai_ci", false},
		{"mysql none, made bin", render.DialectMySQL, schema.Table{}, "", my("utf8mb4_bin", "utf8mb4_0900_ai_ci"),
			"the database's collation is utf8mb4_bin and the DDL states none (a column that states none has the table's default, utf8mb4_0900_ai_ci)", true},
		// The table's default drifted and the column kept the declared one:
		// the table is CheckTables's finding, not the column's.
		{"mysql none, declared table default kept", render.DialectMySQL, schema.Table{Collation: "utf8mb4_bin"}, "", my("utf8mb4_bin", "utf8mb4_0900_ai_ci"), "", false},
		{"mysql none, column off the declared table default", render.DialectMySQL, schema.Table{Collation: "utf8mb4_bin"}, "", my("utf8mb4_0900_ai_ci", "utf8mb4_0900_ai_ci"),
			"the database's collation is utf8mb4_0900_ai_ci and the DDL states none (a column that states none has the table's default, utf8mb4_bin)", true},
		{"sqlite none, BINARY", render.DialectSQLite, schema.Table{}, "", lite("BINARY"), "", false},
		{"sqlite nocase", render.DialectSQLite, schema.Table{}, "nocase", lite("NOCASE"), "", false},
		{"sqlite NOCASE, has BINARY", render.DialectSQLite, schema.Table{}, "NOCASE", lite("BINARY"),
			"the DDL's collation is NOCASE, the database's is BINARY, the default, BINARY", false},
		{"sqlite none, made RTRIM", render.DialectSQLite, schema.Table{}, "", lite("RTRIM"),
			"the database's collation is RTRIM and the DDL states none (a column that states none has the default, BINARY)", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			table := c.table
			table.Name = "widgets"
			table.Columns = []schema.Column{{Name: "name", Raw: "x", Collation: c.declared}}
			got := CompareTables(c.dialect, []schema.Table{table}, Catalogue{"widgets": {"name": c.live}})
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("want no finding, got %v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Pos != "widgets.name" || !strings.Contains(got[0].Message, c.want) || got[0].Warning != c.isWarning {
				t.Fatalf("want one finding at widgets.name containing %q (warning %v), got %+v", c.want, c.isWarning, got)
			}
		})
	}
}

// TestCompareTableDefaults pins the table-level half: a default charset or
// collation the DDL states is compared without case and with utf8 read as
// utf8mb3, a stated one that differs is an error at the table, an unstated
// one is not judged, and a table the database lacks is left to
// CompareTables.
func TestCompareTableDefaults(t *testing.T) {
	snap := catalog.Snapshot{Tables: map[string]catalog.Table{
		"widgets": {Name: "widgets", Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci"},
		"legacy":  {Name: "legacy", Charset: "utf8mb3", Collation: "utf8mb3_bin"},
	}}
	tables := []schema.Table{
		{Name: "widgets", Charset: "UTF8MB4", Collation: "utf8mb4_0900_AI_CI"},
		{Name: "legacy", Charset: "utf8", Collation: "utf8_bin"},
		{Name: "widgets"},
		{Name: "absent", Charset: "latin1", Collation: "latin1_bin"},
	}
	if got := compareTableDefaults(tables, snap); len(got) != 0 {
		t.Fatalf("the same defaults in other spellings, or none stated, are not findings: %v", got)
	}
	drifted := []schema.Table{{Name: "widgets", Charset: "latin1", Collation: "utf8mb4_bin"}}
	got := compareTableDefaults(drifted, snap)
	want := []string{
		"widgets: the DDL's default charset is latin1, the database's is utf8mb4",
		"widgets: the DDL's default collation is utf8mb4_bin, the database's is utf8mb4_0900_ai_ci",
	}
	if len(got) != len(want) {
		t.Fatalf("want %d findings, got %v", len(want), got)
	}
	for i, f := range got {
		if line := f.Pos + ": " + f.Message; line != want[i] || f.Warning {
			t.Errorf("finding %d = %q (warning %v), want the error %q", i, line, f.Warning, want[i])
		}
	}
}
