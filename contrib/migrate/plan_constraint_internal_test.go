package migrate

import (
	"errors"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

// TestOrphansQuery_SkipsNullKeysAndReadsItsOwnTable pins the read of rows a
// foreign key refuses: a key with a NULL references nothing and is left out,
// the referenced table keeps its schema, and the two tables are aliased so a
// key referencing its own table compares a row with another row.
func TestOrphansQuery_SkipsNullKeysAndReadsItsOwnTable(t *testing.T) {
	d := pg.Dialect{}
	got := orphansQuery(d, `"orders"`, "", schema.ForeignKey{Name: "orders_widget_fk", Columns: []string{"shop_id", "widget_id"}, RefTable: "acme.widgets", RefColumns: []string{"shop_id", "id"}})
	want := `SELECT CAST("child"."shop_id" AS text), CAST("child"."widget_id" AS text) FROM "orders" AS "child" ` +
		`WHERE "child"."shop_id" IS NOT NULL AND "child"."widget_id" IS NOT NULL ` +
		`AND NOT EXISTS (SELECT 1 FROM "acme"."widgets" AS "parent" WHERE "parent"."shop_id" = "child"."shop_id" AND "parent"."id" = "child"."widget_id") LIMIT 1`
	if got != want {
		t.Errorf("composite key across schemas:\n got  %s\n want %s", got, want)
	}
	got = orphansQuery(d, `"widgets"`, "", schema.ForeignKey{Name: "widgets_parent_fk", Columns: []string{"parent_id"}, RefTable: "widgets", RefColumns: []string{"id"}})
	want = `SELECT CAST("child"."parent_id" AS text) FROM "widgets" AS "child" WHERE "child"."parent_id" IS NOT NULL ` +
		`AND NOT EXISTS (SELECT 1 FROM "widgets" AS "parent" WHERE "parent"."id" = "child"."parent_id") LIMIT 1`
	if got != want {
		t.Errorf("a key on its own table:\n got  %s\n want %s", got, want)
	}
}

// TestViolationsQuery_NamesTheRowWithoutItsData pins the read of rows a check
// refuses: NOT of the predicate, which leaves out a row the check passes by
// NULL, naming the row by its primary key, or by its ctid without one.
func TestViolationsQuery_NamesTheRowWithoutItsData(t *testing.T) {
	d := pg.Dialect{}
	check := schema.Check{Name: "widgets_qty_positive", Expr: `"qty" > 0`}
	if got, want := violationsQuery(d, `"widgets"`, []string{"shop_id", "id"}, check),
		`SELECT CAST(ROW("shop_id", "id") AS text) FROM "widgets" WHERE NOT ("qty" > 0) LIMIT 1`; got != want {
		t.Errorf("with a key:\n got  %s\n want %s", got, want)
	}
	if got, want := violationsQuery(d, `"widgets"`, nil, check),
		`SELECT CAST(ctid AS text) FROM "widgets" WHERE NOT ("qty" > 0) LIMIT 1`; got != want {
		t.Errorf("without a key:\n got  %s\n want %s", got, want)
	}
}

// TestFindPostgresConstraint_ReadsEveryWayToDeclareOne finds a foreign key
// and a check among pg's clauses and a check declared through ddl, says
// whether each is enforced, and refuses a name the table does not declare and
// a table that is not pg's builder.
func TestFindPostgresConstraint_ReadsEveryWayToDeclareOne(t *testing.T) {
	w := sqlb.Table{Name: "widgets"}
	id, qty, sku, parent := sqlb.Col[int64](w, "id"), sqlb.Col[int64](w, "qty"), sqlb.Col[string](w, "sku"), sqlb.Col[int64](w, "parent_id")
	ct := pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(qty), ddl.Column(sku), ddl.Column(parent)).
		Clause(pg.PrimaryKey(id),
			pg.ForeignKey(ddl.TableConstraint{Table: w, Name: "widgets_parent_fk"}, pg.RefPair(parent, id)).NotEnforced(),
			pg.Check(ddl.TableConstraint{Table: w, Name: "widgets_qty_positive"}, sqlb.Greater(qty, 0))).
		Constraint(ddl.OneOf(ddl.TableConstraint{Table: w, Name: "widgets_sku_known"}, sku, "A-1"))
	for name, enforced := range map[string]bool{"widgets_parent_fk": false, "widgets_qty_positive": true, "widgets_sku_known": true} {
		pc, err := findPostgresConstraint(ct, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if pc.enforced != enforced || pc.table != w {
			t.Errorf("%s: enforced %t on %v, want %t on %v", name, pc.enforced, pc.table, enforced, w)
		}
		if _, err := pg.AlterTable(w).Clause(pg.AddConstraint(pc.clause)).Build(); err != nil {
			t.Errorf("%s does not build: %v", name, err)
		}
	}
	if _, err := findPostgresConstraint(ct, "widgets_absent"); !errors.Is(err, errNoConstraintBuilder) {
		t.Errorf("an undeclared name: %v, want errNoConstraintBuilder", err)
	}
	script, err := ct.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := findPostgresConstraint(definedTable{script: script}, "widgets_qty_positive"); !errors.Is(err, errNotAlterable) {
		t.Errorf("not pg's builder: %v, want errNotAlterable", err)
	}
}
