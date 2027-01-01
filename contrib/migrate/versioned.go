package migrate

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Versioned mode is auto mode's plan written down: a directory of generated
// Go files, each one change set, reviewed in a pull request and applied as
// written. Diff plans the definitions against the state the directory
// already reaches and writes the next file; Up applies the files a database
// has not recorded, each operation in a transaction of its own with its
// ledger row, the SQL the file stores and never a fresh render; CheckFiles is
// the CI gate. A directory is for one engine and one application, never a
// library: a library hands over its contribution, and the application's next
// diff writes whatever it changed into the application's own file.
//
// An operation is one ledger row a run would write: a change the planner
// made, a hand-written migration, a statement, a Go step, an extension, and,
// last for each owner it touches, the owner's state, which holds the
// canonical encoding Auto writes into its state row. Folding a directory
// reads those state ops back into tables, so diff plans with auto mode's own
// planner (source.go) against a catalogue described from them, with no
// database at all. Up writes exactly the rows Auto writes, plus one row of
// kind file per file, so moving from one mode to the other needs nothing but
// a different call. The decisions behind this are in the package's design
// notes (V1 to V12).

// File is one versioned migration file: the operations of one change set, in
// the order they run, each with the SQL rendered when the file was
// generated. Up runs that SQL; nothing is rendered again at apply time, so a
// sqlb upgrade between review and deploy cannot change what runs. A file is
// written by Diff and never edited by hand: its hash in migrations.sum
// covers every field, and CheckFiles fails on an edit.
type File struct {
	// Version is the file's UTC time of generation, yyyymmddhhmmss, which
	// orders the directory and names the file's ledger row file/<version>.
	Version string
	// Name is what the change set is, lower case, [a-z0-9_]+.
	Name string
	// Engine is the engine the SQL is written for; every file of a
	// directory has the directory's.
	Engine Engine
	// Baseline is true for the file Diff writes with WithBaseline for a
	// database Auto already brought to these definitions: Up records it
	// without running it where the ledger already holds the states it
	// reaches, and runs it where none of its tables exist.
	Baseline bool
	// Ops are the file's operations, in the order they run.
	Ops []Op
}

// Op is one operation of a versioned file: what one ledger row records, with
// the statements that make it and the data checks that run before them. Its
// fields are the planner's change as Auto applies it; Diff fills them and Up
// turns them back into that change, so a field a run reads is never derived
// at apply time.
type Op struct {
	// Owner is the contribution the row is recorded under, "app" for an
	// extension.
	Owner string
	// Row is the kind of ledger row the operation writes: RowChange,
	// RowMigration, RowStatement, RowStep, RowExtension or RowState.
	Row RowKind
	// Kind is a RowChange's or RowExtension's change kind; zero otherwise.
	Kind ChangeKind
	// Object is the path of the object the operation is about, in the
	// canonical encoding's form.
	Object string
	// Table is the relation the operation locks, quoted and qualified, which
	// names the sessions holding it when a lock wait gives up; empty names
	// none.
	Table string
	// Effect is what a RowChange does to code that does not know it.
	Effect Effect
	// Generation is the owner's generation the row is written under.
	Generation int
	// Detail is the row's detail after its object path.
	Detail string
	// Rewrites is true when the engine rewrites the whole table to make the
	// change.
	Rewrites bool
	// Name is a migration's, statement's, step's or extension's own name.
	Name string
	// LeavesTables is true for a hand-written migration that says it makes
	// and changes nothing the definitions declare (Migration.OnlyDrops) but
	// for dropping the constraints in Drops, by path. The folded directory
	// then reads those as gone and the rest as it was, where it takes any
	// other migration to have made its owner's definitions. Running the
	// operation reads neither.
	LeavesTables bool
	Drops        []string
	// Version is a step's version.
	Version int
	// Replaces is true for a row that exists and is updated, never inserted:
	// an OnChange statement that ran before, an extension created again.
	Replaces bool
	// DoneBy is the hand-written migration that already did a Once
	// statement's work: the operation runs nothing and records the
	// statement's row, checksummed over Text.
	DoneBy string
	// Text is a DoneBy statement's text, which its row is checksummed over.
	Text ddl.Script
	// Rows is true when the operation only writes rows, which MySQL runs in
	// one transaction with its row.
	Rows bool
	// CheckViews is true for a SQLite drop after which every view must
	// still prepare, or the operation rolls back.
	CheckViews bool
	// SQL is the operation's statements, with the flags the runner honours.
	SQL ddl.Script
	// Checks are the data checks run before SQL, in the operation's
	// transaction.
	Checks []DataCheck
	// Rebuild is a SQLite table rebuild's own data, nil for every other
	// operation.
	Rebuild *Rebuild
	// State is a RowState's canonical encoding of the owner's definitions.
	State string
}

// Rebuild is what a SQLite table rebuild needs beyond its statements, which
// the runner reads while it rebuilds: what it keeps of the table's other
// objects is read from sqlite_master as it runs, as in Auto.
type Rebuild struct {
	// Table is the rebuilt table's name.
	Table string
	// DeclaredIndexes are the indexes the rebuild builds from the
	// declaration; every other index of the table is saved and created again.
	DeclaredIndexes []string
	// Loses are the columns the rebuild drops on purpose; losing any other
	// rolls it back.
	Loses []string
	// Drops are the paths of the retired foreign keys the rebuild leaves
	// out beside the operation's own Object: no rebuild can keep one, so the
	// first of its table drops them. The folded directory reads them as
	// gone, and Lint reports each.
	Drops []string
	// Adds are the columns the rebuild adds, set when one of the
	// operation's Checks reads the table's rows, which it then reads with
	// these columns in place. Empty in a file written before the field
	// existed, whose checks read the table as it was.
	Adds []RebuildColumn
}

// RebuildColumn is a column a SQLite rebuild adds, as its data checks read
// it. The runner gives it to the old table before the checks, in the
// rebuild's transaction, and the old table is dropped by the rebuild: SQLite
// takes a quoted name that is no column for a string, so a check over a
// column the table lacks would judge every row by the column's name.
type RebuildColumn struct {
	// Name is the column's name, bare.
	Name string
	// Definition is its type, its collation and, for a generated column, its
	// expression, as ADD COLUMN takes them.
	Definition string
	// Default is the default expression every row is filled with, empty for
	// none.
	Default string
}

// Directory is a versioned directory as the application compiles it: the
// generated index.go lists every file in version order. The application
// passes it to Up, CheckFiles and the command line.
type Directory struct {
	// Engine is the engine every file is written for.
	Engine Engine
	// Files are the files in version order.
	Files []File
}

// The errors of versioned mode.
var (
	// ErrOutOfOrder is a pending file older than the newest file the
	// database recorded: two branches merged, each with a file, and the
	// older one was not applied first. Up refuses it unless
	// UpOptions.AllowOutOfOrder; `migrate rebase` gives the file a new
	// version instead.
	ErrOutOfOrder = errors.New("migrate: a pending migration file is older than the newest applied one")
	// ErrNotClean is a first Up, no file recorded, on a database that
	// already holds a table the files create: made by hand, by Auto or by
	// an older tool. UpOptions.Baseline records the files up to a version
	// without running them.
	ErrNotClean = errors.New("migrate: the database already holds tables the migration files create, and records no file")
	// ErrBadDirectory is a directory that is not what Diff wrote: a version
	// or name of the wrong shape, two files of one version, files out of
	// version order, a file for another engine, an operation that does not
	// turn back into a change, or a migrations.sum that does not match the
	// compiled files.
	ErrBadDirectory = errors.New("migrate: the migration directory is not as Diff wrote it")
)

// fileVersion and fileName are the shapes of File.Version and File.Name.
var (
	fileVersion = regexp.MustCompile(`^[0-9]{14}$`)
	fileName    = regexp.MustCompile(`^[a-z0-9_]+$`)
)

// base is the file's name on disk without .go.
func (f File) base() string { return f.Version + "_" + f.Name }

// valid checks the directory's shape: every version and name, versions
// strictly increasing (which is also unique), every file for engine (the
// directory's own when engine is empty), and the directory's engine equal to
// d's.
func (dir Directory) valid(d render.Dialect) error {
	engine := Engine(render.DialectName(d))
	if dir.Engine != "" && dir.Engine != engine {
		return fmt.Errorf("%w: the directory is for %s and the run is on %s", ErrBadDirectory, dir.Engine, engine)
	}
	for i, f := range dir.Files {
		if !fileVersion.MatchString(f.Version) {
			return fmt.Errorf("%w: file %d: version %q is not yyyymmddhhmmss", ErrBadDirectory, i, f.Version)
		}
		if !fileName.MatchString(f.Name) {
			return fmt.Errorf("%w: file %s: name %q is not [a-z0-9_]+", ErrBadDirectory, f.Version, f.Name)
		}
		if f.Engine != engine {
			return fmt.Errorf("%w: file %s is for %q and the run is on %s", ErrBadDirectory, f.base(), f.Engine, engine)
		}
		if len(f.Ops) == 0 {
			return fmt.Errorf("%w: %s has no operations; Diff writes no empty file", ErrBadDirectory, f.base())
		}
		if i > 0 && f.Version <= dir.Files[i-1].Version {
			return fmt.Errorf("%w: %s follows %s in index.go; files are listed in version order, each version once", ErrBadDirectory, f.base(), dir.Files[i-1].base())
		}
	}
	return nil
}

// opOf is the operation that records change c.
func opOf(c change) Op {
	op := Op{
		Owner: c.owner, Row: c.kind, Kind: c.changeKind, Object: c.path, Table: c.table, Effect: c.effect,
		Generation: int(c.generation), Detail: c.detail, Rewrites: c.rewrites, Name: c.name, LeavesTables: c.leavesTables, Drops: c.drops, Version: c.version,
		Replaces: c.replaces, DoneBy: c.doneBy, Text: c.text, Rows: c.rows, CheckViews: c.checkViews, SQL: c.script, Checks: c.check, State: c.state,
	}
	if c.rebuild != nil {
		op.Rebuild = &Rebuild{Table: c.rebuild.table, DeclaredIndexes: c.rebuild.declaredIndexes, Loses: c.rebuild.loses, Drops: c.rebuild.drops, Adds: c.rebuild.adds}
	}
	return op
}

// errOpStep is an operation whose Go function cannot be found: a step no
// contribution registers under its owner, name and version, or an extension
// Config.Extensions does not declare.
var errOpStep = errors.New("migrate: an operation's Go function is not registered")

// change is the change op records, its Go function looked up where it has
// one: a step's in the contributions, an extension's version check in
// cfg.Extensions, a SQLite drop's view check.
func (op Op) change(cfg Config, owners []owned) (change, error) {
	c := op.planned()
	switch {
	case op.Row == RowStep:
		for _, o := range owners {
			if o.c.Owner != op.Owner {
				continue
			}
			for _, s := range o.c.Statements {
				if s.kind == runStep && s.name == op.Name && s.version == op.Version {
					c.step = s.step
				}
			}
		}
		if c.step == nil {
			return change{}, fmt.Errorf("%w: %s: step %q version %d", errOpStep, op.Owner, op.Name, op.Version)
		}
	case op.Row == RowExtension:
		for _, x := range cfg.Extensions {
			if x.Name == op.Name {
				c.step = x.notBelow
			}
		}
		if c.step == nil {
			return change{}, fmt.Errorf("%w: extension %q is not in Config.Extensions", errOpStep, op.Name)
		}
	case op.CheckViews:
		c.step = viewsPrepare
	}
	return c, nil
}

// planned is the change op records, as the planner made it, with no Go
// function: what lint reads.
func (op Op) planned() change {
	c := change{
		owner: op.Owner, kind: op.Row, changeKind: op.Kind, path: op.Object, table: op.Table, effect: op.Effect,
		generation: int64(op.Generation), detail: op.Detail, rewrites: op.Rewrites, name: op.Name, leavesTables: op.LeavesTables, drops: op.Drops, version: op.Version,
		replaces: op.Replaces, doneBy: op.DoneBy, text: op.Text, rows: op.Rows, checkViews: op.CheckViews, script: op.SQL, check: op.Checks, state: op.State,
	}
	if op.Rebuild != nil {
		c.rebuild = &rebuildSpec{table: op.Rebuild.Table, declaredIndexes: op.Rebuild.DeclaredIndexes, loses: op.Rebuild.Loses, drops: op.Rebuild.Drops, adds: op.Rebuild.Adds}
	}
	return c
}
