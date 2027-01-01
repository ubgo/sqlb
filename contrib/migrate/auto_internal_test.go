package migrate

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// What Auto, PlanDB, Check and Inspect decide before they read a database,
// and how what they return prints. Their runs are proved on real databases
// in enginetest.

// TestChanges_TextAndSQL pins the printed plan: each owner once with its
// generation (the application's extensions under "app", with none), each change's object and detail, its statements indented
// beneath it, and a hand-written migration by its name alone; SQL is every
// statement in order. No change prints "nothing to apply".
func TestChanges_TextAndSQL(t *testing.T) {
	cs := Changes{
		{Owner: "acme/widgets", Kind: ChangeCreateTable, Object: `table "widgets"`, Generation: 1, Detail: "create table, 2 columns, 1 indexes",
			Script: ddl.Script{{SQL: `CREATE TABLE "widgets" ("id" bigint NOT NULL)`}, {SQL: "CREATE INDEX \"widgets_by_name\"\nON \"widgets\" (\"name\")"}}},
		{Owner: "acme/widgets", Object: `migration "0002_backfill"`, Generation: 1, Script: ddl.Script{{SQL: `UPDATE "widgets" SET "name" = ''`}}},
		{Owner: "acme/orders", Kind: ChangeAddColumn, Object: `table "orders" column "note"`, Generation: 3, Detail: "add column, nullable",
			Script: ddl.Script{{SQL: `ALTER TABLE "orders" ADD COLUMN "note" text NULL`}}},
	}
	want := `acme/widgets generation 1
  table "widgets": create table, 2 columns, 1 indexes
    CREATE TABLE "widgets" ("id" bigint NOT NULL)
    CREATE INDEX "widgets_by_name"
    ON "widgets" ("name")
  migration "0002_backfill"
    UPDATE "widgets" SET "name" = ''
acme/orders generation 3
  table "orders" column "note": add column, nullable
    ALTER TABLE "orders" ADD COLUMN "note" text NULL
`
	if got := cs.Text(); got != want {
		t.Errorf("Text is\n%s\nwant\n%s", got, want)
	}
	sql := cs.SQL()
	if len(sql) != 4 || sql[0] != cs[0].Script[0].SQL || sql[3] != cs[2].Script[0].SQL {
		t.Errorf("SQL is %q", sql)
	}
	if got := (Changes{}).Text(); got != "nothing to apply\n" {
		t.Errorf("no changes print %q", got)
	}
	app := Changes{{Owner: appOwner, Kind: ChangeCreateExtension, Object: `extension "citext"`, Detail: "create extension",
		Script: ddl.Script{{SQL: `CREATE EXTENSION IF NOT EXISTS "citext"`}}}}
	if got, want := app.Text(), "app\n  extension \"citext\": create extension\n    CREATE EXTENSION IF NOT EXISTS \"citext\"\n"; got != want {
		t.Errorf("the application's change prints\n%s\nwant\n%s", got, want)
	}
}

// TestRefusedPlan_NamesEveryRefusalAndItsSentinels pins the error a refused
// owner stops a run with: the owner, then each refusal on a line of its own,
// and errors.Is finding ErrRefused and every sentinel a refusal carries.
func TestRefusedPlan_NamesEveryRefusalAndItsSentinels(t *testing.T) {
	err := error(refusedPlan{owner: "acme/widgets", findings: []Finding{
		{Owner: "acme/widgets", Object: `table "widgets" column "sku"`, Refused: true, Message: "a NOT NULL column with no default"},
		{Owner: "acme/widgets", Object: `table "widgets" column "qty"`, Refused: true, Message: "alter type is not made on sqlite", Err: ErrNotInPhase1},
	}})
	want := "migrate: refused, nothing changed for acme/widgets:\n" +
		"  table \"widgets\" column \"sku\": a NOT NULL column with no default\n" +
		"  table \"widgets\" column \"qty\": alter type is not made on sqlite"
	if err.Error() != want {
		t.Errorf("the error reads\n%s\nwant\n%s", err, want)
	}
	if !errors.Is(err, ErrRefused) || !errors.Is(err, ErrNotInPhase1) || errors.Is(err, ErrPending) {
		t.Errorf("errors.Is: refused %v, not in phase 1 %v, pending %v", errors.Is(err, ErrRefused), errors.Is(err, ErrNotInPhase1), errors.Is(err, ErrPending))
	}
}

// TestOpen_RefusesBeforeReadingAnything pins what a run refuses before it
// uses a connection: no database, a NewerPolicy outside the three, an
// invalid contribution, a hand-written migration with no name or no script
// or a name used twice, owners whose foreign keys reference each other, and
// an entry of Config.Legacy AdoptLedger would refuse or that names an owner
// no contribution has (a misspelt owner would adopt nothing it is judged by),
// and a Config.Extensions entry a run cannot use, or any on an engine with
// no extensions. Each refusal with no exported sentinel of its own is
// ErrInvalid as well, with its own message kept.
// The database here would fail any statement, so a refusal that reached it
// would show as another error.
func TestOpen_RefusesBeforeReadingAnything(t *testing.T) {
	// A deadline, so a refusal that is not made fails here rather than
	// leaving a run retrying the database until the test binary's timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := (&faultDB{}).open()
	cfg := Config{Dialect: pg.Dialect{}}
	widgets := func() Contribution { return validSet()[0] }
	noName := widgets()
	noName.Migrations = []Migration{{Script: ddl.Script{{SQL: "SELECT 1"}}}}
	twice := widgets()
	twice.Migrations = []Migration{{Name: "0001", Script: ddl.Script{{SQL: "SELECT 1"}}}, {Name: "0001", Script: ddl.Script{{SQL: "SELECT 2"}}}}
	noScript := widgets()
	noScript.Migrations = []Migration{{Name: "0001"}}
	dropsNothing := widgets()
	dropsNothing.Migrations = []Migration{Migration{Name: "0001", Script: ddl.Script{{SQL: "SELECT 1"}}}.OnlyDrops(ddl.TableConstraint{Name: "widgets_old"})}
	for _, c := range []struct {
		name string
		db   *sql.DB
		cfg  Config
		cs   []Contribution
		want error
		// invalid is whether the refusal is ErrInvalid too: every one
		// without an exported sentinel of its own is.
		invalid bool
	}{
		{"no database", nil, cfg, []Contribution{widgets()}, errNoDatabase, true},
		{"a policy outside the three", db, Config{Dialect: pg.Dialect{}, Newer: NewerAllow + 1}, []Contribution{widgets()}, errUnknownNewerPolicy, true},
		{"an invalid contribution", db, cfg, []Contribution{{Owner: "app", Generation: 1}}, errInvalidContribution, true},
		{"a migration with no name", db, cfg, []Contribution{noName}, ErrBadMigration, false},
		{"a migration name used twice", db, cfg, []Contribution{twice}, ErrBadMigration, false},
		{"a migration that drops a constraint of no name", db, cfg, []Contribution{dropsNothing}, ErrBadMigration, false},
		{"a migration with no script", db, cfg, []Contribution{noScript}, ErrBadMigration, false},
		{"a legacy ledger with no owner", db, Config{Dialect: pg.Dialect{}, Legacy: []LegacyLedger{{Table: "old_migrations"}}}, []Contribution{widgets()}, errBadLegacyLedger, true},
		{"a legacy ledger of an owner no contribution has", db, Config{Dialect: pg.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widget"}}}, []Contribution{widgets()}, errBadLegacyLedger, true},
		{"an extension declared twice", db, Config{Dialect: pg.Dialect{}, Extensions: []Extension{{Name: "citext"}, {Name: "citext"}}}, []Contribution{widgets()}, errBadExtension, true},
		{"an extension declared on sqlite", db, Config{Dialect: sqliteddl.Dialect{}, Extensions: []Extension{{Name: "citext"}}}, nil, ErrNotInPhase1, false},
		{"a ledger schema on sqlite", db, Config{Dialect: sqliteddl.Dialect{}, Ledger: LedgerConfig{Schema: "aux"}}, nil, errLedgerSchemaSQLite, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Auto(ctx, c.db, c.cfg, c.cs...); !errors.Is(err, c.want) {
				t.Errorf("Auto: %v, want %v", err, c.want)
			}
			if _, err := PlanDB(ctx, c.db, c.cfg, c.cs...); !errors.Is(err, c.want) {
				t.Errorf("PlanDB: %v, want %v", err, c.want)
			}
			if err := Check(ctx, c.db, c.cfg, c.cs...); !errors.Is(err, c.want) {
				t.Errorf("Check: %v, want %v", err, c.want)
			}
			_, err := Inspect(ctx, c.db, c.cfg, c.cs...)
			if !errors.Is(err, c.want) {
				t.Errorf("Inspect: %v, want %v", err, c.want)
			}
			if errors.Is(err, ErrInvalid) != c.invalid {
				t.Errorf("Inspect: %v is ErrInvalid %v, want %v", err, !c.invalid, c.invalid)
			}
		})
	}
}

// TestConfigLedger_LockIsNamedAfterTheTable pins A11: the default ledger is
// DefaultLedgerTable under the engine's default lock named after it; a table
// of its own brings a lock of the same name; a ledger in a schema is that
// schema's table under a lock named "<schema>.<table>", so it never waits on
// a ledger of the same name in another schema; a lock name set for an
// application's old key is kept; on MySQL the default of a ledger with no
// schema is its database's own; and the clock reaches the rows.
func TestConfigLedger_LockIsNamedAfterTheTable(t *testing.T) {
	for _, c := range []struct {
		ledger    LedgerConfig
		schema    string
		table     string
		lockNamed string
	}{
		{LedgerConfig{}, "", DefaultLedgerTable, DefaultLedgerTable},
		{LedgerConfig{Table: "widgets_ledger"}, "", "widgets_ledger", "widgets_ledger"},
		{LedgerConfig{Table: "widgets_ledger", Lock: LockConfig{Name: "widgets_migrations"}}, "", "widgets_ledger", "widgets_migrations"},
		{LedgerConfig{Schema: "shop"}, "shop", DefaultLedgerTable, "shop." + DefaultLedgerTable},
		{LedgerConfig{Schema: "shop", Table: "widgets_ledger"}, "shop", "widgets_ledger", "shop.widgets_ledger"},
		{LedgerConfig{Schema: "shop", Lock: LockConfig{Name: "widgets_migrations"}}, "shop", DefaultLedgerTable, "widgets_migrations"},
	} {
		l, err := Config{Dialect: pg.Dialect{}, Ledger: c.ledger, Clock: fixedTime}.ledger()
		if err != nil {
			t.Fatal(err)
		}
		if l.table != (sqlb.Table{Schema: c.schema, Name: c.table}) || l.lock != (PostgresXactLock{Key: AdvisoryKey(c.lockNamed)}) || !l.now().Equal(fixedTime()) {
			t.Errorf("%+v: table %+v, lock %#v, clock %v; want %s.%s under PostgresXactLock named %s", c.ledger, l.table, l.lock, l.now(), c.schema, c.table, c.lockNamed)
		}
	}
	// On MySQL, whose lock names are the server's, a ledger with no schema
	// is in the connection's database and its default lock is that
	// database's own; a named database, or a name the application gave, is
	// taken as it is.
	for _, c := range []struct {
		ledger LedgerConfig
		lock   MySQLNamedLock
	}{
		{LedgerConfig{}, MySQLNamedLock{Name: DefaultLedgerTable, PerDatabase: true}},
		{LedgerConfig{Table: "widgets_ledger", Lock: LockConfig{Wait: LockNoWait}}, MySQLNamedLock{Name: "widgets_ledger", Wait: LockNoWait, PerDatabase: true}},
		{LedgerConfig{Lock: LockConfig{Name: DefaultLedgerTable}}, MySQLNamedLock{Name: DefaultLedgerTable}},
		{LedgerConfig{Schema: "shop"}, MySQLNamedLock{Name: "shop." + DefaultLedgerTable}},
		{LedgerConfig{Schema: "shop", Lock: LockConfig{Name: "widgets_migrations"}}, MySQLNamedLock{Name: "widgets_migrations"}},
	} {
		l, err := Config{Dialect: mysql.Dialect{}, Ledger: c.ledger}.ledger()
		if err != nil || l.lock != c.lock {
			t.Errorf("MySQL %+v: lock %#v (%v), want %#v", c.ledger, l.lock, err, c.lock)
		}
	}
	if l, err := (Config{Dialect: mysql.Dialect{}, Ledger: LedgerConfig{Lock: LockConfig{Kind: LockNone}}}).ledger(); err != nil || l.lock != (noLock{}) {
		t.Errorf("MySQL with LockNone: %#v (%v)", l.lock, err)
	}
	if _, err := (Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Lock: LockConfig{Kind: LockKind(9)}}}).ledger(); !errors.Is(err, ErrBadLock) {
		t.Errorf("a lock kind outside the three: %v", err)
	}
	if _, err := (Config{Dialect: sqliteddl.Dialect{}, Ledger: LedgerConfig{Schema: "main"}}).ledger(); !errors.Is(err, errLedgerSchemaSQLite) || !errors.Is(err, ErrInvalid) {
		t.Errorf("a ledger schema on SQLite: %v, want errLedgerSchemaSQLite and ErrInvalid", err)
	}
}

// fixedTime is the clock the ledger cases pass.
func fixedTime() time.Time { return time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC) }

// TestFingerprintOf_IsWhatTheRunnerReads pins the plan's fingerprint to the
// runner's query: the highest seq, zero for rows without one, and every row
// counted, those without a seq included.
func TestFingerprintOf_IsWhatTheRunnerReads(t *testing.T) {
	rows := []AppliedMigration{{Name: "0001"}, {Name: "change/4", Seq: 4}, {Name: "state/5", Seq: 5}}
	if got := fingerprintOf(rows); got != (fingerprint{seq: 5, count: 3}) {
		t.Errorf("fingerprint %+v, want seq 5 and 3 rows", got)
	}
	if got := fingerprintOf(rows[:1]); got != (fingerprint{seq: 0, count: 1}) || got.after(change{}) != (fingerprint{seq: 1, count: 2}) {
		t.Errorf("fingerprint %+v, after %+v", got, got.after(change{}))
	}
	if ms := (owned{c: Contribution{Owner: "acme/widgets", Migrations: []Migration{{Name: "0001"}}}}).migrations(); len(ms) != 1 || ms[0].Owner != "acme/widgets" || ms[0].Name != "0001" {
		t.Errorf("an owner's migrations are not recorded under it: %+v", ms)
	}
	if !strings.HasPrefix(migrationPath("0001"), `migration "0001"`) {
		t.Errorf("a migration's path is %s", migrationPath("0001"))
	}
}
