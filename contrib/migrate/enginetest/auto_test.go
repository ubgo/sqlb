package enginetest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Auto on real databases: two owners created on an empty database in
// foreign-key order and recorded change by change with their state rows
// last; a second run that applies nothing and writes nothing; a dry run that
// creates nothing, not even the ledger; hand-written migrations run first and
// recorded as Ledger.Apply records them; and runs that meet a held lock or a
// ledger another process moved. Every concurrency case holds the thing it
// tests and starts the run against it; none races two runs and hopes.

// TestAuto_TwoOwnersOnAnEmptyDatabase runs Auto with orders and widgets,
// orders listed first, on a database with neither. widgets is created first
// because orders references it; each table's change row is followed by its
// owner's state row; the rows carry the generation, the effect, the detail,
// the checksum of the statements PlanDB showed and the program that wrote
// them; and every change and the end are reported. A second run applies
// nothing, writes no row, and PlanDB, Check and Inspect agree.
func TestAuto_TwoOwnersOnAnEmptyDatabase(t *testing.T) {
	eachAutoEngine(t, "ae", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, "ae")
		cs := []migrate.Contribution{ordersAt(e, "ae"), widgetsAt(e, "ae", 1)}
		plan, err := migrate.PlanDB(ctx, db, cfg, cs...)
		if err != nil {
			t.Fatal(err)
		}
		var rep report
		cfg.Report = rep.logger()
		res, err := migrate.Auto(ctx, db, cfg, cs...)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Applied) != 2 || res.Applied[0].Owner != "acme/widgets" || res.Applied[1].Owner != "acme/orders" ||
			res.Applied[0].Kind != migrate.ChangeCreateTable || res.Applied[1].Kind != migrate.ChangeCreateTable {
			t.Fatalf("applied\n%s\nwant widgets created, then orders", res.Applied.Text())
		}
		if got, want := res.Applied.Text(), plan.Text(); got != want {
			t.Errorf("Auto applied\n%s\nPlanDB planned\n%s", got, want)
		}
		if len(res.Findings) != 0 || len(res.Older) != 0 {
			t.Errorf("findings %v, older %v; want none", res.Findings, res.Older)
		}
		for _, table := range []string{"ae_widgets", "ae_orders"} {
			if !tableExists(t, e, db, table) {
				t.Errorf("%s was not created", table)
			}
		}
		want := []string{
			`acme/widgets change/1 change 1 additive table "ae_widgets": create table, 2 columns, 1 indexes`,
			`acme/widgets state/2 state 1 - state: 1 tables`,
			`acme/orders change/3 change 1 additive table "ae_orders": create table, 2 columns`,
			`acme/orders state/4 state 1 - state: 1 tables`,
		}
		if got := ledgerRows(t, e, db, "ae"); !slices.Equal(got, want) {
			t.Fatalf("the ledger holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
		q := "SELECT checksum, applied_by, applied_at FROM " + e.d.QuoteIdent("ae_ledger") + " WHERE name = 'change/1'"
		var sum, by, at string
		if err := db.QueryRow(q).Scan(&sum, &by, &at); err != nil {
			t.Fatal(err)
		}
		if sum != migrate.Checksum(plan[0].Script) || !strings.HasPrefix(by, "github.com/ubgo/sqlb/contrib/migrate/enginetest@") || at != "2026-12-05T09:00:00Z" {
			t.Errorf("change/1 has checksum %s, applied_by %q, applied_at %s; want %s, this test program, the fixed clock", sum, by, at, migrate.Checksum(plan[0].Script))
		}
		if rep.count("migrate: applied") != 2 || rep.count("migrate: done") != 1 {
			t.Errorf("the report:\n%s", rep.buf.String())
		}

		again, err := migrate.Auto(ctx, db, cfg, cs...)
		if err != nil || len(again.Applied) != 0 {
			t.Fatalf("the second run: applied\n%s%v", again.Applied.Text(), err)
		}
		if got := ledgerRows(t, e, db, "ae"); len(got) != 4 {
			t.Fatalf("the second run wrote rows:\n  %s", strings.Join(got, "\n  "))
		}
		if text := planText(t, db, cfg, cs...); text != "nothing to apply\n" {
			t.Errorf("PlanDB after the run:\n%s", text)
		}
		if err := migrate.Check(ctx, db, cfg, cs...); err != nil {
			t.Errorf("Check after the run: %v", err)
		}
		st, err := migrate.Inspect(ctx, db, cfg, cs...)
		if err != nil || len(st) != 2 || st[0].Owner != "acme/widgets" || st[1].Owner != "acme/orders" {
			t.Fatalf("Inspect: %+v, %v", st, err)
		}
		for _, s := range st {
			if s.Recorded != 1 || s.Newer || len(s.Pending) != 0 || len(s.Applied) != 2 || s.Refusal != nil || len(s.Findings) != 0 {
				t.Errorf("Inspect %s: %+v", s.Owner, s)
			}
		}
	})
}

// TestAuto_DryRunCreatesNothing runs Auto under DryRun on an empty database:
// it reports the two tables it would create and creates nothing, not the
// tables and not the ledger table. PlanDB lists the same changes and their
// SQL, Check fails with ErrPending naming them, and Inspect shows each owner
// pending, all of it without a ledger.
func TestAuto_DryRunCreatesNothing(t *testing.T) {
	eachAutoEngine(t, "ad", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, "ad")
		cs := []migrate.Contribution{widgetsAt(e, "ad", 1), ordersAt(e, "ad")}
		var rep report
		dry := cfg
		dry.DryRun, dry.Report = true, rep.logger()
		res, err := migrate.Auto(ctx, db, dry, cs...)
		if err != nil || len(res.Applied) != 0 {
			t.Fatalf("a dry run: applied\n%s%v", res.Applied.Text(), err)
		}
		if rep.count("migrate: would apply") != 2 || rep.count("migrate: applied") != 0 {
			t.Errorf("the dry run's report:\n%s", rep.buf.String())
		}
		for _, table := range []string{"ad_ledger", "ad_ledger_lock", "ad_widgets", "ad_orders"} {
			if tableExists(t, e, db, table) {
				t.Errorf("a dry run created %s", table)
			}
		}
		plan, err := migrate.PlanDB(ctx, db, cfg, cs...)
		if err != nil || len(plan) != 2 {
			t.Fatalf("PlanDB: %v, %v", plan, err)
		}
		if sql := plan.SQL(); len(sql) < 3 || !strings.HasPrefix(sql[0], "CREATE TABLE "+e.d.QuoteIdent("ad_widgets")) {
			t.Errorf("the plan's SQL: %q", sql)
		}
		err = migrate.Check(ctx, db, cfg, cs...)
		if !errors.Is(err, migrate.ErrPending) || !strings.Contains(err.Error(), `table "ad_orders": create table`) {
			t.Errorf("Check on an empty database: %v", err)
		}
		st, err := migrate.Inspect(ctx, db, cfg, cs...)
		if err != nil || len(st) != 2 || len(st[0].Pending) != 1 || len(st[1].Pending) != 1 || st[0].Recorded != 0 || len(st[0].Applied) != 0 {
			t.Fatalf("Inspect on an empty database: %+v, %v", st, err)
		}
		if tableExists(t, e, db, "ad_ledger") {
			t.Error("PlanDB, Check or Inspect created the ledger")
		}
	})
}

// notesMigration is a hand-written migration of acme/widgets creating a
// table the definitions do not declare, as a library moving from numbered
// migrations still lists them.
func notesMigration(e autoEngine, prefix string) migrate.Migration {
	return migrate.Migration{Name: "0001_notes", Script: ddl.Script{{SQL: "CREATE TABLE " + e.d.QuoteIdent(prefix+"_notes") + " (id INTEGER)", Transactional: true}}}
}

// TestAuto_RunsHandWrittenMigrationsFirst runs an owner listing one
// hand-written migration: it runs before the definitions and is recorded as
// Ledger.Apply records it, under its own name, with the seq and generation
// besides. Then three things a release can bring. A migration whose second
// statement fails leaves no row and, where DDL is transactional, nothing of
// its first. A migration whose script changed after it ran is reported, not
// run again. A release that no longer lists a migration the ledger holds is
// older than the database: refused with ErrUnknownMigration, or, under
// NewerAllow, started with nothing changed. And a migration that adds the
// column the next generation declares runs before the definitions are
// planned, which then find the column there.
func TestAuto_RunsHandWrittenMigrationsFirst(t *testing.T) {
	eachAutoEngine(t, "am", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, "am")
		c := widgetsAt(e, "am", 1)
		c.Migrations = []migrate.Migration{notesMigration(e, "am")}
		res, err := migrate.Auto(ctx, db, cfg, c)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Applied) != 2 || res.Applied[0].Object != `migration "0001_notes"` || res.Applied[0].Kind != 0 || res.Applied[1].Kind != migrate.ChangeCreateTable {
			t.Fatalf("applied\n%s", res.Applied.Text())
		}
		want := []string{
			`acme/widgets 0001_notes migration 1 - -`,
			`acme/widgets change/2 change 1 additive table "am_widgets": create table, 2 columns, 1 indexes`,
			`acme/widgets state/3 state 1 - state: 1 tables`,
		}
		if got := ledgerRows(t, e, db, "am"); !slices.Equal(got, want) {
			t.Fatalf("the ledger holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
		var sum string
		if err := db.QueryRow("SELECT checksum FROM " + e.d.QuoteIdent("am_ledger") + " WHERE name = '0001_notes'").Scan(&sum); err != nil || sum != migrate.Checksum(c.Migrations[0].Script) {
			t.Fatalf("the migration's checksum is %s (%v), want Checksum of its script", sum, err)
		}
		// A release that only knows Ledger.Apply reads the row as the
		// migration it ran.
		l, err := migrate.NewLedger(e.d, "am_ledger", nil)
		if err != nil {
			t.Fatal(err)
		}
		st, err := l.RefuseUnknown().StatusDB(ctx, db, migrate.Migration{Owner: "acme/widgets", Name: "0001_notes", Script: c.Migrations[0].Script})
		if err != nil || !st.Current() {
			t.Fatalf("Ledger.Status of the migration Auto ran: %+v, %v", st, err)
		}

		// A second migration whose second statement fails.
		broken := migrate.Migration{Name: "0002_half", Script: ddl.Script{
			{SQL: "CREATE TABLE " + e.d.QuoteIdent("am_half") + " (id INTEGER)", Transactional: true},
			{SQL: "ALTER TABLE " + e.d.QuoteIdent("am_missing") + " ADD COLUMN x INTEGER", Transactional: true},
		}}
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent("am_half")) })
		failing := c
		failing.Migrations = append(slices.Clone(c.Migrations), broken)
		res, err = migrate.Auto(ctx, db, cfg, failing)
		if err == nil || !strings.Contains(err.Error(), "am_missing") || !strings.Contains(err.Error(), `migration "0002_half"`) || len(res.Applied) != 0 {
			t.Fatalf("a failing migration: applied\n%s%v", res.Applied.Text(), err)
		}
		if got := ledgerRows(t, e, db, "am"); len(got) != 3 {
			t.Fatalf("a failing migration wrote a row:\n  %s", strings.Join(got, "\n  "))
		}
		if want := e.name == render.DialectMySQL; tableExists(t, e, db, "am_half") != want {
			t.Errorf("after a failing migration, its first table present = %v, want %v (MySQL commits each DDL statement)", !want, want)
		}

		// The first migration's script changed after it ran.
		edited := c
		edited.Migrations = []migrate.Migration{notesMigration(e, "am")}
		edited.Migrations[0].Script = ddl.Script{{SQL: edited.Migrations[0].Script[0].SQL + " ", Transactional: true}}
		res, err = migrate.Auto(ctx, db, cfg, edited)
		if err != nil || len(res.Applied) != 0 || len(res.Findings) != 1 || res.Findings[0].Object != `migration "0001_notes"` || res.Findings[0].Refused ||
			!strings.Contains(res.Findings[0].Message, "left as it ran") {
			t.Fatalf("an edited migration: %+v, %v", res, err)
		}
		if st, err := migrate.Inspect(ctx, db, cfg, edited); err != nil || !slices.Equal(st[0].Changed, []string{"0001_notes"}) {
			t.Fatalf("Inspect of an edited migration: %+v, %v", st, err)
		}

		// A release that does not list the migration.
		forgot := c
		forgot.Migrations = nil
		res, err = migrate.Auto(ctx, db, cfg, forgot)
		if !errors.Is(err, migrate.ErrUnknownMigration) || !strings.Contains(err.Error(), "acme/widgets/0001_notes") || len(res.Applied) != 0 {
			t.Fatalf("a release that does not list a recorded migration: %+v, %v", res, err)
		}
		allow := cfg
		allow.Newer = migrate.NewerAllow
		res, err = migrate.Auto(ctx, db, allow, forgot)
		if err != nil || len(res.Applied) != 0 || len(res.Older) != 1 || len(res.Older[0].Unknown) != 1 || res.Older[0].Unknown[0].Name != "0001_notes" {
			t.Fatalf("the same under NewerAllow: %+v, %v", res, err)
		}
		if got := ledgerRows(t, e, db, "am"); len(got) != 3 {
			t.Fatalf("an older release wrote rows:\n  %s", strings.Join(got, "\n  "))
		}

		// A migration adding the column the next generation declares: the
		// definitions are planned after it ran, so they find the column
		// there and add nothing.
		textType := map[string]string{render.DialectPostgres: "text", render.DialectSQLite: "TEXT", render.DialectMySQL: "VARCHAR(255)"}[e.name]
		next := widgetsAt(e, "am", 2, colorColumn("am"))
		next.Migrations = []migrate.Migration{notesMigration(e, "am"), {Name: "0002_color", Script: ddl.Script{
			{SQL: "ALTER TABLE " + e.d.QuoteIdent("am_widgets") + " ADD COLUMN " + e.d.QuoteIdent("color") + " " + textType, Transactional: true},
		}}}
		res, err = migrate.Auto(ctx, db, cfg, next)
		if err != nil || len(res.Applied) != 1 || res.Applied[0].Object != `migration "0002_color"` {
			t.Fatalf("a migration adding a declared column: applied\n%s%v", res.Applied.Text(), err)
		}
		if got := ledgerRows(t, e, db, "am"); len(got) != 5 || !strings.HasPrefix(got[3], "acme/widgets 0002_color migration 2") || !strings.HasPrefix(got[4], "acme/widgets state/5 state 2") {
			t.Fatalf("the ledger holds\n  %s\nwant the migration, then the state", strings.Join(got, "\n  "))
		}
	})
}

// TestAuto_WaitsForAHeldLock holds the migration lock on a connection of the
// test's own and only then starts Auto, which must wait, seen trying for the
// lock where the engine shows it, and, once the lock is released, apply its
// change. Without the wait it would have run beside the holder.
func TestAuto_WaitsForAHeldLock(t *testing.T) {
	eachAutoEngine(t, "aw", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, "aw")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "aw", 1)); err != nil {
			t.Fatal(err)
		}
		holder := pinned(t, db)
		release := holdMigrationLock(t, e, holder, "aw_ledger")
		since := serverClock(t, e, db)
		done := make(chan autoResult, 1)
		go func() {
			res, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "aw", 2, colorColumn("aw")))
			done <- autoResult{res, err}
		}()
		seenTrying(t, e, db, since, notYetAuto(t, done))
		if err := release(); err != nil {
			t.Fatal(err)
		}
		r := collectAuto(t, done)
		if r.err != nil || len(r.res.Applied) != 1 {
			t.Fatalf("the run after the lock was released: applied\n%s%v", r.res.Applied.Text(), r.err)
		}
		if columnShape(t, e, db, "aw_widgets", "color") == "" {
			t.Fatal("the column was not added")
		}
	})
}

// autoResult is a run's result, sent back from the goroutine it ran on.
type autoResult struct {
	res migrate.Result
	err error
}

// notYetAuto fails the test if the run whose result arrives on done has
// already returned.
func notYetAuto(t *testing.T, done chan autoResult) func() {
	return func() {
		select {
		case r := <-done:
			t.Fatalf("the run returned while the lock was held: %+v, %v", r.res, r.err)
		default:
		}
	}
}

// collectAuto waits for a run's result.
func collectAuto(t *testing.T, done chan autoResult) autoResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(60 * time.Second):
		t.Fatal("the run did not finish")
		return autoResult{}
	}
}

// holdMigrationLock takes the migration lock of the ledger table on conn, as
// another process's run would, and returns what releases it: Postgres's
// transaction-level advisory lock in a transaction left open, the named lock
// of conn's database on MySQL, the engine's lock otherwise.
func holdMigrationLock(t *testing.T, e autoEngine, conn *sql.Conn, table string) func() error {
	t.Helper()
	ctx := context.Background()
	if e.name == render.DialectPostgres {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		var got bool
		if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", migrate.AdvisoryKey(table)).Scan(&got); err != nil || !got {
			t.Fatalf("the holder could not take the lock: %v, %v", got, err)
		}
		return tx.Commit
	}
	lock := migrate.EngineLock(e.d, table)
	if e.name == render.DialectMySQL {
		// Auto's default lock on MySQL is the database's own.
		lock = migrate.MySQLNamedLock{Name: table, PerDatabase: true}
	}
	if err := lock.Lock(ctx, conn); err != nil {
		t.Fatal(err)
	}
	return func() error { return lock.Unlock(ctx, conn) }
}

// serverClock is the server's time now on Postgres, what seenTrying tells a
// session that started trying after it by; zero elsewhere.
func serverClock(t *testing.T, e autoEngine, db *sql.DB) time.Time {
	t.Helper()
	var now time.Time
	if e.name == render.DialectPostgres {
		if err := db.QueryRow("SELECT clock_timestamp()").Scan(&now); err != nil {
			t.Fatal(err)
		}
	}
	return now
}

// seenTrying returns once some session is seen trying for the migration lock:
// on Postgres a session other than the test's that, since the server time
// since, ran a try of an advisory lock or the rollback of a failed try, which
// is all a run does before it has the lock; on MySQL a GET_LOCK in the
// process list. SQLite's lock row has no catalogue to watch, so there it
// waits a while with the run not returning, which a run that did not wait
// would have done long before. early is called on every poll and fails the
// test when the run returned first.
func seenTrying(t *testing.T, e autoEngine, db *sql.DB, since time.Time, early func()) {
	t.Helper()
	var watch string
	var args []any
	switch e.name {
	case render.DialectPostgres:
		watch = "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND state_change > $1 AND (query ILIKE '%pg_try_advisory%' OR query ILIKE 'rollback%'))"
		args = []any{since}
	case render.DialectMySQL:
		watch = "SELECT EXISTS (SELECT 1 FROM information_schema.processlist WHERE info LIKE 'SELECT GET_LOCK%')"
	default:
		held := time.Now()
		for time.Since(held) < stillWaitingAfter {
			early()
			time.Sleep(10 * time.Millisecond)
		}
		return
	}
	giveUp := time.Now().Add(15 * time.Second)
	for {
		var seen bool
		if err := db.QueryRow(watch, args...).Scan(&seen); err != nil {
			t.Fatal(err)
		}
		if seen {
			return
		}
		early()
		if time.Now().After(giveUp) {
			t.Fatal("the run was never seen trying for the lock")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// interposingLock is the ledger's default Postgres lock with a hook that runs
// once, just before the run's second try, which is its first change's: the
// run has planned by then and not yet taken the lock for the change, so the
// hook is another process recording a change between the two, held there
// rather than raced for.
type interposingLock struct {
	migrate.PostgresXactLock
	tries  int
	before func()
}

// TryLockTx runs the hook before the second try, then tries the lock.
func (l *interposingLock) TryLockTx(ctx context.Context, tx sqlb.DBTX) (bool, error) {
	l.tries++
	if l.tries == 2 {
		l.before()
	}
	return l.PostgresXactLock.TryLockTx(ctx, tx)
}

// TestAuto_PlansAgainWhenTheLedgerMoved plans a release that adds a column
// and, between the plan and its change, lets another process add the same
// column and record it, as a second replica of the release would. The run
// must find the ledger moved under the lock, apply nothing of its stale plan,
// plan again and find only its state row to write. Without the ledger read
// under the lock it would add the column a second time and fail.
func TestAuto_PlansAgainWhenTheLedgerMoved(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "ap")
	ctx := context.Background()
	cfg := autoConfig(e, "ap")
	if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "ap", 1)); err != nil {
		t.Fatal(err)
	}
	key := migrate.AdvisoryKey("ap_ledger")
	other := func() {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		var got bool
		if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", key).Scan(&got); err != nil || !got {
			t.Fatalf("the other process could not take the lock: %v, %v", got, err)
		}
		for _, q := range []string{
			`ALTER TABLE "ap_widgets" ADD COLUMN "color" text NULL`,
			`INSERT INTO "ap_ledger" (owner, name, checksum, applied_at, seq, kind, generation, effect, detail) VALUES ('acme/widgets', 'change/3', 'x', '2026-12-05T09:00:00Z', 3, 'change', 2, 'additive', 'table "ap_widgets" column "color": add column, nullable')`,
		} {
			if _, err := tx.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Ledger.Lock.Locker = &interposingLock{PostgresXactLock: migrate.PostgresXactLock{Key: key}, before: other}
	res, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "ap", 2, colorColumn("ap")))
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("the run whose plan went stale: applied\n%s%v", res.Applied.Text(), err)
	}
	want := []string{
		`acme/widgets change/1 change 1 additive table "ap_widgets": create table, 2 columns, 1 indexes`,
		`acme/widgets state/2 state 1 - state: 1 tables`,
		`acme/widgets change/3 change 2 additive table "ap_widgets" column "color": add column, nullable`,
		`acme/widgets state/4 state 2 - state: 1 tables`,
	}
	if got := ledgerRows(t, e, db, "ap"); !slices.Equal(got, want) {
		t.Fatalf("the ledger holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestAuto_SQLiteTwoProcessesOnAFreshWALFile starts two runs, each with a
// handle of its own as two processes have, on a SQLite file nobody has
// opened in WAL mode yet, while a third connection holds the write lock: the
// state in which converting the file to WAL and the first write used to fail
// one of two deploys with SQLITE_BUSY. Both must wait, then finish without an
// error, and between them create each table once.
func TestAuto_SQLiteTwoProcessesOnAFreshWALFile(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	path := filepath.Join(t.TempDir(), "fresh.db")
	release := holdWriteLock(t, path)
	cfg := autoConfig(e, "aq")
	cs := []migrate.Contribution{widgetsAt(e, "aq", 1), ordersAt(e, "aq")}
	var wg sync.WaitGroup
	results := make([]autoResult, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := sql.Open("sqlite", path+walPragmas)
			if err != nil {
				results[i].err = err
				return
			}
			defer func() { _ = db.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), finishWithin)
			defer cancel()
			results[i].res, results[i].err = migrate.Auto(ctx, db, cfg, cs...)
		}()
	}
	time.Sleep(stillWaitingAfter)
	release()
	wg.Wait()
	var applied []string
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("run %d: %v", i+1, r.err)
		}
		for _, c := range r.res.Applied {
			applied = append(applied, c.Object)
		}
	}
	slices.Sort(applied)
	if want := []string{`table "aq_orders"`, `table "aq_widgets"`}; !slices.Equal(applied, want) {
		t.Fatalf("the two runs applied %v between them, want each table once: %v", applied, want)
	}
	db := openSQLite(t, path, walPragmas)
	if got := ledgerRows(t, e, db, "aq"); len(got) != 4 {
		t.Fatalf("the ledger holds\n  %s\nwant two changes and two states", strings.Join(got, "\n  "))
	}
}

// stateRow is an owner's last state row read with SQL of the test's own: its
// name, generation, checksum and encoding.
func stateRow(t *testing.T, e autoEngine, db *sql.DB, prefix, owner string) (name string, gen int64, sum, state string) {
	t.Helper()
	q := fmt.Sprintf("SELECT name, generation, checksum, state FROM %s WHERE owner = '%s' AND kind = 'state' ORDER BY seq DESC LIMIT 1", e.d.QuoteIdent(prefix+"_ledger"), owner)
	if err := db.QueryRow(q).Scan(&name, &gen, &sum, &state); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(state))
	if sum != "d1:"+hex.EncodeToString(digest[:]) {
		t.Fatalf("%s's checksum %s is not the d1 checksum of its encoding", name, sum)
	}
	return name, gen, sum, state
}
