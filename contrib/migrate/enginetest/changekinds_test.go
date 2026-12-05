package enginetest

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// One engine case per change kind and engine, named TestChange<Kind>_<Engine>,
// which contrib/migrate's TestChangeKinds_HaveEngineCases requires of every
// kind the planner makes. Each runs the change through Auto on a table that
// holds rows, reads the result back with the engine's catalogue through SQL
// of its own, checks the rows are intact, and requires an empty plan
// afterwards.

// TestChangeCreateTable_Postgres creates a table on Postgres.
func TestChangeCreateTable_Postgres(t *testing.T) {
	changeCreateTable(t, autoEngines()[render.DialectPostgres])
}

// TestChangeCreateTable_SQLite creates a table on SQLite.
func TestChangeCreateTable_SQLite(t *testing.T) {
	changeCreateTable(t, autoEngines()[render.DialectSQLite])
}

// TestChangeCreateTable_MySQL creates a table on MySQL.
func TestChangeCreateTable_MySQL(t *testing.T) {
	changeCreateTable(t, autoEngines()[render.DialectMySQL])
}

// changeCreateTable runs widgets, then gives it rows, then runs a release
// that adds the orders owner: orders is created with its foreign key, as
// CREATE TABLE's own Build writes it, and the widgets rows are untouched.
func changeCreateTable(t *testing.T, e autoEngine) {
	db := freshAutoDB(t, e, "kc")
	ctx := context.Background()
	cfg := autoConfig(e, "kc")
	if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "kc", 1)); err != nil {
		t.Fatal(err)
	}
	seedWidgets(t, e, db, "kc")
	res, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "kc", 1), ordersAt(e, "kc"))
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeCreateTable || res.Applied[0].Object != `table "kc_orders"` {
		t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
	}
	if got := columnShape(t, e, db, "kc_orders", "widget_id"); got != "not null none" {
		t.Errorf("kc_orders.widget_id is %q, want not null with no default", got)
	}
	if got := foreignKeyTarget(t, e, db, "kc_orders"); got != "kc_widgets" {
		t.Errorf("kc_orders references %q, want kc_widgets", got)
	}
	widgetsIntact(t, e, db, "kc")
	if text := planText(t, db, cfg, widgetsAt(e, "kc", 1), ordersAt(e, "kc")); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
}

// TestChangeAddColumn_Postgres adds columns on Postgres.
func TestChangeAddColumn_Postgres(t *testing.T) {
	changeAddColumn(t, autoEngines()[render.DialectPostgres])
}

// TestChangeAddColumn_SQLite adds columns on SQLite.
func TestChangeAddColumn_SQLite(t *testing.T) {
	changeAddColumn(t, autoEngines()[render.DialectSQLite])
}

// TestChangeAddColumn_MySQL adds columns on MySQL.
func TestChangeAddColumn_MySQL(t *testing.T) {
	changeAddColumn(t, autoEngines()[render.DialectMySQL])
}

// changeAddColumn runs widgets, gives it rows, then runs generation 2, which
// adds a nullable color and a NOT NULL qty with a default: both are added,
// color holds NULL and qty its default in the rows already there, and the
// rows are otherwise untouched.
func changeAddColumn(t *testing.T, e autoEngine) {
	db := freshAutoDB(t, e, "ka")
	ctx := context.Background()
	cfg := autoConfig(e, "ka")
	if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "ka", 1)); err != nil {
		t.Fatal(err)
	}
	seedWidgets(t, e, db, "ka")
	qty := ddl.Column(sqlb.Col[int64](widgetsT("ka"), "qty")).Default(0)
	next := widgetsAt(e, "ka", 2, colorColumn("ka"), qty)
	res, err := migrate.Auto(ctx, db, cfg, next)
	if err != nil || len(res.Applied) != 2 {
		t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
	}
	for _, c := range res.Applied {
		if c.Kind != migrate.ChangeAddColumn || c.Rewrites {
			t.Errorf("%s: kind %s, rewrites %v; want add column, in place", c.Object, c.Kind, c.Rewrites)
		}
	}
	if got := columnShape(t, e, db, "ka_widgets", "color"); got != "nullable none" {
		t.Errorf("ka_widgets.color is %q, want nullable with no default", got)
	}
	if got := columnShape(t, e, db, "ka_widgets", "qty"); !strings.HasPrefix(got, "not null ") || !strings.Contains(got, "0") {
		t.Errorf("ka_widgets.qty is %q, want not null with the default 0", got)
	}
	var filled int
	q := "SELECT count(*) FROM " + e.d.QuoteIdent("ka_widgets") + " WHERE " + e.d.QuoteIdent("color") + " IS NULL AND " + e.d.QuoteIdent("qty") + " = 0"
	if err := db.QueryRow(q).Scan(&filled); err != nil {
		t.Fatal(err)
	}
	if filled != 2 {
		t.Errorf("%d of the 2 rows hold NULL and the default in the new columns", filled)
	}
	widgetsIntact(t, e, db, "ka")
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
}

// seedWidgets gives prefix's widgets two rows.
func seedWidgets(t *testing.T, e autoEngine, db *sql.DB, prefix string) {
	t.Helper()
	if _, err := db.Exec("INSERT INTO " + e.d.QuoteIdent(prefix+"_widgets") + " (id, name) VALUES (1, 'bolt'), (2, 'nut')"); err != nil {
		t.Fatal(err)
	}
}

// widgetsIntact fails unless prefix's widgets still hold the two rows
// seedWidgets wrote.
func widgetsIntact(t *testing.T, e autoEngine, db *sql.DB, prefix string) {
	t.Helper()
	rows, err := db.Query("SELECT id, name FROM " + e.d.QuoteIdent(prefix+"_widgets") + " ORDER BY id")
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
}

// foreignKeyTarget is the table table's one foreign key references, from
// the engine's catalogue.
func foreignKeyTarget(t *testing.T, e autoEngine, db *sql.DB, table string) string {
	t.Helper()
	var q string
	switch e.name {
	case render.DialectPostgres:
		q = "SELECT confrelid::regclass::text FROM pg_constraint WHERE conrelid = to_regclass($1) AND contype = 'f'"
	case render.DialectMySQL:
		q = "SELECT referenced_table_name FROM information_schema.referential_constraints WHERE constraint_schema = DATABASE() AND table_name = ?"
	default:
		q = "SELECT \"table\" FROM pragma_foreign_key_list(?)"
	}
	var target string
	if err := db.QueryRow(q, table).Scan(&target); err != nil {
		t.Fatal(err)
	}
	return target
}
