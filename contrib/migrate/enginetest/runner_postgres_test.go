package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
)

// The change runner's Postgres-only behaviour: a concurrent index build with
// a second runner waiting, lock_timeout set for each change only, and a
// change that times out naming the session that held its table.

// runResult is a runner's report, sent back from the goroutine it ran on.
type runResult struct {
	ok  bool
	err error
}

// startRunner runs c on conn in a goroutine and returns where its result
// will arrive.
func startRunner(s runnerSetup, conn *sql.Conn, cfg migrate.Config, c migrate.TestChange) chan runResult {
	done := make(chan runResult, 1)
	go func() {
		ok, err := s.ledger.ApplyTestChange(context.Background(), conn, cfg, c)
		done <- runResult{ok, err}
	}()
	return done
}

// notYet fails the test if the runner whose result arrives on done has
// already returned.
func notYet(t *testing.T, what string, done chan runResult) func() {
	return func() {
		select {
		case r := <-done:
			t.Fatalf("%s returned too early: %v, %v", what, r.ok, r.err)
		default:
		}
	}
}

// collect waits for a runner's result.
func collect(t *testing.T, what string, done chan runResult) runResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not finish", what)
		return runResult{}
	}
}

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

// TestChangeRunner_PostgresConcurrentIndexWithASecondRunnerWaiting runs a
// CREATE INDEX CONCURRENTLY change while a second runner waits for the lock,
// under both lock kinds. The build waits, near its end, for every
// transaction whose snapshot is older than its own; a waiter that held one
// while it waited would deadlock with it (40P01) and leave the index invalid.
// The order is held, not raced: a row lock stops the build in its first
// phase, the second runner is started and seen trying for the lock, and only
// then is the build let through. The second runner then finds the ledger
// moved and applies nothing.
func TestChangeRunner_PostgresConcurrentIndexWithASecondRunnerWaiting(t *testing.T) {
	for _, kind := range []migrate.LockKind{migrate.LockTransaction, migrate.LockSession} {
		t.Run(kind.String(), func(t *testing.T) {
			ctx := context.Background()
			d := sqlb.PostgresDialect{}
			db := openEnv(t, "pgx", "SQLB_PG_DSN")
			prefix := "rc_" + kind.String()
			lock, err := migrate.NewLock(d, migrate.LockConfig{Kind: kind, Name: prefix + "_lock"})
			if err != nil {
				t.Fatal(err)
			}
			s := newRunnerSetup(t, d, db, prefix, lock)
			if _, err := db.Exec("INSERT INTO " + s.widgets() + " SELECT g FROM generate_series(1, 1000) g"); err != nil {
				t.Fatal(err)
			}
			index := prefix + "_widgets_id"
			build := migrate.TestChange{
				Owner: "acme/widgets", Path: fmt.Sprintf("table %q index %q", prefix+"_widgets", index), Table: s.widgets(),
				Detail: "create index concurrently", Effect: migrate.EffectAdditive, Generation: 2,
				Script:     ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY " + index + " ON " + s.widgets() + " (id)"}},
				PlannedSeq: 0, PlannedCount: 1,
			}
			// The transaction lock's session form needs a direct connection;
			// the session lock is held on the run's own, which its caller
			// chose because that connection is direct.
			var cfg migrate.Config
			if kind == migrate.LockTransaction {
				cfg.Direct = db
			}

			hold, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback() }()
			if _, err := hold.Exec("INSERT INTO " + s.widgets() + " VALUES (0)"); err != nil {
				t.Fatal(err)
			}

			doneA := startRunner(s, pinned(t, db), cfg, build)
			waitForActivity(t, db, "the build", "wait_event_type = 'Lock' AND query ILIKE 'CREATE INDEX CONCURRENTLY%'", notYet(t, "the build", doneA))

			b := pinned(t, db)
			pidB := sessionID(t, d, b)
			doneB := startRunner(s, b, migrate.Config{}, s.addColumn("note", 0, 1))
			seenWaiting(t, d, db, pidB, notYet(t, "the second runner", doneB))

			if err := hold.Commit(); err != nil {
				t.Fatal(err)
			}
			a, second := collect(t, "the build", doneA), collect(t, "the second runner", doneB)
			if !a.ok || a.err != nil {
				t.Errorf("the build: applied %v, %v", a.ok, a.err)
			}
			if second.ok || second.err != nil {
				t.Errorf("the second runner: applied %v, %v; want a replan, no error", second.ok, second.err)
			}
			var valid bool
			if err := db.QueryRow("SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass", index).Scan(&valid); err != nil || !valid {
				t.Errorf("the index is valid = %v (%v)", valid, err)
			}
			if seq, count := s.at(t); seq != 1 || count != 2 {
				t.Errorf("the ledger stands at (%d, %d), want (1, 2)", seq, count)
			}
			var held int
			if err := db.QueryRow("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'").Scan(&held); err != nil || held != 0 {
				t.Errorf("%d advisory locks left held (%v)", held, err)
			}
		})
	}
}

// waitForActivity returns once some backend in pg_stat_activity matches
// cond; early fails the test when what returned first.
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

// TestChangeRunner_PostgresLockTimeoutNamesTheBlocker holds widgets in
// ACCESS EXCLUSIVE mode from a session of the test's own and runs a change on
// it, in a transaction and alone: each gives up after its lock_timeout, not
// the default five seconds, with ErrLockTimeout naming the holding session,
// and writes no row.
func TestChangeRunner_PostgresLockTimeoutNamesTheBlocker(t *testing.T) {
	ctx := context.Background()
	d := sqlb.PostgresDialect{}
	db := openEnv(t, "pgx", "SQLB_PG_DSN")
	s := newRunnerSetup(t, d, db, "rt", nil)

	blocker := pinned(t, db)
	pid := sessionID(t, d, blocker)
	if _, err := blocker.ExecContext(ctx, "SET application_name = 'widgets-admin'"); err != nil {
		t.Fatal(err)
	}
	tx, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("LOCK TABLE " + s.widgets() + " IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`%s is held by pid %d (AccessExclusiveLock, application "widgets-admin", idle in transaction)`, s.widgets(), pid)

	cfg := migrate.Config{Direct: db, LockTimeout: 200 * time.Millisecond}
	alone := s.addColumn("ignored", 0, 1)
	alone.Script = ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY rt_widgets_id ON " + s.widgets() + " (id)"}}
	for name, c := range map[string]migrate.TestChange{"in a transaction": s.addColumn("note", 0, 1), "alone": alone} {
		t.Run(name, func(t *testing.T) {
			// A change with no lock_timeout would wait for the blocker for
			// ever; the deadline turns that into a failure.
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			start := time.Now()
			ok, err := s.apply(ctx, t, cfg, c)
			took := time.Since(start)
			if ok || !errors.Is(err, migrate.ErrLockTimeout) {
				t.Fatalf("applied %v, %v; want ErrLockTimeout", ok, err)
			}
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error does not name the blocker:\n  %v\nwant it to contain\n  %s", err, want)
			}
			if testing.Verbose() {
				t.Log(err)
			}
			if took > 3*time.Second {
				t.Errorf("gave up after %s, not after the 200ms lock_timeout", took)
			}
			if seq, count := s.at(t); seq != 0 || count != 1 {
				t.Errorf("a timed-out change wrote a row: the ledger stands at (%d, %d)", seq, count)
			}
		})
	}
}

// TestChangeRunner_PostgresLockTimeoutIsTheChangesOnly holds the migration
// lock for longer than lock_timeout and requires the waiting runner to get it
// and apply its change: lock_timeout is set after the lock is taken, so it
// bounds the change's own waits and never the wait for the migration lock.
// Then it reads lock_timeout back on the connections a change ran on: a
// change in a transaction sets it for that transaction only, and a change
// that ran alone resets it, so no setting is left on a connection going back
// to its pool.
func TestChangeRunner_PostgresLockTimeoutIsTheChangesOnly(t *testing.T) {
	ctx := context.Background()
	d := sqlb.PostgresDialect{}
	db := openEnv(t, "pgx", "SQLB_PG_DSN")
	s := newRunnerSetup(t, d, db, "ro", nil)
	timeout := 100 * time.Millisecond

	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	var got bool
	if err := holder.QueryRow("SELECT pg_try_advisory_xact_lock($1)", migrate.AdvisoryKey(s.lock)).Scan(&got); err != nil || !got {
		t.Fatalf("the holder could not take the lock: %v, %v", got, err)
	}
	waiter := pinned(t, db)
	pid := sessionID(t, d, waiter)
	done := startRunner(s, waiter, migrate.Config{LockTimeout: timeout}, s.addColumn("note", 0, 1))
	seenWaiting(t, d, db, pid, notYet(t, "the runner", done))
	held := time.Now()
	for time.Since(held) < 5*timeout {
		notYet(t, "the runner", done)()
		time.Sleep(10 * time.Millisecond)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if r := collect(t, "the runner", done); !r.ok || r.err != nil {
		t.Fatalf("the runner that waited past lock_timeout for the migration lock: applied %v, %v", r.ok, r.err)
	}

	setting := func(conn *sql.Conn) string {
		t.Helper()
		var v string
		if err := conn.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := setting(waiter)
	if ok, err := s.ledger.ApplyTestChange(ctx, waiter, migrate.Config{LockTimeout: timeout}, s.addColumn("label", 1, 2)); !ok || err != nil {
		t.Fatalf("a change in a transaction: %v, %v", ok, err)
	}
	if after := setting(waiter); after != before {
		t.Errorf("a change in a transaction left lock_timeout %q on its connection, was %q", after, before)
	}
	// One connection in the direct pool, so the change runs on the
	// connection read here.
	direct := openEnv(t, "pgx", "SQLB_PG_DSN")
	direct.SetMaxOpenConns(1)
	alone := s.addColumn("ignored", 2, 3)
	alone.Script = ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY ro_widgets_id ON " + s.widgets() + " (id)"}}
	if ok, err := s.apply(ctx, t, migrate.Config{Direct: direct, LockTimeout: timeout}, alone); !ok || err != nil {
		t.Fatalf("a change alone: %v, %v", ok, err)
	}
	dconn := pinned(t, direct)
	if after := setting(dconn); after != before {
		t.Errorf("a change alone left lock_timeout %q on its connection, was %q", after, before)
	}
}
