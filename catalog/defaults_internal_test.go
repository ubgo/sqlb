package catalog

import (
	"testing"

	"github.com/ubgo/sqlb/schema"
)

// TestCompareDefaults_MeasuredSpellings pins the comparison against what each
// engine printed for the same DDL, measured on Postgres 17, MySQL 8.4 and
// SQLite 3.50; the DDL column is what the dialects write.
func TestCompareDefaults_MeasuredSpellings(t *testing.T) {
	s := func(v string) *string { return &v }
	mysql := func(v string) *string { return mysqlCatalogueDefault(&v, "") }
	mysqlExpr := func(v string) *string { return mysqlCatalogueDefault(&v, "DEFAULT_GENERATED") }
	cases := []struct {
		name string
		ddl  string
		cat  *string
		want DefaultVerdict
	}{
		{"pg string with a quote", `'act''ive'`, s(`'act''ive'::text`), DefaultsEqual},
		{"pg negative number, quoted and cast", `-5`, s(`'-5'::integer`), DefaultsEqual},
		{"pg boolean", `true`, s(`true`), DefaultsEqual},
		{"pg float", `1.5`, s(`1.5`), DefaultsEqual},
		{"pg escape string", `E'a\\b'`, s(`'a\b'::text`), DefaultsEqual},
		{"pg empty string", `''`, s(`''::text`), DefaultsEqual},
		{"pg expression", `(now())`, s(`now()`), DefaultsEqual},
		{"pg timestamp literal", `'2026-01-02 03:04:05+00:00'`, s(`'2026-01-02 03:04:05+00'::timestamp with time zone`), DefaultsEqual},
		{"pg DEFAULT NULL is no default", ``, s(`NULL::text`), DefaultsEqual},
		{"pg changed string", `'active'`, s(`'banned'::text`), DefaultsDiffer},
		{"pg changed number", `5`, s(`6`), DefaultsDiffer},
		{"mysql string", `'act''ive'`, mysql(`act'ive`), DefaultsEqual},
		{"mysql TRUE reads back as 1", `TRUE`, mysql(`1`), DefaultsEqual},
		{"mysql FALSE is not 1", `FALSE`, mysql(`1`), DefaultsDiffer},
		{"mysql DECIMAL pads to its scale", `2.5`, mysql(`2.50`), DefaultsEqual},
		{"mysql negative", `-5`, mysql(`-5`), DefaultsEqual},
		{"mysql empty string", `''`, mysql(``), DefaultsEqual},
		{"mysql timestamp", `'2026-01-02 03:04:05'`, mysql(`2026-01-02 03:04:05`), DefaultsEqual},
		{"mysql expression", `(UTC_TIMESTAMP())`, mysqlExpr(`utc_timestamp()`), DefaultsEqual},
		{"mysql string expression with an introducer", `('j')`, mysqlExpr(`_latin1\'j\'`), DefaultsEqual},
		{"mysql string that looks like a number stays a string", `'05'`, mysql(`5`), DefaultsDiffer},
		{"sqlite as written", `'active'`, s(`'active'`), DefaultsEqual},
		{"a boolean against the word t", `true`, s(`'t'`), DefaultsEqual},
		{"a boolean against the word false", `false`, s(`'false'`), DefaultsEqual},
		{"sqlite boolean as integer", `1`, s(`1`), DefaultsEqual},
		{"sqlite expression", `(datetime('now'))`, s(`(datetime('now'))`), DefaultsEqual},
		{"a default the database lacks", `'x'`, nil, DefaultsDiffer},
		{"a default the DDL lacks", ``, s(`'x'`), DefaultsDiffer},
		{"neither has one", ``, nil, DefaultsEqual},
		{"two different expressions", `(now())`, s(`clock_timestamp()`), DefaultsMayDiffer},
		{"a literal against an expression", `'x'`, s(`upper('x')`), DefaultsMayDiffer},
		{"an expression with a cast inside", `(now() AT TIME ZONE 'utc')`, s(`(now() AT TIME ZONE 'utc'::text)`), DefaultsEqual},
		{"parentheses that do not wrap the whole", `(1) + (2)`, s(`(1) + (2)`), DefaultsEqual},
		{"a quote inside does not end the literal", `'a''b'`, s(`'a''b'`), DefaultsEqual},
	}
	for _, c := range cases {
		if got := compareDefaults(c.ddl, c.cat); got != c.want {
			t.Errorf("%s: compareDefaults(%q, %v) = %d, want %d", c.name, c.ddl, c.cat, got, c.want)
		}
	}
}

// TestParseDefault_Kinds pins the classification the comparison rests on.
func TestParseDefault_Kinds(t *testing.T) {
	cases := map[string]parsedDefault{
		``:                       {},
		`NULL`:                   {},
		`(NULL)`:                 {},
		`'x'`:                    {kind: kindString, value: "x"},
		`'it''s'`:                {kind: kindString, value: "it's"},
		`E'a\\b'`:                {kind: kindString, value: `a\b`},
		`'a'::text`:              {kind: kindString, value: "a"},
		`'a'::character varying`: {kind: kindString, value: "a"},
		`42`:                     {kind: kindNumber, value: "42"},
		`-1.5e3`:                 {kind: kindNumber, value: "-1.5e3"},
		`TRUE`:                   {kind: kindBool, value: "1"},
		`false`:                  {kind: kindBool, value: "0"},
		`now()`:                  {kind: kindExpression, value: "now"},
		`'a' || 'b'`:             {kind: kindExpression, value: "'a'||'b'"},
		`'unterminated`:          {kind: kindExpression, value: "'unterminated"},
	}
	for in, want := range cases {
		if got := parseDefault(in); got != want {
			t.Errorf("parseDefault(%q) = %+v, want %+v", in, got, want)
		}
	}
	if HasDefault("") || HasDefault("NULL") || HasDefault("(NULL::text)") || !HasDefault("'x'") || !HasDefault("now()") {
		t.Error("HasDefault")
	}
	if mysqlCatalogueDefault(nil, "") != nil {
		t.Error("a NULL COLUMN_DEFAULT is no default")
	}
}

// TestCompareDefault_JSON pins that a JSON column's default is compared as
// JSON, the spacing Postgres normalises away included, that a text column is
// still compared exactly, and that CompareDefault reads the declared side from
// the column.
func TestCompareDefault_JSON(t *testing.T) {
	s := func(v string) *string { return &v }
	jsonb := func(def string) schema.Column { return schema.Column{Name: "doc", Raw: "jsonb", Default: def} }
	if got := CompareDefault(jsonb(`('{"a":1}')`), s(`'{"a": 1}'::jsonb`)); got != DefaultsEqual {
		t.Errorf("jsonb spacing: %d", got)
	}
	if got := CompareDefault(schema.Column{Type: schema.TypeJSON, Default: `('{"a":1}')`}, s(`_utf8mb4\'{"a": 1}\'`)); got != DefaultsEqual {
		t.Errorf("mysql json expression: %d", got)
	}
	if got := CompareDefault(jsonb(`('{"a":1}')`), s(`'{"a": 2}'::jsonb`)); got != DefaultsDiffer {
		t.Errorf("a different JSON value: %d", got)
	}
	if got := CompareDefault(jsonb(`'{"a":1}'`), nil); got != DefaultsDiffer {
		t.Errorf("a JSON default the database lacks: %d", got)
	}
	if got := CompareDefault(schema.Column{Type: schema.TypeText, Default: `'{"a":1}'`}, s(`'{"a": 1}'`)); got != DefaultsDiffer {
		t.Errorf("a text column is compared exactly: %d", got)
	}
	if got := CompareDefault(schema.Column{Type: schema.TypeBigInt, Default: `-5`}, s(`'-5'::integer`)); got != DefaultsEqual {
		t.Errorf("a column that is not JSON is compared as compareDefaults does: %d", got)
	}
	if !isJSONColumn(schema.Column{Raw: "JSONB"}) || isJSONColumn(schema.Column{Raw: "text"}) || !isJSONColumn(schema.Column{Type: schema.TypeJSON}) {
		t.Error("isJSONColumn")
	}
	if jsonEqual("{", "{}") {
		t.Error("invalid JSON compared equal")
	}
}
