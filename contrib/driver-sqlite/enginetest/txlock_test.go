package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	driversqlite "github.com/ubgo/sqlb/contrib/driver-sqlite"
)

// The begin mode, measured on a file with concurrent writers.
//
// The shape is the one a person writes: in one transaction, count what is
// sold, and sell one more if any is left. Under SQLite's own BEGIN the count
// takes a read snapshot, and when another connection commits before this one
// writes, SQLite refuses the upgrade with SQLITE_BUSY at once, without
// consulting busy_timeout. Under BEGIN IMMEDIATE the write lock is taken at
// BEGIN, where the timeout applies, so the writers queue.

// seats is how many seats the race sells, and buyers how many race for them.
const (
	seats  = 10
	buyers = 100
	hold   = 5 * time.Millisecond
)

// raceResult counts what each buyer's transaction ended as.
type raceResult struct {
	sold, soldOut, busy int
	other               []error
}

// errSoldOut is a buyer's transaction finding every seat sold.
var errSoldOut = errors.New("sold out")

// isBusy reports whether err is SQLite's SQLITE_BUSY or one of its extended
// codes (SQLITE_BUSY_SNAPSHOT is 517), recognised as contrib/migrate does: a
// Code() int method, as modernc.org/sqlite's error has, or the message.
func isBusy(err error) bool {
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		return coded.Code()&0xff == 5
	}
	return strings.Contains(err.Error(), "database is locked")
}

// buy runs one buyer's transaction: count, then insert when a seat is left.
func buy(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sold`).Scan(&n); err != nil {
		return err
	}
	if n >= seats {
		return errSoldOut
	}
	// The work a buyer does between reading and writing, a payment check
	// say. It widens the window in which another buyer commits, so the
	// control fails busy on every run rather than on some; under IMMEDIATE
	// it only lengthens the queue, a hundred holds well inside the timeout.
	time.Sleep(hold)
	if _, err := tx.ExecContext(ctx, `INSERT INTO sold DEFAULT VALUES`); err != nil {
		return err
	}
	return tx.Commit()
}

// race opens a fresh file with opts, converts it to WAL and creates the table
// on one connection first (a file's first switch to WAL is itself refused as
// busy while another connection is in it, a separate case the README notes),
// then runs every buyer at once.
func race(t *testing.T, opts ...driversqlite.Option) raceResult {
	t.Helper()
	ctx := context.Background()
	db, err := driversqlite.Open(filepath.Join(t.TempDir(), "race.db"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE sold (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	errs := make([]error, buyers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = buy(ctx, db)
		}()
	}
	close(start)
	wg.Wait()
	var r raceResult
	for _, err := range errs {
		switch {
		case err == nil:
			r.sold++
		case errors.Is(err, errSoldOut):
			r.soldOut++
		case isBusy(err):
			r.busy++
		default:
			r.other = append(r.other, err)
		}
	}
	var stored int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sold`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != r.sold {
		t.Fatalf("%d rows stored, %d transactions committed", stored, r.sold)
	}
	return r
}

// TestTxLock_ConcurrentWritersQueue races a hundred buyers for ten seats on a
// file opened with the defaults: ten sell, ninety find it sold out, none fails
// busy.
func TestTxLock_ConcurrentWritersQueue(t *testing.T) {
	r := race(t)
	if r.sold != seats || r.soldOut != buyers-seats || r.busy != 0 || len(r.other) != 0 {
		t.Fatalf("sold %d, sold out %d, busy %d, other %v; want %d, %d, 0, none", r.sold, r.soldOut, r.busy, r.other, seats, buyers-seats)
	}
}

// TestTxLock_DeferredFailsBusy is the control: the same race under SQLite's
// own BEGIN fails busy, which is what shows the test above can see the
// failure it guards against. It never oversells either way.
func TestTxLock_DeferredFailsBusy(t *testing.T) {
	r := race(t, driversqlite.WithTxLock(driversqlite.TxLockDeferred))
	t.Logf("deferred: sold %d, sold out %d, busy %d", r.sold, r.soldOut, r.busy)
	if len(r.other) != 0 {
		t.Fatalf("unexpected errors: %v", r.other)
	}
	if r.sold > seats {
		t.Fatalf("sold %d of %d seats", r.sold, seats)
	}
	if r.busy == 0 {
		t.Fatal("no buyer failed busy under BEGIN DEFERRED; the race no longer measures the begin mode")
	}
}

// TestTxLock_ReadOnlyStaysDeferred holds a writing transaction open and
// reads in a read-only one beside it: modernc.org/sqlite begins a read-only
// transaction plainly, so it takes no write lock and does not wait.
func TestTxLock_ReadOnlyStaysDeferred(t *testing.T) {
	ctx := context.Background()
	db, err := driversqlite.Open(filepath.Join(t.TempDir(), "ro.db"), driversqlite.WithPragma("busy_timeout", "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, `CREATE TABLE sold (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	w, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Rollback() }()
	r, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("a read-only transaction beside an open writer: %v", err)
	}
	defer func() { _ = r.Rollback() }()
	var n int
	if err := r.QueryRowContext(ctx, `SELECT count(*) FROM sold`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	// A second writer, with no busy timeout, is refused at BEGIN: the first
	// holds the write lock from its BEGIN, before it ran any statement.
	if _, err := db.BeginTx(ctx, nil); err == nil || !isBusy(err) {
		t.Fatalf("a second writing transaction began beside an open one: %v", err)
	}
}

// TestTxLock_DSNKeepsItsOwn leaves a _txlock the caller's dsn names alone.
func TestTxLock_DSNKeepsItsOwn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "own.db")
	db, err := driversqlite.Open(path+"?_txlock=deferred", driversqlite.WithPragma("busy_timeout", "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	w, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Rollback() }()
	w2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("deferred from the dsn, a second BEGIN takes no lock: %v", err)
	}
	_ = w2.Rollback()
}
