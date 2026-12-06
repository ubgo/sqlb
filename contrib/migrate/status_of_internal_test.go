package migrate

import (
	"errors"
	"fmt"
	"slices"
	"testing"
)

// row is a ledger row of acme/widgets for StatusOf's cases.
func row(name string, kind RowKind, gen int64) AppliedMigration {
	return AppliedMigration{Owner: "acme/widgets", Name: name, Kind: kind, Generation: gen}
}

// TestStatusOf_Folds is StatusOf's judgement, one case per rule: what a
// newer release recorded is Unknown once, the rest Applied, Pending and
// Changed named with their owner, and only a refusal about something else
// than a newer database is an error.
func TestStatusOf_Folds(t *testing.T) {
	migration := row("0002_backfill", RowMigration, 2)
	cases := []struct {
		name                      string
		in                        []OwnerStatus
		applied, pending, changed []string
		unknown                   []string
		newer                     bool
	}{
		{name: "nothing", in: nil},
		{
			name: "fresh: everything pending",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Pending: Changes{
				{Owner: "acme/widgets", Object: `table "widgets"`},
				{Owner: "acme/widgets", Object: `index "widgets_by_name"`},
			}}},
			pending: []string{`acme/widgets: table "widgets"`, `acme/widgets: index "widgets_by_name"`},
		},
		{
			name: "current: every kind of row at this generation or below is applied",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 2, Applied: []AppliedMigration{
				row("0001_widgets", RowBaseline, 0), row("0002_more", RowMigration, 0), row("change/3", RowChange, 1), row("state/4", RowState, 1), row("change/5", RowChange, 2), row("state/6", RowState, 2),
			}}},
			applied: []string{"acme/widgets/0001_widgets", "acme/widgets/0002_more", "acme/widgets/change/3", "acme/widgets/state/4", "acme/widgets/change/5", "acme/widgets/state/6"},
		},
		{
			name: "newer by an additive change: the change, not its state row",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Newer: true, Recorded: 2, Applied: []AppliedMigration{
				row("change/1", RowChange, 1), row("state/2", RowState, 1), {Owner: "acme/widgets", Name: "change/3", Kind: RowChange, Generation: 2, Effect: EffectAdditive}, row("state/4", RowState, 2),
			}}},
			applied: []string{"acme/widgets/change/1", "acme/widgets/state/2"},
			unknown: []string{"acme/widgets/change/3"},
			newer:   true,
		},
		{
			name: "newer by its state row alone",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Newer: true, Recorded: 2, Applied: []AppliedMigration{
				row("state/1", RowState, 1), row("state/2", RowState, 2),
			}}},
			applied: []string{"acme/widgets/state/1"},
			unknown: []string{"acme/widgets/state/2"},
			newer:   true,
		},
		{
			name: "an unknown migration of a later generation is reported once, before the state row would be",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Newer: true, Recorded: 2, Unknown: []AppliedMigration{migration}, Refusal: fmt.Errorf("%w: acme/widgets", ErrUnknownMigration),
				Applied: []AppliedMigration{row("state/1", RowState, 1), migration, row("state/3", RowState, 2)}}},
			applied: []string{"acme/widgets/state/1"},
			unknown: []string{"acme/widgets/0002_backfill"},
			newer:   true,
		},
		{
			name: "an unknown migration Ledger.Apply wrote, with no generation, is not applied",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Newer: true, Unknown: []AppliedMigration{row("0009_newer", RowMigration, 0)},
				Applied: []AppliedMigration{row("0001_widgets", RowMigration, 0), row("0009_newer", RowMigration, 0)}}},
			applied: []string{"acme/widgets/0001_widgets"},
			unknown: []string{"acme/widgets/0009_newer"},
			newer:   true,
		},
		{
			name:    "an unknown migration Applied does not hold is still reported",
			in:      []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Newer: true, Unknown: []AppliedMigration{row("0009_newer", RowMigration, 0)}}},
			unknown: []string{"acme/widgets/0009_newer"},
			newer:   true,
		},
		{
			name: "newer under NewerRefuse is a status, not an error",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Newer: true, Recorded: 2, Refusal: fmt.Errorf("%w: acme/widgets", ErrNewerDatabase),
				Applied: []AppliedMigration{row("change/1", RowChange, 2), row("state/2", RowState, 2)}}},
			unknown: []string{"acme/widgets/change/1"},
			newer:   true,
		},
		{
			name: "adopting: a row converted in place once, a copied row too",
			in: []OwnerStatus{
				{Owner: "acme/widgets", Generation: 1, Applied: []AppliedMigration{row("0001_widgets", RowMigration, 0)},
					Adopting: []AdoptedRow{{Owner: "acme/widgets", Name: "0001_widgets"}}},
				{Owner: "acme/orders", Generation: 1, Adopting: []AdoptedRow{{Owner: "acme/orders", Name: "0001_orders", From: "orders_migrations"}}},
			},
			applied: []string{"acme/widgets/0001_widgets", "acme/orders/0001_orders"},
		},
		{
			name: "changed migrations and statements are named with their owner",
			in: []OwnerStatus{{Owner: "acme/widgets", Generation: 1, Changed: []string{"0001_widgets", "statement/prices_in_cents"},
				Applied: []AppliedMigration{row("0001_widgets", RowMigration, 0), row("statement/prices_in_cents", RowStatement, 1)}}},
			applied: []string{"acme/widgets/0001_widgets", "acme/widgets/statement/prices_in_cents"},
			changed: []string{"acme/widgets/0001_widgets", "acme/widgets/statement/prices_in_cents"},
		},
		{
			name: "the app's extension rows have no generation and are applied; owners keep their order",
			in: []OwnerStatus{
				{Owner: appOwner, Applied: []AppliedMigration{{Owner: appOwner, Name: "extension/pgcrypto", Kind: RowExtension}}},
				{Owner: "acme/widgets", Generation: 1, Newer: true, Recorded: 2, Applied: []AppliedMigration{row("change/2", RowChange, 2)}},
				{Owner: "acme/orders", Generation: 1, Pending: Changes{{Owner: "acme/orders", Object: `table "orders"`}}},
			},
			applied: []string{"app/extension/pgcrypto"},
			pending: []string{`acme/orders: table "orders"`},
			unknown: []string{"acme/widgets/change/2"},
			newer:   true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := StatusOf(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if got.Applied == nil || got.Pending == nil || got.Changed == nil || got.Unknown == nil {
				t.Fatalf("a nil slice: %#v", got)
			}
			for _, f := range []struct {
				what      string
				got, want []string
			}{
				{"applied", got.Applied, c.applied},
				{"pending", got.Pending, c.pending},
				{"changed", got.Changed, c.changed},
				{"unknown", got.UnknownNames(), c.unknown},
			} {
				if !slices.Equal(f.got, f.want) && len(f.got)+len(f.want) > 0 {
					t.Errorf("%s: %q, want %q", f.what, f.got, f.want)
				}
			}
			if got.Newer() != c.newer {
				t.Errorf("Newer() = %v, want %v", got.Newer(), c.newer)
			}
			anyNewer := slices.ContainsFunc(c.in, func(st OwnerStatus) bool { return st.Newer })
			if got.Newer() != anyNewer {
				t.Errorf("Newer() = %v, but an OwnerStatus.Newer is %v", got.Newer(), anyNewer)
			}
		})
	}
}

// TestStatusOf_StopsOnAnotherRefusal requires a refusal Auto would stop on
// for another reason than a newer database to be StatusOf's error, as it is,
// even at an owner that is also newer, and the owners before it not to hide
// it.
func TestStatusOf_StopsOnAnotherRefusal(t *testing.T) {
	refused := refusedPlan{owner: "acme/orders", findings: []Finding{{Owner: "acme/orders", Object: `table "orders" primary key`, Refused: true, Message: "a primary key is never changed"}}}
	mismatch := fmt.Errorf("%w: acme/orders/0001_orders: the central ledger records checksum a and orders_migrations holds b; nothing was adopted", ErrChecksumMismatch)
	for _, c := range []struct {
		refusal, is error
	}{{refused, ErrRefused}, {mismatch, ErrChecksumMismatch}} {
		for _, newer := range []bool{false, true} {
			in := []OwnerStatus{
				{Owner: "acme/widgets", Generation: 1},
				{Owner: "acme/orders", Generation: 1, Newer: newer, Refusal: c.refusal},
			}
			got, err := StatusOf(in)
			if err == nil || !errors.Is(err, c.is) || err.Error() != c.refusal.Error() {
				t.Errorf("newer %v, refusal %v: status %+v, error %v", newer, c.refusal, got, err)
			}
		}
	}
}
