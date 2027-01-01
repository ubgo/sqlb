package migrate

import (
	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// A contribution is what a library hands the application: its tables, under
// the owner name the ledger records them by, and what the definitions alone
// cannot say, which engines they are written for, which extensions they
// need, which hand-written migrations still run beside them, and the history
// a plan cannot guess (a rename, a retirement). The library only returns it;
// the application passes every contribution to one call, so two runs never
// judge one owner against different sets.

// Contribution is one package's tables and their history, under the owner name
// every ledger row, refusal and duplicate is reported against.
//
// Install reads Owner, Tables, Enums and Extend and nothing else: it creates
// the enums, then orders CREATE TABLE statements for a fresh database, where
// there is no ledger, no history and no engine to choose, and adds the
// extensions after them. Every
// other field is for the run that compares the definitions with a live
// database, and validation checks them all before that run uses a
// connection.
type Contribution struct {
	// Owner names the contribution: "ubgo/auth", "acme/orders". A library
	// that supports a prefix or a schema writes it into the owner as
	// "@<instance>" (ubgo/workflow/sqlstore@tenant_b), so two copies in one
	// database never share ledger rows. Validation refuses an empty owner,
	// the owner "app", which the run writes the application's own rows
	// under, and an owner two contributions share.
	Owner string
	// Tables are the owner's table definitions, each a CREATE TABLE builder
	// such as pg.CreateTable(t)...: the statement a fresh database runs and
	// the description every comparison reads.
	Tables []Table
	// Generation is the number of the owner's definitions, 1 or more, raised
	// by the owner whenever its tables change. The ledger records the
	// generation every row of the owner was written under, and a release
	// whose generation is below the highest recorded one is older than the
	// database: it changes nothing for the owner, so a rolling deploy or a
	// rollback never moves the schema back (NewerPolicy says when it may
	// still start). A definition that returns to an earlier shape is a new
	// generation like any other change. Forgetting to raise it is what
	// migratetest.Generations catches.
	Generation int
	// Engines lists the engines the owner's tables are written for; empty
	// means every engine. Validation refuses an engine outside the closed set
	// and a run against an engine the list leaves out, naming the owner: the
	// tables would otherwise be missing, and every owner whose foreign keys
	// reach them would fail later, further from the cause.
	Engines []Engine
	// Requires names the database extensions the owner's tables need,
	// "vector" or "pg_trgm". The application declares each extension once,
	// with its schema and version, in Config.Extensions, and validation
	// refuses a required name it does not declare, so two libraries can never
	// ask for one extension in two schemas and a library never creates one
	// itself. It is only checked: the run creates what Config.Extensions
	// declares, before any owner, and the list is not part of the owner's
	// state, so changing it needs no new Generation.
	Requires []string
	// After names owners this one is planned and applied after, beyond the
	// owners its foreign keys reference and the tables it extends, which
	// already come first: an owner whose statement reads or writes another
	// owner's table (a data step that copies its rows into a library's
	// table) names that owner, since a statement's tables are not read from
	// its text, and the run otherwise orders such owners by name. Each name
	// is the owner of another contribution of the run; validation refuses an
	// empty name, the owner itself and an owner no contribution has, and two
	// owners that must each come first (through After, foreign keys or
	// extensions) are ErrOwnerCycle. Like Requires it is only checked and
	// followed, not part of the owner's state, so changing it needs no new
	// Generation.
	After []string
	// Migrations are the owner's hand-written migrations, run before its
	// definitions, in their order, and recorded in the same ledger as
	// Ledger.Apply records them: the bridge for a library moving from
	// numbered migrations to definitions. A migration's Owner is empty,
	// meaning this contribution's owner, or equal to it; validation refuses
	// any other, because a contribution recording rows for an owner it is
	// not would interleave two owners' migrations with neither knowing.
	Migrations []Migration
	// Statements are the owner's statements and Go steps, made by Once,
	// OnChange and Step, run after its tables in the order written, each a
	// change with its ledger row: the home of a backfill that needs the
	// tables to exist, which a hand-written migration, run before the
	// definitions, is not. Validation renders each for the run's engine and
	// refuses a statement with no script for an engine the owner runs on
	// (every engine when Engines is empty), so "not on this engine" is said
	// once, in Engines. They are part of the owner's state: adding one,
	// changing an OnChange statement's text or a step's version needs a new
	// Generation. Install does not run them.
	Statements []Statement
	// Renames say which declared objects had another name. A plan never
	// guesses a rename: without the hint a column missing from the
	// definitions and a new one present are an undeclared column left in
	// place and an add. With it, a run renames the live object, on Postgres,
	// before any other change of the owner, each rename recorded as
	// breaking; the database holding the object under both names is
	// refused. Validation refuses a hint whose new name the owner does not
	// declare or whose old name it still declares. The hints are part of the
	// owner's state, so adding one is a change of definitions and needs a new
	// Generation. A hint may stay once the rename ran: the old name is gone
	// and the next run finds nothing to rename.
	Renames []Rename
	// Retired names objects the owner declared once and no longer declares,
	// which a run drops only under Config.AllowDrop, at the end of the run,
	// or, for an index or a constraint, when its retirement says Always;
	// without either one the database still has is reported and left in place,
	// and an object that is simply missing from the definitions is never
	// dropped. Validation refuses a retired object that is still declared,
	// and a foreign key of any owner that references a retired table. Like
	// Renames, the list is part of the owner's state.
	Retired []Retirement
	// Moves say which declared tables another owner held before: a plugin's
	// table the core now declares, a module split in two. Made with
	// MovedFrom. Until the owner's own state names the table, a run plans it
	// with what the previous owner recorded for it, so a difference on an
	// object that owner declared is a change rather than a refusal to adopt
	// it; records the move as a change of its own that runs no statement;
	// and, when the previous owner is no longer a contribution of the run,
	// writes that owner a state without the table, one generation up, so an
	// older release that still has it changes nothing there. On a database
	// the previous owner never held the hint does nothing. Validation refuses
	// a move of a table the owner does not declare, from itself, from "app"
	// or from no owner, two moves of one table, and a move from an owner of
	// the run that still declares the table. Like After, the list is only
	// followed, not part of the owner's state, so adding or removing a move
	// needs no new Generation of its own.
	Moves []Move
	// Enums are the owner's native Postgres enum types, each the
	// pg.CreateEnum statement that creates it (see Enum), so its labels are
	// written once. A run creates a type the database lacks and adds a
	// declared label a type lacks, in the declared order, before any of
	// the owner's table changes, since a column may be of the type; a label
	// the database has and the definition lacks, or labels in another
	// order, is refused, because Postgres can neither drop nor move a
	// label. A type no definition declares is never read or dropped.
	// Postgres only: a run on SQLite or MySQL refuses a contribution with
	// Enums (ErrNotInPhase1), and declares the values there as a CHECK
	// instead. Validation refuses a label declared twice or longer than 63
	// bytes, and a type another owner declares or a table of the run
	// shares the name of. An owner whose column is typed with another
	// owner's enum is planned after it. The enums are part of the owner's
	// state, so adding one or a label needs a new Generation. Install
	// creates them before every table.
	Enums []Enum
	// Extend is the owner's columns and indexes on tables other
	// contributions of the run declare: a plugin's column on its library's
	// users table. The run applies them after the table's owner, records
	// them under this owner, and compares them as this owner's on every run,
	// while the table's owner never reports them as undeclared (see
	// TableExtension). They are part of the owner's state, so adding,
	// changing or retiring one needs a new Generation of this owner and none
	// of the table's owner. Install adds them after every table.
	Extend []TableExtension
}

// Engine names a database engine a contribution's tables can be written for.
// It is a closed set, the three engines the ledger runs on, and its values are
// the engine names render.DialectName reports, so a contribution's list
// compares directly with the dialect of a run. Validation refuses any other
// value, since a misspelt engine would otherwise exclude every engine.
type Engine string

// EnginePostgres is Postgres, render.DialectPostgres.
const EnginePostgres Engine = render.DialectPostgres

// EngineSQLite is SQLite, render.DialectSQLite.
const EngineSQLite Engine = render.DialectSQLite

// EngineMySQL is MySQL, render.DialectMySQL.
const EngineMySQL Engine = render.DialectMySQL

// known reports whether e is one of the three engines.
func (e Engine) known() bool {
	return e == EnginePostgres || e == EngineSQLite || e == EngineMySQL
}

// objectKind is the kind of object a hint is about. Its zero value is no
// kind: a Rename or Retirement written as a literal rather than made by a
// constructor, which validation and the encoding refuse.
type objectKind uint8

const (
	kindTable objectKind = iota + 1
	kindColumn
	kindIndex
	kindConstraint
)

// word is the kind's word in an object path.
func (k objectKind) word() string {
	switch k {
	case kindTable:
		return "table"
	case kindColumn:
		return "column"
	case kindIndex:
		return "index"
	case kindConstraint:
		return "constraint"
	}
	return ""
}

// Rename is a hint that a declared object was called something else before,
// so a run renames the live object instead of adding a new one beside it.
// Make it with RenameTable, RenameColumn, RenameIndex or RenameConstraint,
// which take the declared object itself, so the new name cannot be misspelt;
// the zero value names no object and is refused. A rename is breaking: a
// release from before it still reads the old name.
type Rename struct {
	kind objectKind
	// table is the declared table the object is on, or the renamed table.
	table sqlb.Table
	// to is the declared name; from is the name the object had.
	to, from string
}

// RenameTable says the declared table to was called from, in the same schema.
func RenameTable(to sqlb.Table, from string) Rename {
	return Rename{kind: kindTable, table: to, to: to.Name, from: from}
}

// RenameColumn says the declared column to was called from, on the same
// table. It takes the column the queries use, sqlb.Col[T](t, "title"), so the
// hint names the table and the new name through the one value that declares
// them.
func RenameColumn[T any](to sqlb.Expr[T], from string) Rename {
	return Rename{kind: kindColumn, table: to.Table(), to: to.Name(), from: from}
}

// NamedIndex is an index that knows its name and its table, as every engine's
// CREATE INDEX builder does (pg.CreateIndex(...), carried by its CREATE
// TABLE). RenameIndex takes it so the hint names the declared index value
// rather than a second spelling of its name.
type NamedIndex interface {
	// IndexName is the index's name.
	IndexName() string
	// TableNamer's ClauseTable is the table the index is on.
	ddl.TableNamer
}

// RenameIndex says the declared index to was called from, on the same table.
// A nil index makes the zero Rename, which validation refuses.
func RenameIndex(to NamedIndex, from string) Rename {
	if isNil(to) {
		return Rename{}
	}
	return Rename{kind: kindIndex, table: to.ClauseTable(), to: to.IndexName(), from: from}
}

// RenameConstraint says the declared constraint to, a named check, foreign
// key or unique constraint, was called from, on the same table.
func RenameConstraint(to ddl.TableConstraint, from string) Rename {
	return Rename{kind: kindConstraint, table: to.Table, to: to.Name, from: from}
}

// Move is a hint that a declared table was another owner's: the table, kept
// with its rows, changed hands between two contributions of one
// application. Make it with MovedFrom; the zero value names no table and is
// refused.
type Move struct {
	// table is the declared table, under its declared name.
	table sqlb.Table
	// from is the owner that held it.
	from string
}

// MovedFrom says the declared table t was the table of owner, the
// Contribution.Owner that declared it before. With a rename the two hints go
// together, MovedFrom(t, owner) and RenameTable(t, "<old name>"): the
// previous owner's record of the table is found under the declared name or
// any name a rename hint gives it.
func MovedFrom(t sqlb.Table, owner string) Move {
	return Move{table: t, from: owner}
}

// Retirement is a hint that the owner declared an object once and declares it
// no longer, so a run may drop it when the application allows drops
// (Config.AllowDrop), or whatever it allows for an index or a constraint
// retired Always; without either the object is reported and left in place. Make it with RetireTable, RetireColumn, RetireIndex or
// RetireConstraint; the zero value names no object and is refused.
type Retirement struct {
	kind objectKind
	// table is the retired table, or the declared table the object was on.
	table sqlb.Table
	// name is the retired object's name.
	name string
	// concurrently is an index retirement whose drop runs as DROP INDEX
	// CONCURRENTLY (Concurrently); false for every other kind.
	concurrently bool
	// always is an index or a constraint dropped without Config.AllowDrop
	// (Always); false for every other kind.
	always bool
}

// RetireTable says the owner no longer declares table t, which keeps its
// schema and name so the hint can still name it.
func RetireTable(t sqlb.Table) Retirement {
	return Retirement{kind: kindTable, table: t, name: t.Name}
}

// RetireColumn says the owner's table t no longer declares the column name.
func RetireColumn(t sqlb.Table, name string) Retirement {
	return Retirement{kind: kindColumn, table: t, name: name}
}

// RetireIndex says the owner's table t no longer declares the index name. Its
// drop is a plain DROP INDEX in the change's own transaction, which holds the
// table's strongest lock for the moment the drop takes; an index that was
// declared Concurrently() is retired with Concurrently too.
func RetireIndex(t sqlb.Table, name string) Retirement {
	return Retirement{kind: kindIndex, table: t, name: name}
}

// Concurrently makes an index retirement's drop DROP INDEX CONCURRENTLY, as
// the index's declaration said Concurrently() for its build: the drop then
// waits for the queries using the index instead of blocking the table, and so
// runs alone, outside a transaction, on Config.Direct (refused in the plan
// without it), as a concurrent build does. Retire with it an index on a table
// too large or too busy to lock even briefly. It says how the drop runs, not
// what the schema is, so it is not part of the owner's state. Validation
// refuses it on a retirement of anything but an index.
func (r Retirement) Concurrently() Retirement {
	r.concurrently = true
	return r
}

// Always lets every run drop the retired index or constraint, without
// Config.AllowDrop: neither holds data, so its drop loses none, and one left
// behind goes on refusing rows the release may write, a check over the old
// values of an enum, a foreign key the release no longer keeps. What
// Config.AllowDrop guards besides, a retired column or table with its rows,
// stays guarded, and validation refuses Always on one. The drop is otherwise
// as under Config.AllowDrop: at the end of the run, recorded as breaking,
// never cascading, refused while something it does not drop depends on it,
// and on SQLite a constraint's by rebuilding the table. That rebuild cannot
// keep a foreign key the owner retired without Always, so beside one it is
// not made. It says when the drop runs, not what the schema is, so it is not
// part of the owner's state, and a release may add it to a retirement an
// earlier one made.
func (r Retirement) Always() Retirement {
	r.always = true
	return r
}

// RetireConstraint says the owner's table no longer declares the constraint
// c, a check, foreign key or unique constraint; its TableConstraint value
// names the table and the constraint as it did when it was declared.
func RetireConstraint(c ddl.TableConstraint) Retirement {
	return Retirement{kind: kindConstraint, table: c.Table, name: c.Name}
}
