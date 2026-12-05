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
// an expression index named rather than described, the index MySQL made for
// the foreign key, and the foreign key. A table not named is never in the snapshot.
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
		t.Fatalf("cat_shop.cat_widgets indexes (the expression index named elsewhere):\n got %+v\nwant %+v", w.Indexes, wantIx)
	}
	if want := []schema.EngineIndexRef{{Name: "cat_widgets_lower"}}; !reflect.DeepEqual(w.EngineIndexes, want) {
		t.Errorf("the expression index by name: %+v", w.EngineIndexes)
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

// TestCatalog_MySQLReadsColumnFactsChecksAndComments reads what MySQL adds
// to a column and a table: AUTO_INCREMENT as a BY DEFAULT identity, a stored
// and a virtual generated column with MySQL's reprint of the expression, a
// collation by name, compared without case through catalog.SameCollation,
// comments, checks with their predicates, and table_rows, 0 for a new table,
// the count after ANALYZE TABLE and -1 for a view, which has no estimate.
func TestCatalog_MySQLReadsColumnFactsChecksAndComments(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	drops := []string{`DROP VIEW IF EXISTS cat_cheap`, `DROP TABLE IF EXISTS cat_gadgets`}
	cleanup(t, db, drops...)
	for _, q := range append(drops,
		`CREATE TABLE cat_gadgets (id bigint AUTO_INCREMENT PRIMARY KEY, price int COMMENT 'in cents',
			doubled int GENERATED ALWAYS AS (price * 2) STORED, half int AS (price / 2) VIRTUAL,
			name varchar(20) COLLATE utf8mb4_bin,
			CONSTRAINT cat_gadgets_price_positive CHECK (price > 0)) COMMENT 'the gadgets'`,
		`CREATE VIEW cat_cheap AS SELECT id FROM cat_gadgets WHERE price < 10`,
	) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	read := func() catalog.Snapshot {
		snap, err := catalog.Read(ctx, db, mysql.Dialect{}, []string{"cat_gadgets", "cat_cheap"})
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	snap := read()
	g := snap.Tables["cat_gadgets"]
	if g.Comment != "the gadgets" || g.EstimatedRows != 0 || snap.Tables["cat_cheap"].EstimatedRows != -1 {
		t.Errorf("comment and estimates: table %q %d, view %d", g.Comment, g.EstimatedRows, snap.Tables["cat_cheap"].EstimatedRows)
	}
	cols := map[string]catalog.Column{}
	for _, c := range g.Columns {
		cols[c.Name] = c
	}
	if c := cols["id"]; c.Identity != schema.IdentityByDefault || c.Nullable {
		t.Errorf("AUTO_INCREMENT: %+v", c)
	}
	if c := cols["price"]; c.Comment != "in cents" || c.Identity != schema.IdentityNone || c.Generated != (schema.Generated{}) {
		t.Errorf("price: %+v", c)
	}
	if c := cols["doubled"]; c.Generated != (schema.Generated{Expr: "(`price` * 2)", Stored: true}) || c.Default != nil {
		t.Errorf("stored generated: %+v", c)
	}
	if c := cols["half"]; c.Generated != (schema.Generated{Expr: "(`price` / 2)"}) {
		t.Errorf("virtual generated: %+v", c)
	}
	if c := cols["name"]; c.Collation != "utf8mb4_bin" || !catalog.SameCollation("UTF8MB4_BIN", c) || catalog.SameCollation("utf8mb4_0900_ai_ci", c) {
		t.Errorf("collation: %+v", c)
	}
	if want := []schema.Check{{Name: "cat_gadgets_price_positive", Expr: "(`price` > 0)"}}; !reflect.DeepEqual(g.Checks, want) {
		t.Errorf("checks %+v, want %+v", g.Checks, want)
	}
	for _, q := range []string{`INSERT INTO cat_gadgets (price, name) VALUES (1, 'a'), (2, 'b'), (3, 'c')`, `ANALYZE TABLE cat_gadgets`} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if got := read().Tables["cat_gadgets"].EstimatedRows; got != 3 {
		t.Errorf("EstimatedRows after ANALYZE TABLE: %d", got)
	}
}
