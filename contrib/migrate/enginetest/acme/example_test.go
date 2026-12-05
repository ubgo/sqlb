package acme_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"

	"github.com/ubgo/sqlb/contrib/migrate/enginetest/acme/app"
)

// db is the database the example runs on: one TestMain created for this run
// on the server SQLB_PG_DSN reaches, and drops when the run ends. A database
// rather than a schema, because an extension belongs to the whole database,
// and pg_trgm, which the example creates, is one other packages' tests
// create on the same server.
var db *sql.DB

// TestMain runs the package's example on a database of its own, or, without
// SQLB_PG_DSN, prints a SKIPPED line and runs nothing: an example cannot
// skip itself, and one that ran without a server would fail rather than
// say why.
func TestMain(m *testing.M) {
	os.Exit(run(m))
}

// run is TestMain's work, returning the exit code, so the database is dropped
// before the process exits.
func run(m *testing.M) int {
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		fmt.Println("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run the acme example on Postgres")
		return 0
	}
	drop, err := createDatabase(dsn)
	if err != nil {
		fmt.Println("acme example:", err)
		return 1
	}
	defer drop()
	return m.Run()
}

// createDatabase creates a database named acme_<random> on the server dsn
// reaches, opens db on it, and returns what closes db and drops the
// database. dsn must be a URL, since the database is named in its path.
func createDatabase(dsn string) (func(), error) {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		return nil, errors.New("SQLB_PG_DSN must be a URL, postgres://user:password@host/db, for the example to name a database of its own")
	}
	server, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "acme_" + hex.EncodeToString(b)
	if _, err := server.Exec("CREATE DATABASE " + name); err != nil {
		_ = server.Close()
		return nil, err
	}
	u.Path = "/" + name
	if db, err = sql.Open("pgx", u.String()); err != nil {
		_ = server.Close()
		return nil, err
	}
	return func() {
		_ = db.Close()
		_, _ = server.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		_ = server.Close()
	}, nil
}

// Example is the acme application on Postgres, from the last release of
// numbered migrations to the release after the switch.
//
// The orders module's first two releases created its table with numbered
// migrations, through Ledger.Apply, and the shop took three orders. The
// release that switches declares orders once, adds the widgets module and
// the search plugin, and the application starts with one migrate.Auto call
// (app.Config, app.Release1): the run adopts the two migration rows as
// history (Config.Legacy), creates pg_trgm before any owner
// (Config.Extensions), adds the status column, its check and a comment to
// orders, creates widgets and then search_documents, which references it
// twice (its key, and an optional second widget through a nullable column),
// and runs the orders backfill once, marking the two paid orders paid.
//
// The next release adds widgets.color and raises the module's generation to
// 2 (app.Release2), so its start applies that one column; a later start
// applies nothing.
func Example() {
	ctx, d := context.Background(), pg.Dialect{}

	// The database the last numbered release left.
	lock, err := migrate.NewLock(d, migrate.LockConfig{Name: migrate.DefaultLedgerTable})
	if err != nil {
		fmt.Println(err)
		return
	}
	ledger, err := migrate.NewLedger(d, migrate.DefaultLedgerTable, lock)
	if err != nil {
		fmt.Println(err)
		return
	}
	if _, err := ledger.ApplyDB(ctx, db, numberedOrdersMigrations...); err != nil {
		fmt.Println(err)
		return
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO orders (id, amount_cents, paid_at) VALUES (1, 1200, now()), (2, 800, NULL), (3, 450, now())`); err != nil {
		fmt.Println(err)
		return
	}

	// The release that switches.
	res, err := migrate.Auto(ctx, db, app.Config(d), app.Release1(d)...)
	if err != nil {
		fmt.Println(err)
		return
	}
	for _, r := range res.Adopted {
		fmt.Println("adopted", r.Owner, r.Name)
	}
	fmt.Print(res.Applied.Text())
	fmt.Println("orders by status:", ordersByStatus(ctx))

	// The next release.
	res, err = migrate.Auto(ctx, db, app.Config(d), app.Release2(d)...)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Print(res.Applied.Text())

	res, err = migrate.Auto(ctx, db, app.Config(d), app.Release2(d)...)
	fmt.Println("a later start:", len(res.Applied), "changes,", err)
	// Output:
	// adopted acme/orders 0001_create_orders
	// adopted acme/orders 0002_orders_paid_at
	// app
	//   extension "pg_trgm": create extension
	//     CREATE EXTENSION IF NOT EXISTS "pg_trgm"
	// acme/orders generation 1
	//   table "orders" column "status": add column
	//     ALTER TABLE "orders" ADD COLUMN "status" TEXT NOT NULL DEFAULT 'pending'
	//   table "orders" column "amount_cents": comment: live "", declared "what the order costs, in cents"
	//     COMMENT ON COLUMN "orders"."amount_cents" IS 'what the order costs, in cents'
	//   table "orders" check "orders_status_values": add check, NOT VALID, validated by the next change: the database does not have it
	//     ALTER TABLE "orders" ADD CONSTRAINT "orders_status_values" CHECK ("status" IN ('pending', 'paid', 'void')) NOT VALID
	//   table "orders" check "orders_status_values": validate constraint: after add check
	//     ALTER TABLE "orders" VALIDATE CONSTRAINT "orders_status_values"
	//   statement "backfill_paid_status": run once
	//     UPDATE "orders" SET "status" = 'paid' WHERE ("orders"."paid_at" IS NOT NULL)
	// acme/widgets generation 1
	//   table "widgets": create table, 2 columns, 1 indexes
	//     CREATE TABLE "widgets" ("id" BIGINT NOT NULL, "name" TEXT NOT NULL DEFAULT '', PRIMARY KEY ("id"))
	//     COMMENT ON TABLE "widgets" IS 'every widget acme sells'
	//     CREATE INDEX "widgets_by_name" ON "widgets" ("name")
	// acme/search generation 1
	//   table "search_documents": create table, 3 columns, 1 indexes
	//     CREATE TABLE "search_documents" ("widget_id" BIGINT NOT NULL, "body" TEXT NOT NULL, "see_also_id" BIGINT, PRIMARY KEY ("widget_id"), CONSTRAINT "search_documents_widget_fk" FOREIGN KEY ("widget_id") REFERENCES "widgets" ("id") ON DELETE CASCADE, CONSTRAINT "search_documents_see_also_fk" FOREIGN KEY ("see_also_id") REFERENCES "widgets" ("id") ON DELETE SET NULL)
	//     COMMENT ON TABLE "search_documents" IS 'the text each widget is found by'
	//     CREATE INDEX "search_documents_body_trgm" ON "search_documents" USING "gin" ("body" "gin_trgm_ops")
	// orders by status: paid=2 pending=1
	// acme/widgets generation 2
	//   table "widgets" column "color": add column, nullable
	//     ALTER TABLE "widgets" ADD COLUMN "color" TEXT
	// a later start: 0 changes, <nil>
}

// numberedOrdersMigrations are the orders module's numbered migrations, as
// its releases before the switch listed them. The release that switches
// stops listing them; app.Config names their rows in Config.Legacy instead.
var numberedOrdersMigrations = []migrate.Migration{
	{Owner: "acme/orders", Name: "0001_create_orders", Script: ddl.Script{{Transactional: true, SQL: `CREATE TABLE orders (
		id bigint PRIMARY KEY,
		amount_cents bigint NOT NULL CONSTRAINT orders_amount_positive CHECK (amount_cents > 0),
		paid_at timestamptz)`}}},
	{Owner: "acme/orders", Name: "0002_orders_paid_at", Script: ddl.Script{{Transactional: true, SQL: `CREATE INDEX orders_paid_at ON orders (paid_at)`}}},
}

// ordersByStatus is how many orders each status holds, as "paid=2 pending=1".
func ordersByStatus(ctx context.Context) string {
	rows, err := db.QueryContext(ctx, `SELECT status, count(*) FROM orders GROUP BY status ORDER BY status`)
	if err != nil {
		return err.Error()
	}
	defer func() { _ = rows.Close() }()
	var out string
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return err.Error()
		}
		if out != "" {
			out += " "
		}
		out += fmt.Sprintf("%s=%d", status, n)
	}
	if err := rows.Err(); err != nil {
		return err.Error()
	}
	return out
}
