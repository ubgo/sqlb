package migrate

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/ddl"
)

// The judgements of SplitLedger and DropLedgerSource without a database:
// which central rows a split writes into which table, in what form, and
// which entries the two refuse before a connection is used. The engine
// tests in enginetest/ledger_split_test.go run them on every engine.

// splitAt is when every row of these tests ran.
var splitAt = time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)

// splitScript is a migration's script, distinct per name.
func splitScript(name string) ddl.Script {
	return ddl.Script{{SQL: "SELECT '" + name + "'", Transactional: true}}
}

// centralFor is the central ledger these tests split from: acme/widgets
// with a row adopted from old_migrations, a migration Auto ran, a row
// adopted in place, a row adopted from another table and a state row; and
// acme/gadgets with a row adopted from old_migrations.
func centralFor() []AppliedMigration {
	row := func(owner, name string, kind RowKind, detail string) AppliedMigration {
		return AppliedMigration{Owner: owner, Name: name, Checksum: Checksum(splitScript(name)), AppliedAt: splitAt, Kind: kind, Detail: detail}
	}
	return []AppliedMigration{
		row("acme/widgets", "0001", RowBaseline, adoptedFromTable+"old_migrations"),
		row("acme/widgets", "0002", RowMigration, ""),
		row("acme/widgets", "0003", RowBaseline, adoptedInPlace),
		row("acme/widgets", "0004", RowBaseline, adoptedFromTable+"other_migrations"),
		row("acme/widgets", "state/9", RowState, ""),
		row("acme/gadgets", "0001", RowBaseline, adoptedFromTable+"old_migrations"),
	}
}

// names is each splitting's owner and name.
func names(ss []splitting) []string {
	var out []string
	for _, s := range ss {
		out = append(out, s.row.Owner+" "+s.row.Name)
	}
	return out
}

// TestSplit_WritesWhatCameFromTheTableAndWhatKnownLists is the rule for
// which rows go back: without Known only the rows adopted from that table;
// with it also every migration or baseline row of the owner Known names,
// never a state row, never another owner's; each with the central row's
// checksum and applied_at.
func TestSplit_WritesWhatCameFromTheTableAndWhatKnownLists(t *testing.T) {
	plain := LegacyLedger{Table: "old_migrations", Owner: "acme/widgets"}
	ss, err := split(centralFor(), []legacySource{{f: plain}})
	if err != nil || !slices.Equal(names(ss), []string{"acme/widgets 0001"}) {
		t.Fatalf("without Known: %v: %v", names(ss), err)
	}
	if got := ss[0].row; got != (LegacyRow{Owner: "acme/widgets", Name: "0001", Checksum: Checksum(splitScript("0001")), AppliedAt: "2026-11-01T10:00:00Z"}) {
		t.Errorf("the row written: %+v", got)
	}
	known := plain
	for _, n := range []string{"0001", "0002", "0003", "0004", "state/9"} {
		known.Known = append(known.Known, Migration{Name: n, Script: splitScript(n)})
	}
	ss, err = split(centralFor(), []legacySource{{f: known}})
	if err != nil || !slices.Equal(names(ss), []string{"acme/widgets 0001", "acme/widgets 0002", "acme/widgets 0003", "acme/widgets 0004"}) {
		t.Fatalf("with Known: %v: %v", names(ss), err)
	}
	gadgets := LegacyLedger{Table: "old_migrations", Owner: "acme/gadgets"}
	ss, err = split(centralFor(), []legacySource{{f: plain}, {f: gadgets}})
	if err != nil || !slices.Equal(names(ss), []string{"acme/widgets 0001", "acme/gadgets 0001"}) {
		t.Fatalf("two owners of one table: %v: %v", names(ss), err)
	}
}

// TestSplit_SkipsWhatTheTableHoldsAndRefusesAnotherChecksum is a table
// that is still there: a row it records is not written again, and one it
// records with another checksum stops the split.
func TestSplit_SkipsWhatTheTableHoldsAndRefusesAnotherChecksum(t *testing.T) {
	f := LegacyLedger{Table: "old_migrations", Owner: "acme/widgets"}
	held := LegacyRow{Owner: "acme/widgets", Name: "0001", Checksum: Checksum(splitScript("0001")), AppliedAt: "2026-11-01T10:00:00Z"}
	if ss, err := split(centralFor(), []legacySource{{f: f, there: true, rows: []LegacyRow{held}}}); err != nil || len(ss) != 0 {
		t.Fatalf("a row the table holds: %v: %v", names(ss), err)
	}
	held.Checksum = "other"
	if _, err := split(centralFor(), []legacySource{{f: f, there: true, rows: []LegacyRow{held}}}); !errors.Is(err, ErrChecksumMismatch) || !strings.Contains(err.Error(), "nothing was split") {
		t.Fatalf("a row the table holds with another checksum: %v", err)
	}
}

// TestSplit_WritesThroughCompleteRow is a ledger whose rows a Translate
// rewrote: each row goes back through Complete.Row, its inverse, and a Row
// that is not the inverse, or a row Known does not list, is refused.
func TestSplit_WritesThroughCompleteRow(t *testing.T) {
	f := LegacyLedger{Table: "old_migrations", Owner: "acme/widgets",
		Known: []Migration{{Name: "0001", Script: splitScript("0001")}},
		Translate: func(r LegacyRow) (LegacyRow, error) {
			if r.Owner == "widgets" {
				r.Owner = "acme/widgets"
			}
			return r, nil
		},
		Complete: &LegacyCompletion{Row: func(m Migration, at time.Time) (LegacyRow, error) {
			return LegacyRow{Owner: "widgets", Name: m.Name, Checksum: Checksum(m.Script), AppliedAt: at.Format(time.RFC3339)}, nil
		}},
	}
	ss, err := split(centralFor(), []legacySource{{f: f}})
	if err != nil || len(ss) != 1 || ss[0].row.Owner != "widgets" {
		t.Fatalf("through Complete.Row: %+v: %v", ss, err)
	}
	wrong := f
	wrong.Complete = &LegacyCompletion{Row: func(m Migration, at time.Time) (LegacyRow, error) {
		return LegacyRow{Owner: "gizmos", Name: m.Name, Checksum: Checksum(m.Script), AppliedAt: at.Format(time.RFC3339)}, nil
	}}
	if _, err := split(centralFor(), []legacySource{{f: wrong}}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "not as the central ledger records it") {
		t.Fatalf("a Row that is not Translate's inverse: %v", err)
	}
	central := append(centralFor(), AppliedMigration{Owner: "acme/widgets", Name: "0009", Checksum: "x", AppliedAt: splitAt, Kind: RowBaseline, Detail: adoptedFromTable + "old_migrations"})
	if _, err := split(central, []legacySource{{f: f}}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "Known does not list it") {
		t.Fatalf("a row Known does not list, with a Row: %v", err)
	}
}

// TestSplitEntries is which entries a split writes and which it refuses:
// in place has no table; a --from no entry spells is refused; a Translate
// with no Complete.Row is refused only when it is to be written.
func TestSplitEntries(t *testing.T) {
	translate := func(r LegacyRow) (LegacyRow, error) { return r, nil }
	legacy := []LegacyLedger{
		{Owner: "acme/inplace"},
		{Table: "old_migrations", Owner: "acme/widgets"},
		{Table: "auth_migrations", Owner: "acme/auth", Translate: translate},
	}
	if got, err := splitEntries(legacy, []string{"old_migrations"}); err != nil || len(got) != 1 || got[0].Owner != "acme/widgets" {
		t.Fatalf("one table: %+v: %v", got, err)
	}
	if _, err := splitEntries(legacy, nil); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "acme/auth: splitting into auth_migrations needs Complete.Row") {
		t.Fatalf("every table, one with a Translate and no Row: %v", err)
	}
	if _, err := splitEntries(legacy, []string{"new_migrations"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `"new_migrations": no entry of Config.Legacy names this table`) {
		t.Fatalf("a table no entry names: %v", err)
	}
	if _, err := splitEntries(legacy, []string{""}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an empty name, which an entry in place would spell: %v", err)
	}
}

// TestDropEntries is which tables a drop may judge: one an entry names,
// with every entry of that table; never one no entry names, nor one an
// entry keeps complete.
func TestDropEntries(t *testing.T) {
	known := []Migration{{Name: "0001", Script: splitScript("0001")}}
	legacy := []LegacyLedger{
		{Owner: "acme/inplace"},
		{Table: "old_migrations", Owner: "acme/widgets"},
		{Table: "old_migrations", Owner: "acme/gadgets"},
		{Table: "kept_migrations", Owner: "acme/kept", Known: known, Complete: &LegacyCompletion{}},
	}
	if got, err := dropEntries(legacy, "old_migrations"); err != nil || len(got) != 2 {
		t.Fatalf("a table two entries name: %+v: %v", got, err)
	}
	for table, says := range map[string]string{
		"kept_migrations": "remove Complete before dropping it",
		"new_migrations":  "no entry of Config.Legacy names this table",
		"":                "no entry of Config.Legacy names this table",
	} {
		if _, err := dropEntries(legacy, table); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v, want %q", table, err, says)
		}
	}
}
