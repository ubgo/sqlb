package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Auto mode is one call an application makes before it serves: every
// library's contribution, compared with the live database and brought to its
// definitions, owner by owner, one change at a time, each change recorded in
// the ledger with the transaction that made it. The run, top to bottom (spec
// 8.2):
//
//  1. Validate every contribution, before any connection is used.
//  2. Bring the ledger table to its current shape (not under DryRun).
//  3. Create the extensions the application declares and the database
//     lacks, and refuse one it has in another schema or below its version
//     (extension.go), before any owner, whose tables may use them.
//  4. For each owner, in foreign-key order, plan from what the ledger and the
//     catalogue say now: judge the release's generation against the
//     ledger's (an older release reports what differs and changes nothing),
//     then list the hand-written migrations still to run, then read the
//     owner's tables from the catalogue, ask the engine what text cannot
//     judge, and diff; then list the owner's statements and steps the
//     ledger does not record as run with their current text. On Postgres
//     all of it is read in one REPEATABLE READ transaction, rolled back, so
//     the plan is the database at one moment even while another process
//     changes it (session.snapshot).
//  5. Apply the plan's changes one at a time through the change runner. The
//     runner reads the ledger again under the lock before each change and
//     runs nothing when another process recorded a row since the plan was
//     made; the owner is then planned again, and finds less or nothing to
//     do. After hand-written migrations ran the owner is planned again too,
//     so the definitions are compared with what the migrations made, and
//     after its renames ran, so they are compared with the catalogue as
//     the engine prints it once renamed (plan_rename.go). The statements
//     and steps run after the definitions' changes, in the order written,
//     each a change of its own.
//  6. Write the owner's state row last, when its definitions or its
//     generation moved, so a run that stops part-way leaves the previous
//     state recorded and the next run still sees every difference.
//  7. Once every owner is done, drop what the owners retired and the database
//     still has, under Config.AllowDrop or where the retirement says
//     Always, planned from one snapshot again and applied a change at a
//     time (drop.go); an owner this release is older for drops nothing.
//
// An owner with old ledgers in Config.Legacy is planned with the rows they
// would adopt counted as baseline already, and Auto adopts them, under the
// lock, before step 5, then plans the owner again.
//
// PlanDB, Check and Inspect make the same plan and run nothing: no lock, no
// ledger upgrade, no row, no adoption. They plan every owner from one
// snapshot.

// Config is how a run reaches the database and what it may do there. Its
// zero value is the default apart from Dialect, which a run needs: the
// ledger sqlb_migrations under a lock of the same name (on MySQL, the
// connection's database's own), no direct connection,
// a lock_timeout of DefaultLockTimeout, NewerRefuseBreaking, changes applied,
// nothing reported and time.Now as the clock. Auto, PlanDB, Check and Inspect
// take the same Config, so a plan is made exactly as the run would make it.
type Config struct {
	// Dialect is the database's dialect, Postgres, SQLite or MySQL.
	// Validation refuses a table written for another, because its defaults
	// and predicates are text in its own dialect and would be compared and
	// recorded under the wrong engine, and refuses a run with any other
	// engine, which has no ledger.
	Dialect render.Dialect
	// Ledger is the ledger table and its lock; the zero value is
	// DefaultLedgerTable under the engine's default lock named after it.
	Ledger LedgerConfig
	// Legacy is the application's old ledgers, those its numbered
	// migrations were recorded in, named once here for every call. Every row
	// one of them would adopt counts as a baseline row of its owner, so
	// Inspect, PlanDB and Check, run before anything was adopted, judge the
	// owner as Auto will once it has: a migration the release no longer
	// lists is history, not a newer release, and one it still lists is
	// applied. They write nothing; OwnerStatus.Adopting lists what would be
	// adopted. Auto adopts it for each owner before it changes anything
	// else for that owner, and AdoptLedger adopts it alone. Each entry must
	// name the owner of a contribution, since rows recorded under an owner
	// no run judges were adopted for nothing. Keep an entry while any
	// database may still hold rows it has not adopted: once adopted it costs
	// one read per plan and writes nothing.
	Legacy []LegacyLedger
	// NoHistory says the application's databases never ran a numbered
	// release of any owner: every install was made by auto mode. A library
	// whose contribution marks its data steps DoneBy or IsMigration (their
	// work was a numbered migration's, for databases its numbered releases
	// made) then needs no Legacy entry for the names to be accepted, and
	// each such statement runs once like any other, since no ledger can
	// record its migration. An application that drops every Legacy entry
	// sets it; validation refuses it beside a Legacy entry, which would
	// mean the history exists.
	NoHistory bool
	// Extensions is every extension the database needs, each declared once
	// with its schema and lowest version; a contribution only names the ones
	// it needs (Contribution.Requires), which must be declared here. Before
	// any owner a run creates each one the database lacks, recorded under
	// the ledger owner "app", and refuses to start while the database has
	// one in another schema than declared or below AtLeast; a role that may
	// not create one stops the run with ErrExtensionPrivilege. A run never
	// drops an extension; Prune with Pruning.DropExtensions drops one a run
	// created that this list no longer declares, once an operator confirmed
	// it. Postgres only: on SQLite and MySQL a declared
	// extension is refused with ErrNotInPhase1.
	Extensions []Extension
	// Direct is a pool that reaches Postgres without a transaction pooler.
	// A Postgres change with a statement that cannot run in a transaction,
	// CREATE INDEX CONCURRENTLY, runs on one of its connections under the
	// session form of the migration lock, which a transaction pooler could
	// leave held on a server connection nobody owns. Without it such a change
	// is refused with ErrPoolerNeedsDirect, in the plan before any of its
	// owner's changes run (a hand-written migration, before it runs), unless
	// the ledger's lock is a plain Locker held on the run's own connection
	// (LockSession), which the caller already declared direct. An application that connects to
	// Postgres directly passes its own pool. Other engines do not read it.
	Direct *sql.DB
	// LockTimeout bounds how long each Postgres change waits for a lock on a
	// table it changes, set as lock_timeout after the migration lock is taken
	// and only for that change; zero or negative is DefaultLockTimeout. A
	// change that waits longer fails fast with ErrLockTimeout, rather than
	// queueing every other query on the table behind its own wait.
	LockTimeout time.Duration
	// AllowTypeChange lets a Postgres run change a column's type in a way
	// that is not a widening: a narrowing, varchar(40) to varchar(20), or a
	// conversion, text to integer. Each such change first locks the table,
	// then refuses with ErrValueDoesNotConvert, naming a value, unless every
	// value the column holds converts, and converts through the values' text
	// as that check did; it is breaking, so an older release refuses to
	// start on it. Without it such a change is refused when planned. A
	// widening (a longer varchar, varchar to text, a wider integer, a numeric
	// of greater precision) needs no allowance, because no value can fail it.
	AllowTypeChange bool
	// AllowDrop lets a run drop the objects a contribution retired
	// (Contribution.Retired) that the database still has: on Postgres,
	// after every owner's other changes, constraints first, then indexes,
	// columns and tables, a table only after the retired tables that
	// reference it. Each drop is breaking, never cascades, and is refused,
	// with every drop of the run, while an object it does not drop depends
	// on what it drops: a view, an index, a check or a foreign key, each
	// named. Without it a retired object the database still has is reported
	// and left in place, but for an index or a constraint retired Always,
	// which holds no data and is dropped either way. An object no contribution retired is never dropped,
	// whatever this says.
	AllowDrop bool
	// Newer is what the run does at an owner for which the database is newer
	// than this release; the zero value is NewerRefuseBreaking. A value
	// outside the three policies is refused before anything is read.
	Newer NewerPolicy
	// DryRun makes Auto plan and report without changing anything: it takes
	// no lock and does not create or upgrade the ledger table, so it runs on
	// a database that has never been migrated and on a read-only role.
	// Result.Applied stays empty; Report says what would run.
	DryRun bool
	// Report receives one line per change applied (or, under DryRun, per
	// change that would be), per legacy row adopted (or that would be), per
	// finding, per owner this release is older for, and one when the run
	// ends. Nil reports nothing. PlanDB, Check and Inspect return what they
	// found and report nothing.
	Report *slog.Logger
	// Clock is the time a ledger row records as applied_at; nil is
	// time.Now. A test passes a fixed clock to compare rows byte for byte.
	Clock func() time.Time
}

// LedgerConfig is the ledger table a run records into and the lock that
// serialises runs on it. An application has one, set once in Config; a
// library never chooses a ledger of its own, it only returns its
// contribution. The lock's name defaults to the table's, schema-qualified
// when Schema is set, so two runs on one ledger exclude each other and runs
// on different ledgers do not. On MySQL, whose lock names are the server's,
// a ledger with no Schema is in the connection's database, and the default
// lock is that database's own (MySQLNamedLock.PerDatabase), so two
// databases on one server never wait on each other. An application moving
// from its own Ledger
// sets Lock.Name to the key that Ledger was locked by, so the release that
// still runs Ledger.Apply and the one that runs Auto exclude each other
// during the switch.
type LedgerConfig struct {
	// Table is the ledger table's name, a bare name; empty is
	// DefaultLedgerTable.
	Table string
	// Schema is the schema the ledger table lives in: on Postgres a schema,
	// on MySQL a database. Empty is where an unqualified name resolves, the
	// search path on Postgres and the connection's database on MySQL. It is
	// what lets an application whose tables live in a schema of their own
	// keep the ledger beside them, so the run's role needs CREATE on that
	// schema only. The schema must exist; a run creates the table in it, not
	// the schema. Set, the default lock name is "<Schema>.<Table>", so a
	// ledger in one schema never waits on a ledger of the same name in
	// another. SQLite has no schemas (an attached database is a property of
	// one connection, and a run opens connections of its own), so a Schema
	// on SQLite is refused before anything is read.
	Schema string
	// Lock is the ledger's lock, as NewLock builds it; a zero Name is the
	// table's name, qualified by Schema or, with none, by where the
	// connection puts the table: on Postgres the connection's schema
	// (current_schema()), so tenants with a schema each never wait for each
	// other, with the bare name taken beside it, shared, to exclude the
	// releases up to v0.1.40, which take it alone; on MySQL the connection's
	// database, as MySQLNamedLock.PerDatabase says. A zero Kind is
	// LockTransaction. A Name given is taken as it is.
	Lock LockConfig
}

// ErrRefused is a plan a run will not apply: a difference no change may make
// safely (a NOT NULL column with no default, an object adopted with another
// shape), or one this release or this engine does not make. The error names
// the owner and every refusal with what to do; nothing of that owner's plan
// ran, and nothing of the run did when the refusal was known before its first
// change; else every owner before it is applied and recorded. Its pending
// hand-written migrations run first and the refusals are judged after them,
// so those may have run. A refusal of a
// change the engine does not make in phase 1 is also ErrNotInPhase1.
var ErrRefused = errors.New("migrate: the plan was refused")

// ErrPending is Check finding a database that is behind this release's
// definitions: the plan is not empty. The error lists the changes, as
// Changes.Text prints them.
var ErrPending = errors.New("migrate: the database is behind this release's definitions")

// ErrInvalid is a call refused for what it was given, before it reads the
// database: a contribution validation refuses, a Config.Legacy or
// Config.Extensions entry that cannot be used, a NewerPolicy outside the
// three, a nil *sql.DB. Nothing was read or changed; the code, not the
// database, must change. Every such refusal keeps its own message and is
// also ErrInvalid, so a caller that only tells "fix the code" from "fix the
// database" (a command line's exit code) needs this one sentinel. The
// exported sentinels for the same kind of mistake, ErrBadMigration,
// ErrBadLock, ErrOwnerCycle and ErrNoLedgerDialect, are their own.
var ErrInvalid = errors.New("migrate: refused for what the call was given")

// invalid is a sentinel of its own that is also ErrInvalid: it keeps its
// message, and errors.Is finds both it and ErrInvalid.
type invalid string

// Error is the sentinel's own message.
func (e invalid) Error() string { return string(e) }

// Unwrap makes the sentinel ErrInvalid.
func (invalid) Unwrap() error { return ErrInvalid }

// errLedgerSchemaSQLite is a LedgerConfig.Schema on SQLite, which has no
// schemas a run could keep its ledger in.
var errLedgerSchemaSQLite error = invalid("migrate: LedgerConfig.Schema is for Postgres and MySQL; SQLite has no schemas, so leave it empty there")

// errNoDatabase is a run given a nil *sql.DB.
var errNoDatabase error = invalid("migrate: a run needs a database, and the *sql.DB is nil")

// Auto brings the database to every contribution's definitions: the ledger
// table brought to its shape, then each owner, in foreign-key order, planned
// and applied one change at a time, each change in a transaction of its own
// with its ledger row where the engine allows it, and the owner's state
// recorded last; an owner with entries in Config.Legacy has their rows
// adopted first. Under Config.AllowDrop the objects the owners retired are
// dropped last, and without it the indexes and constraints retired Always. Two processes starting together take turns change by change,
// and the second finds the work done. It returns what it applied and adopted,
// what it left in place and reported, and every owner for which this release
// is older than the database.
//
// It stops at the first owner it cannot bring to its definitions and returns
// the error with what it applied before: ErrRefused for a refused plan or a
// refused drop,
// ErrNewerDatabase or ErrUnknownMigration for a database a newer release
// migrated (under Config.Newer), ErrChecksumMismatch or a Translate's error
// for a legacy ledger that cannot be adopted, and the error of a change that
// failed, whose transaction rolled back. Every change before the failure is applied and
// recorded, and a later run continues from there; nothing is retried.
//
// Before its first change it asks what every owner's plan, the drops and every
// data check of the rows may be refused for, as the changes before them will
// leave the database, and one that refuses ends the run with nothing made. What
// the run's own code may put right waits for that code, and what cannot be
// asked beforehand is asked in its change (see ahead.go and ahead_plan.go).
//
// Under Config.DryRun it changes nothing and applies nothing, and reports
// what it would.
func Auto(ctx context.Context, db *sql.DB, cfg Config, cs ...Contribution) (Result, error) {
	s, err := open(ctx, db, cfg, cs)
	if err != nil {
		return Result{}, err
	}
	defer s.close()
	var res Result
	if cfg.DryRun {
		err = s.dryRun(ctx, &res)
	} else {
		err = s.runner.hold(ctx, func() error { return s.apply(ctx, &res) })
	}
	s.report.done(ctx, res, err)
	return res, err
}

// PlanDB is the plan Auto would apply, without applying it: the extensions
// Config.Extensions declares and the database lacks, then for each owner in
// foreign-key order, its pending hand-written migrations and then the changes
// its definitions need, then the drops the run may make, made from the
// ledger and the catalogue as they are now. It takes no lock and changes nothing, so it runs beside a live
// application and on a database that has never been migrated. A pending
// hand-written migration is listed, and the definitions are planned against
// the database as it is before the migration runs, which Auto does not do:
// Auto plans them again after the migration, so its plan may be shorter, and
// what it would refuse now stops neither, since the migration may clear it.
// An owner's renames are listed first, and its other changes are planned
// against the catalogue as it will read once they ran; Auto runs the renames
// and plans the owner again, so a check or predicate that names a renamed
// column is compared there as the engine reprints it.
// Like the state row, a Once statement Auto would record without running,
// because a hand-written migration the ledger records (or will once the
// owner's legacy ledgers are adopted) did its work (DoneBy, IsMigration), is
// not in the plan: it writes only its ledger row, so the plan of a database
// that needs nothing else is empty. OwnerStatus.Recording lists it, and Auto
// still writes it and lists it in Result.Applied.
// It returns the error Auto would stop with: ErrRefused (an extension refused
// among them), ErrNewerDatabase,
// ErrUnknownMigration or the error adopting its legacy ledgers would stop
// with, naming the owner. An owner this release is older than
// the database for has nothing in the plan.
func PlanDB(ctx context.Context, db *sql.DB, cfg Config, cs ...Contribution) (Changes, error) {
	s, err := open(ctx, db, cfg, cs)
	if err != nil {
		return nil, err
	}
	defer s.close()
	rp, err := s.plans(ctx)
	if err != nil {
		return nil, err
	}
	out := Changes{}
	for _, c := range rp.extensions.changes {
		out = append(out, c.export())
	}
	for _, p := range rp.owners {
		out = append(out, p.pending()...)
	}
	for _, c := range rp.drops.changes {
		out = append(out, c.export())
	}
	return out, nil
}

// Check is the read-only gate for a server that does not migrate: an
// application whose release job runs Auto starts its servers with Check,
// which fails with ErrPending, listing the changes, when the database is
// behind this release's definitions, and with PlanDB's error when Auto would
// refuse. A database a newer release migrated additively passes, as Auto
// would start on it. A row Auto would write and no change beside it is not
// pending: the state row, a legacy ledger's row to adopt
// (OwnerStatus.Adopting) and a statement recorded without running
// (OwnerStatus.Recording) each leave the schema and the data as they are, so
// a start-up gate run before the first Auto passes on the database the last
// numbered release migrated.
func Check(ctx context.Context, db *sql.DB, cfg Config, cs ...Contribution) error {
	changes, err := PlanDB(ctx, db, cfg, cs...)
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		return fmt.Errorf("%w: %d changes to apply:\n%s", ErrPending, len(changes), changes.Text())
	}
	return nil
}

// Inspect is how each owner stands, read-only: one OwnerStatus per
// contribution, in foreign-key order, with its generations, its ledger rows,
// what Auto would apply and every finding. When Config.Extensions declares
// any, an OwnerStatus for the ledger owner "app" comes first: its extension
// rows, the extensions Auto would create, and the refusal Auto would stop
// with before any owner. Unlike PlanDB it does not stop at
// an owner Auto would refuse; the status says why in Refusal, and the owners
// after it are inspected too. It fails only when the database cannot be read
// or a contribution is invalid.
func Inspect(ctx context.Context, db *sql.DB, cfg Config, cs ...Contribution) ([]OwnerStatus, error) {
	s, err := open(ctx, db, cfg, cs)
	if err != nil {
		return nil, err
	}
	defer s.close()
	out := make([]OwnerStatus, 0, len(s.owners)+1)
	err = s.snapshot(ctx, func(q execQuerier) error {
		ext, err := s.extensionPlan(ctx, s.live(q))
		if err != nil {
			return err
		}
		if len(s.cfg.Extensions) > 0 {
			out = append(out, ext.status())
		}
		var plans []ownerPlan
		for _, o := range s.owners {
			p, err := s.plan(ctx, s.live(q), o)
			if err != nil {
				return err
			}
			plans = append(plans, p)
			out = append(out, p.status())
		}
		if ext.stop != nil || slices.ContainsFunc(plans, func(p ownerPlan) bool { return p.stop != nil }) {
			// Auto would stop before its drops.
			return nil
		}
		drops, err := s.dropPlan(ctx, s.live(q), current(plans))
		if err != nil {
			return err
		}
		drops = drops.beside(plans)
		for i := range out {
			drops.into(&out[i])
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// session is one call's state: the validated owners in the order they are
// planned, every table and column rename their hints make, the ledger, the
// connection every read and change runs on, and the runner that applies
// changes on it.
type session struct {
	cfg    Config
	ledger Ledger
	owners []owned
	refs   references
	// claims is which owner each column and index of an extended table is
	// (claimsOf), what each owner's view of the catalogue is cut by.
	claims claims
	conn   *sql.Conn
	runner runner
	report reporter
	// ahead is what the run asked before its changes (ahead.go).
	ahead askedAhead
	// dropping is every owner the run is done with and this release is not
	// older for, whose retirements the drop phase drops.
	dropping []owned
}

// open validates cs for cfg, orders the owners by their foreign keys, builds
// the ledger Config names and pins one connection from db. Nothing has been
// read from the database when it returns an error.
func open(ctx context.Context, db *sql.DB, cfg Config, cs []Contribution) (*session, error) {
	if db == nil {
		return nil, errNoDatabase
	}
	s, err := prepare(cfg, cs)
	if err != nil {
		return nil, err
	}
	l, conn, err := s.ledger.runConn(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("migrate: a connection for the run: %w", err)
	}
	s.ledger = l
	s.conn, s.runner = conn, newRunner(s.ledger, conn, cfg)
	return s, nil
}

// prepare validates cs for cfg, orders the owners by their foreign keys and
// builds the ledger Config names: a session with no connection, which plans
// from any source and applies nothing until open pins one.
func prepare(cfg Config, cs []Contribution) (*session, error) {
	if !cfg.Newer.valid() {
		return nil, fmt.Errorf("%w: %d", errUnknownNewerPolicy, cfg.Newer)
	}
	if err := validExtensions(cfg.Dialect, cfg.Extensions); err != nil {
		return nil, err
	}
	owners, err := validateContributions(cfg, cs)
	if err != nil {
		return nil, err
	}
	for _, o := range owners {
		if err := validate(o.migrations()); err != nil {
			return nil, err
		}
	}
	if owners, err = ownerOrder(owners); err != nil {
		return nil, err
	}
	l, err := cfg.ledger()
	if err != nil {
		return nil, err
	}
	if cfg.NoHistory && len(cfg.Legacy) > 0 {
		return nil, fmt.Errorf("%w: Config.NoHistory says no numbered release ran, and Config.Legacy names %d old ledgers; drop one or the other", errBadLegacyLedger, len(cfg.Legacy))
	}
	if err := validLegacy(cfg.Legacy, l, owners); err != nil {
		return nil, err
	}
	cl, _ := claimsOf(owners)
	return &session{cfg: cfg, ledger: l, owners: owners, refs: referencesOf(owners), claims: cl, report: reporter{cfg.Report}, ahead: askedAhead{due: true}}, nil
}

// validLegacy refuses an entry of Config.Legacy AdoptLedger would refuse,
// and one whose owner no contribution in owners has.
func validLegacy(legacy []LegacyLedger, l Ledger, owners []owned) error {
	contributed := map[string]bool{}
	for _, o := range owners {
		contributed[o.c.Owner] = true
	}
	if err := validLegacyLedgers(legacy, l); err != nil {
		return err
	}
	for _, f := range legacy {
		if !contributed[f.Owner] {
			return fmt.Errorf("%w: %s: Config.Legacy names an owner no contribution has, so its rows would be adopted under an owner no run judges", errBadLegacyLedger, f.Owner)
		}
	}
	return nil
}

// close gives the run's connection back to its pool.
func (s *session) close() { _ = s.conn.Close() }

// ledger is the Ledger cfg.Ledger names, under its lock, recording time
// from cfg.Clock.
func (cfg Config) ledger() (Ledger, error) {
	table := cfg.Ledger.Table
	if table == "" {
		table = DefaultLedgerTable
	}
	schemaName := cfg.Ledger.Schema
	if schemaName != "" && render.DialectName(cfg.Dialect) == render.DialectSQLite {
		return Ledger{}, fmt.Errorf("%w: %q", errLedgerSchemaSQLite, schemaName)
	}
	lc := cfg.Ledger.Lock
	named := lc.Name != ""
	if !named {
		lc.Name = ddl.RefTableName(schemaName, table)
	}
	lock, err := NewLock(cfg.Dialect, lc)
	if err != nil {
		return Ledger{}, err
	}
	// A ledger with no schema is in the connection's database, and MySQL's
	// lock names are the server's, so the default name is that database's
	// own: two databases on one server never wait on each other's runs. A
	// name the application gave is taken as it is.
	if m, ok := lock.(MySQLNamedLock); ok && !named && schemaName == "" {
		m.PerDatabase = true
		lock = m
	}
	if lock, err = withLegacyLocks(cfg.Dialect, lock, lc.Wait, cfg.Legacy); err != nil {
		return Ledger{}, err
	}
	l, err := NewLedger(cfg.Dialect, table, lock)
	if err != nil {
		return Ledger{}, err
	}
	l.table.Schema = schemaName
	l.lockInSchema = cfg.lockFollowsSchema(lock)
	if cfg.Clock != nil {
		l = l.WithClock(cfg.Clock)
	}
	return l, nil
}

// apply is the run under the lock: the ledger brought to its shape, then the
// extensions, then each owner planned and its plan applied a change at a
// time, then the drops. A change the runner
// did not run because the ledger moved since the plan, and a hand-written
// migration that ran, send the owner back to be planned again; an owner
// whose plan has nothing left but its state row ends with that row, and one
// with nothing at all writes nothing.
func (s *session) apply(ctx context.Context, res *Result) error {
	if err := s.ledger.upgrade(ctx, s.conn); err != nil {
		return err
	}
	if err := s.applyExtensions(ctx, res); err != nil {
		return err
	}
	for i, o := range s.owners {
		// adopted is whether this run adopted the owner's legacy rows: once
		// per owner, so a row a legacy ledger gains after it is counted by
		// the plan and adopted by the next start.
		adopted := false
		// completed is whether this run completed the owner's legacy
		// ledgers: once per owner, after its changes and before its state
		// row, and the owner is planned again from the ledger it wrote.
		completed := false
		again := s.runner.replans()
	planning:
		for {
			var p ownerPlan
			err := s.snapshot(ctx, func(q execQuerier) (err error) {
				p, err = s.plan(ctx, s.live(q), o)
				return err
			})
			if err != nil {
				return err
			}
			if p.stop != nil || p.older {
				s.keep(ctx, res, p)
				if p.stop != nil {
					return p.stop
				}
				break
			}
			// Adoption comes before anything else the owner's plan holds,
			// and the owner is planned again from the adopted ledger.
			if len(p.adopting) > 0 && !adopted {
				if err := s.beforeChange(ctx, res, i, change{}); err != nil {
					return err
				}
				adopted = true
				rows, err := s.ledger.adoptInTx(ctx, s.conn, s.legacy(o), s.runner.appliedBy)
				if err != nil {
					return err
				}
				for _, a := range rows {
					res.Adopted = append(res.Adopted, a)
					s.report.adopted(ctx, a)
				}
				continue
			}
			// Hand-written migrations run first and alone, then the
			// owner's renames: the definitions are planned again once the
			// catalogue shows what they made.
			steps := p.changes
			switch {
			case len(p.migrations) > 0:
				steps = p.migrations
			case len(p.renames) > 0:
				steps = p.renames
			}
			at := p.at
			for _, c := range steps {
				if err := s.beforeChange(ctx, res, i, c); err != nil {
					return err
				}
				if c.kind == RowState && c.owner == o.c.Owner && len(p.completing) > 0 && !completed {
					completed = true
					if err := s.complete(ctx, res, o); err != nil {
						return err
					}
					continue planning
				}
				out, err := s.runner.apply(ctx, c, at)
				if err != nil {
					return err
				}
				if out == replan {
					if err := again.count(at, c); err != nil {
						return err
					}
					continue planning
				}
				at = at.after(c)
				s.ahead.ran(c)
				if c.kind != RowState {
					applied := c.export()
					res.Applied = append(res.Applied, applied)
					s.report.applied(ctx, applied)
				}
			}
			if len(p.migrations) == 0 && len(p.renames) == 0 {
				if len(p.completing) > 0 && !completed {
					// No state row this time: the definitions did not move.
					if err := s.beforeChange(ctx, res, i, change{}); err != nil {
						return err
					}
					completed = true
					if err := s.complete(ctx, res, o); err != nil {
						return err
					}
					continue
				}
				s.keep(ctx, res, p)
				s.dropping = append(s.dropping, o)
				break
			}
		}
	}
	return s.applyDrops(ctx, res, s.dropping)
}

// complete completes owner o's legacy ledgers (LegacyLedger.Complete) and
// reports each row written.
func (s *session) complete(ctx context.Context, res *Result, o owned) error {
	rows, err := s.ledger.completeInTx(ctx, s.conn, s.legacy(o), s.ledger.now(), s.runner.appliedBy)
	if err != nil {
		return err
	}
	for _, c := range rows {
		res.Completed = append(res.Completed, c)
		s.report.completed(ctx, c)
	}
	return nil
}

// dryRun is Auto under Config.DryRun: every owner planned, read-only, and
// what would run reported.
func (s *session) dryRun(ctx context.Context, res *Result) error {
	rp, err := s.plans(ctx)
	s.found(ctx, res, rp.extensions.findings)
	for _, c := range rp.extensions.changes {
		s.report.planned(ctx, c.export())
	}
	for _, p := range rp.owners {
		s.keep(ctx, res, p)
		for _, a := range p.adopting {
			s.report.wouldAdopt(ctx, a)
		}
		// Every change Auto would report as applied, a statement recorded
		// without running among them, in the order it would apply them.
		for _, c := range p.written(func(change) bool { return true }) {
			s.report.planned(ctx, c)
		}
		for _, c := range p.completing {
			s.report.wouldComplete(ctx, c.export())
		}
	}
	s.found(ctx, res, rp.drops.findings)
	for _, c := range rp.drops.changes {
		s.report.planned(ctx, c.export())
	}
	return err
}

// runPlan is a whole run planned read-only from one snapshot: the extension
// phase, each owner in order, and the drop phase.
type runPlan struct {
	extensions extensionPhase
	owners     []ownerPlan
	drops      dropPhase
}

// plans plans the extension phase, then each owner in order, then the drop
// phase, read-only and from one snapshot, and stops where a run would stop:
// at a refused extension, before any owner, or at the first owner a run would
// stop at, returning what it planned so far, that owner's plan included, with
// the error the run would stop with; the drops are planned only when nothing
// before them stops, and their refusal is the error then.
func (s *session) plans(ctx context.Context) (runPlan, error) {
	var rp runPlan
	err := s.snapshot(ctx, func(q execQuerier) (err error) {
		rp, err = s.planAll(ctx, s.live(q))
		return err
	})
	return rp, err
}

// planAll is plans reading from src.
func (s *session) planAll(ctx context.Context, src source) (rp runPlan, err error) {
	if rp.extensions, err = s.extensionPlan(ctx, src); err != nil {
		return rp, err
	}
	if rp.extensions.stop != nil {
		return rp, rp.extensions.stop
	}
	for _, o := range s.owners {
		p, err := s.plan(ctx, src, o)
		if err != nil {
			return rp, err
		}
		rp.owners = append(rp.owners, p)
		if p.stop != nil {
			return rp, p.stop
		}
	}
	if rp.drops, err = s.dropPlan(ctx, src, current(rp.owners)); err != nil {
		return rp, err
	}
	rp.drops = rp.drops.beside(rp.owners)
	return rp, rp.drops.stop
}

// snapshot runs fn with what a plan reads from: on Postgres a REPEATABLE
// READ transaction on the run's connection, on MySQL a read-only REPEATABLE
// READ one, on SQLite a deferred read transaction there, all always rolled
// back.
//
// A plan is many statements: the ledger, the owner's last state, the
// catalogue's columns, then its indexes, keys and checks, then the engine's
// answers. Each read on its own sees the database as it is when that
// statement starts, so a change another process commits between two of them
// is half seen: columns read before a CREATE TABLE committed and indexes
// after it give a table with a key and no columns, which the diff refuses.
// One REPEATABLE READ transaction is one snapshot for every read, so the plan
// is the database at one moment and the ledger fingerprint it records is
// that moment's; when the ledger has moved by the time a change runs, the
// runner reads it again under the lock and the owner is planned again from a
// new snapshot. Behind a transaction pooler a transaction is also what keeps
// every statement on one server connection. Rolling back makes the read
// leave nothing, the probes canonicalise makes included, so a dry run and a
// read-only gate read this way too.
//
// On Postgres the plan is read without parallel workers, for this transaction
// alone: with thousands of tables the catalogue's queries get a parallel plan,
// whose hash tables live in the server's shared memory, and a server with
// little of it (a container has 64 MB unless told otherwise) answers "could
// not resize shared memory segment" (SQLSTATE 53100).
//
// On SQLite a transaction's first read takes its snapshot: in WAL mode every
// later read of it sees the file as that moment left it while another
// connection commits beside it, and in a rollback journal its read lock keeps
// every writer from committing until it ends. A plan beside a running Auto,
// a PlanDB, Check or Inspect that takes no lock, therefore never reads a
// table half rebuilt or half altered.
//
// On MySQL a REPEATABLE READ transaction's first read takes its snapshot,
// and information_schema, a view of the InnoDB data dictionary, is read from
// it too: a column added and an index built by another session after the
// first read stay unseen until the transaction ends (measured on 8.4). Each
// change there is one atomic DDL statement, so a plan sees each of a running
// Auto's changes made or not made, never half made. The read holds a shared
// metadata lock only on the tables it reads rows of, the ledger, which a
// change's own row insert does not wait for.
func (s *session) snapshot(ctx context.Context, fn func(q execQuerier) error) (err error) {
	var opts *sql.TxOptions
	switch render.DialectName(s.cfg.Dialect) {
	case render.DialectPostgres:
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	case render.DialectMySQL:
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	case render.DialectSQLite:
	default:
		return fn(s.conn)
	}
	tx, err := s.conn.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("migrate: a snapshot to plan from: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && err == nil {
			err = fmt.Errorf("migrate: a snapshot to plan from: %w", rerr)
		}
	}()
	if render.DialectName(s.cfg.Dialect) == render.DialectPostgres {
		if _, err := tx.ExecContext(ctx, "SET LOCAL max_parallel_workers_per_gather = 0"); err != nil {
			return fmt.Errorf("migrate: a snapshot to plan from: %w", err)
		}
	}
	return fn(tx)
}

// keep records what an owner's final plan found in res, and reports it: its
// findings, and the owner when this release is older than the database.
func (s *session) keep(ctx context.Context, res *Result, p ownerPlan) {
	s.found(ctx, res, p.findings)
	if p.older {
		b := p.behind()
		res.Older = append(res.Older, b)
		s.report.older(ctx, b)
	}
}

// found records findings in res, and reports each.
func (s *session) found(ctx context.Context, res *Result, findings []Finding) {
	for _, f := range findings {
		res.Findings = append(res.Findings, f)
		s.report.finding(ctx, f)
	}
}

// ownerPlan is one owner planned against the ledger and the catalogue as one
// read found them.
type ownerPlan struct {
	o owned
	// at is where the ledger stood when the plan read it: the runner applies
	// the plan's first change only if it still stands there.
	at fingerprint
	// live is the catalogue as the plan read it.
	live catalog.Snapshot
	// rows is the owner's ledger rows, oldest first, as the ledger holds
	// them.
	rows []AppliedMigration
	// adopting is every row the owner's legacy ledgers would adopt, which
	// the plan already counts as baseline rows.
	adopting []AdoptedRow
	// completing is every row completing the owner's legacy ledgers would
	// write once its changes are made (LegacyLedger.Complete): written
	// before its state row, and never pending.
	completing []completing
	// judged is the release's generation judged against the ledger's.
	judged judgement
	// unknown is every hand-written migration the ledger records for the
	// owner that the contribution does not list.
	unknown []AppliedMigration
	// older is true when this release changes nothing for the owner: the
	// database holds a higher generation or a migration it does not list.
	older bool
	// stop is the error a run stops with at this owner, nil when the plan
	// may run.
	stop error
	// migrations are the hand-written migrations the ledger does not record,
	// in the contribution's order.
	migrations []change
	// renames are the owner's renames (planRenames), which run after its
	// migrations and before changes, which were planned as the catalogue
	// will read once they ran.
	renames []change
	// renamedFrom is the name each object renames renames has until then, by
	// its path.
	renamedFrom map[string]string
	// changes are the diff's changes, then the owner's statements and steps
	// that must run, in the order written, then the owner's state row when
	// its definitions or its generation moved since the last one.
	changes []change
	// changed names every hand-written migration recorded with another
	// checksum than its script has now, and, by its row's name
	// statement/<name>, every Once statement whose text changed after it ran.
	changed []string
	// findings are the plan's findings, every one a report when the owner is
	// older.
	findings []Finding
}

// plan plans owner o from the ledger and the catalogue as q sees them, the
// snapshot session.snapshot opened.
func (s *session) plan(ctx context.Context, src source, o owned) (ownerPlan, error) {
	owner := o.c.Owner
	rows, err := src.applied(ctx)
	if err != nil {
		return ownerPlan{}, err
	}
	p := ownerPlan{o: o, at: fingerprintOf(rows)}
	for _, r := range rows {
		if r.Owner == owner {
			p.rows = append(p.rows, r)
		}
	}
	// history is the ledger as it reads once the owner's legacy ledgers are
	// adopted: what the owner is judged by before Auto has adopted them.
	history := rows
	// legacyNewer is every row of an old ledger table LegacyLedger.Known
	// does not list, left in that table: what a newer release ran.
	var legacyNewer []AppliedMigration
	// sources is the owner's legacy ledgers as q reads them.
	var sources []legacySource
	if legacy := s.legacy(o); len(legacy) > 0 {
		sources, err = src.readLegacy(ctx, legacy)
		if err != nil {
			return ownerPlan{}, err
		}
		if p.adopting, legacyNewer, p.stop = adoption(rows, sources); p.stop == nil {
			history = asAdopted(rows, p.adopting)
		}
	}
	listed := map[string]bool{}
	for _, m := range o.c.Migrations {
		listed[m.Name] = true
	}
	for _, r := range legacyNewer {
		if listed[r.Name] && p.stop == nil {
			p.stop = fmt.Errorf("%w: %s: migration %q is %s; Contribution.Migrations lists it, so Auto would run it again: add it to LegacyLedger.Known", errBadLegacyLedger, owner, r.Name, r.Detail)
		}
	}
	// recorded is every migration the ledger says ran for the owner: its own
	// rows, and the baseline rows adopting made or will make, which count as
	// applied for a migration of the same name and are never judged unknown.
	recorded := map[string]AppliedMigration{}
	for _, r := range history {
		if r.Owner != owner {
			continue
		}
		switch r.Kind {
		case RowMigration:
			recorded[r.Name] = r
			if !listed[r.Name] {
				p.unknown = append(p.unknown, r)
			}
		case RowBaseline:
			recorded[r.Name] = r
		}
	}
	for _, r := range legacyNewer {
		if !listed[r.Name] {
			p.unknown = append(p.unknown, r)
		}
	}
	if len(legacyNewer) > 0 {
		slices.SortStableFunc(p.unknown, func(a, b AppliedMigration) int { return a.AppliedAt.Compare(b.AppliedAt) })
	}
	// The generation is judged by the same history: an adopted row carries
	// no generation (copied) or keeps its own (in place), so the answer is
	// the one Auto gets after adopting, read from the one view every
	// judgement of the plan reads.
	judged, stop := judgeOwner(owner, history, o.c.Generation, s.cfg.Newer)
	p.judged = judged
	if p.stop == nil {
		p.stop = stop
	}
	p.older = p.judged.verdict == ownerOlder || len(p.unknown) > 0
	if len(p.unknown) > 0 && p.stop == nil && s.cfg.Newer != NewerAllow {
		p.stop = fmt.Errorf("%w: %s: the ledger records %s, which Contribution.Migrations does not list, so a newer release migrated the database; nothing changed for the owner", ErrUnknownMigration, owner, strings.Join(rowNames(p.unknown), ", "))
	}
	if !p.older {
		for _, m := range o.migrations() {
			sum := Checksum(m.Script)
			prev, ok := recorded[m.Name]
			switch {
			case !ok:
				p.migrations = append(p.migrations, migrationChange(o, m))
			case prev.Kind == RowBaseline:
				// Adopted: verified once, by AdoptLedger's translation, and
				// never again (spec 10.6), so a library may keep listing a
				// migration whose script it has since rewritten.
			case prev.Checksum != sum:
				p.changed = append(p.changed, m.Name)
				p.findings = append(p.findings, Finding{Owner: owner, Object: migrationPath(m.Name), Message: fmt.Sprintf(
					"ran with checksum %s and its script now has %s; left as it ran, not run again (a sqlb release that renders it differently is the likely cause; an edited migration needs a new one)", prev.Checksum, sum)})
			}
		}
	}

	text, gen, hasState, err := src.lastState(ctx, owner)
	if err != nil {
		return ownerPlan{}, err
	}
	prev, err := parseState(text)
	if err != nil {
		return ownerPlan{}, fmt.Errorf("migrate: %s: %w", owner, err)
	}
	h, err := newHints(o.hintTables(), o.c.Renames, o.c.Retired)
	if err != nil {
		return ownerPlan{}, fmt.Errorf("%w (owner %s)", err, owner)
	}
	live, err := src.read(ctx, liveNames(o, h, s.refs))
	if err != nil {
		return ownerPlan{}, fmt.Errorf("migrate: %s: reading the catalogue: %w", owner, err)
	}
	p.live = live
	// A table another owner held is planned with what that owner recorded
	// for it, until the owner's own state names it (moved.go).
	moves, err := s.planMoves(ctx, src, o, h, prev, rows, live)
	if err != nil {
		return ownerPlan{}, fmt.Errorf("migrate: %s: %w", owner, err)
	}
	prev = moves.prev
	engine := render.DialectName(s.cfg.Dialect)
	rels, err := src.relations(ctx, madeNames(engine, o))
	if err != nil {
		return ownerPlan{}, fmt.Errorf("migrate: %s: reading who holds its names: %w", owner, err)
	}
	outside := outsideNamespace(engine, live, rels)
	o.namespace = outside.with(live)
	renames := planRenames(o, live, h, s.refs, s.cfg)
	// The diff judges a name against the tables as the renames leave them,
	// every owner's objects on them included (before claims.view).
	o.namespace = outside.with(renames.after)
	// The owner compares only what is its own on a table another owner
	// extends, or on one it extends (claims.view).
	o.shared = sharedTables(render.DialectName(s.cfg.Dialect), s.owners, o, renames.after)
	renames.after = s.claims.view(o, renames.after)
	canon, err := src.canonicalise(ctx, o, renames.after)
	if err != nil {
		return ownerPlan{}, err
	}
	o.run = s.owners
	o.readMore = func(names []string) (catalog.Snapshot, error) { return src.read(ctx, names) }
	changes, findings := diff(o, renames.after, canon, prev, s.cfg)
	findings = append(renames.findings, findings...)
	// The owner's enums come before its table changes, each committed on
	// its own, since a table, a column or a default may use a type or a
	// label they make.
	liveEnums, err := src.enums(ctx, o)
	if err != nil {
		return ownerPlan{}, err
	}
	enumChanges, enumFindings := planEnums(o, liveEnums)
	changes = append(enumChanges, changes...)
	findings = append(enumFindings, findings...)
	// A move writes only ledger rows, before anything else of the owner.
	changes = append(moves.changes, changes...)
	findings = append(moves.findings, findings...)
	if p.older {
		p.findings = append(p.findings, p.leftAsNewer(append(renames.changes, changes...), findings)...)
		return p, nil
	}
	p.renames, p.renamedFrom = renames.changes, renames.from
	// The owner's statements and steps run after its tables, in the order
	// written, so a backfill finds the columns it fills.
	stmts, changed, stmtFindings := statementChanges(o, p.rows, madeByMigration(recorded), p.migrations, knownOf(s.legacy(o))[owner])
	changes = append(changes, stmts...)
	p.changed = append(p.changed, changed...)
	if len(p.migrations) > 0 {
		findings = afterMigrations(findings)
	}
	findings = append(findings, stmtFindings...)
	findings = append(findings, s.withoutDirect(changes)...)
	p.findings = append(p.findings, findings...)
	var refused []Finding
	for _, f := range findings {
		if f.Refused {
			refused = append(refused, f)
		}
	}
	if len(refused) > 0 && p.stop == nil {
		p.stop = refusedPlan{owner: owner, findings: refused}
	}
	p.changes = changes
	if p.stop == nil {
		// Judged by the ledger as it reads once adopted, as the run judges
		// it after the adoption.
		if p.completing, err = completion(history, sources); err != nil {
			return ownerPlan{}, err
		}
	}
	state, err := stateChange(s.cfg.Dialect, o.c)
	if err != nil {
		return ownerPlan{}, err
	}
	if !hasState || state.state != text || gen != state.generation {
		p.changes = append(p.changes, state)
	}
	return p, nil
}

// afterMigrations is the findings of a plan made while hand-written migrations
// are pending: a refusal is a report, since a migration may take away what
// stands in its way, a view on a column whose type changes, and the owner is
// planned again once they ran. One that says the run itself lacks something
// (ErrPoolerNeedsDirect) stays a refusal, which no migration clears.
func afterMigrations(findings []Finding) []Finding {
	out := slices.Clone(findings)
	for i, f := range out {
		if f.Refused && !errors.Is(f.Err, ErrPoolerNeedsDirect) {
			out[i] = Finding{Owner: f.Owner, Object: f.Object, Message: "judged again once the pending hand-written migrations ran, and refused if they leave it so: " + f.Message}
		}
	}
	return out
}

// withoutDirect refuses every planned change that runs alone, a CREATE or
// DROP INDEX CONCURRENTLY, when the runner would refuse it for want of
// Config.Direct (runner.needsDirect): refused in the plan, none of the
// owner's changes run (none of the drops, for a drop), where the runner alone
// would refuse it only after the changes before it.
func (s *session) withoutDirect(changes []change) []Finding {
	if !s.runner.needsDirect() {
		return nil
	}
	var out []Finding
	for _, c := range changes {
		if !c.script.Transactional() {
			out = append(out, Finding{Owner: c.owner, Object: c.path, Refused: true, Err: ErrPoolerNeedsDirect, Message: c.changeKind.String() +
				" runs outside a transaction (CONCURRENTLY), under a session lock a transaction pooler could leave held; set Config.Direct to a pool that reaches Postgres directly, or declare (or retire) the index without Concurrently()"})
		}
	}
	return out
}

// legacy is Config.Legacy's entries for owner o, in their order.
func (s *session) legacy(o owned) []LegacyLedger {
	var out []LegacyLedger
	for _, f := range s.cfg.Legacy {
		if f.Owner == o.c.Owner {
			out = append(out, f)
		}
	}
	return out
}

// leftAsNewer is what an older release reports for an owner it changes
// nothing for: every change its plan holds and every finding, as a report
// that names both generations, so the difference the newer release made is
// seen and nothing is undone.
func (p ownerPlan) leftAsNewer(changes []change, findings []Finding) []Finding {
	why := fmt.Sprintf("this release has generation %d and the database %d, so it is left as the newer release made it", p.o.c.Generation, p.judged.recorded)
	if len(p.unknown) > 0 {
		why = "the database records hand-written migrations this release does not list, so it is left as the newer release made it"
	}
	out := make([]Finding, 0, len(changes)+len(findings))
	for _, c := range changes {
		out = append(out, Finding{Owner: c.owner, Object: c.path, Message: why + "; this release would make: " + c.detail})
	}
	for _, f := range findings {
		out = append(out, Finding{Owner: f.Owner, Object: f.Object, Message: why + "; " + f.Message})
	}
	return out
}

// behind is the owner as Result.Older reports it.
func (p ownerPlan) behind() OwnerBehind {
	return OwnerBehind{Owner: p.o.c.Owner, Generation: p.o.c.Generation, Recorded: p.judged.recorded, Breaking: p.judged.breaking, Unknown: p.unknown}
}

// pending is what the database lacks that Auto would apply for the owner,
// the hand-written migrations first, then the renames, without the state row
// and without a statement recorded without running (recording): what PlanDB,
// Check, OwnerStatus.Pending and StatusOf count. Both left out only write a
// ledger row, so a database that needs nothing else is not behind.
func (p ownerPlan) pending() Changes {
	return p.written(func(c change) bool { return !c.recordOnly() })
}

// recording is every statement Auto would record for the owner without
// running it, because the ledger records the migration that did its work, or
// will once the owner's legacy ledgers are adopted (change.recordOnly):
// OwnerStatus.Recording.
func (p ownerPlan) recording() Changes {
	return p.written(change.recordOnly)
}

// written is every change of the plan but the state row that keep accepts,
// in the order Auto applies them: the one walk pending and recording share,
// so a change is in exactly one of them.
func (p ownerPlan) written(keep func(change) bool) Changes {
	out := Changes{}
	for _, cs := range [][]change{p.migrations, p.renames, p.changes} {
		for _, c := range cs {
			if c.kind != RowState && keep(c) {
				out = append(out, c.export())
			}
		}
	}
	return out
}

// status is the owner as Inspect reports it.
func (p ownerPlan) status() OwnerStatus {
	return OwnerStatus{
		Owner: p.o.c.Owner, Generation: p.o.c.Generation, Recorded: p.judged.recorded,
		Newer: p.older, Breaking: p.judged.breaking, Unknown: p.unknown,
		Applied: p.rows, Adopting: p.adopting, Completing: exportCompleting(p.completing), Changed: p.changed, Pending: p.pending(), Recording: p.recording(), Findings: p.findings, Refusal: p.stop,
	}
}

// migrations is the owner's hand-written migrations, each under the owner:
// an empty Migration.Owner means the contribution's, which validation
// checked.
func (o owned) migrations() []Migration {
	out := make([]Migration, 0, len(o.c.Migrations))
	for _, m := range o.c.Migrations {
		m.Owner = o.c.Owner
		out = append(out, m)
	}
	return out
}

// migrationChange is the change that runs hand-written migration m of o and
// records its row as Ledger.Apply would, with the ledger's seq and the
// owner's generation besides.
func migrationChange(o owned, m Migration) change {
	c := change{
		owner: o.c.Owner, kind: RowMigration, path: migrationPath(m.Name),
		generation: int64(o.c.Generation), script: m.Script, name: m.Name, leavesTables: m.leavesTables,
	}
	for _, d := range m.drops {
		c.drops = append(c.drops, retirementPath(RetireConstraint(d)))
	}
	return c
}

// migrationPath is how a hand-written migration is named in a finding, an
// error and a change: migration "0002_backfill".
func migrationPath(name string) string { return "migration " + quote(name) }

// fingerprintOf is where the ledger stands after rows, the ledger's every
// row: the highest seq, zero when none has one, and how many there are; what
// the runner reads again under the lock.
func fingerprintOf(rows []AppliedMigration) fingerprint {
	var f fingerprint
	for _, r := range rows {
		f.seq = max(f.seq, r.Seq)
	}
	f.count = int64(len(rows))
	return f
}

// after is where the ledger stands once c is recorded on top of f: the
// runner writes its row at the next seq, a new row or, for an OnChange
// statement that ran before, its one row moved to that seq, which leaves the
// count as it was.
func (f fingerprint) after(c change) fingerprint {
	if c.replaces {
		return fingerprint{seq: f.seq + 1, count: f.count}
	}
	return fingerprint{seq: f.seq + 1, count: f.count + 1}
}

// refusedPlan is ErrRefused for one owner, with every refusal its plan holds.
type refusedPlan struct {
	owner    string
	findings []Finding
}

// Error names the owner and lists each refusal on a line of its own.
func (e refusedPlan) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "migrate: refused, nothing changed for %s:", e.owner)
	for _, f := range e.findings {
		b.WriteString("\n  ")
		if f.Object != "" {
			b.WriteString(f.Object)
			b.WriteString(": ")
		}
		b.WriteString(f.Message)
	}
	return b.String()
}

// Unwrap makes the error ErrRefused and every sentinel a refusal carries,
// ErrNotInPhase1 among them.
func (e refusedPlan) Unwrap() []error {
	out := []error{ErrRefused}
	for _, f := range e.findings {
		if f.Err != nil {
			out = append(out, f.Err)
		}
	}
	return out
}
