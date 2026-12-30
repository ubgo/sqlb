package enginetest

import (
	"context"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/postgres"
)

// TestCatalog_PostgresReadsUniqueConstraints reads which unique indexes are a
// UNIQUE constraint's, which DROP INDEX refuses: not a CREATE UNIQUE INDEX on
// the same columns, nor one a foreign key references, which pg_constraint
// names too.
func TestCatalog_PostgresReadsUniqueConstraints(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	_, _ = db.ExecContext(ctx, `DROP SCHEMA IF EXISTS cat_unique CASCADE`)
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, `DROP SCHEMA IF EXISTS cat_unique CASCADE`) })
	for _, q := range []string{
		`CREATE SCHEMA cat_unique`,
		`CREATE TABLE cat_unique.items (id int PRIMARY KEY, name text, size text, CONSTRAINT items_key UNIQUE (name, size))`,
		`CREATE UNIQUE INDEX items_index ON cat_unique.items (size)`,
		`CREATE TABLE cat_unique.uses (size text REFERENCES cat_unique.items (size))`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := catalog.Read(ctx, db, postgres.Dialect{}, []string{"cat_unique.items"})
	if err != nil {
		t.Fatal(err)
	}
	lt := snap.Tables["cat_unique.items"]
	want := []catalog.UniqueConstraint{{Name: "items_key", Index: "items_key", Columns: []string{"name", "size"}}}
	if len(lt.Indexes) != 2 || !reflect.DeepEqual(lt.UniqueConstraints, want) {
		t.Fatalf("indexes %+v, unique constraints %+v, want %+v", lt.Indexes, lt.UniqueConstraints, want)
	}
}
