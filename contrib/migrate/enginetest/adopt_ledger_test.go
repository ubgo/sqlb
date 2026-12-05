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
	"github.com/ubgo/sqlb/render"
)

// Milestone M1 of phase 1: an application module whose tables were made by
// numbered migrations through Ledger.Apply, with their rows in the central
// ledger, switches to declaring its tables and one Auto call. This is the
// synthetic version of the real case (a module with sixteen migrations and a
// declaration a test proved equal to them): widgets and orders, five
// migrations of plain SQL written the way such a module wrote them, and the
// same tables declared with pg.CreateTable carrying their indexes. Run on
// Postgres 17 and 18 through SQLB_PG_DSN, each case in a schema of its own.

// shopOwner is the module the milestone switches.
const shopOwner = "acme/shop"

// shopMigrations are the older release's numbered migrations. uniqueName
// and partialName are the names its two widgets indexes were built under,
// so a case can build them under names the declaration does not use.
func shopMigrations(uniqueName, partialName string) []migrate.Migration {
	script := func(stmts ...string) ddl.Script {
		var s ddl.Script
		for _, st := range stmts {
			s = append(s, ddl.Statement{SQL: st, Transactional: true})
		}
		return s
	}
	return []migrate.Migration{
		{Owner: shopOwner, Name: "0001_widgets", Script: script(
			`CREATE TABLE widgets (id bigint NOT NULL PRIMARY KEY, sku text NOT NULL, name text NOT NULL, price bigint NOT NULL DEFAULT 0, CONSTRAINT widgets_price_nonnegative CHECK (price >= 0))`)},
		{Owner: shopOwner, Name: "0002_widgets_sku", Script: script(
			`CREATE UNIQUE INDEX ` + uniqueName + ` ON widgets (sku)`)},
		{Owner: shopOwner, Name: "0003_orders", Script: script(
			`CREATE TABLE orders (id bigint NOT NULL PRIMARY KEY, widget_id bigint NOT NULL, quantity bigint NOT NULL, CONSTRAINT orders_widget_fk FOREIGN KEY (widget_id) REFERENCES widgets (id))`,
			`CREATE INDEX orders_by_widget ON orders (widget_id)`)},
		{Owner: shopOwner, Name: "0004_widgets_deleted_at", Script: script(
			`ALTER TABLE widgets ADD COLUMN deleted_at timestamptz`,
			`CREATE INDEX `+partialName+` ON widgets (name) WHERE deleted_at IS NULL`)},
		{Owner: shopOwner, Name: "0005_orders_status", Script: script(
			`ALTER TABLE orders ADD COLUMN status text NOT NULL DEFAULT 'new'`)},
	}
}

// shopTables is the new release's declaration of the same two tables, each
// carrying its indexes.
func shopTables() []migrate.Table {
	w, o := sqlb.Table{Name: "widgets"}, sqlb.Table{Name: "orders"}
	id, sku, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "sku"), sqlb.Col[string](w, "name")
	price, deletedAt := sqlb.Col[int64](w, "price"), sqlb.Col[*time.Time](w, "deleted_at")
	widgets := pg.CreateTable(w).
		Column(ddl.Column(id), ddl.Column(sku), ddl.Column(name), ddl.Column(price).Default(0), ddl.Column(deletedAt)).
		Clause(pg.PrimaryKey(id), pg.Check(ddl.TableConstraint{Table: w, Name: "widgets_price_nonnegative"}, sqlb.GreaterEq(price, 0))).
		Index(
			pg.CreateIndex(pg.Index{Name: "widgets_sku_key"}, w).OnColumns(sku).Unique(),
			pg.CreateIndex(pg.Index{Name: "widgets_live_by_name"}, w).OnColumns(name).Where(sqlb.IsNull(deletedAt)),
		)
	oid, widget := sqlb.Col[int64](o, "id"), sqlb.Col[int64](o, "widget_id")
	quantity, status := sqlb.Col[int64](o, "quantity"), sqlb.Col[string](o, "status")
	orders := pg.CreateTable(o).
		Column(ddl.Column(oid), ddl.Column(widget), ddl.Column(quantity), ddl.Column(status).Default("new")).
		Clause(pg.PrimaryKey(oid), pg.ForeignKey(ddl.TableConstraint{Table: o, Name: "orders_widget_fk"}, pg.RefPair(widget, id))).
		Index(pg.CreateIndex(pg.Index{Name: "orders_by_widget"}, o).OnColumns(widget))
	return []migrate.Table{widgets, orders}
}

// shopAt is the new release's contribution: the declaration and no
// migrations, the list the module deletes once it switches.
func shopAt() migrate.Contribution {
	return migrate.Contribution{Owner: shopOwner, Generation: 1, Tables: shopTables()}
}

// openPGX is the pgx opener migratetest.Postgres takes.
func openPGX(dsn string) (*sql.DB, error) { return sql.Open("pgx", dsn) }

// olderShop is a fresh schema holding what the older release left: the five
// migrations applied by the Ledger that release ran them with, the default
// ledger table under its default lock, and that Ledger.
func olderShop(t *testing.T, uniqueName, partialName string) (*sql.DB, migrate.Ledger) {
	t.Helper()
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	old, err := migrate.NewLedger(pg.Dialect{}, migrate.DefaultLedgerTable, migrate.EngineLock(pg.Dialect{}, migrate.DefaultLedgerTable))
	if err != nil {
		t.Fatal(err)
	}
	migratetest.FromScript(t, db, old, shopMigrations(uniqueName, partialName)...)
	return db, old
}

// centralRows is the central ledger read with SQL of the test's own, in
// the order of its rows: owner, name, kind, generation and detail, a missing
// value written as -.
func centralRows(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT owner, name, coalesce(kind, '-'), coalesce(generation, 0), coalesce(detail, '-') FROM sqlb_migrations ORDER BY seq NULLS FIRST, applied_at, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var owner, name, kind, detail string
		var gen int64
		if err := rows.Scan(&owner, &name, &kind, &gen, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s %s %d %s", owner, name, kind, gen, detail))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestAdoptLedger_TheConsumerCanSwitch is milestone M1, step by step.
func TestAdoptLedger_TheConsumerCanSwitch(t *testing.T) {
	db, old := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}

	// Without adoption the new release refuses: the five rows are migrations
	// it does not list. This is why AdoptLedger exists.
	if _, err := migrate.Auto(ctx, db, cfg, shopAt()); !errors.Is(err, migrate.ErrUnknownMigration) {
		t.Fatalf("Auto before adoption: %v, want ErrUnknownMigration", err)
	}

	adopted, err := adoptFrom(ctx, db, cfg, migrate.LegacyLedger{Owner: shopOwner})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range adopted {
		if a.From != "" || a.Owner != shopOwner {
			t.Errorf("adopted %+v, want a row of %s converted in place", a, shopOwner)
		}
		names = append(names, a.Name)
	}
	if want := []string{"0001_widgets", "0002_widgets_sku", "0003_orders", "0004_widgets_deleted_at", "0005_orders_status"}; !slices.Equal(names, want) {
		t.Fatalf("adopted %v, want %v", names, want)
	}

	res, err := migrate.Auto(ctx, db, cfg, shopAt())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 0 || len(res.Findings) != 0 || len(res.Older) != 0 {
		t.Fatalf("the first Auto after adoption applied\n%sand found %v, older %v; want nothing", res.Applied.Text(), res.Findings, res.Older)
	}
	want := []string{
		"acme/shop 0001_widgets baseline 0 adopted in place",
		"acme/shop 0002_widgets_sku baseline 0 adopted in place",
		"acme/shop 0003_orders baseline 0 adopted in place",
		"acme/shop 0004_widgets_deleted_at baseline 0 adopted in place",
		"acme/shop 0005_orders_status baseline 0 adopted in place",
		"acme/shop state/1 state 1 state: 2 tables",
	}
	if got := centralRows(t, db); !slices.Equal(got, want) {
		t.Fatalf("the ledger after the switch:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A second start writes nothing, and the read-only gate agrees.
	res, err = migrate.Auto(ctx, db, cfg, shopAt())
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("the second Auto applied\n%sfound %v: %v", res.Applied.Text(), res.Findings, err)
	}
	if got := centralRows(t, db); !slices.Equal(got, want) {
		t.Fatalf("the second Auto wrote to the ledger:\n%s", strings.Join(got, "\n"))
	}
	if err := migrate.Check(ctx, db, cfg, shopAt()); err != nil {
		t.Fatal(err)
	}
	// Adopting again, as the start path does on every start, finds nothing.
	if again, err := adoptFrom(ctx, db, cfg, migrate.LegacyLedger{Owner: shopOwner}); err != nil || len(again) != 0 {
		t.Fatalf("a second adoption adopted %v: %v", again, err)
	}

	// The older release, still running beside the new one during the
	// rolling deploy, keeps starting: its bridge Ledger finds its five
	// migrations recorded with their checksums and judges no row unknown.
	applied, err := old.RefuseUnknown().ApplyDB(ctx, db, shopMigrations("widgets_sku_key", "widgets_live_by_name")...)
	if err != nil || len(applied) != 0 {
		t.Fatalf("the older release's start applied %v: %v", applied, err)
	}
	st, err := old.StatusDB(ctx, db, shopMigrations("widgets_sku_key", "widgets_live_by_name")...)
	if err != nil || !st.Current() {
		t.Fatalf("the older release's status: %+v, %v", st, err)
	}
}

// TestAdoptLedger_RenamedIndexesAreRefused is the milestone run on a
// database whose migrations named two indexes otherwise than the
// declaration does: equal by columns, which is what a test comparing keys by
// shape proved, and different by name, which is how the plan matches. The
// run refuses rather than build a second copy of each, and says which live
// index each declared one is.
func TestAdoptLedger_RenamedIndexesAreRefused(t *testing.T) {
	db, _ := olderShop(t, "widgets_sku_uq", "widgets_name_live")
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	if _, err := adoptFrom(ctx, db, cfg, migrate.LegacyLedger{Owner: shopOwner}); err != nil {
		t.Fatal(err)
	}
	before := centralRows(t, db)
	_, err := migrate.Auto(ctx, db, cfg, shopAt())
	if !errors.Is(err, migrate.ErrRefused) {
		t.Fatalf("Auto: %v, want ErrRefused", err)
	}
	for _, want := range []string{
		`index "widgets_sku_key": the database has index "widgets_sku_uq" with the same shape and no definition declares it`,
		`RenameIndex(<the index>, "widgets_sku_uq")`,
		`index "widgets_live_by_name": the database has index "widgets_name_live" with the same shape`,
		`RenameIndex(<the index>, "widgets_name_live")`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q:\n%v", want, err)
		}
	}
	if got := centralRows(t, db); !slices.Equal(got, before) {
		t.Errorf("a refused run wrote to the ledger:\n%s", strings.Join(got, "\n"))
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'widgets'`).Scan(&n); err != nil || n != 3 {
		t.Errorf("widgets has %d indexes (%v), want its key and the two it had", n, err)
	}
}

// legacyLayout is the layout of the applied_at a foreign ledger writes, not
// RFC 3339, which a Translate converts.
const legacyLayout = time.DateTime

// legacyChecksum is the foreign ledger's own algorithm: not Checksum.
func legacyChecksum(m migrate.Migration) string {
	return "v0:" + migrate.Checksum(m.Script)[:16]
}

// TestAdoptLedger_FromAnotherTable copies a library's own ledger into the
// central one on every engine, through a translator: the library recorded
// its rows under its own owner names, with its own checksum and time layout,
// and two owners in one table.
func TestAdoptLedger_FromAnotherTable(t *testing.T) {
	eachAutoEngine(t, "al", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "al")
		source := "al_lib_migrations"
		q := e.d.QuoteIdent
		_, _ = db.Exec("DROP TABLE IF EXISTS " + q(source))
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + q(source)) })

		// A library's migrations, as its new release still lists them, and
		// the names its old ledger used for the two owners.
		notes := migrate.Migration{Owner: "acme/widgets", Name: "0001_notes", Script: ddl.Script{{SQL: "CREATE TABLE " + q("al_notes") + " (" + q("id") + " BIGINT NOT NULL PRIMARY KEY)", Transactional: true}}}
		tags := migrate.Migration{Owner: "acme/widgets/tags", Name: "0001_tags", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}
		script := map[string]migrate.Migration{"core/0001_notes": notes, "tags/0001_tags": tags}
		owners := map[string]string{"core": "acme/widgets", "tags": "acme/widgets/tags"}
		translate := func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
			m, ok := script[r.Owner+"/"+r.Name]
			if !ok {
				return migrate.LegacyRow{}, fmt.Errorf("no migration %s/%s", r.Owner, r.Name)
			}
			if legacyChecksum(m) != r.Checksum {
				return migrate.LegacyRow{}, fmt.Errorf("%s/%s ran as another script", r.Owner, r.Name)
			}
			at, err := time.Parse(legacyLayout, r.AppliedAt)
			if err != nil {
				return migrate.LegacyRow{}, err
			}
			return migrate.LegacyRow{Owner: owners[r.Owner], Name: r.Name, Checksum: migrate.Checksum(m.Script), AppliedAt: at.Format(time.RFC3339Nano)}, nil
		}
		libLedger := func(owner string) migrate.LegacyLedger {
			return migrate.LegacyLedger{Table: source, Owner: owner, Translate: translate}
		}

		// A fresh install has no source table: nothing to adopt.
		if got, err := adoptFrom(ctx, db, cfg, libLedger("acme/widgets")); err != nil || len(got) != 0 {
			t.Fatalf("adopting from a missing table: %v, %v", got, err)
		}

		mustExec(t, db, "CREATE TABLE "+q(source)+" ("+q("owner")+" VARCHAR(100) NOT NULL, "+q("name")+" VARCHAR(100) NOT NULL, "+q("checksum")+" VARCHAR(100) NOT NULL, "+q("applied_at")+" VARCHAR(40) NOT NULL)")
		mustExec(t, db, notes.Script[0].SQL)
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + q("al_notes")) })
		insert := "INSERT INTO " + q(source) + " VALUES (" + e.d.Placeholder(1) + ", " + e.d.Placeholder(2) + ", " + e.d.Placeholder(3) + ", " + e.d.Placeholder(4) + ")"
		mustExec(t, db, insert, "tags", "0001_tags", legacyChecksum(tags), "2026-11-02 10:00:00")
		mustExec(t, db, insert, "core", "0001_notes", legacyChecksum(notes), "2026-11-01 10:00:00")
		sourceBefore := legacyTable(t, db, e.d, source)

		// One owner at a time: each LegacyLedger takes only the rows its
		// Translate gives its owner, though the table holds both.
		want := []migrate.AdoptedRow{
			{Owner: "acme/widgets", Name: "0001_notes", Checksum: migrate.Checksum(notes.Script), AppliedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), From: source},
			{Owner: "acme/widgets/tags", Name: "0001_tags", Checksum: migrate.Checksum(tags.Script), AppliedAt: time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC), From: source},
		}
		for i, owner := range []string{"acme/widgets", "acme/widgets/tags"} {
			got, err := adoptFrom(ctx, db, cfg, libLedger(owner))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0] != want[i] {
				t.Fatalf("adopting %s adopted\n%+v\nwant\n%+v", owner, got, want[i])
			}
		}
		rows := []string{
			"acme/widgets 0001_notes baseline 0 - adopted from al_lib_migrations",
			"acme/widgets/tags 0001_tags baseline 0 - adopted from al_lib_migrations",
		}
		if got := ledgerRows(t, e, db, "al"); !slices.Equal(got, rows) {
			t.Fatalf("the ledger:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(rows, "\n"))
		}
		if got := legacyTable(t, db, e.d, source); !slices.Equal(got, sourceBefore) {
			t.Errorf("the source table changed:\n%v\nwas\n%v", got, sourceBefore)
		}

		// Again: every row is there with its checksum, so nothing.
		if again, err := adoptFrom(ctx, db, cfg, libLedger("acme/widgets"), libLedger("acme/widgets/tags")); err != nil || len(again) != 0 {
			t.Fatalf("adopting twice adopted %v: %v", again, err)
		}

		// The library's new release still lists its migration: the baseline
		// row counts as applied, so Auto runs nothing; and the owner that no
		// longer lists one is not refused for it.
		withNotes := widgetsAt(e, "al", 1)
		withNotes.Migrations = []migrate.Migration{{Name: notes.Name, Script: notes.Script}}
		res, err := migrate.Auto(ctx, db, cfg, withNotes, migrate.Contribution{Owner: "acme/widgets/tags", Generation: 1})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range res.Applied {
			if strings.HasPrefix(c.Object, "migration ") {
				t.Errorf("Auto ran the adopted migration %s", c.Object)
			}
		}

		// A row whose checksum disagrees with the ledger's stops the
		// adoption, and nothing is recorded, not even a row adopted before
		// it in the same call: the library's 0001_notes is now another
		// script, and its old ledger says so.
		more := migrate.Migration{Owner: "acme/widgets/tags", Name: "0002_more", Script: ddl.Script{{SQL: "SELECT 2", Transactional: true}}}
		script["tags/0002_more"] = more
		mustExec(t, db, insert, "tags", "0002_more", legacyChecksum(more), "2026-11-03 10:00:00")
		script["core/0001_notes"] = tags
		mustExec(t, db, "UPDATE "+q(source)+" SET "+q("checksum")+" = "+e.d.Placeholder(1)+" WHERE "+q("name")+" = "+e.d.Placeholder(2), legacyChecksum(tags), "0001_notes")
		before := ledgerRows(t, e, db, "al")
		if _, err := adoptFrom(ctx, db, cfg, libLedger("acme/widgets/tags"), libLedger("acme/widgets")); !errors.Is(err, migrate.ErrChecksumMismatch) {
			t.Fatalf("adopting a changed checksum: %v, want ErrChecksumMismatch", err)
		}
		if got := ledgerRows(t, e, db, "al"); !slices.Equal(got, before) {
			t.Errorf("a refused adoption recorded rows:\n%s", strings.Join(got, "\n"))
		}
	})
}

// TestAdoptLedger_InPlaceOnEveryEngine converts an owner's rows in place on
// every engine and leaves every other owner's rows as they were.
func TestAdoptLedger_InPlaceOnEveryEngine(t *testing.T) {
	eachAutoEngine(t, "ai", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "ai")
		l, err := migrate.NewLedger(e.d, "ai_ledger", migrate.EngineLock(e.d, "ai_ledger"))
		if err != nil {
			t.Fatal(err)
		}
		created, err := e.widgets("ai").Build()
		if err != nil {
			t.Fatal(err)
		}
		mine := migrate.Migration{Owner: "acme/widgets", Name: "0001_widgets", Script: created}
		theirs := migrate.Migration{Owner: "acme/other", Name: "0001_nothing", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}
		migratetest.FromScript(t, db, l.WithClock(fixedClock), mine, theirs)
		got, err := adoptFrom(ctx, db, cfg, migrate.LegacyLedger{Owner: "acme/widgets"})
		if err != nil || len(got) != 1 || got[0].Name != "0001_widgets" || got[0].Checksum != migrate.Checksum(mine.Script) || !got[0].AppliedAt.Equal(fixedClock()) {
			t.Fatalf("adopted %+v: %v", got, err)
		}
		want := []string{
			"acme/other 0001_nothing - 0 - -",
			"acme/widgets 0001_widgets baseline 0 - adopted in place",
		}
		if got := ledgerRows(t, e, db, "ai"); !slices.Equal(got, want) {
			t.Fatalf("the ledger:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "ai", 1)); err != nil {
			t.Fatalf("Auto on the adopted owner: %v", err)
		}
		// A baseline was verified once, at adoption, and never again: the
		// owner still listing the migration with a script rewritten since
		// is neither run nor reported.
		rewritten := widgetsAt(e, "ai", 1)
		rewritten.Migrations = []migrate.Migration{{Name: mine.Name, Script: append(ddl.Script{{SQL: "SELECT 1", Transactional: true}}, mine.Script...)}}
		res, err := migrate.Auto(ctx, db, cfg, rewritten)
		if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
			t.Fatalf("Auto with the adopted migration rewritten applied\n%sfound %v: %v", res.Applied.Text(), res.Findings, err)
		}
		if _, err := l.RefuseUnknown().ApplyDB(ctx, db, mine); err != nil {
			t.Fatalf("the bridge Ledger on the adopted owner: %v", err)
		}
	})
}

// adoptFrom is AdoptLedger with from as cfg.Legacy, for a case that adopts
// one source at a time.
func adoptFrom(ctx context.Context, db *sql.DB, cfg migrate.Config, from ...migrate.LegacyLedger) ([]migrate.AdoptedRow, error) {
	cfg.Legacy = from
	return migrate.AdoptLedger(ctx, db, cfg)
}

// mustExec runs one statement, failing the test on an error.
func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// legacyTable is every row of a legacy ledger table, sorted.
func legacyTable(t *testing.T, db *sql.DB, d render.Dialect, table string) []string {
	t.Helper()
	rows, err := db.Query("SELECT " + d.QuoteIdent("owner") + ", " + d.QuoteIdent("name") + ", " + d.QuoteIdent("checksum") + ", " + d.QuoteIdent("applied_at") + " FROM " + d.QuoteIdent(table))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var a, b, c, e string
		if err := rows.Scan(&a, &b, &c, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.Join([]string{a, b, c, e}, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}
