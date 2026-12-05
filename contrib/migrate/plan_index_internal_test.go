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
	got := duplicatesQuery(pg.Dialect{}, `"acme"."widgets"`, ix)
	want := `SELECT CAST("sku" AS text), CAST("color" AS text), count(*) FROM "acme"."widgets" WHERE "sku" IS NOT NULL AND "color" IS NOT NULL AND (qty > 0) GROUP BY "sku", "color" HAVING count(*) > 1 LIMIT 1`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
