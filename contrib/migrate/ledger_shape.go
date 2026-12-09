package migrate

import "strconv"

// The central ledger keeps more than hand-written migrations: the migrator
// that compares an application's table definitions with the live database
// records in the same table each change it applied, the state each owner
// reached, and the statements, steps and extensions it ran. Those rows need
// columns the original four do not have, and kinds of row that a released
// Ledger must not mistake for migrations it does not know. This file fixes
// that shape: the columns, the closed sets of kind and effect, and how each
// kind of row is named. It is fixed once, because every release ever deployed
// against a database reads it.

// The ledger's columns beyond the original four, all nullable so a row the
// original four describe completely, every row Apply and Adopt write, stays
// valid. Each is added to an existing table by its own guarded statement
// (ledger_upgrade.go), and read only where the catalogue shows it.
const (
	// colSeq orders every row of the ledger: the last seq plus one, taken
	// under the lock. NULL on a row written without one.
	colSeq = "seq"
	// colKind is the row's RowKind; NULL is RowMigration.
	colKind = "kind"
	// colGeneration is the owner's generation the row was written under.
	colGeneration = "generation"
	// colEffect is a change row's Effect.
	colEffect = "effect"
	// colDetail is the change in one line, starting with the object's path.
	colDetail = "detail"
	// colAppliedBy is the program that wrote the row: its module path and
	// version.
	colAppliedBy = "applied_by"
	// colState is a state row's canonical encoding of the owner's
	// definitions.
	colState = "state"
)

// RowKind is what a ledger row records. It is a closed set: a row of a kind
// this release does not name was written by a newer one, and is read with its
// kind as written and never judged unknown, so a kind added later cannot stop
// an older release from starting.
type RowKind string

// The kinds of ledger row. A row written before the kind column existed,
// which is every row Apply and Adopt write, has none, and reads as
// RowMigration.
const (
	// RowMigration is a hand-written migration that ran, named by the
	// migration and checksummed by Checksum.
	RowMigration RowKind = "migration"
	// RowBaseline is a migration adopted from another ledger: it counts as
	// applied for a migration of the same name and is never judged unknown.
	RowBaseline RowKind = "baseline"
	// RowState is the state an owner's definitions reached, named
	// state/<seq>.
	RowState RowKind = "state"
	// RowChange is one change the migrator applied, named change/<seq>, with
	// its Effect.
	RowChange RowKind = "change"
	// RowExtension is an extension the run created or updated, named
	// extension/<name>.
	RowExtension RowKind = "extension"
	// RowStatement is a statement the run executed once or on a change,
	// named statement/<name>.
	RowStatement RowKind = "statement"
	// RowStep is a Go step that ran, named step/<name>/<version>.
	RowStep RowKind = "step"
	// RowFile is a versioned migration file Up applied, or is applying,
	// under the owner "app", named file/<version>, checksummed by the file's
	// hash, its detail `file "<version>_<name>": <k> of <n> operations`:
	// written in the transaction of the file's first operation and updated
	// in each later one's, so an interrupted file resumes after the last
	// operation it counts. Neither a migration row nor a change row, so a
	// release before versioned mode never judges it.
	RowFile RowKind = "file"
)

// Effect is what a change row's change does to code that does not know it: an
// additive change leaves the schema usable by an older release, a breaking
// one does not. It is a closed set, and only EffectBreaking makes an older
// release refuse the database; a row with no effect, or one this release does
// not name, does not.
type Effect string

// The effects of a change.
const (
	// EffectAdditive is a change an older release can run beside: a new
	// table, a new nullable column, a new index.
	EffectAdditive Effect = "additive"
	// EffectBreaking is a change an older release cannot run beside: a
	// dropped or renamed column, a narrowed type, a new constraint its writes
	// may violate.
	EffectBreaking Effect = "breaking"
)

// The row names of the kinds that are not named by their author. A change and
// a state are named by the ledger's sequence, never by a checksum: a
// definition that returns to an earlier state would otherwise name a second
// row like the first, which the primary key refuses, and every start after it
// would fail.

// stateRowName is the name of the state row written at seq.
func stateRowName(seq int64) string { return "state/" + strconv.FormatInt(seq, 10) }

// changeRowName is the name of the change row written at seq.
func changeRowName(seq int64) string { return "change/" + strconv.FormatInt(seq, 10) }

// statementRowName is the name of the row recording the statement name.
func statementRowName(name string) string { return "statement/" + name }

// stepRowName is the name of the row recording version of the Go step name.
func stepRowName(name string, version int) string {
	return "step/" + name + "/" + strconv.Itoa(version)
}

// extensionRowName is the name of the row recording the extension name.
func extensionRowName(name string) string { return "extension/" + name }

// judged reports whether a row is one Apply's RefuseUnknown and Status judge
// against the migrations they are given: a hand-written migration, and a
// change that breaks code which does not know it. Every other row, a state,
// an additive change, a baseline, a statement, a step, an extension or a kind
// a newer release added, leaves a schema the given code can run on, so a
// release that ran before the migrator wrote such rows still starts on the
// database after it did.
func (r AppliedMigration) judged() bool {
	return r.Kind == RowMigration || r.breaking()
}
