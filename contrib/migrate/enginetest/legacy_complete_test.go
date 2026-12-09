package enginetest

import (
	"database/sql"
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

// An older numbered release starting after Auto made the database. A
// module's numbered releases judged the database by their own ledger only.
// The switching release copies that ledger and never writes it, so on a
// database Auto made fresh the old ledger records nothing, and a numbered
// release started there afterwards (a rollback, a replica not yet replaced)
// runs every numbered migration again over the tables Auto made; its plain
// ADD COLUMN fails on the column already there, on every engine.
// LegacyLedger.Complete records each Known migration in the old ledger, as
// the numbered releases would have, once Auto has made the definitions, so
// the numbered release finds them done and applies nothing. Both start
// orders are run one after the other, never raced.

// completePrefix names this file's tables, ledger and lock.
const completePrefix = "lc"

// completeLegacy is the module's own old ledger table, which Ledger.Apply
// wrote under the old owner name "widgets".
const completeLegacy = completePrefix + "_old_migrations"

// completeHistory is the module's numbered migrations as its last numbered
// release ran them: the widgets table, then a plain ADD COLUMN of color,
// which no engine runs twice.
func completeHistory(t *testing.T, e autoEngine) []migrate.Migration {
	t.Helper()
	create, err := migrate.Install(migrate.Contribution{Owner: "widgets", Tables: []migrate.Table{e.widgets(completePrefix)}})
	if err != nil {
		t.Fatal(err)
	}
	color, err := ddl.NewAlterTable(e.d, widgetsT(completePrefix)).Action(ddl.AddColumn(colorColumn(completePrefix))).Build()
	if err != nil {
		t.Fatal(err)
	}
	return []migrate.Migration{{Name: "0001_widgets", Script: create}, {Name: "0002_widgets_color", Script: color}}
}

// owned is ms under owner, as the release running them lists them.
func owned(ms []migrate.Migration, owner string) []migrate.Migration {
	out := slices.Clone(ms)
	for i := range out {
		out[i].Owner = owner
	}
	return out
}

// completeRelease is the switching release: widgets as the last numbered
// release left it, color included.
func completeRelease(e autoEngine) migrate.Contribution {
	return widgetsAt(e, completePrefix, 1, colorColumn(completePrefix))
}

// completeSource is where the numbered releases recorded their rows, and
// the switching release's Config.Legacy entry for it.
type completeSource struct {
	name string
	// owner is the owner the numbered releases recorded under.
	owner string
	// table is the old ledger's table.
	table string
	// legacy is the entry, completing it when complete is true.
	legacy func(known []migrate.Migration, complete bool) migrate.LegacyLedger
}

// completeSources are the two old ledgers a module switches from: a table
// of its own whose rows a Translate renames, and the central ledger in
// place, which a bridge Ledger reads.
var completeSources = []completeSource{
	{
		name: "own table", owner: "widgets", table: completeLegacy,
		legacy: func(known []migrate.Migration, complete bool) migrate.LegacyLedger {
			l := migrate.LegacyLedger{Table: completeLegacy, Owner: "acme/widgets", Known: known,
				Translate: func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
					if r.Owner == "widgets" {
						r.Owner = "acme/widgets"
					}
					return r, nil
				}}
			if complete {
				l.Complete = &migrate.LegacyCompletion{Row: func(m migrate.Migration, at time.Time) (migrate.LegacyRow, error) {
					return migrate.LegacyRow{Owner: "widgets", Name: m.Name, Checksum: migrate.Checksum(m.Script), AppliedAt: at.UTC().Format(time.RFC3339Nano)}, nil
				}}
			}
			return l
		},
	},
	{
		name: "in place", owner: "acme/widgets", table: completePrefix + "_ledger",
		legacy: func(known []migrate.Migration, complete bool) migrate.LegacyLedger {
			l := migrate.LegacyLedger{Owner: "acme/widgets", Known: known}
			if complete {
				l.Complete = &migrate.LegacyCompletion{}
			}
			return l
		},
	},
}

// completeDB is a database with none of this file's tables on e, which
// are dropped again when the test ends.
func completeDB(t *testing.T, e autoEngine) *sql.DB {
	t.Helper()
	db := freshAutoDB(t, e, completePrefix)
	drop := func() {
		for _, table := range []string{completeLegacy, completeLegacy + "_lock", completePrefix + "_own_migrations"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(table))
		}
	}
	drop()
	t.Cleanup(drop)
	return db
}

// completeConfig is the switching release's run on e from src.
func completeConfig(t *testing.T, e autoEngine, src completeSource, complete bool) migrate.Config {
	cfg := autoConfig(e, completePrefix)
	cfg.Legacy = []migrate.LegacyLedger{src.legacy(completeHistory(t, e), complete)}
	return cfg
}

// numberedRelease is the last numbered release starting: its Ledger.Apply
// with every numbered migration, under its own owner, on its own ledger,
// with the bridge's RefuseUnknown when bridge is true.
func numberedRelease(t *testing.T, e autoEngine, db *sql.DB, src completeSource, bridge bool) ([]string, error) {
	t.Helper()
	l := mustLedger(e, src.table).WithClock(fixedClock)
	if bridge {
		l = l.RefuseUnknown()
	}
	return l.ApplyDB(t.Context(), db, owned(completeHistory(t, e), src.owner)...)
}

// TestComplete_ANumberedReleaseAfterAFreshInstall is the gap and its fix,
// on every engine, from both kinds of old ledger: Auto makes the database
// fresh, then the last numbered release starts. Without Complete it fails
// on the column Auto made; with it, Auto's own run records both numbered
// migrations (in the old table as Ledger.Apply wrote them, and a baseline
// row of each in the central ledger before the owner's state row), the
// numbered release, the bridge's RefuseUnknown included, applies nothing
// and succeeds, and the next Auto writes nothing.
func TestComplete_ANumberedReleaseAfterAFreshInstall(t *testing.T) {
	for _, src := range completeSources {
		t.Run(src.name, func(t *testing.T) {
			eachAutoEngine(t, completePrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				ctx := t.Context()
				db := completeDB(t, e)
				if _, err := migrate.Auto(ctx, db, completeConfig(t, e, src, false), completeRelease(e)); err != nil {
					t.Fatal(err)
				}
				if applied, err := numberedRelease(t, e, db, src, false); err == nil {
					t.Fatalf("without Complete the numbered release ran %v over the tables Auto made and did not fail; the gap is gone or the test is not testing it", applied)
				}
				dropAutoTables(t, e, db, completePrefix)
				db = completeDB(t, e)

				cfg := completeConfig(t, e, src, true)
				statuses, err := migrate.Inspect(ctx, db, cfg, completeRelease(e))
				if err != nil || len(statuses) != 1 || len(statuses[0].Completing) != 2 || statuses[0].Completing[0].Name != "0001_widgets" || statuses[0].Completing[1].Name != "0002_widgets_color" {
					t.Fatalf("Inspect before the first start: %+v: %v", statuses, err)
				}
				var lines report
				dry := cfg
				dry.DryRun, dry.Report = true, lines.logger()
				if _, err := migrate.Auto(ctx, db, dry, completeRelease(e)); err != nil || lines.count("migrate: would record for the numbered releases") != 2 || tableExists(t, e, db, completeLegacy) {
					t.Fatalf("a dry run: %v, reported\n%s", err, lines.buf.String())
				}
				res, err := migrate.Auto(ctx, db, cfg, completeRelease(e))
				wantInto := ""
				if src.table == completeLegacy {
					wantInto = completeLegacy
				}
				if err != nil || len(res.Completed) != 2 || res.Completed[0] != (migrate.CompletedRow{Owner: "acme/widgets", Name: "0001_widgets", Into: wantInto}) ||
					res.Completed[1] != (migrate.CompletedRow{Owner: "acme/widgets", Name: "0002_widgets_color", Into: wantInto}) || len(res.Adopted) != 0 {
					t.Fatalf("Auto completed %+v and adopted %+v: %v", res.Completed, res.Adopted, err)
				}
				// The state row is the owner's last (A5), after the baseline
				// rows completing wrote.
				rows := ledgerRows(t, e, db, completePrefix)
				if n := len(rows); n < 3 || !strings.HasPrefix(rows[n-1], "acme/widgets state/") ||
					rows[n-3] != "acme/widgets 0001_widgets baseline 0 - made by the definitions; recorded for the numbered releases" ||
					rows[n-2] != "acme/widgets 0002_widgets_color baseline 0 - made by the definitions; recorded for the numbered releases" {
					t.Fatalf("the ledger:\n%s", strings.Join(rows, "\n"))
				}
				if src.table == completeLegacy {
					at := fixedClock().Format(time.RFC3339Nano)
					history := completeHistory(t, e)
					want := []string{
						"widgets 0001_widgets " + migrate.Checksum(history[0].Script) + " " + at,
						"widgets 0002_widgets_color " + migrate.Checksum(history[1].Script) + " " + at,
					}
					if got := legacyTable(t, db, e.d, completeLegacy); !slices.Equal(got, want) {
						t.Fatalf("the old ledger:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
					}
				}
				for _, bridge := range []bool{false, true} {
					if applied, err := numberedRelease(t, e, db, src, bridge); err != nil || len(applied) != 0 {
						t.Fatalf("the numbered release (bridge %t) after Complete applied %v: %v", bridge, applied, err)
					}
				}
				res, err = migrate.Auto(ctx, db, cfg, completeRelease(e))
				if err != nil || len(res.Applied)+len(res.Adopted)+len(res.Completed)+len(res.Findings) != 0 {
					t.Fatalf("the second start: %+v: %v", res, err)
				}
				if err := migrate.Check(ctx, db, cfg, completeRelease(e)); err != nil {
					t.Fatalf("Check after the start: %v", err)
				}
			})
		})
	}
}

// TestComplete_TheNumberedReleaseFirst is the other start order: the last
// numbered release makes the database, then Auto starts with Complete.
// Auto adopts both rows and has nothing to complete or apply, and the
// numbered release started again applies nothing.
func TestComplete_TheNumberedReleaseFirst(t *testing.T) {
	for _, src := range completeSources {
		t.Run(src.name, func(t *testing.T) {
			eachAutoEngine(t, completePrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				ctx := t.Context()
				db := completeDB(t, e)
				if applied, err := numberedRelease(t, e, db, src, false); err != nil || len(applied) != 2 {
					t.Fatalf("the numbered release on a fresh database applied %v: %v", applied, err)
				}
				cfg := completeConfig(t, e, src, true)
				statuses, err := migrate.Inspect(ctx, db, cfg, completeRelease(e))
				if err != nil || len(statuses) != 1 || len(statuses[0].Completing) != 0 || len(statuses[0].Adopting) != 2 {
					t.Fatalf("Inspect: %+v: %v", statuses, err)
				}
				res, err := migrate.Auto(ctx, db, cfg, completeRelease(e))
				if err != nil || len(res.Adopted) != 2 || len(res.Completed) != 0 || len(res.Applied) != 0 {
					t.Fatalf("Auto adopted %+v, completed %+v and applied\n%s: %v", res.Adopted, res.Completed, res.Applied.Text(), err)
				}
				if applied, err := numberedRelease(t, e, db, src, true); err != nil || len(applied) != 0 {
					t.Fatalf("the numbered release after Auto applied %v: %v", applied, err)
				}
			})
		})
	}
}

// TestComplete_AnEarlierNumberedReleaseBroughtForward: a database the first
// numbered release made, which recorded only 0001, is adopted and brought
// forward by Auto, which adds color. Complete records 0002, which the old
// ledger lacked, and only that one, so the last numbered release starting
// afterwards applies nothing instead of adding color a second time.
func TestComplete_AnEarlierNumberedReleaseBroughtForward(t *testing.T) {
	src := completeSources[0]
	eachAutoEngine(t, completePrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
		ctx := t.Context()
		db := completeDB(t, e)
		migratetest.FromScript(t, db, mustLedger(e, completeLegacy), owned(completeHistory(t, e), src.owner)[:1]...)
		cfg := completeConfig(t, e, src, true)
		res, err := migrate.Auto(ctx, db, cfg, completeRelease(e))
		if err != nil || len(res.Adopted) != 1 || len(res.Completed) != 1 || res.Completed[0].Name != "0002_widgets_color" ||
			len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeAddColumn {
			t.Fatalf("Auto adopted %+v, completed %+v and applied\n%s: %v", res.Adopted, res.Completed, res.Applied.Text(), err)
		}
		if applied, err := numberedRelease(t, e, db, src, true); err != nil || len(applied) != 0 {
			t.Fatalf("the numbered release after Auto applied %v: %v", applied, err)
		}
		if res, err := migrate.Auto(ctx, db, cfg, completeRelease(e)); err != nil || len(res.Applied)+len(res.Adopted)+len(res.Completed) != 0 {
			t.Fatalf("the second start: %+v: %v", res, err)
		}
	})
}

// ownLedgerTable is the old ledger a module's own runner created and wrote:
// not Ledger.Apply's table, its applied_at text in another layout and its
// checksum another algorithm.
const ownLedgerTable = completePrefix + "_own_migrations"

// ownLedgerCreate is that runner's CREATE TABLE, as LegacyCompletion.Create.
func ownLedgerCreate(e autoEngine) []string {
	q := e.d.QuoteIdent
	text := "VARCHAR(200)"
	if e.name == render.DialectSQLite {
		text = "TEXT"
	}
	return []string{"CREATE TABLE " + q(ownLedgerTable) + " (" + q("owner") + " " + text + " NOT NULL, " + q("name") + " " + text + " NOT NULL, " +
		q("checksum") + " " + text + " NOT NULL, " + q("applied_at") + " " + text + " NOT NULL, PRIMARY KEY (" + q("owner") + ", " + q("name") + "))"}
}

// ownRunner is that module's numbered release starting: it creates its
// table when it is not there, then runs each migration its table does not
// name, recording it, and returns what it ran.
func ownRunner(t *testing.T, e autoEngine, db *sql.DB, history []migrate.Migration) []string {
	t.Helper()
	if !tableExists(t, e, db, ownLedgerTable) {
		for _, q := range ownLedgerCreate(e) {
			mustExec(t, db, q)
		}
	}
	done := map[string]bool{}
	for _, row := range legacyTable(t, db, e.d, ownLedgerTable) {
		if f := strings.Fields(row); len(f) > 2 && f[0] == "widgets" {
			done[f[1]] = true
		}
	}
	var ran []string
	q := e.d.QuoteIdent
	for _, m := range history {
		if done[m.Name] {
			continue
		}
		for _, st := range m.Script {
			mustExec(t, db, st.SQL)
		}
		mustExec(t, db, "INSERT INTO "+q(ownLedgerTable)+" ("+q("owner")+", "+q("name")+", "+q("checksum")+", "+q("applied_at")+") VALUES ('widgets', '"+m.Name+"', '"+legacyChecksum(m)+"', '"+fixedClock().Format(legacyLayout)+"')")
		ran = append(ran, m.Name)
	}
	return ran
}

// ownLegacy is the switching release's entry for the runner's table: a
// Translate checking the runner's checksum and converting its time, and
// Complete with its inverse and the runner's CREATE TABLE.
func ownLegacy(e autoEngine, known []migrate.Migration) migrate.LegacyLedger {
	sums := map[string]migrate.Migration{}
	for _, m := range known {
		sums[m.Name] = m
	}
	return migrate.LegacyLedger{Table: ownLedgerTable, Owner: "acme/widgets", Known: known,
		Translate: func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
			if r.Owner != "widgets" {
				return r, nil
			}
			m, ok := sums[r.Name]
			if !ok || r.Checksum != legacyChecksum(m) {
				return r, migrate.ErrChecksumMismatch
			}
			at, err := time.Parse(legacyLayout, r.AppliedAt)
			if err != nil {
				return r, err
			}
			return migrate.LegacyRow{Owner: "acme/widgets", Name: r.Name, Checksum: migrate.Checksum(m.Script), AppliedAt: at.UTC().Format(time.RFC3339Nano)}, nil
		},
		Complete: &migrate.LegacyCompletion{
			Row: func(m migrate.Migration, at time.Time) (migrate.LegacyRow, error) {
				return migrate.LegacyRow{Owner: "widgets", Name: m.Name, Checksum: legacyChecksum(m), AppliedAt: at.UTC().Format(legacyLayout)}, nil
			},
			Create: ownLedgerCreate(e),
		}}
}

// TestComplete_ATableTheReleasesCreatedThemselves: a module whose numbered
// releases ran their own runner on a table of their own. On a fresh
// install Auto creates that table with LegacyCompletion.Create and writes
// each row in the runner's form; the runner starting afterwards runs
// nothing, and the next Auto adopts nothing, the rows translating back to
// the central ledger's.
func TestComplete_ATableTheReleasesCreatedThemselves(t *testing.T) {
	eachAutoEngine(t, completePrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
		ctx := t.Context()
		db := completeDB(t, e)
		history := completeHistory(t, e)
		cfg := autoConfig(e, completePrefix)
		cfg.Legacy = []migrate.LegacyLedger{ownLegacy(e, history)}
		res, err := migrate.Auto(ctx, db, cfg, completeRelease(e))
		if err != nil || len(res.Completed) != 2 || res.Completed[0].Into != ownLedgerTable {
			t.Fatalf("Auto completed %+v: %v", res.Completed, err)
		}
		if columnShape(t, e, db, ownLedgerTable, "seq") != "" {
			t.Fatal("the runner's table was created as Ledger.Apply's ledger, not by LegacyCompletion.Create")
		}
		at := fixedClock().Format(legacyLayout)
		want := []string{
			"widgets 0001_widgets " + legacyChecksum(history[0]) + " " + at,
			"widgets 0002_widgets_color " + legacyChecksum(history[1]) + " " + at,
		}
		if got := legacyTable(t, db, e.d, ownLedgerTable); !slices.Equal(got, want) {
			t.Fatalf("the runner's table:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if ran := ownRunner(t, e, db, history); len(ran) != 0 {
			t.Fatalf("the runner after Auto ran %v", ran)
		}
		if res, err := migrate.Auto(ctx, db, cfg, completeRelease(e)); err != nil || len(res.Applied)+len(res.Adopted)+len(res.Completed) != 0 {
			t.Fatalf("the second start: %+v: %v", res, err)
		}
	})
}

// TestComplete_ADatabaseAutoMadeBeforeComplete: a database an earlier
// auto-mode release made fresh, without Complete, which every such install
// still is. The release that adds Complete has nothing else to do there:
// Inspect lists the two migrations as Completing and nothing as Pending,
// Check passes before it starts, and its start writes them, with no state
// row, since the definitions did not move; the numbered release starting
// afterwards applies nothing.
func TestComplete_ADatabaseAutoMadeBeforeComplete(t *testing.T) {
	for _, src := range completeSources {
		t.Run(src.name, func(t *testing.T) {
			eachAutoEngine(t, completePrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				ctx := t.Context()
				db := completeDB(t, e)
				if _, err := migrate.Auto(ctx, db, completeConfig(t, e, src, false), completeRelease(e)); err != nil {
					t.Fatal(err)
				}
				before := ledgerRows(t, e, db, completePrefix)
				cfg := completeConfig(t, e, src, true)
				statuses, err := migrate.Inspect(ctx, db, cfg, completeRelease(e))
				if err != nil || len(statuses) != 1 || len(statuses[0].Completing) != 2 || len(statuses[0].Pending) != 0 || len(statuses[0].Recording) != 0 {
					t.Fatalf("Inspect: %+v: %v", statuses, err)
				}
				if err := migrate.Check(ctx, db, cfg, completeRelease(e)); err != nil {
					t.Fatalf("Check before the start: %v", err)
				}
				res, err := migrate.Auto(ctx, db, cfg, completeRelease(e))
				if err != nil || len(res.Completed) != 2 || len(res.Applied) != 0 {
					t.Fatalf("Auto completed %+v and applied\n%s: %v", res.Completed, res.Applied.Text(), err)
				}
				after := ledgerRows(t, e, db, completePrefix)
				if len(after) != len(before)+2 || !slices.Equal(after[:len(before)], before) || strings.Contains(strings.Join(after[len(before):], "\n"), "state/") {
					t.Fatalf("the ledger went from\n%s\nto\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
				}
				if applied, err := numberedRelease(t, e, db, src, true); err != nil || len(applied) != 0 {
					t.Fatalf("the numbered release after Auto applied %v: %v", applied, err)
				}
			})
		})
	}
}

// optionMigration is a numbered migration only releases with an option
// turned on ran: its work, renaming every widget, moved into a Once
// statement marked IsMigration that the switching release adds only with
// the option.
const optionMigration = "0003_widgets_renamed"

// optionHistory is completeHistory with optionMigration last.
func optionHistory(t *testing.T, e autoEngine) []migrate.Migration {
	h := completeHistory(t, e)
	return append(h, migrate.Migration{Name: optionMigration, Script: ddl.Script{{SQL: "UPDATE " + e.d.QuoteIdent(widgetsT(completePrefix).Name) + " SET " + e.d.QuoteIdent("name") + " = 'renamed'", Transactional: true}}})
}

// optionRelease is the switching release, with the option's statement when
// on is true.
func optionRelease(e autoEngine, on bool) migrate.Contribution {
	c := completeRelease(e)
	if on {
		w := widgetsT(completePrefix)
		c.Statements = []migrate.Statement{migrate.Once("widgets_renamed",
			migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(w).Set(sqlb.Set(sqlb.Col[string](w, "name"), "renamed")).All())).IsMigration(optionMigration)}
	}
	return c
}

// TestComplete_AnOptionsMigration: a database Auto made with the option
// off, then a release with it on. With LegacyCompletion.Made leaving the
// option's migration out while it is off, the old ledger holds only what a
// numbered release with the option off would have recorded. With or
// without Made, turning the option on runs the option's statement: a
// baseline row completing wrote says the definitions made a migration, not
// that it ran, so it never counts for IsMigration.
func TestComplete_AnOptionsMigration(t *testing.T) {
	for _, made := range []bool{true, false} {
		t.Run(map[bool]string{true: "Made", false: "without Made"}[made], func(t *testing.T) {
			eachAutoEngine(t, completePrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				ctx := t.Context()
				db := completeDB(t, e)
				config := func(on bool) migrate.Config {
					cfg := autoConfig(e, completePrefix)
					l := completeSources[0].legacy(optionHistory(t, e), true)
					if made {
						l.Complete.Made = func(m migrate.Migration) bool { return on || m.Name != optionMigration }
					}
					cfg.Legacy = []migrate.LegacyLedger{l}
					return cfg
				}
				res, err := migrate.Auto(ctx, db, config(false), optionRelease(e, false))
				want := 3
				if made {
					want = 2
				}
				if err != nil || len(res.Completed) != want {
					t.Fatalf("Auto with the option off completed %+v: %v", res.Completed, err)
				}
				if got := len(legacyTable(t, db, e.d, completeLegacy)); got != want {
					t.Fatalf("the old ledger holds %d rows, want %d", got, want)
				}
				mustExec(t, db, "INSERT INTO "+e.d.QuoteIdent(widgetsT(completePrefix).Name)+" ("+e.d.QuoteIdent("id")+", "+e.d.QuoteIdent("name")+") VALUES (1, 'anvil')")
				res, err = migrate.Auto(ctx, db, config(true), optionRelease(e, true))
				if err != nil || len(res.Applied) != 1 || strings.Contains(res.Applied[0].Detail, "recorded without running") {
					t.Fatalf("Auto with the option on applied\n%s: %v", res.Applied.Text(), err)
				}
				var name string
				if err := db.QueryRow("SELECT " + e.d.QuoteIdent("name") + " FROM " + e.d.QuoteIdent(widgetsT(completePrefix).Name)).Scan(&name); err != nil || name != "renamed" {
					t.Fatalf("the widget is named %q (%v): the option's statement did not run", name, err)
				}
				if got := len(legacyTable(t, db, e.d, completeLegacy)); got != 3 {
					t.Fatalf("with the option on the old ledger holds %d rows, want 3", got)
				}
			})
		})
	}
}
