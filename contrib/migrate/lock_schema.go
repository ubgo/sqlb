package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Postgres's advisory keys belong to the database, and a ledger with no
// LedgerConfig.Schema to the connection's schema: an application that gives
// each tenant a schema of its own, and reaches it by search_path, has a
// ledger in each. Locked by the table's name alone, every tenant's run waits
// for every other's. The default lock is therefore named by the schema too,
// "<schema>.<table>", the name a ledger with LedgerConfig.Schema always had,
// so naming the schema and reaching it by search_path is one lock.
//
// The schema is current_schema(), read once when the run pins its
// connection, and every statement of the run names the ledger by it
// (Ledger.relation), so the lock and the ledger are of one schema whatever
// else is on the search_path. Reading it once keeps the lock's release on the
// key that was taken, and the rows in the ledger that was read, when a
// migration changes the search_path.
//
// Releases up to v0.1.40 take the bare table name, exclusively. A run takes
// it as well, shared: runs of this release share it, so tenants do not wait
// for each other, and a run of an older release excludes them all and waits
// for them all, as it did. A deploy that has both releases migrating one
// database is as safe as one that has only the older.

// pgSchemaKeys are the two advisory keys of the default lock of a ledger
// found by search_path.
type pgSchemaKeys struct {
	// own is the key of "<schema>.<table>", taken exclusively.
	own int64
	// table is the key of the table's name alone, taken shared.
	table int64
	// wait is the lock's Wait.
	wait time.Duration
}

// pgSchemaLock is the two keys as session locks: LockSession's default.
type pgSchemaLock struct{ pgSchemaKeys }

// pgSchemaXactLock is the two keys as transaction locks, with the session
// form around what runs outside a transaction: LockTransaction's default.
type pgSchemaXactLock struct{ pgSchemaKeys }

// TryLockTx tries both keys once in tx; what it took of a lock it reports not
// taken ends with the transaction, which the ledger rolls back.
func (p pgSchemaXactLock) TryLockTx(ctx context.Context, tx sqlb.DBTX) (bool, error) {
	got, err := tryOnce(ctx, tx, "pg_try_advisory_xact_lock", p.own)
	if err != nil || !got {
		return false, err
	}
	return tryOnce(ctx, tx, "pg_try_advisory_xact_lock_shared", p.table)
}

// TxWait is the lock's Wait.
func (p pgSchemaXactLock) TxWait() time.Duration { return p.wait }

// Lock takes both keys on conn as session locks. An attempt that takes the
// first and not the second gives the first back, so nothing is held between
// attempts.
func (p pgSchemaKeys) Lock(ctx context.Context, conn *sql.Conn) error {
	return retryLock(ctx, p.wait, fmt.Sprintf("advisory lock %d", p.own), func() (bool, error) {
		got, err := tryOnce(ctx, conn, "pg_try_advisory_lock", p.own)
		if err != nil || !got {
			return false, err
		}
		if got, err = tryOnce(ctx, conn, "pg_try_advisory_lock_shared", p.table); err == nil && got {
			return true, nil
		}
		return false, errors.Join(err, PostgresAdvisoryLock{Key: p.own}.Unlock(context.WithoutCancel(ctx), conn))
	})
}

// Unlock releases what Lock took, the second key first, both even when one
// release fails.
func (p pgSchemaKeys) Unlock(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock_shared($1)", p.table)
	return errors.Join(err, PostgresAdvisoryLock{Key: p.own}.Unlock(ctx, conn))
}

// lockFollowsSchema reports whether the ledger's lock, given to the ledger
// as the bare table name, is to be named by the connection's schema: on
// Postgres, for a built-in lock with neither a Name nor a LedgerConfig.Schema.
// It is not when a legacy ledger is locked by that same bare name: the older
// ledger's own runs take it exclusively and expect to exclude each other by
// it, so the run then takes the bare name exclusively too, and alone.
func (cfg Config) lockFollowsSchema(lock Locker) bool {
	if render.DialectName(cfg.Dialect) != render.DialectPostgres || cfg.Ledger.Schema != "" || cfg.Ledger.Lock.Name != "" || cfg.Ledger.Lock.Locker != nil || cfg.Ledger.Lock.Kind == LockNone {
		return false
	}
	return !slices.ContainsFunc(cfg.Legacy, func(f LegacyLedger) bool {
		l, err := NewLock(cfg.Dialect, f.Lock)
		return err == nil && lockIdentity(l) == lockIdentity(lock)
	})
}

// runConn pins one connection of db for a run and returns the ledger with
// its table and its lock named for that connection.
func (l Ledger) runConn(ctx context.Context, db *sql.DB) (Ledger, *sql.Conn, error) {
	conn, err := l.pinConn(ctx, db)
	if err != nil {
		return l, conn, err
	}
	at, err := l.at(ctx, conn)
	if err != nil {
		return l, nil, errors.Join(err, conn.Close())
	}
	return at, conn, nil
}

// at is the ledger as conn reaches it: on Postgres, one whose table names no
// schema is the connection's schema's, and so is its lock when lockInSchema
// says so. Every other ledger is returned as it is, with nothing read.
func (l Ledger) at(ctx context.Context, conn *sql.Conn) (Ledger, error) {
	if render.DialectName(l.dialect) != render.DialectPostgres || l.table.Schema != "" {
		return l, nil
	}
	var name sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT current_schema()").Scan(&name); err != nil {
		return l, fmt.Errorf("migrate: the connection's schema, which the ledger %s is in: %w", l.label(), err)
	}
	// With no schema on the search_path there is no ledger to create or
	// read; the run fails there, under the bare name.
	if name.Valid {
		l.home = name.String
		if l.lockInSchema {
			l.lock = inSchema(l.lock, AdvisoryKey(ddl.RefTableName(name.String, l.table.Name)))
		}
	}
	return l, nil
}

// inSchema is lock, built for the bare table name, with own as its key and
// the bare name's shared; of a set with legacy locks, the first member is the
// ledger's.
func inSchema(lock Locker, own int64) Locker {
	switch x := lock.(type) {
	case PostgresXactLock:
		return pgSchemaXactLock{pgSchemaKeys{own: own, table: x.Key, wait: x.Wait}}
	case PostgresAdvisoryLock:
		return pgSchemaLock{pgSchemaKeys{own: own, table: x.Key, wait: x.Wait}}
	case lockSet:
		return append(lockSet{inSchema(x[0], own)}, x[1:]...)
	case txLockSet:
		return txLockSet{append(lockSet{inSchema(x.lockSet[0], own)}, x.lockSet[1:]...)}
	default:
		return lock
	}
}

// extensionLockName names the lock around one CREATE EXTENSION or DROP
// EXTENSION. An extension is one per database, while the migration lock is a
// ledger's: two tenants' runs, each under its own, would create one extension
// at once, and Postgres fails the second on pg_extension's unique index,
// IF NOT EXISTS or not. The lock is held for that one change's transaction,
// beside the ledger's lock.
const extensionLockName = "sqlb_migrations extensions"

// databaseWide reports whether c changes what a Postgres database has one of,
// an extension, and so runs under extensionLockName as well.
func (c change) databaseWide() bool {
	return c.kind == RowExtension || c.changeKind == ChangeDropExtension
}

// txLocker is the lock c's transaction takes: the ledger's when it is a
// TxLocker, with the extensions' after it for a change to one, and nil when
// it takes none. A ledger with LockNone takes no lock here either: its runs
// are serialized by the application.
func (r runner) txLocker(c change) TxLocker {
	tl, _ := r.ledger.lock.(TxLocker)
	if !c.databaseWide() || r.ledger.lock == (noLock{}) {
		return tl
	}
	ext := PostgresXactLock{Key: AdvisoryKey(extensionLockName), Wait: r.lockWait}
	if tl == nil {
		return ext
	}
	return txLockSet{lockSet{tl, ext}}
}
