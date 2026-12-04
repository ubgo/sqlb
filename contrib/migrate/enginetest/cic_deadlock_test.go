package enginetest

import (
	"context"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
)

// A second replica starting while the first runs CREATE INDEX CONCURRENTLY.
// The concurrent build waits, near its end, for every transaction whose
// snapshot is older than its own to finish. A waiter blocked in a lock
// statement holds a snapshot for as long as it is blocked, so a replica that
// waited for the migration key inside a statement (pg_advisory_xact_lock in
// its transaction, or pg_advisory_lock outside one) was waited for by the
// build it was waiting for: Postgres reported "deadlock detected" and left
// the index invalid. A waiter now waits between short attempts that hold
// nothing, so the build never waits on it.
//
// The order is held, not raced: a third connection holds a row lock on the
// table, so the build provably stops in its first phase; the second replica
// is then started and observed waiting for the key; only then is the row
// lock released and the build let through to the phase that waited on the
// second replica.

// TestLedger_PostgresConcurrentIndexWithASecondReplicaWaiting runs the
// scenario under both Postgres lock kinds.
func TestLedger_PostgresConcurrentIndexWithASecondReplicaWaiting(t *testing.T) {
	for _, kind := range []migrate.LockKind{migrate.LockTransaction, migrate.LockSession} {
		t.Run(kind.String(), func(t *testing.T) {
			concurrentIndexWithAWaiter(t, kind, "cic_"+kind.String())
		})
	}
}

func concurrentIndexWithAWaiter(t *testing.T, kind migrate.LockKind, prefix string) {
	ctx := context.Background()
	db := openEnv(t, "pgx", "SQLB_PG_DSN")
	d := sqlb.PostgresDialect{}
	drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + prefix + "_items, " + prefix + "_ledger") }
	drop()
	t.Cleanup(drop)
	if _, err := db.Exec("CREATE TABLE " + prefix + "_items (id INTEGER, n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO " + prefix + "_items SELECT g, g FROM generate_series(1, 1000) g"); err != nil {
		t.Fatal(err)
	}
	lock, err := migrate.NewLock(d, migrate.LockConfig{Kind: kind, Name: prefix + "_lock"})
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := migrate.NewLedger(d, prefix+"_ledger", lock)
	if err != nil {
		t.Fatal(err)
	}
	ms := []migrate.Migration{{Owner: "acme", Name: "001_index", Script: ddl.Script{
		{SQL: "CREATE INDEX CONCURRENTLY " + prefix + "_items_n ON " + prefix + "_items (n)"},
	}}}

	// The row lock that stops the build in its first phase.
	hold, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback() }()
	if _, err := hold.Exec("INSERT INTO " + prefix + "_items VALUES (0, 0)"); err != nil {
		t.Fatal(err)
	}

	type result struct {
		applied []string
		err     error
	}
	start := func() (pid int, done chan result) {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			t.Fatal(err)
		}
		done = make(chan result, 1)
		go func() {
			applied, err := ledger.Apply(ctx, conn, ms...)
			done <- result{applied, err}
		}()
		return pid, done
	}
	// waitUntil polls pg_stat_activity for pid until cond holds; done is the
	// replica's own result, which must not arrive first.
	waitUntil := func(what string, pid int, cond string, done chan result) {
		t.Helper()
		giveUp := time.Now().Add(15 * time.Second)
		for {
			var ok bool
			if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND ("+cond+"))", pid).Scan(&ok); err != nil {
				t.Fatal(err)
			}
			if ok {
				return
			}
			select {
			case r := <-done:
				t.Fatalf("%s returned before it was seen waiting: %v, %v", what, r.applied, r.err)
			default:
			}
			if time.Now().After(giveUp) {
				t.Fatalf("%s never reached the expected state", what)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	// Replica A takes the key and starts the build, which stops at the row lock.
	pidA, doneA := start()
	waitUntil("replica A", pidA, "wait_event_type = 'Lock' AND query ILIKE 'CREATE INDEX CONCURRENTLY%'", doneA)

	// Replica B starts and waits for the key. A waiter is seen either blocked
	// on the advisory lock inside a statement, the old behaviour, or as having
	// made an attempt on it: the trying statement, or the rollback that ends a
	// failed attempt's transaction.
	pidB, doneB := start()
	waitUntil("replica B", pidB, "wait_event = 'advisory' OR query ILIKE '%pg_try_advisory%' OR query ILIKE 'rollback%'", doneB)

	// Let the build through.
	if err := hold.Commit(); err != nil {
		t.Fatal(err)
	}
	collect := func(what string, done chan result) result {
		t.Helper()
		select {
		case r := <-done:
			return r
		case <-time.After(30 * time.Second):
			t.Fatalf("%s did not finish", what)
			return result{}
		}
	}
	a, b := collect("replica A", doneA), collect("replica B", doneB)
	if a.err != nil || len(a.applied) != 1 {
		t.Errorf("replica A, holding the key through the build: applied %v, %v", a.applied, a.err)
	}
	if b.err != nil || len(b.applied) != 0 {
		t.Errorf("replica B, waiting for the key: applied %v, %v; want nothing applied and no error", b.applied, b.err)
	}
	var valid bool
	if err := db.QueryRow("SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass", prefix+"_items_n").Scan(&valid); err != nil {
		t.Fatalf("the index: %v", err)
	}
	if !valid {
		t.Error("the index was left invalid")
	}
	var rows int
	if err := db.QueryRow("SELECT count(*) FROM " + prefix + "_ledger").Scan(&rows); err != nil || rows != 1 {
		t.Errorf("the ledger holds %d rows (%v), want 1", rows, err)
	}
	var held int
	if err := db.QueryRow("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'").Scan(&held); err != nil || held != 0 {
		t.Errorf("%d advisory locks left held (%v)", held, err)
	}
}
