package migrate

import (
	"slices"
	"testing"

	"github.com/ubgo/sqlb/ddl"
)

// TestRowNames_AreTheLedgersFormat pins how each kind of row the migrator
// writes is named. The names are part of the ledger's format, read by every
// release deployed against a database, so they never change; a change and a
// state are named by the ledger's sequence, never by a checksum, so a
// definition that returns to an earlier state names a new row rather than
// colliding with the old one on the primary key.
func TestRowNames_AreTheLedgersFormat(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{stateRowName(41), "state/41"},
		{changeRowName(42), "change/42"},
		{statementRowName("backfill_paid_status"), "statement/backfill_paid_status"},
		{stepRowName("index_labels", 1), "step/index_labels/1"},
		{extensionRowName("pg_trgm"), "extension/pg_trgm"},
	} {
		if c.got != c.want {
			t.Errorf("row name %q, want %q", c.got, c.want)
		}
	}
}

// TestUnknown_JudgesOnlyMigrationsAndBreakingChanges is the bridge between a
// released Ledger and the migrator that shares its table: of every kind of
// row the migrator writes under an owner the code was given, RefuseUnknown
// and Status judge only a hand-written migration and a change whose effect is
// breaking. A state row, an additive change, a baseline, a statement, a step,
// an extension, a change with no effect, and a kind a later release adds all
// leave a schema the given code runs on, so an older release keeps starting
// during the rolling deploy that introduces the migrator. Owners the code was
// not given are still not judged.
func TestUnknown_JudgesOnlyMigrationsAndBreakingChanges(t *testing.T) {
	given := []Migration{{Owner: "orders", Name: "0001_tables", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}}
	row := func(name string, kind RowKind, effect Effect) AppliedMigration {
		return AppliedMigration{Owner: "orders", Name: name, Kind: kind, Effect: effect}
	}
	recorded := []AppliedMigration{
		{Owner: "orders", Name: "0001_tables", Kind: RowMigration, Checksum: Checksum(given[0].Script)},
		row("0002_more", RowMigration, ""),
		row("0000_old", RowBaseline, ""),
		row(stateRowName(3), RowState, ""),
		row(changeRowName(4), RowChange, EffectAdditive),
		row(changeRowName(5), RowChange, EffectBreaking),
		row(changeRowName(6), RowChange, ""),
		row(statementRowName("backfill"), RowStatement, ""),
		row(stepRowName("reindex", 1), RowStep, ""),
		row(extensionRowName("pg_trgm"), RowExtension, ""),
		row("view/7", RowKind("view"), EffectBreaking),
		{Owner: "widgets", Name: "0009_other_owner", Kind: RowMigration},
		{Owner: "widgets", Name: changeRowName(8), Kind: RowChange, Effect: EffectBreaking},
	}
	want := []string{"orders/0002_more", "orders/change/5"}
	if got := rowNames(unknown(recorded, given)); !slices.Equal(got, want) {
		t.Errorf("unknown judged %v, want %v", got, want)
	}
	st := compare(recorded, given)
	if got := st.UnknownNames(); !slices.Equal(got, want) {
		t.Errorf("Status.Unknown is %v, want %v", got, want)
	}
	if !slices.Equal(st.Applied, []string{"orders/0001_tables"}) || len(st.Pending) != 0 || len(st.Changed) != 0 {
		t.Errorf("Status %+v", st)
	}
	if got := unknown(recorded[2:11], given); len(got) != 1 || got[0].Name != changeRowName(5) {
		t.Errorf("without the unknown migration only the breaking change is judged: %v", rowNames(got))
	}
	if got := unknown(nil, given); got == nil || len(got) != 0 {
		t.Errorf("no rows is an empty, non-nil list: %#v", got)
	}
}
