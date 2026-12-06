package migrate

import (
	"slices"
	"testing"

	"github.com/ubgo/sqlb/ddl"
)

// TestOwnerPlan_RecordOnlyIsRecordingNotPending pins how a plan's changes
// split for the read-only answers: a statement recorded without running
// (doneBy) is in recording and never in pending, so PlanDB, Check,
// OwnerStatus.Pending and StatusOf do not count a ledger-only write as the
// database being behind; the state row is in neither; every other change is
// pending; and the dry run's walk holds every change but the state row, in
// the order Auto applies them, so its report lines match Auto's.
func TestOwnerPlan_RecordOnlyIsRecordingNotPending(t *testing.T) {
	script := ddl.Script{{SQL: "UPDATE widgets SET price = price * 100", Transactional: true}}
	p := ownerPlan{
		o:          owned{c: Contribution{Owner: "acme/widgets", Generation: 2}},
		migrations: []change{{owner: "acme/widgets", kind: RowMigration, path: `migration "0007_more"`, name: "0007_more", script: script}},
		changes: []change{
			{owner: "acme/widgets", kind: RowStatement, path: `statement "prices_in_cents"`, name: "prices_in_cents", doneBy: "0006_prices_in_cents", text: script, rows: true,
				detail: `done by migration "0006_prices_in_cents", recorded without running`},
			{owner: "acme/widgets", kind: RowStatement, path: `statement "backfill_slugs"`, name: "backfill_slugs", script: script, rows: true, detail: "run once"},
			{owner: "acme/widgets", kind: RowState, path: "state"},
		},
	}
	if got := objects(p.pending()); !slices.Equal(got, []string{`migration "0007_more"`, `statement "backfill_slugs"`}) {
		t.Errorf("pending: %v", got)
	}
	if got := objects(p.recording()); !slices.Equal(got, []string{`statement "prices_in_cents"`}) {
		t.Errorf("recording: %v", got)
	}
	if got := objects(p.written(func(change) bool { return true })); !slices.Equal(got, []string{`migration "0007_more"`, `statement "prices_in_cents"`, `statement "backfill_slugs"`}) {
		t.Errorf("every change Auto reports: %v", got)
	}
	st := p.status()
	if !slices.Equal(objects(st.Pending), objects(p.pending())) || !slices.Equal(objects(st.Recording), objects(p.recording())) || len(st.Recording[0].Script) != 0 {
		t.Errorf("status: pending %v, recording %+v", objects(st.Pending), st.Recording)
	}

	// Only the record-only statements: nothing is pending, so the gate a
	// database needing only ledger rows meets passes.
	p.migrations, p.changes = nil, p.changes[:1]
	if len(p.pending()) != 0 || len(p.recording()) != 1 {
		t.Errorf("a plan of a record-only statement: pending %v, recording %v", objects(p.pending()), objects(p.recording()))
	}
}

// objects is each change's object, in order.
func objects(cs Changes) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Object)
	}
	return out
}
