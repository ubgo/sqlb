package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Auto's Postgres-only behaviour, through the change runner: a concurrent
// index build with a second run waiting, lock_timeout set for each change
// only, and a change that times out naming the session that held its table.
// A CREATE INDEX CONCURRENTLY reaches the runner here as a hand-written
// migration, which runs alone like every change that cannot run in a
// transaction.

// pinned is a connection of db, closed when the test ends.
func pinned(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// startAuto runs Auto in a goroutine and returns where its result arrives.
func startAuto(db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) chan autoResult {
	done := make(chan autoResult, 1)
	go func() {
		res, err := migrate.Auto(context.Background(), db, cfg, cs...)
		done <- autoResult{res, err}
	}()
	return done
}

// concurrentIndex is a hand-written migration of acme/widgets building an
// index on prefix's widgets concurrently.
func concurrentIndex(prefix string) migrate.Migration {
	return migrate.Migration{Name: "0001_by_id", Script: ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY " + prefix + "_widgets_id ON " + prefix + "_widgets (id)"}}}
}

// TestAuto_PostgresConcurrentIndexWithASecondRunWaiting runs a CREATE INDEX
// CONCURRENTLY while a second run waits for the lock, under both lock kinds.
// The build waits, near its end, for every transaction whose snapshot is
// older than its own; a waiter that held one while it waited would deadlock
// with it (40P01) and leave the index invalid. The order is held, not raced:
// a row lock stops the build in its first phase, the second run is started
// and seen trying for the lock, and only then is the build let through. The
// second run then finds the migration recorded and applies nothing.
func TestAuto_PostgresConcurrentIndexWithASecondRunWaiting(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	for _, kind := range []migrate.LockKind{migrate.LockTransaction, migrate.LockSession} {
		t.Run(kind.String(), func(t *testing.T) {
			prefix := "ac" + kind.String()[:1]
			db := freshAutoDB(t, e, prefix)
			cfg := autoConfig(e, prefix)
			cfg.Ledger.Lock.Kind = kind
			// The transaction lock's session form needs a direct connection;
			// the session lock is held on the run's own, which its caller
			// chose because that connection is direct.
			if kind == migrate.LockTransaction {
				cfg.Direct = db
			}
			if _, err := migrate.Auto(context.Background(), db, cfg, widgetsAt(e, prefix, 1)); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO " + prefix + "_widgets SELECT g, 'w' || g FROM generate_series(1, 1000) g"); err != nil {
				t.Fatal(err)
			}
			c := widgetsAt(e, prefix, 1)
			c.Migrations = []migrate.Migration{concurrentIndex(prefix)}

			hold, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback() }()
			if _, err := hold.Exec("INSERT INTO " + prefix + "_widgets VALUES (0, 'held')"); err != nil {
				t.Fatal(err)
			}
			doneA := startAuto(db, cfg, c)
			waitForActivity(t, db, "the build", "wait_event_type = 'Lock' AND query ILIKE 'CREATE INDEX CONCURRENTLY%'", notYetAuto(t, doneA))

			since := serverClock(t, e, db)
			doneB := startAuto(db, cfg, c)
			seenTrying(t, e, db, since, notYetAuto(t, doneB))

			if err := hold.Commit(); err != nil {
				t.Fatal(err)
			}
			a, b := collectAuto(t, doneA), collectAuto(t, doneB)
			if a.err != nil || len(a.res.Applied) != 1 || a.res.Applied[0].Object != `migration "0001_by_id"` {
				t.Errorf("the build: applied\n%s%v", a.res.Applied.Text(), a.err)
			}
			if b.err != nil || len(b.res.Applied) != 0 {
				t.Errorf("the second run: applied\n%s%v; want nothing, no error", b.res.Applied.Text(), b.err)
			}
			var valid bool
			if err := db.QueryRow("SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass", prefix+"_widgets_id").Scan(&valid); err != nil || !valid {
				t.Errorf("the index is valid = %v (%v)", valid, err)
			}
			if got := ledgerRows(t, e, db, prefix); len(got) != 3 || !strings.HasPrefix(got[2], "acme/widgets 0001_by_id migration 1") {
				t.Errorf("the ledger holds\n  %s\nwant the migration recorded once after the table and its state", strings.Join(got, "\n  "))
			}
			var held int
			if err := db.QueryRow("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'").Scan(&held); err != nil || held != 0 {
				t.Errorf("%d advisory locks left held (%v)", held, err)
			}
		})
	}
}

// waitForActivity returns once some backend in pg_stat_activity matches
// cond; early fails the test when what it waits for returned first.
func waitForActivity(t *testing.T, db *sql.DB, what, cond string, early func()) {
	t.Helper()
	giveUp := time.Now().Add(15 * time.Second)
	for {
		var seen bool
		if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE " + cond + ")").Scan(&seen); err != nil {
			t.Fatal(err)
		}
		if seen {
			return
		}
		early()
		if time.Now().After(giveUp) {
			t.Fatalf("%s never reached the expected state", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestAuto_PostgresLockTimeoutNamesTheBlocker holds widgets in ACCESS
// EXCLUSIVE mode from a session of the test's own and runs a change on it,
// in a transaction (a column added) and alone (an index built concurrently):
// each gives up after its lock_timeout, not the default five seconds, with
// ErrLockTimeout naming the holding session, and writes no row.
func TestAuto_PostgresLockTimeoutNamesTheBlocker(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "at")
	ctx := context.Background()
	cfg := autoConfig(e, "at")
	if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "at", 1)); err != nil {
		t.Fatal(err)
	}
	rows := ledgerRows(t, e, db, "at")

	blocker := pinned(t, db)
	var pid int64
	if err := blocker.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, "SET application_name = 'widgets-admin'"); err != nil {
		t.Fatal(err)
	}
	tx, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`LOCK TABLE "at_widgets" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	cfg.Direct, cfg.LockTimeout = db, 200*time.Millisecond
	alone := widgetsAt(e, "at", 1)
	alone.Migrations = []migrate.Migration{concurrentIndex("at")}
	for name, c := range map[string]struct {
		c     migrate.Contribution
		table string
	}{
		"in a transaction": {widgetsAt(e, "at", 2, colorColumn("at")), `"at_widgets"`},
		// A hand-written migration names no table, so who held one is not
		// looked up; the timeout is still the change's own.
		"alone": {alone, ""},
	} {
		t.Run(name, func(t *testing.T) {
			// A change with no lock_timeout would wait for the blocker for
			// ever; the deadline turns that into a failure.
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			start := time.Now()
			_, err := migrate.Auto(ctx, db, cfg, c.c)
			took := time.Since(start)
			if !errors.Is(err, migrate.ErrLockTimeout) {
				t.Fatalf("%v; want ErrLockTimeout", err)
			}
			want := "the change names no table to look up who held it"
			if c.table != "" {
				want = fmt.Sprintf(`%s is held by pid %d (AccessExclusiveLock, application "widgets-admin", idle in transaction)`, c.table, pid)
			}
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error does not say who held the table:\n  %v\nwant it to contain\n  %s", err, want)
			}
			if took > 3*time.Second {
				t.Errorf("gave up after %s, not after the 200ms lock_timeout", took)
			}
			if got := ledgerRows(t, e, db, "at"); len(got) != len(rows) {
				t.Errorf("a timed-out change wrote a row:\n  %s", strings.Join(got, "\n  "))
			}
		})
	}
}

// TestAuto_PostgresLockTimeoutIsTheChangesOnly holds the migration lock for
// longer than lock_timeout and requires the waiting run to get it and apply
// its change: lock_timeout is set after the lock is taken, so it bounds the
// change's own waits and never the wait for the migration lock. Then it reads
// lock_timeout back on the connections changes ran on, a pool of one each: a
// change in a transaction sets it for that transaction only, and a change
// that ran alone resets it, so no setting is left on a connection going back
// to its pool.
func TestAuto_PostgresLockTimeoutIsTheChangesOnly(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "ao")
	db.SetMaxOpenConns(2)
	ctx := context.Background()
	timeout := 100 * time.Millisecond
	cfg := autoConfig(e, "ao")
	cfg.LockTimeout = timeout
	if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "ao", 1)); err != nil {
		t.Fatal(err)
	}

	holder := pinned(t, db)
	release := holdMigrationLock(t, e, holder, "ao_ledger")
	since := serverClock(t, e, db)
	run := openEnv(t, "pgx", "SQLB_PG_DSN")
	run.SetMaxOpenConns(1)
	done := startAuto(run, cfg, widgetsAt(e, "ao", 2, colorColumn("ao")))
	seenTrying(t, e, db, since, notYetAuto(t, done))
	held := time.Now()
	for time.Since(held) < 5*timeout {
		notYetAuto(t, done)()
		time.Sleep(10 * time.Millisecond)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if r := collectAuto(t, done); r.err != nil || len(r.res.Applied) != 1 {
		t.Fatalf("the run that waited past lock_timeout for the migration lock: applied\n%s%v", r.res.Applied.Text(), r.err)
	}
	setting := func(db *sql.DB) string {
		t.Helper()
		var v string
		if err := db.QueryRow("SHOW lock_timeout").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	var before string
	if err := holder.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if after := setting(run); after != before {
		t.Errorf("a change in a transaction left lock_timeout %q on its connection, was %q", after, before)
	}

	direct := openEnv(t, "pgx", "SQLB_PG_DSN")
	direct.SetMaxOpenConns(1)
	cfg.Direct = direct
	c := widgetsAt(e, "ao", 2, colorColumn("ao"))
	c.Migrations = []migrate.Migration{concurrentIndex("ao")}
	if r, err := migrate.Auto(ctx, run, cfg, c); err != nil || len(r.Applied) != 1 {
		t.Fatalf("a change alone: applied\n%s%v", r.Applied.Text(), err)
	}
	if after := setting(direct); after != before {
		t.Errorf("a change alone left lock_timeout %q on its connection, was %q", after, before)
	}
}
