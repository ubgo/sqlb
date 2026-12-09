package catalog_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestCompareEnumLabels_PlacesEachNewLabelAndReportsWhatAddingCannotFix pins
// the comparison migrate and vet share: each label to add goes after the
// declared label before it, or before the first label the type has when it
// is the first, so adding them in order gives the declared order; a label
// the type has and the declaration lacks, removing the last one included,
// and a different order are reported, never planned around.
func TestCompareEnumLabels_PlacesEachNewLabelAndReportsWhatAddingCannotFix(t *testing.T) {
	l := func(s ...string) []string { return s }
	after := func(label, prev string) catalog.EnumLabel { return catalog.EnumLabel{Label: label, After: prev} }
	for _, c := range []struct {
		name           string
		declared, live []string
		want           catalog.EnumComparison
	}{
		{"same", l("a", "b"), l("a", "b"), catalog.EnumComparison{}},
		{"one at the end", l("a", "b", "c"), l("a", "b"), catalog.EnumComparison{Added: []catalog.EnumLabel{after("c", "b")}}},
		{"one in the middle", l("a", "b", "c"), l("a", "c"), catalog.EnumComparison{Added: []catalog.EnumLabel{after("b", "a")}}},
		{"one first", l("z", "a", "b"), l("a", "b"), catalog.EnumComparison{Added: []catalog.EnumLabel{{Label: "z", Before: "a"}}}},
		{"two first, the second after the first", l("y", "z", "a"), l("a"), catalog.EnumComparison{Added: []catalog.EnumLabel{{Label: "y", Before: "a"}, after("z", "y")}}},
		{"a type with no labels", l("a", "b"), nil, catalog.EnumComparison{Added: []catalog.EnumLabel{{Label: "a"}, after("b", "a")}}},
		{"the last label removed", l("a", "b"), l("a", "b", "c"), catalog.EnumComparison{Undeclared: l("c")}},
		{"a label renamed is one undeclared and one added", l("a", "B"), l("a", "b"), catalog.EnumComparison{Added: []catalog.EnumLabel{after("B", "a")}, Undeclared: l("b")}},
		{"two swapped", l("a", "c", "b"), l("a", "b", "c"), catalog.EnumComparison{Reordered: true}},
		{"labels compare as written", l("a ", "A"), l("a ", "A"), catalog.EnumComparison{}},
	} {
		if got := catalog.CompareEnumLabels(c.declared, c.live); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: CompareEnumLabels = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestCompareType_PostgresNamedTypeIsAnIdentifier pins that a type outside
// the built-in table, an enum say, is compared as Postgres reads its name:
// the "status" a pg.Enum column declares is the status format_type prints,
// a declared schema must be the type's own, and an unqualified declaration
// matches only a type the search path finds, which format_type prints bare.
func TestCompareType_PostgresNamedTypeIsAnIdentifier(t *testing.T) {
	pg := render.DialectPostgres
	for _, c := range []struct {
		name     string
		declared string
		live     catalog.Column
		want     catalog.TypeVerdict
	}{
		{"quoted declared, bare printed", `"status"`, catalog.Column{Type: "user-defined", ColumnType: "status", TypeSchema: "public"}, catalog.TypeSame},
		{"declared schema is the type's", `"auth"."status"`, catalog.Column{ColumnType: "auth.status", TypeSchema: "auth"}, catalog.TypeSame},
		{"declared schema of a visible type", `"public"."status"`, catalog.Column{ColumnType: "status", TypeSchema: "public"}, catalog.TypeSame},
		{"declared schema is another", `"auth"."status"`, catalog.Column{ColumnType: "status", TypeSchema: "public"}, catalog.TypeDiffers},
		{"unqualified, the type off the search path", `"status"`, catalog.Column{ColumnType: "auth.status", TypeSchema: "auth"}, catalog.TypeDiffers},
		{"another name", `"state"`, catalog.Column{ColumnType: "status", TypeSchema: "public"}, catalog.TypeDiffers},
		{"case kept when quoted", `"Status"`, catalog.Column{ColumnType: `"Status"`, TypeSchema: "public"}, catalog.TypeSame},
		{"case folded when bare", `Status`, catalog.Column{ColumnType: `status`, TypeSchema: "public"}, catalog.TypeSame},
		{"quoted upper is not the folded name", `"Status"`, catalog.Column{ColumnType: `status`, TypeSchema: "public"}, catalog.TypeDiffers},
		{"an array of it", `"status"[]`, catalog.Column{ColumnType: "status[]", TypeSchema: "public"}, catalog.TypeSame},
		{"an array is not the type", `"status"`, catalog.Column{ColumnType: "status[]", TypeSchema: "public"}, catalog.TypeDiffers},
		{"an extension type's modifier", `vector(3)`, catalog.Column{ColumnType: "vector(3)", TypeSchema: "public"}, catalog.TypeSame},
		{"an extension type's modifier differs", `vector(3)`, catalog.Column{ColumnType: "vector(4)", TypeSchema: "public"}, catalog.TypeDiffers},
		{"a doubled quote", `"a""b"`, catalog.Column{ColumnType: `"a""b"`, TypeSchema: "public"}, catalog.TypeSame},
		{"without TypeSchema only the text is compared", `"status"`, catalog.Column{ColumnType: "status"}, catalog.TypeDiffers},
	} {
		if got := catalog.CompareType(pg, schema.Column{Raw: c.declared}, c.live); got != c.want {
			t.Errorf("%s: CompareType(%s, %+v) = %v, want %v", c.name, c.declared, c.live, got, c.want)
		}
	}
}

// TestEnums_ReadsTheNamedTypesOnly pins what Enums returns for each name: an
// enum's schema and labels in their order, a type of another kind named by
// its kind, a name the database lacks left out; that it asks for each name as
// the quoted spelling a CREATE TABLE writes; and that it fails on every
// database error and on any engine but Postgres.
func TestEnums_ReadsTheNamedTypesOnly(t *testing.T) {
	ctx := context.Background()
	cols := []string{"s", "k", "l"}
	status := fakeQuery{match: "to_regtype", args: []any{`"status"`}, cols: cols, rows: [][]driver.Value{
		{"public", "e", "new"}, {"public", "e", "paid"},
	}}
	empty := fakeQuery{match: "to_regtype", args: []any{`"auth"."empty"`}, cols: cols, rows: [][]driver.Value{{"auth", "e", nil}}}
	domain := fakeQuery{match: "to_regtype", args: []any{`"money"`}, cols: cols, rows: [][]driver.Value{{"public", "d", nil}}}
	missing := fakeQuery{match: "to_regtype", args: []any{`"gone"`}, cols: cols}
	db := (&faultDB{queries: []fakeQuery{status, empty, domain, missing}}).open()
	got, err := catalog.Enums(ctx, db, postgres.Dialect{}, []string{"status", "auth.empty", "money", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]catalog.Enum{
		"status":     {Schema: "public", Kind: catalog.KindEnum, Labels: []string{"new", "paid"}},
		"auth.empty": {Schema: "auth", Kind: catalog.KindEnum},
		"money":      {Schema: "public", Kind: "domain"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Enums = %+v, want %+v", got, want)
	}
	if got, err := catalog.Enums(ctx, db, postgres.Dialect{}, nil); err != nil || len(got) != 0 {
		t.Fatalf("no names: %v, %v; want nothing read", got, err)
	}
	with := func(q fakeQuery, change func(*fakeQuery)) fakeQuery { change(&q); return q }
	for name, q := range map[string]fakeQuery{
		"refused":         with(status, func(q *fakeQuery) { q.err = errBoom }),
		"a row fails":     with(status, func(q *fakeQuery) { q.failAt, q.rowErr = 1, errBoom }),
		"close fails":     with(status, func(q *fakeQuery) { q.closeErr = errBoom }),
		"does not scan":   with(status, func(q *fakeQuery) { q.cols, q.rows = []string{"x"}, [][]driver.Value{{"x"}} }),
		"an unknown kind": with(status, func(q *fakeQuery) { q.rows = [][]driver.Value{{"public", "z", nil}} }),
	} {
		_, err := catalog.Enums(ctx, (&faultDB{queries: []fakeQuery{q}}).open(), postgres.Dialect{}, []string{"status"})
		if err == nil || errors.Is(err, errUnexpected) {
			t.Errorf("%s: %v, want the failure", name, err)
		}
	}
	for _, d := range []render.Dialect{sqlite.Dialect{}, mysql.Dialect{}} {
		if _, err := catalog.Enums(ctx, db, d, []string{"status"}); !errors.Is(err, render.ErrUnsupportedDialect) {
			t.Errorf("%s: %v, want ErrUnsupportedDialect", render.DialectName(d), err)
		}
	}
}
