package migrate

import (
	"context"
	"errors"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
)

// A change is one step the migrator takes to bring an owner's tables to their
// definitions: a table created, a column added, an index built. Each change
// is applied on its own, in a transaction of its own with its ledger row where
// the engine allows it, so a failure undoes only that change and every change
// before it stays applied and recorded; the next start continues from there.
// One transaction for a whole plan was measured not to hold: SQLite ignores
// PRAGMA foreign_keys inside one, and a Postgres NOT VALID constraint
// validated in the same transaction keeps the table locked throughout.

// change is one step of a plan, as the runner applies it.
type change struct {
	// owner is the contribution the change belongs to, and the owner of its
	// ledger row.
	owner string
	// kind is the kind of row the change records: RowChange for a change the
	// planner made, RowMigration for a hand-written migration, RowStatement
	// for a Once or OnChange statement, RowStep for a Go step, RowState for
	// an owner's state written after its last change, RowExtension for an
	// extension the application declares. Every change sets it.
	kind RowKind
	// changeKind is what a RowChange or RowExtension change does to the
	// database, the planner's kind; zero for a row the planner did not plan,
	// a state row.
	changeKind ChangeKind
	// path names the object the change is about, in the canonical
	// encoding's form (table "widgets" column "note"). It names the change in
	// an error and starts the row's detail.
	path string
	// table is the relation the change locks, as Postgres resolves it,
	// quoted and qualified: what a lock_timeout error asks pg_locks about to
	// name the sessions holding it. Empty names no blockers.
	table string
	// effect is what the change does to code that does not know it.
	effect Effect
	// generation is the owner's generation the change is applied under.
	generation int64
	// detail says what the change does, in one line, after its path.
	detail string
	// script is the change's statements, run in order.
	script ddl.Script
	// check, when set, runs before the statements and refuses the change by
	// returning an error: a unique index on a column holding duplicates, a
	// narrowing over values that do not fit. It runs where the statements do,
	// so what it read is what they change.
	check checks
	// rewrites is true when the engine rewrites the whole table to make
	// the change, holding its strongest lock throughout, which a plan says
	// beside the change; detail says why.
	rewrites bool
	// rebuild is set for a SQLite table rebuild, which the runner applies
	// its own way (runner_sqlite.go); nil for every other change.
	rebuild *rebuildSpec
	// state is a RowState change's canonical encoding of the owner's
	// definitions, written to the row's state column and checksummed for
	// its checksum; empty for every other kind.
	state string
	// name is the author's name a row of the kinds named by their author is
	// named by: a RowMigration change's hand-written migration, whose row is
	// named as Ledger.Apply names it, a RowStatement or RowStep change's
	// statement, whose row is statement/<name> or step/<name>/<version>, and
	// a RowExtension change's extension, whose row is extension/<name>.
	// Empty for every other kind.
	name string
	// leavesTables is true for a hand-written migration that said
	// (Migration.OnlyDrops) it changes nothing the definitions declare but
	// for dropping the constraints at the paths drops; only a versioned diff
	// reads either.
	leavesTables bool
	drops        []string
	// version is a RowStep change's version, which names its row and is its
	// checksum; zero for every other kind.
	version int
	// step runs after the script, where the script runs: a RowStep change's
	// Go function, a created extension's check that its version is not
	// below the declared one, or a SQLite drop's check that every view still
	// prepares, each of which fails the change; nil for every other kind.
	step StepFunc
	// checkViews is true when step is viewsPrepare, a SQLite drop's check
	// that every view still prepares: what a versioned file records in
	// place of the function.
	checkViews bool
	// moved, when set, reports, under the change's locks, that the database
	// already is what the change would make it though the ledger stands where
	// the plan read it: an extension, which the database has one of and a run
	// on another ledger may have created or dropped since. The runner then
	// changes nothing and the owner is planned again.
	moved func(ctx context.Context, q sqlb.DBTX) (bool, error)
	// replaces is true for an OnChange statement that ran before and runs
	// again, and for an extension created before and dropped since: its row
	// exists, and is updated rather than inserted, since the row is named by
	// the statement or the extension and the primary key holds one per name.
	replaces bool
	// doneBy is the hand-written migration that already did a Once
	// statement's work, which the ledger records: the change runs nothing
	// and records the statement's row, checksummed over text, so the
	// statement never runs. Empty for every other change.
	doneBy string
	// text is a doneBy change's statement text on the run's engine, which
	// its row is checksummed over though it does not run; nil for every
	// other change.
	text ddl.Script
	// file is the versioned file the change is an operation of, whose row
	// the runner writes beside the change's own; nil in auto mode.
	file *fileProgress
	// rows is true when the change only writes rows, a Go step or a
	// statement of Write scripts. MySQL runs every other change alone,
	// because it commits DDL implicitly, but such a change it rolls back, so
	// there it runs in one transaction with its row as on the other engines.
	rows bool
}

// recordOnly reports whether the change writes only its ledger row: a Once
// statement whose work a hand-written migration already did (doneBy), which
// the run records without running, and a table's move to the owner
// (ChangeMoveTable). Such a change leaves the schema and the
// data as they are, so like the state row and an adoption it is ledger
// bookkeeping rather than something the database lacks: Auto writes it and
// lists it in Result.Applied, but no read-only answer counts it as pending
// (ownerPlan.pending, OwnerStatus.Recording). The runner checksums a
// statement's row by the same test, so the two cannot disagree on which
// statement it is; a move's row is a change row over its empty script.
func (c change) recordOnly() bool { return c.doneBy != "" || c.changeKind == ChangeMoveTable }

// rowDetail is the change in one line for the ledger's detail column, which
// starts with the object's path.
func (c change) rowDetail() string {
	if c.detail == "" {
		return c.path
	}
	return c.path + ": " + c.detail
}

// fingerprint is where the ledger stands: the last seq, zero when no row has
// one, and how many rows it holds. A plan is made against one; the runner
// reads it again under the lock before each change and applies the change
// only when nothing moved. The count is what notices a row written without a
// seq, which every Ledger.Apply of an earlier release writes, so a hand-written
// migration another process recorded meanwhile makes the plan stale too.
type fingerprint struct {
	seq, count int64
}

// outcome is what applying one change came to when it did not fail.
type outcome uint8

const (
	// applied is a change run and recorded.
	applied outcome = iota + 1
	// replan is a change not run, because the ledger moved since the plan:
	// another process recorded something, so the plan may be stale and the
	// owner is planned again.
	replan
)

// DefaultLockTimeout is a change's lock_timeout when Config.LockTimeout is
// zero: long enough for a lock held by an ordinary short transaction, short
// enough that a change stuck behind a long one does not stall the table for
// everyone queued behind it.
const DefaultLockTimeout = 5 * time.Second

// The change runner's errors.
var (
	// ErrLockTimeout is a change that waited past Config.LockTimeout for a
	// lock on a table it changes. It is rolled back; the error names the
	// sessions that held the table when it gave up, read best effort after
	// the rollback. Nothing retries it: running again later, when the
	// blocking transaction has ended, is the caller's decision.
	ErrLockTimeout = errors.New("migrate: a change waited too long for a table's lock")
	// ErrPoolerNeedsDirect is a Postgres change that cannot run in a
	// transaction, CREATE INDEX CONCURRENTLY, with no Config.Direct and a
	// transaction-level migration lock: the lock that covers it is a session
	// lock, which a transaction pooler can leave held, so it needs a
	// connection that reaches Postgres directly. A planned change is refused
	// in the plan, so none of its owner's changes run, and the refusal is
	// also ErrRefused.
	ErrPoolerNeedsDirect = errors.New("migrate: a change that cannot run in a transaction needs Config.Direct, a connection without a transaction pooler")
	// ErrLedgerUnsettled is a change planned over and over from a ledger that
	// does not move, and that stood elsewhere each time the change was to
	// run: what the run reads in its plan and in the change's transaction are
	// not one table, as behind a pooler whose server connections have
	// different search_paths. Every change before it is applied and recorded.
	// LedgerConfig.Schema names the ledger's schema for every connection.
	ErrLedgerUnsettled = errors.New("migrate: the ledger a plan is made from is not the one its change finds; name its schema with LedgerConfig.Schema, or run on a direct connection")
)
