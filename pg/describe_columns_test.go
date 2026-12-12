package pg_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

var (
	dcItems   = sqlb.Table{Name: "items", Schema: "shop", Alias: "i"}
	dcID      = sqlb.Col[int64](dcItems, "id")
	dcSeq     = sqlb.Col[int32](dcItems, "seq")
	dcPrice   = sqlb.Col[int64](dcItems, "price")
	dcDouble  = sqlb.Col[int64](dcItems, "double_price")
	dcTriple  = sqlb.Col[int64](dcItems, "triple_price")
	dcName    = sqlb.Col[string](dcItems, "name")
	dcCode    = sqlb.Col[string](dcItems, "code")
	dcPriceOK = pg.TableConstraint{Table: dcItems, Name: "items_price_ok"}
	dcNameOK  = pg.TableConstraint{Table: dcItems, Name: "items_name_ok"}
)

// TestDescribe_PostgresColumnClausesAndChecks pins what every Postgres clause
// that changes a column or adds a check contributes to the description of a
// CREATE TABLE, each expression exactly as Build writes it: an identity of
// each kind, NOT NULL even when its definition is nullable, because Postgres
// makes every identity NOT NULL; a stored and a virtual generated column,
// nullable because the statement writes no NOT NULL on one; a collation by
// name and one qualified by its schema; and two checks, one NO INHERIT and
// NOT ENFORCED, which the description does not record. An expression index
// the table carries is named in EngineIndexes.
func TestDescribe_PostgresColumnClausesAndChecks(t *testing.T) {
	stmt := pg.CreateTable(dcItems).Column(
		ddl.Column(dcID), ddl.Column(dcSeq).Nullable(), ddl.Column(dcPrice), ddl.Column(dcDouble), ddl.Column(dcTriple),
		ddl.Column(dcName), ddl.Column(dcCode),
	).Clause(
		pg.Identity(dcID, pg.Always), pg.Identity(dcSeq, pg.ByDefault), pg.PrimaryKey(dcID),
		pg.GeneratedStored(dcDouble, sqlb.Mul(dcPrice, sqlb.Literal[int64]("2"))),
		pg.GeneratedVirtual(dcTriple, sqlb.Mul(dcPrice, sqlb.Literal[int64]("3"))),
		pg.ColumnCollate(dcName, "C"), pg.ColumnCollation(dcCode, pg.Collation{Schema: "shop", Name: "ci"}),
		pg.Check(dcPriceOK, sqlb.Greater(dcPrice, int64(0))),
		pg.Check(dcNameOK, sqlb.NotEq(dcName, `a\b`)).NoInherit().NotEnforced(),
	).Index(pg.CreateIndex(pg.Index{Name: "items_name_lower"}, dcItems).On(pg.IndexExpr(sqlb.Lower(dcName))))
	got, err := stmt.Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Column{
		{Name: "id", Type: schema.TypeBigInt, Identity: schema.IdentityAlways},
		{Name: "seq", Type: schema.TypeInt, Identity: schema.IdentityByDefault},
		{Name: "price", Type: schema.TypeBigInt},
		{Name: "double_price", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: `("price" * 2)`, Stored: true}},
		{Name: "triple_price", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: `("price" * 3)`}},
		{Name: "name", Type: schema.TypeText, Collation: "C"},
		{Name: "code", Type: schema.TypeText, Collation: "shop.ci", CollationSchema: "shop"},
	}
	if !reflect.DeepEqual(got.Columns, want) {
		t.Errorf("columns\ngot  %+v\nwant %+v", got.Columns, want)
	}
	checks := []schema.Check{{Name: "items_price_ok", Expr: `"price" > 0`}, {Name: "items_name_ok", Expr: `"name" <> E'a\\b'`}}
	if !reflect.DeepEqual(got.Checks, checks) {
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
	for _, text := range []string{`(("price" * 2)) STORED`, `(("price" * 3)) VIRTUAL`, `CHECK ("price" > 0)`, `CHECK ("name" <> E'a\\b')`} {
		if !strings.Contains(s[0].SQL, text) {
			t.Errorf("Build did not write %s, so the description is not its text:\n%s", text, s[0].SQL)
		}
	}
}
