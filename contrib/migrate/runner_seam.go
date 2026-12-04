package migrate

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
)

// The change runner has no exported entry point of its own: changes come from
// the planner, and Auto, the one call an application makes, is what runs
// them. Until those exist the runner's proofs on real databases still have to
// reach it, and they live in contrib/migrate/enginetest, a module of their own
// so the database drivers they open stay out of this one, where an unexported
// name cannot be reached. TestChange and Ledger.ApplyTestChange are that
// reach, and nothing else: they exist for those tests, carry no compatibility
// promise, and go when Auto runs changes.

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
	r := newRunner(l, conn, cfg)
	ch := change{owner: c.Owner, path: c.Path, table: c.Table, effect: c.Effect, generation: c.Generation, detail: c.Detail, script: c.Script, check: c.Check}
	var out outcome
	err := r.hold(ctx, func() error {
		var err error
		out, err = r.apply(ctx, ch, fingerprint{seq: c.PlannedSeq, count: c.PlannedCount})
		return err
	})
	return out == applied && err == nil, err
}
