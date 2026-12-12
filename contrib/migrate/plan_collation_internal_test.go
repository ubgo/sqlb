package migrate

import (
	"errors"
	"testing"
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
