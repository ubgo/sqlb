package enginetest

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/schema"
)

// catalogTables is what the catalogue tests create inside their transaction:
// a table in a schema of its own, a same-named table in the default schema,
// and a table in the default schema referencing the first across schemas.
var catalogTables = []string{
	`CREATE SCHEMA cat_shop`,
	`CREATE TABLE cat_shop.cat_widgets (shop text NOT NULL, sku text NOT NULL, name text NOT NULL DEFAULT 'unnamed', price bigint, PRIMARY KEY (shop, sku))`,
	`CREATE INDEX cat_widgets_named ON cat_shop.cat_widgets (name DESC NULLS LAST, price) WHERE name <> 'unnamed'`,
	`CREATE INDEX cat_widgets_lower ON cat_shop.cat_widgets (lower(name))`,
	`CREATE UNIQUE INDEX cat_widgets_sku ON cat_shop.cat_widgets (sku) INCLUDE (price)`,
	`CREATE TABLE cat_widgets (note text)`,
	`CREATE TABLE cat_orders (id bigint PRIMARY KEY, shop text NOT NULL, sku text NOT NULL, placed date NOT NULL,
		CONSTRAINT cat_orders_widget_fk FOREIGN KEY (shop, sku) REFERENCES cat_shop.cat_widgets ON DELETE CASCADE)`,
	`CREATE TABLE cat_unnamed (id bigint PRIMARY KEY)`,
}

// TestCatalog_PostgresReadsATableInItsOwnSchema reads, on a transaction, a
// table by schema.name, a same-named table by its bare name, and a table that
// references the first across schemas, and pins what each holds: columns in
// order with their defaults as Postgres prints them, the key, an index with
// its orders and predicate, an INCLUDE column that is not a key column, an
// expression index left out, and the cross-schema foreign key. A table not
// named is never in the snapshot.
func TestCatalog_PostgresReadsATableInItsOwnSchema(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx, catalogTables...)
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_shop.cat_widgets", "cat_widgets", "cat_orders", "cat_missing"})
		if err != nil {
			t.Fatal(err)
		}
		if def := scalar(t, tx, `SELECT current_schema()`); snap.DefaultSchema != def || len(snap.Tables) != 3 {
			t.Fatalf("default schema %q (server %q), %d tables: %v", snap.DefaultSchema, def, len(snap.Tables), snap.Tables)
		}
		unnamed := "'unnamed'::text"
		want := catalog.Table{
			Schema: "cat_shop", Name: "cat_widgets",
			Columns: []catalog.Column{
				{Name: "shop", Type: "text"}, {Name: "sku", Type: "text"},
				{Name: "name", Type: "text", Default: &unnamed}, {Name: "price", Type: "bigint", Nullable: true},
			},
			PrimaryKey: []string{"shop", "sku"},
			Indexes: []schema.Index{
				{
					Name: "cat_widgets_named", Columns: []string{"name", "price"},
					Orders: []schema.KeyOrder{{Direction: schema.Descending, Nulls: schema.NullsLast}, {Direction: schema.Ascending, Nulls: schema.NullsLast}},
					Where:  "(name <> 'unnamed'::text)",
				},
				{Name: "cat_widgets_sku", Columns: []string{"sku"}, Unique: true, Orders: []schema.KeyOrder{{Direction: schema.Ascending, Nulls: schema.NullsLast}}},
			},
		}
		if got := snap.Tables["cat_shop.cat_widgets"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("cat_shop.cat_widgets:\n got %+v\nwant %+v", got, want)
		}
		if got := snap.Tables["cat_widgets"]; got.Schema != snap.DefaultSchema || len(got.Columns) != 1 || got.Columns[0].Name != "note" {
			t.Fatalf("the bare name read another schema's table: %+v", got)
		}
		wantFK := []schema.ForeignKey{{
			Name: "cat_orders_widget_fk", Columns: []string{"shop", "sku"}, RefTable: "cat_shop.cat_widgets", RefColumns: []string{"shop", "sku"},
			OnDelete: schema.Cascade, OnUpdate: schema.NoAction,
		}}
		if got := snap.Tables["cat_orders"].ForeignKeys; !reflect.DeepEqual(got, wantFK) {
			t.Fatalf("cat_orders foreign keys:\n got %+v\nwant %+v", got, wantFK)
		}
		all, err := catalog.Tables(ctx, tx, postgres.Dialect{})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"cat_shop.cat_widgets", snap.DefaultSchema + ".cat_widgets", snap.DefaultSchema + ".cat_unnamed"} {
			if !slices.Contains(all, name) {
				t.Errorf("Tables lacks %s: %v", name, all)
			}
		}
	})
}

// TestCatalog_PostgresNotNullConstraintsAreNotForeignKeys pins the Postgres
// 18 catalogue change by name: 18 keeps every NOT NULL as a pg_constraint row
// of contype 'n', and a foreign-key read that did not say contype 'f' would
// read those rows as foreign keys with no referenced table. On 18 the test
// first proves the 'n' rows are there, so it cannot pass vacuously; on 17 it
// still pins the foreign keys and says the trap was not present.
func TestCatalog_PostgresNotNullConstraintsAreNotForeignKeys(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	v := versionOf(t, db)
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx, catalogTables...)
		n := scalar(t, tx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'cat_orders'::regclass AND contype = 'n'`)
		switch {
		case v >= 180000 && n != "4":
			t.Fatalf("Postgres 18 should keep the four NOT NULL columns as contype 'n' rows, found %s", n)
		case v < 180000:
			t.Logf("Postgres %d has no contype 'n' rows (%s); the foreign keys are still pinned", v/10000, n)
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_orders"})
		if err != nil {
			t.Fatal(err)
		}
		o := snap.Tables["cat_orders"]
		if len(o.ForeignKeys) != 1 || o.ForeignKeys[0].Name != "cat_orders_widget_fk" || !slices.Equal(o.PrimaryKey, []string{"id"}) {
			t.Fatalf("cat_orders keys: %+v", o)
		}
		for _, c := range o.Columns {
			if c.Nullable {
				t.Errorf("%s read as nullable", c.Name)
			}
		}
	})
}

// TestCatalog_PostgresComparesPredicatesOnTheCallersTransaction pins A8 on
// a real server: the comparer runs in a savepoint of the transaction it is
// given, so the engine's reprint of a predicate is judged the same, a changed
// one different, and one that does not parse is not compared while the
// transaction, which Postgres aborted, carries on with nothing left behind.
// Given a pool with no transaction it says it could not compare.
func TestCatalog_PostgresComparesPredicatesOnTheCallersTransaction(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx, catalogTables...)
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_shop.cat_widgets"})
		if err != nil {
			t.Fatal(err)
		}
		live := snap.Tables["cat_shop.cat_widgets"].Indexes[0].Where
		widgets := schema.Table{Schema: "cat_shop", Name: "cat_widgets"}
		cmp := catalog.PredicatesOn(ctx, tx, postgres.Dialect{})
		if got, why := cmp(widgets, "name <> 'unnamed'", live); got != catalog.PredicateSame {
			t.Errorf("the declared text against the engine's reprint %q: %v (%s)", live, got, why)
		}
		if got, why := cmp(widgets, "name <> 'nameless'", live); got != catalog.PredicateDifferent {
			t.Errorf("a changed predicate: %v (%s)", got, why)
		}
		if got, why := cmp(widgets, "name <> <> 'unnamed'", live); got != catalog.PredicateNotCompared || !strings.Contains(why, "syntax") {
			t.Errorf("a predicate that does not parse: %v (%s)", got, why)
		}
		if n := scalar(t, tx, `SELECT count(*) FROM cat_shop.cat_widgets`); n != "0" {
			t.Fatalf("the transaction did not carry on: %s", n)
		}
		if n := scalar(t, tx, `SELECT count(*) FROM pg_class WHERE relname LIKE 'sqlb\_catalog\_predicate%'`); n != "0" {
			t.Errorf("%s temporary views were left behind", n)
		}
	})
	got, why := catalog.PredicatesOn(ctx, db, postgres.Dialect{})(schema.Table{Name: "cat_widgets"}, "a = 1", "(a = 2)")
	if got != catalog.PredicateNotCompared || !strings.Contains(why, "SAVEPOINT") {
		t.Errorf("a pool with no transaction: %v (%s)", got, why)
	}
}
