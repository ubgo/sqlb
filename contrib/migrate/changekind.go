package migrate

import (
	"errors"

	"github.com/ubgo/sqlb/render"
)

// The kinds of change a run can make are a closed set, every row of the
// planner's table of changes, so that each is classified once, in two tables
// keyed by the kind itself: changeClasses says what a kind needs before it may
// run (nothing, a data check, a hint, an allowance), and changeEngines says
// what each engine does with it (runs it, has nothing to do, or does not make
// it in phase 1). A kind that maps to another kind's entry is how a planner
// files a foreign key as an index; TestChangeKinds_MapToThemselves walks both
// tables and every kind's name so that cannot happen here, and
// TestChangeKinds_HaveEngineCases holds every kind to a case that applies it
// on a real database, or to a place on the list of kinds still to come.

// ChangeKind is one kind of change a run makes to bring a database to its
// definitions: creating a table, adding a column, building an index. It is a
// closed set; every value is one of the constants below, and the zero value is
// no kind. A plan names each change by its kind, and a kind the run cannot make
// on the database's engine is refused with the kind named, never skipped
// silently.
type ChangeKind uint8

// The change kinds, one per kind of change the planner knows, whether or not
// every engine makes it yet; changeEngines says which do.
const (
	// ChangeCreateTable creates a declared table the database does not have,
	// with the indexes its CREATE TABLE carries, from the table's own Build.
	ChangeCreateTable ChangeKind = iota + 1
	// ChangeAddColumn adds a declared column a table does not have: nullable,
	// or with a default. A NOT NULL column with no default is refused, since
	// the table may hold rows.
	ChangeAddColumn
	// ChangeAddIndex builds a declared index, unique or not, partial or not,
	// that the database does not have.
	ChangeAddIndex
	// ChangeRebuildIndex drops and builds again an index the database holds
	// invalid, which a failed CREATE INDEX CONCURRENTLY leaves under the
	// declared name.
	ChangeRebuildIndex
	// ChangeReplaceIndex changes an index's columns, order or predicate by
	// building the new one under a temporary name, dropping the old and
	// renaming the new into place.
	ChangeReplaceIndex
	// ChangeSetDefault sets a column's default to the declared one: a
	// literal whenever it differs from the live one, an expression only when
	// the definition changed since the owner's recorded state, never because
	// the catalogue prints it otherwise.
	ChangeSetDefault
	// ChangeDropDefault drops a default the definition no longer has.
	ChangeDropDefault
	// ChangeSetNotNull makes a nullable column NOT NULL, after checking it
	// holds no NULL. It is three changes of this kind, each its own
	// transaction, so the table is never locked while every row is read: a
	// check (col IS NOT NULL) added NOT VALID, then validated, then SET NOT
	// NULL with the check dropped.
	ChangeSetNotNull
	// ChangeDropNotNull makes a NOT NULL column nullable.
	ChangeDropNotNull
	// ChangeAlterType changes a column's type: a widening is safe, any other
	// change needs an allowance and a check of the values first.
	ChangeAlterType
	// ChangeAddForeignKey adds a declared foreign key, checked for orphan
	// rows first.
	ChangeAddForeignKey
	// ChangeAddCheck adds a declared check, checked against the rows first.
	ChangeAddCheck
	// ChangeReplaceCheck changes a named check's predicate.
	ChangeReplaceCheck
	// ChangeValidateConstraint validates a foreign key or check the database
	// holds NOT VALID.
	ChangeValidateConstraint
	// ChangeRenameTable renames a table its definition says was called
	// something else (RenameTable).
	ChangeRenameTable
	// ChangeRenameColumn renames a column (RenameColumn).
	ChangeRenameColumn
	// ChangeRenameIndex renames an index (RenameIndex).
	ChangeRenameIndex
	// ChangeRenameConstraint renames a check, foreign key or unique
	// constraint (RenameConstraint).
	ChangeRenameConstraint
	// ChangeDropTable drops a table the owner retired (RetireTable), under
	// Config.AllowDrop, after the retired tables that reference it.
	ChangeDropTable
	// ChangeDropColumn drops a column the owner retired (RetireColumn),
	// under Config.AllowDrop.
	ChangeDropColumn
	// ChangeDropIndex drops an index the owner retired (RetireIndex), under
	// Config.AllowDrop: in the change's transaction, or CONCURRENTLY and
	// alone when the retirement says Concurrently.
	ChangeDropIndex
	// ChangeDropConstraint drops a foreign key, check or UNIQUE constraint
	// the owner retired (RetireConstraint), under Config.AllowDrop.
	ChangeDropConstraint
	// ChangeComment sets a table's or column's comment to the declared one.
	// A comment the database has and no definition declares is reported,
	// never removed.
	ChangeComment
	// ChangeCreateExtension creates an extension the application declares
	// (Config.Extensions) and the database lacks, before any owner's
	// changes, recorded under the ledger owner "app". An extension the
	// database has in another schema or below the declared version is
	// refused rather than changed: moving or updating one may need a
	// superuser and changes objects other code uses.
	ChangeCreateExtension
)

// changeKindNames is each kind's name as a plan, a refusal and a ledger row's
// detail write it.
var changeKindNames = map[ChangeKind]string{
	ChangeCreateTable:        "create table",
	ChangeAddColumn:          "add column",
	ChangeAddIndex:           "add index",
	ChangeRebuildIndex:       "rebuild index",
	ChangeReplaceIndex:       "replace index",
	ChangeSetDefault:         "set default",
	ChangeDropDefault:        "drop default",
	ChangeSetNotNull:         "set not null",
	ChangeDropNotNull:        "drop not null",
	ChangeAlterType:          "alter type",
	ChangeAddForeignKey:      "add foreign key",
	ChangeAddCheck:           "add check",
	ChangeReplaceCheck:       "replace check",
	ChangeValidateConstraint: "validate constraint",
	ChangeRenameTable:        "rename table",
	ChangeRenameColumn:       "rename column",
	ChangeRenameIndex:        "rename index",
	ChangeRenameConstraint:   "rename constraint",
	ChangeDropTable:          "drop table",
	ChangeDropColumn:         "drop column",
	ChangeDropIndex:          "drop index",
	ChangeDropConstraint:     "drop constraint",
	ChangeComment:            "comment",
	ChangeCreateExtension:    "create extension",
}

// String is the kind's name, "add column"; a value outside the set is
// "unknown change kind".
func (k ChangeKind) String() string {
	if n, ok := changeKindNames[k]; ok {
		return n
	}
	return "unknown change kind"
}

// changeClass is what a kind of change needs before a run may make it.
type changeClass uint8

const (
	// classSafe runs whenever the plan has it: it adds, or it changes
	// nothing a row holds.
	classSafe changeClass = iota + 1
	// classDataChecked runs only when a check of the rows, in the change's
	// own transaction, finds nothing it would break; otherwise it is
	// refused with an example row.
	classDataChecked
	// classTypeChange runs when it widens; any other type change needs
	// Config.AllowTypeChange and a check of the values first.
	classTypeChange
	// classRename runs only from a rename hint and is breaking: a release
	// from before it still uses the old name.
	classRename
	// classDrop runs only on an object the owner retired, with
	// Config.AllowDrop, and is breaking.
	classDrop
)

// changeClasses is the class of every kind, spec section 7.4.
var changeClasses = map[ChangeKind]changeClass{
	ChangeCreateTable:        classSafe,
	ChangeAddColumn:          classSafe,
	ChangeAddIndex:           classSafe,
	ChangeRebuildIndex:       classSafe,
	ChangeReplaceIndex:       classSafe,
	ChangeSetDefault:         classSafe,
	ChangeDropDefault:        classSafe,
	ChangeSetNotNull:         classDataChecked,
	ChangeDropNotNull:        classSafe,
	ChangeAlterType:          classTypeChange,
	ChangeAddForeignKey:      classDataChecked,
	ChangeAddCheck:           classDataChecked,
	ChangeReplaceCheck:       classDataChecked,
	ChangeValidateConstraint: classDataChecked,
	ChangeRenameTable:        classRename,
	ChangeRenameColumn:       classRename,
	ChangeRenameIndex:        classRename,
	ChangeRenameConstraint:   classRename,
	ChangeDropTable:          classDrop,
	ChangeDropColumn:         classDrop,
	ChangeDropIndex:          classDrop,
	ChangeDropConstraint:     classDrop,
	ChangeComment:            classSafe,
	ChangeCreateExtension:    classSafe,
}

// support is what one engine does with one kind of change.
type support uint8

const (
	// supportRuns: the planner writes the change and the run applies it.
	supportRuns support = iota + 1
	// supportSkipped: the engine has no such object, a comment on SQLite or
	// an extension outside Postgres, so a difference of this kind is never
	// planned and never reported (a run there refuses Config.Extensions
	// before it plans).
	supportSkipped
	// supportNotInPhase1: phase 1 does not make this change on the engine,
	// whether it needs a table rebuild or a MODIFY COLUMN or has a plain
	// statement not built yet (changeEngines says which), so it is refused
	// with ErrNotInPhase1 naming the engine (decision A21).
	supportNotInPhase1
	// supportNotBuilt: the engine makes this change in phase 1, but this
	// version of the planner does not write it yet, so it is refused naming
	// the kind. Every kind with this support is on the engine-case
	// detector's list of kinds still to come, and the list is empty when
	// phase 1 is done.
	supportNotBuilt
)

// engineSupport is what each engine the ledger runs on does with one kind.
type engineSupport struct{ postgres, sqlite, mysql support }

// on is the support of the engine named by render.DialectName; an engine
// with no ledger never reaches the planner, so it is zero.
func (s engineSupport) on(engine string) support {
	switch engine {
	case render.DialectPostgres:
		return s.postgres
	case render.DialectSQLite:
		return s.sqlite
	case render.DialectMySQL:
		return s.mysql
	}
	return 0
}

// changeEngines is what every engine does with every kind. Phase 1 makes
// every kind on Postgres, and only CREATE TABLE and ADD COLUMN on SQLite and
// MySQL; phase 2 makes every SQLite kind but adding an index (plain
// statements, or the table rebuild of plan_sqlite.go), and SQLite skips
// rebuild index and validate constraint, which never arise there. Every
// supportNotInPhase1 entry below is what phase 2 still has to do, for one of
// three reasons:
//
//   - the engine needs a statement phase 1 does not write: SQLite changes a
//     default, nullability, type, foreign key or check, and drops or renames
//     a constraint, only by rebuilding the table; MySQL changes nullability,
//     a type or a column's comment only by MODIFY COLUMN, which restates the
//     whole column and so must be rendered from the catalogue's column, and
//     renames a constraint only by dropping and adding it;
//   - the engine has a plain statement for it (an index built, dropped or
//     renamed, on SQLite by dropping and building it again; a table or
//     column renamed or dropped; on MySQL a default set or dropped, a
//     foreign key or check added or dropped), but phase 1 neither renders
//     it from the declaration nor has an engine case for it there, and the
//     ratchet lets a kind run only with one;
//   - the difference never arises there: neither engine leaves an index
//     invalid or holds a constraint NOT VALID, so rebuild index and validate
//     constraint are listed only to keep the table complete.
//
// A comment is skipped on SQLite, which has none, and an extension outside
// Postgres; MySQL writes a comment inline, so CREATE TABLE and ADD COLUMN
// carry it.
var changeEngines = map[ChangeKind]engineSupport{
	ChangeCreateTable:        {supportRuns, supportRuns, supportRuns},
	ChangeAddColumn:          {supportRuns, supportRuns, supportRuns},
	ChangeAddIndex:           {supportRuns, supportNotInPhase1, supportNotInPhase1},
	ChangeRebuildIndex:       {supportRuns, supportSkipped, supportNotInPhase1},
	ChangeReplaceIndex:       {supportRuns, supportRuns, supportNotInPhase1},
	ChangeSetDefault:         {supportRuns, supportRuns, supportNotInPhase1},
	ChangeDropDefault:        {supportRuns, supportRuns, supportNotInPhase1},
	ChangeSetNotNull:         {supportRuns, supportRuns, supportNotInPhase1},
	ChangeDropNotNull:        {supportRuns, supportRuns, supportNotInPhase1},
	ChangeAlterType:          {supportRuns, supportRuns, supportNotInPhase1},
	ChangeAddForeignKey:      {supportRuns, supportRuns, supportNotInPhase1},
	ChangeAddCheck:           {supportRuns, supportRuns, supportNotInPhase1},
	ChangeReplaceCheck:       {supportRuns, supportRuns, supportNotInPhase1},
	ChangeValidateConstraint: {supportRuns, supportSkipped, supportNotInPhase1},
	ChangeRenameTable:        {supportRuns, supportRuns, supportNotInPhase1},
	ChangeRenameColumn:       {supportRuns, supportRuns, supportNotInPhase1},
	ChangeRenameIndex:        {supportRuns, supportRuns, supportNotInPhase1},
	ChangeRenameConstraint:   {supportRuns, supportRuns, supportNotInPhase1},
	ChangeDropTable:          {supportRuns, supportRuns, supportNotInPhase1},
	ChangeDropColumn:         {supportRuns, supportRuns, supportNotInPhase1},
	ChangeDropIndex:          {supportRuns, supportRuns, supportNotInPhase1},
	ChangeDropConstraint:     {supportRuns, supportRuns, supportNotInPhase1},
	ChangeComment:            {supportRuns, supportSkipped, supportNotInPhase1},
	ChangeCreateExtension:    {supportRuns, supportSkipped, supportSkipped},
}

// ErrNotInPhase1 is a difference a run found on SQLite or MySQL that phase 1
// does not change there: on those engines it creates tables and adds
// columns, and refuses every other kind of change naming the kind and the
// engine, whether the engine would need a table rebuild (SQLite) or a
// MODIFY COLUMN restating the whole column (MySQL), or has a plain statement
// phase 1 does not write yet (changeEngines lists which). The database is
// left as it is; change it by hand, or keep the definition as the database
// has it.
var ErrNotInPhase1 = errors.New("migrate: this change is not made on this engine in phase 1")
