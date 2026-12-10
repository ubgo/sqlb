package migrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
)

// stepLock is a plain Locker that writes LOCK and UNLOCK into the fault
// database's log, so a test reads the order of the lock and the transaction
// from one list. lockErr fails Lock.
type stepLock struct {
	db      *faultDB
	lockErr error
}

func (r stepLock) Lock(context.Context, *sql.Conn) error {
	if r.lockErr != nil {
		return r.lockErr
	}
	r.db.record("LOCK")
	return nil
}

func (r stepLock) Unlock(context.Context, *sql.Conn) error {
	r.db.record("UNLOCK")
	return nil
}

// stepTxLock is a TxLocker held by another process for its first busy
// tries, waiting wait.
type stepTxLock struct {
	stepLock
	busy *int
	wait time.Duration
}

func (r stepTxLock) TryLockTx(context.Context, sqlb.DBTX) (bool, error) {
	if *r.busy > 0 {
		*r.busy--
		r.db.record("HELD")
		return false, nil
	}
	r.db.record("TRYLOCK")
	return true, nil
}

func (r stepTxLock) TxWait() time.Duration { return r.wait }

// stepFn is another tool's schema step: one statement, then err.
func stepFn(err error) func(context.Context, sqlb.DBTX) error {
	return func(ctx context.Context, tx sqlb.DBTX) error {
		if _, xerr := tx.ExecContext(ctx, "CREATE TABLE acme_step (id INT)"); xerr != nil {
			return xerr
		}
		return err
	}
}

// TestRunLocked_LockAndTransactionOrder pins every exit of Ledger.RunLocked
// on a database that fails on demand: under a plain Locker the lock is taken
// before BEGIN and released after the transaction ends on every path (fn's
// error, a failed BEGIN, a failed COMMIT, a panic), and under a TxLocker the
// lock is the first statement of the transaction fn runs in, a held lock
// rolls its attempt back before the next, and nothing is left open.
func TestRunLocked_LockAndTransactionOrder(t *testing.T) {
	ctx := context.Background()
	errStep := errors.New("acme step failed")
	errBoom := errors.New("boom")
	ok := map[string]error{"CREATE TABLE acme_step": nil}
	cases := map[string]struct {
		db      *faultDB
		lockErr error
		txLock  bool
		busy    int
		fn      func(context.Context, sqlb.DBTX) error
		wantErr error
		want    string
	}{
		"plain lock, fn commits":     {db: &faultDB{exec: ok}, fn: stepFn(nil), want: "LOCK,BEGIN,CREATE TABLE acme_step (id INT),COMMIT,UNLOCK"},
		"plain lock, fn fails":       {db: &faultDB{exec: ok}, fn: stepFn(errStep), wantErr: errStep, want: "LOCK,BEGIN,CREATE TABLE acme_step (id INT),ROLLBACK,UNLOCK"},
		"plain lock, BEGIN fails":    {db: &faultDB{exec: ok, beginErr: errBoom}, fn: stepFn(nil), wantErr: errBoom, want: "LOCK,UNLOCK"},
		"plain lock, COMMIT fails":   {db: &faultDB{exec: ok, commitErr: errBoom}, fn: stepFn(nil), wantErr: errBoom, want: "LOCK,BEGIN,CREATE TABLE acme_step (id INT),UNLOCK"},
		"plain lock is held":         {db: &faultDB{exec: ok}, lockErr: ErrLocked, fn: stepFn(nil), wantErr: ErrLocked, want: ""},
		"tx lock, fn commits":        {db: &faultDB{exec: ok}, txLock: true, fn: stepFn(nil), want: "BEGIN,TRYLOCK,CREATE TABLE acme_step (id INT),COMMIT"},
		"tx lock, held twice first":  {db: &faultDB{exec: ok}, txLock: true, busy: 2, fn: stepFn(nil), want: "BEGIN,HELD,ROLLBACK,BEGIN,HELD,ROLLBACK,BEGIN,TRYLOCK,CREATE TABLE acme_step (id INT),COMMIT"},
		"tx lock, fn fails":          {db: &faultDB{exec: ok}, txLock: true, fn: stepFn(errStep), wantErr: errStep, want: "BEGIN,TRYLOCK,CREATE TABLE acme_step (id INT),ROLLBACK"},
		"tx lock, BEGIN fails":       {db: &faultDB{exec: ok, beginErr: errBoom}, txLock: true, fn: stepFn(nil), wantErr: errBoom, want: ""},
		"tx lock, statement refused": {db: &faultDB{exec: map[string]error{"CREATE TABLE acme_step": errBoom}}, txLock: true, fn: stepFn(nil), wantErr: errBoom, want: "BEGIN,TRYLOCK,ROLLBACK"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var lock Locker = stepLock{db: tc.db, lockErr: tc.lockErr}
			if tc.txLock {
				busy := tc.busy
				lock = stepTxLock{stepLock: stepLock{db: tc.db}, busy: &busy}
			}
			l, err := NewLedger(sqlb.PostgresDialect{}, "", lock)
			if err != nil {
				t.Fatal(err)
			}
			err = l.RunLocked(ctx, tc.db.open(), tc.fn)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) || errors.Is(err, errUnexpected) {
				t.Fatalf("RunLocked = %v, want %v", err, tc.wantErr)
			}
			if got := strings.Join(tc.db.log, ","); got != tc.want {
				t.Fatalf("ran\n %s\nwant\n %s", got, tc.want)
			}
			if n := tc.db.openTx(); n != 0 {
				t.Fatalf("%d transactions left open", n)
			}
		})
	}
}

// TestRunLocked_PanicRollsBackAndUnlocks pins that a panic in fn leaves no
// transaction open and the lock released, under both kinds of lock, and
// still reaches the caller. Without the rollback the call does not fail but
// hangs, in database/sql's Conn.Close waiting for the open transaction, so a
// break shows as go test's timeout.
func TestRunLocked_PanicRollsBackAndUnlocks(t *testing.T) {
	for _, txLock := range []bool{false, true} {
		f := &faultDB{exec: map[string]error{"CREATE TABLE acme_step": nil}}
		var lock Locker = stepLock{db: f}
		want := "LOCK,BEGIN,CREATE TABLE acme_step (id INT),ROLLBACK,UNLOCK"
		if txLock {
			busy := 0
			lock = stepTxLock{stepLock: stepLock{db: f}, busy: &busy}
			want = "BEGIN,TRYLOCK,CREATE TABLE acme_step (id INT),ROLLBACK"
		}
		l, err := NewLedger(sqlb.PostgresDialect{}, "", lock)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if recover() != "acme" {
					t.Fatal("the panic did not reach the caller")
				}
			}()
			_ = l.RunLocked(context.Background(), f.open(), func(ctx context.Context, tx sqlb.DBTX) error {
				_ = stepFn(nil)(ctx, tx)
				panic("acme")
			})
		}()
		if got := strings.Join(f.log, ","); got != want || f.openTx() != 0 {
			t.Fatalf("tx lock %t: ran %s with %d transactions open; want %s", txLock, got, f.openTx(), want)
		}
	}
}

// TestRunLocked_NoWaitTriesOnce pins LockNoWait on a TxLocker: one attempt,
// rolled back, ErrLocked, and fn never runs.
func TestRunLocked_NoWaitTriesOnce(t *testing.T) {
	f := &faultDB{}
	busy := 5
	l, err := NewLedger(sqlb.PostgresDialect{}, "", stepTxLock{stepLock: stepLock{db: f}, busy: &busy, wait: LockNoWait})
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	err = l.RunLocked(context.Background(), f.open(), func(context.Context, sqlb.DBTX) error { ran = true; return nil })
	if !errors.Is(err, ErrLocked) || ran {
		t.Fatalf("RunLocked = %v, ran %t; want ErrLocked and fn not run", err, ran)
	}
	if got := strings.Join(f.log, ","); got != "BEGIN,HELD,ROLLBACK" || f.openTx() != 0 {
		t.Fatalf("ran %s with %d transactions open", got, f.openTx())
	}
}

// TestRunLocked_Refusals pins that a zero Ledger, a nil db, a nil fn and a
// Config no ledger can be built from are errors, never panics, and touch no
// database.
func TestRunLocked_Refusals(t *testing.T) {
	ctx := context.Background()
	f := &faultDB{}
	db := f.open()
	fn := func(context.Context, sqlb.DBTX) error { t.Fatal("fn ran"); return nil }
	l, err := NewLedger(sqlb.PostgresDialect{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		err  error
		want error
	}{
		"zero Ledger":                 {Ledger{}.RunLocked(ctx, db, fn), ErrNoLedgerDialect},
		"nil db":                      {l.RunLocked(ctx, nil, fn), ErrInvalid},
		"nil fn":                      {l.RunLocked(ctx, db, nil), ErrInvalid},
		"Config: nil db":              {RunLocked(ctx, nil, Config{Dialect: sqlb.PostgresDialect{}}, fn), ErrInvalid},
		"Config: nil fn":              {RunLocked(ctx, db, Config{Dialect: sqlb.PostgresDialect{}}, nil), ErrInvalid},
		"Config: no dialect":          {RunLocked(ctx, db, Config{}, fn), ErrNoLedgerDialect},
		"Config: unknown lock kind":   {RunLocked(ctx, db, Config{Dialect: sqlb.PostgresDialect{}, Ledger: LedgerConfig{Lock: LockConfig{Kind: 9}}}, fn), ErrBadLock},
		"Config: schema on SQLite":    {RunLocked(ctx, db, Config{Dialect: sqlb.SQLiteDialect{}, Ledger: LedgerConfig{Schema: "acme"}}, fn), ErrInvalid},
		"Config: legacy lock refused": {RunLocked(ctx, db, Config{Dialect: sqlb.PostgresDialect{}, Legacy: []LegacyLedger{{Owner: "acme", Lock: LockConfig{Kind: 9}}}}, fn), ErrBadLock},
	}
	for name, tc := range cases {
		if !errors.Is(tc.err, tc.want) {
			t.Errorf("%s: %v, want %v", name, tc.err, tc.want)
		}
	}
	if len(f.log) != 0 {
		t.Fatalf("a refusal touched the database: %v", f.log)
	}
}

// TestRunLocked_ConfigTakesAutosLock pins that the Config form builds the
// ledger Auto builds, so the lock it takes is Auto's: the default name is the
// ledger table's, schema-qualified, and every Legacy lock follows it.
func TestRunLocked_ConfigTakesAutosLock(t *testing.T) {
	cfg := Config{Dialect: sqlb.PostgresDialect{}, Ledger: LedgerConfig{Table: "acme_ledger", Schema: "acme"},
		Legacy: []LegacyLedger{{Owner: "acme", Lock: LockConfig{Name: "acme_old"}}}}
	l, err := cfg.ledger()
	if err != nil {
		t.Fatal(err)
	}
	set, ok := l.lock.(txLockSet)
	if !ok || len(set.lockSet) != 2 || set.lockSet[0] != (PostgresXactLock{Key: AdvisoryKey("acme.acme_ledger")}) || set.lockSet[1] != (PostgresXactLock{Key: AdvisoryKey("acme_old")}) {
		t.Fatalf("Auto's lock for the config is %#v", l.lock)
	}
	// RunLocked through the Config takes exactly that set, in that order.
	f := &faultDB{query: map[string]fakeQuery{"pg_try_advisory_xact_lock": {rows: 1, values: []driver.Value{true}}}, exec: map[string]error{"CREATE TABLE acme_step": nil}}
	if err := RunLocked(context.Background(), f.open(), cfg, stepFn(nil)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.log, ","); got != "BEGIN,SELECT pg_try_advisory_xact_lock($1),SELECT pg_try_advisory_xact_lock($1),CREATE TABLE acme_step (id INT),COMMIT" {
		t.Fatalf("ran %s", got)
	}
}
