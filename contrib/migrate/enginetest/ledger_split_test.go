package enginetest

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// The way back after adoption, and its end. Adoption only reads an old
// ledger, so its table is the way back by itself; DropLedgerSource ends it
// once the central ledger records every row the table holds, and
// SplitLedger writes the table back from the central ledger for a database
// that must run an older release after the table is gone. Each test runs
// the round trip on every engine: the last numbered release makes the
// database, the switching release adopts, the old table is dropped, split
// writes it back, the numbered release applies nothing, and adopting again
// records nothing.

// splitPrefix names this file's tables, ledger and lock.
const splitPrefix = "ls"

// splitLegacy is the numbered releases' own ledger table, which Ledger.Apply
// wrote.
const splitLegacy = splitPrefix + "_old_migrations"

// splitDB is a database with none of this file's tables on e, which are
// dropped again when the test ends.
func splitDB(t *testing.T, e autoEngine) *sql.DB {
	t.Helper()
	db := freshAutoDB(t, e, splitPrefix)
	drop := func() {
		for _, table := range []string{splitLegacy, splitLegacy + "_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(table))
		}
	}
	drop()
	t.Cleanup(drop)
	return db
}

// splitHistory is the numbered migrations the last numbered release ran:
// the widgets table and a plain ADD COLUMN, which no engine runs twice.
func splitHistory(t *testing.T, e autoEngine, owner string) []migrate.Migration {
	t.Helper()
	ms := completeHistory(t, e)
	for i := range ms {
		ms[i].Script = rebrand(ms[i].Script, completePrefix, splitPrefix)
	}
	return owned(ms, owner)
}

// rebrand is script with every name under the prefix from under to: the
// history completeHistory builds, for this file's tables.
func rebrand(script ddl.Script, from, to string) ddl.Script {
	out := slices.Clone(script)
	for i := range out {
		out[i].SQL = strings.ReplaceAll(out[i].SQL, from+"_", to+"_")
	}
	return out
}

// splitRelease is the switching release: widgets as the last numbered
// release left it.
func splitRelease(e autoEngine) migrate.Contribution {
	return widgetsAt(e, splitPrefix, 1, colorColumn(splitPrefix))
}

// numberedSplitRelease is the last numbered release starting on db: its
// Ledger.Apply over every numbered migration under owner, on its own
// ledger, with the bridge's RefuseUnknown when bridge is true.
func numberedSplitRelease(t *testing.T, e autoEngine, db *sql.DB, owner string, bridge bool) ([]string, error) {
	t.Helper()
	l := mustLedger(e, splitLegacy).WithClock(fixedClock)
	if bridge {
		l = l.RefuseUnknown()
	}
	return l.ApplyDB(t.Context(), db, splitHistory(t, e, owner)...)
}

// dropOld drops the old ledger table by hand, as a person cleaning up
// would, with the table of its SQLite lock.
func dropOld(t *testing.T, e autoEngine, db *sql.DB) {
	t.Helper()
	for _, table := range []string{splitLegacy, splitLegacy + "_lock"} {
		mustExec(t, db, "DROP TABLE IF EXISTS "+e.d.QuoteIdent(table))
	}
}

// TestSplit_TheRoundTrip is the way back for a table Ledger.Apply wrote,
// whose rows adoption copies as they are: adopt, drop the source, split,
// the numbered release applies nothing, adopt again records nothing.
func TestSplit_TheRoundTrip(t *testing.T) {
	eachAutoEngine(t, splitPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
		ctx := t.Context()
		db := splitDB(t, e)
		if applied, err := numberedSplitRelease(t, e, db, "acme/widgets", false); err != nil || len(applied) != 2 {
			t.Fatalf("the last numbered release applied %v: %v", applied, err)
		}
		before := legacyTable(t, db, e.d, splitLegacy)
		cfg := autoConfig(e, splitPrefix)
		cfg.Legacy = []migrate.LegacyLedger{{Table: splitLegacy, Owner: "acme/widgets"}}
		res, err := migrate.Auto(ctx, db, cfg, splitRelease(e))
		if err != nil || len(res.Adopted) != 2 || len(res.Applied) != 0 {
			t.Fatalf("the switching release adopted %+v and applied %+v: %v", res.Adopted, res.Applied, err)
		}
		central := ledgerRows(t, e, db, splitPrefix)

		// While the source is there, splitting writes nothing: it is the
		// way back by itself.
		if rows, err := migrate.SplitLedger(ctx, db, cfg); err != nil || len(rows) != 0 {
			t.Fatalf("split with the source there wrote %+v: %v", rows, err)
		}
		dry := cfg
		dry.DryRun = true
		if found, err := migrate.DropLedgerSource(ctx, db, dry, splitLegacy); err != nil || found != (migrate.SourceLedger{Table: splitLegacy, There: true, Rows: 2}) || !tableExists(t, e, db, splitLegacy) {
			t.Fatalf("a dry drop found %+v: %v", found, err)
		}
		if found, err := migrate.DropLedgerSource(ctx, db, cfg, splitLegacy); err != nil || found != (migrate.SourceLedger{Table: splitLegacy, There: true, Rows: 2}) || tableExists(t, e, db, splitLegacy) {
			t.Fatalf("the drop found %+v: %v", found, err)
		}
		if found, err := migrate.DropLedgerSource(ctx, db, cfg, splitLegacy); err != nil || found != (migrate.SourceLedger{Table: splitLegacy}) {
			t.Fatalf("dropping again found %+v: %v", found, err)
		}
		_, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(splitLegacy+"_lock"))

		if rows, err := migrate.SplitLedger(ctx, db, dry); err != nil || len(rows) != 2 || tableExists(t, e, db, splitLegacy) {
			t.Fatalf("a dry split would write %+v: %v", rows, err)
		}
		rows, err := migrate.SplitLedger(ctx, db, cfg, splitLegacy)
		want := []migrate.CompletedRow{{Owner: "acme/widgets", Name: "0001_widgets", Into: splitLegacy}, {Owner: "acme/widgets", Name: "0002_widgets_color", Into: splitLegacy}}
		if err != nil || !slices.Equal(rows, want) {
			t.Fatalf("the split wrote %+v: %v", rows, err)
		}
		if got := legacyTable(t, db, e.d, splitLegacy); !slices.Equal(got, before) {
			t.Fatalf("the old ledger after the split:\n%s\nwant it as the numbered release wrote it\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
		}
		for _, bridge := range []bool{false, true} {
			if applied, err := numberedSplitRelease(t, e, db, "acme/widgets", bridge); err != nil || len(applied) != 0 {
				t.Fatalf("the numbered release (bridge %t) after the split applied %v: %v", bridge, applied, err)
			}
		}
		if adopted, err := migrate.AdoptLedger(ctx, db, cfg); err != nil || len(adopted) != 0 {
			t.Fatalf("adopting again recorded %+v: %v", adopted, err)
		}
		if res, err := migrate.Auto(ctx, db, cfg, splitRelease(e)); err != nil || len(res.Applied)+len(res.Adopted)+len(res.Completed) != 0 {
			t.Fatalf("the next start: %+v: %v", res, err)
		}
		if got := ledgerRows(t, e, db, splitPrefix); !slices.Equal(got, central) {
			t.Fatalf("the central ledger moved:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(central, "\n"))
		}
		if rows, err := migrate.SplitLedger(ctx, db, cfg); err != nil || len(rows) != 0 {
			t.Fatalf("splitting again wrote %+v: %v", rows, err)
		}
	})
}

// TestSplit_WithoutItTheNumberedReleaseFails is what the split prevents,
// so the round trip is known to test something: with the source dropped,
// the numbered release starts on a database whose ledger it cannot find and
// runs its first migration over the table already there.
func TestSplit_WithoutItTheNumberedReleaseFails(t *testing.T) {
	eachAutoEngine(t, splitPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
		ctx := t.Context()
		db := splitDB(t, e)
		if _, err := numberedSplitRelease(t, e, db, "acme/widgets", false); err != nil {
			t.Fatal(err)
		}
		cfg := autoConfig(e, splitPrefix)
		cfg.Legacy = []migrate.LegacyLedger{{Table: splitLegacy, Owner: "acme/widgets"}}
		if _, err := migrate.Auto(ctx, db, cfg, splitRelease(e)); err != nil {
			t.Fatal(err)
		}
		if _, err := migrate.DropLedgerSource(ctx, db, cfg, splitLegacy); err != nil {
			t.Fatal(err)
		}
		if applied, err := numberedSplitRelease(t, e, db, "acme/widgets", false); err == nil {
			t.Fatalf("with the source dropped and no split the numbered release applied %v and did not fail; the gap is gone or the test is not testing it", applied)
		}
		// The failed start left the ledger table behind, empty or not:
		// the split writes into it what it lacks.
		if _, err := migrate.SplitLedger(ctx, db, cfg); err != nil {
			t.Fatal(err)
		}
		if applied, err := numberedSplitRelease(t, e, db, "acme/widgets", true); err != nil || len(applied) != 0 {
			t.Fatalf("the numbered release after splitting into the table it left applied %v: %v", applied, err)
		}
	})
}

// TestSplit_ATranslatedLedgerKeptComplete is an old ledger whose rows a
// Translate renamed (the numbered releases recorded owner "widgets") and
// which Complete keeps for them: the database was brought forward from an
// earlier numbered release, so the central ledger holds one row adopted
// from the table and one completion recorded. drop-source refuses the
// table Complete keeps; a person drops it by hand; split writes both rows
// back through Complete.Row, as the numbered releases wrote them, and the
// numbered release applies nothing.
func TestSplit_ATranslatedLedgerKeptComplete(t *testing.T) {
	eachAutoEngine(t, splitPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
		ctx := t.Context()
		db := splitDB(t, e)
		history := splitHistory(t, e, "widgets")
		if _, err := mustLedger(e, splitLegacy).WithClock(fixedClock).ApplyDB(ctx, db, history[0]); err != nil {
			t.Fatal(err)
		}
		cfg := autoConfig(e, splitPrefix)
		cfg.Legacy = []migrate.LegacyLedger{{
			Table: splitLegacy, Owner: "acme/widgets", Known: owned(history, "acme/widgets"),
			Translate: func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
				if r.Owner == "widgets" {
					r.Owner = "acme/widgets"
				}
				return r, nil
			},
			Complete: &migrate.LegacyCompletion{Row: func(m migrate.Migration, at time.Time) (migrate.LegacyRow, error) {
				return migrate.LegacyRow{Owner: "widgets", Name: m.Name, Checksum: migrate.Checksum(m.Script), AppliedAt: at.UTC().Format(time.RFC3339Nano)}, nil
			}},
		}}
		res, err := migrate.Auto(ctx, db, cfg, splitRelease(e))
		if err != nil || len(res.Adopted) != 1 || len(res.Completed) != 1 {
			t.Fatalf("the switching release adopted %+v and completed %+v: %v", res.Adopted, res.Completed, err)
		}
		before := legacyTable(t, db, e.d, splitLegacy)
		if len(before) != 2 || !strings.HasPrefix(before[0], "widgets 0001_widgets ") || !strings.HasPrefix(before[1], "widgets 0002_widgets_color ") {
			t.Fatalf("the old ledger after the switch:\n%s", strings.Join(before, "\n"))
		}
		if _, err := migrate.DropLedgerSource(ctx, db, cfg, splitLegacy); !errors.Is(err, migrate.ErrInvalid) || !strings.Contains(err.Error(), "remove Complete before dropping it") || !tableExists(t, e, db, splitLegacy) {
			t.Fatalf("dropping a table Complete keeps: %v", err)
		}
		dropOld(t, e, db)
		rows, err := migrate.SplitLedger(ctx, db, cfg)
		if err != nil || len(rows) != 2 || rows[0].Name != "0001_widgets" || rows[1].Name != "0002_widgets_color" {
			t.Fatalf("the split wrote %+v: %v", rows, err)
		}
		if got := legacyTable(t, db, e.d, splitLegacy); !slices.Equal(got, before) {
			t.Fatalf("the old ledger after the split:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
		}
		for _, bridge := range []bool{false, true} {
			if applied, err := numberedSplitRelease(t, e, db, "widgets", bridge); err != nil || len(applied) != 0 {
				t.Fatalf("the numbered release (bridge %t) after the split applied %v: %v", bridge, applied, err)
			}
		}
		if res, err := migrate.Auto(ctx, db, cfg, splitRelease(e)); err != nil || len(res.Applied)+len(res.Adopted)+len(res.Completed) != 0 {
			t.Fatalf("the next start: %+v: %v", res, err)
		}
	})
}

// TestDropSource_RefusesRowsTheLedgerDoesNotRecord is the drop's guard on
// every engine: before the switch adopts, every row of the table is still
// to adopt; after it, a row of an owner no entry names is recorded only in
// the table. Each refusal names the rows and leaves the table there; once
// the other owner is named and adopted, the drop goes ahead.
func TestDropSource_RefusesRowsTheLedgerDoesNotRecord(t *testing.T) {
	eachAutoEngine(t, splitPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
		ctx := t.Context()
		db := splitDB(t, e)
		if _, err := numberedSplitRelease(t, e, db, "acme/widgets", false); err != nil {
			t.Fatal(err)
		}
		cfg := autoConfig(e, splitPrefix)
		cfg.Legacy = []migrate.LegacyLedger{{Table: splitLegacy, Owner: "acme/widgets"}}
		_, err := migrate.DropLedgerSource(ctx, db, cfg, splitLegacy)
		if !errors.Is(err, migrate.ErrLedgerSourceNotRecorded) || !strings.Contains(err.Error(), "holds 2 rows") || !strings.Contains(err.Error(), "acme/widgets/0001_widgets, acme/widgets/0002_widgets_color") || !tableExists(t, e, db, splitLegacy) {
			t.Fatalf("dropping before the adoption: %v", err)
		}
		if _, err := migrate.Auto(ctx, db, cfg, splitRelease(e)); err != nil {
			t.Fatal(err)
		}
		gadget := migrate.Migration{Owner: "acme/gadgets", Name: "0001_gadgets", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}
		if _, err := mustLedger(e, splitLegacy).WithClock(fixedClock).ApplyDB(ctx, db, gadget); err != nil {
			t.Fatal(err)
		}
		_, err = migrate.DropLedgerSource(ctx, db, cfg, splitLegacy)
		if !errors.Is(err, migrate.ErrLedgerSourceNotRecorded) || !strings.Contains(err.Error(), "holds 1 rows") || !strings.Contains(err.Error(), "acme/gadgets/0001_gadgets") || !tableExists(t, e, db, splitLegacy) {
			t.Fatalf("dropping with another owner's row: %v", err)
		}
		cfg.Legacy = append(cfg.Legacy, migrate.LegacyLedger{Table: splitLegacy, Owner: "acme/gadgets"})
		if _, err := migrate.AdoptLedger(ctx, db, cfg); err != nil {
			t.Fatal(err)
		}
		if found, err := migrate.DropLedgerSource(ctx, db, cfg, splitLegacy); err != nil || found.Rows != 3 || tableExists(t, e, db, splitLegacy) {
			t.Fatalf("the drop once every row is recorded found %+v: %v", found, err)
		}
	})
}

// TestLedgerCommands_OnEveryEngine runs the two commands as an
// application's binary does, through cli.Main: drop-source refused without
// its confirmation, its dry run, the drop, then split's dry run and the
// split, with each exit code and line of output.
func TestLedgerCommands_OnEveryEngine(t *testing.T) {
	eachAutoEngine(t, splitPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
		ctx := t.Context()
		db := splitDB(t, e)
		if _, err := numberedSplitRelease(t, e, db, "acme/widgets", false); err != nil {
			t.Fatal(err)
		}
		cfg := autoConfig(e, splitPrefix)
		cfg.Legacy = []migrate.LegacyLedger{{Table: splitLegacy, Owner: "acme/widgets"}}
		if _, err := migrate.Auto(ctx, db, cfg, splitRelease(e)); err != nil {
			t.Fatal(err)
		}
		driver, url := cliDatabase(t, e)
		if e.name == render.DialectSQLite {
			driver, url = "sqlite", sqlitePath(t, db)
		}
		run := func(args ...string) (int, string) {
			var stdout, stderr bytes.Buffer
			code := cli.Main(ctx, append(args, "--url", url), cli.Config{
				Open:          func(url string) (*sql.DB, error) { return sql.Open(driver, url) },
				Contributions: []migrate.Contribution{splitRelease(e)},
				Migrate:       cfg,
				Stdout:        &stdout, Stderr: &stderr,
			})
			return code, stdout.String() + stderr.String()
		}
		for _, c := range []struct {
			args []string
			code int
			out  string
		}{
			{[]string{"ledger", "drop-source", "--from", splitLegacy}, cli.ExitRefused, "migrate ledger drop-source: dropping " + splitLegacy + " cannot be undone: type the table again with --confirm " + splitLegacy + ", or look first with --dry-run\nhelp prints every command and flag\n"},
			{[]string{"ledger", "drop-source", "--from", splitLegacy, "--dry-run"}, cli.ExitOK, "would drop " + splitLegacy + ": 2 rows, every one recorded in the ledger\n"},
			{[]string{"ledger", "drop-source", "--from", splitLegacy, "--confirm", splitLegacy}, cli.ExitOK, "dropped " + splitLegacy + ": 2 rows, every one recorded in the ledger\n"},
			{[]string{"ledger", "drop-source", "--from", splitLegacy, "--confirm", splitLegacy}, cli.ExitOK, splitLegacy + " is not there: nothing to drop\n"},
			{[]string{"ledger", "split", "--dry-run"}, cli.ExitOK, "would write acme/widgets 0001_widgets into " + splitLegacy + "\nwould write acme/widgets 0002_widgets_color into " + splitLegacy + "\n"},
			{[]string{"ledger", "split", "--from", splitLegacy, "--format", "json"}, cli.ExitOK, `{
  "dry_run": false,
  "split": [
    {
      "owner": "acme/widgets",
      "name": "0001_widgets",
      "into": "` + splitLegacy + `"
    },
    {
      "owner": "acme/widgets",
      "name": "0002_widgets_color",
      "into": "` + splitLegacy + `"
    }
  ]
}
`},
			{[]string{"ledger", "split"}, cli.ExitOK, "nothing to split: every legacy ledger table records what the ledger holds for it\n"},
		} {
			if code, out := run(c.args...); code != c.code || out != c.out {
				t.Errorf("migrate %s: exit %d, want %d; output\n%s\nwant\n%s", strings.Join(c.args, " "), code, c.code, out, c.out)
			}
		}
		if applied, err := numberedSplitRelease(t, e, db, "acme/widgets", true); err != nil || len(applied) != 0 {
			t.Fatalf("the numbered release after the commands applied %v: %v", applied, err)
		}
	})
}

// sqlitePath is the file db, a SQLite database the fixture opened, is in,
// with the foreign-key pragma the fixture sets, for a second opener.
func sqlitePath(t *testing.T, db *sql.DB) string {
	t.Helper()
	var seq int
	var name, file string
	if err := db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil || !filepath.IsAbs(file) {
		t.Fatalf("the SQLite database is not a file: %q: %v", file, err)
	}
	return file + "?_pragma=foreign_keys(1)"
}
