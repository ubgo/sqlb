package enginetest

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// A module whose older releases numbered their keys with bigserial and serial
// switches to Auto on Postgres: the tables are declared with pg.BigSerial and
// pg.Serial and adopted with no change, wherever the sequence's name no
// longer follows the table (a schema off the search_path, a renamed table,
// names cut to fit 63 bytes), and the same declaration creates the tables on
// an empty database. Run on Postgres 17 and 18 through SQLB_PG_DSN, each case
// in a schema of its own.

// serialTables are the tables as the older release made them, in the
// connection's schema and in app, then sk_old renamed to sk_gadgets.
func serialTables(app, long, longCol string) []string {
	return []string{
		`CREATE TABLE sk_widgets (id bigserial PRIMARY KEY, n serial, name text NOT NULL)`,
		`CREATE TABLE ` + app + `.sk_orders (id bigserial PRIMARY KEY, widget_id bigint NOT NULL)`,
		`CREATE TABLE sk_old (id bigserial PRIMARY KEY)`,
		`ALTER TABLE sk_old RENAME TO sk_gadgets`,
		`CREATE TABLE ` + long + ` (` + longCol + ` bigserial)`,
	}
}

// serialOwner declares the tables with pg.BigSerial and pg.Serial, and at
// generation 2 gives sk_gadgets a bigserial column it did not have.
func serialOwner(app, long, longCol string, gen int) migrate.Contribution {
	w, o, g, l := sqlb.Table{Name: "sk_widgets"}, sqlb.Table{Schema: app, Name: "sk_orders"}, sqlb.Table{Name: "sk_gadgets"}, sqlb.Table{Name: long}
	wID, wN, wName := sqlb.Col[int64](w, "id"), sqlb.Col[int32](w, "n"), sqlb.Col[string](w, "name")
	oID, oWidget := sqlb.Col[int64](o, "id"), sqlb.Col[int64](o, "widget_id")
	gID, lID := sqlb.Col[int64](g, "id"), sqlb.Col[int64](l, longCol)
	big := pg.BigSerial[int64]()
	gadgets := []ddl.ColumnSpec{ddl.Column(gID).As(big)}
	if gen > 1 {
		gadgets = append(gadgets, ddl.Column(sqlb.Col[int64](g, "seq")).As(big))
	}
	return migrate.Contribution{Owner: "acme/serials", Generation: gen, Tables: []migrate.Table{
		pg.CreateTable(w).Column(ddl.Column(wID).As(big), ddl.Column(wN).As(pg.Serial[int32]()), ddl.Column(wName)).Clause(pg.PrimaryKey(wID)),
		pg.CreateTable(o).Column(ddl.Column(oID).As(big), ddl.Column(oWidget)).Clause(pg.PrimaryKey(oID)),
		pg.CreateTable(g).Columns(gadgets).Clause(pg.PrimaryKey(gID)),
		pg.CreateTable(l).Column(ddl.Column(lID).As(big)),
	}}
}

// serialSchemaDB is a Postgres database scoped to a schema of its own, and
// the name of a second schema, off its search_path, dropped at the end.
func serialSchemaDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	var current string
	if err := db.QueryRow(`SELECT current_schema()`).Scan(&current); err != nil {
		t.Fatal(err)
	}
	app := current + "_app"
	if _, err := db.Exec(`CREATE SCHEMA ` + app); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA ` + app + ` CASCADE`) })
	return db, app
}

// TestAuto_AdoptsSerialKeys makes the tables with bigserial and serial,
// gives them rows, and runs Auto with the declaration: no change, no
// finding, only the owner's state row, and a second run silent. Generation 2
// adds a bigserial column to sk_gadgets, which numbers its rows, and the plan
// is empty after it. Then the declaration on an empty database creates the
// tables with their sequences, and its second run is silent too.
func TestAuto_AdoptsSerialKeys(t *testing.T) {
	ctx := context.Background()
	long, longCol := "sk_"+strings.Repeat("w", 57), strings.Repeat("c", 30)
	e := autoEngines()[render.DialectPostgres]
	cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: migrate.LedgerConfig{Table: "sk_ledger"}, Clock: fixedClock}

	db, app := serialSchemaDB(t)
	for _, s := range append(serialTables(app, long, longCol),
		`INSERT INTO sk_gadgets DEFAULT VALUES`, `INSERT INTO sk_gadgets DEFAULT VALUES`, `INSERT INTO sk_widgets (name) VALUES ('a')`) {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	c := serialOwner(app, long, longCol, 1)
	res, err := migrate.Auto(ctx, db, cfg, c)
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("the first run: applied\n%s\nfindings %v, %v; want nothing", res.Applied.Text(), res.Findings, err)
	}
	want := []string{"acme/serials state/1 state 1 - state: 4 tables"}
	if got := ledgerRows(t, e, db, "sk"); !slices.Equal(got, want) {
		t.Fatalf("the ledger holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if again, err := migrate.Auto(ctx, db, cfg, c); err != nil || len(again.Applied) != 0 || len(again.Findings) != 0 {
		t.Fatalf("the second run: applied\n%s\nfindings %v, %v", again.Applied.Text(), again.Findings, err)
	}
	if got := ledgerRows(t, e, db, "sk"); !slices.Equal(got, want) {
		t.Fatalf("the second run wrote rows:\n  %s", strings.Join(got, "\n  "))
	}

	gen2 := serialOwner(app, long, longCol, 2)
	res, err = migrate.Auto(ctx, db, cfg, gen2)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeAddColumn || len(res.Findings) != 0 {
		t.Fatalf("generation 2: applied\n%s\nfindings %v, %v; want the bigserial column added", res.Applied.Text(), res.Findings, err)
	}
	var numbered int
	if err := db.QueryRow(`SELECT count(DISTINCT seq) FROM sk_gadgets WHERE seq IS NOT NULL`).Scan(&numbered); err != nil || numbered != 2 {
		t.Errorf("the added bigserial numbered %d of 2 rows, %v", numbered, err)
	}
	if text := planText(t, db, cfg, gen2); text != "nothing to apply\n" {
		t.Errorf("PlanDB after generation 2:\n%s", text)
	}

	fresh, freshApp := serialSchemaDB(t)
	c = serialOwner(freshApp, long, longCol, 1)
	res, err = migrate.Auto(ctx, fresh, cfg, c)
	if err != nil || len(res.Applied) != 4 {
		t.Fatalf("the run on an empty database: applied\n%s\n%v; want four tables created", res.Applied.Text(), err)
	}
	var owned int
	if err := fresh.QueryRow(`SELECT count(*) FROM pg_depend WHERE deptype = 'a' AND classid = 'pg_class'::regclass AND objid IN (SELECT oid FROM pg_class WHERE relkind = 'S')
		AND refobjid IN ('sk_widgets'::regclass, '` + freshApp + `.sk_orders'::regclass, 'sk_gadgets'::regclass, '` + long + `'::regclass)`).Scan(&owned); err != nil || owned != 5 {
		t.Errorf("the created tables own %d sequences, %v; want 5", owned, err)
	}
	if res, err := migrate.Auto(ctx, fresh, cfg, c); err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Errorf("the second run on the created tables: applied\n%s\nfindings %v, %v", res.Applied.Text(), res.Findings, err)
	}
}
