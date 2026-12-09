package migrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// Generations: an older release never moves the schema back.
//
// During a rolling deploy, a rollback, or when one pod of the previous
// release restarts, two releases share one database. Each states the
// generation of every owner's definitions (Contribution.Generation), and
// every ledger row records the generation it was written under. Before an
// owner is planned, its generation is judged against the highest generation
// over all of the owner's rows:
//
//   - higher: a new release, planned and applied;
//   - the same: planned and applied as usual, since drift or a configuration
//     change needs no new release;
//   - lower: an older release. It changes nothing for the owner, because what
//     it would apply is the newer release's work undone, and NewerPolicy says
//     whether it may still start.
//
// The highest generation is read over every row, not only the state rows,
// because the state row is written last (decision A5): a run that stopped
// after a change and before its state row has still recorded the newer
// generation, on the change's row.

// NewerPolicy is what a release does at an owner for which the database is
// newer: whether it starts, beside a schema a newer release moved on. It is a
// closed set, and its zero value is the default, NewerRefuseBreaking.
type NewerPolicy uint8

// The policies for an owner the database is newer for.
const (
	// NewerRefuseBreaking starts when every change recorded after this
	// release's generation is additive, and refuses with ErrNewerDatabase
	// when one is breaking (a rename, a drop, a narrowing), because this
	// release's queries would fail on the newer schema. It is the default:
	// a rollback across additive changes is the ordinary case and must
	// start.
	NewerRefuseBreaking NewerPolicy = iota
	// NewerRefuse refuses with ErrNewerDatabase on any newer generation, for
	// an application that never runs two releases on one database.
	NewerRefuse
	// NewerAllow always starts, and reports the breaking changes it starts
	// beside in OwnerBehind, for an application that knows its older
	// release does not use what they changed.
	NewerAllow
)

// valid reports whether p is one of the three policies.
func (p NewerPolicy) valid() bool { return p <= NewerAllow }

// ErrNewerDatabase is a release refusing to start at an owner for which the
// database holds a newer generation, under its NewerPolicy. The error names
// the owner, both generations and every breaking change recorded after this
// release's generation. Nothing of the owner was changed.
var ErrNewerDatabase = errors.New("migrate: the database is newer than this release")

// errUnknownNewerPolicy is a NewerPolicy that is none of the three.
var errUnknownNewerPolicy error = invalid("migrate: the NewerPolicy is not NewerRefuseBreaking, NewerRefuse or NewerAllow")

// OwnerBehind is an owner for which this release is older than the database,
// by a higher generation recorded or a hand-written migration it does not
// list: the release changed nothing for it, and started under its
// NewerPolicy.
type OwnerBehind struct {
	// Owner is the contribution's owner.
	Owner string
	// Generation is this release's generation of the owner.
	Generation int
	// Recorded is the highest generation the ledger records for the owner,
	// above Generation.
	Recorded int64
	// Breaking is every breaking change recorded for the owner under a
	// generation above Generation, oldest first: what this release runs
	// beside under NewerAllow. Empty under the other policies, which refuse
	// rather than start beside one.
	Breaking []AppliedMigration
	// Unknown is every hand-written migration the ledger records for the
	// owner that the contribution does not list, oldest first. A newer
	// release ran it, and what it did is unknown, so it is judged like a
	// breaking change: only NewerAllow starts beside it, and Recorded may
	// then equal Generation.
	Unknown []AppliedMigration
}

// ownerVerdict is how a release's generation of an owner compares with the
// database's.
type ownerVerdict uint8

const (
	// ownerNew is a generation above every recorded one, or an owner with no
	// row recording a generation.
	ownerNew ownerVerdict = iota + 1
	// ownerSame is the highest recorded generation.
	ownerSame
	// ownerOlder is a generation below the highest recorded one.
	ownerOlder
)

// judgement is an owner's generation judged against its ledger rows.
type judgement struct {
	verdict ownerVerdict
	// recorded is the highest generation over the owner's rows, zero when
	// none records one.
	recorded int64
	// breaking is every breaking change row of the owner recorded under a
	// generation above the contributed one, oldest first; empty unless the
	// verdict is ownerOlder.
	breaking []AppliedMigration
}

// behind is the judgement as an OwnerBehind for owner at contributed.
func (j judgement) behind(owner string, contributed int) OwnerBehind {
	if j.verdict != ownerOlder {
		return OwnerBehind{}
	}
	return OwnerBehind{Owner: owner, Generation: contributed, Recorded: j.recorded, Breaking: j.breaking}
}

// judgeOwner judges the contributed generation of owner against rows, the
// ledger's rows in Applied's order (rows of other owners are skipped), and
// refuses with ErrNewerDatabase where policy says this release must not
// start. It reads no database, so the rule is tested without one. A
// contributed generation of 1 or more is the caller's to check; validation
// refuses any other before an owner is judged.
func judgeOwner(owner string, rows []AppliedMigration, contributed int, policy NewerPolicy) (judgement, error) {
	if !policy.valid() {
		return judgement{}, fmt.Errorf("%w: %d", errUnknownNewerPolicy, policy)
	}
	gen := int64(contributed)
	var j judgement
	for _, r := range rows {
		if r.Owner == owner {
			j.recorded = max(j.recorded, r.Generation)
		}
	}
	switch {
	case j.recorded < gen:
		j.verdict = ownerNew
		return j, nil
	case j.recorded == gen:
		j.verdict = ownerSame
		return j, nil
	}
	j.verdict = ownerOlder
	for _, r := range rows {
		if r.Owner == owner && gen < r.Generation && r.breaking() {
			j.breaking = append(j.breaking, r)
		}
	}
	switch {
	case policy == NewerRefuse:
		return j, newerDatabase(owner, gen, j, "NewerRefuse refuses every newer generation")
	case policy == NewerRefuseBreaking && len(j.breaking) > 0:
		return j, newerDatabase(owner, gen, j, "a breaking change was recorded after this release's generation (NewerRefuseBreaking)")
	}
	return j, nil
}

// newerDatabase is ErrNewerDatabase for owner at gen, with why and every
// breaking change j found.
func newerDatabase(owner string, gen int64, j judgement, why string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: this release has generation %d, the database has generation %d; %s", owner, gen, j.recorded, why)
	for _, r := range j.breaking {
		fmt.Fprintf(&b, "; recorded under generation %d: %s", r.Generation, r.Name)
		if r.Detail != "" {
			b.WriteString(" ")
			b.WriteString(r.Detail)
		}
		b.WriteString(" (breaking)")
	}
	return fmt.Errorf("%w: %s", ErrNewerDatabase, b.String())
}

// breaking reports whether the row is a change that breaks code which does
// not know it, the one kind of row that makes an older release refuse a
// database under NewerRefuseBreaking, and that Apply's RefuseUnknown judges
// besides migrations.
func (r AppliedMigration) breaking() bool {
	return r.Kind == RowChange && r.Effect == EffectBreaking
}

// The owner's state is the canonical encoding of its definitions, recorded in
// a state row whenever the owner reaches a new one: what lets a later run tell
// a definition that changed from a catalogue that only prints it differently.
// It is written after the owner's last change, never before its first, so a
// run that stops part-way leaves the previous state recorded and the next run
// still sees every difference against it (decision A5).

// StateChecksum is the checksum of the owner's state in dialect d: the
// canonical encoding of every table's Describe, of the owner's Renames and
// Retired hints, and of what decides whether its statements run (each Once
// by its name, each OnChange by its name and the checksum of its text in d,
// each Step by its name and version), in the engine d names, as the owner's
// state row records it. It changes exactly when what the tables define, the
// hints say or the statements would run changes, and not with their order or
// with how a sqlb release renders a table, which is what makes it the record
// migratetest.Generations keeps beside each generation. A nil table, a table
// whose Describe fails, two tables or statements of one name, a hint naming
// no object the owner declares, a statement that does not render and a
// dialect that names no engine are errors.
func (c Contribution) StateChecksum(d render.Dialect) (string, error) {
	state, err := ownerState(d, c)
	if err != nil {
		return "", err
	}
	return checksumD1(state), nil
}

// ownerState is the canonical encoding of c's tables, hints and statements in
// dialect d.
func ownerState(d render.Dialect, c Contribution) (string, error) {
	tables := make([]schema.Table, 0, len(c.Tables))
	for i, t := range c.Tables {
		if isNil(t) {
			return "", fmt.Errorf("%w: %s, table %d", ErrNilTable, c.Owner, i)
		}
		desc, err := t.Describe()
		if err != nil {
			return "", fmt.Errorf("migrate: %s: %w", c.Owner, err)
		}
		tables = append(tables, desc)
	}
	extends, err := extensionDescriptions(d, c)
	if err != nil {
		return "", fmt.Errorf("migrate: %w", err)
	}
	h, err := newHints(append(slices.Clone(tables), descriptions(extends)...), c.Renames, c.Retired)
	if err != nil {
		return "", fmt.Errorf("%w (owner %s)", err, c.Owner)
	}
	state, err := canonicalEncoding(d, tables, h, descriptions(extends)...)
	if err != nil {
		return "", fmt.Errorf("%w (owner %s)", err, c.Owner)
	}
	enums, err := describeEnums(c)
	if err != nil {
		return "", err
	}
	enumLines, err := enumsEncoding(enums)
	if err != nil {
		return "", fmt.Errorf("%w (owner %s)", err, c.Owner)
	}
	stmts, err := statementsEncoding(d, c.Statements)
	if err != nil {
		return "", fmt.Errorf("migrate: %s: %w", c.Owner, err)
	}
	return state + enumLines + stmts, nil
}

// stateChange is the change that records c's state in dialect d under its
// generation: a row and no statements, applied by the runner like any change,
// so it takes the lock, finds the ledger where the plan left it, and takes
// the next seq. A run applies it after the owner's last change, or alone when
// only the state changed, never before the owner's first.
func stateChange(d render.Dialect, c Contribution) (change, error) {
	state, err := ownerState(d, c)
	if err != nil {
		return change{}, err
	}
	detail := fmt.Sprintf("%d tables", len(c.Tables))
	if len(c.Enums) > 0 {
		detail += fmt.Sprintf(", %d enums", len(c.Enums))
	}
	if len(c.Extend) > 0 {
		detail += fmt.Sprintf(", %d extended", len(c.Extend))
	}
	if len(c.Statements) > 0 {
		detail += fmt.Sprintf(", %d statements", len(c.Statements))
	}
	return change{
		owner: c.Owner, kind: RowState, path: "state", generation: int64(c.Generation),
		detail: detail, state: state,
	}, nil
}
