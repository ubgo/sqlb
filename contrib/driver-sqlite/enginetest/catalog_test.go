package enginetest

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	driversqlite "github.com/ubgo/sqlb/contrib/driver-sqlite"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/schema"
)

// catalogDB is a fresh in-memory database for one catalogue test.
func catalogDB(t *testing.T, ddl ...string) *sql.DB {
	t.Helper()
	db, err := driversqlite.Memory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range ddl {
		if _, err := db.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return db
}

// TestCatalog_SQLiteKeyNullabilityIsTheEngines pins SQLite's rule that a
// primary-key column holds NULL unless it is the rowid, NOT NULL, or in a
// STRICT or WITHOUT ROWID table, by asking the engine rather than a table:
// each shape tries to insert a NULL key, and Read must say nullable exactly
// when the insert stores one. INTEGER PRIMARY KEY DESC is the documented trap,
// an integer key that is not the rowid.
func TestCatalog_SQLiteKeyNullabilityIsTheEngines(t *testing.T) {
	ctx := context.Background()
	shapes := map[string]string{
		"k_text":      `CREATE TABLE k_text (k TEXT PRIMARY KEY)`,
		"k_rowid":     `CREATE TABLE k_rowid (k INTEGER PRIMARY KEY)`,
		"k_desc":      `CREATE TABLE k_desc (k INTEGER PRIMARY KEY DESC)`,
		"k_strict":    `CREATE TABLE k_strict (k TEXT PRIMARY KEY) STRICT`,
		"k_norowid":   `CREATE TABLE k_norowid (k TEXT PRIMARY KEY) WITHOUT ROWID`,
		"k_notnull":   `CREATE TABLE k_notnull (k TEXT NOT NULL PRIMARY KEY)`,
		"k_composite": `CREATE TABLE k_composite (k INTEGER, j INTEGER, PRIMARY KEY (k, j))`,
	}
	var names []string
	db := catalogDB(t)
	for name, q := range shapes {
		names = append(names, name)
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := catalog.Read(ctx, db, sqlite.Dialect{}, names)
	if err != nil {
		t.Fatal(err)
	}
	for table := range shapes {
		ins := `INSERT INTO ` + table + ` (k) VALUES (NULL)`
		if table == "k_composite" {
			ins = `INSERT INTO k_composite (k, j) VALUES (NULL, 1)`
		}
		_, insErr := db.ExecContext(ctx, ins)
		engineStores := insErr == nil
		// The rowid alias turns a NULL into a fresh rowid rather than storing
		// it, so a successful insert there is not a stored NULL.
		if table == "k_rowid" {
			var nulls int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM k_rowid WHERE k IS NULL`).Scan(&nulls); err != nil {
				t.Fatal(err)
			}
			engineStores = nulls > 0
		}
		tbl, ok := snap.Tables[table]
		if !ok || tbl.Columns[0].Name != "k" {
			t.Fatalf("%s not read: %+v", table, snap.Tables)
		}
		if got := tbl.Columns[0].Nullable; got != engineStores {
			t.Errorf("%s: Read says nullable=%v, the engine stores a NULL key: %v (%v)", table, got, engineStores, insErr)
		}
	}
	if got := snap.Tables["k_composite"].PrimaryKey; !slices.Equal(got, []string{"k", "j"}) {
		t.Errorf("composite key in key order: %v", got)
	}
}

// TestCatalog_SQLiteReadsOnlyTheNamedTables reads two tables, one by its bare
// name and one as main.name, on a transaction, and pins what each holds: the
// columns in order with their defaults, a descending partial index with its
// predicate as written, an expression index named rather than described, no
// row estimate, which SQLite does not keep, and a foreign key with
// no column list resolved to the key of a table nobody named. A table not
// named is not in the snapshot, and neither is one in another schema.
func TestCatalog_SQLiteReadsOnlyTheNamedTables(t *testing.T) {
	ctx := context.Background()
	db := catalogDB(t,
		`CREATE TABLE makers (code TEXT NOT NULL PRIMARY KEY)`,
		`CREATE TABLE widgets (shop TEXT NOT NULL, sku TEXT NOT NULL, name TEXT NOT NULL DEFAULT 'unnamed', price INTEGER, PRIMARY KEY (shop, sku))`,
		`CREATE INDEX widgets_named ON widgets (name DESC, price) WHERE name <> 'unnamed'`,
		`CREATE INDEX widgets_lower ON widgets (lower(name))`,
		`CREATE TABLE orders (id INTEGER PRIMARY KEY, shop TEXT, sku TEXT, maker TEXT REFERENCES makers ON DELETE SET NULL,
			FOREIGN KEY (shop, sku) REFERENCES widgets ON DELETE CASCADE)`,
	)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	snap, err := catalog.Read(ctx, tx, sqlite.Dialect{}, []string{"widgets", "main.orders", "aux.widgets", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Tables) != 2 || snap.DefaultSchema != "main" {
		t.Fatalf("read %d tables, want widgets and main.orders: %+v", len(snap.Tables), snap.Tables)
	}
	w := snap.Tables["widgets"]
	unnamed := "'unnamed'"
	wantCols := []catalog.Column{
		{Name: "shop", Type: "text"}, {Name: "sku", Type: "text"},
		{Name: "name", Type: "text", Default: &unnamed}, {Name: "price", Type: "integer", Nullable: true},
	}
	if w.Schema != "main" || !reflect.DeepEqual(w.Columns, wantCols) || !slices.Equal(w.PrimaryKey, []string{"shop", "sku"}) {
		t.Fatalf("widgets: %+v", w)
	}
	wantIx := []schema.Index{{
		Name: "widgets_named", Columns: []string{"name", "price"},
		Orders: []schema.KeyOrder{{Direction: schema.Descending}, {Direction: schema.Ascending}},
		Where:  "name <> 'unnamed'",
	}}
	if !reflect.DeepEqual(w.Indexes, wantIx) {
		t.Fatalf("widgets indexes (the expression index named elsewhere):\n got %+v\nwant %+v", w.Indexes, wantIx)
	}
	if want := []schema.EngineIndexRef{{Name: "widgets_lower"}}; !reflect.DeepEqual(w.EngineIndexes, want) || w.EstimatedRows != -1 {
		t.Errorf("widgets: engine indexes %+v, estimate %d", w.EngineIndexes, w.EstimatedRows)
	}
	wantFK := []schema.ForeignKey{
		{Columns: []string{"shop", "sku"}, RefTable: "main.widgets", RefColumns: []string{"shop", "sku"}, OnDelete: schema.Cascade, OnUpdate: schema.NoAction},
		{Columns: []string{"maker"}, RefTable: "main.makers", RefColumns: []string{"code"}, OnDelete: schema.SetNull, OnUpdate: schema.NoAction},
	}
	if got := snap.Tables["main.orders"].ForeignKeys; !reflect.DeepEqual(got, wantFK) {
		t.Fatalf("orders foreign keys:\n got %+v\nwant %+v", got, wantFK)
	}
	all, err := catalog.Tables(ctx, tx, sqlite.Dialect{})
	if err != nil || !slices.Equal(all, []string{"main.makers", "main.orders", "main.widgets"}) {
		t.Fatalf("Tables: %v, %v", all, err)
	}
}

// TestCatalog_SQLitePredicatesAreTheTextAsWritten pins the comparer on
// SQLite: the stored predicate is the text the index was created with, so a
// spelling the normal form joins is the same and any other is different.
func TestCatalog_SQLitePredicatesAreTheTextAsWritten(t *testing.T) {
	ctx := context.Background()
	db := catalogDB(t, `CREATE TABLE p (a TEXT)`, `CREATE INDEX p_a ON p (a) WHERE a IS NOT NULL`)
	snap, err := catalog.Read(ctx, db, sqlite.Dialect{}, []string{"p"})
	if err != nil {
		t.Fatal(err)
	}
	live := snap.Tables["p"].Indexes[0].Where
	cmp := catalog.PredicatesOn(ctx, db, sqlite.Dialect{})
	tbl := schema.Table{Name: "p"}
	if got, _ := cmp(tbl, `("a" is not null)`, live); got != catalog.PredicateSame {
		t.Errorf("the same text respelled: %v (%q)", got, live)
	}
	if got, _ := cmp(tbl, `NOT (a IS NULL)`, live); got != catalog.PredicateDifferent {
		t.Errorf("an equivalent but different definition: %v", got)
	}
}
