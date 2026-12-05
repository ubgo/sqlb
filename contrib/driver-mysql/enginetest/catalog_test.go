package enginetest

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/schema"
)

// TestCatalog_MySQLReadsATableInItsOwnSchema reads a table in a database of
// its own, MySQL's schema, by schema.name, a same-named table in the default
// database by its bare name, and a table referencing the first across
// databases, and pins what each holds: a literal default quoted and an
// expression kept, column_type beside data_type, the key, a descending index,
// an expression index left out, the index MySQL made for the foreign key, and
// the foreign key. A table not named is never in the snapshot.
func TestCatalog_MySQLReadsATableInItsOwnSchema(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	drops := []string{`DROP TABLE IF EXISTS cat_orders`, `DROP TABLE IF EXISTS cat_widgets`, `DROP TABLE IF EXISTS cat_unnamed`, `DROP DATABASE IF EXISTS cat_shop`}
	cleanup(t, db, drops...)
	for _, q := range append(drops,
		`CREATE DATABASE cat_shop`,
		`CREATE TABLE cat_shop.cat_widgets (shop varchar(40) NOT NULL, sku varchar(40) NOT NULL, name varchar(80) NOT NULL DEFAULT 'it''s', made datetime(6) NOT NULL DEFAULT (utc_timestamp(6)), PRIMARY KEY (shop, sku))`,
		`CREATE INDEX cat_widgets_named ON cat_shop.cat_widgets (name DESC, made)`,
		`CREATE INDEX cat_widgets_lower ON cat_shop.cat_widgets ((lower(name)))`,
		`CREATE TABLE cat_widgets (note text)`,
		`CREATE TABLE cat_orders (id bigint PRIMARY KEY, shop varchar(40) NOT NULL, sku varchar(40) NOT NULL,
			CONSTRAINT cat_orders_widget_fk FOREIGN KEY (shop, sku) REFERENCES cat_shop.cat_widgets (shop, sku) ON DELETE CASCADE)`,
		`CREATE TABLE cat_unnamed (id bigint PRIMARY KEY)`,
	) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := catalog.Read(ctx, db, mysql.Dialect{}, []string{"cat_shop.cat_widgets", "cat_widgets", "cat_orders", "cat_missing"})
	if err != nil {
		t.Fatal(err)
	}
	var def string
	if err := db.QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if snap.DefaultSchema != def || len(snap.Tables) != 3 {
		t.Fatalf("default schema %q (server %q), %d tables: %v", snap.DefaultSchema, def, len(snap.Tables), snap.Tables)
	}
	w := snap.Tables["cat_shop.cat_widgets"]
	if w.Schema != "cat_shop" || len(w.Columns) != 4 || !slices.Equal(w.PrimaryKey, []string{"shop", "sku"}) {
		t.Fatalf("cat_shop.cat_widgets: %+v", w)
	}
	if c := w.Columns[2]; c.Name != "name" || c.Type != "varchar" || c.ColumnType != "varchar(80)" || c.Default == nil || *c.Default != "'it''s'" {
		t.Errorf("a literal default is quoted, column_type kept: %+v", c)
	}
	if c := w.Columns[3]; c.Default == nil || *c.Default != "utc_timestamp(6)" {
		t.Errorf("an expression default is kept as MySQL prints it: %+v %v", c, deref(c.Default))
	}
	wantIx := []schema.Index{{
		Name: "cat_widgets_named", Columns: []string{"name", "made"},
		Orders: []schema.KeyOrder{{Direction: schema.Descending}, {Direction: schema.Ascending}},
	}}
	if !reflect.DeepEqual(w.Indexes, wantIx) {
		t.Fatalf("cat_shop.cat_widgets indexes (the expression index left out):\n got %+v\nwant %+v", w.Indexes, wantIx)
	}
	if got := snap.Tables["cat_widgets"]; got.Schema != def || len(got.Columns) != 1 || got.Columns[0].Name != "note" {
		t.Fatalf("the bare name read another database's table: %+v", got)
	}
	o := snap.Tables["cat_orders"]
	wantFK := []schema.ForeignKey{{
		Name: "cat_orders_widget_fk", Columns: []string{"shop", "sku"}, RefTable: "cat_shop.cat_widgets", RefColumns: []string{"shop", "sku"},
		OnDelete: schema.Cascade, OnUpdate: schema.NoAction,
	}}
	if !reflect.DeepEqual(o.ForeignKeys, wantFK) {
		t.Fatalf("cat_orders foreign keys:\n got %+v\nwant %+v", o.ForeignKeys, wantFK)
	}
	if len(o.Indexes) != 1 || o.Indexes[0].Name != "cat_orders_widget_fk" {
		t.Errorf("the index MySQL made for the foreign key: %+v", o.Indexes)
	}
	all, err := catalog.Tables(ctx, db, mysql.Dialect{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cat_shop.cat_widgets", def + ".cat_widgets", def + ".cat_unnamed"} {
		if !slices.Contains(all, name) {
			t.Errorf("Tables lacks %s: %v", name, all)
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}
