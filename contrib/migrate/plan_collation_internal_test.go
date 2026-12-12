package migrate

import (
	"errors"
	"testing"

	"github.com/ubgo/sqlb/schema"
)

// TestFoldedKind_IsACollationChangeOnlyWhenNothingElse pins what makes a
// folded change record-only: its kind is ChangeAlterCollation only when every
// difference it folds is a collation change, whatever their order.
func TestFoldedKind_IsACollationChangeOnlyWhenNothingElse(t *testing.T) {
	for _, tc := range []struct {
		kinds []ChangeKind
		want  ChangeKind
	}{
		{[]ChangeKind{ChangeAlterCollation}, ChangeAlterCollation},
		{[]ChangeKind{ChangeAlterCollation, ChangeAlterCollation}, ChangeAlterCollation},
		{[]ChangeKind{ChangeAlterCollation, ChangeSetNotNull}, ChangeSetNotNull},
		{[]ChangeKind{ChangeAlterType, ChangeAlterCollation}, ChangeAlterType},
	} {
		if got := foldedKind(tc.kinds...); got != tc.want {
			t.Errorf("foldedKind(%v) = %s, want %s", tc.kinds, got, tc.want)
		}
	}
}

// TestCheckOutcome_RecordOnlyIsACollationChangeAlone pins checkOutcome,
// change.runChecks' decision: every collation check finding its column
// already changed makes a change done only when it is of kind
// ChangeAlterCollation; a change of any other kind runs, and any other error
// refuses it.
func TestCheckOutcome_RecordOnlyIsACollationChangeAlone(t *testing.T) {
	refused := errors.New("refused")
	for _, tc := range []struct {
		kind    ChangeKind
		err     error
		done    bool
		wantErr error
	}{
		{ChangeAlterCollation, errAlreadyChanged, true, nil},
		{ChangeAlterCollation, nil, false, nil},
		{ChangeAlterType, errAlreadyChanged, false, nil},
		{ChangeSetNotNull, errAlreadyChanged, false, nil},
		{ChangeAlterCollation, refused, false, refused},
	} {
		done, err := checkOutcome(tc.kind, tc.err)
		if done != tc.done || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
			t.Errorf("checkOutcome(%s, %v) = %v, %v; want %v, %v", tc.kind, tc.err, done, err, tc.done, tc.wantErr)
		}
	}
}

// TestCollationKeyChecks_PassesAKeyWithItsOwnCollation pins which keys a
// collation change of name checks for duplicates: the primary key and every
// unique index holding it, except one whose part for name states a
// collation of its own, which the change leaves as it was; a key whose own
// collation is on another column is still checked.
func TestCollationKeyChecks_PassesAKeyWithItsOwnCollation(t *testing.T) {
	desc := schema.Table{Name: "widgets", PrimaryKey: []string{"name", "tenant"}, PrimaryKeyCollations: []string{"", "BINARY"}, Indexes: []schema.Index{
		{Name: "own", Unique: true, Columns: []string{"tenant", "name"}, Collations: []string{"", "NOCASE"}},
		{Name: "plain", Unique: true, Columns: []string{"name"}},
		{Name: "other", Unique: true, Columns: []string{"name", "tenant"}, Collations: []string{"", "NOCASE"}},
		{Name: "loose", Columns: []string{"name"}},
	}}
	var got []string
	for _, c := range collationKeyChecks(desc, "name", "NOCASE") {
		got = append(got, c.Name)
	}
	if want := []string{"", "plain", "other"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("checked keys %q, want %q (the primary key unnamed)", got, want)
	}
	desc.PrimaryKeyCollations = []string{"NOCASE", ""}
	if checks := collationKeyChecks(desc, "name", "NOCASE"); len(checks) != 2 || checks[0].Name != "plain" {
		t.Fatalf("a primary key whose name part states its own collation was checked: %+v", checks)
	}
}
