package migrate

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// state is a version 1 encoding with lines.
func state(lines ...string) string {
	return canonicalHeader + "\nengine \"postgres\"\n" + strings.Join(lines, "\n") + "\n"
}

// paths is the tables' paths.
func paths(ts []stateTable) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.path)
	}
	return out
}

// TestPrune_OwnTables reads the tables a state names as its own: a schema's
// table, a retired table, never an extended one, and no statement.
func TestPrune_OwnTables(t *testing.T) {
	got, err := ownTables(state(
		`schema "app" table "audit" column "at" type "date"`,
		`table "old_widgets" retired true`,
		`table "users" extends true`,
		`table "users" column "flag" type "bool"`,
		`table "widgets" column "id" type "bigint"`,
		`table "widgets" index "widgets_sku" columns ["sku"]`,
		`statement "backfill" once true`,
	))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`schema "app" table "audit"`, `table "old_widgets"`, `table "widgets"`}
	if !slices.Equal(paths(got), want) {
		t.Errorf("%v, want %v", paths(got), want)
	}
	if got[0].table != (sqlb.Table{Schema: "app", Name: "audit"}) || got[0].key() != "app.audit" {
		t.Errorf("%+v %q", got[0].table, got[0].key())
	}
	if _, err := ownTables("sqlb-def 2\n"); !errors.Is(err, errBadState) {
		t.Errorf("a later format: %v", err)
	}
	if ts, err := ownTables(""); err != nil || ts != nil {
		t.Errorf("no state: %v %v", ts, err)
	}
}

// TestPrune_CandidatesComeFromEveryStateOfTheOwner unions the owner's states,
// so a table an earlier state named is found, and refuses an owner with no
// state row.
func TestPrune_CandidatesComeFromEveryStateOfTheOwner(t *testing.T) {
	states := []stateRow{
		{owner: "acme/search", name: "state/1", state: state(`table "search_docs" column "id" type "bigint"`, `table "search_terms" column "id" type "bigint"`)},
		{owner: "acme/widgets", name: "state/2", state: state(`table "widgets" column "id" type "bigint"`)},
		{owner: "acme/search", name: "state/3", state: state(`table "search_docs" column "id" type "bigint"`)},
	}
	got, err := pruneCandidates("acme/search", states)
	if err != nil || !slices.Equal(paths(got), []string{`table "search_docs"`, `table "search_terms"`}) {
		t.Errorf("%v %v", paths(got), err)
	}
	if _, err := pruneCandidates("acme/legacy", states); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "records no state") {
		t.Errorf("no state row: %v", err)
	}
}

// TestPrune_KeepsWhatAnyoneDeclaresOrRecords is the moved-table and
// renamed-owner trap without a database: a table another contribution
// declares, extends, retires or renamed from is kept, and one another owner's
// last state names as its own; one only extended by another owner's last
// state is not kept for that.
func TestPrune_KeepsWhatAnyoneDeclaresOrRecords(t *testing.T) {
	owners := []owned{{
		c:       Contribution{Owner: "acme/shop", Renames: []Rename{RenameTable(sqlb.Table{Name: "carts"}, "baskets")}, Retired: []Retirement{RetireTable(sqlb.Table{Name: "old_carts"})}},
		tables:  []ownedTable{{desc: schema.Table{Name: "orders"}}, {desc: schema.Table{Name: "carts"}}},
		extends: []ownedTable{{desc: schema.Table{Name: "users"}}},
	}}
	states := []stateRow{
		{owner: "acme/legacy", state: state(`table "tags" column "id" type "bigint"`)},
		{owner: "acme/other", state: state(`table "gone" column "id" type "bigint"`)},
		{owner: "acme/other", state: state(`table "labels" column "id" type "bigint"`, `table "notes" extends true`)},
	}
	keep := keptTables(owners, "acme/legacy", states)
	for key, who := range map[string]string{
		"orders": "acme/shop declares it", "carts": "acme/shop declares it", "users": "acme/shop extends it",
		"old_carts": "acme/shop retires it", "baskets": "acme/shop renames it to carts",
		"labels": "the last state of acme/other names it as its own",
	} {
		if !strings.HasPrefix(keep[key], who) {
			t.Errorf("%s: %q, want %q", key, keep[key], who)
		}
	}
	for _, key := range []string{"tags", "gone", "notes"} {
		if why, ok := keep[key]; ok {
			t.Errorf("%s is kept (%s)", key, why)
		}
	}
}

// TestPrune_ValidPruning refuses a Pruning before anything is read.
func TestPrune_ValidPruning(t *testing.T) {
	pg, lt := render.Dialect(postgres.Dialect{}), render.Dialect(sqlite.Dialect{})
	for _, tc := range []struct {
		p    Pruning
		d    render.Dialect
		want bool
	}{
		{Pruning{Owner: "acme/search"}, pg, true},
		{Pruning{}, pg, false},
		{Pruning{Owner: "acme/search", DropExtensions: true}, pg, false},
		{Pruning{Owner: appOwner}, pg, false},
		{Pruning{Owner: appOwner, DropExtensions: true}, pg, true},
		{Pruning{Owner: appOwner, DropExtensions: true}, lt, false},
	} {
		err := tc.p.valid(tc.d)
		if (err == nil) != tc.want || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%+v: %v", tc.p, err)
		}
	}
}

// TestPrune_SameDrops compares a plan with what was confirmed by owner, kind
// and object, in order.
func TestPrune_SameDrops(t *testing.T) {
	planned := []change{{owner: "a", changeKind: ChangeDropTable, path: `table "x"`}, {owner: "a", changeKind: ChangeDropTable, path: `table "y"`}}
	if !sameDrops(planned, exportAll(planned)) {
		t.Error("a plan is not the same as itself")
	}
	if sameDrops(planned, exportAll(planned[:1])) || sameDrops(planned, Changes{exportAll(planned)[1], exportAll(planned)[0]}) {
		t.Error("a shorter or reordered list is the same")
	}
}
