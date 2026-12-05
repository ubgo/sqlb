package app_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/sqlite"

	"github.com/ubgo/sqlb/contrib/migrate/enginetest/acme/app"
)

// Example is the acme application's first start on a fresh SQLite database:
// the one migrate.Auto call over every contribution of the release. Each
// table is created in a change of its own with its ledger row, the owners in
// foreign-key order (here none references another, so by name), and the
// orders backfill runs once on the empty table. The
// search plugin runs on Postgres only, so the list leaves it out here. A
// second start finds nothing to do. The whole flow on Postgres, the switch
// from numbered migrations and the next release included, is the acme
// package's example.
func Example() {
	dir, err := os.MkdirTemp("", "acme-example-")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	db, err := sql.Open("sqlite", filepath.Join(dir, "acme.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer func() { _ = db.Close() }()

	ctx, d := context.Background(), sqlite.Dialect{}
	res, err := migrate.Auto(ctx, db, app.Config(d), app.Release1(d)...)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Print(res.Applied.Text())

	again, err := migrate.Auto(ctx, db, app.Config(d), app.Release1(d)...)
	fmt.Println("second start:", len(again.Applied), "changes,", err)
	// Output:
	// acme/orders generation 1
	//   table "orders": create table, 4 columns, 1 indexes
	//     CREATE TABLE "orders" ("id" INTEGER NOT NULL, "status" TEXT NOT NULL DEFAULT 'pending', "amount_cents" INTEGER NOT NULL, "paid_at" TIMESTAMP, CONSTRAINT "orders_amount_positive" CHECK ("amount_cents" > 0), CONSTRAINT "orders_status_values" CHECK ("status" IN ('pending', 'paid', 'void')), PRIMARY KEY ("id"))
	//     CREATE INDEX "orders_paid_at" ON "orders" ("paid_at")
	//   statement "backfill_paid_status": run once
	//     UPDATE "orders" SET "status" = 'paid' WHERE ("orders"."paid_at" IS NOT NULL)
	// acme/widgets generation 1
	//   table "widgets": create table, 2 columns, 1 indexes
	//     CREATE TABLE "widgets" ("id" INTEGER NOT NULL, "name" TEXT NOT NULL DEFAULT '', PRIMARY KEY ("id"))
	//     CREATE INDEX "widgets_by_name" ON "widgets" ("name")
	// second start: 0 changes, <nil>
}
