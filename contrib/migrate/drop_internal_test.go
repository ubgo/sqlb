package migrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

// dropShop is a snapshot of an old database: widgets with a retired column
// legacy (with an index on it and a check using it), a retired unique index
// widgets_by_sku and a retired plain index widgets_by_color, and the retired
// tables old_items and old_orders, which references it, so old_orders must
// go first.
func dropShop() catalog.Snapshot {
	return catalog.Snapshot{DefaultSchema: "public", Tables: map[string]catalog.Table{
		"widgets": {
			Schema: "public", Name: "widgets", EstimatedRows: 42,
			Columns:    []catalog.Column{{Name: "id"}, {Name: "sku"}, {Name: "legacy"}, {Name: "color"}},
			PrimaryKey: []string{"id"},
			Indexes: []schema.Index{
				{Name: "widgets_by_color", Columns: []string{"color"}},
				{Name: "widgets_by_legacy", Columns: []string{"legacy"}},
				{Name: "widgets_by_sku", Columns: []string{"sku"}, Unique: true},
			},
			Checks: []schema.Check{{Name: "widgets_legacy_ck", Expr: "(legacy <> '')"}},
			Dependents: []catalog.Dependent{
				{Column: "id", Kind: catalog.DependentIndex, Table: "public.widgets", Name: "widgets_pkey"},
				{Column: "legacy", Kind: catalog.DependentCheck, Table: "public.widgets", Name: "widgets_legacy_ck"},
				{Column: "legacy", Kind: catalog.DependentIndex, Table: "public.widgets", Name: "widgets_by_legacy"},
				{Column: "sku", Kind: catalog.DependentIndex, Table: "public.widgets", Name: "widgets_by_sku"},
			},
		},
		"old_items": {
			Schema: "public", Name: "old_items", EstimatedRows: -1,
			Columns:    []catalog.Column{{Name: "id"}},
			PrimaryKey: []string{"id"},
			Dependents: []catalog.Dependent{
				{Column: "id", Kind: catalog.DependentIndex, Table: "public.old_items", Name: "old_items_pkey"},
				{Column: "id", Kind: catalog.DependentForeignKey, Table: "public.old_orders", Name: "old_orders_widget_fk"},
			},
		},
		"old_orders": {
			Schema: "public", Name: "old_orders", EstimatedRows: 7,
			Columns:     []catalog.Column{{Name: "id"}, {Name: "widget_id"}},
			PrimaryKey:  []string{"id"},
			ForeignKeys: []schema.ForeignKey{{Name: "old_orders_widget_fk", Columns: []string{"widget_id"}, RefTable: "public.old_items", RefColumns: []string{"id"}}},
			Dependents: []catalog.Dependent{
				{Column: "id", Kind: catalog.DependentIndex, Table: "public.old_orders", Name: "old_orders_pkey"},
				{Column: "widget_id", Kind: catalog.DependentForeignKey, Table: "public.old_orders", Name: "old_orders_widget_fk"},
			},
		},
	}}
}

// target is a drop target of acme/shop at generation 3.
func target(kind ChangeKind, table, name string) dropTarget {
	r := Retirement{table: sqlb.Table{Name: table}, name: name}
	for k, ck := range dropKinds {
		if ck == kind {
			r.kind = k
		}
	}
	return dropTarget{owner: "acme/shop", generation: 3, kind: kind, table: r.table, name: name, path: retirementPath(r)}
}

// dropText is planDrops's changes and findings, one line each, as the tests
// compare them.
func dropText(changes []change, findings []Finding) string {
	var b strings.Builder
	for _, c := range changes {
		fmt.Fprintf(&b, "%s [%s] %s: %s\n", c.path, c.effect, c.detail, strings.Join(c.script.SQL(), "; "))
		if !c.script.Transactional() {
			b.WriteString("  alone, outside a transaction\n")
		}
	}
	for _, f := range findings {
		fmt.Fprintf(&b, "%s\n", f)
	}
	return b.String()
}

// TestPlanDrops_OrderAndStatements drops every kind: the constraint first,
// then the indexes, the column (its index and check retired with it, so
// neither refuses), then the tables, the child before the parent it
// references, though the parent sorts first by name. Each is breaking, never
// CASCADE, and a table or column says its estimated rows.
func TestPlanDrops_OrderAndStatements(t *testing.T) {
	targets := []dropTarget{
		target(ChangeDropTable, "old_items", "old_items"),
		target(ChangeDropTable, "old_orders", "old_orders"),
		target(ChangeDropColumn, "widgets", "legacy"),
		target(ChangeDropIndex, "widgets", "widgets_by_legacy"),
		target(ChangeDropIndex, "widgets", "widgets_by_color"),
		target(ChangeDropConstraint, "widgets", "widgets_legacy_ck"),
	}
	changes, findings := planDrops(pg.Dialect{}, targets, dropShop())
	want := `table "widgets" constraint "widgets_legacy_ck" [breaking] drop constraint, retired check: ALTER TABLE "widgets" DROP CONSTRAINT "widgets_legacy_ck"
table "widgets" index "widgets_by_color" [breaking] drop index, retired: DROP INDEX "widgets_by_color"
table "widgets" index "widgets_by_legacy" [breaking] drop index, retired: DROP INDEX "widgets_by_legacy"
table "widgets" column "legacy" [breaking] drop column, retired; the table holds about 42 rows, estimated: ALTER TABLE "widgets" DROP COLUMN "legacy"
table "old_orders" [breaking] drop table, retired; about 7 rows, estimated: DROP TABLE "old_orders"
table "old_items" [breaking] drop table, retired; no row estimate, the table was never analysed: DROP TABLE "old_items"
`
	if got := dropText(changes, findings); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	for _, c := range changes {
		if strings.Contains(strings.ToUpper(strings.Join(c.script.SQL(), " ")), "CASCADE") {
			t.Errorf("%s cascades", c.path)
		}
	}
}

// TestPlanDrops_RefusedWhileSomethingDependsOnIt refuses, naming each
// dependent: a column used by an index and a check nobody retired; a table a
// view and an undeclared table's foreign key use; a unique index another
// table's foreign key references. The plain index beside them drops, since
// nothing depends on one; the caller runs no drop when any is refused.
func TestPlanDrops_RefusedWhileSomethingDependsOnIt(t *testing.T) {
	live := dropShop()
	w := live.Tables["widgets"]
	w.Dependents = append(w.Dependents,
		catalog.Dependent{Column: "legacy", Kind: catalog.DependentView, Table: "reports.widget_legacy", Name: "widget_legacy"},
		catalog.Dependent{Column: "sku", Kind: catalog.DependentForeignKey, Table: "public.labels", Name: "labels_sku_fk"})
	live.Tables["widgets"] = w
	targets := []dropTarget{
		target(ChangeDropColumn, "widgets", "legacy"),
		target(ChangeDropIndex, "widgets", "widgets_by_sku"),
		target(ChangeDropIndex, "widgets", "widgets_by_color"),
		target(ChangeDropTable, "old_items", "old_items"),
	}
	changes, findings := planDrops(pg.Dialect{}, targets, live)
	want := `table "widgets" index "widgets_by_color" [breaking] drop index, retired: DROP INDEX "widgets_by_color"
refused acme/shop: table "widgets" index "widgets_by_sku": drop index: foreign key "labels_sku_fk" on public.labels depends on it, and a drop never cascades; retire that too, or remove it first
refused acme/shop: table "widgets" column "legacy": drop column: check "widgets_legacy_ck" on public.widgets, index "widgets_by_legacy" on public.widgets, view reports.widget_legacy depends on it, and a drop never cascades; retire that too, or remove it first
refused acme/shop: table "old_items": drop table: foreign key "old_orders_widget_fk" on public.old_orders depends on it, and a drop never cascades; retire that too, or remove it first
`
	if got := dropText(changes, findings); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	err := refusedDrops(findings)
	if !errors.Is(err, ErrRefused) || !strings.HasPrefix(err.Error(), "migrate: refused, nothing dropped:\n  acme/shop: table \"widgets\" index \"widgets_by_sku\": drop index:") {
		t.Errorf("the phase's error: %v", err)
	}
}

// TestPlanDrops_AFKBetweenRetiredObjectsDoesNotRefuse drops a unique index
// whose only incoming key is a retired constraint, which drops first, and a
// table whose only foreign key is its own: neither is a dependent once the
// drops before it are counted.
func TestPlanDrops_AFKBetweenRetiredObjectsDoesNotRefuse(t *testing.T) {
	live := dropShop()
	w := live.Tables["widgets"]
	w.Dependents = append(w.Dependents, catalog.Dependent{Column: "sku", Kind: catalog.DependentForeignKey, Table: "public.old_orders", Name: "old_orders_sku_fk"})
	live.Tables["widgets"] = w
	o := live.Tables["old_orders"]
	o.ForeignKeys = append(o.ForeignKeys, schema.ForeignKey{Name: "old_orders_sku_fk", Columns: []string{"sku"}, RefTable: "public.widgets", RefColumns: []string{"sku"}})
	live.Tables["old_orders"] = o
	changes, findings := planDrops(pg.Dialect{}, []dropTarget{
		target(ChangeDropIndex, "widgets", "widgets_by_sku"),
		target(ChangeDropConstraint, "old_orders", "old_orders_sku_fk"),
		target(ChangeDropTable, "old_orders", "old_orders"),
	}, live)
	if len(findings) != 0 || len(changes) != 3 || changes[0].changeKind != ChangeDropConstraint {
		t.Errorf("want the key, the index, then the table dropped:\n%s", dropText(changes, findings))
	}
}

// TestPlanDrops_NothingForWhatIsAbsent finds nothing to do for retired
// objects the database does not have: a table, a column, an index and a
// constraint, the last on a table it does not have either.
func TestPlanDrops_NothingForWhatIsAbsent(t *testing.T) {
	changes, findings := planDrops(pg.Dialect{}, []dropTarget{
		target(ChangeDropTable, "gone", "gone"),
		target(ChangeDropColumn, "widgets", "gone"),
		target(ChangeDropIndex, "widgets", "gone"),
		target(ChangeDropConstraint, "widgets", "gone"),
		target(ChangeDropConstraint, "gone", "gone_ck"),
	}, dropShop())
	if len(changes)+len(findings) != 0 {
		t.Errorf("want nothing:\n%s", dropText(changes, findings))
	}
}

// TestPlanDrops_Concurrently drops an index retired with Concurrently by
// DROP INDEX CONCURRENTLY, outside a transaction, which the runner runs alone
// on Config.Direct.
func TestPlanDrops_Concurrently(t *testing.T) {
	c := target(ChangeDropIndex, "widgets", "widgets_by_color")
	c.concurrently = true
	changes, findings := planDrops(pg.Dialect{}, []dropTarget{c}, dropShop())
	want := `table "widgets" index "widgets_by_color" [breaking] drop index, concurrently, retired: DROP INDEX CONCURRENTLY "widgets_by_color"
  alone, outside a transaction
`
	if got := dropText(changes, findings); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// TestPlanDrops_MySQL drops every kind on MySQL, in the same order as on
// Postgres, each by MySQL's own statement: DROP CHECK for a check, DROP
// FOREIGN KEY with the index MySQL made for the key in one ALTER TABLE,
// DROP INDEX ... ON its table, never CASCADE. A view on the table, which
// MySQL's catalogue names without its columns, refuses the drop of any
// column of it, naming the view.
func TestPlanDrops_MySQL(t *testing.T) {
	live := dropShop()
	orders := live.Tables["old_orders"]
	orders.Indexes = []schema.Index{{Name: "old_orders_widget_fk", Columns: []string{"widget_id"}}}
	live.Tables["old_orders"] = orders
	targets := []dropTarget{
		target(ChangeDropConstraint, "old_orders", "old_orders_widget_fk"),
		target(ChangeDropColumn, "widgets", "legacy"),
		target(ChangeDropIndex, "widgets", "widgets_by_legacy"),
		target(ChangeDropConstraint, "widgets", "widgets_legacy_ck"),
		target(ChangeDropTable, "old_items", "old_items"),
	}
	changes, findings := planDrops(mysql.Dialect{}, targets, live)
	want := "table \"old_orders\" constraint \"old_orders_widget_fk\" [breaking] drop constraint with the index MySQL made for it, retired foreign key: ALTER TABLE `old_orders` DROP FOREIGN KEY `old_orders_widget_fk`, DROP INDEX `old_orders_widget_fk`\n" +
		"table \"widgets\" constraint \"widgets_legacy_ck\" [breaking] drop constraint, retired check: ALTER TABLE `widgets` DROP CHECK `widgets_legacy_ck`\n" +
		"table \"widgets\" index \"widgets_by_legacy\" [breaking] drop index, retired: DROP INDEX `widgets_by_legacy` ON `widgets`\n" +
		"table \"widgets\" column \"legacy\" [breaking] drop column, retired; the table holds about 42 rows, estimated: ALTER TABLE `widgets` DROP COLUMN `legacy`\n" +
		"table \"old_items\" [breaking] drop table, retired; no row estimate, the table was never analysed: DROP TABLE `old_items`\n"
	if got := dropText(changes, findings); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	w := live.Tables["widgets"]
	w.Dependents = append(slices.Clone(w.Dependents), catalog.Dependent{Kind: catalog.DependentView, Table: "public.widget_names", Name: "widget_names"})
	live.Tables["widgets"] = w
	_, findings = planDrops(mysql.Dialect{}, []dropTarget{target(ChangeDropColumn, "widgets", "color")}, live)
	if len(findings) != 1 || !strings.Contains(findings[0].Message, "view public.widget_names") {
		t.Errorf("a column of a table a view is on: %v, want the drop refused naming the view", findings)
	}
	_, findings = planDrops(pg.Dialect{}, []dropTarget{target(ChangeDropColumn, "widgets", "color")}, live)
	if len(findings) != 0 {
		t.Errorf("on Postgres a view on the table as a whole does not refuse a column's drop: %v", findings)
	}
}

// TestRetiredTargets lists every retirement once, by its path, an index
// retired twice dropped concurrently when either says so, in the owners'
// order.
func TestRetiredTargets(t *testing.T) {
	widgets := sqlb.Table{Name: "widgets"}
	got := retiredTargets([]owned{
		{c: Contribution{Owner: "acme/a", Generation: 2, Retired: []Retirement{RetireTable(sqlb.Table{Schema: "app", Name: "old"}), RetireIndex(widgets, "w_ix")}}},
		{c: Contribution{Owner: "acme/b", Generation: 1, Retired: []Retirement{RetireIndex(widgets, "w_ix").Concurrently(), RetireColumn(widgets, "c")}}},
	})
	var lines []string
	for _, d := range got {
		lines = append(lines, fmt.Sprintf("%s %d %s %s %t", d.owner, d.generation, d.kind, d.path, d.concurrently))
	}
	want := []string{
		`acme/a 2 drop table schema "app" table "old" false`,
		`acme/a 2 drop index table "widgets" index "w_ix" true`,
		`acme/b 1 drop column table "widgets" column "c" false`,
	}
	if !slices.Equal(lines, want) {
		t.Errorf("got %q\nwant %q", lines, want)
	}
	if got := dropTables(got); !slices.Equal(got, []string{"app.old", "widgets"}) {
		t.Errorf("dropTables: %q", got)
	}
}

// TestPlanDrops_SQLiteColumnInUseNeedsTheDeclaration drops a column on
// SQLite: one an index and a check use is dropped only by rebuilding the
// table from its declaration, refused without one, and a column nothing uses
// by DROP COLUMN.
func TestPlanDrops_SQLiteColumnInUseNeedsTheDeclaration(t *testing.T) {
	live := dropShop()
	// SQLite's catalogue reads no dependents.
	lt := live.Tables["widgets"]
	lt.Dependents = nil
	live.Tables["widgets"] = lt
	changes, findings := planDrops(sqlite.Dialect{}, []dropTarget{target(ChangeDropColumn, "widgets", "legacy")}, live)
	if len(changes) != 0 || len(findings) != 1 || !strings.Contains(findings[0].Message, "sqlite.CreateTable builder") {
		t.Errorf("want one refusal asking for the declaration:\n%s", dropText(changes, findings))
	}
	lt.Columns = append(lt.Columns, catalog.Column{Name: "spare", Type: "text", Nullable: true})
	live.Tables["widgets"] = lt
	changes, findings = planDrops(sqlite.Dialect{}, []dropTarget{target(ChangeDropColumn, "widgets", "spare")}, live)
	if len(findings) != 0 || len(changes) != 1 || changes[0].rebuild != nil || !strings.Contains(changes[0].script[0].SQL, `DROP COLUMN "spare"`) {
		t.Errorf("want one plain DROP COLUMN:\n%s", dropText(changes, findings))
	}
}
