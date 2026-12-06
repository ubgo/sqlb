package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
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
	// key through AdvisoryKey, on MySQL it is GET_LOCK's name, which is the
	// server's rather than a database's (LedgerConfig's default qualifies
	// it by the database, MySQLNamedLock.PerDatabase), and on SQLite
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
// it. The ledger takes it first in every transaction it opens, then reads the
// ledger in that transaction, so whatever the transaction does is serialized
// and nothing has to be unlocked: commit, rollback, a cancelled context or a
// dropped connection all end the lock with the transaction. Lock and Unlock
// are still called, on the pinned connection, around a migration whose
// script has a statement that must run outside a transaction.
//
// The ledger, not the lock, does the waiting, and it never waits inside a
// transaction: each attempt is a transaction of its own that tries the lock
// once and is rolled back at once when the lock is held, and the ledger
// sleeps between attempts with no transaction open, until TxWait has passed.
// A transaction left open while it waits would hold a snapshot, and Postgres's
// CREATE INDEX CONCURRENTLY waits for every older snapshot to end, so a
// replica waiting for the key while another runs a concurrent build under it
// would be waited for by the build it waits for: "deadlock detected", and an
// invalid index.
type TxLocker interface {
	Locker
	// TryLockTx tries the lock once inside tx, without waiting, and reports
	// whether it was taken. sqlb.DBTX is the transaction's ExecContext and
	// QueryContext.
	TryLockTx(ctx context.Context, tx sqlb.DBTX) (bool, error)
	// TxWait is how long the ledger keeps trying: zero until ctx ends, a
	// positive duration gives up after it with ErrLocked, and LockNoWait
	// tries once.
	TxWait() time.Duration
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
// It is taken with pg_try_advisory_xact_lock, one attempt per transaction:
// the ledger waits between attempts with no transaction open (TxLocker), so
// a waiting replica never holds a snapshot that another replica's CREATE
// INDEX CONCURRENTLY would wait for.
//
// Lock and Unlock are pg_advisory_lock and pg_advisory_unlock, the session
// lock under the same key, which the ledger uses only around a migration
// with a statement that cannot run in a transaction (CREATE INDEX
// CONCURRENTLY); the two kinds share one key space, so either excludes the
// other. Lock waits the same way, between single tries.
type PostgresXactLock struct {
	Key int64
	// Wait is how long to wait for another holder: zero waits until ctx
	// ends, a positive duration gives up after it with ErrLocked, and
	// LockNoWait tries once.
	Wait time.Duration
}

// TryLockTx tries pg_try_advisory_xact_lock once in tx.
func (p PostgresXactLock) TryLockTx(ctx context.Context, tx sqlb.DBTX) (bool, error) {
	return tryOnce(ctx, tx, "pg_try_advisory_xact_lock", p.Key)
}

// TxWait is Wait.
func (p PostgresXactLock) TxWait() time.Duration { return p.Wait }

// Lock takes the session lock under the same key on conn.
func (p PostgresXactLock) Lock(ctx context.Context, conn *sql.Conn) error {
	return pgSessionLock(ctx, conn, p.Key, p.Wait)
}

// Unlock releases the session lock Lock took.
func (p PostgresXactLock) Unlock(ctx context.Context, conn *sql.Conn) error {
	return PostgresAdvisoryLock{Key: p.Key}.Unlock(ctx, conn)
}

// pgSessionLock takes the session advisory lock key on conn, outside any
// transaction, by trying pg_try_advisory_lock until wait has passed. It never
// blocks in pg_advisory_lock: a statement blocked on a lock holds a snapshot
// for as long as it waits, and the holder's CREATE INDEX CONCURRENTLY waits
// for that snapshot, which is a deadlock. Trying also sends no cancel request
// through a pooler and leaves the server's lock_timeout to the migration's
// own statements.
func pgSessionLock(ctx context.Context, conn *sql.Conn, key int64, wait time.Duration) error {
	return retryLock(ctx, wait, fmt.Sprintf("advisory lock %d", key), func() (bool, error) {
		return tryOnce(ctx, conn, "pg_try_advisory_lock", key)
	})
}

// Between two attempts on a held lock retryLock sleeps lockPoll, doubling
// after every attempt up to lockPollMax: prompt when the holder is quick,
// and a few statements a second per waiting replica when it is building an
// index for minutes.
const lockPollMax = time.Second

// retryLock calls try until it reports the lock taken, fails, or wait has
// passed: zero waits until ctx ends, a positive duration gives up after it,
// and LockNoWait (any negative wait) tries once. A wait that runs out, or a
// ctx that ends, is an error wrapping ErrLocked; what names the lock in it.
// try must hold nothing when it reports the lock not taken, so the sleep
// between attempts holds nothing either.
func retryLock(ctx context.Context, wait time.Duration, what string, try func() (bool, error)) error {
	var giveUp time.Time
	if wait != 0 {
		giveUp = time.Now().Add(max(wait, 0))
	}
	pause := lockPoll
	for {
		got, err := try()
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
			}
			return err
		}
		if got {
			return nil
		}
		sleep := pause
		if !giveUp.IsZero() {
			if !time.Now().Before(giveUp) {
				return fmt.Errorf("%w: %s still held after %s", ErrLocked, what, max(wait, 0))
			}
			sleep = min(sleep, time.Until(giveUp))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
		case <-time.After(sleep):
		}
		pause = min(2*pause, lockPollMax)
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

// lockSet is the ledger's lock followed by the locks Config.Legacy names
// (LegacyLedger.Lock), taken in that order and released in the reverse one,
// so a run excludes the releases that took any of them. One order for every
// run is what keeps two runs from each holding one lock and waiting for the
// other's. It is a plain Locker; txLockSet is the same set when every member
// is a TxLocker.
type lockSet []Locker

// Lock takes each lock in order on conn; when one fails, those already taken
// are released before the error is returned.
func (s lockSet) Lock(ctx context.Context, conn *sql.Conn) error {
	for i, l := range s {
		if err := l.Lock(ctx, conn); err != nil {
			return errors.Join(err, s[:i].Unlock(context.WithoutCancel(ctx), conn))
		}
	}
	return nil
}

// Unlock releases each lock in the reverse order, every one even when an
// earlier release fails.
func (s lockSet) Unlock(ctx context.Context, conn *sql.Conn) error {
	var errs []error
	for i := len(s) - 1; i >= 0; i-- {
		errs = append(errs, s[i].Unlock(ctx, conn))
	}
	return errors.Join(errs...)
}

// txLockSet is a lockSet of TxLockers, itself a TxLocker: each attempt tries
// every member once, in order, in the one transaction, and reports the set
// not taken at the first one held, which the ledger's rollback then releases
// with the rest.
type txLockSet struct{ lockSet }

// TryLockTx tries each member once in tx, in order.
func (s txLockSet) TryLockTx(ctx context.Context, tx sqlb.DBTX) (bool, error) {
	for _, l := range s.lockSet {
		got, err := l.(TxLocker).TryLockTx(ctx, tx)
		if err != nil || !got {
			return false, err
		}
	}
	return true, nil
}

// TxWait is the ledger lock's, the first member's.
func (s txLockSet) TxWait() time.Duration { return s.lockSet[0].(TxLocker).TxWait() }

// withLegacyLocks is lock, the ledger's lock, waiting wait, with the lock of
// every entry of legacy that names one after it, built for d by NewLock,
// each waiting wait unless it sets its own. An entry with the zero
// LockConfig or LockNone adds nothing, and one that is the same lock as the
// ledger's or an earlier entry's (lockIdentity) is taken once: a TableLock
// taken twice by one run would wait for itself. The ledger's lock is
// compared as built, so on MySQL a legacy Name equal to the ledger table's
// is the server-wide name the releases before the per-database default
// took, not the ledger's own lock, and is taken. With no entry adding a
// lock it is lock itself.
func withLegacyLocks(d render.Dialect, lock Locker, wait time.Duration, legacy []LegacyLedger) (Locker, error) {
	set := lockSet{lock}
	seen := []any{lockIdentity(lock)}
	for _, f := range legacy {
		c := f.Lock
		if c == (LockConfig{}) || (c.Kind == LockNone && c.Locker == nil) {
			continue
		}
		if c.Wait == 0 {
			c.Wait = wait
		}
		l, err := NewLock(d, c)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: Lock: %w", errBadLegacyLedger, f.Owner, err)
		}
		id := lockIdentity(l)
		if id != nil && slices.Contains(seen, id) {
			continue
		}
		seen = append(seen, id)
		set = append(set, l)
	}
	if len(set) == 1 {
		return lock, nil
	}
	for _, l := range set {
		if _, ok := l.(TxLocker); !ok {
			return set, nil
		}
	}
	return txLockSet{set}, nil
}

// lockIdentity is what makes two built locks one lock, whatever they wait:
// a Postgres advisory key (the transaction and session forms share one key
// space), a MySQL name with whether it is qualified by the database, a lock
// table, or any other comparable Locker itself. Nil, for a Locker that
// cannot be compared, is never the same as another.
func lockIdentity(l Locker) any {
	switch x := l.(type) {
	case PostgresXactLock:
		return [2]any{"advisory", x.Key}
	case PostgresAdvisoryLock:
		return [2]any{"advisory", x.Key}
	case MySQLNamedLock:
		x.Wait = 0
		return x
	case TableLock:
		return [2]any{"table", x.Table}
	}
	if reflect.TypeOf(l).Comparable() {
		return l
	}
	return nil
}
