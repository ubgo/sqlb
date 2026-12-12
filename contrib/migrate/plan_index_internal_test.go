package migrate

import (
	"testing"

	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

// TestDuplicatesQuery_SkipsNullKeysAndKeepsThePredicate pins the duplicates
// check's query: every key column as text, rows with a NULL in the key left
// out as Postgres leaves them out of a unique index, a partial index's
// predicate kept, and one duplicated key at most.
func TestDuplicatesQuery_SkipsNullKeysAndKeepsThePredicate(t *testing.T) {
	ix := schema.Index{Name: "widgets_sku", Unique: true, Columns: []string{"sku", "color"}, Where: "qty > 0"}
	got := keyGroupQuery(pg.Dialect{}, `"acme"."widgets"`, ix.Columns, make([]string, len(ix.Columns)), ix.Where, false)
	want := `SELECT CAST("sku" AS text) COLLATE "C", CAST("color" AS text) COLLATE "C", CAST(count(*) AS text) FROM "acme"."widgets" WHERE "sku" IS NOT NULL AND "color" IS NOT NULL AND (qty > 0) GROUP BY "sku", "color" HAVING count(*) > 1 LIMIT 1`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// TestDuplicatesQuery_CountsNullKeysForNullsNotDistinct pins the query of a
// key that counts NULL as a value (NULLS NOT DISTINCT): no IS NOT NULL
// filter, so GROUP BY puts NULLs in the same places in one group, as the
// index does, a partial index's predicate still kept, and no WHERE at all
// when there is nothing to filter; quoteEach writes a NULL firstRow read as
// NULL, not as a value.
func TestDuplicatesQuery_CountsNullKeysForNullsNotDistinct(t *testing.T) {
	cols := []string{"sku", "color"}
	got := keyGroupQuery(pg.Dialect{}, `"widgets"`, cols, make([]string, 2), "qty > 0", true)
	want := `SELECT CAST("sku" AS text) COLLATE "C", CAST("color" AS text) COLLATE "C", CAST(count(*) AS text) FROM "widgets" WHERE (qty > 0) GROUP BY "sku", "color" HAVING count(*) > 1 LIMIT 1`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	got = keyGroupQuery(pg.Dialect{}, `"widgets"`, cols, make([]string, 2), "", true)
	want = `SELECT CAST("sku" AS text) COLLATE "C", CAST("color" AS text) COLLATE "C", CAST(count(*) AS text) FROM "widgets" GROUP BY "sku", "color" HAVING count(*) > 1 LIMIT 1`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := quoteEach([]string{"a", nullValue}); got != `"a", NULL` {
		t.Fatalf("quoteEach wrote %s", got)
	}
}

// TestDuplicatesQuery_GroupsAKeyUnderItsOwnCollation pins that a key stating
// a collation of its own is grouped under it, as the index compares it, and
// selected as the smallest and the largest value of its group, while a key
// stating none is grouped as its column is; keyGroupValues reads that row
// back as the two keys and the count.
func TestDuplicatesQuery_GroupsAKeyUnderItsOwnCollation(t *testing.T) {
	collated := []string{`"label" COLLATE "und-ci"`, ""}
	got := keyGroupQuery(pg.Dialect{}, `"tags"`, []string{"label", "tenant"}, collated, "", false)
	want := `SELECT CAST(min("label") AS text) COLLATE "C", CAST(max("label") AS text) COLLATE "C", CAST("tenant" AS text) COLLATE "C", CAST(count(*) AS text) FROM "tags" WHERE "label" IS NOT NULL AND "tenant" IS NOT NULL GROUP BY "label" COLLATE "und-ci", "tenant" HAVING count(*) > 1 LIMIT 1`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if n := keyGroupWidth([]string{"label", "tenant"}, collated); n != 4 {
		t.Fatalf("width %d, want 4", n)
	}
	low, high, count := keyGroupValues([]string{"A", "a", "t1", "2"}, collated)
	if low[0] != "A" || high[0] != "a" || low[1] != "t1" || high[1] != "t1" || count != "2" {
		t.Fatalf("low %q, high %q, count %q", low, high, count)
	}
}
