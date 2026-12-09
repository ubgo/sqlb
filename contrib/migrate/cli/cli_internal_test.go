package cli

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// widgets is a valid contribution: one table, so a run validates it and
// then needs the database.
func widgets() migrate.Contribution {
	t := sqlb.Table{Name: "widgets"}
	id := sqlb.Col[int64](t, "id")
	return migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{pg.CreateTable(t).Column(ddl.Column(id)).Clause(pg.PrimaryKey(id))}}
}

// errNoServer is what every connection of an unreachable database fails
// with.
var errNoServer = errors.New("faultdb: no server at that address")

// unreachable is a database/sql connector whose every connection fails, and
// counts how many were tried: the fault a command meets when the database
// cannot be reached, and the proof a refusal tried none.
type unreachable struct{ tries *atomic.Int32 }

// Connect fails, counting the try.
func (u unreachable) Connect(context.Context) (driver.Conn, error) {
	u.tries.Add(1)
	return nil, errNoServer
}

// Driver is the connector's driver, which opens nothing either.
func (u unreachable) Driver() driver.Driver { return u }

// Open fails, as Connect does.
func (u unreachable) Open(string) (driver.Conn, error) { return u.Connect(context.Background()) }

// harness runs Main with a Config whose Open hands out unreachable
// databases, counting opens and connection tries, and captures the output.
type harness struct {
	opens, tries atomic.Int32
	opened       []string
	stdout       bytes.Buffer
	stderr       bytes.Buffer
	// dir is Config.MigrationsDir; empty is the default.
	dir string
}

// config is the Config Main runs with: widgets on Postgres, and an Open
// that records the URL and returns an unreachable database.
func (h *harness) config() Config {
	return Config{
		Open: func(url string) (*sql.DB, error) {
			h.opens.Add(1)
			h.opened = append(h.opened, url)
			return sql.OpenDB(unreachable{&h.tries}), nil
		},
		Contributions: []migrate.Contribution{widgets()},
		Migrate:       migrate.Config{Dialect: pg.Dialect{}},
		Migrations:    &migrate.Directory{},
		MigrationsDir: h.dir,
		Stdout:        &h.stdout, Stderr: &h.stderr,
	}
}

// commandLine is c's command line up to its flags, with the flags and the
// argument it cannot run without: the words of its name, for ledger
// drop-source the table and its confirmation, for prune the owner, and a
// versioned command's positional argument.
func commandLine(c command) []string {
	args := strings.Fields(c.name)
	if c.oneFrom {
		args = append(args, "--from", "old_migrations", "--confirm", "old_migrations")
	}
	if c.prune {
		args = append(args, "--owner", "acme/search")
	}
	switch c.arg {
	case "NAME":
		args = append(args, "next")
	case "VERSION":
		args = append(args, "20261209100000")
	}
	return args
}

// TestMain_RefusesACommandLineBeforeOpening is every command line Main cannot
// run: each returns ExitRefused, says why on Stderr with the pointer to help,
// prints nothing on Stdout and opens no database.
func TestMain_RefusesACommandLineBeforeOpening(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	for _, c := range []struct {
		name string
		args []string
		// cfg changes the harness's Config.
		cfg  func(*Config)
		says string
	}{
		{"no command", nil, nil, "migrate: no command given"},
		{"an unknown command", []string{"migrate"}, nil, `migrate: unknown command "migrate"`},
		{"an unknown flag", []string{"plan", "--url", "x", "--verbose"}, nil, "migrate plan: flag provided but not defined: -verbose"},
		{"--owner on apply", []string{"apply", "--url", "x", "--owner", "acme/widgets"}, nil, "migrate apply: --owner is refused on apply: an apply always runs every owner"},
		{"--strict on plan", []string{"plan", "--url", "x", "--strict"}, nil, "migrate plan: flag provided but not defined: -strict"},
		{"--lock-wait on status", []string{"status", "--url", "x", "--lock-wait", "1s"}, nil, "migrate status: flag provided but not defined: -lock-wait"},
		{"--format on sql", []string{"sql", "--url", "x", "--format", "json"}, nil, "migrate sql: flag provided but not defined: -format"},
		{"another format", []string{"plan", "--url", "x", "--format", "yaml"}, nil, `migrate plan: --format is text or json, not "yaml"`},
		{"an owner no contribution has", []string{"status", "--url", "x", "--owner", "acme/widget"}, nil, `migrate status: --owner "acme/widget": no contribution has this owner`},
		{"app with no extensions declared", []string{"plan", "--url", "x", "--owner", "app"}, nil, `migrate plan: --owner "app": no contribution has this owner`},
		{"an argument after the flags", []string{"plan", "--url", "x", "widgets"}, nil, `migrate plan: unexpected argument "widgets"`},
		{"no database", []string{"plan"}, nil, "migrate plan: no database: pass --url or set DATABASE_URL"},
		{"no opener", []string{"plan", "--url", "x"}, func(c *Config) { c.Open = nil }, "migrate plan: cli.Config.Open is nil"},
		{"a bad duration", []string{"apply", "--url", "x", "--lock-timeout", "soon"}, nil, `migrate apply: invalid value "soon" for flag -lock-timeout`},
		{"ledger alone", []string{"ledger"}, nil, "migrate ledger: no subcommand given: split or drop-source"},
		{"an unknown ledger command", []string{"ledger", "merge", "--url", "x"}, nil, `migrate: unknown command "ledger merge"`},
		{"--lock-timeout on ledger split", []string{"ledger", "split", "--url", "x", "--lock-timeout", "1s"}, nil, "migrate ledger split: flag provided but not defined: -lock-timeout"},
		{"--owner on ledger split", []string{"ledger", "split", "--url", "x", "--owner", "acme/widgets"}, nil, "migrate ledger split: flag provided but not defined: -owner"},
		{"--confirm on ledger split", []string{"ledger", "split", "--url", "x", "--confirm", "old"}, nil, "migrate ledger split: flag provided but not defined: -confirm"},
		{"drop-source with no --from", []string{"ledger", "drop-source", "--url", "x", "--dry-run"}, nil, "migrate ledger drop-source: --from names the one legacy ledger table to drop, once"},
		{"drop-source with two --from", []string{"ledger", "drop-source", "--url", "x", "--from", "a", "--from", "b", "--dry-run"}, nil, "migrate ledger drop-source: --from names the one legacy ledger table to drop, once"},
		{"drop-source with no --confirm", []string{"ledger", "drop-source", "--url", "x", "--from", "old_migrations"}, nil, "migrate ledger drop-source: dropping old_migrations cannot be undone: type the table again with --confirm old_migrations"},
		{"drop-source confirming another table", []string{"ledger", "drop-source", "--url", "x", "--from", "old_migrations", "--confirm", "old_migration"}, nil, "migrate ledger drop-source: dropping old_migrations cannot be undone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var h harness
			cfg := h.config()
			if c.cfg != nil {
				c.cfg(&cfg)
			}
			if code := Main(t.Context(), c.args, cfg); code != ExitRefused {
				t.Errorf("exit %d, want %d", code, ExitRefused)
			}
			if !strings.HasPrefix(h.stderr.String(), c.says) || !strings.HasSuffix(h.stderr.String(), "\n"+seeHelp) {
				t.Errorf("stderr is %q, want it to start %q and end with the pointer to help", h.stderr.String(), c.says)
			}
			if h.stdout.Len() > 0 || h.opens.Load() > 0 {
				t.Errorf("printed %q and opened %d databases", h.stdout.String(), h.opens.Load())
			}
		})
	}
}

// TestMain_Help prints the usage on Stdout and exits ExitOK, as the command
// or as any command's flag; the usage names every command and every exit
// code.
func TestMain_Help(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}, {"plan", "-h"}, {"apply", "--help"}, {"ledger", "split", "-h"}} {
		var h harness
		if code := Main(t.Context(), args, h.config()); code != ExitOK || h.stdout.String() != usage || h.stderr.Len() > 0 {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", args, code, h.stdout.String(), h.stderr.String())
		}
	}
	for _, c := range commands {
		if !strings.Contains(usage, "\n  "+c.name+" ") {
			t.Errorf("the usage does not list %s", c.name)
		}
	}
	for code := ExitOK; code <= ExitDatabase; code++ {
		if !strings.Contains(usage, fmt.Sprintf("\n  %d  ", code)) {
			t.Errorf("the usage does not say what exit %d means", code)
		}
	}
}

// TestMain_ADatabaseThatCannotBeReachedIsExitDatabase runs every command on
// a database whose every connection fails: each tries one, prints the
// driver's error and exits ExitDatabase. An Open that fails, for --url or
// --direct-url, is ExitDatabase too, and the direct pool is the one
// --direct-url names.
func TestMain_ADatabaseThatCannotBeReachedIsExitDatabase(t *testing.T) {
	for _, c := range commands {
		if c.noDB {
			// diff, check and rebase read no database.
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			var h harness
			cfg := h.config()
			if c.from {
				cfg.Migrate.Legacy = []migrate.LegacyLedger{{Table: "old_migrations", Owner: "acme/widgets"}}
			}
			code := Main(t.Context(), append(commandLine(c), "--url", "postgres://db/shop", "--direct-url", "postgres://direct/shop"), cfg)
			if code != ExitDatabase || !strings.Contains(h.stderr.String(), errNoServer.Error()) || h.tries.Load() == 0 {
				t.Errorf("exit %d after %d tries, stderr %q", code, h.tries.Load(), h.stderr.String())
			}
			if got := strings.Join(h.opened, " "); got != "postgres://db/shop postgres://direct/shop" {
				t.Errorf("opened %s", got)
			}
		})
	}
	for _, failing := range []string{"postgres://db/shop", "postgres://direct/shop"} {
		var h harness
		cfg := h.config()
		open := cfg.Open
		cfg.Open = func(url string) (*sql.DB, error) {
			if url == failing {
				return nil, errors.New("pgx: cannot parse the URL")
			}
			return open(url)
		}
		code := Main(t.Context(), []string{"plan", "--url", "postgres://db/shop", "--direct-url", "postgres://direct/shop"}, cfg)
		if code != ExitDatabase || !strings.Contains(h.stderr.String(), "pgx: cannot parse the URL") || h.tries.Load() > 0 {
			t.Errorf("Open failing for %s: exit %d, stderr %q, %d tries", failing, code, h.stderr.String(), h.tries.Load())
		}
	}
}

// TestMain_AnInvalidContributionIsRefused is a contribution migrate
// refuses: ExitRefused, with migrate's reason, and no connection tried, on
// every command that plans. The ledger commands read Config.Legacy and no
// contribution, so a contribution cannot stop them: they are the way back
// from a release, whatever its definitions; TestMain_AnInvalidLegacyLedger
// is theirs.
func TestMain_AnInvalidContributionIsRefused(t *testing.T) {
	for _, c := range commands {
		if c.from || c.name == "rebase" {
			// rebase refuses a version the directory lacks first.
			continue
		}
		h := harness{dir: t.TempDir()}
		cfg := h.config()
		cfg.Contributions = []migrate.Contribution{{Owner: "app", Generation: 1}}
		rest := []string{"--url", "x"}
		if c.noDB {
			rest = nil
		}
		code := Main(t.Context(), append(commandLine(c), rest...), cfg)
		if code != ExitRefused || !strings.Contains(h.stderr.String(), "migrate: refused") || h.tries.Load() > 0 {
			t.Errorf("%s: exit %d, stderr %q, %d tries", c.name, code, h.stderr.String(), h.tries.Load())
		}
	}
}

// TestMain_AnInvalidLegacyLedger is a Config.Legacy the ledger commands
// refuse before a connection: an entry with no owner, a --from no entry
// names, a Translate with no Complete.Row to split by, and a table an entry
// keeps complete to drop. Each is ExitRefused with migrate's reason.
func TestMain_AnInvalidLegacyLedger(t *testing.T) {
	translate := func(r migrate.LegacyRow) (migrate.LegacyRow, error) { return r, nil }
	known := []migrate.Migration{{Name: "0001", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}}
	for _, c := range []struct {
		name   string
		args   []string
		legacy []migrate.LegacyLedger
		says   string
	}{
		{"no owner", []string{"ledger", "split"}, []migrate.LegacyLedger{{Table: "old_migrations"}}, "names no Owner"},
		{"an unknown --from", []string{"ledger", "split", "--from", "other"}, []migrate.LegacyLedger{{Table: "old_migrations", Owner: "acme/widgets"}}, `"other": no entry of Config.Legacy names this table`},
		{"a Translate with no inverse", []string{"ledger", "split"}, []migrate.LegacyLedger{{Table: "old_migrations", Owner: "acme/widgets", Translate: translate}}, "needs Complete.Row"},
		{"a table kept complete", []string{"ledger", "drop-source", "--from", "old_migrations", "--confirm", "old_migrations"},
			[]migrate.LegacyLedger{{Table: "old_migrations", Owner: "acme/widgets", Known: known, Complete: &migrate.LegacyCompletion{}}}, "remove Complete before dropping it"},
		{"a table no entry names", []string{"ledger", "drop-source", "--from", "other", "--dry-run"}, []migrate.LegacyLedger{{Table: "old_migrations", Owner: "acme/widgets"}}, "no entry of Config.Legacy names this table"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var h harness
			cfg := h.config()
			cfg.Migrate.Legacy = c.legacy
			code := Main(t.Context(), append(c.args, "--url", "x"), cfg)
			if code != ExitRefused || !strings.Contains(h.stderr.String(), c.says) || h.tries.Load() > 0 {
				t.Errorf("exit %d, stderr %q, %d tries", code, h.stderr.String(), h.tries.Load())
			}
		})
	}
}

// TestMain_URLFromTheEnvironment reads DATABASE_URL when --url is not given,
// and --url wins over it.
func TestMain_URLFromTheEnvironment(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://env/shop")
	var h harness
	Main(t.Context(), []string{"status"}, h.config())
	Main(t.Context(), []string{"status", "--url", "postgres://flag/shop"}, h.config())
	if got := strings.Join(h.opened, " "); got != "postgres://env/shop postgres://flag/shop" {
		t.Errorf("opened %s", got)
	}
}

// TestParse_FlagsChangeACopyOfTheConfig is each flag reaching the field it
// names in the run's migrate.Config, a flag not given leaving the
// application's value, and the application's Config left as it was.
func TestParse_FlagsChangeACopyOfTheConfig(t *testing.T) {
	var h harness
	cfg := h.config()
	cfg.Migrate.Ledger = migrate.LedgerConfig{Table: "shop_ledger", Schema: "shop", Lock: migrate.LockConfig{Wait: time.Minute}}
	cfg.Migrate.LockTimeout = 3 * time.Second
	apply, _ := commandNamed("apply")

	inv, err := parse(apply, []string{"--url", "x", "--allow-drop", "--allow-type-change", "--ledger-table", "other_ledger", "--ledger-schema", "other", "--lock-wait", "5s", "--lock-timeout", "1s", "--format", "json"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := inv.runConfig
	if !r.AllowDrop || !r.AllowTypeChange || r.Ledger.Table != "other_ledger" || r.Ledger.Schema != "other" || r.Ledger.Lock.Wait != 5*time.Second || r.LockTimeout != time.Second || !inv.json {
		t.Errorf("the flags gave %+v, json %v", r, inv.json)
	}
	if cfg.Migrate.AllowDrop || cfg.Migrate.Ledger.Table != "shop_ledger" || cfg.Migrate.Ledger.Schema != "shop" || cfg.Migrate.LockTimeout != 3*time.Second {
		t.Errorf("the application's Config changed: %+v", cfg.Migrate)
	}

	inv, err = parse(apply, []string{"--url", "x"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r := inv.runConfig; r.AllowDrop || r.Ledger.Table != "shop_ledger" || r.Ledger.Schema != "shop" || r.Ledger.Lock.Wait != time.Minute || r.LockTimeout != 3*time.Second || inv.json {
		t.Errorf("no flags gave %+v", r)
	}

	inv, err = parse(apply, []string{"--url", "x", "--lock-wait", "-1ns"}, cfg)
	if err != nil || inv.runConfig.Ledger.Lock.Wait != migrate.LockNoWait {
		t.Errorf("a negative --lock-wait is %v (%v), want LockNoWait", inv.runConfig.Ledger.Lock.Wait, err)
	}

	cfg.Migrate.AllowDrop = true
	inv, _ = parse(apply, []string{"--url", "x"}, cfg)
	if !inv.runConfig.AllowDrop {
		t.Error("the application's AllowDrop was lost without the flag")
	}
}

// TestExitCode_EverySentinel maps every sentinel a migrate call can stop
// with, wrapped as a call wraps it: a lock to ExitLocked, a refusal to
// ExitRefused, anything else to ExitDatabase.
func TestExitCode_EverySentinel(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("migrate: acme/widgets: %w", err) }
	for _, err := range refusals {
		if got := exitCode(wrap(err)); got != ExitRefused {
			t.Errorf("%v: exit %d, want ExitRefused", err, got)
		}
	}
	for _, err := range []error{migrate.ErrLocked, migrate.ErrLockTimeout} {
		if got := exitCode(wrap(err)); got != ExitLocked {
			t.Errorf("%v: exit %d, want ExitLocked", err, got)
		}
	}
	// An old ledger drop-source will not drop is the data's refusal: the
	// rows must be adopted first, which running again later does not do.
	if got := exitCode(wrap(migrate.ErrLedgerSourceNotRecorded)); got != ExitRefused {
		t.Errorf("ErrLedgerSourceNotRecorded: exit %d, want ExitRefused", got)
	}
	if got := exitCode(wrap(errors.New("pq: relation does not exist"))); got != ExitDatabase {
		t.Errorf("a database error: exit %d", got)
	}
	if got := exitCode(nil); got != ExitOK {
		t.Errorf("nil: exit %d", got)
	}
}

// TestPlanSQL pins the sql command's script: a header, each change under a
// comment with its owner, generation, object and detail (the application's
// own without a generation), each statement ended by a semicolon, a comment
// before each statement the runner treats specially, and a Go step said to
// have no SQL.
func TestPlanSQL(t *testing.T) {
	changes := migrate.Changes{
		{Owner: "app", Kind: migrate.ChangeCreateExtension, Object: `extension "citext"`, Detail: "create extension",
			Script: ddl.Script{{SQL: `CREATE EXTENSION IF NOT EXISTS "citext"`, Transactional: true}}},
		{Owner: "acme/widgets", Kind: migrate.ChangeAddIndex, Object: `table "widgets" index "widgets_by_name"`, Generation: 2, Detail: "create index, concurrently",
			Script: ddl.Script{{SQL: `CREATE INDEX CONCURRENTLY "widgets_by_name" ON "widgets" ("name")`}}},
		{Owner: "acme/widgets", Object: `migration "0002_backfill"`, Generation: 2,
			Script: ddl.Script{
				{SQL: "PRAGMA foreign_keys=OFF", OutsideTransaction: true},
				{SQL: "CREATE INDEX `widgets_by_name` ON `widgets` (`name`)", Transactional: true, SkipIf: "SELECT 1 FROM information_schema.statistics WHERE index_name = 'widgets_by_name'"},
				{SQL: "PRAGMA foreign_key_check", Transactional: true, MustReturnNoRows: true},
			}},
		{Owner: "acme/widgets", Object: `step "fill_colors"`, Generation: 2, Detail: "Go step, version 1"},
	}
	want := `-- migrate.Auto runs each change below in a transaction of its own, with its ledger row.

-- app: extension "citext": create extension
CREATE EXTENSION IF NOT EXISTS "citext";

-- acme/widgets generation 2: table "widgets" index "widgets_by_name": create index, concurrently
-- cannot run inside a transaction
CREATE INDEX CONCURRENTLY "widgets_by_name" ON "widgets" ("name");

-- acme/widgets generation 2: migration "0002_backfill"
-- run before any transaction is opened
PRAGMA foreign_keys=OFF;
-- skipped when this returns a row: SELECT 1 FROM information_schema.statistics WHERE index_name = 'widgets_by_name'
CREATE INDEX ` + "`widgets_by_name` ON `widgets` (`name`)" + `;
-- a check: any row it returns is a failure
PRAGMA foreign_key_check;

-- acme/widgets generation 2: step "fill_colors": Go step, version 1
-- no SQL: the application runs this step in Go
`
	if got := planSQL(changes); got != want {
		t.Errorf("planSQL is\n%s\nwant\n%s", got, want)
	}
	if got := planSQL(nil); got != "-- nothing to apply\n" {
		t.Errorf("no changes: %q", got)
	}
}

// TestStatusText pins the status command's text for an owner with one of
// everything, the application's extensions without a generation, and no
// owner at all.
func TestStatusText(t *testing.T) {
	at := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	statuses := []migrate.OwnerStatus{
		{Owner: "app", Applied: []migrate.AppliedMigration{{Name: "extension/citext"}}},
		{
			Owner: "acme/widgets", Generation: 2, Recorded: 3, Newer: true,
			Applied:    []migrate.AppliedMigration{{Name: "0001_widgets"}, {Name: "change/2"}, {Name: "state/3"}},
			Adopting:   []migrate.AdoptedRow{{Owner: "acme/widgets", Name: "0001_widgets", AppliedAt: at}, {Owner: "acme/widgets", Name: "0002_sku", AppliedAt: at, From: "widgets_migrations"}},
			Completing: []migrate.CompletedRow{{Owner: "acme/widgets", Name: "0002_sku", Into: "widgets_old_migrations"}, {Owner: "acme/widgets", Name: "0002_sku"}},
			Unknown:    []migrate.AppliedMigration{{Name: "0003_colors"}},
			Breaking:   []migrate.AppliedMigration{{Name: "change/7", Generation: 3, Detail: `table "widgets" column "name": rename column from "title"`}},
			Changed:    []string{"0001_widgets"},
			Recording:  migrate.Changes{{Owner: "acme/widgets", Object: `statement "prices_in_cents"`, Detail: `done by migration "0002_prices_in_cents", recorded without running`}},
			Pending:    migrate.Changes{{Owner: "acme/widgets", Object: `table "widgets" column "color"`, Detail: "add column, nullable"}, {Owner: "acme/widgets", Object: `migration "0004_fill"`}},
			Findings:   []migrate.Finding{{Owner: "acme/widgets", Object: `table "widgets" index "old_by_name"`, Message: "no definition declares it"}, {Owner: "acme/widgets", Refused: true, Message: "the release is older"}},
			Refusal:    fmt.Errorf("%w: first line\n  second line", migrate.ErrNewerDatabase),
		},
	}
	want := `app
  applied: 1 rows
acme/widgets generation 2, recorded 3, the database is newer than this release
  applied: 3 rows
  adopting: 0001_widgets from in place
  adopting: 0002_sku from widgets_migrations
  completing: 0002_sku into widgets_old_migrations
  completing: 0002_sku into the ledger, in place
  unknown: migration "0003_colors", which this release does not list
  breaking, generation 3: table "widgets" column "name": rename column from "title"
  changed since it ran: 0001_widgets
  recording: statement "prices_in_cents": done by migration "0002_prices_in_cents", recorded without running
  pending: table "widgets" column "color": add column, nullable
  pending: migration "0004_fill"
  left in place: table "widgets" index "old_by_name": no definition declares it
  refused: the release is older
  apply would stop here: migrate: the database is newer than this release: first line
`
	if got := statusText(statuses); got != want {
		t.Errorf("statusText is\n%s\nwant\n%s", got, want)
	}
	if got := statusText(nil); got != "no owners\n" {
		t.Errorf("no owners: %q", got)
	}
}

// TestStrictCode is what status --strict fails on: a pending change and a
// newer database are a difference and a refusal is a refusal, while rows to
// adopt or to record in a legacy ledger and statements to record without
// running, which apply writes as
// ledger rows only, are not, so the database the last numbered release
// migrated passes before the first apply, as migrate.Check passes it.
func TestStrictCode(t *testing.T) {
	at := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	recordOnly := migrate.Changes{{Owner: "acme/widgets", Object: `statement "prices_in_cents"`, Detail: `done by migration "0002_prices_in_cents", recorded without running`}}
	adopting := []migrate.AdoptedRow{{Owner: "acme/widgets", Name: "0001_widgets", AppliedAt: at}}
	pending := migrate.Changes{{Owner: "acme/widgets", Object: `table "widgets" column "color"`, Detail: "add column, nullable"}}
	for _, c := range []struct {
		name     string
		statuses []migrate.OwnerStatus
		want     int
	}{
		{"nothing", []migrate.OwnerStatus{{Owner: "acme/widgets"}}, ExitOK},
		{"rows to adopt and statements to record", []migrate.OwnerStatus{{Owner: "acme/widgets", Adopting: adopting, Recording: recordOnly}}, ExitOK},
		{"migrations to record in a legacy ledger", []migrate.OwnerStatus{{Owner: "acme/widgets", Completing: []migrate.CompletedRow{{Owner: "acme/widgets", Name: "0001_widgets", Into: "widgets_migrations"}}}}, ExitOK},
		{"a pending change", []migrate.OwnerStatus{{Owner: "acme/widgets", Adopting: adopting, Recording: recordOnly}, {Owner: "acme/orders", Pending: pending}}, ExitDifference},
		{"a newer database", []migrate.OwnerStatus{{Owner: "acme/widgets", Newer: true}}, ExitDifference},
		{"a refusal after a difference", []migrate.OwnerStatus{{Owner: "acme/widgets", Pending: pending}, {Owner: "acme/orders", Refusal: migrate.ErrRefused}}, ExitRefused},
	} {
		if got := strictCode(c.statuses); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
}

// TestJSON_ListsAreNeverNull pins the JSON contract that a script can range
// over every list: an empty status and an empty result write [] for each.
func TestJSON_ListsAreNeverNull(t *testing.T) {
	var b bytes.Buffer
	if err := writeJSON(&b, jsonStatuses([]migrate.OwnerStatus{{Owner: "acme/widgets"}})); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(&b, jsonResult{Applied: jsonChanges(nil), Adopted: jsonAdopted(nil), Completed: jsonCompleted(nil), Findings: jsonFindings(nil), Older: jsonOlder(nil)}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(&b, jsonChanges(migrate.Changes{{Owner: "acme/widgets", Object: `step "fill"`}})); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "null") {
		t.Errorf("a list is null:\n%s", b.String())
	}
}

// TestDriftOf is what drift counts: a pending change to the schema and a
// finding are drift; a hand-written migration, a statement or a step still
// to run is not, since the catalogue does not differ from the definitions
// for it; an owner apply would refuse makes the drift ExitRefused.
func TestDriftOf(t *testing.T) {
	migration := migrate.Change{Owner: "acme/widgets", Object: `migration "0002_backfill"`}
	step := migrate.Change{Owner: "acme/widgets", Object: `step "fill"`, Detail: "Go step, version 1"}
	color := migrate.Change{Owner: "acme/widgets", Kind: migrate.ChangeAddColumn, Object: `table "widgets" column "color"`}
	note := migrate.Finding{Owner: "acme/orders", Object: `table "orders" column "note"`, Message: "no definition declares it"}

	changes, findings, code := driftOf([]migrate.OwnerStatus{{Owner: "acme/widgets", Pending: migrate.Changes{migration, step}}})
	if len(changes)+len(findings) != 0 || code != ExitOK {
		t.Errorf("migrations and steps to run: %v %v exit %d, want no drift", changes, findings, code)
	}
	changes, findings, code = driftOf([]migrate.OwnerStatus{
		{Owner: "acme/widgets", Pending: migrate.Changes{migration, color}},
		{Owner: "acme/orders", Findings: []migrate.Finding{note}},
	})
	if len(changes) != 1 || changes[0].Object != color.Object || len(findings) != 1 || code != ExitDifference {
		t.Errorf("a column and a finding: %v %v exit %d", changes, findings, code)
	}
	_, _, code = driftOf([]migrate.OwnerStatus{{Owner: "acme/widgets", Refusal: migrate.ErrRefused}})
	if code != ExitRefused {
		t.Errorf("a refused owner: exit %d", code)
	}
}

// TestMain_PruneAndLintFlags refuses, before any connection, a prune with no
// owner or two, extensions asked of an owner other than app, app without
// them, and a lint --ignore that names no code.
func TestMain_PruneAndLintFlags(t *testing.T) {
	for _, args := range [][]string{
		{"prune"},
		{"prune", "--owner", "acme/a", "--owner", "acme/b"},
		{"prune", "--owner", "acme/search", "--drop-extensions"},
		{"prune", "--owner", "app"},
		{"prune", "--owner", "acme/search", "--format", "json"},
		{"lint", "--ignore", "SB999"},
		{"lint", "--ignore", "sb101"},
		{"lint", "--owner", "acme/nobody"},
	} {
		var h harness
		code := Main(t.Context(), append(args, "--url", "x"), h.config())
		if code != ExitRefused || h.tries.Load() > 0 || h.stderr.Len() == 0 {
			t.Errorf("%v: exit %d, %d tries, stderr %q", args, code, h.tries.Load(), h.stderr.String())
		}
	}
	var h harness
	if code := Main(t.Context(), []string{"lint", "--url", "x", "--ignore", "SB101", "--ignore", "SB402"}, h.config()); code != ExitDatabase || h.tries.Load() == 0 {
		t.Errorf("known codes: exit %d, stderr %q", code, h.stderr.String())
	}
}

// widgetsAt is widgets at gen, a nullable note added from generation 2.
func widgetsAt(gen int) migrate.Contribution {
	t := sqlb.Table{Name: "widgets"}
	id := sqlb.Col[int64](t, "id")
	cols := []ddl.ColumnSpec{ddl.Column(id)}
	if gen >= 2 {
		cols = append(cols, ddl.Column(sqlb.Col[*string](t, "note")))
	}
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{pg.CreateTable(t).Columns(cols).Clause(pg.PrimaryKey(id))}}
}

// rebuilt is the directory a binary built from dir's files on disk would
// compile: each file Diff wrote, read back by planning it again at the time
// its version names, which gives the same value.
func rebuilt(t *testing.T, dir string, cs ...[]migrate.Contribution) *migrate.Directory {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".go") && e.Name() != "index.go" {
			names = append(names, e.Name())
		}
	}
	d := &migrate.Directory{Engine: migrate.EnginePostgres}
	for i, n := range names {
		version, name, _ := strings.Cut(strings.TrimSuffix(n, ".go"), "_")
		at, err := time.Parse("20060102150405", version)
		if err != nil {
			t.Fatal(err)
		}
		f, err := migrate.Diff(t.Context(), migrate.Config{Dialect: pg.Dialect{}}, *d, migrate.DiffOptions{Name: name, Now: at}, cs[i]...)
		if err != nil {
			t.Fatal(err)
		}
		d.Files = append(d.Files, f)
	}
	return d
}

// TestMain_VersionedCommands runs diff, check and rebase as a developer
// does, rebuilding between them: diff writes a file, index.go and the sum;
// check refuses a binary built before it and passes once rebuilt; check
// fails with exit 1 on definitions no file holds; diff with nothing to write
// says so.
func TestMain_VersionedCommands(t *testing.T) {
	h := harness{dir: filepath.Join(t.TempDir(), "migrations")}
	cfg := h.config()
	cfg.Contributions = []migrate.Contribution{widgetsAt(1)}
	if code := Main(t.Context(), []string{"diff", "initial"}, cfg); code != ExitOK || !strings.Contains(h.stdout.String(), "wrote ") {
		t.Fatalf("diff: exit %d, stdout %q, stderr %q", code, h.stdout.String(), h.stderr.String())
	}
	for _, f := range []string{"index.go", "migrations.sum"} {
		if _, err := os.Stat(filepath.Join(h.dir, f)); err != nil {
			t.Fatal(err)
		}
	}
	idx, _ := os.ReadFile(filepath.Join(h.dir, "index.go"))
	if !strings.Contains(string(idx), "package migrations") {
		t.Fatalf("index.go:\n%s", idx)
	}
	h.stdout.Reset()
	if code := Main(t.Context(), []string{"check"}, cfg); code != ExitRefused || !strings.Contains(h.stderr.String(), "does not match the compiled files") {
		t.Fatalf("check before the rebuild: exit %d, stderr %q", code, h.stderr.String())
	}
	h.stderr.Reset()
	cfg.Migrations = rebuilt(t, h.dir, []migrate.Contribution{widgetsAt(1)})
	if code := Main(t.Context(), []string{"check"}, cfg); code != ExitOK || !strings.Contains(h.stdout.String(), "ok: 1 migration files") {
		t.Fatalf("check after the rebuild: exit %d, stdout %q, stderr %q", code, h.stdout.String(), h.stderr.String())
	}
	h.stdout.Reset()
	if code := Main(t.Context(), []string{"diff", "again"}, cfg); code != ExitOK || !strings.Contains(h.stdout.String(), "nothing to write") {
		t.Fatalf("diff with nothing new: exit %d, stdout %q, stderr %q", code, h.stdout.String(), h.stderr.String())
	}
	cfg.Contributions = []migrate.Contribution{widgetsAt(2)}
	if code := Main(t.Context(), []string{"check"}, cfg); code != ExitDifference || !strings.Contains(h.stderr.String(), `column "note"`) {
		t.Fatalf("check with definitions ahead: exit %d, stderr %q", code, h.stderr.String())
	}
	h.stdout.Reset()
	if code := Main(t.Context(), []string{"diff", "note", "--dir", h.dir}, cfg); code != ExitOK || !strings.Contains(h.stdout.String(), "add column") {
		t.Fatalf("diff note: exit %d, stdout %q, stderr %q", code, h.stdout.String(), h.stderr.String())
	}
	cfg.Migrations = rebuilt(t, h.dir, []migrate.Contribution{widgetsAt(1)}, []migrate.Contribution{widgetsAt(2)})
	h.stdout.Reset()
	if code := Main(t.Context(), []string{"rebase", cfg.Migrations.Files[1].Version}, cfg); code != ExitOK || !strings.Contains(h.stdout.String(), "rebased ") {
		t.Fatalf("rebase: exit %d, stdout %q, stderr %q", code, h.stdout.String(), h.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(h.dir, cfg.Migrations.Files[1].Version+"_note.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the rebased file's old version is still on disk: %v", err)
	}
	after := rebuilt(t, h.dir, []migrate.Contribution{widgetsAt(1)}, []migrate.Contribution{widgetsAt(2)})
	if len(after.Files) != 2 || after.Files[1].Name != "note" || after.Files[1].Version <= cfg.Migrations.Files[1].Version {
		t.Fatalf("after the rebase: %+v", after.Files)
	}
	sum, _ := os.ReadFile(filepath.Join(h.dir, "migrations.sum"))
	if !bytes.Equal(sum, after.Sum()) {
		t.Fatalf("migrations.sum after the rebase:\n%s\nwant:\n%s", sum, after.Sum())
	}
	if code := Main(t.Context(), []string{"up"}, Config{Migrate: cfg.Migrate, Stderr: io.Discard}); code != ExitRefused {
		t.Fatalf("up without Migrations: exit %d", code)
	}
}
