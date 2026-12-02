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
)

// countingLock is an app's own lock, held for the whole run: it records each
// call so the test can see the ledger used it and nothing else.
type countingLock struct {
	mu    sync.Mutex
	calls []string
}

func (c *countingLock) Lock(context.Context, *sql.Conn) error   { c.add("lock"); return nil }
func (c *countingLock) Unlock(context.Context, *sql.Conn) error { c.add("unlock"); return nil }
func (c *countingLock) add(s string)                            { c.mu.Lock(); c.calls = append(c.calls, s); c.mu.Unlock() }
func (c *countingLock) seen() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.calls, ",")
}

// countingTxLock is an app's own lock taken inside each transaction.
type countingTxLock struct{ countingLock }

func (c *countingTxLock) LockTx(ctx context.Context, tx sqlb.DBTX) error {
	// The lock statement runs inside the ledger's transaction: prove it
	// is given something that runs statements.
	if _, err := tx.ExecContext(ctx, "SELECT 1"); err != nil {
		return err
	}
	c.add("locktx")
	return nil
}

// busyLock is an app's lock another process holds.
type busyLock struct{}

func (busyLock) Lock(context.Context, *sql.Conn) error {
	return errors.Join(migrate.ErrLocked, errors.New("acme lease held by another deploy"))
}
func (busyLock) Unlock(context.Context, *sql.Conn) error { return nil }

// TestLedger_CustomLockers pins LockConfig.Locker on SQLite, which always
// runs: a plain Locker is locked once and unlocked once around the run, a
// TxLocker is taken at the start of every transaction (one to create and read
// the ledger, one per migration) and never locked as a session, and a busy
// custom lock fails the run with ErrLocked before anything is applied.
func TestLedger_CustomLockers(t *testing.T) {
	ctx := context.Background()
	d := sqlb.SQLiteDialect{}

	plain := &countingLock{}
	lock, err := migrate.NewLock(d, migrate.LockConfig{Locker: plain})
	if err != nil {
		t.Fatal(err)
	}
	l, _ := migrate.NewLedger(d, "cl_ledger", lock)
	if got, err := l.ApplyDB(ctx, sqliteFile(t), migrations("cl")...); err != nil || len(got) != 2 {
		t.Fatalf("a custom Locker: %v, %v", got, err)
	}
	if plain.seen() != "lock,unlock" {
		t.Fatalf("a plain Locker saw %q, want lock,unlock", plain.seen())
	}

	tx := &countingTxLock{}
	l, _ = migrate.NewLedger(d, "ct_ledger", tx)
	db := sqliteFile(t)
	if got, err := l.ApplyDB(ctx, db, migrations("ct")...); err != nil || len(got) != 2 {
		t.Fatalf("a custom TxLocker: %v, %v", got, err)
	}
	if tx.seen() != "locktx,locktx,locktx" {
		t.Fatalf("a TxLocker saw %q, want one locktx for the ledger and one per migration", tx.seen())
	}
	if got, err := l.ApplyDB(ctx, db, migrations("ct")...); err != nil || len(got) != 0 {
		t.Fatalf("a second run: %v, %v", got, err)
	}

	l, _ = migrate.NewLedger(d, "cb_ledger", busyLock{})
	db = sqliteFile(t)
	if _, err := l.ApplyDB(ctx, db, migrations("cb")...); !errors.Is(err, migrate.ErrLocked) {
		t.Fatalf("a busy custom lock: %v, want ErrLocked", err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name LIKE 'cb%'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused run created %d tables (%v)", n, err)
	}
}

// TestTableLock_Wait pins TableLock's Wait: with another holder's fresh row a
// positive wait gives up after it and LockNoWait at once, both ErrLocked.
func TestTableLock_Wait(t *testing.T) {
	ctx := context.Background()
	db := sqliteFile(t)
	a, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	b, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	held := migrate.TableLock{Dialect: sqlb.SQLiteDialect{}, Table: "tw", StaleAfter: time.Hour, Holder: "a"}
	if err := held.Lock(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, wait := range []time.Duration{300 * time.Millisecond, migrate.LockNoWait} {
		second := migrate.TableLock{Dialect: sqlb.SQLiteDialect{}, Table: "tw", StaleAfter: time.Hour, Holder: "b", Wait: wait}
		start := time.Now()
		if err := second.Lock(ctx, b); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("wait %s on a held row: %v, want ErrLocked", wait, err)
		}
		if took := time.Since(start); took < max(wait, 0) || took > 5*time.Second {
			t.Fatalf("wait %s gave up after %s", wait, took)
		}
	}
}

// TestMySQLNamedLock_Wait pins MySQLNamedLock's Wait on a real MySQL: held by
// another session, a one-second wait gives up after about a second and
// LockNoWait at once, both ErrLocked, and the ledger's run reports it.
func TestMySQLNamedLock_Wait(t *testing.T) {
	ctx := context.Background()
	db := openEnv(t, "mysql", "SQLB_MYSQL_DSN")
	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	held := migrate.MySQLNamedLock{Name: "mw_lock"}
	if err := held.Lock(ctx, holder); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock(ctx, holder) }()
	for _, wait := range []time.Duration{time.Second, migrate.LockNoWait} {
		lock, err := migrate.NewLock(sqlb.MySQLDialect{}, migrate.LockConfig{Name: "mw_lock", Wait: wait})
		if err != nil {
			t.Fatal(err)
		}
		l, _ := migrate.NewLedger(sqlb.MySQLDialect{}, "mw_ledger", lock)
		start := time.Now()
		if _, err := l.ApplyDB(ctx, db, migrations("mw")...); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("wait %s on a held named lock: %v, want ErrLocked", wait, err)
		}
		if took := time.Since(start); took < max(wait, 0) || took > 5*time.Second {
			t.Fatalf("wait %s gave up after %s", wait, took)
		}
	}
	_, _ = db.Exec("DROP TABLE IF EXISTS mw_ledger")
}
