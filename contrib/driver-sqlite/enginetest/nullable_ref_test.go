package enginetest

import (
	"context"
	"testing"

	"github.com/ubgo/sqlb"
	driversqlite "github.com/ubgo/sqlb/contrib/driver-sqlite"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/sqlite"
)

// TestDDL_SQLiteNullableReferenceHolds has SQLite enforce a foreign key that
// pairs a nullable column, an order's optional widget, with a non-null key
// through sqlb.Nullable: an order with no widget is accepted, one naming a
// widget that exists is accepted, one naming a widget that does not is
// refused, the join written with the same spelling finds the one order that
// has a widget, and deleting that widget sets the reference back to NULL.
func TestDDL_SQLiteNullableReferenceHolds(t *testing.T) {
	ctx := context.Background()
	db, err := driversqlite.Memory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var (
		widgets  = sqlb.Table{Name: "nref_widgets", Alias: "w"}
		widgetID = sqlb.Col[int64](widgets, "id")
		orders   = sqlb.Table{Name: "nref_orders", Alias: "o"}
		orderID  = sqlb.Col[int64](orders, "id")
		widget   = sqlb.Col[*int64](orders, "widget_id")
	)
	s, err := sqlite.CreateTable(widgets).Column(ddl.Column(widgetID)).Clause(sqlite.PrimaryKey(widgetID)).Build()
	run(t, db, s, err)
	s, err = sqlite.CreateTable(orders).Column(ddl.Column(orderID), ddl.Column(widget)).
		Clause(sqlite.PrimaryKey(orderID),
			sqlite.ForeignKey(sqlite.TableConstraint{Table: orders, Name: "nref_orders_widget_fk"}, sqlite.RefPair(widget, sqlb.Nullable(widgetID))).
				OnDelete(sqlite.RefSetNull)).Build()
	run(t, db, s, err)

	exec := func(q string) error { _, err := db.ExecContext(ctx, q); return err }
	if err := exec(`INSERT INTO nref_widgets (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO nref_orders (id, widget_id) VALUES (1, NULL)`); err != nil {
		t.Errorf("an order with no widget was refused; the reference is optional: %v", err)
	}
	if err := exec(`INSERT INTO nref_orders (id, widget_id) VALUES (2, 1)`); err != nil {
		t.Errorf("an order naming an existing widget was refused: %v", err)
	}
	if exec(`INSERT INTO nref_orders (id, widget_id) VALUES (3, 99)`) == nil {
		t.Error("an order naming a missing widget was accepted; is the foreign key there, and PRAGMA foreign_keys on?")
	}

	var id int64
	var ids []int64
	q, err := sqlb.NewSelect(sqlb.SQLiteDialect{}).Columns(sqlb.Bind(orderID, &id)).From(orders).
		Join(sqlb.Join{Type: sqlb.JoinInner, Table: widgets, On: []sqlb.Predicate{sqlb.EqExpr(widget, sqlb.Nullable(widgetID))}}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlb.Each(ctx, db, q, func() error { ids = append(ids, id); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != 2 {
		t.Errorf("the join found orders %v, want [2]", ids)
	}

	if err := exec(`DELETE FROM nref_widgets WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	var got *int64
	q, err = sqlb.NewSelect(sqlb.SQLiteDialect{}).Columns(sqlb.Bind(widget, &got)).From(orders).Where(sqlb.Eq(orderID, 2)).Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlb.One(ctx, db, q); err != nil || got != nil {
		t.Errorf("ON DELETE SET NULL left widget_id %v, %v", got, err)
	}
}
