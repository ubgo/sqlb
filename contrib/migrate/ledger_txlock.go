package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// The ledger under a TxLocker (PostgresXactLock, the default on Postgres).
// Nothing is held between transactions: each transaction takes the lock as
// its first statement and reads the ledger after it, so what it decides is
// decided on rows no other process can change until it commits. The shape of
// the work is the same as under a lock held for the whole run: the ledger is
// created and read, then every pending migration commits on its own with its
// ledger row.

// inLockedTx opens a transaction on conn that holds tl's lock, runs fn in it
// and commits; any failure rolls back, which ends the lock.
func (l Ledger) inLockedTx(ctx context.Context, conn *sql.Conn, tl TxLocker, fn func(tx txn) error) error {
	tx, err := l.lockedTx(ctx, conn, tl)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// lockedTx returns an open transaction on conn in which tl's lock is taken.
// Each attempt is a transaction of its own that tries the lock once and is
// rolled back at once when another process holds it; the wait between
// attempts runs with no transaction open. A transaction that waited for the
// lock would hold a snapshot while it waited, and another process's CREATE
// INDEX CONCURRENTLY, running under the same key, waits for every older
// snapshot to end: the two would wait for each other.
func (l Ledger) lockedTx(ctx context.Context, conn *sql.Conn, tl TxLocker) (txn, error) {
	var locked txn
	err := retryLock(ctx, tl.TxWait(), "the migration lock", func() (bool, error) {
		tx, err := l.beginner()(ctx, conn)
		if err != nil {
			return false, err
		}
		got, err := tl.TryLockTx(ctx, tx)
		if err != nil || !got {
			_ = tx.Rollback()
			return false, err
		}
		locked = tx
		return true, nil
	})
	return locked, err
}

// judge reads every ledger row on q, refuses unknown migrations when the
// ledger was made with RefuseUnknown, and returns the recorded checksums by
// owner and name: the reading locked shares with the transaction path.
func (l Ledger) judge(ctx context.Context, q execQuerier, ms []Migration) (map[[2]string]string, error) {
	recorded, err := l.rows(ctx, q)
	if err != nil {
		return nil, err
	}
	if l.refuseUnknown {
		if rows := unknown(recorded, ms); len(rows) > 0 {
			return nil, fmt.Errorf("%w: %s", ErrUnknownMigration, strings.Join(rowNames(rows), ", "))
		}
	}
	done := make(map[[2]string]string, len(recorded))
	for _, r := range recorded {
		done[[2]string{r.Owner, r.Name}] = r.Checksum
	}
	return done, nil
}

// openTx validates ms, then creates and reads the ledger in one locked
// transaction: the start Apply and Adopt share under a TxLocker.
func (l Ledger) openTx(ctx context.Context, conn *sql.Conn, tl TxLocker, ms []Migration) (map[[2]string]string, error) {
	if err := validate(ms); err != nil {
		return nil, err
	}
	if l.dialect == nil {
		return nil, fmt.Errorf("%w: a zero Ledger; use NewLedger", ErrNoLedgerDialect)
	}
	create, err := l.createLedger()
	if err != nil {
		return nil, err
	}
	var done map[[2]string]string
	err = l.inLockedTx(ctx, conn, tl, func(tx txn) error {
		for _, st := range create {
			if err := run(ctx, tx, st); err != nil {
				return err
			}
		}
		var err error
		done, err = l.judge(ctx, tx, ms)
		return err
	})
	return done, err
}

// applyTx is Apply under a TxLocker.
func (l Ledger) applyTx(ctx context.Context, conn *sql.Conn, tl TxLocker, ms []Migration) (applied []string, err error) {
	done, err := l.openTx(ctx, conn, tl, ms)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		k := [2]string{m.Owner, m.Name}
		sum := Checksum(m.Script)
		if prev, ok := done[k]; ok {
			if prev != sum {
				return applied, fmt.Errorf("%w: %s/%s", ErrChecksumMismatch, m.Owner, m.Name)
			}
			continue
		}
		ran, err := l.applyOneTx(ctx, conn, tl, ms, m, sum)
		if err != nil {
			return applied, err
		}
		if ran {
			applied = append(applied, m.Owner+"/"+m.Name)
		}
	}
	return applied, nil
}

// applyOneTx applies one migration the first read found pending, judging the
// ledger again under the lock: another process may have recorded it since.
// It reports whether this call ran it.
func (l Ledger) applyOneTx(ctx context.Context, conn *sql.Conn, tl TxLocker, ms []Migration, m Migration, sum string) (ran bool, err error) {
	k := [2]string{m.Owner, m.Name}
	// recheck is the ledger read again under the lock: ErrChecksumMismatch
	// or ErrUnknownMigration as Apply reports them, false when another
	// process recorded m meanwhile, true when m is still to run.
	recheck := func(q execQuerier) (bool, error) {
		done, err := l.judge(ctx, q, ms)
		if err != nil {
			return false, err
		}
		if prev, ok := done[k]; ok {
			if prev != sum {
				return false, fmt.Errorf("%w: %s/%s", ErrChecksumMismatch, m.Owner, m.Name)
			}
			return false, nil
		}
		return true, nil
	}
	script, err := l.withRecord(m, sum, l.now())
	if err != nil {
		return false, err
	}
	if !m.Script.Transactional() {
		// A statement that cannot run in a transaction cannot be covered by
		// a transaction's lock: hold the locker's own lock around this one
		// migration on the pinned connection, as a session lock is held.
		if err := tl.Lock(ctx, conn); err != nil {
			return false, err
		}
		defer func() {
			if uerr := tl.Unlock(context.WithoutCancel(ctx), conn); uerr != nil && err == nil {
				err = uerr
			}
		}()
		pending, err := recheck(conn)
		if err != nil || !pending {
			return false, err
		}
		if err := execute(ctx, conn, script, l.beginner()); err != nil {
			return false, fmt.Errorf("migrate: %s/%s: %w", m.Owner, m.Name, err)
		}
		return true, nil
	}
	var refused error
	err = l.inLockedTx(ctx, conn, tl, func(tx txn) error {
		pending, err := recheck(tx)
		if err != nil {
			refused = err
			return err
		}
		if !pending {
			return nil
		}
		for _, st := range script {
			if err := run(ctx, tx, st); err != nil {
				return err
			}
		}
		ran = true
		return nil
	})
	switch {
	case refused != nil:
		return false, refused
	case err != nil:
		return false, fmt.Errorf("migrate: %s/%s: %w", m.Owner, m.Name, err)
	}
	return ran, nil
}
