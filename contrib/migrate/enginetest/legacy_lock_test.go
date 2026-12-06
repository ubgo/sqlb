package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
)

// A module's numbered releases locked their migrations under a name of
// their own, and the first release that runs Auto locks under the central
// ledger's. Without LegacyLedger.Lock the two do not exclude each other, so
// a numbered release starting beside the first auto-mode release migrates
// the same tables at the same moment.

// legacyLockConfig is a run on e under prefix's ledger that adopts the old
// ledger prefix_migrations, taking lock, the lock the old releases took.
func legacyLockConfig(e autoEngine, prefix string, lock migrate.LockConfig) migrate.Config {
	cfg := autoConfig(e, prefix)
	cfg.Legacy = []migrate.LegacyLedger{{Table: prefix + "_migrations", Owner: "acme/widgets", Lock: lock}}
	return cfg
}

// TestAuto_LegacyLockExcludesTheNumberedRelease holds the lock a numbered
// release takes (the old ledger's, named prefix_oldlock) on a connection of
// the test's own, as that release would while it migrates, and then: without
// LegacyLedger.Lock a run with LockNoWait applies beside it, which is the
// gap; with it a run with LockNoWait is ErrLocked and creates nothing, and a
// run with the default wait is seen trying for the lock, does not return
// while it is held, and applies once it is released.
func TestAuto_LegacyLockExcludesTheNumberedRelease(t *testing.T) {
	eachAutoEngine(t, "ll", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		holder := pinned(t, db)
		release := holdNumberedLock(t, e, holder, "ll_oldlock")
		released := false
		defer func() {
			if !released {
				_ = release()
			}
		}()

		without := legacyLockConfig(e, "ll", migrate.LockConfig{})
		without.Ledger.Lock.Wait = migrate.LockNoWait
		res, err := migrate.Auto(ctx, db, without, widgetsAt(e, "ll", 1))
		if err != nil || len(res.Applied) != 1 {
			t.Fatalf("without the legacy lock, a run beside the numbered release: %v, applied\n%s", err, res.Applied.Text())
		}
		dropAutoTables(t, e, db, "ll")

		with := legacyLockConfig(e, "ll", migrate.LockConfig{Name: "ll_oldlock"})
		noWait := with
		noWait.Ledger.Lock.Wait = migrate.LockNoWait
		if _, err := migrate.Auto(ctx, db, noWait, widgetsAt(e, "ll", 1)); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("with the legacy lock held and LockNoWait: %v, want ErrLocked", err)
		}
		if columnShape(t, e, db, "ll_widgets", "id") != "" {
			t.Fatal("the refused run created the table")
		}
		since := serverClock(t, e, db)
		done := make(chan autoResult, 1)
		go func() {
			res, err := migrate.Auto(ctx, db, with, widgetsAt(e, "ll", 1))
			done <- autoResult{res, err}
		}()
		seenTrying(t, e, db, since, notYetAuto(t, done))
		released = true
		if err := release(); err != nil {
			t.Fatal(err)
		}
		if r := collectAuto(t, done); r.err != nil || len(r.res.Applied) != 1 {
			t.Fatalf("the run after the numbered release let go: %v, applied\n%s", r.err, r.res.Applied.Text())
		}
	})
}

// holdNumberedLock takes, on conn, the lock a numbered release's Ledger took
// under name, EngineLock(d, name), and returns what releases it: on Postgres
// the transaction-level advisory lock in a transaction left open, as
// holdMigrationLock holds it; on MySQL the plain GET_LOCK name, server-wide,
// not the per-database one Auto's default takes; on SQLite the lock table.
func holdNumberedLock(t *testing.T, e autoEngine, conn *sql.Conn, name string) func() error {
	t.Helper()
	if e.name == render.DialectPostgres {
		return holdMigrationLock(t, e, conn, name)
	}
	lock := migrate.EngineLock(e.d, name)
	if err := lock.Lock(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	return func() error { return lock.Unlock(context.Background(), conn) }
}

// dropAutoTables drops prefix's tables of freshAutoDB, for a second run on
// a database with none of them.
func dropAutoTables(t *testing.T, e autoEngine, db *sql.DB, prefix string) {
	t.Helper()
	for _, table := range []string{"_orders", "_widgets", "_ledger", "_ledger_lock", "_migrations"} {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(prefix+table)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAuto_LegacyLockSerialisesANumberedReleaseOnMySQL races the race the
// lock exists for, on MySQL, where it was measured: on a fresh database a
// numbered release (Ledger.Apply under its own lock, creating the table IF
// NOT EXISTS) and the first auto-mode release (Auto, creating it with a plain
// CREATE TABLE) start together. Without LegacyLedger.Lock the numbered
// release creates the table between Auto's plan and its CREATE, and Auto
// fails with error 1050 (measured: every round on 8.4). With it every round
// ends with both runs done, in either order.
func TestAuto_LegacyLockSerialisesANumberedReleaseOnMySQL(t *testing.T) {
	e := autoEngines()["mysql"]
	db := freshAutoDB(t, e, "lr")
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS lr_migrations") })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	declared := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{lrWidgets()}}
	plain, err := migrate.Install(declared)
	if err != nil {
		t.Fatal(err)
	}
	old := ddl.Script{}
	for _, st := range plain {
		st.SQL = strings.Replace(st.SQL, "CREATE TABLE ", "CREATE TABLE IF NOT EXISTS ", 1)
		old = append(old, st)
	}
	numbered := migrate.Migration{Owner: "acme/widgets", Name: "001_widgets", Script: old}
	oldLedger, err := migrate.NewLedger(mysql.Dialect{}, "lr_migrations", migrate.EngineLock(mysql.Dialect{}, "lr_oldlock"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := autoConfig(e, "lr")
	cfg.Legacy = []migrate.LegacyLedger{{Table: "lr_migrations", Owner: "acme/widgets", Known: []migrate.Migration{numbered}, Lock: migrate.LockConfig{Name: "lr_oldlock"}}}
	const rounds = 10
	for round := range rounds {
		for _, table := range []string{"lr_widgets", "lr_ledger", "lr_migrations"} {
			if _, err := db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var errOld, errAuto error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, errOld = oldLedger.ApplyDB(ctx, db, numbered)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errAuto = migrate.Auto(ctx, db, cfg, declared)
		}()
		close(start)
		wg.Wait()
		if errOld != nil || errAuto != nil {
			t.Fatalf("round %d of %d: the numbered release: %v; Auto: %v", round+1, rounds, errOld, errAuto)
		}
	}
	// The next start adopts what the numbered release recorded, and the
	// database is where the definitions say.
	if _, err := migrate.Auto(ctx, db, cfg, declared); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Check(ctx, db, cfg, declared); err != nil {
		t.Fatal(err)
	}
}

// lrWidgets is the race's table, the MySQL widgets table without its index,
// so the numbered release's script is one CREATE TABLE IF NOT EXISTS and can
// run after Auto made the table.
func lrWidgets() migrate.Table {
	w := widgetsT("lr")
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	return mysql.CreateTable(w).Column(ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))).Clause(mysql.PrimaryKey(id))
}
