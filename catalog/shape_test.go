package catalog_test

import (
	"slices"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestCompareType_IsStrictAndSaysWhenItCannotJudge pins the type rule both
// contrib/vet and contrib/migrate apply: a declared type, portable or raw, is
// the exact type its DDL writes, read from format_type on Postgres,
// column_type on MySQL and the declared type on SQLite; a declaration with no
// type, an engine with no table and a MySQL raw spelling column_type does not
// print are not judged rather than called equal.
func TestCompareType_IsStrictAndSaysWhenItCannotJudge(t *testing.T) {
	for _, c := range []struct {
		name     string
		engine   string
		declared schema.Column
		live     catalog.Column
		want     catalog.TypeVerdict
	}{
		{"pg timestamptz", render.DialectPostgres, schema.Column{Type: schema.TypeTimestamp}, catalog.Column{Type: "timestamp with time zone"}, catalog.TypeSame},
		{"pg timestamp without zone", render.DialectPostgres, schema.Column{Type: schema.TypeTimestamp}, catalog.Column{Type: "timestamp without time zone"}, catalog.TypeDiffers},
		{"pg json is not jsonb", render.DialectPostgres, schema.Column{Type: schema.TypeJSON}, catalog.Column{Type: "json"}, catalog.TypeDiffers},
		{"pg integer declared text", render.DialectPostgres, schema.Column{Type: schema.TypeText}, catalog.Column{Type: "integer"}, catalog.TypeDiffers},
		{"mysql boolean", render.DialectMySQL, schema.Column{Type: schema.TypeBool}, catalog.Column{Type: "tinyint", ColumnType: "tinyint(1)"}, catalog.TypeSame},
		{"mysql bigint", render.DialectMySQL, schema.Column{Type: schema.TypeBigInt}, catalog.Column{Type: "bigint", ColumnType: "bigint"}, catalog.TypeSame},
		{"mysql int declared bigint", render.DialectMySQL, schema.Column{Type: schema.TypeBigInt}, catalog.Column{Type: "int", ColumnType: "int"}, catalog.TypeDiffers},
		{"sqlite declared type", render.DialectSQLite, schema.Column{Type: schema.TypeText}, catalog.Column{Type: "text"}, catalog.TypeSame},
		{"sqlite integer declared text", render.DialectSQLite, schema.Column{Type: schema.TypeText}, catalog.Column{Type: "integer"}, catalog.TypeDiffers},
		{"pg raw is judged", render.DialectPostgres, schema.Column{Raw: "varchar(20)"}, catalog.Column{Type: "integer", ColumnType: "integer"}, catalog.TypeDiffers},
		{"pg numeric is not numeric(10,2)", render.DialectPostgres, schema.Column{Type: schema.TypeDecimal}, catalog.Column{Type: "numeric", ColumnType: "numeric(10,2)"}, catalog.TypeDiffers},
		{"sqlite raw is its declared text", render.DialectSQLite, schema.Column{Raw: "VARCHAR(20)"}, catalog.Column{Type: "varchar(20)"}, catalog.TypeSame},
		{"sqlite raw differs", render.DialectSQLite, schema.Column{Raw: "VARCHAR(20)"}, catalog.Column{Type: "varchar(40)"}, catalog.TypeDiffers},
		{"mysql raw as column_type prints it", render.DialectMySQL, schema.Column{Raw: "VARCHAR(100)"}, catalog.Column{Type: "varchar", ColumnType: "varchar(100)"}, catalog.TypeSame},
		{"mysql raw alias is the type", render.DialectMySQL, schema.Column{Raw: "INTEGER"}, catalog.Column{Type: "int", ColumnType: "int"}, catalog.TypeSame},
		{"mysql raw display width ignored", render.DialectMySQL, schema.Column{Raw: "INT(11) UNSIGNED"}, catalog.Column{Type: "int", ColumnType: "int unsigned"}, catalog.TypeSame},
		{"mysql raw tinyint(1) is not tinyint", render.DialectMySQL, schema.Column{Raw: "TINYINT(1)"}, catalog.Column{Type: "tinyint", ColumnType: "tinyint"}, catalog.TypeDiffers},
		{"mysql raw wider integer differs", render.DialectMySQL, schema.Column{Raw: "BIGINT"}, catalog.Column{Type: "int", ColumnType: "int"}, catalog.TypeDiffers},
		{"mysql raw signedness differs", render.DialectMySQL, schema.Column{Raw: "INT"}, catalog.Column{Type: "int", ColumnType: "int unsigned"}, catalog.TypeDiffers},
		{"mysql raw longer varchar differs", render.DialectMySQL, schema.Column{Raw: "VARCHAR(40)"}, catalog.Column{Type: "varchar", ColumnType: "varchar(20)"}, catalog.TypeDiffers},
		{"mysql raw numeric alias", render.DialectMySQL, schema.Column{Raw: "NUMERIC(10,2)"}, catalog.Column{Type: "decimal", ColumnType: "decimal(10,2)"}, catalog.TypeSame},
		{"mysql raw decimal without its scale", render.DialectMySQL, schema.Column{Raw: "DECIMAL(10)"}, catalog.Column{Type: "decimal", ColumnType: "decimal(10,0)"}, catalog.TypeSame},
		{"mysql raw time of precision 0", render.DialectMySQL, schema.Column{Raw: "DATETIME(0)"}, catalog.Column{Type: "datetime", ColumnType: "datetime"}, catalog.TypeSame},
		{"mysql raw float that is a double", render.DialectMySQL, schema.Column{Raw: "FLOAT(30)"}, catalog.Column{Type: "double", ColumnType: "double"}, catalog.TypeSame},
		{"mysql raw year of a width", render.DialectMySQL, schema.Column{Raw: "YEAR(4)"}, catalog.Column{Type: "year", ColumnType: "year"}, catalog.TypeSame},
		{"mysql enum as printed but for its spaces", render.DialectMySQL, schema.Column{Raw: "ENUM('a', 'b c')"}, catalog.Column{Type: "enum", ColumnType: "enum('a','b c')"}, catalog.TypeSame},
		{"mysql enum of a label in another case", render.DialectMySQL, schema.Column{Raw: "ENUM('A')"}, catalog.Column{Type: "enum", ColumnType: "enum('a')"}, catalog.TypeNotCompared},
		{"mysql raw leaving out the filled-in modifiers is not judged", render.DialectMySQL, schema.Column{Raw: "DECIMAL"}, catalog.Column{Type: "decimal", ColumnType: "decimal(10,0)"}, catalog.TypeNotCompared},
		{"mysql raw of a type outside the table is not judged", render.DialectMySQL, schema.Column{Raw: "ENUM('a','b')"}, catalog.Column{Type: "enum", ColumnType: "enum('a','b','c')"}, catalog.TypeNotCompared},
		{"raw on an engine without a table", "oracle", schema.Column{Raw: "varchar(20)"}, catalog.Column{Type: "integer"}, catalog.TypeNotCompared},
		{"no type is not judged", render.DialectPostgres, schema.Column{}, catalog.Column{Type: "integer"}, catalog.TypeNotCompared},
		{"engine without a table", "oracle", schema.Column{Type: schema.TypeText}, catalog.Column{Type: "integer"}, catalog.TypeNotCompared},
	} {
		if got := catalog.CompareType(c.engine, c.declared, c.live); got != c.want {
			t.Errorf("%s: CompareType = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestOrderDifference_JudgesOnlyWhatIsStated pins the key-order rule: an
// index that states no orders is not judged, an unstated direction is
// ascending, and a NULLS placement is judged only when the catalogue reports
// one, against Postgres's default for the direction.
func TestOrderDifference_JudgesOnlyWhatIsStated(t *testing.T) {
	desc := schema.KeyOrder{Direction: schema.Descending}
	for _, c := range []struct {
		name           string
		declared, live schema.Index
		wantD, wantL   []string
	}{
		{"no orders stated", schema.Index{Columns: []string{"a"}}, schema.Index{Columns: []string{"a"}, Orders: []schema.KeyOrder{desc}}, nil, nil},
		{"same direction", schema.Index{Columns: []string{"a"}, Orders: []schema.KeyOrder{desc}}, schema.Index{Columns: []string{"a"}, Orders: []schema.KeyOrder{desc}}, nil, nil},
		{"direction differs", schema.Index{Columns: []string{"a", "b"}, Orders: []schema.KeyOrder{{}, desc}}, schema.Index{Columns: []string{"a", "b"}}, []string{"b DESC"}, []string{"b ASC"}},
		{"default nulls for desc", schema.Index{Columns: []string{"a"}, Orders: []schema.KeyOrder{desc}}, schema.Index{Columns: []string{"a"}, Orders: []schema.KeyOrder{{Direction: schema.Descending, Nulls: schema.NullsFirst}}}, nil, nil},
		{"nulls differ", schema.Index{Columns: []string{"a"}, Orders: []schema.KeyOrder{desc}}, schema.Index{Columns: []string{"a"}, Orders: []schema.KeyOrder{{Direction: schema.Descending, Nulls: schema.NullsLast}}}, []string{"a DESC NULLS FIRST"}, []string{"a DESC NULLS LAST"}},
	} {
		d, l := catalog.OrderDifference(c.declared, c.live)
		if !slices.Equal(d, c.wantD) || !slices.Equal(l, c.wantL) {
			t.Errorf("%s: OrderDifference = %q, %q; want %q, %q", c.name, d, l, c.wantD, c.wantL)
		}
	}
}

// TestSameReferenceAndNormalAction pins how a foreign key's target and
// actions compare: a bare declared name is the table in the default schema,
// and an unstated action is NO ACTION in upper case.
func TestSameReferenceAndNormalAction(t *testing.T) {
	if !catalog.SameReference("widgets", "public.widgets", "public") {
		t.Error("a bare name is the default schema's table")
	}
	if catalog.SameReference("widgets", "shop.widgets", "public") {
		t.Error("a bare name is not another schema's table")
	}
	if !catalog.SameReference("shop.widgets", "shop.widgets", "public") {
		t.Error("a qualified name is itself")
	}
	if got := catalog.NormalAction(""); got != schema.NoAction {
		t.Errorf("NormalAction(\"\") = %q, want NO ACTION", got)
	}
	if got := catalog.NormalAction("cascade"); got != schema.Cascade {
		t.Errorf("NormalAction(cascade) = %q, want CASCADE", got)
	}
}
