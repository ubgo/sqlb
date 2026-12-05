package sqlite_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

var (
	dcItems  = sqlb.Table{Name: "items", Alias: "i"}
	dcID     = sqlb.Col[int64](dcItems, "id")
	dcPrice  = sqlb.Col[int64](dcItems, "price")
	dcDouble = sqlb.Col[int64](dcItems, "double_price")
	dcTriple = sqlb.Col[int64](dcItems, "triple_price")
	dcName   = sqlb.Col[string](dcItems, "name")
)

// TestDescribe_SQLiteColumnClausesAndChecks pins what every SQLite clause that
// changes a column, and a check, contributes to the description of a CREATE
// TABLE, each expression exactly as Build writes it: a stored and a virtual
// generated column, nullable because the statement writes no NOT NULL on one;
// a collation by the name SQLite gives it; the AUTOINCREMENT key, which is the
// primary key and no identity, because SQLite has none; and a ddl.Check. An
// expression index the table carries is named in EngineIndexes.
func TestDescribe_SQLiteColumnClausesAndChecks(t *testing.T) {
	stmt := sqlite.CreateTable(dcItems).Column(
		ddl.Column(dcID), ddl.Column(dcPrice), ddl.Column(dcDouble), ddl.Column(dcTriple), ddl.Column(dcName),
	).Constraint(
		ddl.Check(ddl.TableConstraint{Table: dcItems, Name: "items_price_ok"}, sqlb.Greater(dcPrice, int64(0))),
	).Clause(
		sqlite.AutoincrementKey(dcID),
		sqlite.GeneratedStored(dcDouble, sqlb.Mul(dcPrice, sqlb.Literal[int64]("2"))),
		sqlite.GeneratedVirtual(dcTriple, sqlb.Mul(dcPrice, sqlb.Literal[int64]("3"))),
		sqlite.ColumnCollate(dcName, sqlite.NoCase),
	).Index(sqlite.CreateIndex(sqlite.Index{Name: "items_name_lower"}, dcItems).On(sqlite.IndexExpr(sqlb.Lower(dcName))))
	got, err := stmt.Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Column{
		{Name: "id", Type: schema.TypeBigInt},
		{Name: "price", Type: schema.TypeBigInt},
		{Name: "double_price", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: `("price" * 2)`, Stored: true}},
		{Name: "triple_price", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: `("price" * 3)`}},
		{Name: "name", Type: schema.TypeText, Collation: "NOCASE"},
	}
	if !reflect.DeepEqual(got.Columns, want) {
		t.Errorf("columns\ngot  %+v\nwant %+v", got.Columns, want)
	}
	if !reflect.DeepEqual(got.PrimaryKey, []string{"id"}) {
		t.Errorf("primary key %v", got.PrimaryKey)
	}
	if !reflect.DeepEqual(got.Checks, []schema.Check{{Name: "items_price_ok", Expr: `"price" > 0`}}) {
		t.Errorf("checks %+v", got.Checks)
	}
	if !reflect.DeepEqual(got.EngineIndexes, []schema.EngineIndexRef{{Name: "items_name_lower"}}) || len(got.Indexes) != 0 {
		t.Errorf("indexes %+v, engine indexes %+v", got.Indexes, got.EngineIndexes)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("the description is invalid: %v", err)
	}
	s, err := stmt.Build()
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{`(("price" * 2)) STORED`, `(("price" * 3)) VIRTUAL`, `CHECK ("price" > 0)`, `COLLATE NOCASE`} {
		if !strings.Contains(s[0].SQL, text) {
			t.Errorf("Build did not write %s, so the description is not its text:\n%s", text, s[0].SQL)
		}
	}
}
