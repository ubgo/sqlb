package enginetest

import (
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// Once(...).DoneBy through Auto on Postgres 17 and 18 (SQLB_PG_DSN), each
// case in a schema of its own. The case it exists for: the shop's sixth
// numbered migration turned every price into cents, and when the module
// switched, that UPDATE moved into a Once statement, since a database at the
// fifth migration still needs it. The statement is deliberately not
// idempotent: run twice, a price is multiplied by 10000. On every database
// that ran the sixth migration it must be recorded and never run, whether
// the old ledger is adopted in the same run or was adopted earlier; on a
// database with no numbered history it runs; and a name the history lacks
// is refused before anything of the owner changes.

// pricesInCents is the sixth migration's UPDATE as the statement the module
// moved it into.
func pricesInCents() migrate.Statement {
	return migrate.Once("prices_in_cents",
		migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(shopW).Set(sqlb.SetExpr(shopPrice, sqlb.Mul(shopPrice, sqlb.Param[int64](100)))).All()))
}

// centsMigration is the older release's sixth migration.
var centsMigration = migrate.Migration{Owner: shopOwner, Name: "0006_prices_in_cents", Script: ddl.Script{{SQL: `UPDATE widgets SET price = price * 100`, Transactional: true}}}

// centsShop is the switched release with the statement: the declaration of
// the tables, which the sixth migration did not change, and the statement
// counted as done by migrations.
func centsShop(generation int, migrations ...string) migrate.Contribution {
	return migrate.Contribution{Owner: shopOwner, Generation: generation, Tables: shopTables(),
		Statements: []migrate.Statement{pricesInCents().DoneBy(migrations[0], migrations[1:]...)}}
}

// legacyShop is a run that names the shop's old ledger, in place.
var legacyShop = migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner}}}

// pricedShop is the database the older release left with two widgets
// priced 5 and 7 before its migrations ran up to through: the five, and the
// sixth too when cents is true, which made the prices 500 and 700.
func pricedShop(t *testing.T, cents bool) *sql.DB {
	t.Helper()
	db, old := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
	mustExec(t, db, `INSERT INTO widgets (id, sku, name, price) VALUES (1, 'w-1', 'anvil', 5), (2, 'w-2', 'bellows', 7)`)
	if cents {
		migratetest.FromScript(t, db, old, centsMigration)
	}
	return db
}

// prices is every widget's price, by id.
func prices(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT price FROM widgets ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var p int64
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// doneByRow is the statement's ledger row when a migration did its work.
const doneByRow = `acme/shop statement/prices_in_cents statement 2 statement "prices_in_cents": done by migration "0006_prices_in_cents", recorded without running`

// secondStartWritesNothing runs Auto again and requires it to apply,
// report and write nothing, the prices unchanged, and Check to pass: the
// row it recorded holds the checksum of the statement's text, or this start
// would report the statement as changed after it ran.
func secondStartWritesNothing(t *testing.T, db *sql.DB, cfg migrate.Config, c migrate.Contribution, want []int64) {
	t.Helper()
	ledger := centralRows(t, db)
	res, err := migrate.Auto(t.Context(), db, cfg, c)
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 || len(res.Adopted) != 0 {
		t.Fatalf("the second start applied\n%sfound %v, adopted %v: %v", res.Applied.Text(), res.Findings, res.Adopted, err)
	}
	if again := centralRows(t, db); !slices.Equal(again, ledger) {
		t.Fatalf("the second start wrote to the ledger:\n%s", strings.Join(again, "\n"))
	}
	if got := prices(t, db); !slices.Equal(got, want) {
		t.Fatalf("prices after the second start: %v, want %v", got, want)
	}
	if err := migrate.Check(t.Context(), db, cfg, c); err != nil {
		t.Fatal(err)
	}
}

// TestDoneBy_AdoptedInTheSameRun is the switch itself: the old ledger is
// adopted by the run that first sees the statement, which counts the sixth
// migration's baseline row and records the statement without running it.
func TestDoneBy_AdoptedInTheSameRun(t *testing.T) {
	db := pricedShop(t, true)
	ctx := t.Context()
	release := centsShop(2, "0006_prices_in_cents")

	// Before the adoption the plan already counts the row as baseline, so
	// the statement is one Auto records without running: only a ledger row,
	// which the plan and the gate leave out and Inspect lists as recording.
	if plan := planText(t, db, legacyShop, release); plan != "nothing to apply\n" {
		t.Fatalf("the plan:\n%s", plan)
	}
	if err := migrate.Check(ctx, db, legacyShop, release); err != nil {
		t.Fatalf("Check before the switch: %v", err)
	}
	statuses, err := migrate.Inspect(ctx, db, legacyShop, release)
	if err != nil || len(statuses[0].Pending) != 0 || len(statuses[0].Recording) != 1 || statuses[0].Recording[0].Object != `statement "prices_in_cents"` ||
		statuses[0].Recording[0].Detail != `done by migration "0006_prices_in_cents", recorded without running` || len(statuses[0].Recording.SQL()) != 0 {
		t.Fatalf("Inspect before the switch: %+v: %v", statuses, err)
	}

	res, err := migrate.Auto(ctx, db, legacyShop, release)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Adopted) != 6 || len(res.Applied) != 1 || res.Applied[0].Object != `statement "prices_in_cents"` || len(res.Findings) != 0 {
		t.Fatalf("the switch adopted %d rows, applied\n%sand found %v", len(res.Adopted), res.Applied.Text(), res.Findings)
	}
	if got := prices(t, db); !slices.Equal(got, []int64{500, 700}) {
		t.Fatalf("prices after the switch: %v, want 500 and 700: the statement ran again", got)
	}
	ledger := centralRows(t, db)
	if got := ledger[len(ledger)-2:]; !slices.Equal(got, []string{doneByRow, "acme/shop state/2 state 2 state: 2 tables, 1 statements"}) {
		t.Fatalf("the ledger's last rows:\n%s", strings.Join(got, "\n"))
	}
	secondStartWritesNothing(t, db, legacyShop, release, []int64{500, 700})
}

// TestDoneBy_AdoptedEarlier is a database a release before the statement
// already switched: the old ledger's rows are baseline rows, and the release
// that brings the statement records it without running it.
func TestDoneBy_AdoptedEarlier(t *testing.T) {
	db := pricedShop(t, true)
	ctx := t.Context()
	if res, err := migrate.Auto(ctx, db, legacyShop, shopAt()); err != nil || len(res.Adopted) != 6 || len(res.Applied) != 0 {
		t.Fatalf("the first switch adopted %v, applied\n%s: %v", res.Adopted, res.Applied.Text(), err)
	}
	release := centsShop(2, "0006_prices_in_cents")
	res, err := migrate.Auto(ctx, db, legacyShop, release)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Adopted) != 0 || len(res.Applied) != 1 || res.Applied[0].Detail != `done by migration "0006_prices_in_cents", recorded without running` {
		t.Fatalf("the release adopted %v and applied\n%s", res.Adopted, res.Applied.Text())
	}
	if got := prices(t, db); !slices.Equal(got, []int64{500, 700}) {
		t.Fatalf("prices after the release: %v, want 500 and 700: the statement ran again", got)
	}
	if ledger := centralRows(t, db); ledger[len(ledger)-2] != doneByRow {
		t.Fatalf("the ledger:\n%s", strings.Join(ledger, "\n"))
	}
	secondStartWritesNothing(t, db, legacyShop, release, []int64{500, 700})
}

// TestDoneBy_NoNumberedHistory is the statement on databases whose ledger
// records none of the shop's numbered migrations, where it runs as any Once
// does: a fresh database, where it finds no row, and one an earlier Auto
// made, where it multiplies the prices once and a later start leaves them.
func TestDoneBy_NoNumberedHistory(t *testing.T) {
	ctx := t.Context()
	t.Run("fresh", func(t *testing.T) {
		db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
		release := centsShop(2, "0006_prices_in_cents")
		res, err := migrate.Auto(ctx, db, legacyShop, release)
		if err != nil {
			t.Fatal(err)
		}
		if got := objects(res.Applied); !slices.Equal(got, []string{`table "widgets"`, `table "orders"`, `statement "prices_in_cents"`}) || res.Applied[2].Detail != "run once" || len(res.Applied[2].Script) != 1 {
			t.Fatalf("a fresh database applied\n%s", res.Applied.Text())
		}
		mustExec(t, db, `INSERT INTO widgets (id, sku, name, price) VALUES (1, 'w-1', 'anvil', 5)`)
		secondStartWritesNothing(t, db, legacyShop, release, []int64{5})
	})
	t.Run("made by Auto", func(t *testing.T) {
		db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
		cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
		if _, err := migrate.Auto(ctx, db, cfg, shopAt()); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `INSERT INTO widgets (id, sku, name, price) VALUES (1, 'w-1', 'anvil', 5), (2, 'w-2', 'bellows', 7)`)
		// The release names the old ledger, as a switched module does, but
		// this database never held a numbered migration: the statement runs.
		release := centsShop(2, "0006_prices_in_cents")
		cfg.Legacy = legacyShop.Legacy
		res, err := migrate.Auto(ctx, db, cfg, release)
		if err != nil || len(res.Applied) != 1 || res.Applied[0].Detail != "run once" {
			t.Fatalf("the release applied\n%s: %v", res.Applied.Text(), err)
		}
		if got := prices(t, db); !slices.Equal(got, []int64{500, 700}) {
			t.Fatalf("prices after the statement: %v, want 500 and 700", got)
		}
		secondStartWritesNothing(t, db, cfg, release, []int64{500, 700})
	})
}

// TestDoneBy_ANameTheHistoryLacksIsRefused is a ledger that records the
// shop's numbered migrations but none DoneBy names: a misspelt name on an
// adopted database, and a database older than the migration named, which a
// DoneBy alone does not support (IsMigration does). Both are refused, naming the statement and the
// name, and the statement does not run: the prices stay as they were.
func TestDoneBy_ANameTheHistoryLacksIsRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		cents  bool
		doneBy string
		prices []int64
	}{
		{"misspelt", true, "0006_price_in_cents", []int64{500, 700}},
		{"older than the migration", false, "0006_prices_in_cents", []int64{5, 7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := pricedShop(t, c.cents)
			ctx := t.Context()
			release := centsShop(2, c.doneBy)
			want := `statement "prices_in_cents": done by "` + c.doneBy + `", which the ledger does not record for the owner`
			if _, err := migrate.PlanDB(ctx, db, legacyShop, release); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), want) {
				t.Fatalf("PlanDB: %v", err)
			}
			statuses, err := migrate.Inspect(ctx, db, legacyShop, release)
			if err != nil || len(statuses) != 1 || !errors.Is(statuses[0].Refusal, migrate.ErrRefused) {
				t.Fatalf("Inspect: %+v: %v", statuses, err)
			}
			res, err := migrate.Auto(ctx, db, legacyShop, release)
			if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), want) || len(res.Applied) != 0 {
				t.Fatalf("Auto applied\n%s: %v", res.Applied.Text(), err)
			}
			if got := prices(t, db); !slices.Equal(got, c.prices) {
				t.Fatalf("prices after the refusal: %v, want %v", got, c.prices)
			}
			for _, row := range centralRows(t, db) {
				if strings.Contains(row, "statement/prices_in_cents") {
					t.Fatalf("the refused statement was recorded: %s", row)
				}
			}
		})
	}
}

// TestDoneBy_CountsWhatAdoptionWillCopy is the shop with a ledger table of
// its own, shop_migrations, whose rows Auto copies into the central ledger
// as baseline rows. Before anything is copied the central ledger records
// none of the shop's migrations, so only the rows adoption will make can say
// the sixth migration ran: the status counts them, listing the statement as
// recording and nothing as pending, the gate passes, and the run records the
// statement without running it.
func TestDoneBy_CountsWhatAdoptionWillCopy(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	ctx := t.Context()
	own, err := migrate.NewLedger(pg.Dialect{}, "shop_migrations", migrate.EngineLock(pg.Dialect{}, "shop_migrations"))
	if err != nil {
		t.Fatal(err)
	}
	migratetest.FromScript(t, db, own, shopMigrations("widgets_sku_key", "widgets_live_by_name")...)
	mustExec(t, db, `INSERT INTO widgets (id, sku, name, price) VALUES (1, 'w-1', 'anvil', 5), (2, 'w-2', 'bellows', 7)`)
	migratetest.FromScript(t, db, own, centsMigration)

	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Table: "shop_migrations", Owner: shopOwner}}}
	release := centsShop(2, "0006_prices_in_cents")
	statuses, err := migrate.Inspect(ctx, db, cfg, release)
	if err != nil || len(statuses[0].Pending) != 0 || len(statuses[0].Recording) != 1 || statuses[0].Recording[0].Detail != `done by migration "0006_prices_in_cents", recorded without running` {
		t.Fatalf("Inspect before the copy: %+v: %v", statuses, err)
	}
	if err := migrate.Check(ctx, db, cfg, release); err != nil {
		t.Fatalf("Check before the copy: %v", err)
	}
	res, err := migrate.Auto(ctx, db, cfg, release)
	if err != nil || len(res.Adopted) != 6 || len(res.Applied) != 1 || res.Applied[0].Detail != statuses[0].Recording[0].Detail {
		t.Fatalf("the run adopted %d rows and applied\n%s: %v", len(res.Adopted), res.Applied.Text(), err)
	}
	if got := prices(t, db); !slices.Equal(got, []int64{500, 700}) {
		t.Fatalf("prices after the run: %v, want 500 and 700: the statement ran again", got)
	}
	secondStartWritesNothing(t, db, cfg, release, []int64{500, 700})
}
