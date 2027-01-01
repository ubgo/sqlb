package migrate

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// A migration ledger records which migrations have run, so a deploy applies
// each one once, and a lock stops two processes deploying at once from both
// applying it. Both are process rather than rendering, which is why they are
// here and not in the root module; which migrations exist and when a deploy
// runs them stays the application's decision.

// Migration is one named change, owned by a package: its Script runs once,
// and the ledger remembers it by Owner and Name. Name is the migration's
// identity for ever: renaming one makes it new, and editing its Script after
// it ran fails Apply with ErrChecksumMismatch rather than being silently
// skipped or silently re-run.
type Migration struct {
	Owner  string
	Name   string
	Script ddl.Script
	// leavesTables and drops are what OnlyDrops says.
	leavesTables bool
	drops        []ddl.TableConstraint
}

// OnlyDrops says that the script drops the constraints given, checks, foreign
// keys or unique constraints, and makes and changes nothing else the
// definitions declare; with none, that it touches no table of theirs at all,
// as one that makes a schema or a type, or looks at the rows. Diff cannot
// know what a script does without running it, and takes one that says nothing
// to make the owner's definitions, so the file it writes holds no other
// change of that owner. With this word it plans the owner from the tables the
// files reach, less the constraints, and the file holds the rest of the
// release too. A constraint may be declared still: the plan then makes it
// again, which is how one is changed under its name. Each names its table as
// it is called when the migration runs, before the owner's renames. Auto
// reads the database once the migration ran and needs no word, and a Ledger
// does not read it.
func (m Migration) OnlyDrops(constraints ...ddl.TableConstraint) Migration {
	m.leavesTables, m.drops = true, constraints
	return m
}

// The ledger's errors.
var (
	// ErrChecksumMismatch is a migration whose script changed after the
	// ledger recorded it: the database holds what the old script did, and
	// the code now describes something else.
	ErrChecksumMismatch = errors.New("migrate: a migration changed after it was applied")
	// ErrLocked is a lock another process holds past the context's deadline:
	// the migration lock, or on SQLite the database's own write lock.
	ErrLocked = errors.New("migrate: another process holds the migration lock")
	// ErrBadMigration is a migration with no owner, no name, no statements,
	// or a name used twice in one Apply, or one whose OnlyDrops names a
	// constraint with no name or no table.
	ErrBadMigration = errors.New("migrate: a migration needs an owner, a name and a script, and a name used once")
	// ErrNoLedgerDialect is a Ledger for a dialect it has no table for.
	ErrNoLedgerDialect = errors.New("migrate: the ledger supports postgres, mysql and sqlite")
	// ErrUnknownMigration is a ledger row Apply was not given, for an owner it
	// was given, from a Ledger made with RefuseUnknown: a migration, or a
	// change the migrator recorded as breaking. The database has been
	// migrated by newer code than the code now running, typically after a
	// rollback, and nothing is applied to a schema this code never knew.
	ErrUnknownMigration = errors.New("migrate: the database has a migration this code does not know")
)

// Locker serializes migration runs across processes. Lock blocks until the
// lock is held or ctx ends, and Unlock releases it; both run on the pinned
// connection Apply is given. A Locker that is only a Locker is held for the
// whole run, from before the ledger is read until after the last migration.
//
// A Locker that also implements TxLocker is used differently: its TryLockTx
// is the first statement of every transaction the ledger opens, a held lock
// is tried again in a new transaction, and the lock ends with the
// transaction; Lock and Unlock are then called only around a migration whose
// script has a statement that must run outside a transaction.
// PostgresXactLock, what EngineLock gives on Postgres, is one. A custom
// Locker reports a lock it could not take in time with an error wrapping
// ErrLocked. On Postgres, a custom Lock that waits inside one blocked
// statement holds a snapshot while it waits, and a CREATE INDEX CONCURRENTLY
// run under the lock waits for that snapshot: a deadlock. The built-in locks
// wait between single tries for that reason.
type Locker interface {
	Lock(ctx context.Context, conn *sql.Conn) error
	Unlock(ctx context.Context, conn *sql.Conn) error
}

// Ledger applies migrations once each, recording them in a table of its own.
type Ledger struct {
	dialect render.Dialect
	table   sqlb.Table
	// home is the schema table was found to be in for one connection, where
	// it names none itself (at): Postgres's current_schema().
	home string
	lock Locker
	// lockInSchema is true when lock, built for the bare table name, is to
	// be named by the connection's schema as well (lockFollowsSchema); false,
	// the zero value, takes lock as it is.
	lockInSchema bool
	// refuseUnknown is RefuseUnknown's switch; false, the zero value, keeps
	// Apply's original behaviour of ignoring rows it was not given.
	refuseUnknown bool
	// clock is WithClock's time source; nil, the zero value, is time.Now.
	clock *clock
}

// The ledger table's columns. Owner and name are its key, which is why both
// are text and not a single string: two packages may name a migration the
// same thing.
const (
	colOwner     = "owner"
	colName      = "name"
	colChecksum  = "checksum"
	colAppliedAt = "applied_at"
)

// DefaultLedgerTable is the ledger's table unless NewLedger is told another.
const DefaultLedgerTable = "sqlb_migrations"

// NewLedger makes a ledger for d, keeping its records in table (empty means
// DefaultLedgerTable), serialized by lock. EngineLock(d) is the usual lock:
// Postgres's advisory lock, MySQL's named lock, a lock row on SQLite.
func NewLedger(d render.Dialect, table string, lock Locker) (Ledger, error) {
	switch render.DialectName(d) {
	case render.DialectPostgres, render.DialectMySQL, render.DialectSQLite:
	default:
		return Ledger{}, fmt.Errorf("%w: %q", ErrNoLedgerDialect, render.DialectName(d))
	}
	if table == "" {
		table = DefaultLedgerTable
	}
	if lock == nil {
		lock = noLock{}
	}
	return Ledger{dialect: d, table: sqlb.Table{Name: table}, lock: lock}, nil
}

// RefuseUnknown returns a copy of l whose Apply fails with
// ErrUnknownMigration, before applying anything, when the ledger records a
// migration it was not given under an owner it was given. It is how a
// library refuses to run against a database a newer release of itself
// migrated: after a rollback the ledger may hold 003 while the code knows
// only 001 and 002, and plain Apply would skip what it recognises and start
// the old code on a schema it was never written for. Owners Apply was not
// given are not judged, because one ledger table can serve several packages,
// each knowing only its own migrations. Of the rows the migrator writes into
// the same table only a change whose Effect is EffectBreaking is judged: a
// state, an additive change, a baseline, a statement, a step or an extension
// leaves a schema the given code runs on, so this release keeps starting
// beside the migrator and refuses only what would break it. l itself is
// unchanged.
func (l Ledger) RefuseUnknown() Ledger {
	l.refuseUnknown = true
	return l
}

// label is the ledger table's name in a message, schema-qualified when the
// ledger has a schema.
func (l Ledger) label() string { return ddl.RefTableName(l.table.Schema, l.table.Name) }

// relation is the ledger's table as every statement names it: with its own
// schema, or else with the one found for the connection (at). A bare name
// finds the first table of that name on the search_path, which is another
// application's until the run has made this one's, and a statement prepared
// then goes on reading it.
func (l Ledger) relation() sqlb.Table {
	t := l.table
	if t.Schema == "" {
		t.Schema = l.home
	}
	return t
}

// mysqlLedgerSchema is the MySQL catalogue's table_schema for the ledger,
// taking the ledger's schema as a parameter: the empty string, the ledger
// with no schema, reads as the connection's database, where its unqualified
// name resolves.
const mysqlLedgerSchema = "COALESCE(NULLIF(?, ''), DATABASE())"

// isSQLite reports whether the ledger runs on SQLite, whose file-wide write
// lock is why its transactions and connections are handled differently.
func (l Ledger) isSQLite() bool {
	return render.DialectName(l.dialect) == render.DialectSQLite
}

type noLock struct{}

func (noLock) Lock(context.Context, *sql.Conn) error   { return nil }
func (noLock) Unlock(context.Context, *sql.Conn) error { return nil }

// Checksum is a script's identity for the ledger: SHA-256 over each
// statement's text, flags and SkipIf guard, so a change to any statement, or
// to whether it runs in a transaction, is a different migration.
func Checksum(s ddl.Script) string {
	h := sha256.New()
	for _, st := range s {
		// A hash.Hash's Write never returns an error, per its documentation,
		// so there is none to handle.
		_, _ = fmt.Fprintf(h, "%s\x00%t%t%t\x00%s\x00", st.SQL, st.Transactional, st.OutsideTransaction, st.MustReturnNoRows, st.SkipIf)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// record is the ledger row for m as a statement of its own, every value a
// literal, so it joins the migration's script and commits in the same
// transaction as its last statements where the engine has transactional DDL.
func (l Ledger) record(m Migration, sum string, at time.Time) (ddl.Statement, error) {
	a := sqlb.NewInlineArgs(l.dialect)
	d := l.dialect
	sqlText := "INSERT INTO " + l.relation().Qualified(d) + " (" +
		strings.Join([]string{d.QuoteIdent(colOwner), d.QuoteIdent(colName), d.QuoteIdent(colChecksum), d.QuoteIdent(colAppliedAt)}, ", ") +
		") VALUES (" + strings.Join([]string{a.Literal(m.Owner), a.Literal(m.Name), a.Literal(sum), a.Literal(at.UTC().Format(appliedAtLayout))}, ", ") + ")"
	if err := a.Err(); err != nil {
		return ddl.Statement{}, fmt.Errorf("migrate: %s/%s: %w", m.Owner, m.Name, err)
	}
	return ddl.Statement{SQL: sqlText, Transactional: true}, nil
}

// AppliedMigration is one row of the ledger: which migration ran, the
// checksum of the script that ran, and when. A row the migrator wrote also
// says what kind of row it is and where it stands in the ledger's order; a row
// Apply or Adopt wrote, or one read from a ledger an earlier release created,
// is a RowMigration with a zero Seq, Generation and Effect and no Detail.
type AppliedMigration struct {
	Owner, Name, Checksum string
	// AppliedAt is when Apply recorded the migration, in UTC, to the
	// nanosecond where the clock had it. It orders only the rows written
	// without a Seq; Seq orders the rest.
	AppliedAt time.Time
	// Kind is what the row records. A row with none, every row Apply and
	// Adopt write, is RowMigration; a kind this release does not name is
	// kept as written.
	Kind RowKind
	// Seq is the row's place in the ledger's order, from 1, taken under the
	// lock; zero for a row written without one.
	Seq int64
	// Generation is the owner's generation the row was written under; zero
	// for a row written without one.
	Generation int64
	// Effect is a change row's effect on code that does not know it; empty
	// for every other row.
	Effect Effect
	// Detail is what the row's change did, in one line starting with the
	// object's path, as the row that recorded it wrote it: what an older
	// release refused by a breaking change names it by. Empty for a row
	// written without one.
	Detail string
}

// appliedAtLayout is how the ledger writes applied_at: text, in UTC, the
// same on every engine, so the column has one type and reading it back is a
// parse rather than a per-driver conversion. It is not sortable as text,
// since RFC 3339 drops trailing zeros of the fraction, so Applied orders in
// Go after parsing.
const appliedAtLayout = time.RFC3339Nano

// Applied returns every row the ledger records, oldest first: the rows
// written without a sequence, which are every row Apply and Adopt write, by
// when they were recorded, two at the same instant in owner, then name, order,
// so the result is deterministic; then the rows the migrator wrote, by Seq.
// Besides migrations the migrator records rows of other kinds, which Kind
// tells apart. On Postgres a ledger whose table names no schema is the one in
// the connection's schema, current_schema(), which is where Apply makes it; one
// of that name in a later schema of the search_path is another ledger. A
// database with no ledger table has applied none, and
// that is an empty list rather than an error, because a database nobody has
// migrated yet is an ordinary thing to ask about. The table's existence is
// read from the engine's catalogue rather than inferred from an error, so a
// failure that is not a missing table is still returned.
//
// It takes no lock: a row commits with its migration, so a concurrent Apply
// shows each migration as either applied or not, never half.
func (l Ledger) Applied(ctx context.Context, conn *sql.Conn) ([]AppliedMigration, error) {
	l, err := l.at(ctx, conn)
	if err != nil {
		return nil, err
	}
	return l.applied(ctx, conn)
}

// applied is Applied on q, a connection or a transaction: Auto reads the
// ledger inside the transaction its plan reads the catalogue in, so both are
// one moment of the database.
func (l Ledger) applied(ctx context.Context, q execQuerier) ([]AppliedMigration, error) {
	if l.dialect == nil {
		return nil, fmt.Errorf("%w: a zero Ledger; use NewLedger", ErrNoLedgerDialect)
	}
	ok, err := l.exists(ctx, q)
	if err != nil || !ok {
		return []AppliedMigration{}, err
	}
	return l.rows(ctx, q)
}

// AppliedDB pins one connection from db and runs Applied on it.
func (l Ledger) AppliedDB(ctx context.Context, db *sql.DB) ([]AppliedMigration, error) {
	conn, err := l.pinConn(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return l.Applied(ctx, conn)
}

// exists reports whether the ledger table is there, asked of each engine's
// catalogue on q, a connection or a transaction. Postgres resolves the quoted
// name, schema-qualified when the ledger has a schema, as every other ledger
// statement does; MySQL looks in the ledger's schema, else the current
// database; SQLite in the main schema.
func (l Ledger) exists(ctx context.Context, q execQuerier) (bool, error) {
	var query string
	var args []any
	switch render.DialectName(l.dialect) {
	case render.DialectPostgres:
		query, args = "SELECT to_regclass($1) IS NOT NULL", []any{l.relation().Qualified(l.dialect)}
	case render.DialectMySQL:
		query, args = "SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = "+mysqlLedgerSchema+" AND table_name = ?)", []any{l.table.Schema, l.table.Name}
	default:
		query, args = "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)", []any{l.table.Name}
	}
	var found bool
	rows, err := q.QueryContext(ctx, query, args...)
	if err == nil {
		if rows.Next() {
			err = rows.Scan(&found)
		}
		err = errors.Join(err, rows.Err(), rows.Close())
	}
	if err != nil {
		return false, fmt.Errorf("migrate: does the ledger %s exist: %w", l.label(), err)
	}
	return found, nil
}

// rows reads every ledger row, in Applied's order. It selects the four
// original columns, and each column added since only where the catalogue shows
// the table has it, so it reads a ledger no release has upgraded yet.
func (l Ledger) rows(ctx context.Context, conn execQuerier) ([]AppliedMigration, error) {
	present, err := l.presentColumns(ctx, conn)
	if err != nil {
		return nil, err
	}
	var o, n, s, a string
	var seq, gen *int64
	var kind, effect, detail *string
	cols := []sqlb.Binding{
		sqlb.Bind(sqlb.Col[string](l.relation(), colOwner), &o),
		sqlb.Bind(sqlb.Col[string](l.relation(), colName), &n),
		sqlb.Bind(sqlb.Col[string](l.relation(), colChecksum), &s),
		sqlb.Bind(sqlb.Col[string](l.relation(), colAppliedAt), &a),
	}
	if present[colSeq] {
		cols = append(cols, sqlb.Bind(sqlb.Col[*int64](l.relation(), colSeq), &seq))
	}
	if present[colKind] {
		cols = append(cols, sqlb.Bind(sqlb.Col[*string](l.relation(), colKind), &kind))
	}
	if present[colGeneration] {
		cols = append(cols, sqlb.Bind(sqlb.Col[*int64](l.relation(), colGeneration), &gen))
	}
	if present[colEffect] {
		cols = append(cols, sqlb.Bind(sqlb.Col[*string](l.relation(), colEffect), &effect))
	}
	if present[colDetail] {
		cols = append(cols, sqlb.Bind(sqlb.Col[*string](l.relation(), colDetail), &detail))
	}
	q, err := sqlb.NewSelect(l.dialect).Columns(cols...).From(l.relation()).Build()
	if err != nil {
		return nil, err
	}
	out := []AppliedMigration{}
	err = sqlb.Each(ctx, conn, q, func() error {
		when, err := time.Parse(appliedAtLayout, a)
		if err != nil {
			return fmt.Errorf("migrate: ledger row %s/%s: applied_at %q: %w", o, n, a, err)
		}
		r := AppliedMigration{Owner: o, Name: n, Checksum: s, AppliedAt: when.UTC(), Kind: RowMigration}
		if seq != nil {
			r.Seq = *seq
		}
		if kind != nil {
			r.Kind = RowKind(*kind)
		}
		if gen != nil {
			r.Generation = *gen
		}
		if effect != nil {
			r.Effect = Effect(*effect)
		}
		if detail != nil {
			r.Detail = *detail
		}
		out = append(out, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(x, y AppliedMigration) int {
		// A row without a sequence, zero, was written before the ledger had
		// one or by an Apply that writes none, and comes before every row
		// that has one, whatever the times say; those rows alone are ordered
		// by time.
		if c := cmp.Compare(x.Seq, y.Seq); c != 0 {
			return c
		}
		if c := x.AppliedAt.Compare(y.AppliedAt); c != 0 {
			return c
		}
		if c := strings.Compare(x.Owner, y.Owner); c != 0 {
			return c
		}
		return strings.Compare(x.Name, y.Name)
	})
	return out, nil
}

// unknown is every recorded row under an owner of ms that ms does not
// contain and that is judged at all (AppliedMigration.judged), oldest first:
// what RefuseUnknown refuses and Status reports as Unknown, decided in one
// place so the two cannot disagree.
func unknown(recorded []AppliedMigration, ms []Migration) []AppliedMigration {
	owners := map[string]bool{}
	given := map[[2]string]bool{}
	for _, m := range ms {
		owners[m.Owner] = true
		given[[2]string{m.Owner, m.Name}] = true
	}
	out := []AppliedMigration{}
	for _, r := range recorded {
		if r.judged() && owners[r.Owner] && !given[[2]string{r.Owner, r.Name}] {
			out = append(out, r)
		}
	}
	return out
}

// rowNames is each row as "owner/name", in order.
func rowNames(rs []AppliedMigration) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Owner+"/"+r.Name)
	}
	return out
}

// Apply runs each migration the ledger has not recorded, in the order given,
// and records it; it returns the names it applied as "owner/name". It is
// serialized by the ledger's lock, so a second process running Apply at the
// same time waits and then finds the work done.
//
// How long the lock is held depends on the Locker. A plain Locker (a session
// lock, MySQLNamedLock, TableLock) is taken first and held throughout. A
// TxLocker (PostgresXactLock, EngineLock's lock on Postgres) is taken at the
// start of each transaction instead: one that creates and reads the ledger,
// then one per pending migration that reads the ledger again, skips the
// migration if another process recorded it meanwhile, and otherwise runs its
// statements and its ledger row; the lock ends with each commit or rollback,
// on the server connection that took it, which is what keeps it working
// behind a connection pooler in transaction mode. Each migration still
// commits on its own, as before: a failure keeps the migrations before it
// applied. A migration with a statement that must run outside a transaction
// (Postgres's CONCURRENTLY forms) cannot be covered by a transaction's lock,
// so for that migration alone the TxLocker's Lock and Unlock hold it on the
// pinned connection, a session lock for PostgresXactLock; see
// docs/connection-poolers.md for running such a migration behind a pooler.
//
// A migration already recorded with the same checksum is skipped; one
// recorded with another fails with ErrChecksumMismatch and nothing after it
// runs. The ledger row is the last statement of the migration's script, so on
// Postgres and SQLite, where DDL is transactional, the row and the change
// commit together when the script's last statements are transactional; on
// MySQL, which commits every DDL statement implicitly, a failure part-way
// leaves the change without its row, and the next Apply runs the migration
// again, which is why a MySQL migration should be safe to repeat.
//
// From a Ledger made with RefuseUnknown, a recorded migration it was not
// given, under an owner it was given, fails with ErrUnknownMigration before
// anything runs.
//
// On SQLite every transaction begins IMMEDIATE, so two deploys on one file
// wait for each other instead of one failing with SQLITE_BUSY; see
// ledger_sqlite.go for the two refusals that used to escape.
func (l Ledger) Apply(ctx context.Context, conn *sql.Conn, ms ...Migration) (applied []string, err error) {
	if err := validate(ms); err != nil {
		return nil, err
	}
	if l, err = l.at(ctx, conn); err != nil {
		return nil, err
	}
	if tl, ok := l.lock.(TxLocker); ok {
		return l.applyTx(ctx, conn, tl, ms)
	}
	err = l.locked(ctx, conn, ms, func(done map[[2]string]string, begin beginner) error {
		for _, m := range ms {
			sum := Checksum(m.Script)
			if prev, ok := done[[2]string{m.Owner, m.Name}]; ok {
				if prev != sum {
					return fmt.Errorf("%w: %s/%s", ErrChecksumMismatch, m.Owner, m.Name)
				}
				continue
			}
			script, err := l.withRecord(m, sum, l.now())
			if err != nil {
				return err
			}
			if err := execute(ctx, conn, script, begin); err != nil {
				return fmt.Errorf("migrate: %s/%s: %w", m.Owner, m.Name, err)
			}
			applied = append(applied, m.Owner+"/"+m.Name)
		}
		return nil
	})
	return applied, err
}

// validate refuses, before anything touches a database, a migration with no
// owner, name or script, or a name given twice.
func validate(ms []Migration) error {
	seen := map[[2]string]bool{}
	for _, m := range ms {
		k := [2]string{m.Owner, m.Name}
		if m.Owner == "" || m.Name == "" || len(m.Script) == 0 || seen[k] {
			return fmt.Errorf("%w: %q/%q", ErrBadMigration, m.Owner, m.Name)
		}
		for _, c := range m.drops {
			if c.Name == "" || c.Table.Name == "" {
				return fmt.Errorf("%w: %q/%q: OnlyDrops names a constraint with no name or no table (table %q, constraint %q)", ErrBadMigration, m.Owner, m.Name, c.Table.Name, c.Name)
			}
		}
		seen[k] = true
	}
	return nil
}

// locked is what Apply and Adopt share under a plain Locker (one held for the
// whole run; a TxLocker goes through ledger_txlock.go), so the two serialize
// on one lock and judge the ledger by one rule: it validates ms, takes the lock, creates the
// ledger table if needed, reads every row, applies RefuseUnknown, and hands
// fn the recorded checksums by owner and name, with the transaction opener
// for the engine. The lock is released whatever fn returns.
func (l Ledger) locked(ctx context.Context, conn *sql.Conn, ms []Migration, fn func(done map[[2]string]string, begin beginner) error) (err error) {
	if err := validate(ms); err != nil {
		return err
	}
	if l.dialect == nil {
		return fmt.Errorf("%w: a zero Ledger; use NewLedger", ErrNoLedgerDialect)
	}
	create, err := l.createLedger()
	if err != nil {
		return err
	}
	if err := l.lock.Lock(ctx, conn); err != nil {
		return err
	}
	defer func() {
		// The unlock runs on a fresh context: one that ended is why an
		// error is being returned, and the lock must still be released.
		if uerr := l.lock.Unlock(context.WithoutCancel(ctx), conn); uerr != nil && err == nil {
			err = uerr
		}
	}()
	begin := l.beginner()
	if err := execute(ctx, conn, create, begin); err != nil {
		return err
	}
	done, err := l.judge(ctx, conn, ms)
	if err != nil {
		return err
	}
	return fn(done, begin)
}

// withRecord is m's script followed by the statement recording it: what Apply
// executes for one migration and what Script emits for it, built here once so
// the two cannot differ.
func (l Ledger) withRecord(m Migration, sum string, at time.Time) (ddl.Script, error) {
	row, err := l.record(m, sum, at)
	if err != nil {
		return nil, err
	}
	return append(append(ddl.Script{}, m.Script...), row), nil
}

// ApplyDB pins one connection from db and runs Apply on it. On SQLite an
// open refused because another connection is converting the file to WAL is
// waited out, as Apply waits out the write lock.
func (l Ledger) ApplyDB(ctx context.Context, db *sql.DB, ms ...Migration) ([]string, error) {
	conn, err := l.pinConn(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return l.Apply(ctx, conn, ms...)
}

// EngineLock is the default lock of each engine, named key: on Postgres the
// transaction-level advisory lock (PostgresXactLock), which works directly
// and behind a connection pooler in transaction mode; on MySQL a named lock;
// and TableLock on SQLite, which has neither. Two ledgers with the same key
// serialize, and ones with different keys do not. It is NewLock with only a
// name; NewLock chooses another kind, a wait, or a Locker of the caller's.
//
// Up to contrib/migrate v0.1.4 it returned the session-level
// PostgresAdvisoryLock on Postgres, which a transaction-mode pooler can leave
// held for ever (docs/connection-poolers.md); LockSession still gives it.
func EngineLock(d render.Dialect, key string) Locker {
	return engineLock(d, LockTransaction, key, 0)
}

// PostgresAdvisoryLock is pg_advisory_lock: a session-level lock, held by the
// server session that took it until it is unlocked or the session ends, so a
// crashed deploy never leaves it held on a direct connection. Behind a
// connection pooler in transaction mode it is unsafe: the lock and the unlock
// can run on two different server connections, and the lock then stays held
// by a pooled connection nobody owns. Use PostgresXactLock there; this one is
// LockSession, for a caller on a direct connection that wants the lock held
// across the whole run.
type PostgresAdvisoryLock struct {
	Key int64
	// Wait is how long Lock waits for another holder: zero waits until ctx
	// ends, a positive duration gives up after it with ErrLocked, and
	// LockNoWait tries once.
	Wait time.Duration
}

// Lock waits for the lock as Wait says, trying pg_try_advisory_lock with no
// transaction open rather than blocking in pg_advisory_lock, so a waiting
// process holds no snapshot that the holder's CREATE INDEX CONCURRENTLY would
// wait for; a cancelled ctx ends the wait.
func (p PostgresAdvisoryLock) Lock(ctx context.Context, conn *sql.Conn) error {
	return pgSessionLock(ctx, conn, p.Key, p.Wait)
}

// Unlock releases it.
func (p PostgresAdvisoryLock) Unlock(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", p.Key)
	return err
}

// MySQLNamedLock is GET_LOCK: a named lock the server releases if the
// session ends. MySQL has no transaction-level lock, so it is MySQL's lock
// for every kind but LockNone, held on the pinned connection for the whole
// run, as it always was. MySQL takes its wait in whole seconds, so the wait
// is Wait, or ctx's remaining time, rounded up, or DefaultLockWait when
// neither is set.
//
// GET_LOCK's names are the server's, not a database's: two databases on one
// server that take the same name exclude each other. PerDatabase makes the
// name the connection's database's own, which is what Auto's default lock is
// when the ledger has no LedgerConfig.Schema and so lives in whatever
// database the connection is in.
type MySQLNamedLock struct {
	Name string
	// Wait is how long Lock waits for another holder: zero uses ctx's
	// deadline or DefaultLockWait, a positive duration waits that long (or
	// until ctx's earlier deadline), and LockNoWait tries once.
	Wait time.Duration
	// PerDatabase qualifies Name by the connection's database, read with
	// DATABASE() each time the lock is taken or released, so runs in two
	// databases of one server take two locks and runs in one database
	// still take one. The name taken is Name's first 47 characters, "@" and
	// the first 16 hex digits of SHA-256(Name, a zero byte, the database),
	// 64 characters at most, the longest GET_LOCK takes; in SQL,
	// CONCAT(LEFT(name, 47), '@', LEFT(SHA2(CONCAT(name, CHAR(0),
	// DATABASE()), 256), 16)). A connection with no database hashes an
	// empty name. A migration that changes the connection's database with
	// USE would release another name than it took, and the unqualified
	// ledger table would move with it, so it must not.
	PerDatabase bool
}

// DefaultLockWait is how long a lock waits when ctx has no deadline.
const DefaultLockWait = 60 * time.Second

// mysqlLockNameMax is the longest name GET_LOCK takes, in characters: MySQL
// 8.4 refuses a longer one with error 4163 when the lock is taken.
const mysqlLockNameMax = 64

// mysqlLockHash is how many hex digits of the hash a PerDatabase name keeps:
// 64 bits, so two databases of one server meet on one name only by a
// collision no server holds enough databases to make likely.
const mysqlLockHash = 16

// perDatabaseLockName is the GET_LOCK name of name in database db, as
// MySQLNamedLock.PerDatabase describes it.
func perDatabaseLockName(name, db string) string {
	sum := sha256.Sum256([]byte(name + "\x00" + db))
	prefix := []rune(name)
	if keep := mysqlLockNameMax - 1 - mysqlLockHash; len(prefix) > keep {
		prefix = prefix[:keep]
	}
	return string(prefix) + "@" + hex.EncodeToString(sum[:])[:mysqlLockHash]
}

// name is the GET_LOCK name the lock takes on conn: Name, or under
// PerDatabase Name qualified by the connection's database.
func (m MySQLNamedLock) name(ctx context.Context, conn *sql.Conn) (string, error) {
	if !m.PerDatabase {
		return m.Name, nil
	}
	var db sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&db); err != nil {
		return "", fmt.Errorf("migrate: lock %s: the connection's database: %w", m.Name, err)
	}
	return perDatabaseLockName(m.Name, db.String), nil
}

// Lock waits for the lock and fails with ErrLocked when the wait runs out.
func (m MySQLNamedLock) Lock(ctx context.Context, conn *sql.Conn) error {
	name, err := m.name(ctx, conn)
	if err != nil {
		return err
	}
	wait := DefaultLockWait
	if m.Wait != 0 {
		wait = max(m.Wait, 0)
	}
	if dl, ok := ctx.Deadline(); ok && (m.Wait == 0 || time.Until(dl) < wait) {
		wait = time.Until(dl)
	}
	secs := int64((wait + time.Second - 1) / time.Second)
	secs = max(secs, 0)
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, secs).Scan(&got); err != nil {
		return err
	}
	if !got.Valid || got.Int64 != 1 {
		return fmt.Errorf("%w: %s", ErrLocked, name)
	}
	return nil
}

// Unlock releases it.
func (m MySQLNamedLock) Unlock(ctx context.Context, conn *sql.Conn) error {
	name, err := m.name(ctx, conn)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "SELECT RELEASE_LOCK(?)", name)
	return err
}

// TableLock is a lock held as the one row of a table, for an engine with no
// session lock, SQLite. While another connection holds SQLite's write lock the
// row's INSERT is refused outright, SQLITE_BUSY rather than a duplicate key,
// and that is treated as the lock being held: the wait continues until ctx
// ends or, with no deadline, until StaleAfter has passed. A row older than StaleAfter is taken to be a crashed
// holder's and is replaced, which a session lock never needs, so pick
// StaleAfter longer than any migration takes. It works on any engine; the
// session locks are better where they exist.
type TableLock struct {
	Dialect    render.Dialect
	Table      string
	StaleAfter time.Duration
	// Holder names this process in the row; empty uses a random value.
	Holder string
	// Wait is how long Lock waits for a fresh row of another holder: zero
	// waits until ctx ends (or, with no deadline, StaleAfter), a positive
	// duration gives up after it with ErrLocked, and LockNoWait tries once.
	Wait time.Duration
}

// DefaultStaleAfter is how old a TableLock row must be to be taken over.
const DefaultStaleAfter = 15 * time.Minute

// lockPoll is how often a waiting TableLock tries again, and the first pause
// of a waiting Postgres advisory lock (retryLock).
const lockPoll = 50 * time.Millisecond

func (t TableLock) holder() string {
	if t.Holder != "" {
		return t.Holder
	}
	return "sqlb-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// Lock inserts the lock row, waiting while another holder's fresh row is
// there, and fails with ErrLocked when ctx ends first.
func (t TableLock) Lock(ctx context.Context, conn *sql.Conn) error {
	d := t.Dialect
	tbl := d.QuoteIdent(t.Table)
	create := "CREATE TABLE IF NOT EXISTS " + tbl + " (id INTEGER NOT NULL PRIMARY KEY, holder TEXT NOT NULL, taken_at BIGINT NOT NULL)"
	me := t.holder()
	stale := t.StaleAfter
	if stale <= 0 {
		stale = DefaultStaleAfter
	}
	start := time.Now()
	created := false
	wait := func() error {
		if t.Wait != 0 && time.Since(start) >= max(t.Wait, 0) {
			return fmt.Errorf("%w: %s still held after %s", ErrLocked, t.Table, max(t.Wait, 0))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
		case <-time.After(lockPoll):
			return nil
		}
	}
	for {
		// Creating the table is a write too, refused like the INSERT while
		// another connection holds SQLite's write lock.
		if !created {
			if _, err := conn.ExecContext(ctx, create); err != nil {
				if time.Since(start) > stale {
					return fmt.Errorf("migrate: lock %s: create: %w", t.Table, err)
				}
				if werr := wait(); werr != nil {
					return werr
				}
				continue
			}
			created = true
		}
		now := time.Now().UnixNano()
		_, err := conn.ExecContext(ctx, "INSERT INTO "+tbl+" (id, holder, taken_at) VALUES (1, "+d.Placeholder(1)+", "+d.Placeholder(2)+")", me, now)
		if err == nil {
			return nil
		}
		// The row exists: take it over if it is stale.
		res, derr := conn.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE id = 1 AND taken_at < "+d.Placeholder(1), now-stale.Nanoseconds())
		switch {
		case derr != nil:
			// The database refused both statements, which on SQLite is
			// another connection holding the write lock while it migrates:
			// wait for it. An error that lasts longer than a lock may be
			// held is not contention, and is returned rather than retried
			// for ever.
			if time.Since(start) > stale {
				return fmt.Errorf("migrate: lock %s: %w", t.Table, derr)
			}
		default:
			if n, _ := res.RowsAffected(); n > 0 {
				continue
			}
		}
		if werr := wait(); werr != nil {
			return werr
		}
	}
}

// Unlock deletes the lock row. A waiting TableLock writes to the same table
// while it polls, and SQLite refuses a write while another connection's is in
// progress, so the delete is retried through that contention, for as long as
// StaleAfter at most; a failed first attempt was what the race detector
// showed, leaving the lock held until it went stale.
func (t TableLock) Unlock(ctx context.Context, conn *sql.Conn) error {
	stale := t.StaleAfter
	if stale <= 0 {
		stale = DefaultStaleAfter
	}
	start := time.Now()
	for {
		_, err := conn.ExecContext(ctx, "DELETE FROM "+t.Dialect.QuoteIdent(t.Table)+" WHERE id = 1")
		if err == nil {
			return nil
		}
		if time.Since(start) > stale {
			return fmt.Errorf("migrate: unlock %s: %w", t.Table, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("migrate: unlock %s: %w", t.Table, err)
		case <-time.After(lockPoll):
		}
	}
}
