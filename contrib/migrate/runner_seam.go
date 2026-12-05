package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
)

// The change runner has no exported entry point of its own: changes come from
// the planner, and Auto, the one call an application makes, is what runs
// them. Until those exist the runner's proofs on real databases still have to
// reach it, and they live in contrib/migrate/enginetest, a module of their own
// so the database drivers they open stay out of this one, where an unexported
// name cannot be reached. TestChange, Ledger.ApplyTestChange,
// Ledger.ApplyTestState, Ledger.JudgeTestOwner and PlanTest are that reach, and nothing
// else: they exist for those tests, carry no compatibility promise, and go
// when Auto runs changes and judges generations.

// TestChange is one hand-built change for Ledger.ApplyTestChange, with the
// ledger position it was planned against.
type TestChange struct {
	// Owner, Path, Table, Detail, Effect, Generation, Script and Check are
	// the change: whose it is, the object it is about, the relation it locks
	// (quoted and qualified, for naming the sessions holding it when it times
	// out), what it does, its effect on code that does not know it, the
	// generation it is applied under, its statements and an optional check
	// that refuses it by returning an error.
	Owner, Path, Table, Detail string
	Effect                     Effect
	Generation                 int64
	Script                     ddl.Script
	Check                      func(ctx context.Context, q sqlb.DBTX) error
	// PlannedSeq and PlannedCount are where the ledger stood when the change
	// was planned: max(seq), zero when no row has one, and count(*).
	PlannedSeq, PlannedCount int64
}

// ApplyTestChange is a run of one change on conn under cfg: the ledger's lock
// held for the run when it is a plain Locker, then the change applied and
// recorded as Auto applies each change. It reports true when the change ran,
// and false with a nil error when the ledger had moved from the planned
// position, which leaves the database as it was. The ledger table must exist
// in its current shape, as Apply leaves it. It exists for this module's engine
// tests only; see TestChange.
func (l Ledger) ApplyTestChange(ctx context.Context, conn *sql.Conn, cfg Config, c TestChange) (bool, error) {
	if l.dialect == nil {
		return false, fmt.Errorf("%w: a zero Ledger; use NewLedger", ErrNoLedgerDialect)
	}
	ch := change{owner: c.Owner, kind: RowChange, path: c.Path, table: c.Table, effect: c.Effect, generation: c.Generation, detail: c.Detail, script: c.Script, check: c.Check}
	return l.applyTest(ctx, conn, cfg, ch, fingerprint{seq: c.PlannedSeq, count: c.PlannedCount})
}

// ApplyTestState is a run that writes one owner's state row on conn under
// cfg, as Auto writes it after the owner's last change: the contribution's
// state in the ledger's dialect, under its generation, at the next seq when
// the ledger still stands at (plannedSeq, plannedCount). It reports what
// ApplyTestChange reports. It exists for this module's engine tests only;
// see TestChange.
func (l Ledger) ApplyTestState(ctx context.Context, conn *sql.Conn, cfg Config, c Contribution, plannedSeq, plannedCount int64) (bool, error) {
	if l.dialect == nil {
		return false, fmt.Errorf("%w: a zero Ledger; use NewLedger", ErrNoLedgerDialect)
	}
	ch, err := stateChange(l.dialect, c)
	if err != nil {
		return false, err
	}
	return l.applyTest(ctx, conn, cfg, ch, fingerprint{seq: plannedSeq, count: plannedCount})
}

// JudgeTestOwner reads the ledger on conn and judges c's generation against
// the owner's rows under policy, as Auto judges each owner before planning
// it. It reports whether this release is older than the database and, when
// it is, how; the error is ErrNewerDatabase when policy refuses to start. It
// exists for this module's engine tests only; see TestChange.
func (l Ledger) JudgeTestOwner(ctx context.Context, conn *sql.Conn, c Contribution, policy NewerPolicy) (OwnerBehind, bool, error) {
	rows, err := l.Applied(ctx, conn)
	if err != nil {
		return OwnerBehind{}, false, err
	}
	j, err := judgeOwner(c.Owner, rows, c.Generation, policy)
	return j.behind(c.Owner, c.Generation), j.verdict == ownerOlder, err
}

// applyTest runs ch on conn under cfg as one run, planned at planned.
func (l Ledger) applyTest(ctx context.Context, conn *sql.Conn, cfg Config, ch change, planned fingerprint) (bool, error) {
	r := newRunner(l, conn, cfg)
	var out outcome
	err := r.hold(ctx, func() error {
		var err error
		out, err = r.apply(ctx, ch, planned)
		return err
	})
	return out == applied && err == nil, err
}

// PlanTest is the plan auto mode makes for c on conn under cfg, without
// running it: c validated, the tables its plan reads taken from the
// catalogue, the engine asked what text cannot judge in a transaction it
// rolls back, and the diff against the state recorded, which is recorded's
// state row or none when recorded is nil. Each change comes back as its kind,
// its path and its detail, then each statement on a line of its own; each
// finding as Finding.String. It exists for this module's engine tests only;
// see TestChange.
func PlanTest(ctx context.Context, conn *sql.Conn, cfg Config, c Contribution, recorded *Contribution) (changes, findings []string, err error) {
	if err := validateContributions(cfg, []Contribution{c}); err != nil {
		return nil, nil, err
	}
	o := owned{c: c, label: c.Owner}
	for _, t := range c.Tables {
		desc, err := t.Describe()
		if err != nil {
			return nil, nil, err
		}
		o.tables = append(o.tables, ownedTable{def: t, desc: desc})
	}
	var prev recordedState
	if recorded != nil {
		text, err := ownerState(cfg.Dialect, *recorded)
		if err != nil {
			return nil, nil, err
		}
		if prev, err = parseState(text); err != nil {
			return nil, nil, err
		}
	}
	h, err := newHints(descriptions(o.tables), c.Renames, c.Retired)
	if err != nil {
		return nil, nil, err
	}
	live, err := catalog.Read(ctx, conn, cfg.Dialect, liveNames(o, h))
	if err != nil {
		return nil, nil, err
	}
	canon, err := canonicalise(ctx, conn, cfg.Dialect, o, live)
	if err != nil {
		return nil, nil, err
	}
	cs, fs := diff(o, live, canon, prev, cfg)
	for _, ch := range cs {
		lines := []string{ch.changeKind.String() + " " + ch.path + ": " + ch.detail}
		for _, st := range ch.script {
			lines = append(lines, "    "+st.SQL)
		}
		changes = append(changes, strings.Join(lines, "\n"))
	}
	for _, f := range fs {
		findings = append(findings, f.String())
	}
	return changes, findings, nil
}
