package enginetest

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/pg"
)

// A ledger with no LedgerConfig.Schema is the connection's schema's own, also
// where a later schema of the search_path holds another application's: a
// statement that names the table alone finds that one until the first run made
// its own, and a prepared one goes on finding it.

// searchPathDBs is two pools beside two schemas of their own: shared, on the
// second alone, and app, whose search_path is the first and then the second.
func searchPathDBs(t *testing.T) (shared, app *sql.DB) {
	t.Helper()
	admin := openEnv(t, "pgx", "SQLB_PG_DSN")
	u, err := url.Parse(os.Getenv("SQLB_PG_DSN"))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Skip("SKIPPED, NOT PASSED: SQLB_PG_DSN is not a postgres:// URL, so the case cannot set a search_path of its own")
	}
	s := suffix(t)
	own, other := "own_"+s, "other_"+s
	mustExec(t, admin, "CREATE SCHEMA "+own+"; CREATE SCHEMA "+other)
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + own + " CASCADE; DROP SCHEMA " + other + " CASCADE") })
	open := func(path string) *sql.DB {
		v := *u
		q := v.Query()
		q.Set("search_path", path)
		v.RawQuery = q.Encode()
		db, err := sql.Open("pgx", v.String())
		if err != nil {
			t.Fatal(err)
		}
		// One connection, so the statements PlanDB prepared are Auto's.
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	return open(other), open(own + "," + other)
}

// TestAuto_AnotherLedgerOnTheSearchPath_Postgres calls PlanDB and then Auto on
// one pool whose search_path holds another application's ledger after its own
// schema. Auto planned over the one and judged the plan by the other, and
// planned again for ever.
func TestAuto_AnotherLedgerOnTheSearchPath_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	shared, app := searchPathDBs(t)
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	theirs := tenantTables()
	theirs.Owner = "acme/other"
	if _, err := migrate.Auto(ctx, shared, cfg, theirs); err != nil {
		t.Fatal(err)
	}
	ours := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{autoEngines()["postgres"].widgets("lsp")}}
	st, err := migrate.Inspect(ctx, app, cfg, ours)
	if err != nil || len(st) != 1 || st[0].Recorded != 0 {
		t.Fatalf("Inspect before the first run: %+v (%v)", st, err)
	}
	if plan, err := migrate.PlanDB(ctx, app, cfg, ours); err != nil || len(plan) != 1 {
		t.Fatalf("PlanDB: %v\n%s", err, plan.Text())
	}
	if res, err := migrate.Auto(ctx, app, cfg, ours); err != nil || len(res.Applied) != 1 {
		t.Fatalf("Auto: %v, applied\n%s", err, res.Applied.Text())
	}
	if err := migrate.Check(ctx, app, cfg, ours); err != nil {
		t.Errorf("Check: %v", err)
	}
	var rows int
	if err := shared.QueryRow("SELECT count(*) FROM sqlb_migrations WHERE owner = 'acme/widgets'").Scan(&rows); err != nil || rows != 0 {
		t.Errorf("the other ledger holds %d rows of this one (%v)", rows, err)
	}
}

// TestLedger_AnotherLedgerOnTheSearchPath_Postgres is the same for a Ledger's
// own calls: Applied and then Apply on one pool. The other application ran a
// migration of the same owner and name, a library both use, and Apply read it
// for its own and ran nothing.
func TestLedger_AnotherLedgerOnTheSearchPath_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	shared, app := searchPathDBs(t)
	l, err := migrate.NewLedger(pg.Dialect{}, "", migrate.EngineLock(pg.Dialect{}, "lsp_"+suffix(t)))
	if err != nil {
		t.Fatal(err)
	}
	m := migrationOf("0001_notes", "CREATE TABLE lsp_notes (id INTEGER)")
	m.Owner = "acme/notes"
	if _, err := l.ApplyDB(ctx, shared, m); err != nil {
		t.Fatal(err)
	}
	if rows, err := l.AppliedDB(ctx, app); err != nil || len(rows) != 0 {
		t.Errorf("Applied before the first run: %v (%v), want none", rows, err)
	}
	if ran, err := l.ApplyDB(ctx, app, m); err != nil || len(ran) != 1 {
		t.Errorf("Apply ran %v (%v), want the migration", ran, err)
	}
	var own bool
	if err := app.QueryRow("SELECT to_regclass(current_schema() || '.lsp_notes') IS NOT NULL").Scan(&own); err != nil || !own {
		t.Errorf("the migration's table is in the connection's schema: %v (%v)", own, err)
	}
}
