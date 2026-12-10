package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// RunLocked on every engine: another tool's schema step, run by every
// replica of a deploy, serialized with Auto and Ledger.Apply under the
// migration lock. Each test holds the lock first and only then starts the
// call that must wait for it, never racing two calls for it. The step's table
// is prefix_notes, which freshAutoDB drops with the fixture's.

// notesTable is the table another tool's schema step creates under prefix.
func notesTable(e autoEngine, prefix string) string {
	return "CREATE TABLE " + e.d.QuoteIdent(prefix+"_notes") + " (id INTEGER PRIMARY KEY, body VARCHAR(100))"
}

// seedNote is an idempotent step of another tool: it reads whether note 1
// is there and writes it only when it is not, reporting whether it wrote.
// Read first, then write: the order a schema tool reads its catalogue in, and
// the one that needs the lock, since two replicas could both read "absent".
func seedNote(e autoEngine, prefix string, wrote *bool) func(ctx context.Context, tx sqlb.DBTX) error {
	table := e.d.QuoteIdent(prefix + "_notes")
	return func(ctx context.Context, tx sqlb.DBTX) error {
		rows, err := tx.QueryContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE id = 1")
		if err != nil {
			return err
		}
		var n int
		if rows.Next() {
			err = rows.Scan(&n)
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil || n > 0 {
			return err
		}
		*wrote = true
		_, err = tx.ExecContext(ctx, "INSERT INTO "+table+" (id, body) VALUES (1, 'seeded')")
		return err
	}
}

// notes is how many rows prefix_notes holds.
func notes(t *testing.T, e autoEngine, db *sql.DB, prefix string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + e.d.QuoteIdent(prefix+"_notes")).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// runResult is a RunLocked's error, sent back from its goroutine.
type runResult struct{ err error }

// startRunLocked runs RunLocked for cfg in a goroutine and returns where its
// error arrives.
func startRunLocked(db *sql.DB, cfg migrate.Config, fn func(context.Context, sqlb.DBTX) error) chan runResult {
	done := make(chan runResult, 1)
	go func() { done <- runResult{migrate.RunLocked(context.Background(), db, cfg, fn)} }()
	return done
}

// notYetRun fails the test if the call whose result arrives on done has
// already returned.
func notYetRun(t *testing.T, done chan runResult) func() {
	return func() {
		select {
		case r := <-done:
			t.Fatalf("RunLocked returned while the lock was held: %v", r.err)
		default:
		}
	}
}

// collectRun waits for a RunLocked's result.
func collectRun(t *testing.T, done chan runResult) error {
	t.Helper()
	select {
	case r := <-done:
		return r.err
	case <-time.After(60 * time.Second):
		t.Fatal("RunLocked did not finish")
		return nil
	}
}

// heldInside runs RunLocked for cfg in a goroutine with fn, then blocks
// inside the transaction until the returned release is called, and returns
// once fn has run, so the caller knows the lock is held. Its result arrives
// on done.
func heldInside(t *testing.T, db *sql.DB, cfg migrate.Config, fn func(context.Context, sqlb.DBTX) error) (release func(), done chan runResult) {
	t.Helper()
	inside, hold := make(chan struct{}), make(chan struct{})
	done = startRunLocked(db, cfg, func(ctx context.Context, tx sqlb.DBTX) error {
		err := fn(ctx, tx)
		close(inside)
		<-hold
		return err
	})
	select {
	case <-inside:
	case r := <-done:
		t.Fatalf("the holding RunLocked returned before it held the lock: %v", r.err)
	case <-time.After(finishWithin):
		t.Fatal("the holding RunLocked never got the lock")
	}
	var once sync.Once
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	return release, done
}

// TestRunLocked_WaitsForAHeldMigrationLock holds the migration lock Auto
// takes for the config on a connection of the test's own, as a replica's run
// would, then starts RunLocked, which must wait, be seen trying for the lock
// where the engine shows it, and run its step once the lock is released.
func TestRunLocked_WaitsForAHeldMigrationLock(t *testing.T) {
	eachAutoEngine(t, "rw", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "rw")
		if _, err := db.Exec(notesTable(e, "rw")); err != nil {
			t.Fatal(err)
		}
		release := holdMigrationLock(t, e, pinned(t, db), "rw_ledger")
		since := serverClock(t, e, db)
		wrote := false
		done := startRunLocked(db, cfg, seedNote(e, "rw", &wrote))
		seenTrying(t, e, db, since, notYetRun(t, done))
		if err := release(); err != nil {
			t.Fatal(err)
		}
		if err := collectRun(t, done); err != nil || !wrote || notes(t, e, db, "rw") != 1 {
			t.Fatalf("after the lock was released: %v, wrote %t", err, wrote)
		}
	})
}

// TestRunLocked_ASecondReplicaWaitsAndFindsTheWorkDone is two replicas of a
// deploy running the same step of another tool: the first holds the lock
// inside its transaction, having written the row, the second must wait for
// it, and then reads the committed row and writes nothing. Without the lock
// the second would read the row as absent and write it again.
func TestRunLocked_ASecondReplicaWaitsAndFindsTheWorkDone(t *testing.T) {
	eachAutoEngine(t, "rr", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "rr")
		if _, err := db.Exec(notesTable(e, "rr")); err != nil {
			t.Fatal(err)
		}
		firstWrote, secondWrote := false, false
		release, first := heldInside(t, db, cfg, seedNote(e, "rr", &firstWrote))
		since := serverClock(t, e, db)
		second := startRunLocked(db, cfg, seedNote(e, "rr", &secondWrote))
		seenTrying(t, e, db, since, notYetRun(t, second))
		release()
		if err := collectRun(t, first); err != nil || !firstWrote {
			t.Fatalf("the first replica: %v, wrote %t", err, firstWrote)
		}
		if err := collectRun(t, second); err != nil || secondWrote {
			t.Fatalf("the second replica: %v, wrote %t; want it to find the row", err, secondWrote)
		}
		if n := notes(t, e, db, "rr"); n != 1 {
			t.Fatalf("%d rows, want 1", n)
		}
	})
}

// TestRunLocked_ExcludesAuto holds RunLocked inside the step of another tool
// that creates a table, and starts Auto with a release whose hand-written
// migration writes into that table. Auto must wait, and once the step
// commits, run and find the table there. Had Auto run beside the step, its
// migration would have failed on a table that did not exist yet.
// On SQLite the step's BEGIN IMMEDIATE alone already keeps Auto out, since
// Auto's lock row is a write; there the lock itself is proven by the two
// tests that hold it on a connection of their own.
func TestRunLocked_ExcludesAuto(t *testing.T) {
	eachAutoEngine(t, "rx", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, "rx")
		release, step := heldInside(t, db, cfg, func(ctx context.Context, tx sqlb.DBTX) error {
			_, err := tx.ExecContext(ctx, notesTable(e, "rx"))
			return err
		})
		c := widgetsAt(e, "rx", 1)
		c.Migrations = []migrate.Migration{{Name: "0001_first_note", Script: ddl.Script{{
			SQL: "INSERT INTO " + e.d.QuoteIdent("rx_notes") + " (id, body) VALUES (1, 'from the release')", Transactional: true,
		}}}}
		since := serverClock(t, e, db)
		done := make(chan autoResult, 1)
		go func() {
			res, err := migrate.Auto(ctx, db, cfg, c)
			done <- autoResult{res, err}
		}()
		seenTrying(t, e, db, since, notYetAuto(t, done))
		release()
		if err := collectRun(t, step); err != nil {
			t.Fatalf("the step: %v", err)
		}
		r := collectAuto(t, done)
		if r.err != nil {
			t.Fatalf("Auto after the step: %v", r.err)
		}
		var objects []string
		for _, a := range r.res.Applied {
			objects = append(objects, a.Object)
		}
		if want := []string{`migration "0001_first_note"`, `table "rx_widgets"`}; !slices.Equal(objects, want) {
			t.Fatalf("Auto applied %v, want %v", objects, want)
		}
		if n := notes(t, e, db, "rx"); n != 1 {
			t.Fatalf("%d notes, want the release's one", n)
		}
	})
}

// TestRunLocked_WaitAndNoWaitGiveErrLocked pins LockConfig.Wait: with the
// lock held, LockNoWait fails at once and a short wait fails after it, both
// with ErrLocked and without running fn; an error from fn rolls its writes
// back and leaves the lock free, which LockNoWait then proves.
func TestRunLocked_WaitAndNoWaitGiveErrLocked(t *testing.T) {
	eachAutoEngine(t, "rn", func(t *testing.T, e autoEngine, db *sql.DB) {
		if _, err := db.Exec(notesTable(e, "rn")); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		withWait := func(w time.Duration) migrate.Config {
			cfg := autoConfig(e, "rn")
			cfg.Ledger.Lock.Wait = w
			return cfg
		}
		ran := false
		fn := func(context.Context, sqlb.DBTX) error { ran = true; return nil }
		release := holdMigrationLock(t, e, pinned(t, db), "rn_ledger")

		start := time.Now()
		err := migrate.RunLocked(ctx, db, withWait(migrate.LockNoWait), fn)
		if !errors.Is(err, migrate.ErrLocked) || ran {
			t.Fatalf("LockNoWait on a held lock: %v, ran %t", err, ran)
		}
		// MySQL's GET_LOCK takes its wait in whole seconds; a refusal
		// that waited is still far below that.
		if took := time.Since(start); took > 900*time.Millisecond {
			t.Fatalf("LockNoWait waited %s", took)
		}

		wait := 300 * time.Millisecond
		start = time.Now()
		err = migrate.RunLocked(ctx, db, withWait(wait), fn)
		if took := time.Since(start); !errors.Is(err, migrate.ErrLocked) || ran || took < wait {
			t.Fatalf("a %s wait on a held lock: %v after %s, ran %t", wait, err, took, ran)
		}

		if err := release(); err != nil {
			t.Fatal(err)
		}
		errStep := errors.New("acme step failed")
		wrote := false
		err = migrate.RunLocked(ctx, db, withWait(migrate.LockNoWait), func(ctx context.Context, tx sqlb.DBTX) error {
			if err := seedNote(e, "rn", &wrote)(ctx, tx); err != nil {
				return err
			}
			return errStep
		})
		if !errors.Is(err, errStep) || !wrote || notes(t, e, db, "rn") != 0 {
			t.Fatalf("a failing step: %v, wrote %t, %d rows left; want its error and its row rolled back", err, wrote, notes(t, e, db, "rn"))
		}
		if err := migrate.RunLocked(ctx, db, withWait(migrate.LockNoWait), fn); err != nil || !ran {
			t.Fatalf("the lock after a failing step: %v, ran %t; want it free", err, ran)
		}
	})
}

// TestRunLocked_PostgresWaiterHoldsNoTransaction watches the waiting
// connection in pg_stat_activity while the lock is held: between its tries it
// must hold no transaction, under both lock kinds. A waiter that slept or
// blocked inside one would hold a snapshot, and a CREATE INDEX CONCURRENTLY
// run under the lock would wait for it while the waiter waits for the lock.
// The test reads every transaction start the waiter's backend shows and fails
// on one seen at two samples further apart than a try takes.
func TestRunLocked_PostgresWaiterHoldsNoTransaction(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	for _, kind := range []migrate.LockKind{migrate.LockTransaction, migrate.LockSession} {
		t.Run(kind.String(), func(t *testing.T) {
			db := freshAutoDB(t, e, "rp")
			if _, err := db.Exec(notesTable(e, "rp")); err != nil {
				t.Fatal(err)
			}
			cfg := autoConfig(e, "rp")
			cfg.Ledger.Lock.Kind = kind
			// The waiter's pool has one connection, kept idle, so the
			// backend read here is the one RunLocked pins.
			waiterDB := e.open(t)
			waiterDB.SetMaxOpenConns(1)
			waiterDB.SetMaxIdleConns(1)
			var pid int
			if err := waiterDB.QueryRow("SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			release := holdMigrationLock(t, e, pinned(t, db), "rp_ledger")
			since := serverClock(t, e, db)
			wrote := false
			done := startRunLocked(waiterDB, cfg, seedNote(e, "rp", &wrote))
			seenTrying(t, e, db, since, notYetRun(t, done))

			// Sample long enough for retryLock's pause to reach its
			// ceiling, so a transaction held across a sleep is seen.
			firstSeen := map[time.Time]time.Time{}
			idle := 0
			for start := time.Now(); time.Since(start) < 2500*time.Millisecond; time.Sleep(3 * time.Millisecond) {
				notYetRun(t, done)()
				var xact sql.NullTime
				var state string
				if err := db.QueryRow("SELECT xact_start, coalesce(state, '') FROM pg_stat_activity WHERE pid = $1", pid).Scan(&xact, &state); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				if !xact.Valid {
					idle++
					continue
				}
				first, ok := firstSeen[xact.Time]
				if !ok {
					firstSeen[xact.Time] = now
					continue
				}
				if span := now.Sub(first); span > 100*time.Millisecond {
					t.Fatalf("the waiter held one transaction for %s while it waited (state %q)", span, state)
				}
			}
			if idle == 0 {
				t.Fatal("the waiter was never seen outside a transaction")
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
			if err := collectRun(t, done); err != nil || !wrote {
				t.Fatalf("after the lock was released: %v, wrote %t", err, wrote)
			}
		})
	}
}

// TestRunLocked_BehindATransactionPooler is three replicas starting together
// behind PgBouncer in transaction mode, each with its own pool: each runs the
// step of another tool under RunLocked and then Auto. The step writes its
// row once, Auto applies its table once, every call succeeds, and no
// advisory lock is left held on a pooled server connection.
func TestRunLocked_BehindATransactionPooler(t *testing.T) {
	p := startPooler(t)
	e := autoEngines()[render.DialectPostgres]
	direct := openPG(t, p.direct)
	noise(t, p.pooled)
	if _, err := direct.Exec(notesTable(e, "rb")); err != nil {
		t.Fatal(err)
	}
	cfg := autoConfig(e, "rb")
	ctx := context.Background()
	type replica struct {
		wrote   bool
		applied []string
		err     error
	}
	replicas := make([]replica, 3)
	var wg sync.WaitGroup
	for i := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := &replicas[i]
			db, err := sql.Open("pgx", p.pooled)
			if err != nil {
				r.err = err
				return
			}
			defer func() { _ = db.Close() }()
			runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			step := seedNote(e, "rb", &r.wrote)
			// A step that takes a while, so the replicas overlap.
			slow := func(ctx context.Context, tx sqlb.DBTX) error {
				if err := step(ctx, tx); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, "SELECT pg_sleep(0.2)")
				return err
			}
			if r.err = migrate.RunLocked(runCtx, db, cfg, slow); r.err != nil {
				return
			}
			res, err := migrate.Auto(runCtx, db, cfg, widgetsAt(e, "rb", 1))
			for _, a := range res.Applied {
				r.applied = append(r.applied, a.Object)
			}
			r.err = err
		}()
	}
	wg.Wait()
	var wrote, applied []string
	for i, r := range replicas {
		if r.err != nil {
			t.Fatalf("replica %d: %v", i+1, r.err)
		}
		if r.wrote {
			wrote = append(wrote, fmt.Sprint(i+1))
		}
		applied = append(applied, r.applied...)
	}
	if len(wrote) != 1 || notes(t, e, direct, "rb") != 1 {
		t.Fatalf("replicas %s wrote the row; want exactly one", strings.Join(wrote, ", "))
	}
	if want := []string{`table "rb_widgets"`}; !slices.Equal(applied, want) {
		t.Fatalf("the replicas applied %v between them, want %v", applied, want)
	}
	noAdvisoryLocks(t, direct, "after the replicas")
}
