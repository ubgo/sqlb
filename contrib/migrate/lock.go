package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/render"
)

// The ledger's lock keeps two processes from migrating one database at once:
// two containers of a rolling deploy starting together, or a deploy and a
// person running the migration command. Which lock, under which name and how
// long it waits is the caller's choice, given to NewLock as a LockConfig; the
// zero LockConfig with a name is EngineLock, the default of each engine.
//
// ubgo/auth has the same shape (auth.LockConfig, auth.LockKind, auth.Locker,
// auth.TxLocker, auth.LockNoWait, auth.ErrLocked), so one lock design serves
// an app that uses both.

// LockKind is how a ledger's runs are serialized across processes. The zero
// value is LockTransaction, the default.
type LockKind uint8

// The kinds of lock. A kind an engine has no lock for maps to the engine's
// own: MySQL's named lock and SQLite's TableLock serve both LockTransaction
// and LockSession, exactly as before this option existed.
const (
	// LockTransaction takes the lock inside each transaction the ledger
	// opens and lets it end with that transaction: pg_advisory_xact_lock on
	// Postgres (PostgresXactLock). It cannot outlive its transaction or be
	// released on another server connection, so it works on a direct
	// connection and behind a connection pooler in transaction mode
	// (PgBouncer's pool_mode = transaction) alike.
	LockTransaction LockKind = iota
	// LockSession holds a session-level lock on the run's pinned connection
	// from before the ledger is read until after the last migration:
	// pg_advisory_lock on Postgres (PostgresAdvisoryLock), the lock this
	// module used up to v0.1.4. Only for a direct connection or a session
	// pool: behind a transaction pooler the lock and its unlock can land on
	// two server connections and the lock stays held.
	LockSession
	// LockNone takes no lock, for a caller that serializes its own way, for
	// example an app that runs one process only or migrates from a single
	// release job.
	LockNone
)

// String names the kind as the documentation does.
func (k LockKind) String() string {
	switch k {
	case LockTransaction:
		return "transaction"
	case LockSession:
		return "session"
	case LockNone:
		return "none"
	default:
		return fmt.Sprintf("LockKind(%d)", uint8(k))
	}
}

// LockNoWait as a LockConfig's Wait, or a built-in lock's, tries the lock
// once and fails with ErrLocked when another process holds it.
const LockNoWait time.Duration = -1

// LockConfig chooses the ledger's lock. Its zero value with a Name is the
// default, EngineLock(d, Name).
type LockConfig struct {
	// Kind is the lock of the engine to use; zero is LockTransaction.
	Kind LockKind
	// Locker, when set, is used instead of a built-in lock, and Kind, Name
	// and Wait are not read: an app's own lock, such as a lock row in
	// another database or a lease service. Implement TxLocker as well for a
	// lock that is taken inside each transaction.
	Locker Locker
	// Name names the lock: two ledgers with the same name serialize, and
	// ones with different names do not. On Postgres it becomes the advisory
	// key through AdvisoryKey, on MySQL it is GET_LOCK's name, and on SQLite
	// TableLock's table is Name + "_lock". Required unless Kind is LockNone
	// or Locker is set.
	Name string
	// Wait is how long a run waits for another process's lock: zero keeps
	// each engine's default (Postgres waits until ctx ends; MySQL until
	// ctx's deadline or DefaultLockWait; SQLite until ctx ends or the lock
	// row goes stale), a positive duration gives up after it, and
	// LockNoWait tries once. A lock not taken in time fails the run with an
	// error wrapping ErrLocked, before anything is applied.
	Wait time.Duration
}

// ErrBadLock is a LockConfig NewLock cannot build: no Name for a built-in
// lock, or a Kind that is not one of the three.
var ErrBadLock = errors.New("migrate: a lock needs a name and one of the three lock kinds")

// NewLock builds the lock c describes for dialect d, for NewLedger. c.Locker
// is returned as it is; LockNone is a lock that does nothing; otherwise the
// built-in lock of d's engine for c.Kind, named c.Name, waiting c.Wait:
//
//	kind             Postgres              MySQL           SQLite
//	LockTransaction  PostgresXactLock      MySQLNamedLock  TableLock
//	LockSession      PostgresAdvisoryLock  MySQLNamedLock  TableLock
//
// MySQL and SQLite have no transaction-level lock, so their lock is the same
// for both kinds and behaves as it always did.
func NewLock(d render.Dialect, c LockConfig) (Locker, error) {
	if c.Locker != nil {
		return c.Locker, nil
	}
	switch c.Kind {
	case LockNone:
		return noLock{}, nil
	case LockTransaction, LockSession:
	default:
		return nil, fmt.Errorf("%w: kind %s", ErrBadLock, c.Kind)
	}
	if c.Name == "" {
		return nil, fmt.Errorf("%w: no name", ErrBadLock)
	}
	return engineLock(d, c.Kind, c.Name, c.Wait), nil
}

// engineLock is the built-in lock of d's engine for kind, which is
// LockTransaction or LockSession.
func engineLock(d render.Dialect, kind LockKind, name string, wait time.Duration) Locker {
	switch render.DialectName(d) {
	case render.DialectPostgres:
		if kind == LockSession {
			return PostgresAdvisoryLock{Key: AdvisoryKey(name), Wait: wait}
		}
		return PostgresXactLock{Key: AdvisoryKey(name), Wait: wait}
	case render.DialectMySQL:
		return MySQLNamedLock{Name: name, Wait: wait}
	default:
		return TableLock{Dialect: d, Table: name + "_lock", StaleAfter: DefaultStaleAfter, Wait: wait}
	}
}

// AdvisoryKey turns a lock name into Postgres's bigint advisory key, the
// first eight bytes of its SHA-256 read big-endian, so the same name is the
// same lock in every process with no configuration. ubgo/auth derives its
// keys the same way, so a custom lock can share a key with either library.
func AdvisoryKey(name string) int64 {
	sum := sha256.Sum256([]byte(name))
	var k int64
	for _, b := range sum[:8] {
		k = k<<8 | int64(b)
	}
	return k
}

// TxLocker is a Locker whose lock is taken inside a transaction and ends with
// it. The ledger calls LockTx first in every transaction it opens, then reads
// the ledger in that transaction, so whatever the transaction does is
// serialized and nothing has to be unlocked: commit, rollback, a cancelled
// context or a dropped connection all end the lock with the transaction.
// Lock and Unlock are still called, on the pinned connection, around a
// migration whose script has a statement that must run outside a transaction.
type TxLocker interface {
	Locker
	// LockTx takes the lock inside tx, waiting as the lock's settings say,
	// and fails with an error wrapping ErrLocked when it is not taken in
	// time. sqlb.DBTX is the transaction's ExecContext and QueryContext.
	LockTx(ctx context.Context, tx sqlb.DBTX) error
}

// PostgresXactLock is Postgres's transaction-level advisory lock,
// pg_advisory_xact_lock, and the default lock on Postgres (EngineLock,
// LockTransaction). Taken inside a transaction, it is released by the
// server when that transaction commits or rolls back, or when its connection
// ends, never by a statement of the client's. That is what makes it safe
// behind a connection pooler in transaction mode: the pooler gives one
// transaction one server connection, so the lock is taken and ended on the
// same one and cannot be left held by a pooled connection nobody owns.
//
// Lock and Unlock are pg_advisory_lock and pg_advisory_unlock, the session
// lock under the same key, which the ledger uses only around a migration
// with a statement that cannot run in a transaction (CREATE INDEX
// CONCURRENTLY); the two kinds share one key space, so either excludes the
// other.
type PostgresXactLock struct {
	Key int64
	// Wait is how long to wait for another holder: zero waits until ctx
	// ends, a positive duration gives up after it with ErrLocked, and
	// LockNoWait tries once (pg_try_advisory_xact_lock).
	Wait time.Duration
}

// LockTx takes pg_advisory_xact_lock in tx.
func (p PostgresXactLock) LockTx(ctx context.Context, tx sqlb.DBTX) error {
	return pgLock(ctx, tx, pgXactLock, p.Key, p.Wait)
}

// Lock takes the session lock under the same key on conn.
func (p PostgresXactLock) Lock(ctx context.Context, conn *sql.Conn) error {
	return pgLock(ctx, conn, pgSessionLock, p.Key, p.Wait)
}

// Unlock releases the session lock Lock took.
func (p PostgresXactLock) Unlock(ctx context.Context, conn *sql.Conn) error {
	return PostgresAdvisoryLock{Key: p.Key}.Unlock(ctx, conn)
}

// pgLockFuncs are the blocking and the trying form of one advisory lock.
type pgLockFuncs struct{ block, try string }

var (
	pgXactLock    = pgLockFuncs{block: "pg_advisory_xact_lock", try: "pg_try_advisory_xact_lock"}
	pgSessionLock = pgLockFuncs{block: "pg_advisory_lock", try: "pg_try_advisory_lock"}
)

// pgLock takes the advisory lock key with f on q. A zero wait blocks in the
// server until the lock is free or ctx ends; otherwise it tries, and tries
// again every lockPoll, until wait has passed (once for LockNoWait). Trying
// rather than blocking under a statement deadline keeps the transaction
// usable when the wait runs out, sends no cancel request through a pooler,
// and leaves the server's lock_timeout to the migration's own statements.
func pgLock(ctx context.Context, q sqlb.DBTX, f pgLockFuncs, key int64, wait time.Duration) error {
	if wait == 0 {
		_, err := q.ExecContext(ctx, "SELECT "+f.block+"($1)", key)
		if err != nil && ctx.Err() != nil {
			return fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
		}
		return err
	}
	giveUp := time.Now().Add(max(wait, 0))
	for {
		got, err := tryOnce(ctx, q, f.try, key)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
			}
			return err
		}
		if got {
			return nil
		}
		if !time.Now().Before(giveUp) {
			return fmt.Errorf("%w: advisory lock %d still held after %s", ErrLocked, key, max(wait, 0))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
		case <-time.After(min(lockPoll, time.Until(giveUp))):
		}
	}
}

// tryOnce runs the trying form of a lock and reports whether it was taken.
func tryOnce(ctx context.Context, q sqlb.DBTX, fn string, key int64) (bool, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+fn+"($1)", key)
	if err != nil {
		return false, err
	}
	var got bool
	if rows.Next() {
		err = rows.Scan(&got)
	}
	return got, errors.Join(err, rows.Err(), rows.Close())
}
