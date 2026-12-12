package enginetest

import (
	"context"
	"slices"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	dialect "github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/sqlite"
)

// TestCatalog_SQLiteReadsKeyCollations reads the collation an index key or a
// primary key's part states of its own, which pragma_index_xinfo reports as
// the collation the key compares under: the key's own, its column's, or
// BINARY. A key whose collation is not its column's states one; a key that
// states its column's own reads as stating none, which compares the same.
// What the builders describe and what the catalogue reads are the same by
// KeyCollationDifference, and differ on exactly the key that changed.
func TestCatalog_SQLiteReadsKeyCollations(t *testing.T) {
	ctx := context.Background()
	items := sqlb.Table{Name: "kc_items"}
	code, name, id := sqlb.Col[string](items, "code"), sqlb.Col[string](items, "name"), sqlb.Col[int64](items, "id")
	create := sqlite.CreateTable(items).Column(ddl.Column(code), ddl.Column(name), ddl.Column(id)).
		Clause(sqlite.ColumnCollate(code, sqlite.NoCase), sqlite.PrimaryKeyOn(sqlite.Key(code).Collate(sqlite.RTrim), sqlite.Key(id)))
	ix := sqlite.CreateIndex(sqlite.Index{Name: "kc_items_keys"}, items).Unique().
		On(sqlite.IndexKey(name).Collate(sqlite.NoCase), sqlite.IndexKey(code).Collate(sqlite.NoCase), sqlite.IndexKey(code).Collate(sqlite.Binary))
	db := catalogDB(t)
	for _, b := range []interface{ Build() (ddl.Script, error) }{create, ix} {
		s, err := b.Build()
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range s {
			if _, err := db.ExecContext(ctx, st.SQL); err != nil {
				t.Fatalf("%s: %v", st.SQL, err)
			}
		}
	}
	desc, err := create.Describe()
	if err != nil {
		t.Fatal(err)
	}
	ixDesc, err := ix.Describe()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := catalog.Read(ctx, db, dialect.Dialect{}, []string{"kc_items"})
	if err != nil {
		t.Fatal(err)
	}
	lt := snap.Tables["kc_items"]
	if !slices.Equal(lt.PrimaryKeyCollations, []string{"RTRIM", ""}) {
		t.Fatalf("primary key collations %q", lt.PrimaryKeyCollations)
	}
	if len(lt.Indexes) != 1 || !slices.Equal(lt.Indexes[0].Collations, []string{"NOCASE", "", "BINARY"}) {
		t.Fatalf("index key collations %+v", lt.Indexes)
	}
	if d, l := catalog.KeyCollationDifference(lt.PrimaryKey, desc.PrimaryKeyCollations, lt.PrimaryKeyCollations, lt); d != nil {
		t.Errorf("the primary key as built differs from its description: %q, %q", d, l)
	}
	if d, l := catalog.KeyCollationDifference(lt.Indexes[0].Columns, ixDesc.Collations, lt.Indexes[0].Collations, lt); d != nil {
		t.Errorf("the index as built differs from its description: %q, %q", d, l)
	}
	if d, l := catalog.KeyCollationDifference(lt.Indexes[0].Columns, nil, lt.Indexes[0].Collations, lt); !slices.Equal(d, []string{"name", "code"}) || !slices.Equal(l, []string{"name COLLATE NOCASE", "code COLLATE BINARY"}) {
		t.Errorf("an index declared with no key collations: %q, %q", d, l)
	}
	// SQLite reads a collation's name without case, and so does the
	// comparison; a table with a rowid key has no key index and none.
	if d, _ := catalog.KeyCollationDifference(lt.PrimaryKey, []string{"rtrim", ""}, lt.PrimaryKeyCollations, lt); d != nil {
		t.Errorf("a collation named in lower case: %q", d)
	}
	db2 := catalogDB(t, `CREATE TABLE kc_rowid (id INTEGER PRIMARY KEY, n TEXT)`)
	snap, err = catalog.Read(ctx, db2, dialect.Dialect{}, []string{"kc_rowid"})
	if err != nil || snap.Tables["kc_rowid"].PrimaryKeyCollations != nil {
		t.Fatalf("a rowid key: %q (%v)", snap.Tables["kc_rowid"].PrimaryKeyCollations, err)
	}
}
