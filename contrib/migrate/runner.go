package migrate

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// The change runner applies one change at a time, each with its ledger row,
// under the ledger's lock. It reads the ledger again under the lock before
// every change and applies nothing when the ledger moved since the plan, so
// two processes starting together take turns change by change: the second
// finds the ledger moved, plans again, and finds less or nothing to do.
//
// Where the lock lives is the ledger's Locker's choice, as it is for Apply. A
// TxLocker (PostgresXactLock, the default on Postgres) is tried once at the
// start of each change's own transaction and ends with it, so nothing is
// held between changes and nothing can be left held behind a transaction
// pooler. A plain Locker (TableLock on SQLite, MySQLNamedLock on MySQL,
// LockSession on Postgres) is held on the run's connection for the whole run.
//
// A change runs in one transaction with its row, or alone:
//
//   - In one transaction: the lock, the ledger read, lock_timeout set with
//     SET LOCAL semantics after the lock (it also cancels a wait for an
//     advisory lock, and the lock must not be given up early), the data
//     check, the statements and the row, then COMMIT. A failure anywhere
//     rolls back the change and its row together.
//   - Alone, when a statement cannot run in a transaction (Postgres's CREATE
//     INDEX CONCURRENTLY, SQLite's PRAGMA foreign_keys), and for every MySQL
//     change but one that only writes rows (a Go step, a Write statement),
//     since MySQL commits each DDL statement implicitly: the session
//     form of the lock on the connection it runs on, the ledger read,
//     lock_timeout for the session, the check and the statements, then the
//     row in a transaction of its own, then lock_timeout reset and the lock
//     released. A failure in the statements leaves no row, so the next start
//     runs the change again, and so does a process that dies after the
//     statements and before the row: the planner finds a definition's change
//     done in the catalogue, and a Once statement runs again, which is why
//     validation refuses one on MySQL that its author did not mark
//     Idempotent.
//
// A change whose data checks find its work already done runs none of its
// statements and writes its row, in either form: a collation change
// (ChangeAlterCollation) on a column that already has the declared
// collation, which a versioned file meets when the column was changed by
// hand and the definition then declared what it had (change.runChecks).
//
// Nothing here waits inside a statement or an open transaction for the
// migration lock: every Postgres wait is retryLock's series of single tries
// with nothing held between them, because a waiter holding a snapshot is
// waited for by a CREATE INDEX CONCURRENTLY running under the lock it waits
// for. TestMigrate_NoBlockingLockCall holds the package to it.

// runner applies changes for one run on one pinned connection.
type runner struct {
	ledger Ledger
	// conn is the run's pinned connection: every change runs on it except a
	// Postgres change that runs alone on a connection of direct.
	conn *sql.Conn
	// direct is Config.Direct.
	direct *sql.DB
	// lockTimeout is Config.LockTimeout, or DefaultLockTimeout.
	lockTimeout time.Duration
	// lockWait is LedgerConfig.Lock's Wait, for the extensions' lock.
	lockWait time.Duration
	// appliedBy is the program writing the rows, for their applied_by
	// column; empty writes NULL.
	appliedBy string
}

// newRunner is a runner on conn for ledger l under cfg.
func newRunner(l Ledger, conn *sql.Conn, cfg Config) runner {
	timeout := cfg.LockTimeout
	if timeout <= 0 {
		timeout = DefaultLockTimeout
	}
	return runner{ledger: l, conn: conn, direct: cfg.Direct, lockTimeout: timeout, lockWait: cfg.Ledger.Lock.Wait, appliedBy: programName()}
}

// programName is the running program's module path and version, what a row's
// applied_by records so a row can be traced to the release that wrote it; it
// is empty when the binary carries no build information.
func programName() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi.Main.Path == "" {
		return ""
	}
	return bi.Main.Path + "@" + bi.Main.Version
}

// isPostgres reports whether the run is on Postgres, the one engine with
// lock_timeout, a session-level advisory lock and transaction poolers.
func (r runner) isPostgres() bool {
	return render.DialectName(r.ledger.dialect) == render.DialectPostgres
}

// hold runs fn with the ledger's lock held for the run when the lock is a
// plain Locker, and releases it whatever fn returns. A TxLocker is taken by
// each change instead, so hold takes nothing for one.
func (r runner) hold(ctx context.Context, fn func() error) (err error) {
	if _, ok := r.ledger.lock.(TxLocker); ok {
		return fn()
	}
	if err := r.ledger.lock.Lock(ctx, r.conn); err != nil {
		return err
	}
	defer func() {
		// The unlock runs on a context that cannot end: one that ended may be
		// why an error is being returned, and the lock must still be released.
		if uerr := r.ledger.lock.Unlock(context.WithoutCancel(ctx), r.conn); uerr != nil && err == nil {
			err = uerr
		}
	}()
	return fn()
}

// maxReplans is how many times in a row one change may be planned and found
// moved with the ledger where it was: another process that got in between
// leaves a row, and a change somebody else made is not planned again.
const maxReplans = 10

// replans counts a phase's plans that did not hold, so that one which never
// will ends the run.
type replans struct {
	ledger string
	at     fingerprint
	owner  string
	path   string
	n      int
}

// replans is a count for one phase of the run.
func (r runner) replans() *replans { return &replans{ledger: r.ledger.label()} }

// count notes that c, planned with the ledger at at, was to be planned again,
// and fails with ErrLedgerUnsettled when that has led nowhere maxReplans
// times.
func (p *replans) count(at fingerprint, c change) error {
	if p.at != at || p.owner != c.owner || p.path != c.path {
		p.at, p.owner, p.path, p.n = at, c.owner, c.path, 0
	}
	if p.n++; p.n < maxReplans {
		return nil
	}
	return fmt.Errorf("%w: %s: %s: planned %d times from the ledger %s at sequence %d with %d rows, which stood elsewhere each time the change was to run", ErrLedgerUnsettled, c.owner, c.path, p.n, p.ledger, at.seq, at.count)
}

// apply applies c when the ledger still stands at planned, and reports
// replan, having changed nothing, when it does not. It runs inside hold.
func (r runner) apply(ctx context.Context, c change, planned fingerprint) (outcome, error) {
	if c.rebuild != nil {
		return r.applyRebuild(ctx, c, planned)
	}
	if !c.script.Transactional() || (render.DialectName(r.ledger.dialect) == render.DialectMySQL && !c.rows) {
		return r.applyAlone(ctx, c, planned)
	}
	return r.applyInTx(ctx, c, planned)
}

// applyInTx applies c and its row in one transaction on the run's connection.
func (r runner) applyInTx(ctx context.Context, c change, planned fingerprint) (outcome, error) {
	var tx txn
	var err error
	if tl := r.txLocker(c); tl != nil {
		tx, err = r.ledger.lockedTx(ctx, r.conn, tl)
	} else {
		tx, err = r.ledger.beginner()(ctx, r.conn)
	}
	if err != nil {
		return 0, fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, err)
	}
	out, err := r.inTx(ctx, tx, c, planned)
	if err != nil {
		_ = tx.Rollback()
		return 0, r.failed(ctx, r.conn, c, err)
	}
	if out == replan {
		if err := tx.Rollback(); err != nil {
			return 0, fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, err)
		}
		return replan, nil
	}
	if err := tx.Commit(); err != nil {
		return 0, r.failed(ctx, r.conn, c, err)
	}
	return applied, nil
}

// inTx is a change's work inside its transaction, after the lock.
func (r runner) inTx(ctx context.Context, tx txn, c change, planned fingerprint) (outcome, error) {
	now, err := r.fingerprint(ctx, tx)
	if err != nil {
		return 0, err
	}
	if now != planned {
		return replan, nil
	}
	if c.moved != nil {
		if moved, err := c.moved(ctx, tx); err != nil {
			return 0, err
		} else if moved {
			return replan, nil
		}
	}
	if r.isPostgres() {
		if err := r.setLockTimeout(ctx, tx, true); err != nil {
			return 0, err
		}
	}
	done, err := c.runChecks(ctx, r.ledger.dialect, tx)
	if err != nil {
		return 0, err
	}
	if done {
		return applied, r.record(ctx, tx, c, now.seq+1)
	}
	for _, st := range c.script {
		if err := run(ctx, tx, st); err != nil {
			return 0, err
		}
	}
	if c.step != nil {
		if err := c.step(ctx, tx); err != nil {
			return 0, err
		}
	}
	return applied, r.record(ctx, tx, c, now.seq+1)
}

// applyAlone applies c outside a transaction and writes its row right after
// it, in a transaction of its own.
func (r runner) applyAlone(ctx context.Context, c change, planned fingerprint) (out outcome, err error) {
	conn, release, err := r.aloneConn(ctx)
	if err != nil {
		return 0, fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, err)
	}
	defer release()
	if tl, ok := r.ledger.lock.(TxLocker); ok {
		// No transaction covers the statements, so no transaction's lock can:
		// the locker's session form is held for this change alone, polled with
		// single tries like every other wait.
		if err := tl.Lock(ctx, conn); err != nil {
			return 0, fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, err)
		}
		defer func() {
			if uerr := tl.Unlock(context.WithoutCancel(ctx), conn); uerr != nil && err == nil {
				err = fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, uerr)
			}
		}()
	}
	now, err := r.fingerprint(ctx, conn)
	if err != nil {
		return 0, r.failed(ctx, conn, c, err)
	}
	if now != planned {
		return replan, nil
	}
	if r.isPostgres() {
		if err := r.setLockTimeout(ctx, conn, false); err != nil {
			return 0, r.failed(ctx, conn, c, err)
		}
		defer func() {
			// Reset after the row and before the unlock, so the connection
			// goes back to its pool with the setting it came with.
			if _, rerr := conn.ExecContext(context.WithoutCancel(ctx), "RESET lock_timeout"); rerr != nil && err == nil {
				err = fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, rerr)
			}
		}()
	}
	if err := r.inSession(ctx, conn, c); err != nil {
		return 0, r.failed(ctx, conn, c, err)
	}
	tx, err := r.ledger.beginner()(ctx, conn)
	if err != nil {
		return 0, r.failed(ctx, conn, c, err)
	}
	if err := r.record(ctx, tx, c, now.seq+1); err != nil {
		_ = tx.Rollback()
		return 0, r.failed(ctx, conn, c, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, r.failed(ctx, conn, c, err)
	}
	return applied, nil
}

// inSession runs c's checks and statements on conn, outside a transaction.
// On MySQL a planned change's leading statements that run outside any
// transaction are its session setup and its trailing ones its teardown:
// the setup runs before the checks, so they read what LOCK TABLES holds,
// and the teardown runs whatever happened after it began, the setup's own
// failure included, so the connection never goes on with tables locked or
// foreign_key_checks off (a collation change of a column a foreign key
// joins, plan_collation_fk.go), and the statements between run each on its
// own, never in a transaction, whose START TRANSACTION would release the
// tables. The ledger row is written after it, once the tables are
// unlocked, since a locked session can reach no other table.
func (r runner) inSession(ctx context.Context, conn *sql.Conn, c change) (err error) {
	setup, body, teardown := ddl.Script(nil), c.script, ddl.Script(nil)
	if render.DialectName(r.ledger.dialect) == render.DialectMySQL && c.kind == RowChange {
		setup, body, teardown = sessionParts(c.script)
	}
	if len(setup) > 0 {
		defer func() {
			for _, st := range teardown {
				if terr := run(context.WithoutCancel(ctx), conn, st); terr != nil && err == nil {
					err = terr
				}
			}
		}()
		for _, st := range setup {
			if err := run(ctx, conn, st); err != nil {
				return err
			}
		}
	}
	done, err := c.runChecks(ctx, r.ledger.dialect, conn)
	if err != nil || done {
		return err
	}
	if len(setup) == 0 {
		return execute(ctx, conn, body, r.ledger.beginner())
	}
	// Each statement on its own: MySQL's START TRANSACTION releases the
	// tables LOCK TABLES holds, and a DDL statement commits on its own.
	for _, st := range body {
		if err := run(ctx, conn, st); err != nil {
			return err
		}
	}
	return nil
}

// sessionParts splits a script into its leading statements that run outside
// any transaction, the rest up to its trailing ones, and those; a script
// with no leading one has none of either.
func sessionParts(s ddl.Script) (setup, body, teardown ddl.Script) {
	i := 0
	for i < len(s) && s[i].OutsideTransaction {
		i++
	}
	if i == 0 {
		return nil, s, nil
	}
	j := len(s)
	for j > i && s[j-1].OutsideTransaction {
		j--
	}
	return s[:i], s[i:j], s[j:]
}

// aloneConn is the connection a change that runs alone runs on, and what
// gives it back. Off Postgres that is the run's connection. On Postgres the
// change is covered by a session lock, which a transaction pooler can leave
// held on a server connection nobody owns, so it runs on a connection of
// Config.Direct; without Direct it runs on the run's connection only when the
// ledger's plain Locker is already held there for the run, which a caller
// chooses only for a direct connection, and is refused otherwise. A pooler
// cannot be told from a direct connection by asking: an idle PgBouncer serves
// one client from one server connection, so every probe would pass.
func (r runner) aloneConn(ctx context.Context) (*sql.Conn, func(), error) {
	keep := func() {}
	if !r.isPostgres() {
		return r.conn, keep, nil
	}
	if r.needsDirect() {
		return nil, nil, ErrPoolerNeedsDirect
	}
	if r.direct != nil {
		conn, err := r.direct.Conn(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("a connection of Config.Direct: %w", err)
		}
		return conn, func() { _ = conn.Close() }, nil
	}
	return r.conn, keep, nil
}

// needsDirect reports whether a Postgres change that runs alone is refused
// for want of Config.Direct: there is none, and the ledger's lock is a
// TxLocker, which no transaction covers outside one. The planner refuses such
// a change before any of its owner's changes run, and aloneConn again as the
// last guard, both from this one rule.
func (r runner) needsDirect() bool {
	if !r.isPostgres() || r.direct != nil {
		return false
	}
	_, ok := r.ledger.lock.(TxLocker)
	return ok
}

// fingerprint reads where the ledger stands.
func (r runner) fingerprint(ctx context.Context, q execQuerier) (fingerprint, error) {
	d := r.ledger.dialect
	rows, err := q.QueryContext(ctx, "SELECT coalesce(max("+d.QuoteIdent(colSeq)+"), 0), count(*) FROM "+r.ledger.relation().Qualified(d))
	if err != nil {
		return fingerprint{}, fmt.Errorf("reading the ledger %s: %w", r.ledger.label(), err)
	}
	var fp fingerprint
	if rows.Next() {
		err = rows.Scan(&fp.seq, &fp.count)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return fingerprint{}, fmt.Errorf("reading the ledger %s: %w", r.ledger.label(), err)
	}
	return fp, nil
}

// setLockTimeout sets Postgres's lock_timeout to the runner's, for the
// current transaction when local is true and for the session otherwise.
// set_config takes the value as a parameter, where SET takes only a literal.
func (r runner) setLockTimeout(ctx context.Context, q execQuerier, local bool) error {
	ms := (r.lockTimeout + time.Millisecond - 1) / time.Millisecond
	if _, err := q.ExecContext(ctx, "SELECT set_config('lock_timeout', $1, $2)", strconv.FormatInt(int64(ms), 10)+"ms", local); err != nil {
		return fmt.Errorf("setting lock_timeout: %w", err)
	}
	return nil
}

// record writes c's ledger row at seq, with its kind, generation, effect,
// detail and the program writing it. A change row is named change/<seq> and
// checksummed over its script; a state row is named state/<seq>, checksummed
// over its encoding, and holds the encoding in its state column; a
// hand-written migration's row is named and checksummed as Ledger.Apply
// names and checksums it, with no detail, so a release that only knows Apply
// reads it as the migration it ran. A statement's row is statement/<name>,
// checksummed over the text it ran, or, for one a migration already did
// (DoneBy), over the text it did not run, and a step's step/<name>/<version>, its
// checksum the version. An extension's row is extension/<name>, its checksum
// the version the database has once the change ran, read in the change's
// transaction, under the owner "app" and with no generation. A file's
// operation the ledger records already writes the file's row alone
// (alreadyDone).
func (r runner) record(ctx context.Context, q execQuerier, c change, seq int64) error {
	d := r.ledger.dialect
	name, sum, detail := changeRowName(seq), Checksum(c.script), c.rowDetail()
	switch c.kind {
	case RowState:
		name, sum = stateRowName(seq), checksumD1(c.state)
	case RowMigration:
		name, detail = c.name, ""
	case RowStatement:
		name = statementRowName(c.name)
		if c.recordOnly() {
			sum = Checksum(c.text)
		}
	case RowStep:
		name, sum = stepRowName(c.name, c.version), strconv.Itoa(c.version)
	case RowExtension:
		v, err := extensionVersion(ctx, q, c.name)
		if err != nil {
			return err
		}
		name, sum = extensionRowName(c.name), v
	}
	if c.file != nil {
		if c.file.noted {
			return r.recordFile(ctx, q, *c.file, cmp.Or(c.file.since, seq))
		}
		if err := r.recordFile(ctx, q, *c.file, seq+1); err != nil {
			return err
		}
	}
	if c.replaces {
		return r.rerecord(ctx, q, c, name, sum, detail, seq)
	}
	cols := []string{colOwner, colName, colChecksum, colAppliedAt, colSeq, colKind, colGeneration, colEffect, colDetail, colAppliedBy, colState}
	quoted := make([]string, len(cols))
	marks := make([]string, len(cols))
	for i, col := range cols {
		quoted[i] = d.QuoteIdent(col)
		marks[i] = d.Placeholder(i + 1)
	}
	_, err := q.ExecContext(ctx,
		"INSERT INTO "+r.ledger.relation().Qualified(d)+" ("+strings.Join(quoted, ", ")+") VALUES ("+strings.Join(marks, ", ")+")",
		c.owner, name, sum, r.ledger.now().UTC().Format(appliedAtLayout),
		seq, string(c.kind), nullGeneration(c.kind, c.generation), nullable(string(c.effect)), nullable(detail), nullable(r.appliedBy), nullable(c.state))
	if err != nil {
		return fmt.Errorf("recording %s in the ledger: %w", name, err)
	}
	return nil
}

// rerecord moves the row name of an OnChange statement that ran again, or of
// an extension created again after someone dropped it, to seq, with the
// checksum of what it ran now and when and by what and under which
// generation it ran. The row is updated, never a second one inserted: the row
// is named by the statement or the extension, and the primary key holds one
// per name, so an insert would refuse every run after the second time and
// stop the start. The plan saw the row under the lock's fingerprint, so an
// update that finds no row is a ledger changed beneath the run, and fails.
func (r runner) rerecord(ctx context.Context, q execQuerier, c change, name, sum, detail string, seq int64) error {
	d := r.ledger.dialect
	set := []string{colChecksum, colAppliedAt, colSeq, colGeneration, colDetail, colAppliedBy}
	for i, col := range set {
		set[i] = d.QuoteIdent(col) + " = " + d.Placeholder(i+1)
	}
	n := len(set)
	res, err := q.ExecContext(ctx,
		"UPDATE "+r.ledger.relation().Qualified(d)+" SET "+strings.Join(set, ", ")+
			" WHERE "+d.QuoteIdent(colOwner)+" = "+d.Placeholder(n+1)+" AND "+d.QuoteIdent(colName)+" = "+d.Placeholder(n+2),
		sum, r.ledger.now().UTC().Format(appliedAtLayout), seq, nullGeneration(c.kind, c.generation), nullable(detail), nullable(r.appliedBy),
		c.owner, name)
	if err != nil {
		return fmt.Errorf("recording %s in the ledger: %w", name, err)
	}
	got, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("recording %s in the ledger: %w", name, err)
	}
	if got != 1 {
		return fmt.Errorf("%w: %s, %d rows", errRowNotUpdated, name, got)
	}
	return nil
}

// errRowNotUpdated is the row of an OnChange statement that ran again not
// found exactly once when it is updated: the ledger changed beneath the run
// after the plan read it, so the change rolls back rather than leave its run
// unrecorded.
var errRowNotUpdated = errors.New("migrate: recording a statement run again: its ledger row was not found once")

// nullable is s, or NULL when s is empty.
func nullable(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// failed is the error a change ends with: err under the change's owner and
// path, or ErrLockTimeout naming the sessions holding the change's table when
// err is Postgres giving up on lock_timeout. q is the connection the change
// ran on, after its transaction ended.
func (r runner) failed(ctx context.Context, q execQuerier, c change, err error) error {
	if r.isPostgres() && isLockTimeout(err) {
		return fmt.Errorf("%w: %s: %s: gave up after %s; %s: %w", ErrLockTimeout, c.owner, c.path, r.lockTimeout, blockers(ctx, q, c.table), err)
	}
	return fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, err)
}

// sqlStateLockNotAvailable is Postgres's lock_not_available, what a statement
// that waited past lock_timeout fails with.
const sqlStateLockNotAvailable = "55P03"

// isLockTimeout reports whether err is Postgres's lock_not_available. The
// module cannot import a driver, so it asks the error for its SQLSTATE through
// the method pgx's and lib/pq's errors both have.
func isLockTimeout(err error) bool {
	var coded interface{ SQLState() string }
	return errors.As(err, &coded) && coded.SQLState() == sqlStateLockNotAvailable
}

// blockersQuery lists the other sessions holding a lock on a relation, with
// what each holds, what it calls itself and what it is doing.
const blockersQuery = `SELECT DISTINCT l.pid, l.mode, coalesce(a.application_name, ''), coalesce(a.state, '')
FROM pg_catalog.pg_locks l JOIN pg_catalog.pg_stat_activity a ON a.pid = l.pid
WHERE l.relation = to_regclass($1) AND l.granted AND l.pid <> pg_backend_pid()
ORDER BY l.pid, l.mode`

// blockers names the sessions holding a lock on table, read once after the
// timed-out change rolled back, when nothing of the change is waiting any
// more: by then pg_blocking_pids has nobody to report, but whoever held the
// table usually still does. It is best effort and never retried; what it could
// not learn it says.
func blockers(ctx context.Context, q execQuerier, table string) string {
	if table == "" {
		return "the change names no table to look up who held it"
	}
	rows, err := q.QueryContext(ctx, blockersQuery, table)
	if err != nil {
		return "who held " + table + " could not be read: " + err.Error()
	}
	var held []string
	for rows.Next() {
		var pid int64
		var mode, app, state string
		if err := rows.Scan(&pid, &mode, &app, &state); err != nil {
			_ = rows.Close()
			return "who held " + table + " could not be read: " + err.Error()
		}
		held = append(held, fmt.Sprintf("pid %d (%s, application %q, %s)", pid, mode, app, state))
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "who held " + table + " could not be read: " + err.Error()
	}
	if len(held) == 0 {
		return "no other session holds " + table + " any more"
	}
	return table + " is held by " + strings.Join(held, ", ")
}
