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
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
)

// The MySQL engine cases (phase 2): every change kind MySQL makes, applied by
// Auto on MySQL 8.4 (SQLB_MYSQL_DSN) to a table holding rows, read back with
// SQL of the test's own from information_schema, the rows checked intact,
// then an empty plan and a second run that applies nothing. A column's
// changes are one MODIFY COLUMN per column (contrib/migrate's plan_mysql.go),
// so each case changes one thing and names the kind it expects.

// myShop is the declaration of prefix's widgets and orders on MySQL, with
// what a case changes between generations.
type myShop struct {
	// widgets is the widgets table's name, prefix_widgets when empty.
	widgets string
	// skuNotNull declares sku NOT NULL; skuDefault gives it a default;
	// skuType is its type, VARCHAR(40) when empty.
	skuNotNull bool
	skuDefault *string
	skuType    string
	// qtyType is qty's type, INT when empty; noQty leaves qty out.
	qtyType string
	noQty   bool
	// checks are the widgets checks, by name suffix and the lower bound on
	// qty.
	checks map[string]int64
	// index is the columns of the index prefix_widgets_by_name, under the
	// name indexName when it is set; none when nil.
	index     []string
	indexName string
	// tableIndex declares that index inside CREATE TABLE (mysql.TableIndex)
	// rather than as a CREATE INDEX the table carries.
	tableIndex bool
	// unique is the name of a unique key on sku declared inside CREATE
	// TABLE (mysql.Unique); none when empty.
	unique string
	// orderFK declares the orders foreign key to widgets, under the name
	// fkName when it is set.
	orderFK bool
	fkName  string
	// renames and retired are the owner's hints.
	renames []migrate.Rename
	retired []migrate.Retirement
}

// at is the shop as owner acme/shop at generation gen.
func (s myShop) at(prefix string, gen int) migrate.Contribution {
	name := s.widgets
	if name == "" {
		name = prefix + "_widgets"
	}
	w, o := sqlb.Table{Name: name}, ordersT(prefix)
	id, nameCol := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	skuType := s.skuType
	if skuType == "" {
		skuType = "VARCHAR(40)"
	}
	sku := ddl.Column(sqlb.Col[*string](w, "sku")).As(ddl.RawType[*string](skuType))
	if s.skuNotNull {
		sku = sku.NotNull()
	}
	if s.skuDefault != nil {
		sku = sku.Default(s.skuDefault)
	}
	columns := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(nameCol).As(ddl.RawType[string]("VARCHAR(100)")), sku}
	qty := sqlb.Col[*int64](w, "qty")
	if !s.noQty {
		qtyType := s.qtyType
		if qtyType == "" {
			qtyType = "INT"
		}
		columns = append(columns, ddl.Column(qty).As(ddl.RawType[*int64](qtyType)))
	}
	widgets := mysql.CreateTable(w).Columns(columns).Clause(mysql.PrimaryKey(id))
	for _, suffix := range slices.Sorted(func(yield func(string) bool) {
		for k := range s.checks {
			if !yield(k) {
				return
			}
		}
	}) {
		widgets = widgets.Clause(mysql.Check(mysql.TableConstraint{Table: w, Name: prefix + "_widgets_qty_" + suffix}, sqlb.Greater(qty, ptr(s.checks[suffix]))))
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
		if s.tableIndex {
			widgets = widgets.Clause(mysql.TableIndex(mysql.Index{Name: ixName}, keys[0], keys[1:]...))
		} else {
			widgets = widgets.Index(mysql.CreateIndex(mysql.Index{Name: ixName}, w).OnColumns(keys[0], keys[1:]...))
		}
	}
	if s.unique != "" {
		widgets = widgets.Clause(mysql.Unique(mysql.TableConstraint{Table: w, Name: s.unique}, sqlb.Col[*string](w, "sku")))
	}
	oid, widget := sqlb.Col[int64](o, "id"), sqlb.Col[*int64](o, "widget_id")
	orders := mysql.CreateTable(o).Column(ddl.Column(oid), ddl.Column(widget)).Clause(mysql.PrimaryKey(oid))
	if s.orderFK {
		fk := s.fkName
		if fk == "" {
			fk = prefix + "_orders_widget_fk"
		}
		orders = orders.Clause(mysql.ForeignKey(ddl.TableConstraint{Table: o, Name: fk}, mysql.RefPair(widget, sqlb.Col[*int64](w, "id"))))
	}
	return migrate.Contribution{Owner: "acme/shop", Generation: gen, Tables: []migrate.Table{widgets, orders}, Renames: s.renames, Retired: s.retired}
}

// myStart opens SQLB_MYSQL_DSN with none of prefix's tables, applies first at
// generation 1 and gives both tables two rows.
func myStart(t *testing.T, prefix string, first myShop) (*sql.DB, migrate.Config) {
	t.Helper()
	e := autoEngines()[render.DialectMySQL]
	db := e.open(t)
	// The tables a case makes beyond the fixture's, dropped children first,
	// before the case and after it.
	drop := func() {
		_, _ = db.Exec("DROP VIEW IF EXISTS `" + prefix + "_view`")
		for _, name := range []string{"_parts", "_orders", "_gadgets", "_notes", "_widgets", "_ledger", "_ledger_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS `" + prefix + name + "`")
		}
	}
	drop()
	t.Cleanup(drop)
	cfg := autoConfig(e, prefix)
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
	myExec(t, db, "INSERT INTO `"+w+"` ("+cols+") VALUES "+vals,
		"INSERT INTO `"+prefix+"_orders` (id, widget_id) VALUES (1, 1), (2, 2)")
	return db, cfg
}

// myExec runs statements on db, failing the test on an error.
func myExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// myApply runs next and requires it to apply exactly the kinds want, then
// the rows to be intact, an empty plan, and a second run that applies
// nothing.
func myApply(t *testing.T, db *sql.DB, cfg migrate.Config, prefix, widgets string, next migrate.Contribution, want ...migrate.ChangeKind) migrate.Result {
	t.Helper()
	res, err := migrate.Auto(context.Background(), db, cfg, next)
	if err != nil {
		t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
	}
	var got []migrate.ChangeKind
	for _, c := range res.Applied {
		if c.Kind != 0 {
			got = append(got, c.Kind)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("applied %v, want %v:\n%s", got, want, res.Applied.Text())
	}
	myIntact(t, db, prefix, widgets)
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
	again, err := migrate.Auto(context.Background(), db, cfg, next)
	if err != nil || slices.ContainsFunc(again.Applied, func(c migrate.Change) bool { return c.Kind != 0 }) {
		t.Errorf("a second run applied\n%s%v", again.Applied.Text(), err)
	}
	return res
}

// myIntact fails unless widgets holds bolt and nut under ids 1 and 2 and the
// orders still hold the two rows myStart gave them.
func myIntact(t *testing.T, db *sql.DB, prefix, widgets string) {
	t.Helper()
	if widgets == "" {
		widgets = prefix + "_widgets"
	}
	var names string
	if err := db.QueryRow("SELECT GROUP_CONCAT(name ORDER BY id) FROM `" + widgets + "`").Scan(&names); err != nil {
		t.Fatal(err)
	}
	if names != "bolt,nut" {
		t.Errorf("the widgets rows are %q, want bolt,nut", names)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM `" + prefix + "_orders` WHERE id IN (1, 2)").Scan(&n); err != nil || n != 2 {
		t.Errorf("orders holds %d rows (%v), want 2", n, err)
	}
}

// myCreate is SHOW CREATE TABLE's statement for table.
func myCreate(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var name, create string
	if err := db.QueryRow("SHOW CREATE TABLE `"+table+"`").Scan(&name, &create); err != nil {
		t.Fatal(err)
	}
	return create
}

// myRefused runs next and requires it to fail with want, naming what, and to
// leave both tables as they were, the rows intact.
func myRefused(t *testing.T, db *sql.DB, cfg migrate.Config, prefix string, next migrate.Contribution, want error, what string) {
	t.Helper()
	before := myCreate(t, db, prefix+"_widgets") + myCreate(t, db, prefix+"_orders")
	res, err := migrate.Auto(context.Background(), db, cfg, next)
	if !errors.Is(err, want) || !strings.Contains(err.Error(), what) {
		t.Fatalf("want %v naming %q, got %v\n%s", want, what, err, res.Applied.Text())
	}
	if after := myCreate(t, db, prefix+"_widgets") + myCreate(t, db, prefix+"_orders"); after != before {
		t.Errorf("a refused run changed the tables:\n%s\nto\n%s", before, after)
	}
	myIntact(t, db, prefix, "")
}

// myColumn is a column as information_schema describes it: its column type,
// nullability, default and collation, "-" for none.
func myColumn(t *testing.T, db *sql.DB, table, column string) string {
	t.Helper()
	var typ, nullable string
	var def, coll sql.NullString
	err := db.QueryRow("SELECT column_type, is_nullable, column_default, collation_name FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?", table, column).Scan(&typ, &nullable, &def, &coll)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ""
	case err != nil:
		t.Fatal(err)
	}
	or := func(s sql.NullString) string {
		if !s.Valid {
			return "-"
		}
		return s.String
	}
	return typ + " " + nullable + " " + or(def) + " " + or(coll)
}

// myIndexColumns is the columns of table's index name in order, empty when it
// has none.
func myIndexColumns(t *testing.T, db *sql.DB, table, name string) string {
	t.Helper()
	var cols sql.NullString
	if err := db.QueryRow("SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?", table, name).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	return cols.String
}

// myCheck is the clause of table's check name, empty when it has none.
func myCheck(t *testing.T, db *sql.DB, table, name string) string {
	t.Helper()
	var clause string
	err := db.QueryRow("SELECT cc.check_clause FROM information_schema.table_constraints tc JOIN information_schema.check_constraints cc ON cc.constraint_schema = tc.constraint_schema AND cc.constraint_name = tc.constraint_name WHERE tc.table_schema = DATABASE() AND tc.table_name = ? AND tc.constraint_name = ?", table, name).Scan(&clause)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return clause
}

// myForeignKey is the table a foreign key named name on table references,
// empty when there is none.
func myForeignKey(t *testing.T, db *sql.DB, table, name string) string {
	t.Helper()
	var ref string
	err := db.QueryRow("SELECT referenced_table_name FROM information_schema.referential_constraints WHERE constraint_schema = DATABASE() AND table_name = ? AND constraint_name = ?", table, name).Scan(&ref)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return ref
}

// TestChangeReplaceIndex_MySQL changes the index's columns: the declared
// index built under its temporary name, then one ALTER TABLE dropping the
// old and renaming the new; a temporary index an interrupted replace left is
// dropped first.
func TestChangeReplaceIndex_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mr", myShop{index: []string{"name"}})
	myExec(t, db, "CREATE INDEX `mr_widgets_by_name_sqlb_new` ON `mr_widgets` (qty)")
	myApply(t, db, cfg, "mr", "", myShop{index: []string{"name", "sku"}}.at("mr", 2), migrate.ChangeReplaceIndex)
	if got := myIndexColumns(t, db, "mr_widgets", "mr_widgets_by_name"); got != "name,sku" {
		t.Errorf("the index is on %q", got)
	}
	if got := myIndexColumns(t, db, "mr_widgets", "mr_widgets_by_name_sqlb_new"); got != "" {
		t.Errorf("the temporary index is still there, on %q", got)
	}
}

// TestChangeSetDefault_MySQL gives sku a default by ALTER COLUMN SET
// DEFAULT, a literal default afterwards.
func TestChangeSetDefault_MySQL(t *testing.T) {
	db, cfg := myStart(t, "md", myShop{})
	myApply(t, db, cfg, "md", "", myShop{skuDefault: ptr("it's")}.at("md", 2), migrate.ChangeSetDefault)
	if got := myColumn(t, db, "md_widgets", "sku"); got != "varchar(40) YES it's utf8mb4_0900_ai_ci" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeDropDefault_MySQL drops sku's default. sku is nullable, so the
// default is set to NULL rather than dropped: DROP DEFAULT would leave the
// column with no default at all and an INSERT leaving it out would fail
// (1364), unlike the declaration on a new install, which is DEFAULT NULL, and
// the catalogue reads the two alike, so only the insert tells them apart.
func TestChangeDropDefault_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mx", myShop{skuDefault: ptr("none")})
	myApply(t, db, cfg, "mx", "", myShop{}.at("mx", 2), migrate.ChangeDropDefault)
	if got := myColumn(t, db, "mx_widgets", "sku"); got != "varchar(40) YES - utf8mb4_0900_ai_ci" {
		t.Errorf("sku is %q", got)
	}
	myExec(t, db, "INSERT INTO `mx_widgets` (id, name) VALUES (3, 'gear')")
	if create := myCreate(t, db, "mx_widgets"); !strings.Contains(create, "`sku` varchar(40) DEFAULT NULL") {
		t.Errorf("sku is not DEFAULT NULL:\n%s", create)
	}
}

// TestChangeSetNotNull_MySQL makes sku NOT NULL by MODIFY COLUMN: refused
// naming the row while one holds NULL, applied once it is filled, with its
// default folded into the same MODIFY and its non-default collation, which
// the declaration does not name, kept.
func TestChangeSetNotNull_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mn", myShop{})
	myExec(t, db, "ALTER TABLE `mn_widgets` MODIFY sku VARCHAR(40) COLLATE utf8mb4_bin", "UPDATE `mn_widgets` SET sku = NULL WHERE id = 2")
	next := myShop{skuNotNull: true, skuDefault: ptr("none")}.at("mn", 2)
	myRefused(t, db, cfg, "mn", next, migrate.ErrColumnHoldsNull, `(id) = ("2")`)
	myExec(t, db, "UPDATE `mn_widgets` SET sku = 'B-2' WHERE id = 2")
	res := myApply(t, db, cfg, "mn", "", next, migrate.ChangeSetNotNull)
	if !strings.Contains(res.Applied[0].Detail, "set default") {
		t.Errorf("the default is not folded into the MODIFY: %s", res.Applied[0].Detail)
	}
	if got := myColumn(t, db, "mn_widgets", "sku"); got != "varchar(40) NO none utf8mb4_bin" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeDropNotNull_MySQL makes sku nullable again.
func TestChangeDropNotNull_MySQL(t *testing.T) {
	db, cfg := myStart(t, "ml", myShop{skuNotNull: true})
	myApply(t, db, cfg, "ml", "", myShop{}.at("ml", 2), migrate.ChangeDropNotNull)
	if got := myColumn(t, db, "ml_widgets", "sku"); got != "varchar(40) YES - utf8mb4_0900_ai_ci" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeAlterType_MySQL widens qty to BIGINT without asking; converting
// sku to INT is refused without AllowTypeChange, and with it refused naming
// the value that does not convert, then applied once every value does.
func TestChangeAlterType_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mt", myShop{})
	myApply(t, db, cfg, "mt", "", myShop{qtyType: "BIGINT"}.at("mt", 2), migrate.ChangeAlterType)
	if got := myColumn(t, db, "mt_widgets", "qty"); got != "bigint YES - -" {
		t.Errorf("qty is %q", got)
	}
	next := myShop{qtyType: "BIGINT", skuType: "INT"}.at("mt", 3)
	myRefused(t, db, cfg, "mt", next, migrate.ErrRefused, "AllowTypeChange")
	cfg.AllowTypeChange = true
	myRefused(t, db, cfg, "mt", next, migrate.ErrValueDoesNotConvert, "A-1")
	myExec(t, db, "UPDATE `mt_widgets` SET sku = CAST(id * 10 AS CHAR)")
	myApply(t, db, cfg, "mt", "", next, migrate.ChangeAlterType)
	if got := myColumn(t, db, "mt_widgets", "sku"); got != "int YES - -" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeAddForeignKey_MySQL adds the orders key: refused naming the
// orphan, applied once it is gone, and enforced.
func TestChangeAddForeignKey_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mf", myShop{})
	myExec(t, db, "INSERT INTO `mf_orders` (id, widget_id) VALUES (3, 99)")
	next := myShop{orderFK: true}.at("mf", 2)
	myRefused(t, db, cfg, "mf", next, migrate.ErrOrphanRows, `"99"`)
	myExec(t, db, "DELETE FROM `mf_orders` WHERE id = 3")
	myApply(t, db, cfg, "mf", "", next, migrate.ChangeAddForeignKey)
	if got := myForeignKey(t, db, "mf_orders", "mf_orders_widget_fk"); got != "mf_widgets" {
		t.Errorf("orders references %q", got)
	}
	if _, err := db.Exec("INSERT INTO `mf_orders` (id, widget_id) VALUES (3, 99)"); err == nil {
		t.Error("the added foreign key accepted an orphan")
	}
}

// TestChangeAddCheck_MySQL adds qty > 0: refused naming the row it breaks,
// applied once it is fixed.
func TestChangeAddCheck_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mc", myShop{})
	myExec(t, db, "UPDATE `mc_widgets` SET qty = -1 WHERE id = 2")
	next := myShop{checks: map[string]int64{"pos": 0}}.at("mc", 2)
	myRefused(t, db, cfg, "mc", next, migrate.ErrCheckViolated, "(2)")
	myExec(t, db, "UPDATE `mc_widgets` SET qty = 7 WHERE id = 2")
	myApply(t, db, cfg, "mc", "", next, migrate.ChangeAddCheck)
	if got := myCheck(t, db, "mc_widgets", "mc_widgets_qty_pos"); got != "(`qty` > 0)" {
		t.Errorf("the check is %q", got)
	}
}

// TestChangeReplaceCheck_MySQL changes the check's predicate, DROP CHECK and
// ADD CONSTRAINT in one ALTER TABLE.
func TestChangeReplaceCheck_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mk", myShop{checks: map[string]int64{"pos": 0}})
	myApply(t, db, cfg, "mk", "", myShop{checks: map[string]int64{"pos": 1}}.at("mk", 2), migrate.ChangeReplaceCheck)
	if got := myCheck(t, db, "mk_widgets", "mk_widgets_qty_pos"); got != "(`qty` > 1)" {
		t.Errorf("the check is %q", got)
	}
}

// TestChangeRenameTable_MySQL renames widgets, whose rows orders references:
// MySQL carries the reference to the new name.
func TestChangeRenameTable_MySQL(t *testing.T) {
	db, cfg := myStart(t, "ma", myShop{orderFK: true})
	next := myShop{orderFK: true, widgets: "ma_gadgets", renames: []migrate.Rename{migrate.RenameTable(sqlb.Table{Name: "ma_gadgets"}, "ma_widgets")}}
	myApply(t, db, cfg, "ma", "ma_gadgets", next.at("ma", 2), migrate.ChangeRenameTable)
	if got := myForeignKey(t, db, "ma_orders", "ma_orders_widget_fk"); got != "ma_gadgets" {
		t.Errorf("orders references %q", got)
	}
}

// TestChangeRenameColumn_MySQL renames sku's old name, code, to sku.
func TestChangeRenameColumn_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mm", myShop{})
	myExec(t, db, "ALTER TABLE `mm_widgets` RENAME COLUMN sku TO code")
	next := myShop{renames: []migrate.Rename{migrate.RenameColumn(sqlb.Col[*string](widgetsT("mm"), "sku"), "code")}}
	myApply(t, db, cfg, "mm", "", next.at("mm", 2), migrate.ChangeRenameColumn)
	if got := myColumn(t, db, "mm_widgets", "sku"); got != "varchar(40) YES - utf8mb4_0900_ai_ci" {
		t.Errorf("sku is %q", got)
	}
}

// TestChangeRenameIndex_MySQL renames the index by RENAME INDEX.
func TestChangeRenameIndex_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mi", myShop{index: []string{"name"}})
	shop := myShop{index: []string{"name"}, indexName: "mi_widgets_by_label"}
	ix := mysql.CreateIndex(mysql.Index{Name: "mi_widgets_by_label"}, widgetsT("mi")).OnColumns(sqlb.Col[string](widgetsT("mi"), "name"))
	shop.renames = []migrate.Rename{migrate.RenameIndex(ix, "mi_widgets_by_name")}
	myApply(t, db, cfg, "mi", "", shop.at("mi", 2), migrate.ChangeRenameIndex)
	if myIndexColumns(t, db, "mi_widgets", "mi_widgets_by_name") != "" || myIndexColumns(t, db, "mi_widgets", "mi_widgets_by_label") != "name" {
		t.Error("the index was not renamed")
	}
}

// TestChangeRenameIndex_MySQLTableKeys renames an index and a unique key
// declared inside CREATE TABLE, each hint taking the declared key itself
// (mysql.TableIndex, mysql.Unique) as RenameIndex's NamedIndex: a key names
// its own table, so the hint is on the right table, and both go by RENAME
// INDEX.
func TestChangeRenameIndex_MySQLTableKeys(t *testing.T) {
	db, cfg := myStart(t, "mx", myShop{index: []string{"name"}, tableIndex: true, unique: "mx_widgets_sku_key"})
	w := widgetsT("mx")
	shop := myShop{index: []string{"name"}, tableIndex: true, indexName: "mx_widgets_by_label", unique: "mx_widgets_sku_uq"}
	shop.renames = []migrate.Rename{
		migrate.RenameIndex(mysql.TableIndex(mysql.Index{Name: "mx_widgets_by_label"}, sqlb.Col[string](w, "name")), "mx_widgets_by_name"),
		migrate.RenameIndex(mysql.Unique(mysql.TableConstraint{Table: w, Name: "mx_widgets_sku_uq"}, sqlb.Col[*string](w, "sku")), "mx_widgets_sku_key"),
	}
	myApply(t, db, cfg, "mx", "", shop.at("mx", 2), migrate.ChangeRenameIndex, migrate.ChangeRenameIndex)
	if myIndexColumns(t, db, "mx_widgets", "mx_widgets_by_name") != "" || myIndexColumns(t, db, "mx_widgets", "mx_widgets_by_label") != "name" {
		t.Error("the index was not renamed")
	}
	if myIndexColumns(t, db, "mx_widgets", "mx_widgets_sku_key") != "" || myIndexColumns(t, db, "mx_widgets", "mx_widgets_sku_uq") != "sku" {
		t.Error("the unique key was not renamed")
	}
}

// TestChangeRenameConstraint_MySQL renames a check and a foreign key, each by
// DROP and ADD in one ALTER TABLE; the foreign key's own index follows its
// name, so nothing is left undeclared.
func TestChangeRenameConstraint_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mo", myShop{orderFK: true, checks: map[string]int64{"pos": 0}})
	next := myShop{orderFK: true, fkName: "mo_orders_widget_ref", checks: map[string]int64{"positive": 0}, renames: []migrate.Rename{
		migrate.RenameConstraint(ddl.TableConstraint{Table: widgetsT("mo"), Name: "mo_widgets_qty_positive"}, "mo_widgets_qty_pos"),
		migrate.RenameConstraint(ddl.TableConstraint{Table: ordersT("mo"), Name: "mo_orders_widget_ref"}, "mo_orders_widget_fk"),
	}}
	res := myApply(t, db, cfg, "mo", "", next.at("mo", 2), migrate.ChangeRenameConstraint, migrate.ChangeRenameConstraint)
	if len(res.Findings) != 0 {
		t.Errorf("findings after the renames: %v", res.Findings)
	}
	if myCheck(t, db, "mo_widgets", "mo_widgets_qty_pos") != "" || myCheck(t, db, "mo_widgets", "mo_widgets_qty_positive") != "(`qty` > 0)" {
		t.Error("the check was not renamed")
	}
	if myForeignKey(t, db, "mo_orders", "mo_orders_widget_fk") != "" || myForeignKey(t, db, "mo_orders", "mo_orders_widget_ref") != "mo_widgets" {
		t.Error("the foreign key was not renamed")
	}
}

// TestChangeDropTable_MySQL drops two retired tables: mb_notes is refused
// while a view is on it, then dropped; mb_orders is refused while an
// undeclared table's foreign key references it, then dropped, child first.
func TestChangeDropTable_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mb", myShop{orderFK: true})
	cfg.AllowDrop = true
	myExec(t, db, "CREATE TABLE `mb_parts` (id BIGINT PRIMARY KEY, order_id BIGINT, CONSTRAINT mb_parts_order FOREIGN KEY (order_id) REFERENCES `mb_orders` (id))",
		"CREATE TABLE `mb_notes` (id BIGINT PRIMARY KEY)", "INSERT INTO `mb_notes` VALUES (1)",
		"CREATE VIEW `mb_view` AS SELECT id FROM `mb_notes`")
	c := myShop{orderFK: true, retired: []migrate.Retirement{migrate.RetireTable(sqlb.Table{Name: "mb_notes"}), migrate.RetireTable(ordersT("mb"))}}.at("mb", 2)
	c.Tables = c.Tables[:1]
	e := autoEngines()[render.DialectMySQL]
	if _, err := migrate.Auto(context.Background(), db, cfg, c); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "mb_view") || !strings.Contains(err.Error(), "mb_parts_order") {
		t.Fatalf("want the drops refused naming the view and the foreign key, got %v", err)
	}
	if !tableExists(t, e, db, "mb_notes") || !tableExists(t, e, db, "mb_orders") {
		t.Fatal("a refused drop dropped a table")
	}
	myExec(t, db, "DROP VIEW `mb_view`", "DROP TABLE `mb_parts`")
	myApplyDrop(t, db, cfg, c, migrate.ChangeDropTable, migrate.ChangeDropTable)
	if tableExists(t, e, db, "mb_orders") || tableExists(t, e, db, "mb_notes") {
		t.Error("a retired table is still there")
	}
}

// myApplyDrop runs c, which retires what the database still has, and
// requires the drops want and a second run applying nothing.
func myApplyDrop(t *testing.T, db *sql.DB, cfg migrate.Config, c migrate.Contribution, want ...migrate.ChangeKind) migrate.Result {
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

// TestChangeDropColumn_MySQL drops the retired qty: refused while a view is
// on the table, since MySQL does not say which columns a view uses and the
// drop would leave it broken, and while an index nobody retired uses it,
// which MySQL would narrow without a word; dropped once both are gone.
func TestChangeDropColumn_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mp", myShop{})
	cfg.AllowDrop = true
	myExec(t, db, "CREATE VIEW `mp_view` AS SELECT id, name FROM `mp_widgets`", "CREATE INDEX `mp_by_name_qty` ON `mp_widgets` (name, qty)")
	next := myShop{noQty: true, retired: []migrate.Retirement{migrate.RetireColumn(widgetsT("mp"), "qty")}}.at("mp", 2)
	if _, err := migrate.Auto(context.Background(), db, cfg, next); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "mp_view") || !strings.Contains(err.Error(), "mp_by_name_qty") {
		t.Fatalf("want the drop refused naming the view and the index, got %v", err)
	}
	myExec(t, db, "DROP VIEW `mp_view`", "DROP INDEX `mp_by_name_qty` ON `mp_widgets`")
	myApplyDrop(t, db, cfg, next, migrate.ChangeDropColumn)
	if got := myColumn(t, db, "mp_widgets", "qty"); got != "" {
		t.Errorf("qty is still there: %q", got)
	}
	myIntact(t, db, "mp", "")
}

// TestChangeDropIndex_MySQL drops a retired index.
func TestChangeDropIndex_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mj", myShop{index: []string{"name"}})
	cfg.AllowDrop = true
	next := myShop{retired: []migrate.Retirement{migrate.RetireIndex(widgetsT("mj"), "mj_widgets_by_name")}}.at("mj", 2)
	myApplyDrop(t, db, cfg, next, migrate.ChangeDropIndex)
	if got := myIndexColumns(t, db, "mj_widgets", "mj_widgets_by_name"); got != "" {
		t.Errorf("the index is still there, on %q", got)
	}
	myIntact(t, db, "mj", "")
}

// TestChangeDropConstraint_MySQL drops a retired check and a retired foreign
// key, the key with the index MySQL made for it, so no undeclared index is
// left to report.
func TestChangeDropConstraint_MySQL(t *testing.T) {
	db, cfg := myStart(t, "mq", myShop{orderFK: true, checks: map[string]int64{"pos": 0}})
	cfg.AllowDrop = true
	next := myShop{retired: []migrate.Retirement{
		migrate.RetireConstraint(ddl.TableConstraint{Table: widgetsT("mq"), Name: "mq_widgets_qty_pos"}),
		migrate.RetireConstraint(ddl.TableConstraint{Table: ordersT("mq"), Name: "mq_orders_widget_fk"}),
	}}.at("mq", 2)
	res := myApplyDrop(t, db, cfg, next, migrate.ChangeDropConstraint, migrate.ChangeDropConstraint)
	if myCheck(t, db, "mq_widgets", "mq_widgets_qty_pos") != "" || myForeignKey(t, db, "mq_orders", "mq_orders_widget_fk") != "" {
		t.Error("a retired constraint is still there")
	}
	if got := myIndexColumns(t, db, "mq_orders", "mq_orders_widget_fk"); got != "" {
		t.Errorf("the foreign key's index is still there, on %q", got)
	}
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" || len(res.Findings) != 0 {
		t.Errorf("after the drops: plan\n%s findings %v", text, res.Findings)
	}
	myIntact(t, db, "mq", "")
}

// TestModify_MySQLRefusesAnAttributeNoDefinitionModels refuses a MODIFY
// COLUMN of a column the catalogue shows with ON UPDATE CURRENT_TIMESTAMP,
// which restating it from its declaration would drop, naming the attribute,
// and changes nothing.
func TestModify_MySQLRefusesAnAttributeNoDefinitionModels(t *testing.T) {
	db, cfg := myStart(t, "mu", myShop{})
	myExec(t, db, "UPDATE `mu_widgets` SET sku = NULL", "ALTER TABLE `mu_widgets` MODIFY sku TIMESTAMP NULL ON UPDATE CURRENT_TIMESTAMP")
	// The owner adopts sku as the database has it first, so the second
	// generation is a change of a declared column.
	if _, err := migrate.Auto(context.Background(), db, cfg, myShop{skuType: "TIMESTAMP"}.at("mu", 2)); err != nil {
		t.Fatal(err)
	}
	next := myShop{skuType: "TIMESTAMP", skuNotNull: true}.at("mu", 3)
	myExec(t, db, "UPDATE `mu_widgets` SET sku = '2026-01-02 03:04:05'")
	myRefused(t, db, cfg, "mu", next, migrate.ErrRefused, "on update CURRENT_TIMESTAMP")
}

// TestChanges_MySQLAreSafeToRepeatAfterACrash runs a plan of five changes,
// each a DDL statement MySQL commits on its own, with every change row's
// insert failing, as a process dying between a change and its row would
// leave it: each start makes the next change and fails on its row, and the
// next start plans from the catalogue, finds that change made, and goes on,
// so five starts make the five changes and the sixth writes only the state.
// Then the plan is empty, and the catalogue holds every change.
func TestChanges_MySQLAreSafeToRepeatAfterACrash(t *testing.T) {
	db, cfg := myStart(t, "mz", myShop{index: []string{"name"}})
	db.SetMaxOpenConns(4)
	if _, err := db.Exec("CREATE TRIGGER `mz_ledger_crash` BEFORE INSERT ON `mz_ledger` FOR EACH ROW " +
		"BEGIN IF NEW.`kind` = 'change' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'injected crash before the ledger row'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	heal := func() { _, _ = db.Exec("DROP TRIGGER IF EXISTS `mz_ledger_crash`") }
	t.Cleanup(heal)
	next := myShop{index: []string{"name", "sku"}, skuNotNull: true, skuDefault: ptr("none"), checks: map[string]int64{"pos": 0}, orderFK: true, qtyType: "BIGINT"}.at("mz", 2)
	crashes := 0
	for ; crashes < 10; crashes++ {
		_, err := migrate.Auto(context.Background(), db, cfg, next)
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "injected crash") {
			t.Fatalf("start %d: %v", crashes+1, err)
		}
	}
	if crashes != 5 {
		t.Errorf("%d starts crashed, want one per change, 5", crashes)
	}
	heal()
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
	myIntact(t, db, "mz", "")
	if got := myIndexColumns(t, db, "mz_widgets", "mz_widgets_by_name"); got != "name,sku" {
		t.Errorf("the index is on %q", got)
	}
	if got := myColumn(t, db, "mz_widgets", "sku"); got != "varchar(40) NO none utf8mb4_0900_ai_ci" {
		t.Errorf("sku is %q", got)
	}
	if got := myColumn(t, db, "mz_widgets", "qty"); got != "bigint YES - -" {
		t.Errorf("qty is %q", got)
	}
	if myCheck(t, db, "mz_widgets", "mz_widgets_qty_pos") == "" || myForeignKey(t, db, "mz_orders", "mz_orders_widget_fk") != "mz_widgets" {
		t.Error("the check or the foreign key is missing")
	}
}
