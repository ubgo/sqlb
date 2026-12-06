package catalog_test

import (
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestCompareType_PostgresParsesBothSpellings pins the closed table: every
// spelling of a built-in type is the type format_type prints, with its
// modifier and the defaults an omitted one takes, and a type outside the
// table is the same only when it is spelled as format_type prints it. The
// live spellings are format_type's, measured on Postgres 17 and 18 by
// TestCatalog_PostgresReadsTypesWithTheirModifiers in contrib/driver-pgx.
func TestCompareType_PostgresParsesBothSpellings(t *testing.T) {
	for _, c := range []struct {
		declared, live string
		want           catalog.TypeVerdict
	}{
		{"INT4", "integer", catalog.TypeSame},
		{"int", "integer", catalog.TypeSame},
		{"serial", "integer", catalog.TypeSame},
		{"BIGSERIAL", "bigint", catalog.TypeSame},
		{"int2", "smallint", catalog.TypeSame},
		{"integer", "bigint", catalog.TypeDiffers},
		{"VARCHAR(20)", "character varying(20)", catalog.TypeSame},
		{"varchar(20)", "character varying(40)", catalog.TypeDiffers},
		{"varchar", "character varying", catalog.TypeSame},
		{"varchar", "character varying(20)", catalog.TypeDiffers},
		{"char", "character(1)", catalog.TypeSame},
		{"char(3)", "character(3)", catalog.TypeSame},
		{"DECIMAL(10, 2)", "numeric(10,2)", catalog.TypeSame},
		{"numeric(5)", "numeric(5,0)", catalog.TypeSame},
		{"NUMERIC", "numeric(10,2)", catalog.TypeDiffers},
		{"float", "double precision", catalog.TypeSame},
		{"float(10)", "real", catalog.TypeSame},
		{"float(30)", "double precision", catalog.TypeSame},
		{"timestamptz(3)", "timestamp(3) with time zone", catalog.TypeSame},
		{"TIMESTAMPTZ", "timestamp(3) with time zone", catalog.TypeDiffers},
		{"timestamp", "timestamp without time zone", catalog.TypeSame},
		{"time(2)", "time(2) without time zone", catalog.TypeSame},
		{"bool", "boolean", catalog.TypeSame},
		{"bit", "bit(1)", catalog.TypeSame},
		{"varbit(4)", "bit varying(4)", catalog.TypeSame},
		{"int[]", "integer[]", catalog.TypeSame},
		{"int[][]", "integer[]", catalog.TypeSame},
		{"int[3]", "integer[]", catalog.TypeSame},
		{"int", "integer[]", catalog.TypeDiffers},
		{"varchar(20)[]", "character varying(20)[]", catalog.TypeSame},
		{"citext", "citext", catalog.TypeSame},
		{"vector(3)", "vector(3)", catalog.TypeSame},
		{"geometry(Point, 4326)", "geometry(Point,4326)", catalog.TypeSame},
		{"interval day to second", "interval day to second", catalog.TypeSame},
		{`"char"`, `"char"`, catalog.TypeSame},
		{"mood", "text", catalog.TypeDiffers},
		{"public.mood", "mood", catalog.TypeDiffers},
		{"text", "citext", catalog.TypeDiffers},
	} {
		live := catalog.Column{Type: "unused", ColumnType: c.live}
		if got := catalog.CompareType(render.DialectPostgres, schema.Column{Raw: c.declared}, live); got != c.want {
			t.Errorf("%s over %s: CompareType = %v, want %v", c.declared, c.live, got, c.want)
		}
	}
}

// TestCompareType_PostgresPortableTypesAreTheirSpelling pins that a portable
// type is compared through the spelling schema.EngineType gives it, parsed as
// a raw one is, and that a column read without format_type falls back to
// data_type.
func TestCompareType_PostgresPortableTypesAreTheirSpelling(t *testing.T) {
	for _, c := range []struct {
		declared schema.Type
		live     catalog.Column
		want     catalog.TypeVerdict
	}{
		{schema.TypeTimestamp, catalog.Column{ColumnType: "timestamp with time zone"}, catalog.TypeSame},
		{schema.TypeFloat, catalog.Column{ColumnType: "double precision"}, catalog.TypeSame},
		{schema.TypeJSON, catalog.Column{ColumnType: "jsonb"}, catalog.TypeSame},
		{schema.TypeDecimal, catalog.Column{ColumnType: "numeric"}, catalog.TypeSame},
		{schema.TypeBigInt, catalog.Column{ColumnType: "integer"}, catalog.TypeDiffers},
		{schema.TypeText, catalog.Column{Type: "text"}, catalog.TypeSame},
		{schema.TypeText, catalog.Column{Type: "character varying"}, catalog.TypeDiffers},
	} {
		if got := catalog.CompareType(render.DialectPostgres, schema.Column{Type: c.declared}, c.live); got != c.want {
			t.Errorf("%s over %+v: CompareType = %v, want %v", c.declared, c.live, got, c.want)
		}
	}
}

// TestWidening_IsAClosedPostgresTable pins every widening a migration makes
// without asking, with its cost, and the changes next to them that are not
// one: a narrowing, a change of scale, an array, a type outside the table,
// the same type, MySQL, which has no table, and SQLite's one row, two
// spellings of one affinity (TestWidening_SQLiteKeepsAnAffinity has the rest).
func TestWidening_IsAClosedPostgresTable(t *testing.T) {
	for _, c := range []struct {
		engine         string
		declared, live string
		want           catalog.TypeWidening
	}{
		{render.DialectPostgres, "bigint", "integer", catalog.WidensWithRewrite},
		{render.DialectPostgres, "int8", "smallint", catalog.WidensWithRewrite},
		{render.DialectPostgres, "integer", "smallint", catalog.WidensWithRewrite},
		{render.DialectPostgres, "integer", "bigint", catalog.NotWidening},
		{render.DialectPostgres, "varchar(40)", "character varying(20)", catalog.WidensInPlace},
		{render.DialectPostgres, "varchar", "character varying(20)", catalog.WidensInPlace},
		{render.DialectPostgres, "text", "character varying(20)", catalog.WidensInPlace},
		{render.DialectPostgres, "text", "character varying", catalog.WidensInPlace},
		{render.DialectPostgres, "varchar(10)", "character varying(20)", catalog.NotWidening},
		{render.DialectPostgres, "varchar(20)", "character varying", catalog.NotWidening},
		{render.DialectPostgres, "varchar(20)", "text", catalog.NotWidening},
		{render.DialectPostgres, "varchar(20)", "character varying(20)", catalog.NotWidening},
		{render.DialectPostgres, "numeric(12,2)", "numeric(10,2)", catalog.WidensInPlace},
		{render.DialectPostgres, "numeric", "numeric(10,2)", catalog.WidensInPlace},
		{render.DialectPostgres, "numeric(12)", "numeric(10,0)", catalog.WidensInPlace},
		{render.DialectPostgres, "numeric(12,3)", "numeric(10,2)", catalog.NotWidening},
		{render.DialectPostgres, "numeric(8,2)", "numeric(10,2)", catalog.NotWidening},
		{render.DialectPostgres, "numeric(10,2)", "numeric", catalog.NotWidening},
		{render.DialectPostgres, "bigint[]", "integer[]", catalog.NotWidening},
		{render.DialectPostgres, "double precision", "real", catalog.NotWidening},
		{render.DialectPostgres, "text", "citext", catalog.NotWidening},
		{render.DialectPostgres, "bigint", "text", catalog.NotWidening},
		{render.DialectMySQL, "bigint", "int", catalog.NotWidening},
		{render.DialectSQLite, "text", "varchar(20)", catalog.WidensWithRewrite},
	} {
		live := catalog.Column{Type: c.live, ColumnType: c.live}
		if got := catalog.Widening(c.engine, schema.Column{Raw: c.declared}, live); got != c.want {
			t.Errorf("%s: %s over %s: Widening = %v, want %v", c.engine, c.declared, c.live, got, c.want)
		}
	}
	if got := catalog.Widening(render.DialectPostgres, schema.Column{Type: schema.TypeBigInt}, catalog.Column{ColumnType: "integer"}); got != catalog.WidensWithRewrite {
		t.Errorf("a portable bigint over a live integer: Widening = %v, want WidensWithRewrite", got)
	}
	if got := catalog.Widening(render.DialectPostgres, schema.Column{}, catalog.Column{ColumnType: "integer"}); got != catalog.NotWidening {
		t.Errorf("a declaration with no type: Widening = %v, want NotWidening", got)
	}
}
