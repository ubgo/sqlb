package sqlite_test

import (
	"reflect"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

// TestRefPair_NullableColumnReferencesANonNullKey pins the optional
// reference: a Col[*int64] paired with the Col[int64] key it references
// through sqlb.Nullable renders the plain foreign key, keeps the column
// nullable, and describes the reference as any other, in RefPair and in the
// inline References. The mismatched base type is a line in
// examples/typecheck/bad.go that must not compile.
func TestRefPair_NullableColumnReferencesANonNullKey(t *testing.T) {
	var (
		widgets  = sqlb.Table{Name: "widgets", Alias: "w"}
		widgetID = sqlb.Col[int64](widgets, "id")
		orders   = sqlb.Table{Name: "orders", Alias: "o"}
		orderID  = sqlb.Col[int64](orders, "id")
		widget   = sqlb.Col[*int64](orders, "widget_id")
		fk       = sqlite.TableConstraint{Table: orders, Name: "orders_widget_fk"}
	)
	stmt := sqlite.CreateTable(orders).Column(ddl.Column(orderID), ddl.Column(widget)).
		Clause(sqlite.PrimaryKey(orderID), sqlite.ForeignKey(fk, sqlite.RefPair(widget, sqlb.Nullable(widgetID))).OnDelete(sqlite.RefSetNull))
	s, err := stmt.Build()
	if err != nil {
		t.Fatal(err)
	}
	want := `CREATE TABLE "orders" ("id" INTEGER NOT NULL, "widget_id" INTEGER, PRIMARY KEY ("id"), ` +
		`CONSTRAINT "orders_widget_fk" FOREIGN KEY ("widget_id") REFERENCES "widgets" ("id") ON DELETE SET NULL)`
	if len(s) != 1 || s[0].SQL != want {
		t.Fatalf("got  %v\nwant %s", s.SQL(), want)
	}
	got, err := stmt.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if c := got.Columns[1]; c.Name != "widget_id" || !c.Nullable {
		t.Fatalf("the referencing column is not described nullable: %+v", c)
	}
	wantFK := []schema.ForeignKey{{Name: "orders_widget_fk", Columns: []string{"widget_id"}, RefTable: "widgets", RefColumns: []string{"id"}, OnDelete: schema.SetNull}}
	if !reflect.DeepEqual(got.ForeignKeys, wantFK) {
		t.Fatalf("got  %+v\nwant %+v", got.ForeignKeys, wantFK)
	}
	parent, err := sqlite.CreateTable(widgets).Column(ddl.Column(widgetID)).Clause(sqlite.PrimaryKey(widgetID)).Describe()
	if err != nil {
		t.Fatal(err)
	}
	set, err := schema.New("app", got, parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("the described set is invalid: %v", err)
	}

	inline, err := sqlite.CreateTable(orders).Column(ddl.Column(orderID), ddl.Column(widget)).
		Clause(sqlite.PrimaryKey(orderID), sqlite.References(widget, sqlb.Nullable(widgetID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	wantInline := `CREATE TABLE "orders" ("id" INTEGER NOT NULL, "widget_id" INTEGER, PRIMARY KEY ("id"), FOREIGN KEY ("widget_id") REFERENCES "widgets" ("id"))`
	if inline[0].SQL != wantInline {
		t.Fatalf("got  %s\nwant %s", inline[0].SQL, wantInline)
	}
}
