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
	// Config.AllowDrop or retired Always: in the change's transaction, or CONCURRENTLY and
	// alone when the retirement says Concurrently.
	ChangeDropIndex
	// ChangeDropConstraint drops a foreign key, check or UNIQUE constraint
	// the owner retired (RetireConstraint), under Config.AllowDrop or retired
	// Always.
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
	// ChangeCreateEnum creates a native Postgres enum an owner declares
	// (Contribution.Enums) that the database lacks, before any of the
	// owner's table changes.
	ChangeCreateEnum
	// ChangeAddEnumValue adds one declared label an enum lacks, ALTER TYPE
	// ... ADD VALUE after the declared label before it, or before the first
	// label the type has, so the declared order is kept. Each label is a
	// change of its own, committed before any change that may use it:
	// Postgres refuses a label in the transaction that added it.
	ChangeAddEnumValue
	// ChangeDropExtension drops an extension a run created that nothing
	// declares or requires any more, only from Prune with
	// Pruning.DropExtensions, recorded under the ledger owner "app". It never
	// cascades, so Postgres refuses it while an object uses the extension,
	// and the change rolls back. Auto never makes it.
	ChangeDropExtension
	// ChangeMoveTable records that a declared table was another owner's
	// (Contribution.Moves): it runs no statement, and its row is the
	// history of the move.
	ChangeMoveTable
	// ChangeAlterCollation changes a column's collation to the declared one,
	// or back to the one a column that states none takes, when the
	// definition's collation changed since the owner's recorded state:
	// Postgres ALTER COLUMN ... TYPE ... COLLATE, MySQL MODIFY COLUMN, the
	// SQLite rebuild. It is breaking, since every comparison, sort and key
	// on the column changes meaning, and checked first: rows a primary or
	// unique key holds apart that the new collation makes equal refuse it.
	// A collation the column has that no definition declared is drift, which
	// is refused, never changed.
	ChangeAlterCollation
	// ChangeAlterGenerated changes a generated column's expression to the
	// declared one: Postgres ALTER COLUMN ... SET EXPRESSION (17 and later),
	// MySQL MODIFY COLUMN, the SQLite rebuild, which also makes a stored
	// column virtual and back. It is breaking, since a release from before it
	// reads values it does not expect; no value is lost, each is computed
	// again.
	ChangeAlterGenerated
	// ChangeAlterSetting changes what a table, a column, an index or a
	// constraint is beside its definition's own fields (schema.Setting), to
	// what the definition states now: on Postgres ALTER TABLE and ALTER INDEX
	// ... SET and RESET of a storage parameter, ALTER COLUMN ... SET STORAGE
	// and SET COMPRESSION, ALTER CONSTRAINT of a foreign key's deferral; on
	// MySQL MODIFY COLUMN, ALTER INDEX ... INVISIBLE and ALTER CHECK ...
	// ENFORCED; on SQLite the rebuild, for STRICT, WITHOUT ROWID,
	// AUTOINCREMENT, ON CONFLICT and a foreign key's deferral. An index whose
	// setting no statement changes in place is a ChangeReplaceIndex, and what
	// no plan changes is refused or reported, never passed over.
	ChangeAlterSetting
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
	ChangeCreateEnum:         "create enum",
	ChangeAddEnumValue:       "add enum value",
	ChangeDropExtension:      "drop extension",
	ChangeMoveTable:          "move table",
	ChangeAlterCollation:     "alter collation",
	ChangeAlterGenerated:     "alter generated",
	ChangeAlterSetting:       "alter setting",
}

// String is the kind's name, "add column". The zero value is "authored": it is
// the kind of every change the planner did not derive, a hand-written
// migration, a run-once statement or a Go step, whose Object says which
// (migration "<name>", statement "<name>", step "<name>"); printing a run's
// Applied once said "unknown change kind" on each of those rows. A value
// outside the set is "unknown change kind".
func (k ChangeKind) String() string {
	if k == 0 {
		return zeroKindName
	}
	if n, ok := changeKindNames[k]; ok {
		return n
	}
	return "unknown change kind"
}

// zeroKindName is the name of the zero ChangeKind, the kind of an authored
// change; see String.
const zeroKindName = "authored"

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
	// Config.AllowDrop or retired Always, or on what Prune drops after an operator confirmed
	// it, and is breaking.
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
	ChangeCreateEnum:         classSafe,
	ChangeAddEnumValue:       classSafe,
	ChangeDropExtension:      classDrop,
	ChangeMoveTable:          classSafe,
	ChangeAlterCollation:     classDataChecked,
	ChangeAlterGenerated:     classSafe,
	ChangeAlterSetting:       classSafe,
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
// every kind on Postgres, and only CREATE TABLE, ADD COLUMN and an added
// index on SQLite and MySQL; phase 2 makes every kind on SQLite (plain
// statements, or the table rebuild of plan_sqlite.go) and on MySQL (plain
// statements, a column's changes by one MODIFY COLUMN, plan_mysql.go). Both
// skip rebuild index and validate constraint, which never arise there:
// neither engine leaves an index invalid or holds a constraint NOT VALID. A
// comment is skipped on SQLite, which has none, and an extension, created or
// dropped, outside Postgres. A kind runs on an engine only with its engine case there, which
// the ratchet (TestChangeKinds_HaveEngineCases) holds every supportRuns
// entry to.
var changeEngines = map[ChangeKind]engineSupport{
	ChangeCreateTable:        {supportRuns, supportRuns, supportRuns},
	ChangeAddColumn:          {supportRuns, supportRuns, supportRuns},
	ChangeAddIndex:           {supportRuns, supportRuns, supportRuns},
	ChangeRebuildIndex:       {supportRuns, supportSkipped, supportSkipped},
	ChangeReplaceIndex:       {supportRuns, supportRuns, supportRuns},
	ChangeSetDefault:         {supportRuns, supportRuns, supportRuns},
	ChangeDropDefault:        {supportRuns, supportRuns, supportRuns},
	ChangeSetNotNull:         {supportRuns, supportRuns, supportRuns},
	ChangeDropNotNull:        {supportRuns, supportRuns, supportRuns},
	ChangeAlterType:          {supportRuns, supportRuns, supportRuns},
	ChangeAddForeignKey:      {supportRuns, supportRuns, supportRuns},
	ChangeAddCheck:           {supportRuns, supportRuns, supportRuns},
	ChangeReplaceCheck:       {supportRuns, supportRuns, supportRuns},
	ChangeValidateConstraint: {supportRuns, supportSkipped, supportSkipped},
	ChangeRenameTable:        {supportRuns, supportRuns, supportRuns},
	ChangeRenameColumn:       {supportRuns, supportRuns, supportRuns},
	ChangeRenameIndex:        {supportRuns, supportRuns, supportRuns},
	ChangeRenameConstraint:   {supportRuns, supportRuns, supportRuns},
	ChangeDropTable:          {supportRuns, supportRuns, supportRuns},
	ChangeDropColumn:         {supportRuns, supportRuns, supportRuns},
	ChangeDropIndex:          {supportRuns, supportRuns, supportRuns},
	ChangeDropConstraint:     {supportRuns, supportRuns, supportRuns},
	ChangeComment:            {supportRuns, supportSkipped, supportRuns},
	ChangeCreateExtension:    {supportRuns, supportSkipped, supportSkipped},
	ChangeCreateEnum:         {supportRuns, supportSkipped, supportSkipped},
	ChangeAddEnumValue:       {supportRuns, supportSkipped, supportSkipped},
	ChangeDropExtension:      {supportRuns, supportSkipped, supportSkipped},
	ChangeMoveTable:          {supportRuns, supportRuns, supportRuns},
	ChangeAlterCollation:     {supportRuns, supportRuns, supportRuns},
	ChangeAlterGenerated:     {supportRuns, supportRuns, supportRuns},
	ChangeAlterSetting:       {supportRuns, supportRuns, supportRuns},
}

// ErrNotInPhase1 is something a run on SQLite or MySQL does not make there:
// an extension the application declares (Config.Extensions), which only
// Postgres has. Phase 1 refused every change kind but a created table, an
// added column and an added index there with it (decision A21); phase 2
// makes every kind on both engines, a key written inside a MySQL CREATE
// TABLE added to a table that exists included. The database is left as it
// is.
var ErrNotInPhase1 = errors.New("migrate: this change is not made on this engine in phase 1")
