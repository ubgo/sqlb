package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ubgo/sqlb"
)

// An application whose schema is changed by more than contrib/migrate, a
// schema step of another tool that writes its own CREATE and ALTER, has to
// keep that step from running while a replica's Auto or Ledger.Apply run is
// changing the same database, and keep two replicas' steps apart. The lock
// that does it already exists, the migration lock, and so does the waiting
// policy; RunLocked hands both to code that is not a migration, so the
// application does not write a retry loop of its own around a lock whose key
// and waiting rules it would have to copy.

// errNoFunc is a RunLocked given no function to run.
var errNoFunc error = invalid("migrate: RunLocked needs a function to run under the lock")

// RunLocked runs fn in one transaction while the migration lock of cfg's
// ledger is held: the lock Auto takes for cfg (Config.Ledger.Lock, its
// default name the ledger table's, qualified by the connection's schema on
// Postgres and by its database on MySQL, with every Config.Legacy entry's lock after it), waiting as that
// lock's LockConfig.Wait says. A run of Auto or of AdoptLedger with the same
// Config, or a Ledger.Apply under the same lock, waits while fn runs, and fn
// waits while one of them holds the lock, so another tool's schema step
// started by every replica of a deploy runs one at a time and never in the
// middle of a migration. It is Ledger.RunLocked on the Ledger Auto builds for
// cfg; only cfg.Dialect, cfg.Ledger, cfg.Legacy and cfg.Clock are read, and
// the ledger table is neither created nor read.
//
// A nil db or a nil fn fails with an error that is ErrInvalid, as Auto's nil
// db does, and a Config the ledger cannot be built from with the error Auto
// would return for it; none of them touches the database.
func RunLocked(ctx context.Context, db *sql.DB, cfg Config, fn func(ctx context.Context, tx sqlb.DBTX) error) error {
	if db == nil {
		return errNoDatabase
	}
	if fn == nil {
		return errNoFunc
	}
	l, err := cfg.ledger()
	if err != nil {
		return err
	}
	return l.RunLocked(ctx, db, fn)
}

// RunLocked runs fn in one transaction on a connection pinned from db while
// l's lock is held, the lock Apply serializes on, and commits when fn returns
// nil; an error from fn, a failed commit or a panic rolls the transaction
// back, and fn's error is returned (joined with the rollback's when that
// failed too). The lock is taken the way Apply
// takes it:
//
//   - A TxLocker (PostgresXactLock, the default on Postgres) is taken as the
//     first statement of the transaction fn runs in, and ends with it, so it
//     works behind a connection pooler in transaction mode. While another
//     process holds it, each attempt is a transaction of its own that is
//     rolled back at once, and the wait between attempts holds no
//     transaction, so the waiting replica holds no snapshot a concurrent
//     index build under the lock would wait for.
//   - A plain Locker (LockSession, MySQL's named lock, SQLite's TableLock, a
//     Locker of the application's) is locked on the pinned connection before
//     the transaction begins and unlocked after it ends, whatever fn
//     returned. A session lock is for a direct connection only, as for Apply.
//
// The wait is the lock's own, as LockConfig.Wait documents: zero waits until
// ctx ends (MySQL: until ctx's deadline or DefaultLockWait), a positive
// duration gives up after it, and LockNoWait tries once. A lock not taken in
// time is an error wrapping ErrLocked, and fn has not run.
//
// tx is the transaction's ExecContext and QueryContext, as TxLocker.TryLockTx
// is given. On SQLite it begins IMMEDIATE, as every transaction of the
// ledger does, so a step that reads the catalogue before it writes waits for
// another writer instead of failing with SQLITE_BUSY. On MySQL, which commits
// every DDL statement implicitly, the transaction does not make fn's DDL
// atomic; the lock still serializes it.
//
// A Ledger not made by NewLedger fails with ErrNoLedgerDialect, and a nil db
// or a nil fn with an error that is ErrInvalid, before anything touches the
// database.
func (l Ledger) RunLocked(ctx context.Context, db *sql.DB, fn func(ctx context.Context, tx sqlb.DBTX) error) (err error) {
	if l.dialect == nil || l.lock == nil {
		return fmt.Errorf("%w: a zero Ledger; use NewLedger", ErrNoLedgerDialect)
	}
	if db == nil {
		return errNoDatabase
	}
	if fn == nil {
		return errNoFunc
	}
	pin := l.runConn
	if !l.lockInSchema {
		// The ledger is not read, and its lock is named already.
		pin = func(ctx context.Context, db *sql.DB) (Ledger, *sql.Conn, error) {
			conn, err := l.pinConn(ctx, db)
			return l, conn, err
		}
	}
	l, conn, err := pin(ctx, db)
	if err != nil {
		return fmt.Errorf("migrate: a connection for RunLocked: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var tx txn
	if tl, ok := l.lock.(TxLocker); ok {
		if tx, err = l.lockedTx(ctx, conn, tl); err != nil {
			return err
		}
	} else {
		if err := l.lock.Lock(ctx, conn); err != nil {
			return err
		}
		defer func() {
			// After the transaction ended, on a context that cannot end: one
			// that ended may be why an error is returned, and the lock must
			// still be released.
			if uerr := l.lock.Unlock(context.WithoutCancel(ctx), conn); uerr != nil {
				err = errors.Join(err, uerr)
			}
		}()
		if tx, err = l.beginner()(ctx, conn); err != nil {
			return err
		}
	}
	return runInTx(ctx, tx, fn)
}

// runInTx runs fn in tx and commits, rolling back when fn fails or panics,
// so the transaction never outlives the call: on SQLite it is the pinned
// connection's own, and a connection given back to its pool inside a
// transaction would keep SQLite's write lock.
func runInTx(ctx context.Context, tx txn, fn func(ctx context.Context, tx sqlb.DBTX) error) (err error) {
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()
	if err := fn(ctx, tx); err != nil {
		done = true
		if rerr := tx.Rollback(); rerr != nil {
			return errors.Join(err, rerr)
		}
		return err
	}
	done = true
	return tx.Commit()
}
