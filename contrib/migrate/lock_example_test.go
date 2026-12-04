package migrate_test

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
)

// ExampleEngineLock is the default, which needs no option: on Postgres the
// transaction-level advisory lock, safe behind a connection pooler in
// transaction mode; MySQL and SQLite keep their own lock.
func ExampleEngineLock() {
	pg := sqlb.PostgresDialect{}
	ledger, err := migrate.NewLedger(pg, "", migrate.EngineLock(pg, "widgets_migrations"))
	if err != nil {
		panic(err)
	}
	_ = ledger // ledger.ApplyDB(ctx, db, migrations...)
	fmt.Printf("%T\n", migrate.EngineLock(pg, "widgets_migrations"))
	fmt.Printf("%T\n", migrate.EngineLock(sqlb.MySQLDialect{}, "widgets_migrations"))
	fmt.Printf("%T\n", migrate.EngineLock(sqlb.SQLiteDialect{}, "widgets_migrations"))

	// Output:
	// migrate.PostgresXactLock
	// migrate.MySQLNamedLock
	// migrate.TableLock
}

// ExampleNewLock chooses the lock: the kind, the name, and how long a deploy
// waits for another one before it fails with ErrLocked.
func ExampleNewLock() {
	pg := sqlb.PostgresDialect{}

	// Wait at most two minutes for another deploy, then fail with ErrLocked.
	patient, err := migrate.NewLock(pg, migrate.LockConfig{Name: "widgets_migrations", Wait: 2 * time.Minute})
	if err != nil {
		panic(err)
	}
	// Never wait: a second deploy fails at once while the first migrates.
	impatient, _ := migrate.NewLock(pg, migrate.LockConfig{Name: "widgets_migrations", Wait: migrate.LockNoWait})
	// The session-level lock, held for the whole run: direct connections only.
	session, _ := migrate.NewLock(pg, migrate.LockConfig{Kind: migrate.LockSession, Name: "widgets_migrations"})
	// No lock: one release job migrates, nothing else does.
	none, _ := migrate.NewLock(pg, migrate.LockConfig{Kind: migrate.LockNone})

	ledger, err := migrate.NewLedger(pg, "", patient)
	if err != nil {
		panic(err)
	}
	_ = ledger
	fmt.Printf("%T %v\n", patient, patient.(migrate.PostgresXactLock).Wait)
	fmt.Printf("%T %v\n", impatient, impatient.(migrate.PostgresXactLock).Wait)
	fmt.Printf("%T\n", session)
	_, isTx := none.(migrate.TxLocker)
	fmt.Println("none is a transaction lock:", isTx)

	// Output:
	// migrate.PostgresXactLock 2m0s
	// migrate.PostgresXactLock -1ns
	// migrate.PostgresAdvisoryLock
	// none is a transaction lock: false
}

// leaseLock is an app's own lock, here a stand-in for a lease held in a
// coordination service: Lock takes the lease or fails with ErrLocked.
type leaseLock struct{ name string }

func (leaseLock) Lock(context.Context, *sql.Conn) error {
	// Take the lease named by the name field; when another deploy holds it past the
	// wait, return an error wrapping migrate.ErrLocked.
	return nil
}

func (leaseLock) Unlock(context.Context, *sql.Conn) error { return nil }

// ExampleLockConfig_locker passes a lock of the app's own in place of the
// built-in one. A plain Locker is held for the whole run; one that also has
// TryLockTx and TxWait (a TxLocker) is taken inside each transaction
// instead.
func ExampleLockConfig_locker() {
	pg := sqlb.PostgresDialect{}
	lock, err := migrate.NewLock(pg, migrate.LockConfig{Locker: leaseLock{name: "widgets"}})
	if err != nil {
		panic(err)
	}
	ledger, err := migrate.NewLedger(pg, "", lock)
	if err != nil {
		panic(err)
	}
	_ = ledger
	fmt.Printf("%T\n", lock)

	// Output:
	// migrate_test.leaseLock
}
