package migrate

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// LegacyLedger.Complete without a database: what validation refuses before a
// connection is used, Auto included, and which migrations completion would
// write. Writing them runs on every engine in enginetest
// (legacy_complete_test.go).

// completeKnown is a Known list of two migrations.
var completeKnown = []Migration{
	{Name: "0001_widgets", Script: ddl.Script{{SQL: "CREATE TABLE widgets (id bigint)", Transactional: true}}},
	{Name: "0002_color", Script: ddl.Script{{SQL: "ALTER TABLE widgets ADD COLUMN color text", Transactional: true}}},
}

// renameOld is a Translate that gives the old owner "widgets" the new one.
func renameOld(r LegacyRow) (LegacyRow, error) {
	if r.Owner == "widgets" {
		r.Owner = "acme/widgets"
	}
	return r, nil
}

// oldRow is the Row inverse to renameOld.
func oldRow(m Migration, at time.Time) (LegacyRow, error) {
	return LegacyRow{Owner: "widgets", Name: m.Name, Checksum: Checksum(m.Script), AppliedAt: at.UTC().Format(time.RFC3339Nano)}, nil
}

// TestComplete_RefusedBeforeAnyConnection is every Complete validation
// refuses, through Auto on a fault database that fails any statement, so a
// refusal that reached the database fails the case, and the ones it takes.
func TestComplete_RefusedBeforeAnyConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := (&faultDB{}).open()
	wrong := func(edit func(*LegacyRow)) func(Migration, time.Time) (LegacyRow, error) {
		return func(m Migration, at time.Time) (LegacyRow, error) {
			r, err := oldRow(m, at)
			edit(&r)
			return r, err
		}
	}
	for _, c := range []struct {
		name string
		from LegacyLedger
		says string
	}{
		{"no Known", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Complete: &LegacyCompletion{}}, "Complete needs Known"},
		{"a Row in place", LegacyLedger{Owner: "acme/widgets", Known: completeKnown, Complete: &LegacyCompletion{Row: oldRow}}, "are for a Table"},
		{"a Create in place", LegacyLedger{Owner: "acme/widgets", Known: completeKnown, Complete: &LegacyCompletion{Create: []string{"CREATE TABLE x (y int)"}}}, "are for a Table"},
		{"a Translate and no Row", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld, Complete: &LegacyCompletion{}}, "needs a Row"},
		{"a Row giving the new owner", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: func(r LegacyRow) (LegacyRow, error) {
			if r.Owner == "widgets" {
				r.Owner = "acme/widgets"
				return r, nil
			}
			r.Owner = "someone-else"
			return r, nil
		}, Complete: &LegacyCompletion{Row: wrong(func(r *LegacyRow) { r.Owner = "acme/widgets" })}}, "Row must be Translate's inverse"},
		{"a Row with another checksum", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld,
			Complete: &LegacyCompletion{Row: wrong(func(r *LegacyRow) { r.Checksum = "v0:" + r.Checksum })}}, "Row must be Translate's inverse"},
		{"a Row at another time", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld,
			Complete: &LegacyCompletion{Row: wrong(func(r *LegacyRow) { r.AppliedAt = "2026-01-01T00:00:00Z" })}}, "Row must be Translate's inverse"},
		{"a Row in a layout Translate does not convert", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld,
			Complete: &LegacyCompletion{Row: wrong(func(r *LegacyRow) { r.AppliedAt = completionCheckAt.Format(time.DateTime) })}}, "refused by its own adoption"},
		{"a Row that fails", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld,
			Complete: &LegacyCompletion{Row: func(Migration, time.Time) (LegacyRow, error) { return LegacyRow{}, errors.New("no such migration") }}}, "no such migration"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := Config{Dialect: pg.Dialect{}, Legacy: []LegacyLedger{c.from}}
			_, err := Auto(ctx, db, cfg, Contribution{Owner: "acme/widgets", Generation: 1})
			if !errors.Is(err, ErrInvalid) || errors.Is(err, errUnexpected) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("Auto: %v, want ErrInvalid saying %q", err, c.says)
			}
		})
	}
	l, err := Config{Dialect: pg.Dialect{}}.ledger()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		from LegacyLedger
	}{
		{"Ledger.Apply's rows", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Complete: &LegacyCompletion{}}},
		{"a renamed owner with its inverse", LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld, Complete: &LegacyCompletion{Row: oldRow}}},
		{"in place", LegacyLedger{Owner: "acme/widgets", Known: completeKnown, Complete: &LegacyCompletion{}}},
	} {
		if err := validLegacyLedgers([]LegacyLedger{c.from}, l); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// TestCompletion_WritesOnlyWhatTheLedgerLacks: completion lists, in Known's
// order, each migration a completed source does not record for its owner,
// judging a table's rows through Translate and the central ledger's rows in
// place, leaving out what Made says the configuration does not make, and
// nothing for a source without Complete.
func TestCompletion_WritesOnlyWhatTheLedgerLacks(t *testing.T) {
	table := LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld, Complete: &LegacyCompletion{Row: oldRow}}
	inPlace := LegacyLedger{Owner: "acme/widgets", Known: completeKnown, Complete: &LegacyCompletion{}}
	at := completionCheckAt.Format(time.RFC3339Nano)
	first := LegacyRow{Owner: "widgets", Name: "0001_widgets", Checksum: Checksum(completeKnown[0].Script), AppliedAt: at}
	other := LegacyRow{Owner: "gadgets", Name: "0002_color", Checksum: "x", AppliedAt: at}
	names := func(cs []completing) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.export().Into+":"+c.m.Name)
		}
		return out
	}
	for _, c := range []struct {
		name    string
		rows    []AppliedMigration
		sources []legacySource
		want    []string
	}{
		{"a fresh install", nil, []legacySource{{f: table}}, []string{"old_migrations:0001_widgets", "old_migrations:0002_color"}},
		{"an earlier release's table", nil, []legacySource{{f: table, rows: []LegacyRow{first, other}, there: true}}, []string{"old_migrations:0002_color"}},
		{"a complete table", nil, []legacySource{{f: table, rows: []LegacyRow{first, {Owner: "widgets", Name: "0002_color", Checksum: Checksum(completeKnown[1].Script), AppliedAt: at}}, there: true}}, nil},
		{"a migration the configuration does not make", nil, []legacySource{{f: LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown, Translate: renameOld,
			Complete: &LegacyCompletion{Row: oldRow, Made: func(m Migration) bool { return m.Name != "0001_widgets" }}}}}, []string{"old_migrations:0002_color"}},
		{"no Complete", nil, []legacySource{{f: LegacyLedger{Table: "old_migrations", Owner: "acme/widgets", Known: completeKnown}}}, nil},
		{"in place, fresh", []AppliedMigration{{Owner: "acme/widgets", Name: "state/1", Kind: RowState}, {Owner: "acme/gadgets", Name: "0002_color"}}, []legacySource{{f: inPlace}}, []string{":0001_widgets", ":0002_color"}},
		{"in place, one adopted", []AppliedMigration{{Owner: "acme/widgets", Name: "0001_widgets", Kind: RowBaseline}}, []legacySource{{f: inPlace}}, []string{":0002_color"}},
	} {
		got, err := completion(c.rows, c.sources)
		if err != nil || !slices.Equal(names(got), c.want) {
			t.Errorf("%s: %v: %v, want %v", c.name, names(got), err, c.want)
		}
	}
}

// TestMadeByMigration_LeavesOutWhatCompletingWrote: DoneBy and IsMigration
// judge every recorded migration but a baseline row completing wrote.
func TestMadeByMigration_LeavesOutWhatCompletingWrote(t *testing.T) {
	recorded := map[string]AppliedMigration{
		"0001_ran":     {Name: "0001_ran", Kind: RowMigration},
		"0002_adopted": {Name: "0002_adopted", Kind: RowBaseline, Detail: adoptedFromTable + "old_migrations"},
		"0003_made":    {Name: "0003_made", Kind: RowBaseline, Detail: madeByDefinitions},
	}
	got := slices.Sorted(maps.Keys(madeByMigration(recorded)))
	if !slices.Equal(got, []string{"0001_ran", "0002_adopted"}) {
		t.Errorf("madeByMigration = %v", got)
	}
}
