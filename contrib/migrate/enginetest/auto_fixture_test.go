package enginetest

import (
	"bytes"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The fixture Auto's engine tests share: two owners on each engine, widgets
// (acme/widgets: a key, a name and an index on it) and orders (acme/orders,
// referencing widgets), each test's tables, ledger and lock under a prefix of
// its own so tests on one server never see each other's.

// autoEngine is one engine Auto runs on.
type autoEngine struct {
	// name is the engine as render.DialectName reports it.
	name string
	// d is the engine package's dialect, which its CREATE TABLE builders are
	// written for and a run's Config names.
	d    render.Dialect
	open func(t *testing.T) *sql.DB
	// widgets is prefix_widgets with the extra columns a release adds.
	widgets func(prefix string, extra ...ddl.ColumnSpec) migrate.Table
	// orders is prefix_orders, referencing prefix_widgets.
	orders func(prefix string) migrate.Table
}

// widgetsT and ordersT are the fixture's tables under prefix.
func widgetsT(prefix string) sqlb.Table { return sqlb.Table{Name: prefix + "_widgets"} }
func ordersT(prefix string) sqlb.Table  { return sqlb.Table{Name: prefix + "_orders"} }

// autoEngines is every engine Auto runs on; Postgres and MySQL skip loudly
// without their DSN.
func autoEngines() map[string]autoEngine {
	return map[string]autoEngine{
		render.DialectPostgres: {
			name: render.DialectPostgres, d: pg.Dialect{},
			open: func(t *testing.T) *sql.DB { return openEnv(t, "pgx", "SQLB_PG_DSN") },
			widgets: func(prefix string, extra ...ddl.ColumnSpec) migrate.Table {
				w := widgetsT(prefix)
				id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
				return pg.CreateTable(w).Columns(append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name)}, extra...)).Clause(pg.PrimaryKey(id)).
					Index(pg.CreateIndex(pg.Index{Name: prefix + "_widgets_by_name"}, w).OnColumns(name))
			},
			orders: func(prefix string) migrate.Table {
				o := ordersT(prefix)
				id, widget := sqlb.Col[int64](o, "id"), sqlb.Col[int64](o, "widget_id")
				return pg.CreateTable(o).Column(ddl.Column(id), ddl.Column(widget)).
					Clause(pg.PrimaryKey(id), pg.ForeignKey(ddl.TableConstraint{Table: o, Name: prefix + "_orders_widget_fk"}, pg.RefPair(widget, sqlb.Col[int64](widgetsT(prefix), "id"))))
			},
		},
		render.DialectSQLite: {
			name: render.DialectSQLite, d: sqliteddl.Dialect{},
			open: sqliteFile,
			widgets: func(prefix string, extra ...ddl.ColumnSpec) migrate.Table {
				w := widgetsT(prefix)
				id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
				return sqliteddl.CreateTable(w).Columns(append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name)}, extra...)).Clause(sqliteddl.PrimaryKey(id)).
					Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: prefix + "_widgets_by_name"}, w).OnColumns(name))
			},
			orders: func(prefix string) migrate.Table {
				o := ordersT(prefix)
				id, widget := sqlb.Col[int64](o, "id"), sqlb.Col[int64](o, "widget_id")
				return sqliteddl.CreateTable(o).Column(ddl.Column(id), ddl.Column(widget)).
					Clause(sqliteddl.PrimaryKey(id), sqliteddl.ForeignKey(ddl.TableConstraint{Table: o, Name: prefix + "_orders_widget_fk"}, sqliteddl.RefPair(widget, sqlb.Col[int64](widgetsT(prefix), "id"))))
			},
		},
		render.DialectMySQL: {
			name: render.DialectMySQL, d: mysql.Dialect{},
			open: func(t *testing.T) *sql.DB { return openEnv(t, "mysql", "SQLB_MYSQL_DSN") },
			widgets: func(prefix string, extra ...ddl.ColumnSpec) migrate.Table {
				w := widgetsT(prefix)
				id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
				return mysql.CreateTable(w).Columns(append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))}, extra...)).Clause(mysql.PrimaryKey(id)).
					Index(mysql.CreateIndex(mysql.Index{Name: prefix + "_widgets_by_name"}, w).OnColumns(name))
			},
			orders: func(prefix string) migrate.Table {
				o := ordersT(prefix)
				id, widget := sqlb.Col[int64](o, "id"), sqlb.Col[int64](o, "widget_id")
				return mysql.CreateTable(o).Column(ddl.Column(id), ddl.Column(widget)).
					Clause(mysql.PrimaryKey(id), mysql.ForeignKey(ddl.TableConstraint{Table: o, Name: prefix + "_orders_widget_fk"}, mysql.RefPair(widget, sqlb.Col[int64](widgetsT(prefix), "id"))))
			},
		},
	}
}

// eachAutoEngine runs fn on every engine as a subtest, on a database with
// none of prefix's tables, which are dropped again when the test ends.
func eachAutoEngine(t *testing.T, prefix string, fn func(t *testing.T, e autoEngine, db *sql.DB)) {
	engines := autoEngines()
	for _, name := range slices.Sorted(maps.Keys(engines)) {
		t.Run(name, func(t *testing.T) {
			e := engines[name]
			fn(t, e, freshAutoDB(t, e, prefix))
		})
	}
}

// freshAutoDB opens e's database with none of prefix's tables, and drops
// them again when the test ends.
func freshAutoDB(t *testing.T, e autoEngine, prefix string) *sql.DB {
	t.Helper()
	db := e.open(t)
	drop := func() {
		for _, table := range []string{"_orders", "_widgets", "_notes", "_ledger", "_ledger_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(prefix+table))
		}
	}
	drop()
	t.Cleanup(drop)
	return db
}

// fixedClock is the time every ledger row of these tests records.
func fixedClock() time.Time { return time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC) }

// autoConfig is a run on e under prefix's ledger, with a fixed clock.
func autoConfig(e autoEngine, prefix string) migrate.Config {
	return migrate.Config{Dialect: e.d, Ledger: migrate.LedgerConfig{Table: prefix + "_ledger"}, Clock: fixedClock}
}

// widgetsAt is the widgets owner at generation gen, with the extra columns
// that generation declares.
func widgetsAt(e autoEngine, prefix string, gen int, extra ...ddl.ColumnSpec) migrate.Contribution {
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{e.widgets(prefix, extra...)}}
}

// ordersAt is the orders owner at generation 1.
func ordersAt(e autoEngine, prefix string) migrate.Contribution {
	return migrate.Contribution{Owner: "acme/orders", Generation: 1, Tables: []migrate.Table{e.orders(prefix)}}
}

// colorColumn is the nullable column generation 2 of widgets adds.
func colorColumn(prefix string) ddl.ColumnSpec {
	return ddl.Column(sqlb.Col[*string](widgetsT(prefix), "color"))
}

// ledgerRows is every row of prefix's ledger, read with SQL of the test's
// own, oldest first: name, kind, generation, effect and detail, a missing
// value written as -.
func ledgerRows(t *testing.T, e autoEngine, db *sql.DB, prefix string) []string {
	t.Helper()
	q := func(c string) string { return e.d.QuoteIdent(c) }
	rows, err := db.Query("SELECT " + strings.Join([]string{q("owner"), q("name"), "coalesce(" + q("kind") + ", '-')", "coalesce(" + q("generation") + ", 0)", "coalesce(" + q("effect") + ", '-')", "coalesce(" + q("detail") + ", '-')"}, ", ") +
		" FROM " + q(prefix+"_ledger") + " ORDER BY coalesce(" + q("seq") + ", 0), " + q("name"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var owner, name, kind, effect, detail string
		var gen int64
		if err := rows.Scan(&owner, &name, &kind, &gen, &effect, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s %s %d %s %s", owner, name, kind, gen, effect, detail))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// tableExists reports whether the database has table, from the engine's
// catalogue.
func tableExists(t *testing.T, e autoEngine, db *sql.DB, table string) bool {
	t.Helper()
	var q string
	switch e.name {
	case render.DialectPostgres:
		q = "SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1"
	case render.DialectMySQL:
		q = "SELECT count(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?"
	default:
		q = "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?"
	}
	var n int
	if err := db.QueryRow(q, table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// columnShape is a column as the engine's catalogue describes it, read with
// SQL of the test's own: "nullable" or "not null", then its default as the
// engine prints it, or none; empty when the table has no such column.
func columnShape(t *testing.T, e autoEngine, db *sql.DB, table, column string) string {
	t.Helper()
	var q string
	switch e.name {
	case render.DialectPostgres:
		q = "SELECT is_nullable, coalesce(column_default, 'none') FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2"
	case render.DialectMySQL:
		q = "SELECT is_nullable, coalesce(column_default, 'none') FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?"
	default:
		q = "SELECT CASE WHEN \"notnull\" = 1 THEN 'NO' ELSE 'YES' END, coalesce(dflt_value, 'none') FROM pragma_table_info(?) WHERE name = ?"
	}
	var nullable, def string
	switch err := db.QueryRow(q, table, column).Scan(&nullable, &def); {
	case err == sql.ErrNoRows:
		return ""
	case err != nil:
		t.Fatal(err)
	}
	shape := "not null"
	if nullable == "YES" {
		shape = "nullable"
	}
	return shape + " " + def
}

// report is a Config.Report that keeps its lines for the test to read.
type report struct{ buf bytes.Buffer }

// logger is the slog.Logger writing into r.
func (r *report) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&r.buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
}

// count is how many lines carry msg.
func (r *report) count(msg string) int {
	return strings.Count(r.buf.String(), "msg=\""+msg+"\"")
}

// planText is PlanDB's plan as Changes.Text prints it.
func planText(t *testing.T, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) string {
	t.Helper()
	plan, err := migrate.PlanDB(t.Context(), db, cfg, cs...)
	if err != nil {
		t.Fatal(err)
	}
	return plan.Text()
}
