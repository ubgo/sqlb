package enginetest

import (
	"context"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/sqlite"
)

// TestCatalog_SQLiteRelationsHoldTheDatabasesNames reads who holds each name
// in the namespace a CREATE INDEX makes its name in: a table, an index with
// its table, a UNIQUE constraint's index under the name SQLite gives it, a
// view, compared without case as SQLite compares names, and nothing for a
// trigger, whose names SQLite keeps apart, or a free name. It also pins the
// reason the reader exists: CREATE INDEX IF NOT EXISTS of a name another
// table's index holds, in another case, is skipped.
func TestCatalog_SQLiteRelationsHoldTheDatabasesNames(t *testing.T) {
	ctx := context.Background()
	db := catalogDB(t,
		`CREATE TABLE rel_widgets (id INTEGER PRIMARY KEY, label TEXT, sku TEXT, CONSTRAINT rel_sku UNIQUE (sku))`,
		`CREATE INDEX rel_by_label ON rel_widgets (label)`,
		`CREATE VIEW rel_view AS SELECT 1 AS one`,
		`CREATE TRIGGER rel_trigger AFTER INSERT ON rel_widgets BEGIN SELECT 1; END`,
		`CREATE INDEX rel_trigger ON rel_widgets (sku)`,
		`CREATE TABLE rel_gadgets (label TEXT)`,
		`CREATE INDEX IF NOT EXISTS REL_BY_LABEL ON rel_gadgets (label)`,
	)
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_index_list('rel_gadgets')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rel_gadgets has %d indexes (%v); IF NOT EXISTS was expected to skip a name another table's index holds", n, err)
	}
	got, err := catalog.Relations(ctx, db, sqlite.Dialect{}, []string{"rel_widgets", "REL_BY_LABEL", "sqlite_autoindex_rel_widgets_1", "rel_sku", "main.rel_view", "rel_trigger", "rel_free"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]catalog.Relation{
		"rel_widgets":                    {Schema: "main", Name: "rel_widgets", Kind: catalog.RelationTable},
		"REL_BY_LABEL":                   {Schema: "main", Name: "rel_by_label", Kind: catalog.RelationIndex, Table: "rel_widgets"},
		"sqlite_autoindex_rel_widgets_1": {Schema: "main", Name: "sqlite_autoindex_rel_widgets_1", Kind: catalog.RelationIndex, Table: "rel_widgets"},
		"main.rel_view":                  {Schema: "main", Name: "rel_view", Kind: catalog.RelationView},
		"rel_trigger":                    {Schema: "main", Name: "rel_trigger", Kind: catalog.RelationIndex, Table: "rel_widgets"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Relations = %+v\nwant %+v", got, want)
	}
}
