package enginetest

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// The drops, which phase 1 makes on Postgres alone: an object an owner
// retired (Contribution.Retired) and the database still has is reported and
// left in place, and under Config.AllowDrop dropped at the end of the run,
// never with CASCADE, and refused while anything it does not drop depends on
// it, the dependent named. Every case runs on tables holding rows, reads the
// result back with SQL of its own pinned by name, checks the rows that stay
// are intact and requires an empty plan afterwards.

// allowDrop is cfg with Config.AllowDrop.
func allowDrop(cfg migrate.Config) migrate.Config {
	cfg.AllowDrop = true
	return cfg
}

// retire is c with the retirements rs.
func retire(c migrate.Contribution, rs ...migrate.Retirement) migrate.Contribution {
	c.Retired = append(c.Retired, rs...)
	return c
}

// findingsAbout is the messages of res's findings about object.
func findingsAbout(res migrate.Result, object string) []string {
	var out []string
	for _, f := range res.Findings {
		if f.Object == object {
			out = append(out, f.Message)
		}
	}
	return out
}

// TestChangeDropIndex_Postgres is the case drops were built for: a database
// still at an older release keeps a unique index a later definition no
// longer declares, which refuses writes the new release makes. Retired
// without AllowDrop it is reported and stays, still refusing; with AllowDrop
// it is dropped by a plain DROP INDEX in its change, recorded as breaking, and
// the write goes through. An index retired Concurrently is dropped by DROP
// INDEX CONCURRENTLY, refused in the plan without Config.Direct and run alone
// on it.
func TestChangeDropIndex_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "dx")
	cfg := autoConfig(e, "dx")
	ctx := t.Context()
	nameKey := index("dx", "name_key").Unique().OnColumns(nameCol("dx"))
	byColor := index("dx", "by_color").OnColumns(colorCol("dx"))
	if _, err := migrate.Auto(ctx, db, allowDrop(cfg), indexed("dx", 1, nameKey, byColor)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO dx_widgets (id, name, color) VALUES (1, 'bolt', 'red'), (2, 'nut', 'red'), (3, 'gear', NULL)")
	w := widgetsT("dx")
	gen2 := retire(indexed("dx", 2, byColor), migrate.RetireIndex(w, "dx_name_key"))
	write := "INSERT INTO dx_widgets (id, name, color) VALUES (4, 'bolt', 'blue')"
	if _, err := db.Exec(write); err == nil {
		t.Fatal("the retired unique index let a second bolt in before it was dropped")
	}

	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil {
		t.Fatal(err)
	}
	if got := findingsAbout(res, `table "dx_widgets" index "dx_name_key"`); !slices.Equal(got, []string{"retired; left in place, since Config.AllowDrop is not set"}) {
		t.Errorf("without AllowDrop: findings %q", got)
	}
	if got := indexDef(t, db, "dx_name_key"); got != "valid CREATE UNIQUE INDEX dx_name_key ON dx_widgets USING btree (name)" {
		t.Errorf("without AllowDrop the index is %q", got)
	}

	if got := planText(t, db, allowDrop(cfg), gen2); !strings.Contains(got, `table "dx_widgets" index "dx_name_key": drop index, retired`) || !strings.Contains(got, `DROP INDEX "dx_name_key"`) {
		t.Errorf("the plan under AllowDrop:\n%s", got)
	}
	res, err = migrate.Auto(ctx, db, allowDrop(cfg), gen2)
	if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`drop index table "dx_widgets" index "dx_name_key"`}) {
		t.Fatalf("under AllowDrop: applied %v, %v", got, err)
	}
	if len(res.Findings) != 0 {
		t.Errorf("under AllowDrop: findings %v", res.Findings)
	}
	if got := indexDef(t, db, "dx_name_key"); got != "absent" {
		t.Errorf("the dropped index is %q", got)
	}
	mustExec(t, db, write)
	rows := ledgerRows(t, e, db, "dx")
	if last := rows[len(rows)-1]; !strings.Contains(last, "breaking") || !strings.Contains(last, `drop index, retired`) {
		t.Errorf("the drop's ledger row: %s", last)
	}
	emptyPlan(t, db, allowDrop(cfg), gen2)
	emptyPlan(t, db, cfg, gen2)

	t.Run("concurrently", func(t *testing.T) {
		gen3 := retire(indexed("dx", 3), migrate.RetireIndex(w, "dx_name_key"), migrate.RetireIndex(w, "dx_by_color").Concurrently())
		_, err := migrate.Auto(ctx, db, allowDrop(cfg), gen3)
		if !errors.Is(err, migrate.ErrRefused) || !errors.Is(err, migrate.ErrPoolerNeedsDirect) {
			t.Fatalf("a concurrent drop without Config.Direct: %v; want it refused in the plan", err)
		}
		if got := indexDef(t, db, "dx_by_color"); got != "valid CREATE INDEX dx_by_color ON dx_widgets USING btree (color)" {
			t.Errorf("the refused drop left %q", got)
		}
		direct := allowDrop(cfg)
		direct.Direct = db
		if got := planText(t, db, direct, gen3); !strings.Contains(got, `DROP INDEX CONCURRENTLY "dx_by_color"`) {
			t.Errorf("the plan on Direct:\n%s", got)
		}
		res, err := migrate.Auto(ctx, db, direct, gen3)
		if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`drop index table "dx_widgets" index "dx_by_color"`}) {
			t.Fatalf("a concurrent drop on Direct: applied %v, %v", got, err)
		}
		if got := indexDef(t, db, "dx_by_color"); got != "absent" {
			t.Errorf("the dropped index is %q", got)
		}
		indexedIntact(t, db, "dx", "bolt red, nut red, gear -, bolt blue")
		emptyPlan(t, db, direct, gen3)
	})
}

// columns is prefix_widgets's columns in order, read from
// information_schema with SQL of the test's own.
func columns(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	rows, err := db.Query("SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 ORDER BY ordinal_position", table)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		got = append(got, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	return strings.Join(got, " ")
}

// TestChangeDropColumn_Postgres retires a column holding values. A view
// using it refuses the drop, naming the view, as does an index on it no
// definition retired, and nothing is dropped, not even the unrelated index
// retired beside it. Once the view is gone and the index retired with
// it, the index and then the column are dropped, the plan saying the table's
// estimated rows, and the other columns' values are intact.
func TestChangeDropColumn_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "dc")
	cfg := allowDrop(autoConfig(e, "dc"))
	ctx := t.Context()
	legacy := ddl.Column(sqlb.Col[*string](widgetsT("dc"), "legacy"))
	if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "dc", 1, legacy)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO dc_widgets (id, name, legacy) VALUES (1, 'bolt', 'old-1'), (2, 'nut', NULL)")
	mustExec(t, db, "CREATE INDEX dc_widgets_by_legacy ON dc_widgets (legacy)")
	mustExec(t, db, "CREATE INDEX dc_widgets_old ON dc_widgets (name, id)")
	mustExec(t, db, "CREATE VIEW dc_legacy_report AS SELECT id, legacy FROM dc_widgets")
	t.Cleanup(func() { _, _ = db.Exec("DROP VIEW IF EXISTS dc_legacy_report") })
	mustExec(t, db, "ANALYZE dc_widgets")
	w := widgetsT("dc")
	gen2 := retire(widgetsAt(e, "dc", 2), migrate.RetireColumn(w, "legacy"), migrate.RetireIndex(w, "dc_widgets_old"))

	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if !errors.Is(err, migrate.ErrRefused) {
		t.Fatalf("a column a view and an index use: %v, want ErrRefused", err)
	}
	for _, want := range []string{`table "dc_widgets" column "legacy": drop column:`, `index "dc_widgets_by_legacy" on `, "dc_legacy_report", "never cascades", "nothing dropped"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q:\n%v", want, err)
		}
	}
	if len(res.Applied) != 0 {
		t.Errorf("a refused drop phase applied %v", appliedKinds(res))
	}
	if got := columns(t, db, "dc_widgets"); got != "id name legacy" {
		t.Errorf("after the refusal the columns are %q", got)
	}
	if got := indexDef(t, db, "dc_widgets_old"); got == "absent" {
		t.Error("a refused drop phase dropped the retired index beside it")
	}

	mustExec(t, db, "DROP VIEW dc_legacy_report")
	gen2 = retire(gen2, migrate.RetireIndex(w, "dc_widgets_by_legacy"))
	if got := planText(t, db, cfg, gen2); !strings.Contains(got, "drop column, retired; the table holds about 2 rows, estimated") {
		t.Errorf("the plan does not give the estimated rows:\n%s", got)
	}
	res, err = migrate.Auto(ctx, db, cfg, gen2)
	want := []string{
		`drop index table "dc_widgets" index "dc_widgets_by_legacy"`,
		`drop index table "dc_widgets" index "dc_widgets_old"`,
		`drop column table "dc_widgets" column "legacy"`,
	}
	if got := appliedKinds(res); err != nil || !slices.Equal(got, want) {
		t.Fatalf("applied %v, %v; want %v", got, err, want)
	}
	if got := columns(t, db, "dc_widgets"); got != "id name" {
		t.Errorf("the columns are %q", got)
	}
	widgetsIntact(t, e, db, "dc")
	emptyPlan(t, db, cfg, gen2)
}

// TestChangeDropConstraint_Postgres retires a foreign key and a check on
// tables holding rows; both are dropped by ALTER TABLE ... DROP CONSTRAINT,
// after which rows they refused go in.
func TestChangeDropConstraint_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "dk")
	cfg := allowDrop(autoConfig(e, "dk"))
	ctx := t.Context()
	positive := qtyCheck("dk", "positive", func(q sqlb.Expr[*int64]) sqlb.Predicate { return sqlb.Greater(q, ptr(int64(0))) })
	if _, err := migrate.Auto(ctx, db, cfg, shop("dk", 1, true, []ddl.TableClause[pg.Dialect]{positive})); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO dk_widgets (id, name, qty, sku) VALUES (1, 'bolt', 5, 'A-1'), (2, 'nut', 7, 'B-2')")
	mustExec(t, db, "INSERT INTO dk_orders (id, widget_id) VALUES (10, 1), (11, NULL)")
	gen2 := retire(shop("dk", 2, false, nil),
		migrate.RetireConstraint(ddl.TableConstraint{Table: ordersT("dk"), Name: "dk_orders_widget_fk"}),
		migrate.RetireConstraint(ddl.TableConstraint{Table: widgetsT("dk"), Name: "dk_widgets_qty_positive"}))
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	want := []string{
		`drop constraint table "dk_orders" constraint "dk_orders_widget_fk"`,
		`drop constraint table "dk_widgets" constraint "dk_widgets_qty_positive"`,
	}
	if got := appliedKinds(res); err != nil || !slices.Equal(got, want) {
		t.Fatalf("applied %v, %v; want %v", got, err, want)
	}
	for _, name := range []string{"dk_orders_widget_fk", "dk_widgets_qty_positive"} {
		if got := constraintDef(t, db, name); got != "absent" {
			t.Errorf("%s is %s", name, got)
		}
	}
	mustExec(t, db, "INSERT INTO dk_widgets (id, name, qty) VALUES (3, 'gear', -1)")
	mustExec(t, db, "INSERT INTO dk_orders (id, widget_id) VALUES (12, 99)")
	shopIntact(t, db, "dk", "1:5:A-1 2:7:B-2 3:-1:-", "10:1 11:- 12:99")
	emptyPlan(t, db, cfg, gen2)
}

// TestChangeDropTable_Postgres retires two tables holding rows, orders
// referencing items, with the owner now declaring a notes table instead.
// Without AllowDrop both are reported and stay. With it, a table made by hand
// whose foreign key references items refuses items' drop, naming the key,
// and nothing is dropped, orders included. Once that table is gone, a release
// older than the database drops nothing; the current one drops orders before
// items, in reverse foreign-key order, though items sorts first.
func TestChangeDropTable_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "dt")
	t.Cleanup(func() {
		for _, table := range []string{"dt_labels", "dt_orders", "dt_items"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + table)
		}
	})
	cfg := autoConfig(e, "dt")
	ctx := t.Context()
	items, orders, notes := sqlb.Table{Name: "dt_items"}, ordersT("dt"), sqlb.Table{Name: "dt_notes"}
	itemID, orderID, orderItem, noteID := sqlb.Col[int64](items, "id"), sqlb.Col[int64](orders, "id"), sqlb.Col[*int64](orders, "item_id"), sqlb.Col[int64](notes, "id")
	gen1 := migrate.Contribution{Owner: "acme/shop", Generation: 1, Tables: []migrate.Table{
		pg.CreateTable(items).Column(ddl.Column(itemID)).Clause(pg.PrimaryKey(itemID)),
		pg.CreateTable(orders).Column(ddl.Column(orderID), ddl.Column(orderItem)).
			Clause(pg.PrimaryKey(orderID), pg.ForeignKey(ddl.TableConstraint{Table: orders, Name: "dt_orders_item_fk"}, pg.RefPair(orderItem, sqlb.Col[*int64](items, "id")))),
	}}
	if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO dt_items (id) VALUES (1), (2)")
	mustExec(t, db, "INSERT INTO dt_orders (id, item_id) VALUES (10, 1), (11, 2), (12, NULL)")
	mustExec(t, db, "CREATE TABLE dt_labels (id bigint PRIMARY KEY, item_id bigint CONSTRAINT dt_labels_item_fk REFERENCES dt_items (id))")
	gen2 := migrate.Contribution{Owner: "acme/shop", Generation: 2,
		Tables:  []migrate.Table{pg.CreateTable(notes).Column(ddl.Column(noteID)).Clause(pg.PrimaryKey(noteID))},
		Retired: []migrate.Retirement{migrate.RetireTable(items), migrate.RetireTable(orders)},
	}

	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{`table "dt_items"`, `table "dt_orders"`} {
		if got := findingsAbout(res, table); !slices.Equal(got, []string{"retired; left in place, since Config.AllowDrop is not set"}) {
			t.Errorf("without AllowDrop, %s: %q", table, got)
		}
	}

	_, err = migrate.Auto(ctx, db, allowDrop(cfg), gen2)
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), `table "dt_items": drop table: foreign key "dt_labels_item_fk" on `) {
		t.Fatalf("a table another table references: %v; want it refused naming the key", err)
	}
	for _, table := range []string{"dt_orders", "dt_items"} {
		if !tableExists(t, e, db, table) {
			t.Errorf("a refused drop phase dropped %s", table)
		}
	}

	mustExec(t, db, "DROP TABLE dt_labels")
	// A release older than the database drops nothing for the owner, as it
	// changes nothing else.
	gen3 := gen2
	gen3.Generation = 3
	if _, err := migrate.Auto(ctx, db, cfg, gen3); err != nil {
		t.Fatal(err)
	}
	res, err = migrate.Auto(ctx, db, allowDrop(cfg), gen2)
	if err != nil || len(res.Older) != 1 || len(res.Applied) != 0 {
		t.Fatalf("an older release under AllowDrop: older %v, applied %v, %v", res.Older, appliedKinds(res), err)
	}
	if !tableExists(t, e, db, "dt_items") || !tableExists(t, e, db, "dt_orders") {
		t.Fatal("an older release dropped a table")
	}

	if got := planText(t, db, allowDrop(cfg), gen3); !strings.Contains(got, "drop table, retired; ") {
		t.Errorf("the plan:\n%s", got)
	}
	res, err = migrate.Auto(ctx, db, allowDrop(cfg), gen3)
	want := []string{`drop table table "dt_orders"`, `drop table table "dt_items"`}
	if got := appliedKinds(res); err != nil || !slices.Equal(got, want) {
		t.Fatalf("applied %v, %v; want %v", got, err, want)
	}
	for _, table := range []string{"dt_orders", "dt_items"} {
		if tableExists(t, e, db, table) {
			t.Errorf("%s is still there", table)
		}
	}
	if !tableExists(t, e, db, "dt_notes") {
		t.Error("the declared table is gone")
	}
	emptyPlan(t, db, allowDrop(cfg), gen3)
}
