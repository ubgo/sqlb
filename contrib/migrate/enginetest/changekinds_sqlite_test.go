package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The SQLite engine cases (phase 2): every change kind SQLite makes, applied
// by Auto to a table holding rows, read back with SQLite's own catalogue
// (sqlite_master, the pragmas), the rows checked intact, then an empty plan
// and a second run that applies nothing. A rebuild is one change per table
// (contrib/migrate's plan_sqlite.go), so each case changes one thing and
// names the kind it expects.

// liteShop is the declaration of prefix's widgets and orders on SQLite, with
// what a case changes between generations.
type liteShop struct {
	// widgets is the widgets table's name, prefix_widgets when empty.
	widgets string
	// skuNotNull declares sku NOT NULL; skuDefault gives it a default.
	skuNotNull bool
	skuDefault *string
	// skuType and qtyType are raw types for sku and qty, the portable type
	// when empty; noQty leaves qty out.
	skuType, qtyType string
	noQty            bool
	// checks are the widgets checks, by name suffix and the lower bound on
	// qty.
	checks map[string]int64
	// index is the columns of the index prefix_widgets_by_name, under the
	// name indexName when it is set; none when nil.
	index     []string
	indexName string
	// lowerIndex makes the index unique over lower() of each column, an
	// expression key the table cannot describe.
	lowerIndex bool
	// orderFK declares the orders foreign key to widgets.
	orderFK bool
	// renames and retired are the owner's hints.
	renames []migrate.Rename
	retired []migrate.Retirement
}

// at is the shop as owner acme/shop at generation gen.
func (s liteShop) at(prefix string, gen int) migrate.Contribution {
	name := s.widgets
	if name == "" {
		name = prefix + "_widgets"
	}
	w, o := sqlb.Table{Name: name}, ordersT(prefix)
	id, nameCol := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	sku := ddl.Column(sqlb.Col[*string](w, "sku"))
	if s.skuNotNull {
		sku = ddl.Column(sqlb.Col[*string](w, "sku")).NotNull()
	}
	if s.skuDefault != nil {
		sku = sku.Default(s.skuDefault)
	}
	if s.skuType != "" {
		sku = sku.As(ddl.RawType[*string](s.skuType))
	}
	columns := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(nameCol), sku}
	if !s.noQty {
		qty := ddl.Column(sqlb.Col[*int64](w, "qty"))
		if s.qtyType != "" {
			qty = qty.As(ddl.RawType[*int64](s.qtyType))
		}
		columns = append(columns, qty)
	}
	widgets := sqliteddl.CreateTable(w).Columns(columns).Clause(sqliteddl.PrimaryKey(id))
	for _, suffix := range slices.Sorted(func(yield func(string) bool) {
		for k := range s.checks {
			if !yield(k) {
				return
			}
		}
	}) {
		widgets = widgets.Constraint(ddl.Check(ddl.TableConstraint{Table: w, Name: prefix + "_widgets_qty_" + suffix}, sqlb.Greater(sqlb.Col[*int64](w, "qty"), ptr(s.checks[suffix]))))
	}
	if s.index != nil {
		ixName := s.indexName
		if ixName == "" {
			ixName = prefix + "_widgets_by_name"
		}
		var keys []ddl.ColumnRef
		for _, c := range s.index {
			keys = append(keys, sqlb.Col[any](w, c))
		}
		ix := sqliteddl.CreateIndex(sqliteddl.Index{Name: ixName}, w)
		if s.lowerIndex {
			var exprs []sqliteddl.IndexElement
			for _, c := range s.index {
				exprs = append(exprs, sqliteddl.IndexExpr(sqlb.Lower(sqlb.Col[string](w, c))))
			}
			widgets = widgets.Index(ix.Unique().On(exprs[0], exprs[1:]...))
		} else {
			widgets = widgets.Index(ix.OnColumns(keys[0], keys[1:]...))
		}
	}
	oid, widget := sqlb.Col[int64](o, "id"), sqlb.Col[*int64](o, "widget_id")
	orders := sqliteddl.CreateTable(o).Column(ddl.Column(oid), ddl.Column(widget)).Clause(sqliteddl.PrimaryKey(oid))
	if s.orderFK {
		orders = orders.Clause(sqliteddl.ForeignKey(ddl.TableConstraint{Table: o, Name: prefix + "_orders_widget_fk"}, sqliteddl.RefPair(widget, sqlb.Col[*int64](w, "id"))))
	}
	return migrate.Contribution{Owner: "acme/shop", Generation: gen, Tables: []migrate.Table{widgets, orders}, Renames: s.renames, Retired: s.retired}
}

// liteStart opens a SQLite file whose pool has one connection, so the
// connection Auto pinned is the one a later PRAGMA reads, applies first at
// generation 1 and gives both tables two rows.
func liteStart(t *testing.T, prefix string, first liteShop) (*sql.DB, migrate.Config) {
	t.Helper()
	db := sqliteFile(t)
	db.SetMaxOpenConns(1)
	cfg := autoConfig(autoEngines()[render.DialectSQLite], prefix)
	if _, err := migrate.Auto(context.Background(), db, cfg, first.at(prefix, 1)); err != nil {
		t.Fatal(err)
	}
	w := first.widgets
	if w == "" {
		w = prefix + "_widgets"
	}
	cols, vals := "id, name, sku", "(1, 'bolt', 'A-1'), (2, 'nut', 'B-2')"
	if !first.noQty {
		cols, vals = "id, name, sku, qty", "(1, 'bolt', 'A-1', 5), (2, 'nut', 'B-2', 7)"
	}
	liteExec(t, db, "INSERT INTO "+quoteLite(w)+" ("+cols+") VALUES "+vals)
	liteExec(t, db, "INSERT INTO "+quoteLite(prefix+"_orders")+" (id, widget_id) VALUES (1, 1), (2, 2)")
	return db, cfg
}

// liteExec runs statements on db, failing the test on an error.
func liteExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// quoteLite quotes a SQLite name.
func quoteLite(name string) string { return `"` + name + `"` }

// liteApply runs next and requires it to apply exactly the kinds want, then
// the rows to be intact, foreign keys enforced on the run's connection, an
// empty plan, and a second run that applies nothing.
func liteApply(t *testing.T, db *sql.DB, cfg migrate.Config, prefix, widgets string, next migrate.Contribution, want ...migrate.ChangeKind) migrate.Result {
	t.Helper()
	res, err := migrate.Auto(context.Background(), db, cfg, next)
	if err != nil {
		t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
	}
	var got []migrate.ChangeKind
	for _, c := range res.Applied {
		got = append(got, c.Kind)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("applied %v, want %v:\n%s", got, want, res.Applied.Text())
	}
	liteIntact(t, db, prefix, widgets)
	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign keys on the run's connection afterwards: %d %v, want 1", fk, err)
	}
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
	again, err := migrate.Auto(context.Background(), db, cfg, next)
	if err != nil || len(again.Applied) != 0 {
		t.Errorf("a second run applied\n%s%v", again.Applied.Text(), err)
	}
	return res
}

// liteIntact fails unless widgets holds bolt and nut under ids 1 and 2 and
// the orders still hold the two rows liteStart gave them.
func liteIntact(t *testing.T, db *sql.DB, prefix, widgets string) {
	t.Helper()
	if widgets == "" {
		widgets = prefix + "_widgets"
	}
	rows, err := db.Query("SELECT id, name FROM " + quoteLite(widgets) + " ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			t.Fatal(err)
		}
		got = append(got, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "bolt,nut" {
		t.Errorf("the widgets rows are %v, want bolt and nut", got)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + quoteLite(prefix+"_orders") + " WHERE id IN (1, 2)").Scan(&n); err != nil || n != 2 {
		t.Errorf("orders holds %d rows (%v), want 2", n, err)
	}
}

// liteSQL is the CREATE statement sqlite_master holds for name, empty when it
// has none.
func liteSQL(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE name = ?", name).Scan(&s); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return s.String
}

// liteRefused runs next and requires it to fail with want, naming what,
// and to leave the database as it was: the widgets table's CREATE statement
// unchanged and the rows intact.
func liteRefused(t *testing.T, db *sql.DB, cfg migrate.Config, prefix string, next migrate.Contribution, want error, what string) {
	t.Helper()
	before := liteSQL(t, db, prefix+"_widgets") + liteSQL(t, db, prefix+"_orders")
	res, err := migrate.Auto(context.Background(), db, cfg, next)
	if !errors.Is(err, want) || !strings.Contains(err.Error(), what) {
		t.Fatalf("want %v naming %q, got %v\n%s", want, what, err, res.Applied.Text())
	}
	if after := liteSQL(t, db, prefix+"_widgets") + liteSQL(t, db, prefix+"_orders"); after != before {
		t.Errorf("a refused run changed the tables:\n%s\nto\n%s", before, after)
	}
	liteIntact(t, db, prefix, "")
}

// TestChangeReplaceIndex_SQLite changes the index's columns: DROP INDEX and
// the declared CREATE INDEX in one transaction.
func TestChangeReplaceIndex_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sr", liteShop{index: []string{"name"}})
	liteApply(t, db, cfg, "sr", "", liteShop{index: []string{"name", "sku"}}.at("sr", 2), migrate.ChangeReplaceIndex)
	if got := liteSQL(t, db, "sr_widgets_by_name"); !strings.Contains(got, `("name", "sku")`) {
		t.Errorf("the index is %s", got)
	}
}

// TestChangeSetDefault_SQLite gives sku a default by a rebuild.
func TestChangeSetDefault_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sd", liteShop{})
	liteApply(t, db, cfg, "sd", "", liteShop{skuDefault: ptr("none")}.at("sd", 2), migrate.ChangeSetDefault)
	if got := columnShape(t, autoEngines()[render.DialectSQLite], db, "sd_widgets", "sku"); got != "nullable 'none'" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeDropDefault_SQLite drops sku's default by a rebuild.
func TestChangeDropDefault_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sx", liteShop{skuDefault: ptr("none")})
	liteApply(t, db, cfg, "sx", "", liteShop{}.at("sx", 2), migrate.ChangeDropDefault)
	if got := columnShape(t, autoEngines()[render.DialectSQLite], db, "sx_widgets", "sku"); got != "nullable none" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeSetNotNull_SQLite makes sku NOT NULL: refused naming the row
// while one holds NULL, applied once it is filled.
func TestChangeSetNotNull_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sn", liteShop{})
	liteExec(t, db, `UPDATE "sn_widgets" SET sku = NULL WHERE id = 2`)
	next := liteShop{skuNotNull: true}.at("sn", 2)
	liteRefused(t, db, cfg, "sn", next, migrate.ErrColumnHoldsNull, `(id) = ("2")`)
	liteExec(t, db, `UPDATE "sn_widgets" SET sku = 'B-2' WHERE id = 2`)
	liteApply(t, db, cfg, "sn", "", next, migrate.ChangeSetNotNull)
	if got := columnShape(t, autoEngines()[render.DialectSQLite], db, "sn_widgets", "sku"); got != "not null none" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeDropNotNull_SQLite makes sku nullable again.
func TestChangeDropNotNull_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sl", liteShop{skuNotNull: true})
	liteApply(t, db, cfg, "sl", "", liteShop{}.at("sl", 2), migrate.ChangeDropNotNull)
	if got := columnShape(t, autoEngines()[render.DialectSQLite], db, "sl_widgets", "sku"); got != "nullable none" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeAlterType_SQLite widens qty, one affinity, without asking;
// converting sku to INTEGER is refused without AllowTypeChange, and with it
// refused naming a value that does not convert, then applied once every
// value does.
func TestChangeAlterType_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "st", liteShop{})
	liteApply(t, db, cfg, "st", "", liteShop{qtyType: "BIGINT"}.at("st", 2), migrate.ChangeAlterType)
	if got := liteSQL(t, db, "st_widgets"); !strings.Contains(got, `"qty" BIGINT`) {
		t.Errorf("widgets is %s", got)
	}
	next := liteShop{qtyType: "BIGINT", skuType: "INTEGER"}.at("st", 3)
	liteRefused(t, db, cfg, "st", next, migrate.ErrRefused, "AllowTypeChange")
	cfg.AllowTypeChange = true
	liteRefused(t, db, cfg, "st", next, migrate.ErrValueDoesNotConvert, `"A-1"`)
	liteExec(t, db, `UPDATE "st_widgets" SET sku = CAST(id * 10 AS TEXT)`)
	liteApply(t, db, cfg, "st", "", next, migrate.ChangeAlterType)
	var typ string
	if err := db.QueryRow(`SELECT typeof(sku) FROM "st_widgets" WHERE id = 1`).Scan(&typ); err != nil || typ != "integer" {
		t.Errorf("sku is stored as %s (%v), want integer", typ, err)
	}
}

// TestChangeAddForeignKey_SQLite adds the orders key: refused naming the
// orphan, applied once it is gone.
func TestChangeAddForeignKey_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sf", liteShop{})
	liteExec(t, db, `INSERT INTO "sf_orders" (id, widget_id) VALUES (3, 99)`)
	next := liteShop{orderFK: true}.at("sf", 2)
	liteRefused(t, db, cfg, "sf", next, migrate.ErrOrphanRows, `"99"`)
	liteExec(t, db, `DELETE FROM "sf_orders" WHERE id = 3`)
	liteApply(t, db, cfg, "sf", "", next, migrate.ChangeAddForeignKey)
	if got := foreignKeyTarget(t, autoEngines()[render.DialectSQLite], db, "sf_orders"); got != "sf_widgets" {
		t.Errorf("orders references %q", got)
	}
}

// TestChangeAddCheck_SQLite adds qty > 0: refused naming the row it breaks,
// applied once it is fixed.
func TestChangeAddCheck_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sc", liteShop{})
	liteExec(t, db, `UPDATE "sc_widgets" SET qty = -1 WHERE id = 2`)
	next := liteShop{checks: map[string]int64{"pos": 0}}.at("sc", 2)
	liteRefused(t, db, cfg, "sc", next, migrate.ErrCheckViolated, "(2)")
	liteExec(t, db, `UPDATE "sc_widgets" SET qty = 7 WHERE id = 2`)
	liteApply(t, db, cfg, "sc", "", next, migrate.ChangeAddCheck)
	if got := liteSQL(t, db, "sc_widgets"); !strings.Contains(got, `CONSTRAINT "sc_widgets_qty_pos" CHECK`) {
		t.Errorf("widgets is %s", got)
	}
}

// TestChangeReplaceCheck_SQLite changes the check's predicate.
func TestChangeReplaceCheck_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sk", liteShop{checks: map[string]int64{"pos": 0}})
	liteApply(t, db, cfg, "sk", "", liteShop{checks: map[string]int64{"pos": 1}}.at("sk", 2), migrate.ChangeReplaceCheck)
	if got := liteSQL(t, db, "sk_widgets"); !strings.Contains(got, `"qty" > 1`) {
		t.Errorf("widgets is %s", got)
	}
}

// TestChangeRenameTable_SQLite renames widgets, whose rows orders
// references: SQLite carries the reference to the new name.
func TestChangeRenameTable_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sa", liteShop{orderFK: true})
	next := liteShop{orderFK: true, widgets: "sa_gadgets", renames: []migrate.Rename{migrate.RenameTable(sqlb.Table{Name: "sa_gadgets"}, "sa_widgets")}}
	liteApply(t, db, cfg, "sa", "sa_gadgets", next.at("sa", 2), migrate.ChangeRenameTable)
	if got := foreignKeyTarget(t, autoEngines()[render.DialectSQLite], db, "sa_orders"); got != "sa_gadgets" {
		t.Errorf("orders references %q", got)
	}
}

// TestChangeRenameColumn_SQLite renames sku's old name, code, to sku.
func TestChangeRenameColumn_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sm", liteShop{})
	liteExec(t, db, `ALTER TABLE "sm_widgets" RENAME COLUMN sku TO code`)
	next := liteShop{renames: []migrate.Rename{migrate.RenameColumn(sqlb.Col[*string](widgetsT("sm"), "sku"), "code")}}
	liteApply(t, db, cfg, "sm", "", next.at("sm", 2), migrate.ChangeRenameColumn)
	if got := columnShape(t, autoEngines()[render.DialectSQLite], db, "sm_widgets", "sku"); got != "nullable none" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeRenameIndex_SQLite renames the index: DROP INDEX of the old name
// and the declared build.
func TestChangeRenameIndex_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "si", liteShop{index: []string{"name"}})
	shop := liteShop{index: []string{"name"}, indexName: "si_widgets_by_label"}
	ix := sqliteddl.CreateIndex(sqliteddl.Index{Name: "si_widgets_by_label"}, widgetsT("si")).OnColumns(sqlb.Col[string](widgetsT("si"), "name"))
	shop.renames = []migrate.Rename{migrate.RenameIndex(ix, "si_widgets_by_name")}
	liteApply(t, db, cfg, "si", "", shop.at("si", 2), migrate.ChangeRenameIndex)
	if liteSQL(t, db, "si_widgets_by_name") != "" || liteSQL(t, db, "si_widgets_by_label") == "" {
		t.Error("the index was not renamed")
	}
}

// TestChangeRenameIndex_SQLite_ExpressionKey renames the table and its unique
// index over lower(name), which the table cannot describe: the hint is
// accepted and the index is built under the new name, the old one gone.
func TestChangeRenameIndex_SQLite_ExpressionKey(t *testing.T) {
	db, cfg := liteStart(t, "sx", liteShop{index: []string{"name"}, lowerIndex: true})
	g := sqlb.Table{Name: "sx_gadgets"}
	shop := liteShop{widgets: g.Name, index: []string{"name"}, indexName: "sx_gadgets_by_name", lowerIndex: true}
	ix := sqliteddl.CreateIndex(sqliteddl.Index{Name: "sx_gadgets_by_name"}, g).Unique().On(sqliteddl.IndexExpr(sqlb.Lower(sqlb.Col[string](g, "name"))))
	shop.renames = []migrate.Rename{migrate.RenameTable(g, "sx_widgets"), migrate.RenameIndex(ix, "sx_widgets_by_name")}
	liteApply(t, db, cfg, "sx", g.Name, shop.at("sx", 2), migrate.ChangeRenameTable, migrate.ChangeRenameIndex)
	if liteSQL(t, db, "sx_widgets_by_name") != "" || !strings.Contains(liteSQL(t, db, "sx_gadgets_by_name"), `lower("name")`) {
		t.Errorf("the index was not renamed: %q", liteSQL(t, db, "sx_gadgets_by_name"))
	}
}

// TestChangeRenameConstraint_SQLite renames the check by a rebuild.
func TestChangeRenameConstraint_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "so", liteShop{checks: map[string]int64{"pos": 0}})
	next := liteShop{checks: map[string]int64{"positive": 0}, renames: []migrate.Rename{
		migrate.RenameConstraint(ddl.TableConstraint{Table: widgetsT("so"), Name: "so_widgets_qty_positive"}, "so_widgets_qty_pos"),
	}}
	liteApply(t, db, cfg, "so", "", next.at("so", 2), migrate.ChangeRenameConstraint)
	if got := liteSQL(t, db, "so_widgets"); !strings.Contains(got, `"so_widgets_qty_positive"`) || strings.Contains(got, `"so_widgets_qty_pos"`) {
		t.Errorf("widgets is %s", got)
	}
}

// liteDropConfig is cfg with AllowDrop.
func liteDropConfig(cfg migrate.Config) migrate.Config {
	cfg.AllowDrop = true
	return cfg
}

// TestChangeDropTable_SQLite drops two retired tables, in name order:
// sb_notes is refused while a view names it, then dropped; sb_orders is
// refused while an undeclared table's foreign key references it, then
// dropped.
func TestChangeDropTable_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sb", liteShop{orderFK: true})
	cfg = liteDropConfig(cfg)
	liteExec(t, db, `CREATE TABLE "sb_parts" (id INTEGER PRIMARY KEY, widget_id INTEGER REFERENCES "sb_orders" (id))`,
		`CREATE TABLE "sb_notes" (id INTEGER PRIMARY KEY)`, `INSERT INTO "sb_notes" VALUES (1)`,
		`CREATE VIEW "sb_note_ids" AS SELECT id FROM "sb_notes"`)
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS "sb_parts"`) })
	c := liteShop{orderFK: true, retired: []migrate.Retirement{migrate.RetireTable(sqlb.Table{Name: "sb_notes"}), migrate.RetireTable(ordersT("sb"))}}.at("sb", 2)
	c.Tables = c.Tables[:1]
	sqliteE := autoEngines()[render.DialectSQLite]
	if _, err := migrate.Auto(context.Background(), db, cfg, c); !errors.Is(err, migrate.ErrBrokenView) || !strings.Contains(err.Error(), "sb_note_ids") {
		t.Fatalf("want ErrBrokenView naming sb_note_ids, got %v", err)
	}
	if !tableExists(t, sqliteE, db, "sb_notes") {
		t.Fatal("a table a view names was dropped")
	}
	liteExec(t, db, `DROP VIEW "sb_note_ids"`)
	res, err := migrate.Auto(context.Background(), db, cfg, c)
	if !errors.Is(err, migrate.ErrDropReferenced) || !strings.Contains(err.Error(), "sb_parts") {
		t.Fatalf("want ErrDropReferenced naming sb_parts, got %v\n%s", err, res.Applied.Text())
	}
	if !tableExists(t, sqliteE, db, "sb_orders") || tableExists(t, sqliteE, db, "sb_notes") {
		t.Fatal("want sb_notes dropped and the referenced sb_orders kept")
	}
	liteExec(t, db, `DROP TABLE "sb_parts"`)
	liteApplyDrop(t, db, cfg, c, migrate.ChangeDropTable)
	if tableExists(t, sqliteE, db, "sb_orders") {
		t.Error("the retired sb_orders is still there")
	}
}

// liteApplyDrop runs c, which retires what the database still has, and
// requires the drops want, a second run applying nothing.
func liteApplyDrop(t *testing.T, db *sql.DB, cfg migrate.Config, c migrate.Contribution, want ...migrate.ChangeKind) migrate.Result {
	t.Helper()
	res, err := migrate.Auto(context.Background(), db, cfg, c)
	if err != nil {
		t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
	}
	var got []migrate.ChangeKind
	for _, ch := range res.Applied {
		if ch.Kind != 0 {
			got = append(got, ch.Kind)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("applied %v, want %v:\n%s", got, want, res.Applied.Text())
	}
	again, err := migrate.Auto(context.Background(), db, cfg, c)
	if err != nil || slices.ContainsFunc(again.Applied, func(ch migrate.Change) bool { return ch.Kind != 0 }) {
		t.Errorf("a second run applied\n%s%v", again.Applied.Text(), err)
	}
	return res
}

// TestChangeDropColumn_SQLite drops a retired qty nothing uses by DROP
// COLUMN, refused while a view uses it (SQLite refuses it itself), and a
// retired widget_id of orders that carries a foreign key, which SQLite's DROP
// COLUMN refuses, by a rebuild that drops the key with it.
func TestChangeDropColumn_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sp", liteShop{orderFK: true})
	cfg = liteDropConfig(cfg)
	w, o := widgetsT("sp"), ordersT("sp")
	liteExec(t, db, `CREATE VIEW "sp_quantities" AS SELECT id, qty FROM "sp_widgets"`)
	next := liteShop{orderFK: true, noQty: true, retired: []migrate.Retirement{migrate.RetireColumn(w, "qty")}}.at("sp", 2)
	if _, err := migrate.Auto(context.Background(), db, cfg, next); err == nil || !strings.Contains(err.Error(), "sp_quantities") {
		t.Fatalf("want the drop refused naming the view, got %v", err)
	}
	liteExec(t, db, `DROP VIEW "sp_quantities"`)
	res := liteApplyDrop(t, db, cfg, next, migrate.ChangeDropColumn)
	if res.Applied[0].Rewrites {
		t.Error("a column nothing uses was dropped by a rebuild")
	}
	c := liteShop{noQty: true, retired: []migrate.Retirement{migrate.RetireColumn(w, "qty"), migrate.RetireColumn(o, "widget_id")}}.at("sp", 3)
	oid := sqlb.Col[int64](o, "id")
	c.Tables[1] = sqliteddl.CreateTable(o).Column(ddl.Column(oid)).Clause(sqliteddl.PrimaryKey(oid))
	res = liteApplyDrop(t, db, cfg, c, migrate.ChangeDropColumn)
	if !res.Applied[0].Rewrites {
		t.Error("a column a foreign key uses was dropped without a rebuild")
	}
	if got := columnShape(t, autoEngines()[render.DialectSQLite], db, "sp_orders", "widget_id"); got != "" {
		t.Errorf("widget_id is still there: %q", got)
	}
	liteIntact(t, db, "sp", "")
}

// TestChangeDropIndex_SQLite drops a retired index.
func TestChangeDropIndex_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sj", liteShop{index: []string{"name"}})
	next := liteShop{retired: []migrate.Retirement{migrate.RetireIndex(widgetsT("sj"), "sj_widgets_by_name")}}.at("sj", 2)
	liteApplyDrop(t, db, liteDropConfig(cfg), next, migrate.ChangeDropIndex)
	if liteSQL(t, db, "sj_widgets_by_name") != "" {
		t.Error("the index is still there")
	}
	liteIntact(t, db, "sj", "")
}

// TestChangeDropConstraint_SQLite drops a retired check by a rebuild.
func TestChangeDropConstraint_SQLite(t *testing.T) {
	db, cfg := liteStart(t, "sq", liteShop{checks: map[string]int64{"pos": 0}})
	next := liteShop{retired: []migrate.Retirement{migrate.RetireConstraint(ddl.TableConstraint{Table: widgetsT("sq"), Name: "sq_widgets_qty_pos"})}}.at("sq", 2)
	liteApplyDrop(t, db, liteDropConfig(cfg), next, migrate.ChangeDropConstraint)
	if got := liteSQL(t, db, "sq_widgets"); strings.Contains(got, "CHECK") {
		t.Errorf("widgets is %s", got)
	}
	liteIntact(t, db, "sq", "")
}

// TestChangeAddColumn_SQLite_Rebuild adds a column with an expression
// default, which SQLite's ADD COLUMN refuses, by a rebuild that fills every
// row from the default.
func TestChangeAddColumn_SQLite_Rebuild(t *testing.T) {
	db, cfg := liteStart(t, "se", liteShop{})
	w := widgetsT("se")
	next := liteShop{}.at("se", 2)
	ct := next.Tables[0].(*sqliteddl.CreateTableReady)
	next.Tables[0] = ct.Column(ddl.Column(sqlb.Col[string](w, "token")).DefaultExpr(sqlb.Lower(sqlb.Literal[string]("'X'"))))
	res := liteApply(t, db, cfg, "se", "", next, migrate.ChangeAddColumn)
	if !res.Applied[0].Rewrites {
		t.Error("the rebuild is not flagged as rewriting the table")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM "se_widgets" WHERE token = 'x'`).Scan(&n); err != nil || n != 2 {
		t.Errorf("%d rows hold the default (%v), want 2", n, err)
	}
}

// TestRebuild_SQLiteKeepsWhatTheDeclarationDoesNotHold rebuilds widgets
// while the schema has a view and a trigger on it, an index no definition
// declares, and an orphan order an old database kept: the view, the trigger
// and the index are there afterwards and work, the orphan does not refuse
// the rebuild, and foreign keys are enforced again on the run's connection.
func TestRebuild_SQLiteKeepsWhatTheDeclarationDoesNotHold(t *testing.T) {
	db, cfg := liteStart(t, "sv", liteShop{orderFK: true})
	liteExec(t, db,
		`CREATE VIEW "sv_names" AS SELECT id, name FROM "sv_widgets"`,
		`CREATE TABLE "sv_log" (widget_id INTEGER)`,
		`CREATE TRIGGER "sv_logged" AFTER INSERT ON "sv_widgets" BEGIN INSERT INTO "sv_log" VALUES (new.id); END`,
		`CREATE INDEX "sv_by_qty" ON "sv_widgets" (qty)`,
		`PRAGMA foreign_keys = OFF`, `INSERT INTO "sv_orders" (id, widget_id) VALUES (3, 99)`, `PRAGMA foreign_keys = ON`)
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS "sv_log"`) })
	res := liteApply(t, db, cfg, "sv", "", liteShop{orderFK: true, skuDefault: ptr("none")}.at("sv", 2), migrate.ChangeSetDefault)
	_ = res
	for _, name := range []string{"sv_names", "sv_logged", "sv_by_qty"} {
		if liteSQL(t, db, name) == "" {
			t.Errorf("%s is gone after the rebuild", name)
		}
	}
	liteExec(t, db, `INSERT INTO "sv_widgets" (id, name) VALUES (3, 'washer')`)
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM "sv_names"`).Scan(&n); err != nil || n != 3 {
		t.Errorf("the view reads %d rows (%v), want 3", n, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM "sv_log"`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the trigger logged %d rows (%v), want 1", n, err)
	}
	liteExec(t, db, `DELETE FROM "sv_widgets" WHERE id = 3`)
}

// TestRebuild_SQLiteRefusesToLoseAnUndeclaredColumn refuses a rebuild of a
// table holding a column no definition declares, naming it, and changes
// nothing.
func TestRebuild_SQLiteRefusesToLoseAnUndeclaredColumn(t *testing.T) {
	db, cfg := liteStart(t, "su", liteShop{})
	liteExec(t, db, `ALTER TABLE "su_widgets" ADD COLUMN notes TEXT`)
	liteRefused(t, db, cfg, "su", liteShop{skuDefault: ptr("none")}.at("su", 2), migrate.ErrRefused, `column "notes"`)
}

// TestRebuild_SQLiteNeverDropsAColumnTheFilesDoNotHold rebuilds a table
// holding a generated column no definition declares. Auto sees it and refuses
// the plan; a file is written without reading the database, and there the
// runner's own count of the table's columns refuses the rebuild and rolls it
// back.
func TestRebuild_SQLiteNeverDropsAColumnTheFilesDoNotHold(t *testing.T) {
	const label = `ALTER TABLE "sg_widgets" ADD COLUMN label TEXT GENERATED ALWAYS AS (upper(name)) VIRTUAL`
	db, cfg := liteStart(t, "sg", liteShop{})
	next := liteShop{skuDefault: ptr("none")}
	liteExec(t, db, label)
	liteRefused(t, db, cfg, "sg", next.at("sg", 2), migrate.ErrRefused, `column "label"`)

	e := autoEngines()[render.DialectSQLite]
	byFiles := freshAutoDB(t, e, "sg")
	dir := migrate.Directory{Engine: migrate.EngineSQLite}
	first, second := []migrate.Contribution{liteShop{}.at("sg", 1)}, []migrate.Contribution{next.at("sg", 2)}
	dir.Files = append(dir.Files, diffRelease(t, cfg, dir, 0, first))
	if _, err := migrate.Up(t.Context(), byFiles, cfg, dir, migrate.UpOptions{}, first...); err != nil {
		t.Fatal(err)
	}
	liteExec(t, byFiles, label)
	before := liteSQL(t, byFiles, "sg_widgets")
	dir.Files = append(dir.Files, diffRelease(t, cfg, dir, 1, second))
	_, err := migrate.Up(t.Context(), byFiles, cfg, dir, migrate.UpOptions{}, second...)
	if !errors.Is(err, migrate.ErrRebuildLoses) || !strings.Contains(err.Error(), `column "label"`) {
		t.Errorf("Up: %v, want ErrRebuildLoses naming label", err)
	}
	if after := liteSQL(t, byFiles, "sg_widgets"); after != before {
		t.Errorf("the table changed\nfrom %s\nto   %s", before, after)
	}
}
