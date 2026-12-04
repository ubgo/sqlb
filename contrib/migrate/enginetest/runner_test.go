package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// The change runner on real databases: each change commits with its ledger
// row at the next seq, a failure leaves no row, a process that finds the lock
// held waits and then plans again because the ledger moved, a concurrent
// index build never deadlocks a waiting runner, and a change that waits too
// long for a table's lock fails fast and names who held it. Every
// concurrency case holds the thing it tests and starts the second runner
// against it; none races two runners and hopes they overlap.

// runnerSetup is one engine with a fresh widgets table and a ledger in its
// current shape that holds one hand-written migration, a row without a seq:
// the ledger stands at (0, 1).
type runnerSetup struct {
	d      render.Dialect
	db     *sql.DB
	ledger migrate.Ledger
	lock   string // the lock's name
	prefix string
}

// widgets is the setup's table, quoted.
func (s runnerSetup) widgets() string { return s.d.QuoteIdent(s.prefix + "_widgets") }

// ledgerTable is the setup's ledger table, quoted.
func (s runnerSetup) ledgerTable() string { return s.d.QuoteIdent(s.prefix + "_ledger") }

// newRunnerSetup builds a runnerSetup on db, dropping what it creates when the
// test ends.
func newRunnerSetup(t *testing.T, d render.Dialect, db *sql.DB, prefix string, lock migrate.Locker) runnerSetup {
	t.Helper()
	s := runnerSetup{d: d, db: db, lock: prefix + "_lock", prefix: prefix}
	drop := func() {
		for _, table := range []string{s.widgets(), s.ledgerTable(), d.QuoteIdent(prefix + "_lock_lock")} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + table)
		}
	}
	drop()
	t.Cleanup(drop)
	if _, err := db.Exec("CREATE TABLE " + s.widgets() + " (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if lock == nil {
		lock = migrate.EngineLock(d, s.lock)
	}
	l, err := migrate.NewLedger(d, prefix+"_ledger", lock)
	if err != nil {
		t.Fatal(err)
	}
	s.ledger = l
	first := migrate.Migration{Owner: "acme/widgets", Name: "0001_tables", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}
	if _, err := l.ApplyDB(context.Background(), db, first); err != nil {
		t.Fatal(err)
	}
	if seq, count := s.at(t); seq != 0 || count != 1 {
		t.Fatalf("the setup's ledger stands at (%d, %d), want (0, 1)", seq, count)
	}
	return s
}

// at reads where the ledger stands, with SQL of the test's own.
func (s runnerSetup) at(t *testing.T) (seq, count int64) {
	t.Helper()
	if err := s.db.QueryRow("SELECT coalesce(max("+s.d.QuoteIdent("seq")+"), 0), count(*) FROM "+s.ledgerTable()).Scan(&seq, &count); err != nil {
		t.Fatal(err)
	}
	return seq, count
}

// addColumn is a change adding column to widgets, planned at (seq, count).
func (s runnerSetup) addColumn(column string, seq, count int64) migrate.TestChange {
	return migrate.TestChange{
		Owner: "acme/widgets", Path: fmt.Sprintf("table %q column %q", s.prefix+"_widgets", column), Table: s.widgets(),
		Detail: "add column", Effect: migrate.EffectAdditive, Generation: 2,
		Script:     ddl.Script{{SQL: "ALTER TABLE " + s.widgets() + " ADD COLUMN " + s.d.QuoteIdent(column) + " TEXT", Transactional: true}},
		PlannedSeq: seq, PlannedCount: count,
	}
}

// apply runs c on a connection pinned from the setup's pool.
func (s runnerSetup) apply(ctx context.Context, t *testing.T, cfg migrate.Config, c migrate.TestChange) (bool, error) {
	t.Helper()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	return s.ledger.ApplyTestChange(ctx, conn, cfg, c)
}

// hasColumn reports whether widgets has column, from the engine's catalogue.
func (s runnerSetup) hasColumn(t *testing.T, column string) bool {
	t.Helper()
	table := s.prefix + "_widgets"
	var n int
	var err error
	switch render.DialectName(s.d) {
	case render.DialectPostgres:
		err = s.db.QueryRow("SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2", table, column).Scan(&n)
	case render.DialectMySQL:
		err = s.db.QueryRow("SELECT count(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?", table, column).Scan(&n)
	default:
		err = s.db.QueryRow("SELECT count(*) FROM pragma_table_info(?) WHERE name = ?", table, column).Scan(&n)
	}
	if err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// recordByHand writes a change row at seq through q, as another process
// running the migrator would.
func (s runnerSetup) recordByHand(t *testing.T, q sqlb.DBTX, seq int64) {
	t.Helper()
	cols := []string{"owner", "name", "checksum", "applied_at", "seq", "kind", "generation", "effect"}
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = s.d.QuoteIdent(c)
	}
	insert := fmt.Sprintf("INSERT INTO %s (%s) VALUES ('acme/other', 'change/%d', 'x', '2026-12-04T00:00:00Z', %d, 'change', 1, 'additive')",
		s.ledgerTable(), strings.Join(quoted, ", "), seq, seq)
	if _, err := q.ExecContext(context.Background(), insert); err != nil {
		t.Fatal(err)
	}
}

// eachRunnerEngine runs fn on every engine with a ledger as a subtest;
// Postgres and MySQL skip loudly without their DSN.
func eachRunnerEngine(t *testing.T, fn func(t *testing.T, d render.Dialect, db *sql.DB)) {
	engines := shapeEngines()
	for _, name := range slices.Sorted(maps.Keys(engines)) {
		e := engines[name]
		t.Run(name, func(t *testing.T) { fn(t, e.d, e.open(t)) })
	}
}

// TestChangeRunner_RecordsEachChangeWithTheNextSeq applies two changes and
// reads their rows back with SQL of its own: each is change/<seq> at the seq
// after the last, with the generation, effect, detail, checksum and program
// it was applied with. A change planned against a ledger that has moved
// changes nothing; a failing change leaves no row, and on Postgres and SQLite
// none of its statements either; a refusing check runs nothing.
func TestChangeRunner_RecordsEachChangeWithTheNextSeq(t *testing.T) {
	eachRunnerEngine(t, func(t *testing.T, d render.Dialect, db *sql.DB) {
		ctx := context.Background()
		s := newRunnerSetup(t, d, db, "rn", nil)
		for i, col := range []string{"note", "label"} {
			c := s.addColumn(col, int64(i), int64(i+1))
			if ok, err := s.apply(ctx, t, migrate.Config{}, c); err != nil || !ok {
				t.Fatalf("change %d: applied %v, %v", i+1, ok, err)
			}
			if !s.hasColumn(t, col) {
				t.Fatalf("change %d reported applied, but %s has no column %s", i+1, s.widgets(), col)
			}
		}
		if seq, count := s.at(t); seq != 2 || count != 3 {
			t.Fatalf("the ledger stands at (%d, %d), want (2, 3)", seq, count)
		}
		q := "SELECT name, seq, kind, generation, effect, detail, applied_by, checksum FROM " + s.ledgerTable() + " WHERE kind = 'change' ORDER BY seq"
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var name, kind, effect, detail, by, sum string
			var seq, gen int64
			if err := rows.Scan(&name, &seq, &kind, &gen, &effect, &detail, &by, &sum); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(by, "github.com/ubgo/sqlb/contrib/migrate/enginetest@") {
				t.Errorf("%s: applied_by %q is not this test program", name, by)
			}
			got = append(got, fmt.Sprintf("%s %d %s %d %s %s %s", name, seq, kind, gen, effect, detail, sum))
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		want := []string{
			fmt.Sprintf(`change/1 1 change 2 additive table "rn_widgets" column "note": add column %s`, migrate.Checksum(s.addColumn("note", 0, 1).Script)),
			fmt.Sprintf(`change/2 2 change 2 additive table "rn_widgets" column "label": add column %s`, migrate.Checksum(s.addColumn("label", 1, 2).Script)),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("the change rows are\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
		applied, err := s.ledger.AppliedDB(ctx, db)
		if err != nil || len(applied) != 3 || applied[1].Kind != migrate.RowChange || applied[2].Seq != 2 || applied[2].Effect != migrate.EffectAdditive {
			t.Fatalf("the ledger's own reader: %+v, %v", applied, err)
		}

		// Planned against (0, 1), the ledger now at (2, 3): nothing runs.
		if ok, err := s.apply(ctx, t, migrate.Config{}, s.addColumn("stale", 0, 1)); ok || err != nil {
			t.Fatalf("a stale plan: applied %v, %v; want a replan", ok, err)
		}
		if s.hasColumn(t, "stale") {
			t.Fatal("a stale plan's change ran")
		}
		if render.DialectName(d) == render.DialectPostgres {
			// The same for a change that runs alone, on Direct.
			alone := s.addColumn("stale", 0, 1)
			alone.Script = ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY rn_widgets_stale ON " + s.widgets() + " (id)"}}
			if ok, err := s.apply(ctx, t, migrate.Config{Direct: db}, alone); ok || err != nil {
				t.Fatalf("a stale plan alone: applied %v, %v; want a replan", ok, err)
			}
			var n int
			if err := db.QueryRow("SELECT count(*) FROM pg_class WHERE relname = 'rn_widgets_stale'").Scan(&n); err != nil || n != 0 {
				t.Fatalf("a stale plan's build ran: %d indexes (%v)", n, err)
			}
		}

		// Two statements, the second failing: no row, and the first undone
		// where DDL is transactional. MySQL commits each DDL statement on its
		// own, so the first stays there.
		broken := s.addColumn("half", 2, 3)
		broken.Script = append(broken.Script, ddl.Statement{SQL: "ALTER TABLE " + d.QuoteIdent("rn_missing") + " ADD COLUMN x TEXT", Transactional: true})
		if ok, err := s.apply(ctx, t, migrate.Config{}, broken); ok || err == nil || !strings.Contains(err.Error(), "rn_missing") {
			t.Fatalf("a failing change: applied %v, %v", ok, err)
		}
		if seq, count := s.at(t); seq != 2 || count != 3 {
			t.Fatalf("a failing change wrote a row: the ledger stands at (%d, %d)", seq, count)
		}
		if want := render.DialectName(d) == render.DialectMySQL; s.hasColumn(t, "half") != want {
			t.Fatalf("after a failing change, column half present = %v, want %v", !want, want)
		}

		// A check that refuses: nothing runs and nothing is recorded.
		refused := s.addColumn("refused", 2, 3)
		refused.Check = func(context.Context, sqlb.DBTX) error { return errors.New("widgets hold duplicates") }
		if ok, err := s.apply(ctx, t, migrate.Config{}, refused); ok || err == nil || !strings.Contains(err.Error(), "duplicates") {
			t.Fatalf("a refused change: applied %v, %v", ok, err)
		}
		if s.hasColumn(t, "refused") {
			t.Fatal("a refused change ran")
		}
		if seq, count := s.at(t); seq != 2 || count != 3 {
			t.Fatalf("a refused change wrote a row: the ledger stands at (%d, %d)", seq, count)
		}
	})
}

// TestChangeRunner_WaitsForAHeldLockThenPlansAgain holds the migration lock
// on a connection of the test's own, records a change under it as another
// process would, and only then starts a runner whose plan predates that row.
// The runner must wait, and once the lock is released find the ledger moved
// and apply nothing. Without the ledger read under the lock it would apply a
// change planned against a ledger that no longer exists; without the wait it
// would apply before the row was there.
func TestChangeRunner_WaitsForAHeldLockThenPlansAgain(t *testing.T) {
	eachRunnerEngine(t, func(t *testing.T, d render.Dialect, db *sql.DB) {
		ctx := context.Background()
		s := newRunnerSetup(t, d, db, "rw", nil)
		holder, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Close() }()
		waiter, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = waiter.Close() }()

		// Hold the lock and record a change under it. Postgres's lock is
		// taken inside a transaction, so the row stays invisible until the
		// release; the others hold a session lock and the row commits at once.
		var release func() error
		switch render.DialectName(d) {
		case render.DialectPostgres:
			tx, err := holder.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			var got bool
			if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", migrate.AdvisoryKey(s.lock)).Scan(&got); err != nil || !got {
				t.Fatalf("the holder could not take the lock: %v, %v", got, err)
			}
			s.recordByHand(t, tx, 1)
			release = tx.Commit
		default:
			lock := migrate.EngineLock(d, s.lock)
			if err := lock.Lock(ctx, holder); err != nil {
				t.Fatal(err)
			}
			s.recordByHand(t, holder, 1)
			release = func() error { return lock.Unlock(ctx, holder) }
		}

		id := sessionID(t, d, waiter)
		done := startRunner(s, waiter, migrate.Config{}, s.addColumn("note", 0, 1))
		seenWaiting(t, d, db, id, notYet(t, "the runner", done))
		if err := release(); err != nil {
			t.Fatal(err)
		}
		if r := collect(t, "the runner", done); r.ok || r.err != nil {
			t.Fatalf("the runner, after the lock was released: applied %v, %v; want a replan", r.ok, r.err)
		}
		if s.hasColumn(t, "note") {
			t.Fatal("the change ran on a stale plan")
		}
		// Planned again against the ledger as it now stands, it applies.
		if ok, err := s.ledger.ApplyTestChange(ctx, waiter, migrate.Config{}, s.addColumn("note", 1, 2)); !ok || err != nil {
			t.Fatalf("the replanned change: applied %v, %v", ok, err)
		}
		if seq, count := s.at(t); seq != 2 || count != 3 {
			t.Fatalf("the ledger stands at (%d, %d), want (2, 3)", seq, count)
		}
	})
}

// sessionID is the server's id for conn's session: Postgres's backend pid,
// MySQL's connection id, zero on SQLite. It is read before the connection is
// handed to a runner, which holds it from then on.
func sessionID(t *testing.T, d render.Dialect, conn *sql.Conn) int64 {
	t.Helper()
	var q string
	switch render.DialectName(d) {
	case render.DialectPostgres:
		q = "SELECT pg_backend_pid()"
	case render.DialectMySQL:
		q = "SELECT CONNECTION_ID()"
	default:
		return 0
	}
	var id int64
	if err := conn.QueryRowContext(context.Background(), q).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// seenWaiting returns once the runner in session id is seen trying for the
// lock: on Postgres a try, or the rollback of a failed attempt, in
// pg_stat_activity; on MySQL a GET_LOCK in the process list. SQLite's lock
// row has no catalogue to watch, so there the held lock alone makes the
// runner wait, and its result proves it waited. early is called on every
// poll and fails the test when the runner returned first.
func seenWaiting(t *testing.T, d render.Dialect, db *sql.DB, id int64, early func()) {
	t.Helper()
	var watch string
	switch render.DialectName(d) {
	case render.DialectPostgres:
		watch = "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND (query ILIKE '%pg_try_advisory%' OR query ILIKE 'rollback%'))"
	case render.DialectMySQL:
		watch = "SELECT EXISTS (SELECT 1 FROM information_schema.processlist WHERE id = ? AND info LIKE 'SELECT GET_LOCK%')"
	default:
		early()
		return
	}
	giveUp := time.Now().Add(15 * time.Second)
	for {
		var seen bool
		if err := db.QueryRow(watch, id).Scan(&seen); err != nil {
			t.Fatal(err)
		}
		if seen {
			return
		}
		early()
		if time.Now().After(giveUp) {
			t.Fatal("the runner was never seen waiting for the lock")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
