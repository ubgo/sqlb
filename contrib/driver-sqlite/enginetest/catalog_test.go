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
		{Name: "shop", Type: "text", Collation: "BINARY"}, {Name: "sku", Type: "text", Collation: "BINARY"},
		{Name: "name", Type: "text", Default: &unnamed, Collation: "BINARY"}, {Name: "price", Type: "integer", Nullable: true, Collation: "BINARY"},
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

// TestCatalog_SQLiteReadsColumnCollations reads the collation every column
// has, which SQLite keeps only in the table's CREATE TABLE text, and asks the
// engine that each reading is the collation it applies: a column whose
// reading is NOCASE matches 'WIDGET' to 'widget', RTRIM matches 'widget ',
// and a BINARY one matches neither. It covers the ways the text comes to
// hold a COLLATE: the CREATE TABLE sqlb writes, one written by hand in lower
// case with two COLLATE (the last applies), a column added by ALTER TABLE
// ADD COLUMN and one renamed, both of which SQLite writes into the text, and
// a COLLATE inside a CHECK that is no column's. The table's Collation is
// BINARY, the one a column that states none has, which is what
// catalog.HasStatedCollation compares with.
func TestCatalog_SQLiteReadsColumnCollations(t *testing.T) {
	ctx := context.Background()
	db := catalogDB(t,
		`CREATE TABLE "notes" ("id" INTEGER NOT NULL, "title" TEXT COLLATE NOCASE NOT NULL, PRIMARY KEY ("id"))`,
		`CREATE TABLE tags (id INTEGER PRIMARY KEY, label text collate rtrim COLLATE nocase, slug TEXT CHECK (slug COLLATE NOCASE <> ''), code TEXT COLLATE BINARY)`,
		`ALTER TABLE tags ADD COLUMN kind TEXT COLLATE RTRIM`,
		`ALTER TABLE notes RENAME COLUMN title TO heading`,
		`INSERT INTO notes (id, heading) VALUES (1, 'widget')`,
		`INSERT INTO tags (id, label, slug, code, kind) VALUES (1, 'widget', 'widget', 'widget', 'widget ')`,
	)
	snap, err := catalog.Read(ctx, db, sqlite.Dialect{}, []string{"notes", "tags"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{
		"notes": {"id": "BINARY", "heading": "NOCASE"},
		"tags":  {"id": "BINARY", "label": "NOCASE", "slug": "BINARY", "code": "BINARY", "kind": "RTRIM"},
	}
	for table, cols := range want {
		lt := snap.Tables[table]
		if lt.Collation != catalog.SQLiteDefaultCollation {
			t.Errorf("%s: table collation %q, want BINARY", table, lt.Collation)
		}
		if len(lt.Columns) != len(cols) {
			t.Fatalf("%s: columns %+v", table, lt.Columns)
		}
		for _, c := range lt.Columns {
			if c.Collation != cols[c.Name] {
				t.Errorf("%s.%s: collation %q, want %q", table, c.Name, c.Collation, cols[c.Name])
			}
			if c.Name == "id" {
				continue
			}
			// The engine's own answer: which spellings of 'widget' the
			// column matches under the collation it applies.
			var upper, padded int
			q := `SELECT (SELECT count(*) FROM "` + table + `" WHERE "` + c.Name + `" = 'WIDGET'), (SELECT count(*) FROM "` + table + `" WHERE "` + c.Name + `" = 'widget  ')`
			if err := db.QueryRowContext(ctx, q).Scan(&upper, &padded); err != nil {
				t.Fatal(err)
			}
			applied := map[[2]int]string{{1, 0}: "NOCASE", {0, 1}: "RTRIM", {0, 0}: "BINARY"}[[2]int{upper, padded}]
			if applied != c.Collation {
				t.Errorf("%s.%s: read %s, but the engine applies %s", table, c.Name, c.Collation, applied)
			}
		}
	}
	if catalog.HasStatedCollation(snap.Tables["tags"].Columns[3], snap.Tables["tags"]) || !catalog.HasStatedCollation(snap.Tables["tags"].Columns[1], snap.Tables["tags"]) {
		t.Error("an explicit COLLATE BINARY is the default and NOCASE is not")
	}
}

// TestCatalog_SQLiteReadsGeneratedColumns: a generated column is read with its
// expression as SQLite keeps it and whether it is stored, one ALTER TABLE
// added and one whose source was renamed included, in the table's own order
// and with its NOT NULL and collation, and it has no default.
func TestCatalog_SQLiteReadsGeneratedColumns(t *testing.T) {
	db := catalogDB(t,
		`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT, up TEXT GENERATED ALWAYS AS (upper("name")) VIRTUAL, n INTEGER NOT NULL AS (length(name)) STORED, fold TEXT COLLATE NOCASE AS (name), note TEXT)`,
		`ALTER TABLE items ADD COLUMN low TEXT GENERATED ALWAYS AS (lower("name")) VIRTUAL`,
		`ALTER TABLE items RENAME COLUMN name TO title`,
	)
	snap, err := catalog.Read(context.Background(), db, sqlite.Dialect{}, []string{"items"})
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Column{
		{Name: "id", Nullable: true},
		{Name: "title", Nullable: true},
		{Name: "up", Nullable: true, Generated: schema.Generated{Expr: `upper("title")`}},
		{Name: "n", Generated: schema.Generated{Expr: `length(title)`, Stored: true}},
		{Name: "fold", Nullable: true, Collation: "NOCASE", Generated: schema.Generated{Expr: `title`}},
		{Name: "note", Nullable: true},
		{Name: "low", Nullable: true, Generated: schema.Generated{Expr: `lower("title")`}},
	}
	cols := snap.Tables["items"].Columns
	if len(cols) != len(want) {
		t.Fatalf("columns %+v", cols)
	}
	for i, w := range want {
		c := cols[i]
		if w.Collation == "" {
			w.Collation = catalog.SQLiteDefaultCollation
		}
		if c.Name != w.Name || c.Generated != w.Generated || c.Collation != w.Collation || c.Default != nil || w.Name != "id" && c.Nullable != w.Nullable {
			t.Errorf("column %d: %+v, want %+v", i, c, w)
		}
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
