package enginetest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// The optional reference: an order may name a widget, and its widget_id is a
// nullable Col[*int64] referencing the widgets' Col[int64] key.
var (
	nrWidgets  = sqlb.Table{Name: "nref_widgets", Alias: "w"}
	nrWidgetID = sqlb.Col[int64](nrWidgets, "id")
	nrOrders   = sqlb.Table{Name: "nref_orders", Alias: "o"}
	nrOrderID  = sqlb.Col[int64](nrOrders, "id")
	nrWidget   = sqlb.Col[*int64](nrOrders, "widget_id")
)

// TestDDL_PostgresNullableReferenceHolds has Postgres enforce a foreign key
// that pairs a nullable column with a non-null key through sqlb.Nullable: an
// order with no widget is accepted, one naming a widget that exists is
// accepted, one naming a widget that does not is refused, the join written
// with the same spelling finds the one order that has a widget, and deleting
// that widget sets the reference back to NULL.
func TestDDL_PostgresNullableReferenceHolds(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		ctx := context.Background()
		runB(t, tx, pg.CreateTable(nrWidgets).Column(ddl.Column(nrWidgetID)).Clause(pg.PrimaryKey(nrWidgetID)))
		runB(t, tx, pg.CreateTable(nrOrders).Column(ddl.Column(nrOrderID), ddl.Column(nrWidget)).
			Clause(pg.PrimaryKey(nrOrderID),
				pg.ForeignKey(pg.TableConstraint{Table: nrOrders, Name: "nref_orders_widget_fk"}, pg.RefPair(nrWidget, sqlb.Nullable(nrWidgetID))).
					OnDelete(pg.RefSetNull)))

		if _, err := tx.ExecContext(ctx, `INSERT INTO nref_widgets (id) VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		if failsAt(t, tx, `INSERT INTO nref_orders (id, widget_id) VALUES (1, NULL)`) {
			t.Error("an order with no widget was refused; the reference is optional")
		}
		if failsAt(t, tx, `INSERT INTO nref_orders (id, widget_id) VALUES (2, 1)`) {
			t.Error("an order naming an existing widget was refused")
		}
		if !failsAt(t, tx, `INSERT INTO nref_orders (id, widget_id) VALUES (3, 99)`) {
			t.Error("an order naming a missing widget was accepted; the foreign key is not there")
		}

		var id int64
		var ids []int64
		q, err := pg.Select().Columns(sqlb.Bind(nrOrderID, &id)).From(nrOrders).
			Join(sqlb.Join{Type: sqlb.JoinInner, Table: nrWidgets, On: []sqlb.Predicate{sqlb.EqExpr(nrWidget, sqlb.Nullable(nrWidgetID))}}).
			Build()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlb.Each(ctx, tx, q, func() error { ids = append(ids, id); return nil }); err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != 2 {
			t.Errorf("the join found orders %v, want [2]", ids)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM nref_widgets WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		var widget *int64
		q, err = pg.Select().Columns(sqlb.Bind(nrWidget, &widget)).From(nrOrders).Where(sqlb.Eq(nrOrderID, 2)).Build()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlb.One(ctx, tx, q); err != nil || widget != nil {
			t.Errorf("ON DELETE SET NULL left widget_id %v, %v", widget, err)
		}
	})
}
