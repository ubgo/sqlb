package enginetest

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// Status before the first start, with data steps. A module's last numbered
// release ran a data migration, 0002_prices_in_cents, and the switching
// release moved its UPDATE into a Once statement marked IsMigration, plus a
// second statement DoneBy the same migration. Auto, on a database the last
// numbered release migrated, adopts the old ledger and records both
// statements without running them, writing only ledger rows. So every
// read-only answer given before that first Auto must already say the
// database needs nothing: Inspect's Pending, StatusOf, Check, PlanDB, a dry
// run's changes and the command line's status --strict, the start-up gates
// an application runs before it migrates. On a database older than the
// migration the IsMigration statement is real work and every one of them
// reports it. After Auto, the same answers. On every engine, from both kinds
// of old ledger: the central ledger in place, and a table of the module's own
// whose rows a Translate renames, as a library with its own ledger switches.

// firstStartPrefix names this file's tables, ledger and lock.
const firstStartPrefix = "sf"

// firstStartLegacy is the module's own old ledger table.
const firstStartLegacy = firstStartPrefix + "_old_migrations"

// pricedWidgets is the widgets table with the price column the numbered
// migrations made and the statements write.
func pricedWidgets(e autoEngine) (migrate.Table, sqlb.Table, sqlb.Expr[int64]) {
	w := widgetsT(firstStartPrefix)
	price := sqlb.Col[int64](w, "price")
	return e.widgets(firstStartPrefix, ddl.Column(price).Default(int64(0))), w, price
}

// numberedReleases is the module's numbered migrations under owner, as its
// last numbered release ran them: the table, then the prices into cents.
func numberedReleases(t *testing.T, e autoEngine, owner string) (create, cents migrate.Migration) {
	t.Helper()
	table, w, _ := pricedWidgets(e)
	script, err := migrate.Install(migrate.Contribution{Owner: owner, Tables: []migrate.Table{table}})
	if err != nil {
		t.Fatal(err)
	}
	q := e.d.QuoteIdent
	create = migrate.Migration{Owner: owner, Name: "0001_widgets", Script: script}
	cents = migrate.Migration{Owner: owner, Name: "0002_prices_in_cents", Script: ddl.Script{{
		SQL: "UPDATE " + q(w.Name) + " SET " + q("price") + " = " + q("price") + " * 100", Transactional: true}}}
	return create, cents
}

// firstStartSource is where the numbered releases recorded their rows.
type firstStartSource struct {
	name string
	// owner is the owner the numbered releases recorded their rows under.
	owner string
	// ledger is the Ledger they ran with.
	ledger func(e autoEngine) migrate.Ledger
	// legacy is the switching release's Config.Legacy entry, given Known.
	legacy func(known []migrate.Migration) migrate.LegacyLedger
}

// firstStartSources are the two old ledgers a module switches from.
var firstStartSources = []firstStartSource{
	{
		name: "in place", owner: "acme/widgets",
		ledger: func(e autoEngine) migrate.Ledger {
			return mustLedger(e, firstStartPrefix+"_ledger")
		},
		legacy: func(known []migrate.Migration) migrate.LegacyLedger {
			return migrate.LegacyLedger{Owner: "acme/widgets", Known: known}
		},
	},
	{
		name: "own table", owner: "widgets",
		ledger: func(e autoEngine) migrate.Ledger {
			return mustLedger(e, firstStartLegacy)
		},
		legacy: func(known []migrate.Migration) migrate.LegacyLedger {
			return migrate.LegacyLedger{Table: firstStartLegacy, Owner: "acme/widgets", Known: known,
				Translate: func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
					if r.Owner == "widgets" {
						r.Owner = "acme/widgets"
					}
					return r, nil
				}}
		},
	},
}

// mustLedger is a Ledger of table on e under its engine lock.
func mustLedger(e autoEngine, table string) migrate.Ledger {
	l, err := migrate.NewLedger(e.d, table, migrate.EngineLock(e.d, table))
	if err != nil {
		panic(err)
	}
	return l
}

// firstStartDB is the database the numbered releases left on e, from src:
// the table, two widgets priced 5 and 7, and, when cents is true, the
// prices into cents, which made them 500 and 700. It returns the database,
// the URL the command line opens and the switching release's Config.
func firstStartDB(t *testing.T, e autoEngine, src firstStartSource, cents bool) (*sql.DB, string, string, migrate.Config) {
	t.Helper()
	driver, url := cliDatabase(t, e)
	db := freshAutoDB(t, e, firstStartPrefix)
	if e.name == render.DialectSQLite {
		db = openURL(t, driver, url)
	}
	for _, table := range []string{firstStartLegacy, firstStartLegacy + "_lock"} {
		drop := "DROP TABLE IF EXISTS " + e.d.QuoteIdent(table)
		_, _ = db.Exec(drop)
		t.Cleanup(func() { _, _ = db.Exec(drop) })
	}
	create, centsStep := numberedReleases(t, e, src.owner)
	l := src.ledger(e)
	migratetest.FromScript(t, db, l, create)
	mustExec(t, db, "INSERT INTO "+e.d.QuoteIdent(widgetsT(firstStartPrefix).Name)+" ("+e.d.QuoteIdent("id")+", "+e.d.QuoteIdent("name")+", "+e.d.QuoteIdent("price")+") VALUES (1, 'anvil', 5), (2, 'bellows', 7)")
	if cents {
		migratetest.FromScript(t, db, l, centsStep)
	}
	known := []migrate.Migration{create, centsStep}
	for i := range known {
		known[i].Owner = ""
	}
	cfg := autoConfig(e, firstStartPrefix)
	cfg.Legacy = []migrate.LegacyLedger{src.legacy(known)}
	return db, driver, url, cfg
}

// switchingRelease is the release that declares the table: the prices into
// cents as the 0002 migration's work, and, with doneBy, a floor on prices
// that the same migration also counted as done.
func switchingRelease(e autoEngine, doneBy bool) migrate.Contribution {
	table, w, price := pricedWidgets(e)
	stmts := []migrate.Statement{
		migrate.Once("prices_in_cents",
			migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(w).Set(sqlb.SetExpr(price, sqlb.Mul(price, sqlb.Param[int64](100)))).All())).
			IsMigration("0002_prices_in_cents"),
	}
	if doneBy {
		stmts = append(stmts, migrate.Once("prices_floor",
			migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(w).Set(sqlb.SetExpr(price, sqlb.Param[int64](100))).Where(sqlb.Less(price, 100)))).
			DoneBy("0002_prices_in_cents"))
	}
	return migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{table}, Statements: stmts}
}

// widgetPrices is every widget's price, by id.
func widgetPrices(t *testing.T, e autoEngine, db *sql.DB) []int64 {
	t.Helper()
	rows, err := db.Query("SELECT " + e.d.QuoteIdent("price") + " FROM " + e.d.QuoteIdent(widgetsT(firstStartPrefix).Name) + " ORDER BY " + e.d.QuoteIdent("id"))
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

// strictStatus runs the command line's status --strict and returns its exit
// code and output.
func strictStatus(t *testing.T, driver, url string, cfg migrate.Config, c migrate.Contribution) (int, string) {
	t.Helper()
	s := &session{t: t, driver: driver, url: url, cfg: cfg, cs: []migrate.Contribution{c}}
	code := s.run("status", "--strict")
	return code, s.log.String()
}

// recordOnly is the detail of a statement recorded without running.
const recordOnly = `done by migration "0002_prices_in_cents", recorded without running`

// needsNothing requires every read-only answer to say the database needs
// nothing for c, and Inspect to list recording, the statements Auto would
// record without running, and adopting rows to adopt.
func needsNothing(t *testing.T, db *sql.DB, driver, url string, cfg migrate.Config, c migrate.Contribution, recording []string, adopting int) {
	t.Helper()
	ctx := t.Context()
	statuses, err := migrate.Inspect(ctx, db, cfg, c)
	if err != nil {
		t.Fatal(err)
	}
	st := statuses[0]
	if st.Refusal != nil || st.Newer || len(st.Unknown) != 0 || len(st.Pending) != 0 || len(st.Findings) != 0 || len(st.Adopting) != adopting {
		t.Fatalf("Inspect: refusal %v, newer %v, unknown %v, adopting %d, pending\n%sfindings %v", st.Refusal, st.Newer, st.Unknown, len(st.Adopting), st.Pending.Text(), st.Findings)
	}
	if got := objects(st.Recording); !slices.Equal(got, recording) {
		t.Fatalf("Inspect's Recording: %v, want %v", got, recording)
	}
	for _, r := range st.Recording {
		if r.Detail != recordOnly || len(r.Script) != 0 {
			t.Fatalf("Inspect's Recording holds %s: %s with %d statements", r.Object, r.Detail, len(r.Script))
		}
	}
	status, err := migrate.StatusOf(statuses)
	if err != nil || !status.Current() {
		t.Fatalf("StatusOf: %+v: %v", status, err)
	}
	if plan := planText(t, db, cfg, c); plan != "nothing to apply\n" {
		t.Fatalf("PlanDB:\n%s", plan)
	}
	if err := migrate.Check(ctx, db, cfg, c); err != nil {
		t.Fatalf("Check: %v", err)
	}
	var lines report
	dry := cfg
	dry.DryRun, dry.Report = true, lines.logger()
	if res, err := migrate.Auto(ctx, db, dry, c); err != nil || len(res.Applied) != 0 || lines.count("migrate: would apply") != len(recording) || lines.count("migrate: would adopt") != adopting {
		t.Fatalf("a dry run applied\n%sreported\n%s%v", res.Applied.Text(), lines.buf.String(), err)
	}
	code, out := strictStatus(t, driver, url, cfg, c)
	if code != cli.ExitOK {
		t.Fatalf("status --strict exit %d, want 0:\n%s", code, out)
	}
	for _, object := range recording {
		if !strings.Contains(out, "  recording: "+object+": "+recordOnly+"\n") {
			t.Fatalf("status --strict does not print %s as recording:\n%s", object, out)
		}
	}
}

// TestStatusBeforeFirstStart_TheLastNumberedReleaseNeedsNothing is a
// database the last numbered release migrated, data step included: before
// the first Auto every read-only answer says it needs nothing and lists the
// two statements as recording; Auto adopts both rows and records both
// statements without running them, the prices staying 500 and 700; after it,
// the same answers with nothing left to record, and a second start writes
// nothing.
func TestStatusBeforeFirstStart_TheLastNumberedReleaseNeedsNothing(t *testing.T) {
	for _, src := range firstStartSources {
		t.Run(src.name, func(t *testing.T) {
			eachAutoEngine(t, firstStartPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				db, driver, url, cfg := firstStartDB(t, e, src, true)
				release := switchingRelease(e, true)
				ledgerBefore := tableExists(t, e, db, firstStartPrefix+"_ledger")
				both := []string{`statement "prices_in_cents"`, `statement "prices_floor"`}

				needsNothing(t, db, driver, url, cfg, release, both, 2)
				if !ledgerBefore && tableExists(t, e, db, firstStartPrefix+"_ledger") {
					t.Fatal("a read-only call created the ledger")
				}

				res, err := migrate.Auto(t.Context(), db, cfg, release)
				if err != nil {
					t.Fatal(err)
				}
				if len(res.Adopted) != 2 || !slices.Equal(objects(res.Applied), both) || len(res.Applied.SQL()) != 0 || len(res.Findings) != 0 {
					t.Fatalf("the first start adopted %d rows, applied\n%sfound %v", len(res.Adopted), res.Applied.Text(), res.Findings)
				}
				if got := widgetPrices(t, e, db); !slices.Equal(got, []int64{500, 700}) {
					t.Fatalf("prices after the first start: %v, want 500 and 700: a statement ran", got)
				}

				needsNothing(t, db, driver, url, cfg, release, nil, 0)
				again, err := migrate.Auto(t.Context(), db, cfg, release)
				if err != nil || len(again.Applied) != 0 || len(again.Adopted) != 0 {
					t.Fatalf("a second start adopted %v, applied\n%s%v", again.Adopted, again.Applied.Text(), err)
				}
			})
		})
	}
}

// TestStatusBeforeFirstStart_AnOlderDatabaseHasTheStepPending is a database
// a numbered release before the data step migrated: the IsMigration
// statement is the work it never got, so every read-only answer reports it
// pending, status --strict fails, and Auto runs it once; after it, nothing is
// pending.
func TestStatusBeforeFirstStart_AnOlderDatabaseHasTheStepPending(t *testing.T) {
	for _, src := range firstStartSources {
		t.Run(src.name, func(t *testing.T) {
			eachAutoEngine(t, firstStartPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				db, driver, url, cfg := firstStartDB(t, e, src, false)
				release := switchingRelease(e, false)
				ctx := t.Context()
				const detail = `run once: the work of migration "0002_prices_in_cents", which this database is older than`

				statuses, err := migrate.Inspect(ctx, db, cfg, release)
				if err != nil {
					t.Fatal(err)
				}
				st := statuses[0]
				if st.Refusal != nil || len(st.Recording) != 0 || len(st.Pending) != 1 || st.Pending[0].Detail != detail || len(st.Adopting) != 1 {
					t.Fatalf("Inspect: refusal %v, adopting %d, recording\n%spending\n%s", st.Refusal, len(st.Adopting), st.Recording.Text(), st.Pending.Text())
				}
				if status, err := migrate.StatusOf(statuses); err != nil || !slices.Equal(status.Pending, []string{`acme/widgets: statement "prices_in_cents"`}) {
					t.Fatalf("StatusOf: %+v: %v", status, err)
				}
				plan, err := migrate.PlanDB(ctx, db, cfg, release)
				if err != nil || len(plan) != 1 || plan[0].Detail != detail || len(plan.SQL()) != 1 {
					t.Fatalf("PlanDB:\n%s%v", plan.Text(), err)
				}
				if err := migrate.Check(ctx, db, cfg, release); !errors.Is(err, migrate.ErrPending) {
					t.Fatalf("Check: %v, want ErrPending", err)
				}
				if code, out := strictStatus(t, driver, url, cfg, release); code != cli.ExitDifference || !strings.Contains(out, `  pending: statement "prices_in_cents": `+detail) {
					t.Fatalf("status --strict exit %d, want 1:\n%s", code, out)
				}

				res, err := migrate.Auto(ctx, db, cfg, release)
				if err != nil || len(res.Adopted) != 1 || len(res.Applied) != 1 || res.Applied[0].Detail != detail {
					t.Fatalf("the first start adopted %d rows, applied\n%s%v", len(res.Adopted), res.Applied.Text(), err)
				}
				if got := widgetPrices(t, e, db); !slices.Equal(got, []int64{500, 700}) {
					t.Fatalf("prices after the first start: %v, want 500 and 700", got)
				}
				needsNothing(t, db, driver, url, cfg, release, nil, 0)
			})
		})
	}
}
