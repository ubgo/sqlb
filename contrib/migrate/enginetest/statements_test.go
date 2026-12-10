package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// Statements and Go steps through Auto on Postgres 17 and 18 (SQLB_PG_DSN),
// each case in a schema of its own. The case they exist for:
// the release after a module's switch adds a column that a backfill fills
// from existing rows. The backfill cannot be a hand-written migration, which
// runs before the definitions and so before the column exists on a fresh
// database; it is a statement, run after the owner's tables, once, doing work
// only where rows exist. A Go step does what SQL does not say.

// The shop's widgets columns the release adds and its statements read.
var (
	shopW     = sqlb.Table{Name: "widgets"}
	shopID    = sqlb.Col[int64](shopW, "id")
	shopSKU   = sqlb.Col[string](shopW, "sku")
	shopName  = sqlb.Col[string](shopW, "name")
	shopSlug  = sqlb.Col[string](shopW, "slug")
	shopPrice = sqlb.Col[int64](shopW, "price")
	shopGone  = sqlb.Col[*time.Time](shopW, "deleted_at")
)

// slugRelease is the shop's tables with widgets' new nullable slug column,
// and orders as before.
func slugRelease() []migrate.Table {
	widgets := pg.CreateTable(shopW).
		Column(ddl.Column(shopID), ddl.Column(shopSKU), ddl.Column(shopName), ddl.Column(shopPrice).Default(0), ddl.Column(shopGone), ddl.Column(shopSlug).Nullable()).
		Clause(pg.PrimaryKey(shopID), pg.Check(ddl.TableConstraint{Table: shopW, Name: "widgets_price_nonnegative"}, sqlb.GreaterEq(shopPrice, 0))).
		Index(
			pg.CreateIndex(pg.Index{Name: "widgets_sku_key"}, shopW).OnColumns(shopSKU).Unique(),
			pg.CreateIndex(pg.Index{Name: "widgets_live_by_name"}, shopW).OnColumns(shopName).Where(sqlb.IsNull(shopGone)),
		)
	return []migrate.Table{widgets, shopTables()[1]}
}

// backfillSlugs fills every widget's slug from its sku, where it has none:
// every widget an older release made, and none on a fresh database.
var backfillSlugs = migrate.Once("backfill_widget_slugs",
	migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(shopW).Set(sqlb.SetExpr(shopSlug, shopSKU)).Where(sqlb.IsNull(shopSlug))))

// capitaliseNames is a Go step: each widget's name with its first letter in
// upper case, computed in Go, the kind of rule a module keeps in code.
var capitaliseNames = migrate.Step("capitalise_names", 1, func(ctx context.Context, tx sqlb.DBTX) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, name FROM widgets ORDER BY id`)
	if err != nil {
		return err
	}
	names := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			_ = rows.Close()
			return err
		}
		names[id] = name
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for id, name := range names {
		if name == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE widgets SET name = $1 WHERE id = $2`, strings.ToUpper(name[:1])+name[1:], id); err != nil {
			return err
		}
	}
	return nil
})

// slugShop is the release with the slug column, its backfill and the step.
func slugShop() migrate.Contribution {
	return migrate.Contribution{Owner: shopOwner, Generation: 2, Tables: slugRelease(), Statements: []migrate.Statement{backfillSlugs, capitaliseNames}}
}

// widgetRows is every widget as "id sku name slug", a NULL slug written -.
func widgetRows(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT id, sku, name, coalesce(slug, '-') FROM widgets ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id int64
		var sku, name, slug string
		if err := rows.Scan(&id, &sku, &name, &slug); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%d %s %s %s", id, sku, name, slug))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// objects is each change's object, in order.
func objects(cs migrate.Changes) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Object)
	}
	return out
}

// TestStatements_ABackfillAfterTheSwitch is that case on a database
// numbered migrations built: rows the older release wrote get their slug
// and their capitalised name, after the column exists; a second start does
// nothing, and a row written later is not touched, since the backfill ran.
func TestStatements_ABackfillAfterTheSwitch(t *testing.T) {
	db, _ := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
	ctx := t.Context()
	// The old ledger is named once, in Config.Legacy: the gate reads its rows
	// as baseline, and Auto adopts them in its own run.
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Legacy: []migrate.LegacyLedger{{Owner: shopOwner}}}
	mustExec(t, db, `INSERT INTO widgets (id, sku, name, price) VALUES (1, 'w-1', 'anvil', 5), (2, 'w-2', 'bellows', 7)`)

	// The plan and the gate see the statements after the column they need.
	plan, err := migrate.PlanDB(ctx, db, cfg, slugShop())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`table "widgets" column "slug"`, `statement "backfill_widget_slugs"`, `step "capitalise_names"`}
	if got := objects(plan); !slices.Equal(got, want) {
		t.Fatalf("the plan:\n%s", plan.Text())
	}
	if err := migrate.Check(ctx, db, cfg, slugShop()); !errors.Is(err, migrate.ErrPending) || !strings.Contains(err.Error(), `UPDATE "widgets" SET "slug" = "widgets"."sku" WHERE ("widgets"."slug" IS NULL)`) {
		t.Fatalf("Check before the run: %v", err)
	}

	res, err := migrate.Auto(ctx, db, cfg, slugShop())
	if err != nil {
		t.Fatal(err)
	}
	if got := objects(res.Applied); !slices.Equal(got, want) || len(res.Findings) != 0 {
		t.Fatalf("the run applied\n%sand found %v", res.Applied.Text(), res.Findings)
	}
	if got, want := widgetRows(t, db), []string{"1 w-1 Anvil w-1", "2 w-2 Bellows w-2"}; !slices.Equal(got, want) {
		t.Fatalf("widgets after the backfill: %v, want %v", got, want)
	}
	ledger := centralRows(t, db)
	if got := ledger[len(ledger)-3:]; !slices.Equal(got, []string{
		`acme/shop statement/backfill_widget_slugs statement 2 statement "backfill_widget_slugs": run once`,
		`acme/shop step/capitalise_names/1 step 2 step "capitalise_names": Go step, version 1`,
		"acme/shop state/4 state 2 state: 2 tables, 2 statements",
	}) {
		t.Fatalf("the ledger's last rows:\n%s", strings.Join(got, "\n"))
	}

	// A second start does nothing; a widget written since keeps its NULL
	// slug and its name, because the backfill and the step ran.
	mustExec(t, db, `INSERT INTO widgets (id, sku, name, price) VALUES (3, 'w-3', 'clamp', 2)`)
	res, err = migrate.Auto(ctx, db, cfg, slugShop())
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("the second start applied\n%sfound %v: %v", res.Applied.Text(), res.Findings, err)
	}
	if got := widgetRows(t, db)[2]; got != "3 w-3 clamp -" {
		t.Fatalf("a widget written after the backfill: %s", got)
	}
	if again := centralRows(t, db); !slices.Equal(again, ledger) {
		t.Fatalf("the second start wrote to the ledger:\n%s", strings.Join(again, "\n"))
	}
	if err := migrate.Check(ctx, db, cfg, slugShop()); err != nil {
		t.Fatal(err)
	}
}

// TestStatements_AFreshDatabase is the same release on an empty database:
// the tables are created first, so the backfill and the step find no row,
// change nothing and are recorded as run; a widget written afterwards is not
// touched by a later start.
func TestStatements_AFreshDatabase(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	res, err := migrate.Auto(ctx, db, cfg, slugShop())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`table "widgets"`, `table "orders"`, `statement "backfill_widget_slugs"`, `step "capitalise_names"`}
	if got := objects(res.Applied); !slices.Equal(got, want) {
		t.Fatalf("a fresh database applied\n%s", res.Applied.Text())
	}
	if got := centralRows(t, db); !slices.Equal(got, []string{
		`acme/shop change/1 change 2 table "widgets": create table, 6 columns, 2 indexes`,
		`acme/shop change/2 change 2 table "orders": create table, 4 columns, 1 indexes`,
		`acme/shop statement/backfill_widget_slugs statement 2 statement "backfill_widget_slugs": run once`,
		`acme/shop step/capitalise_names/1 step 2 step "capitalise_names": Go step, version 1`,
		"acme/shop state/5 state 2 state: 2 tables, 2 statements",
	}) {
		t.Fatalf("the ledger:\n%s", strings.Join(got, "\n"))
	}
	mustExec(t, db, `INSERT INTO widgets (id, sku, name, price) VALUES (1, 'w-1', 'anvil', 5)`)
	res, err = migrate.Auto(ctx, db, cfg, slugShop())
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("the second start applied\n%s: %v", res.Applied.Text(), err)
	}
	if got := widgetRows(t, db); !slices.Equal(got, []string{"1 w-1 anvil -"}) {
		t.Fatalf("a widget written after the first start: %v", got)
	}
}

// liveWidgets is the OnChange statement keeping the view live_widgets equal
// to its definition, version n of it: 1 every widget, 2 those not deleted,
// 3 those not deleted with a price. Each keeps the view's one column, as
// CREATE OR REPLACE VIEW requires.
func liveWidgets(n int) migrate.Statement {
	q := pg.Select(shopID).From(shopW)
	switch n {
	case 2:
		q = q.Where(sqlb.IsNull(shopGone))
	case 3:
		q = q.Where(sqlb.IsNull(shopGone), sqlb.Greater(shopPrice, 0))
	}
	return migrate.OnChange("live_widgets", migrate.Postgres(pg.CreateView(pg.View{Name: "live_widgets"}).OrReplace().As(q)))
}

// statementRow is the ledger's rows named statement/<name> for the owner:
// how many, and the one's checksum, seq and generation.
func statementRow(t *testing.T, db *sql.DB, name string) (n int, sum string, seq, gen int64) {
	t.Helper()
	rows, err := db.Query(`SELECT checksum, seq, generation FROM sqlb_migrations WHERE owner = $1 AND name = $2`, shopOwner, "statement/"+name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		n++
		if err := rows.Scan(&sum, &seq, &gen); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n, sum, seq, gen
}

// liveCount is how many widgets the view live_widgets shows.
func liveCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM live_widgets`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestStatements_AnOnChangeChangedTwice is the PR 1 review's case: an
// OnChange statement whose text changes twice, over three starts. Each start
// runs it again and moves its one ledger row to the new text, never adds a
// second, which the primary key would refuse and so stop the start; a fourth
// start with the same text does nothing.
func TestStatements_AnOnChangeChangedTwice(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	release := func(n int) migrate.Contribution {
		return migrate.Contribution{Owner: shopOwner, Generation: n, Engines: []migrate.Engine{migrate.EnginePostgres}, Tables: shopTables(), Statements: []migrate.Statement{liveWidgets(n)}}
	}
	if _, err := migrate.Auto(ctx, db, cfg, release(1)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO widgets (id, sku, name, price, deleted_at) VALUES (1, 'w-1', 'anvil', 5, NULL), (2, 'w-2', 'bellows', 0, NULL), (3, 'w-3', 'clamp', 2, now())`)
	var lastSeq int64
	sums := map[string]bool{}
	for _, step := range []struct{ n, shows int }{{1, 3}, {2, 2}, {3, 1}} {
		if step.n > 1 {
			res, err := migrate.Auto(ctx, db, cfg, release(step.n))
			if err != nil {
				t.Fatalf("start %d: %v", step.n, err)
			}
			if got := objects(res.Applied); !slices.Equal(got, []string{`statement "live_widgets"`}) || res.Applied[0].Detail != "run on change, its text changed since it ran" {
				t.Fatalf("start %d applied\n%s", step.n, res.Applied.Text())
			}
		}
		rows, sum, seq, gen := statementRow(t, db, "live_widgets")
		if rows != 1 || gen != int64(step.n) || seq <= lastSeq || sums[sum] {
			t.Fatalf("start %d: %d rows, checksum %s (seen before: %v), seq %d after %d, generation %d", step.n, rows, sum, sums[sum], seq, lastSeq, gen)
		}
		lastSeq, sums[sum] = seq, true
		if got := liveCount(t, db); got != step.shows {
			t.Fatalf("start %d: the view shows %d widgets, want %d", step.n, got, step.shows)
		}
	}
	res, err := migrate.Auto(ctx, db, cfg, release(3))
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("a fourth start applied\n%s: %v", res.Applied.Text(), err)
	}
}

// TestStatements_AChangedOnceIsAFinding pins that a Once statement whose text
// changed after it ran is reported and left as it ran: not run again, its row
// as it was, nothing pending for the gate, and named in Inspect's Changed.
func TestStatements_AChangedOnceIsAFinding(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	seed := func(price int64) migrate.Statement {
		return migrate.Once("seed_widget", migrate.Write(sqlb.NewInsert(pg.Dialect{}).Into(shopW).Row(
			sqlb.Set(shopID, int64(1)), sqlb.Set(shopSKU, "w-1"), sqlb.Set(shopName, "anvil"), sqlb.Set(shopPrice, price))))
	}
	release := func(gen int, price int64) migrate.Contribution {
		return migrate.Contribution{Owner: shopOwner, Generation: gen, Tables: shopTables(), Statements: []migrate.Statement{seed(price)}}
	}
	if _, err := migrate.Auto(ctx, db, cfg, release(1, 5)); err != nil {
		t.Fatal(err)
	}
	_, ran, _, _ := statementRow(t, db, "seed_widget")
	res, err := migrate.Auto(ctx, db, cfg, release(2, 9))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Findings) != 1 || res.Findings[0].Object != `statement "seed_widget"` || !strings.Contains(res.Findings[0].Message, "changed after it ran") {
		t.Fatalf("findings %+v", res.Findings)
	}
	for _, c := range res.Applied {
		if c.Object == `statement "seed_widget"` {
			t.Fatalf("the changed Once ran again:\n%s", res.Applied.Text())
		}
	}
	if rows, sum, _, _ := statementRow(t, db, "seed_widget"); rows != 1 || sum != ran {
		t.Fatalf("the Once's row: %d rows, checksum %s, want its first %s", rows, sum, ran)
	}
	var price int64
	if err := db.QueryRow(`SELECT price FROM widgets WHERE id = 1`).Scan(&price); err != nil || price != 5 {
		t.Fatalf("the seeded widget's price %d, %v: want 5, as the first text wrote it", price, err)
	}
	if err := migrate.Check(ctx, db, cfg, release(2, 9)); err != nil {
		t.Fatalf("Check with a changed Once: %v", err)
	}
	st, err := migrate.Inspect(ctx, db, cfg, release(2, 9))
	if err != nil || !slices.Equal(st[0].Changed, []string{"statement/seed_widget"}) || len(st[0].Pending) != 0 {
		t.Fatalf("Inspect: %+v, %v", st, err)
	}
}

// TestStatements_AOnceThatRanAsItsFormerTextIsDone is the same change with
// Formerly naming the script the Once ran as: the row counts as this
// statement having run, so it is not run again, is no finding and is not in
// Inspect's Changed, and Check passes. A third text with neither is the
// finding again.
func TestStatements_AOnceThatRanAsItsFormerTextIsDone(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	insert := func(price int64) migrate.EngineScript {
		return migrate.Write(sqlb.NewInsert(pg.Dialect{}).Into(shopW).Row(
			sqlb.Set(shopID, int64(1)), sqlb.Set(shopSKU, "w-1"), sqlb.Set(shopName, "anvil"), sqlb.Set(shopPrice, price)))
	}
	release := func(gen int, s migrate.Statement) migrate.Contribution {
		return migrate.Contribution{Owner: shopOwner, Generation: gen, Tables: shopTables(), Statements: []migrate.Statement{s}}
	}
	first := release(1, migrate.Once("seed_widget", insert(5)))
	if _, err := migrate.Auto(ctx, db, cfg, first); err != nil {
		t.Fatal(err)
	}
	_, ran, _, _ := statementRow(t, db, "seed_widget")
	second := release(2, migrate.Once("seed_widget", insert(9)).Formerly(insert(7)).Formerly(insert(5)))
	res, err := migrate.Auto(ctx, db, cfg, second)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Findings) != 0 {
		t.Fatalf("findings %+v, want none: the Once ran as its former text", res.Findings)
	}
	for _, c := range res.Applied {
		if c.Object == `statement "seed_widget"` {
			t.Fatalf("the Once ran again:\n%s", res.Applied.Text())
		}
	}
	if rows, sum, _, _ := statementRow(t, db, "seed_widget"); rows != 1 || sum != ran {
		t.Fatalf("the Once's row: %d rows, checksum %s, want its first %s", rows, sum, ran)
	}
	if err := migrate.Check(ctx, db, cfg, second); err != nil {
		t.Fatalf("Check: %v", err)
	}
	st, err := migrate.Inspect(ctx, db, cfg, second)
	if err != nil || len(st[0].Changed) != 0 || len(st[0].Pending) != 0 {
		t.Fatalf("Inspect: %+v, %v", st, err)
	}
	res, err = migrate.Auto(ctx, db, cfg, release(3, migrate.Once("seed_widget", insert(11)).Formerly(insert(7))))
	if err != nil || len(res.Findings) != 1 || !strings.Contains(res.Findings[0].Message, "changed after it ran") {
		t.Fatalf("a text whose Formerly is not the one it ran as: findings %+v, %v", res.Findings, err)
	}
}
