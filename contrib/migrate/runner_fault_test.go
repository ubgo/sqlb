package migrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// The change runner's failure branches, driven with the fault driver: every
// statement the runner sends can be made to fail, and each case checks what
// ran, in order, so a failure is seen to roll back the change with its row,
// reset lock_timeout and release a session lock, and never to commit.

// sqlStateErr is a database error carrying a SQLSTATE, as pgx's and lib/pq's
// errors do.
type sqlStateErr string

func (e sqlStateErr) Error() string    { return "SQLSTATE " + string(e) }
func (e sqlStateErr) SQLState() string { return string(e) }

// lockTimedOut is Postgres giving up on lock_timeout.
const lockTimedOut = sqlStateErr("55P03")

// stepNames names each statement the runner sends by its part in the
// protocol, so a case reads as the protocol rather than as SQL. A statement
// that matches none, a change's own or BEGIN, COMMIT and ROLLBACK, is kept as
// it ran.
var stepNames = []struct{ match, name string }{
	{"pg_try_advisory_xact_lock", "try-xact-lock"},
	{"pg_try_advisory_lock", "try-session-lock"},
	{"pg_advisory_unlock", "unlock"},
	{"GET_LOCK", "get-lock"},
	{"RELEASE_LOCK", "release-lock"},
	{"coalesce(max(", "read-ledger"},
	{"set_config('lock_timeout'", "set-timeout"},
	{"RESET lock_timeout", "reset-timeout"},
	{"pg_locks", "read-blockers"},
	{"INSERT INTO", "record"},
	{"UPDATE \"ledger\"", "rerecord"},
	{"UPDATE `ledger`", "rerecord"},
}

// steps is what f ran, named.
func steps(f *faultDB) string {
	out := make([]string, 0, len(f.log))
	for _, s := range f.log {
		name := s
		for _, n := range stepNames {
			if strings.Contains(s, n.match) {
				name = n.name
				break
			}
		}
		out = append(out, name)
	}
	return strings.Join(out, " | ")
}

// runnerCase is one run of a change against a fault database.
type runnerCase struct {
	name   string
	edit   func(pinned, direct *faultDB, c *plannedChange)
	direct bool // pass the direct database as Config.Direct
	want   error
	// applied is the expected report; pinned and direct are what each
	// database ran.
	applied        bool
	pinned, onDial string
	// says is a fragment the error must contain.
	says string
}

// ledgerAt is where every case's ledger stands when the change was planned.
var ledgerAt = []driver.Value{int64(3), int64(5)}

// blockerRow is one session holding the change's table.
var blockerRow = []driver.Value{int64(42), "AccessExclusiveLock", "widgets-admin", "idle in transaction"}

// fresh is a fault database on which every statement the runner sends on
// Postgres succeeds.
func fresh() *faultDB {
	return &faultDB{
		exec: map[string]error{
			"set_config": nil, "ALTER": nil, "CREATE INDEX": nil, "INSERT INTO": nil, "RESET": nil, "pg_advisory_unlock": nil,
		},
		query: map[string]fakeQuery{
			"pg_try_advisory_xact_lock": {rows: 1},
			"pg_try_advisory_lock":      {rows: 1},
			"coalesce(max(":             {rows: 1, values: ledgerAt},
			"pg_locks":                  {rows: 1, values: blockerRow},
		},
	}
}

// runCases runs each case with a fresh pair of databases through l.
func runCases(t *testing.T, l Ledger, base plannedChange, cases []runnerCase) {
	t.Helper()
	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pinned, direct := fresh(), fresh()
			c := base
			if tc.edit != nil {
				tc.edit(pinned, direct, &c)
			}
			var cfg Config
			if tc.direct {
				cfg.Direct = direct.open()
			}
			conn, err := pinned.open().Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, err := applyPlanned(ctx, l, conn, cfg, c)
			// A transaction left open keeps its connection, and closing the
			// connection would wait for it for ever, so it is a failure here
			// and the connection is left to the test's end.
			if n := pinned.openTx() + direct.openTx(); n > 0 {
				t.Fatalf("%d transactions left open (%v); ran %s", n, err, steps(pinned))
			}
			_ = conn.Close()
			switch {
			case errors.Is(err, errUnexpected):
				t.Fatalf("the case sent a statement the fake was not told about: %v", err)
			case tc.want == nil && err != nil:
				t.Fatalf("got %v, want no error", err)
			case tc.want != nil && !errors.Is(err, tc.want):
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)) {
				t.Errorf("the error %v does not say %q", err, tc.says)
			}
			if got != tc.applied {
				t.Errorf("applied = %v, want %v", got, tc.applied)
			}
			if s := steps(pinned); s != tc.pinned {
				t.Errorf("the run's connection ran\n  %s\nwant\n  %s", s, tc.pinned)
			}
			if s := steps(direct); s != tc.onDial {
				t.Errorf("the direct connection ran\n  %s\nwant\n  %s", s, tc.onDial)
			}
		})
	}
}

// failExec makes the statement matching match fail with err.
func failExec(match string, err error) func(pinned, direct *faultDB, c *plannedChange) {
	return func(pinned, direct *faultDB, _ *plannedChange) {
		pinned.exec[match], direct.exec[match] = err, err
	}
}

// failQuery makes the query matching match fail as q says.
func failQuery(match string, q fakeQuery) func(pinned, direct *faultDB, c *plannedChange) {
	return func(pinned, direct *faultDB, _ *plannedChange) {
		pinned.query[match], direct.query[match] = q, q
	}
}

// refuse is a change's check that refuses it: a check of no kind, which
// refuses rather than passes.
func refuse(_, _ *faultDB, c *plannedChange) {
	c.check = checks{{}}
}

// plannedChange is a change with where the ledger stood when it was
// planned, what the runner compares under the lock.
type plannedChange struct {
	change
	at fingerprint
}

// applyPlanned runs c on conn under cfg as a run of one change, the ledger's
// plain lock held around it, and reports whether the change ran: false with a
// nil error is the ledger found moved, the run told to plan again.
func applyPlanned(ctx context.Context, l Ledger, conn *sql.Conn, cfg Config, c plannedChange) (bool, error) {
	r := newRunner(l, conn, cfg)
	var out outcome
	err := r.hold(ctx, func() error {
		var err error
		out, err = r.apply(ctx, c.change, c.at)
		return err
	})
	return out == applied && err == nil, err
}

// widgetsChange is a transactional change planned at ledgerAt.
func widgetsChange() plannedChange {
	return plannedChange{
		change: change{
			owner: "acme/widgets", kind: RowChange, path: `table "widgets" column "note"`, table: `"widgets"`, detail: "add column",
			effect: EffectAdditive, generation: 1, script: ddl.Script{{SQL: "ALTER A", Transactional: true}},
		},
		at: fingerprint{seq: 3, count: 5},
	}
}

// concurrentChange is widgetsChange as a statement that cannot run in a
// transaction.
func concurrentChange() plannedChange {
	c := widgetsChange()
	c.script = ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY widgets_note"}}
	return c
}

func newLedger(t *testing.T, d render.Dialect, lock Locker) Ledger {
	t.Helper()
	l, err := NewLedger(d, "ledger", lock)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestChangeRunner_InOneTransactionRollsBackOnEveryFailure covers a change
// that runs in one transaction under Postgres's transaction lock: each
// failure after BEGIN rolls the change and its row back and commits nothing,
// a moved ledger rolls back and asks for a new plan, and lock_timeout names
// who held the table.
func TestChangeRunner_InOneTransactionRollsBackOnEveryFailure(t *testing.T) {
	pg := sqlb.PostgresDialect{}
	before := "BEGIN | try-xact-lock | read-ledger | set-timeout"
	runCases(t, newLedger(t, pg, EngineLock(pg, "ledger")), widgetsChange(), []runnerCase{
		{name: "control", applied: true, pinned: before + " | ALTER A | record | COMMIT"},
		{name: "BEGIN fails", edit: func(p, _ *faultDB, _ *plannedChange) { p.beginErr = errBoom }, want: errBoom},
		{name: "the lock's try fails", edit: failQuery("pg_try_advisory_xact_lock", fakeQuery{err: errBoom}), want: errBoom,
			pinned: "BEGIN | ROLLBACK"},
		{name: "reading the ledger fails", edit: failQuery("coalesce(max(", fakeQuery{err: errBoom}), want: errBoom,
			pinned: "BEGIN | try-xact-lock | ROLLBACK"},
		{name: "the ledger moved", edit: failQuery("coalesce(max(", fakeQuery{rows: 1, values: []driver.Value{int64(3), int64(6)}}),
			pinned: "BEGIN | try-xact-lock | read-ledger | ROLLBACK"},
		{name: "setting lock_timeout fails", edit: failExec("set_config", errBoom), want: errBoom,
			pinned: "BEGIN | try-xact-lock | read-ledger | ROLLBACK"},
		{name: "the check refuses", edit: refuse, want: ErrUnknownDataCheck, pinned: before + " | ROLLBACK"},
		{name: "a statement fails", edit: failExec("ALTER", errBoom), want: errBoom, pinned: before + " | ROLLBACK", says: "ALTER A"},
		{name: "the row fails", edit: failExec("INSERT INTO", errBoom), want: errBoom, pinned: before + " | ALTER A | ROLLBACK"},
		{name: "COMMIT fails", edit: func(p, _ *faultDB, _ *plannedChange) { p.commitErr = errBoom }, want: errBoom,
			pinned: before + " | ALTER A | record"},
		{name: "lock_timeout names who held the table", edit: failExec("ALTER", lockTimedOut), want: ErrLockTimeout,
			pinned: before + " | ROLLBACK | read-blockers",
			says:   `"widgets" is held by pid 42 (AccessExclusiveLock, application "widgets-admin", idle in transaction)`},
		{name: "lock_timeout when who held it cannot be read",
			edit: func(p, d *faultDB, c *plannedChange) {
				failExec("ALTER", lockTimedOut)(p, d, c)
				failQuery("pg_locks", fakeQuery{err: errBoom})(p, d, c)
			},
			want: ErrLockTimeout, pinned: before + " | ROLLBACK", says: "could not be read: boom"},
		{name: "lock_timeout on a change naming no table",
			edit: func(p, d *faultDB, c *plannedChange) { failExec("ALTER", lockTimedOut)(p, d, c); c.table = "" },
			want: ErrLockTimeout, pinned: before + " | ROLLBACK", says: "names no table"},
	})

	// A held lock is tried once and given up on, rolled back, when the lock
	// says not to wait.
	held := newLedger(t, pg, PostgresXactLock{Key: 1, Wait: LockNoWait})
	runCases(t, held, widgetsChange(), []runnerCase{
		{name: "the lock is held", edit: failQuery("pg_try_advisory_xact_lock", fakeQuery{rows: 1, values: []driver.Value{false}}),
			want: ErrLocked, pinned: "BEGIN | try-xact-lock | ROLLBACK"},
	})
}

// TestChangeRunner_AloneReleasesEverythingOnEveryFailure covers a Postgres
// change that cannot run in a transaction: it runs on Config.Direct under the
// session lock, its row follows in its own transaction, and every failure
// resets lock_timeout once it was set and releases the session lock once it
// was taken. Without Direct it is refused before anything runs.
func TestChangeRunner_AloneReleasesEverythingOnEveryFailure(t *testing.T) {
	pg := sqlb.PostgresDialect{}
	locked := "try-session-lock | read-ledger | set-timeout"
	after := "reset-timeout | unlock"
	runCases(t, newLedger(t, pg, EngineLock(pg, "ledger")), concurrentChange(), []runnerCase{
		{name: "control", direct: true, applied: true,
			onDial: locked + " | CREATE INDEX CONCURRENTLY widgets_note | BEGIN | record | COMMIT | " + after},
		{name: "no Direct", want: ErrPoolerNeedsDirect},
		{name: "Direct cannot connect", direct: true, edit: func(_, d *faultDB, _ *plannedChange) { d.connectErr = errBoom }, want: errBoom},
		{name: "the session lock's try fails", direct: true, edit: failQuery("pg_try_advisory_lock", fakeQuery{err: errBoom}), want: errBoom},
		{name: "reading the ledger fails", direct: true, edit: failQuery("coalesce(max(", fakeQuery{err: errBoom}), want: errBoom,
			onDial: "try-session-lock | unlock"},
		{name: "the ledger moved", direct: true, edit: failQuery("coalesce(max(", fakeQuery{rows: 1, values: []driver.Value{int64(4), int64(6)}}),
			onDial: "try-session-lock | read-ledger | unlock"},
		{name: "setting lock_timeout fails", direct: true, edit: failExec("set_config", errBoom), want: errBoom,
			onDial: "try-session-lock | read-ledger | unlock"},
		{name: "the check refuses", direct: true, edit: refuse, want: ErrUnknownDataCheck, onDial: locked + " | " + after},
		{name: "the statement fails", direct: true, edit: failExec("CREATE INDEX", errBoom), want: errBoom, onDial: locked + " | " + after},
		{name: "the row's BEGIN fails", direct: true, edit: func(_, d *faultDB, _ *plannedChange) { d.beginErr = errBoom }, want: errBoom,
			onDial: locked + " | CREATE INDEX CONCURRENTLY widgets_note | " + after},
		{name: "the row fails", direct: true, edit: failExec("INSERT INTO", errBoom), want: errBoom,
			onDial: locked + " | CREATE INDEX CONCURRENTLY widgets_note | BEGIN | ROLLBACK | " + after},
		{name: "the row's COMMIT fails", direct: true, edit: func(_, d *faultDB, _ *plannedChange) { d.commitErr = errBoom }, want: errBoom,
			onDial: locked + " | CREATE INDEX CONCURRENTLY widgets_note | BEGIN | record | " + after},
		{name: "RESET fails", direct: true, edit: failExec("RESET", errBoom), want: errBoom,
			onDial: locked + " | CREATE INDEX CONCURRENTLY widgets_note | BEGIN | record | COMMIT | unlock"},
		{name: "the unlock fails", direct: true, edit: failExec("pg_advisory_unlock", errBoom), want: errBoom,
			onDial: locked + " | CREATE INDEX CONCURRENTLY widgets_note | BEGIN | record | COMMIT | reset-timeout"},
		{name: "lock_timeout names who held the table", direct: true, edit: failExec("CREATE INDEX", lockTimedOut), want: ErrLockTimeout,
			onDial: locked + " | read-blockers | " + after, says: "pid 42"},
	})
}

// TestChangeRunner_APlainLockIsHeldForTheRun covers a ledger whose lock is a
// plain Locker, Postgres's session lock: it is taken before the change and
// released after it, whatever happened, and a change that cannot run in a
// transaction runs on the run's own connection under it, since that lock is
// chosen only for a direct connection.
func TestChangeRunner_APlainLockIsHeldForTheRun(t *testing.T) {
	pg := sqlb.PostgresDialect{}
	l := newLedger(t, pg, PostgresAdvisoryLock{Key: 1})
	runCases(t, l, widgetsChange(), []runnerCase{
		{name: "in one transaction", applied: true,
			pinned: "try-session-lock | BEGIN | read-ledger | set-timeout | ALTER A | record | COMMIT | unlock"},
		{name: "the lock fails", edit: failQuery("pg_try_advisory_lock", fakeQuery{err: errBoom}), want: errBoom},
		{name: "a statement fails", edit: failExec("ALTER", errBoom), want: errBoom,
			pinned: "try-session-lock | BEGIN | read-ledger | set-timeout | ROLLBACK | unlock"},
		{name: "the unlock fails after the change", edit: failExec("pg_advisory_unlock", errBoom), want: errBoom,
			pinned: "try-session-lock | BEGIN | read-ledger | set-timeout | ALTER A | record | COMMIT"},
	})
	runCases(t, l, concurrentChange(), []runnerCase{
		{name: "alone, on the run's connection", applied: true,
			pinned: "try-session-lock | read-ledger | set-timeout | CREATE INDEX CONCURRENTLY widgets_note | BEGIN | record | COMMIT | reset-timeout | unlock"},
	})
}

// TestChangeRunner_MySQLRunsEveryChangeAlone covers MySQL, which commits
// each DDL statement implicitly: the change runs under the named lock held
// for the run, as Execute runs a script, and its row follows in a
// transaction of its own, so a failed statement leaves no row. MySQL has no
// lock_timeout step.
func TestChangeRunner_MySQLRunsEveryChangeAlone(t *testing.T) {
	my := sqlb.MySQLDialect{}
	edit := func(more func(p, d *faultDB, c *plannedChange)) func(p, d *faultDB, c *plannedChange) {
		return func(p, d *faultDB, c *plannedChange) {
			p.query["GET_LOCK"] = fakeQuery{rows: 1}
			p.exec["RELEASE_LOCK"] = nil
			if more != nil {
				more(p, d, c)
			}
		}
	}
	runCases(t, newLedger(t, my, EngineLock(my, "ledger")), widgetsChange(), []runnerCase{
		{name: "control", edit: edit(nil), applied: true, pinned: "get-lock | read-ledger | BEGIN | ALTER A | COMMIT | BEGIN | record | COMMIT | release-lock"},
		{name: "a statement fails", edit: edit(failExec("ALTER", errBoom)), want: errBoom, pinned: "get-lock | read-ledger | BEGIN | ROLLBACK | release-lock"},
		{name: "the row fails", edit: edit(failExec("INSERT INTO", errBoom)), want: errBoom,
			pinned: "get-lock | read-ledger | BEGIN | ALTER A | COMMIT | BEGIN | ROLLBACK | release-lock"},
	})
}

// TestChangeRunner_SQLiteBeginsImmediate covers SQLite: the change and its
// row run in one transaction begun IMMEDIATE, ended by statements, and a
// failure rolls both back.
func TestChangeRunner_SQLiteBeginsImmediate(t *testing.T) {
	lite := sqlb.SQLiteDialect{}
	edit := func(more func(p, d *faultDB, c *plannedChange)) func(p, d *faultDB, c *plannedChange) {
		return func(p, d *faultDB, c *plannedChange) {
			p.exec["BEGIN IMMEDIATE"], p.exec["COMMIT"], p.exec["ROLLBACK"] = nil, nil, nil
			if more != nil {
				more(p, d, c)
			}
		}
	}
	runCases(t, newLedger(t, lite, nil), widgetsChange(), []runnerCase{
		{name: "control", edit: edit(nil), applied: true, pinned: "BEGIN IMMEDIATE | read-ledger | ALTER A | record | COMMIT"},
		{name: "a statement fails", edit: edit(failExec("ALTER", errBoom)), want: errBoom, pinned: "BEGIN IMMEDIATE | read-ledger | ROLLBACK"},
		{name: "the row fails", edit: edit(failExec("INSERT INTO", errBoom)), want: errBoom,
			pinned: "BEGIN IMMEDIATE | read-ledger | ALTER A | ROLLBACK"},
	})
}

// TestChangeRunner_StatementsAndSteps covers what a statement or a Go step
// adds to a change: an OnChange statement that runs again updates its one
// row in the change's transaction, and fails rather than commit when that
// row is not there; a step runs in the change's transaction, after its
// script, and its error rolls the change back with no row; on MySQL a change
// that only writes rows runs in one transaction with its row, where a DDL
// change runs alone.
func TestChangeRunner_StatementsAndSteps(t *testing.T) {
	pg := sqlb.PostgresDialect{}
	before := "BEGIN | try-xact-lock | read-ledger | set-timeout"
	rerun := plannedChange{change: change{
		owner: "acme/widgets", kind: RowStatement, path: `statement "totals_view"`, name: "totals_view", generation: 2,
		detail: "run on change, its text changed since it ran", replaces: true,
		script: ddl.Script{{SQL: "CREATE OR REPLACE VIEW V2", Transactional: true}},
	}, at: fingerprint{seq: 3, count: 5}}
	found := func(p, _ *faultDB, _ *plannedChange) {
		p.exec["UPDATE"], p.exec["CREATE OR REPLACE VIEW"] = nil, nil
		p.affected = map[string]int64{"UPDATE": 1}
	}
	runCases(t, newLedger(t, pg, EngineLock(pg, "ledger")), rerun, []runnerCase{
		{name: "an OnChange run again updates its row", edit: found, applied: true,
			pinned: before + " | CREATE OR REPLACE VIEW V2 | rerecord | COMMIT"},
		{name: "its row is not there", edit: func(p, d *faultDB, c *plannedChange) { found(p, d, c); p.affected = nil }, want: errRowNotUpdated,
			pinned: before + " | CREATE OR REPLACE VIEW V2 | rerecord | ROLLBACK", says: "statement/totals_view"},
	})

	seeded := 0
	step := plannedChange{change: change{
		owner: "acme/widgets", kind: RowStep, path: `step "seed"`, name: "seed", version: 2, generation: 2, rows: true,
		detail: "Go step, version 2",
		step: func(ctx context.Context, tx sqlb.DBTX) error {
			seeded++
			_, err := tx.ExecContext(ctx, "SEED widgets")
			return err
		},
	}, at: fingerprint{seq: 3, count: 5}}
	runCases(t, newLedger(t, pg, EngineLock(pg, "ledger")), step, []runnerCase{
		{name: "a step runs in the change's transaction", edit: func(p, _ *faultDB, _ *plannedChange) { p.exec["SEED"] = nil }, applied: true,
			pinned: before + " | SEED widgets | record | COMMIT"},
		{name: "a failing step leaves no row", edit: failExec("SEED", errBoom), want: errBoom, pinned: before + " | ROLLBACK", says: `step "seed"`},
	})
	if seeded != 2 {
		t.Errorf("the step ran %d times, want once per case", seeded)
	}

	my := sqlb.MySQLDialect{}
	locked := func(more func(p, d *faultDB, c *plannedChange)) func(p, d *faultDB, c *plannedChange) {
		return func(p, d *faultDB, c *plannedChange) {
			p.query["GET_LOCK"] = fakeQuery{rows: 1}
			p.exec["RELEASE_LOCK"], p.exec["UPDATE widgets"] = nil, nil
			c.script, c.rows = ddl.Script{{SQL: "UPDATE widgets SET title = 'x' WHERE title IS NULL", Transactional: true}}, true
			if more != nil {
				more(p, d, c)
			}
		}
	}
	runCases(t, newLedger(t, my, EngineLock(my, "ledger")), widgetsChange(), []runnerCase{
		{name: "on MySQL a change of rows runs with its row", edit: locked(nil), applied: true,
			pinned: "get-lock | BEGIN | read-ledger | UPDATE widgets SET title = 'x' WHERE title IS NULL | record | COMMIT | release-lock"},
		{name: "and its row failing rolls the rows back", edit: locked(failExec("INSERT INTO", errBoom)), want: errBoom,
			pinned: "get-lock | BEGIN | read-ledger | UPDATE widgets SET title = 'x' WHERE title IS NULL | ROLLBACK | release-lock"},
	})
}
