package enginetest

import (
	"context"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	dialect "github.com/ubgo/sqlb/dialect/sqlite"
)

// TestCatalog_SQLiteReadsUniqueConstraints reads which unique indexes are a
// UNIQUE constraint's, with the name SQLite reports nowhere: two constraints
// on the same columns share one index, one on the primary key's columns has
// none of its own, and a CREATE UNIQUE INDEX is no constraint. A constraint
// follows its columns through RENAME COLUMN.
func TestCatalog_SQLiteReadsUniqueConstraints(t *testing.T) {
	ctx := context.Background()
	db := catalogDB(t)
	for _, q := range []string{
		`CREATE TABLE uc_items (code TEXT PRIMARY KEY, "a b" TEXT CONSTRAINT ab UNIQUE ON CONFLICT IGNORE, name TEXT, size TEXT,
			CONSTRAINT one UNIQUE (name, size), CONSTRAINT two UNIQUE (name, size), CONSTRAINT again UNIQUE (code), UNIQUE (size))`,
		`CREATE UNIQUE INDEX uc_items_named ON uc_items (name)`,
		`ALTER TABLE uc_items RENAME COLUMN name TO title`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := catalog.Read(ctx, db, dialect.Dialect{}, []string{"uc_items"})
	if err != nil {
		t.Fatal(err)
	}
	lt := snap.Tables["uc_items"]
	index := func(cols ...string) string {
		for _, ix := range lt.Indexes {
			if ix.Name != "uc_items_named" && reflect.DeepEqual(ix.Columns, cols) {
				return ix.Name
			}
		}
		t.Fatalf("no index of the engine's on %q among %+v", cols, lt.Indexes)
		return ""
	}
	want := []catalog.UniqueConstraint{
		{Name: "ab", Index: index("a b"), Columns: []string{"a b"}, Conflict: "IGNORE"},
		{Name: "one", Index: index("title", "size"), Columns: []string{"title", "size"}},
		{Name: "two", Index: index("title", "size"), Columns: []string{"title", "size"}},
		{Name: "again", Columns: []string{"code"}},
		{Index: index("size"), Columns: []string{"size"}},
	}
	if !reflect.DeepEqual(lt.UniqueConstraints, want) {
		t.Fatalf("unique constraints\n%+v\nwant\n%+v", lt.UniqueConstraints, want)
	}
}
