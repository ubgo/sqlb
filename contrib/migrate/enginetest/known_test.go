package enginetest

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// LegacyLedger.Known and Statement.IsMigration through Auto and Inspect on
// Postgres 17 and 18 (SQLB_PG_DSN), each case in a schema of its own.
//
// Known is the shop's numbered migrations as the switched release lists
// them. Without it, adoption turns every migration row of the owner into
// history, so a numbered migration from a release newer than the switch is
// adopted silently instead of being reported. With it, only the listed rows
// are adopted, each after its checksum is checked, and any other row is
// reported as what a newer release ran: the release changes nothing for the
// owner and Auto refuses with ErrUnknownMigration.
//
// IsMigration is the shop's sixth migration, prices into cents, moved into a
// Once statement and marked as that migration's work: on a database the
// fifth migration left it runs (the work was never done there), on one the
// sixth migration ran it is recorded without running, and a misspelt name
// with a later migration recorded is refused. The statement is not
// idempotent, so running it twice shows as prices multiplied by 10000.

// shopKnown is the switched release's Known: the shop's numbered migrations,
// the sixth among them when cents is true.
func shopKnown(cents bool) []migrate.Migration {
	known := shopMigrations("widgets_sku_key", "widgets_live_by_name")
	if cents {
		known = append(known, centsMigration)
	}
	return known
}

// newerMigration is a numbered migration a release newer than the switch
// ran, which the switched release does not know.
var newerMigration = migrate.Migration{Owner: shopOwner, Name: "0007_gadgets", Script: ddl.Script{{SQL: `CREATE TABLE gadgets (id bigint NOT NULL PRIMARY KEY)`, Transactional: true}}}

// kindsOf is "name kind" for every central ledger row of the shop, in
// ledger order.
func kindsOf(t *testing.T, ledger []string) []string {
	t.Helper()
	var out []string
	for _, row := range ledger {
		f := strings.Fields(row)
		if len(f) >= 3 && f[0] == shopOwner {
			out = append(out, f[1]+" "+f[2])
		}
	}
	return out
}

func TestKnown_AdoptsOnlyKnownNames(t *testing.T) {
	db, _ := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner, Known: shopKnown(false)}}}
	statuses, err := migrate.Inspect(ctx, db, cfg, shopAt())
	if err != nil || len(statuses) != 1 || statuses[0].Refusal != nil || statuses[0].Newer || len(statuses[0].Adopting) != 5 {
		t.Fatalf("Inspect: %+v: %v", statuses, err)
	}
	res, err := migrate.Auto(ctx, db, cfg, shopAt())
	if err != nil || len(res.Adopted) != 5 || len(res.Applied) != 0 {
		t.Fatalf("Auto adopted %v and applied\n%s: %v", res.Adopted, res.Applied.Text(), err)
	}
	for _, row := range kindsOf(t, centralRows(t, db)) {
		if strings.HasPrefix(row, "0") && !strings.HasSuffix(row, " baseline") {
			t.Errorf("a known row was not adopted: %s", row)
		}
	}
	if res, err := migrate.Auto(ctx, db, cfg, shopAt()); err != nil || len(res.Adopted)+len(res.Applied)+len(res.Findings) != 0 {
		t.Fatalf("the second start: %+v: %v", res, err)
	}
}

func TestKnown_RefusesAChecksumMismatch(t *testing.T) {
	db, _ := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
	ctx := t.Context()
	known := shopKnown(false)
	known[1].Script = ddl.Script{{SQL: `CREATE UNIQUE INDEX widgets_sku_key ON widgets (sku, name)`, Transactional: true}}
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner, Known: known}}}
	const says = "acme/shop/0002_widgets_sku: the central ledger records checksum"
	statuses, err := migrate.Inspect(ctx, db, cfg, shopAt())
	if err != nil || len(statuses) != 1 || !errors.Is(statuses[0].Refusal, migrate.ErrChecksumMismatch) || !strings.Contains(statuses[0].Refusal.Error(), says) {
		t.Fatalf("Inspect: %+v: %v", statuses, err)
	}
	before := centralRows(t, db)
	res, err := migrate.Auto(ctx, db, cfg, shopAt())
	if !errors.Is(err, migrate.ErrChecksumMismatch) || len(res.Adopted)+len(res.Applied) != 0 {
		t.Fatalf("Auto adopted %v and applied\n%s: %v", res.Adopted, res.Applied.Text(), err)
	}
	if after := centralRows(t, db); !slices.Equal(after, before) {
		t.Fatalf("the refused owner's ledger moved:\n%s", strings.Join(after, "\n"))
	}
}

func TestKnown_ReportsAnUnknownNumberedRowAsNewer(t *testing.T) {
	ctx := t.Context()
	t.Run("in place", func(t *testing.T) {
		db, old := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
		migratetest.FromScript(t, db, old, newerMigration)
		cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner, Known: shopKnown(false)}}}
		statuses, err := migrate.Inspect(ctx, db, cfg, shopAt())
		if err != nil || len(statuses) != 1 || !statuses[0].Newer || !errors.Is(statuses[0].Refusal, migrate.ErrUnknownMigration) ||
			len(statuses[0].Unknown) != 1 || statuses[0].Unknown[0].Name != "0007_gadgets" {
			t.Fatalf("Inspect: %+v: %v", statuses, err)
		}
		before := centralRows(t, db)
		res, err := migrate.Auto(ctx, db, cfg, shopAt())
		if !errors.Is(err, migrate.ErrUnknownMigration) || !strings.Contains(err.Error(), "acme/shop/0007_gadgets") || len(res.Adopted)+len(res.Applied) != 0 {
			t.Fatalf("Auto adopted %v and applied\n%s: %v", res.Adopted, res.Applied.Text(), err)
		}
		if after := centralRows(t, db); !slices.Equal(after, before) {
			t.Fatalf("an older release adopted or changed something:\n%s", strings.Join(after, "\n"))
		}
		// Without Known, as before: every row is adopted, the newer one too.
		plain := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner}}}
		statuses, err = migrate.Inspect(ctx, db, plain, shopAt())
		if err != nil || statuses[0].Newer || len(statuses[0].Adopting) != 6 {
			t.Fatalf("Inspect without Known: %+v: %v", statuses, err)
		}
	})
	t.Run("from a table", func(t *testing.T) {
		db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
		own, err := migrate.NewLedger(pg.Dialect{}, "shop_migrations", migrate.EngineLock(pg.Dialect{}, "shop_migrations"))
		if err != nil {
			t.Fatal(err)
		}
		migratetest.FromScript(t, db, own, append(shopMigrations("widgets_sku_key", "widgets_live_by_name"), newerMigration)...)
		cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Table: "shop_migrations", Owner: shopOwner, Known: shopKnown(false)}}}
		statuses, err := migrate.Inspect(ctx, db, cfg, shopAt())
		if err != nil || len(statuses) != 1 || !statuses[0].Newer || !errors.Is(statuses[0].Refusal, migrate.ErrUnknownMigration) ||
			len(statuses[0].Unknown) != 1 || statuses[0].Unknown[0].Detail != "in shop_migrations, not adopted: LegacyLedger.Known does not list it" {
			t.Fatalf("Inspect: %+v: %v", statuses, err)
		}
		res, err := migrate.Auto(ctx, db, cfg, shopAt())
		if !errors.Is(err, migrate.ErrUnknownMigration) || len(res.Adopted)+len(res.Applied) != 0 {
			t.Fatalf("Auto adopted %v and applied\n%s: %v", res.Adopted, res.Applied.Text(), err)
		}
		if got := kindsOf(t, centralRows(t, db)); len(got) != 0 {
			t.Fatalf("the central ledger gained the shop's rows: %v", got)
		}
		// A release that still lists the migration Known leaves out would
		// run it again: refused, naming the fix.
		listing := shopAt()
		listing.Migrations = []migrate.Migration{{Name: newerMigration.Name, Script: newerMigration.Script}}
		if _, err := migrate.PlanDB(ctx, db, cfg, listing); err == nil || !strings.Contains(err.Error(), `migration "0007_gadgets" is in shop_migrations, not adopted`) ||
			!strings.Contains(err.Error(), "add it to LegacyLedger.Known") {
			t.Fatalf("a listed migration Known leaves out: %v", err)
		}
	})
}

func TestKnown_DoneByNamesAreValidatedAgainstIt(t *testing.T) {
	db, _ := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner, Known: shopKnown(true)}}}
	before := centralRows(t, db)
	_, err := migrate.Auto(ctx, db, cfg, centsShop(2, "0006_price_in_cents"))
	if err == nil || !strings.Contains(err.Error(), `DoneBy names migration "0006_price_in_cents", which neither Contribution.Migrations nor the owner's LegacyLedger.Known lists`) {
		t.Fatalf("a misspelt DoneBy name: %v", err)
	}
	if after := centralRows(t, db); !slices.Equal(after, before) {
		t.Fatalf("a run refused at validation wrote to the ledger:\n%s", strings.Join(after, "\n"))
	}
	if _, err := migrate.Inspect(ctx, db, cfg, centsShop(2, "0006_prices_in_cents")); err != nil {
		t.Fatalf("a DoneBy name Known lists: %v", err)
	}
}

// isMigrationShop is the switched release whose statement is the sixth
// migration's work, named name.
func isMigrationShop(name string) migrate.Contribution {
	return migrate.Contribution{Owner: shopOwner, Generation: 2, Tables: shopTables(), Statements: []migrate.Statement{pricesInCents().IsMigration(name)}}
}

func TestIsMigration_RunsOnAnOlderDatabase(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  migrate.Config
	}{
		{"every recorded name sorts before it", legacyShop},
		{"Known lists it", migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner, Known: shopKnown(true)}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := pricedShop(t, false)
			ctx := t.Context()
			release := isMigrationShop("0006_prices_in_cents")
			const detail = `run once: the work of migration "0006_prices_in_cents", which this database is older than`
			plan, err := migrate.PlanDB(ctx, db, c.cfg, release)
			if err != nil || len(plan) != 1 || plan[0].Detail != detail || len(plan.SQL()) != 1 {
				t.Fatalf("the plan:\n%s: %v", plan.Text(), err)
			}
			// DoneBy alone refuses this database.
			if _, err := migrate.PlanDB(ctx, db, c.cfg, centsShop(2, "0006_prices_in_cents")); !errors.Is(err, migrate.ErrRefused) {
				t.Fatalf("DoneBy alone on an older database: %v", err)
			}
			res, err := migrate.Auto(ctx, db, c.cfg, release)
			if err != nil || len(res.Adopted) != 5 || len(res.Applied) != 1 || res.Applied[0].Detail != detail {
				t.Fatalf("Auto adopted %d rows and applied\n%s: %v", len(res.Adopted), res.Applied.Text(), err)
			}
			if got := prices(t, db); !slices.Equal(got, []int64{500, 700}) {
				t.Fatalf("prices after the run: %v, want 500 and 700", got)
			}
			secondStartWritesNothing(t, db, c.cfg, release, []int64{500, 700})
		})
	}
}

func TestIsMigration_RecordsWhereTheMigrationRan(t *testing.T) {
	db := pricedShop(t, true)
	ctx := t.Context()
	release := isMigrationShop("0006_prices_in_cents")
	res, err := migrate.Auto(ctx, db, legacyShop, release)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Detail != `done by migration "0006_prices_in_cents", recorded without running` {
		t.Fatalf("Auto applied\n%s: %v", res.Applied.Text(), err)
	}
	if got := prices(t, db); !slices.Equal(got, []int64{500, 700}) {
		t.Fatalf("prices after the run: %v, want 500 and 700: the statement ran again", got)
	}
	secondStartWritesNothing(t, db, legacyShop, release, []int64{500, 700})
}

func TestIsMigration_RefusesAMisspeltNameWithALaterOneRecorded(t *testing.T) {
	db := pricedShop(t, true)
	ctx := t.Context()
	release := isMigrationShop("0006_price_in_cents")
	const says = `is the work of migration "0006_price_in_cents", which the ledger does not record for the owner, though it records "0006_prices_in_cents", which sorts after it`
	statuses, err := migrate.Inspect(ctx, db, legacyShop, release)
	if err != nil || len(statuses) != 1 || !errors.Is(statuses[0].Refusal, migrate.ErrRefused) || !strings.Contains(statuses[0].Refusal.Error(), says) {
		t.Fatalf("Inspect: %+v: %v", statuses, err)
	}
	res, err := migrate.Auto(ctx, db, legacyShop, release)
	if !errors.Is(err, migrate.ErrRefused) || len(res.Applied) != 0 {
		t.Fatalf("Auto applied\n%s: %v", res.Applied.Text(), err)
	}
	if got := prices(t, db); !slices.Equal(got, []int64{500, 700}) {
		t.Fatalf("prices after the refusal: %v, want 500 and 700", got)
	}
	for _, row := range centralRows(t, db) {
		if strings.Contains(row, "statement/prices_in_cents") {
			t.Fatalf("the refused statement was recorded: %s", row)
		}
	}
}
