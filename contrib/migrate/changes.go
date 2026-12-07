package migrate

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/ddl"
)

// What a run returns: the changes it applied or would apply, what it left in
// place, and, per owner, how the database stands against this release.

// Change is one change a run applies to bring an owner's tables to their
// definitions, or one hand-written migration, statement or Go step it runs:
// what Auto applied and PlanDB would apply, in the order they run.
type Change struct {
	// Owner is the contribution the change belongs to, or "app" for an
	// extension the application declares (Config.Extensions).
	Owner string
	// Kind is what the change does to the database; zero for a hand-written
	// migration, a statement or a step, whose Object is migration "<name>",
	// statement "<name>" or step "<name>".
	Kind ChangeKind
	// Object is the path of the object the change is about, in the
	// canonical encoding's form: table "widgets" column "note".
	Object string
	// Effect is what the change does to code that does not know it; empty
	// for a hand-written migration, a statement or a step, whose effect the
	// run cannot know.
	Effect Effect
	// Generation is the owner's generation the change is applied under; zero
	// for the application's own changes.
	Generation int
	// Detail says what the change does in one line, starting with its kind:
	// "add column, nullable", "run once", "Go step, version 2"; empty for a
	// hand-written migration.
	Detail string
	// Rewrites is true when the engine rewrites the whole table to make the
	// change, holding its strongest lock throughout; Detail says why.
	Rewrites bool
	// Script is the change's statements, with the flags the runner honours;
	// empty for a Go step, whose work is a function.
	Script ddl.Script
}

// export is the change as a caller sees it.
func (c change) export() Change {
	return Change{
		Owner: c.owner, Kind: c.changeKind, Object: c.path, Effect: c.effect, Generation: int(c.generation),
		Detail: c.detail, Rewrites: c.rewrites, Script: slices.Clone(c.script),
	}
}

// Changes is a run's changes in the order they run, owner by owner in
// foreign-key order and each owner's hand-written migrations first: what
// PlanDB returns and Result.Applied holds.
type Changes []Change

// SQL is every statement of every change, in order: the plan as SQL for the
// database's dialect, for a person to read or a DBA to run. A statement's
// flags and SkipIf guard are not in the text; each Change's Script holds
// them.
func (cs Changes) SQL() []string {
	var out []string
	for _, c := range cs {
		for _, st := range c.Script {
			out = append(out, st.SQL)
		}
	}
	return out
}

// Text is the changes as a person reads them: each owner with its
// generation (the application's own changes under "app", which has none),
// then each change's object and detail with its statements indented beneath
// it, or "nothing to apply" for none.
//
//	acme/widgets generation 2
//	  table "widgets" column "color": add column, nullable
//	    ALTER TABLE "widgets" ADD COLUMN "color" text NULL
func (cs Changes) Text() string {
	if len(cs) == 0 {
		return "nothing to apply\n"
	}
	var b strings.Builder
	for i, c := range cs {
		switch {
		case i > 0 && c.Owner == cs[i-1].Owner:
		case c.Owner == appOwner:
			// The application's own changes, its extensions, belong to no
			// contribution and so to no generation.
			b.WriteString(appOwner + "\n")
		default:
			fmt.Fprintf(&b, "%s generation %d\n", c.Owner, c.Generation)
		}
		b.WriteString("  ")
		b.WriteString(c.Object)
		if c.Detail != "" {
			b.WriteString(": ")
			b.WriteString(c.Detail)
		}
		b.WriteString("\n")
		for _, st := range c.Script {
			b.WriteString("    ")
			b.WriteString(strings.ReplaceAll(st.SQL, "\n", "\n    "))
			b.WriteString("\n")
		}
	}
	return b.String()
}

// Result is what Auto did: the changes it applied, what it left in place and
// reported, and the owners for which this release is older than the
// database. Auto returns it with its error too, holding what was applied
// before the run stopped.
type Result struct {
	// Applied is every change applied, in order; empty under DryRun.
	Applied Changes
	// Adopted is every row the run adopted from Config.Legacy as a baseline
	// row, in the order it adopted them; empty under DryRun, and once every
	// row is adopted.
	Adopted []AdoptedRow
	// Completed is every migration the run recorded in a legacy ledger that
	// did not hold it (LegacyLedger.Complete), in the order it wrote them;
	// empty under DryRun, and once every such ledger is complete.
	Completed []CompletedRow
	// Findings is everything the run left in place and reported: objects no
	// definition declares, retired objects, hand-written migrations whose
	// script and Once statements whose text changed after they ran, and
	// what differs at an owner this
	// release is older for. A refusal is here too when the run stopped on
	// it.
	Findings []Finding
	// Older is every owner for which this release is older than the
	// database, which the run changed nothing for and started beside under
	// Config.Newer.
	Older []OwnerBehind
}

// OwnerStatus is how one owner stands, as Inspect reads it without changing
// anything: the generations, the ledger's rows, what Auto would apply, and
// whether Auto would start. It is what a version gate decides on, one owner
// at a time, from one read of the ledger. The application's own rows, its
// extensions, are the status of the owner "app", which has no generation.
type OwnerStatus struct {
	// Owner is the contribution's owner, or "app" for the extensions
	// Config.Extensions declares.
	Owner string
	// Generation is this release's generation of the owner.
	Generation int
	// Recorded is the highest generation the ledger records for the owner,
	// zero when no row records one.
	Recorded int64
	// Newer is true when the database is newer than this release for the
	// owner: a higher generation recorded, or a hand-written migration this
	// release does not list. Auto changes nothing for such an owner.
	Newer bool
	// Breaking is every breaking change recorded under a generation above
	// Generation, oldest first.
	Breaking []AppliedMigration
	// Unknown is every hand-written migration the ledger records for the
	// owner that the contribution does not list, oldest first.
	Unknown []AppliedMigration
	// Applied is every ledger row of the owner, oldest first, as the ledger
	// holds it.
	Applied []AppliedMigration
	// Adopting is every row Config.Legacy's ledgers would adopt for the
	// owner, which Auto adopts before it changes anything else for it: the
	// adoption's dry run. The status already counts these rows as baseline
	// rows, so a migration they record is neither Unknown nor Pending. Empty
	// once adopted, and when the adoption is refused, which Refusal says.
	Adopting []AdoptedRow
	// Completing is every migration Auto would record for the owner in a
	// legacy ledger that does not hold it (LegacyLedger.Complete), after the
	// owner's changes and before its state row: the completion's dry run.
	// Like Adopting it writes only ledger rows, so it is not Pending, and
	// Check passes without it. Empty once complete, and when Newer or
	// refused.
	Completing []CompletedRow
	// Changed names every hand-written migration recorded with another
	// checksum than its script has now, and, by its row's name
	// statement/<name>, every Once statement whose text changed after it
	// ran; Auto reports each and leaves it as it ran.
	Changed []string
	// Pending is what Auto would apply for the owner, its hand-written
	// migrations first and its statements and steps last; empty when Newer.
	// When Refusal is set Auto applies none of it. A statement Auto would
	// record without running is not here but in Recording, since it changes
	// nothing but the ledger, so a status gate that refuses on Pending passes
	// on a database that needs only rows written.
	Pending Changes
	// Recording is every Once statement Auto would record for the owner
	// without running it, in the order it would: a statement whose DoneBy or
	// IsMigration names a hand-written migration the ledger records, the
	// rows Adopting would make counted. Each change has the detail "done by
	// migration ..., recorded without running" and no script. It is the
	// statements' dry run, as Adopting is the adoption's: Auto writes each
	// one's row and lists it in Result.Applied, and nothing else changes.
	// Empty once recorded, and when Newer.
	Recording Changes
	// Findings is what the plan found besides its changes, refusals
	// included.
	Findings []Finding
	// Refusal is the error Auto would stop with at this owner: ErrRefused,
	// ErrNewerDatabase, ErrUnknownMigration, or the error adopting its
	// legacy ledgers would stop with (ErrChecksumMismatch, a Translate's
	// error); nil when Auto would run.
	Refusal error
}
