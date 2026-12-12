package vet

import (
	"context"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/schema"
)

// TestCompareKeys_OrdersAndPredicates pins the index comparison on catalogue
// literals: an unstated order is not judged, an unstated direction is
// ascending, NULLS placement is judged only when the catalogue reports one,
// partial-ness and predicates follow the rule in catalog/predicate.go, and a
// unique index's NULLS NOT DISTINCT must agree.
func TestCompareKeys_OrdersAndPredicates(t *testing.T) {
	// The comparers CompareKeys and CheckTables's SQLite branch use.
	textOnly := catalog.PredicateComparer(catalog.PredicatesByText)
	textStrict := catalog.PredicatesOn(context.Background(), nil, sqlite.Dialect{})
	asc := schema.KeyOrder{Direction: schema.Ascending, Nulls: schema.NullsLast}
	desc := schema.KeyOrder{Direction: schema.Descending, Nulls: schema.NullsFirst}
	run := func(want, got schema.Index, cmp catalog.PredicateComparer) []Finding {
		return compareKeys([]schema.Table{{Name: "t", Indexes: []schema.Index{want}}},
			KeyCatalogue{Tables: map[string]TableKeys{"t": {Indexes: []schema.Index{got}}}}, cmp)
	}
	cols := []string{"a", "b"}
	for name, c := range map[string]struct {
		want, got schema.Index
		cmp       catalog.PredicateComparer
		kind      FindingKind
		warn      bool
		msg       string
	}{
		"orders not stated":           {schema.Index{Columns: cols}, schema.Index{Columns: cols, Orders: []schema.KeyOrder{desc, desc}}, textOnly, "", false, ""},
		"unstated is ascending":       {schema.Index{Columns: cols, Orders: []schema.KeyOrder{{}, {}}}, schema.Index{Columns: cols, Orders: []schema.KeyOrder{asc, asc}}, textOnly, "", false, ""},
		"direction differs":           {schema.Index{Columns: cols, Orders: []schema.KeyOrder{{}, {Direction: schema.Descending}}}, schema.Index{Columns: cols, Orders: []schema.KeyOrder{asc, asc}}, textOnly, FindingIndexOrder, false, "sorts b DESC NULLS FIRST, the database's sorts b ASC NULLS LAST"},
		"nulls default for DESC":      {schema.Index{Columns: cols, Orders: []schema.KeyOrder{{}, {Direction: schema.Descending}}}, schema.Index{Columns: cols, Orders: []schema.KeyOrder{asc, desc}}, textOnly, "", false, ""},
		"nulls not reported":          {schema.Index{Columns: cols, Orders: []schema.KeyOrder{{}, {Nulls: schema.NullsFirst}}}, schema.Index{Columns: cols, Orders: []schema.KeyOrder{{Direction: schema.Ascending}, {Direction: schema.Ascending}}}, textOnly, "", false, ""},
		"nulls differ":                {schema.Index{Columns: cols, Orders: []schema.KeyOrder{{}, {Nulls: schema.NullsFirst}}}, schema.Index{Columns: cols, Orders: []schema.KeyOrder{asc, asc}}, textOnly, FindingIndexOrder, false, "sorts b ASC NULLS FIRST"},
		"declared partial only":       {schema.Index{Columns: cols, Where: "a IS NULL"}, schema.Index{Columns: cols}, textOnly, FindingIndexPredicate, false, "is partial (WHERE a IS NULL) and the database's is not"},
		"database partial only":       {schema.Index{Columns: cols}, schema.Index{Columns: cols, Where: "(a IS NULL)"}, textOnly, FindingIndexPredicate, false, "the database's index on (a, b) is partial (WHERE (a IS NULL)) and the DDL's is not"},
		"same normal form":            {schema.Index{Columns: cols, Where: `"a" IS NULL`}, schema.Index{Columns: cols, Where: "(a IS NULL)"}, textOnly, "", false, ""},
		"not compared without engine": {schema.Index{Columns: cols, Where: "a = 'x'"}, schema.Index{Columns: cols, Where: "(a = 'x'::text)"}, textOnly, FindingIndexPredicateNotCompared, true, "partial on both sides, not compared"},
		"different on SQLite":         {schema.Index{Columns: cols, Where: "a = 'x'"}, schema.Index{Columns: cols, Where: "a = 'y'"}, textStrict, FindingIndexPredicate, false, "is WHERE a = 'x', the database's is WHERE a = 'y'"},
		"nulls not distinct declared": {schema.Index{Columns: cols, Unique: true, NullsNotDistinct: true}, schema.Index{Columns: cols, Unique: true}, textOnly, FindingIndexNullsDistinct, false, "is NULLS NOT DISTINCT (two NULL keys collide), the database's is NULLS DISTINCT"},
		"nulls not distinct live":     {schema.Index{Columns: cols, Unique: true}, schema.Index{Columns: cols, Unique: true, NullsNotDistinct: true}, textOnly, FindingIndexNullsDistinct, false, "is NULLS DISTINCT (NULL keys never collide), the database's is NULLS NOT DISTINCT"},
		"nulls not distinct both":     {schema.Index{Columns: cols, Unique: true, NullsNotDistinct: true}, schema.Index{Columns: cols, Unique: true, NullsNotDistinct: true}, textOnly, "", false, ""},
	} {
		got := run(c.want, c.got, c.cmp)
		if c.kind == "" {
			if len(got) != 0 {
				t.Errorf("%s: %v", name, got)
			}
			continue
		}
		if len(got) != 1 || got[0].Kind != c.kind || got[0].Warning != c.warn || !strings.Contains(got[0].Message, c.msg) {
			t.Errorf("%s: got %+v, want one %s containing %q", name, got, c.kind, c.msg)
		}
	}
}

// TestMatchIndex_PrefersTheUnusedAndTheNamed pins that two declared indexes
// over the same columns, one partial and one not, each find their own
// database index rather than both the first.
func TestMatchIndex_PrefersTheUnusedAndTheNamed(t *testing.T) {
	got := []schema.Index{{Name: "full", Columns: []string{"a"}}, {Name: "part", Columns: []string{"a"}, Where: "a > 0"}}
	used := map[int]bool{}
	if i := matchIndex(schema.Index{Name: "part", Columns: []string{"a"}, Where: "a > 0"}, got, used); i != 1 {
		t.Fatalf("partial matched %d", i)
	}
	used[1] = true
	if i := matchIndex(schema.Index{Columns: []string{"a"}, Where: "a > 0"}, got, used); i != 0 {
		t.Fatalf("an unnamed second declaration took the used index: %d", i)
	}
}
