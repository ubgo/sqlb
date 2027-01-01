package enginetest

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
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
// its orders and predicate, an INCLUDE column apart from the key columns, an
// expression index named rather than described, and the cross-schema foreign
// key. A table not named is never in the snapshot. Its dependents and its
// settings have cases of their own.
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
		text := func(name string, dflt *string) catalog.Column {
			return catalog.Column{Name: name, Type: "text", ColumnType: "text", Default: dflt, Collation: "pg_catalog.default", CollationVisible: true, TypeCollation: "pg_catalog.default"}
		}
		want := catalog.Table{
			Schema: "cat_shop", Name: "cat_widgets", EstimatedRows: -1,
			Columns: []catalog.Column{
				text("shop", nil), text("sku", nil), text("name", &unnamed), {Name: "price", Type: "bigint", ColumnType: "bigint", Nullable: true},
			},
			PrimaryKey:     []string{"shop", "sku"},
			PrimaryKeyName: "cat_widgets_pkey",
			Indexes: []schema.Index{
				{
					Name: "cat_widgets_named", Columns: []string{"name", "price"},
					Orders: []schema.KeyOrder{{Direction: schema.Descending, Nulls: schema.NullsLast}, {Direction: schema.Ascending, Nulls: schema.NullsLast}},
					Where:  "(name <> 'unnamed'::text)",
					Method: "btree", OpClasses: []schema.OpClass{{Name: "text_ops", Default: true}, {Name: "int8_ops", Default: true}},
				},
				{Name: "cat_widgets_sku", Columns: []string{"sku"}, Unique: true, Orders: []schema.KeyOrder{{Direction: schema.Ascending, Nulls: schema.NullsLast}},
					Method: "btree", Include: []string{"price"}, OpClasses: []schema.OpClass{{Name: "text_ops", Default: true}}},
			},
			EngineIndexes: []schema.EngineIndexRef{{Name: "cat_widgets_lower"}},
		}
		got := snap.Tables["cat_shop.cat_widgets"]
		got.Dependents, got.Settings = nil, nil
		if !reflect.DeepEqual(got, want) {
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

// TestCatalog_PostgresReadsWhatSchemaDescribes creates dcTable, the table
// using every Postgres clause schema describes, and requires the catalogue to
// read each column's identity, nullability, generated expression and storage,
// and collation as the description says them, and the same checks and engine
// indexes by name. Two of the agreements are engine facts: an identity column
// declared nullable reads NOT NULL, as Postgres makes it and as schema now
// describes it; and a collation is compared through catalog.SameCollation,
// since the catalogue qualifies what a declaration names. On Postgres 18 the
// table also has a virtual generated column and a NOT ENFORCED check, which
// Postgres counts as not validated.
func TestCatalog_PostgresReadsWhatSchemaDescribes(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		pg18 := scalar(t, tx, `SHOW server_version_num`) >= "180000"
		s, err := pg.CreateCollationFrom(dcColl, pg.Collation{Name: "C"}).Build()
		runTx(t, tx, s, err)
		s, err = dcTable(pg18).Build()
		runTx(t, tx, s, err)
		d, err := dcTable(pg18).Describe()
		if err != nil {
			t.Fatal(err)
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"dc_items"})
		if err != nil {
			t.Fatal(err)
		}
		live := snap.Tables["dc_items"]
		if len(live.Columns) != len(d.Columns) {
			t.Fatalf("%d columns read, %d described: %+v", len(live.Columns), len(d.Columns), live.Columns)
		}
		for i, c := range d.Columns {
			lc := live.Columns[i]
			if lc.Name != c.Name || lc.Identity != c.Identity || lc.Nullable != c.Nullable ||
				(lc.Generated.Expr == "") != (c.Generated.Expr == "") || lc.Generated.Stored != c.Generated.Stored ||
				!catalog.SameCollation(c.Collation, lc) {
				t.Errorf("column %d:\n read      %+v\n described %+v", i, lc, c)
			}
		}
		byName := map[string]catalog.Column{}
		for _, c := range live.Columns {
			byName[c.Name] = c
		}
		pins := map[string]func(catalog.Column) bool{
			"id":           func(c catalog.Column) bool { return c.Identity == schema.IdentityAlways && !c.Nullable },
			"seq":          func(c catalog.Column) bool { return c.Identity == schema.IdentityByDefault && !c.Nullable },
			"double_price": func(c catalog.Column) bool { return c.Generated == schema.Generated{Expr: "(price * 2)", Stored: true} },
			"name":         func(c catalog.Column) bool { return c.Collation == "pg_catalog.C" && c.CollationVisible },
			"code":         func(c catalog.Column) bool { return c.Collation == "public.dc_c" },
			"price":        func(c catalog.Column) bool { return c.Collation == "" && c.Identity == schema.IdentityNone },
		}
		if pg18 {
			pins["triple_price"] = func(c catalog.Column) bool { return c.Generated == schema.Generated{Expr: "(price * 3)"} }
		}
		for name, ok := range pins {
			if !ok(byName[name]) {
				t.Errorf("%s read as %+v", name, byName[name])
			}
		}
		var described, read []string
		for _, c := range d.Checks {
			described = append(described, c.Name)
		}
		for _, c := range live.Checks {
			read = append(read, c.Name)
			if !strings.HasPrefix(c.Expr, "(") {
				t.Errorf("check %s: %q is not the catalogue's reprint", c.Name, c.Expr)
			}
		}
		slices.Sort(described)
		if !slices.Equal(read, described) {
			t.Errorf("checks read %v, described %v", read, described)
		}
		// On 18 dc_items_name_ok is NOT ENFORCED, which Postgres stores as not
		// validated and refuses to validate, so it waits for nothing.
		if len(live.NotValid) != 0 {
			t.Errorf("NotValid %v, want none", live.NotValid)
		}
		if !reflect.DeepEqual(live.EngineIndexes, d.EngineIndexes) {
			t.Errorf("engine indexes read %v, described %v", live.EngineIndexes, d.EngineIndexes)
		}
	})
}

// TestCatalog_PostgresComparesCollationsInOneForm pins engine fact 4: a
// declaration names a collation found through search_path bare, Postgres
// reports it as schema.name, and catalog.SameCollation brings both to the
// qualified form through the collation's visibility. The same name in two
// schemas is the case that needs the visibility: only the one search_path
// finds is what the bare name means.
func TestCatalog_PostgresComparesCollationsInOneForm(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		def := scalar(t, tx, `SELECT current_schema()`)
		exec(t, tx,
			`CREATE SCHEMA cat_hidden`,
			`CREATE COLLATION cat_ci FROM "C"`,
			`CREATE COLLATION cat_hidden.cat_ci FROM "C"`,
		)
		labels := sqlb.Table{Name: "cat_labels"}
		bare, qualified := sqlb.Col[string](labels, "bare"), sqlb.Col[string](labels, "qualified")
		create := pg.CreateTable(labels).Column(ddl.Column(bare), ddl.Column(qualified)).
			Clause(pg.ColumnCollate(bare, "cat_ci"), pg.ColumnCollation(qualified, pg.Collation{Schema: "cat_hidden", Name: "cat_ci"}))
		s, err := create.Build()
		runTx(t, tx, s, err)
		d, err := create.Describe()
		if err != nil {
			t.Fatal(err)
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_labels"})
		if err != nil {
			t.Fatal(err)
		}
		cols := snap.Tables["cat_labels"].Columns
		if cols[0].Collation != def+".cat_ci" || !cols[0].CollationVisible || cols[1].Collation != "cat_hidden.cat_ci" || cols[1].CollationVisible {
			t.Fatalf("the catalogue's form: %+v", cols)
		}
		if d.Columns[0].Collation != "cat_ci" || d.Columns[1].Collation != "cat_hidden.cat_ci" {
			t.Fatalf("the description's form: %+v", d.Columns)
		}
		for i, c := range d.Columns {
			if !catalog.SameCollation(c.Collation, cols[i]) {
				t.Errorf("%s: declared %q is not the same as live %q", c.Name, c.Collation, cols[i].Collation)
			}
		}
		if catalog.SameCollation("cat_ci", cols[1]) {
			t.Error("the bare name matched the collation search_path does not find")
		}
		if catalog.SameCollation("cat_hidden.cat_ci", cols[0]) {
			t.Error("a qualified name matched another schema's collation of the same name")
		}
		// A column that states no collation has the database's default,
		// pg_catalog.default, which is not stated; one of another type
		// has none; both stated ones are.
		exec(t, tx, `ALTER TABLE cat_labels ADD COLUMN plain text, ADD COLUMN n bigint`)
		snap, err = catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_labels"})
		if err != nil {
			t.Fatal(err)
		}
		live := snap.Tables["cat_labels"]
		stated := map[string]bool{}
		for _, c := range live.Columns {
			stated[c.Name] = catalog.HasStatedCollation(c, live)
		}
		if want := map[string]bool{"bare": true, "qualified": true, "plain": false, "n": false}; !reflect.DeepEqual(stated, want) {
			t.Errorf("stated collations %v, want %v", stated, want)
		}
	})
}

// TestCatalog_PostgresReadsDomainAndKeyCollations reads the two collations
// that are not the column's own statement. A column of a domain declared
// COLLATE "C" has "C" without stating it, which is its TypeCollation, so it
// is not reported as stating one, and a column of the domain that states
// another is. An index key that states its own collation, written by
// pg.IndexKey(...).Collate and Collation, is read into the index's
// Collations, qualified, with its visibility, and one that states its own
// column's collation reads as stating none; KeyCollationDifference judges
// both against the description. Postgres keeps a key's own collation when the
// column's changes, and a key that states none follows the column.
func TestCatalog_PostgresReadsDomainAndKeyCollations(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx,
			`CREATE DOMAIN cat_kc_c AS text COLLATE "C"`,
			`CREATE SCHEMA cat_kc_hidden`,
			`CREATE COLLATION cat_kc_hidden.kc FROM "C"`,
			`CREATE TABLE cat_kc (a cat_kc_c, b text, c cat_kc_c COLLATE "POSIX", g cat_kc_c[], n bigint)`,
		)
		tbl := sqlb.Table{Name: "cat_kc"}
		a, b, c := sqlb.Col[string](tbl, "a"), sqlb.Col[string](tbl, "b"), sqlb.Col[string](tbl, "c")
		ix := pg.CreateIndex(pg.Index{Name: "cat_kc_keys"}, tbl).Unique().
			On(pg.IndexKey(b).Collate("C"), pg.IndexKey(a), pg.IndexKey(c).Collate("POSIX"), pg.IndexKey(b).Collation(pg.Collation{Schema: "cat_kc_hidden", Name: "kc"}).Desc())
		s, err := ix.Build()
		runTx(t, tx, s, err)
		declared, err := ix.Describe()
		if err != nil {
			t.Fatal(err)
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_kc"})
		if err != nil {
			t.Fatal(err)
		}
		lt := snap.Tables["cat_kc"]
		type facts struct {
			coll, typeColl string
			stated         bool
		}
		got := map[string]facts{}
		for _, col := range lt.Columns {
			got[col.Name] = facts{col.Collation, col.TypeCollation, catalog.HasStatedCollation(col, lt)}
		}
		want := map[string]facts{
			"a": {"pg_catalog.C", "pg_catalog.C", false},
			"b": {"pg_catalog.default", "pg_catalog.default", false},
			"c": {"pg_catalog.POSIX", "pg_catalog.C", true},
			"g": {"pg_catalog.C", "pg_catalog.C", false},
			"n": {"", "", false},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("column collations %+v, want %+v", got, want)
		}
		if !catalog.CollationIs("", lt.Columns[0], lt) {
			t.Error("a column of a domain with a COLLATE, stating none, is reported as differing from a declaration stating none")
		}
		if len(lt.Indexes) != 1 {
			t.Fatalf("indexes: %+v", lt.Indexes)
		}
		live := lt.Indexes[0]
		if want := []string{"pg_catalog.C", "", "", "cat_kc_hidden.kc"}; !slices.Equal(live.Collations, want) {
			t.Fatalf("key collations %q, want %q", live.Collations, want)
		}
		if !lt.VisibleCollations["pg_catalog.C"] || lt.VisibleCollations["cat_kc_hidden.kc"] {
			t.Fatalf("visible collations %v", lt.VisibleCollations)
		}
		if d, l := catalog.KeyCollationDifference(live.Columns, declared.Collations, live.Collations, lt); d != nil {
			t.Fatalf("the index as built differs from its description: declared %q, live %q", d, l)
		}
		// Declared without its own collations, or with the hidden one bare,
		// it differs on exactly those keys.
		if d, l := catalog.KeyCollationDifference(live.Columns, nil, live.Collations, lt); !slices.Equal(d, []string{"b", "b"}) || !slices.Equal(l, []string{"b COLLATE pg_catalog.C", "b COLLATE cat_kc_hidden.kc"}) {
			t.Fatalf("an index declared with no key collations: declared %q, live %q", d, l)
		}
		if d, _ := catalog.KeyCollationDifference(live.Columns, []string{"C", "", "POSIX", "kc"}, live.Collations, lt); !slices.Equal(d, []string{"b COLLATE kc"}) {
			t.Fatalf("a collation the search path does not find, named bare: %q", d)
		}
		// The key that states its own keeps it when the column changes; the
		// one that states none follows the column.
		exec(t, tx, `ALTER TABLE cat_kc ALTER COLUMN b TYPE text COLLATE "POSIX", ALTER COLUMN a TYPE text COLLATE "POSIX"`)
		snap, err = catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_kc"})
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Tables["cat_kc"].Indexes[0].Collations; !slices.Equal(got, []string{"pg_catalog.C", "", "", "cat_kc_hidden.kc"}) {
			t.Fatalf("after the columns changed, key collations %q", got)
		}
	})
}

// TestCatalog_PostgresReadsCommentsAndEstimatedRows reads the comments on a
// table and a column, and reltuples: -1 for a table never analysed, the
// count after ANALYZE.
func TestCatalog_PostgresReadsCommentsAndEstimatedRows(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx, `CREATE TABLE cat_notes (id bigint, body text)`,
			`COMMENT ON TABLE cat_notes IS 'what people wrote'`,
			`COMMENT ON COLUMN cat_notes.body IS 'as typed'`)
		read := func() catalog.Table {
			snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_notes"})
			if err != nil {
				t.Fatal(err)
			}
			return snap.Tables["cat_notes"]
		}
		n := read()
		if n.Comment != "what people wrote" || n.Columns[0].Comment != "" || n.Columns[1].Comment != "as typed" || n.EstimatedRows != -1 {
			t.Fatalf("comments and estimate before ANALYZE: %+v", n)
		}
		exec(t, tx, `INSERT INTO cat_notes SELECT g, 'x' FROM generate_series(1, 3) g`, `ANALYZE cat_notes`)
		if got := read().EstimatedRows; got != 3 {
			t.Errorf("EstimatedRows after ANALYZE: %d", got)
		}
	})
}

// TestCatalog_PostgresReadsIndexValidity reads both kinds of invalid index:
// one CREATE INDEX CONCURRENTLY left behind when its build failed, which
// writes no longer maintain (indisready false), and one on a partitioned
// table created ON ONLY it, which writes maintain but queries cannot use yet
// (indisready true). A failed expression index is named in EngineIndexes and
// still listed as invalid. The concurrent builds need a pool, not a
// transaction, so the test owns a schema and drops it.
func TestCatalog_PostgresReadsIndexValidity(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	run := func(q string) error { _, err := db.ExecContext(ctx, q); return err }
	_ = run(`DROP SCHEMA IF EXISTS cat_valid CASCADE`)
	t.Cleanup(func() { _ = run(`DROP SCHEMA IF EXISTS cat_valid CASCADE`) })
	for _, q := range []string{
		`CREATE SCHEMA cat_valid`,
		`CREATE TABLE cat_valid.dups (k int, note text)`,
		`INSERT INTO cat_valid.dups VALUES (1, 'a'), (1, 'a')`,
		`CREATE INDEX cat_valid_dups_note ON cat_valid.dups (note)`,
		`CREATE TABLE cat_valid.parts (k int) PARTITION BY RANGE (k)`,
		`CREATE TABLE cat_valid.parts_1 PARTITION OF cat_valid.parts FOR VALUES FROM (0) TO (10)`,
		`CREATE INDEX cat_valid_parts_k ON ONLY cat_valid.parts (k)`,
	} {
		if err := run(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`CREATE UNIQUE INDEX CONCURRENTLY cat_valid_dups_k ON cat_valid.dups (k)`,
		`CREATE UNIQUE INDEX CONCURRENTLY cat_valid_dups_lower ON cat_valid.dups (lower(note))`,
	} {
		if err := run(q); err == nil || !strings.Contains(err.Error(), "23505") {
			t.Fatalf("%s should fail on the duplicate: %v", q, err)
		}
	}
	snap, err := catalog.Read(ctx, db, postgres.Dialect{}, []string{"cat_valid.dups", "cat_valid.parts"})
	if err != nil {
		t.Fatal(err)
	}
	dups, parts := snap.Tables["cat_valid.dups"], snap.Tables["cat_valid.parts"]
	wantDups := []catalog.InvalidIndex{{Name: "cat_valid_dups_k"}, {Name: "cat_valid_dups_lower"}}
	if !reflect.DeepEqual(dups.InvalidIndexes, wantDups) {
		t.Errorf("dups invalid indexes %+v, want %+v", dups.InvalidIndexes, wantDups)
	}
	if want := []schema.EngineIndexRef{{Name: "cat_valid_dups_lower"}}; !reflect.DeepEqual(dups.EngineIndexes, want) {
		t.Errorf("dups engine indexes %+v", dups.EngineIndexes)
	}
	var names []string
	for _, ix := range dups.Indexes {
		names = append(names, ix.Name)
	}
	if !slices.Equal(names, []string{"cat_valid_dups_k", "cat_valid_dups_note"}) {
		t.Errorf("an invalid index is still listed where its shape puts it: %v", names)
	}
	if want := []catalog.InvalidIndex{{Name: "cat_valid_parts_k", Ready: true}}; !reflect.DeepEqual(parts.InvalidIndexes, want) {
		t.Errorf("parts invalid indexes %+v, want %+v", parts.InvalidIndexes, want)
	}
}

// TestCatalog_PostgresReadsChecksAndNotValidConstraints reads checks by
// contype 'c' with their validation, and a foreign key added NOT VALID. On
// Postgres 18 it first proves the table's NOT NULL columns are contype 'n'
// rows, which a check read that did not say contype 'c' would read too, so
// the case cannot pass vacuously.
func TestCatalog_PostgresReadsChecksAndNotValidConstraints(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx,
			`CREATE TABLE cat_makers (id bigint PRIMARY KEY)`,
			`CREATE TABLE cat_parts (id bigint NOT NULL, maker bigint NOT NULL, weight int NOT NULL,
				CONSTRAINT cat_parts_weight_positive CHECK (weight > 0))`,
			`ALTER TABLE cat_parts ADD CONSTRAINT cat_parts_weight_small CHECK (weight < 1000) NOT VALID`,
			`ALTER TABLE cat_parts ADD CONSTRAINT cat_parts_maker_fk FOREIGN KEY (maker) REFERENCES cat_makers NOT VALID`,
		)
		if v := scalar(t, tx, `SHOW server_version_num`); v >= "180000" {
			if n := scalar(t, tx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'cat_parts'::regclass AND contype = 'n'`); n != "3" {
				t.Fatalf("Postgres 18 should keep three contype 'n' rows, found %s", n)
			}
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_parts"})
		if err != nil {
			t.Fatal(err)
		}
		p := snap.Tables["cat_parts"]
		wantChecks := []schema.Check{{Name: "cat_parts_weight_positive", Expr: "(weight > 0)"}, {Name: "cat_parts_weight_small", Expr: "(weight < 1000)"}}
		if !reflect.DeepEqual(p.Checks, wantChecks) {
			t.Errorf("checks %+v, want %+v", p.Checks, wantChecks)
		}
		if want := []string{"cat_parts_maker_fk", "cat_parts_weight_small"}; !slices.Equal(p.NotValid, want) {
			t.Errorf("NotValid %v, want %v", p.NotValid, want)
		}
		if len(p.ForeignKeys) != 1 || p.ForeignKeys[0].Name != "cat_parts_maker_fk" {
			t.Errorf("a NOT VALID foreign key is still a foreign key: %+v", p.ForeignKeys)
		}
	})
}

// TestCatalog_PostgresNotEnforcedIsNotWaitingForValidation reads a check and
// a foreign key declared NOT ENFORCED (Postgres 18) beside ones added NOT
// VALID: all four are read, and only the NOT VALID ones are in NotValid. It
// first proves, with SQL of its own, that the server stores the NOT ENFORCED
// ones as not validated and refuses to validate one, so the case cannot pass
// because a server stopped doing either.
func TestCatalog_PostgresNotEnforcedIsNotWaitingForValidation(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		if v := scalar(t, tx, `SHOW server_version_num`); v < "180000" {
			t.Skipf("SKIPPED, NOT PASSED: NOT ENFORCED needs Postgres 18, the server is %s", v)
		}
		exec(t, tx,
			`CREATE TABLE cat_ne_makers (id bigint PRIMARY KEY)`,
			`CREATE TABLE cat_ne_parts (id bigint PRIMARY KEY, maker bigint, weight int,
				CONSTRAINT cat_ne_parts_weight_positive CHECK (weight > 0) NOT ENFORCED,
				CONSTRAINT cat_ne_parts_maker_fk FOREIGN KEY (maker) REFERENCES cat_ne_makers NOT ENFORCED)`,
			`ALTER TABLE cat_ne_parts ADD CONSTRAINT cat_ne_parts_weight_small CHECK (weight < 1000) NOT VALID`,
			`ALTER TABLE cat_ne_parts ADD CONSTRAINT cat_ne_parts_maker_valid_fk FOREIGN KEY (maker) REFERENCES cat_ne_makers NOT VALID`,
		)
		if n := scalar(t, tx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'cat_ne_parts'::regclass AND NOT convalidated AND NOT conenforced`); n != "2" {
			t.Fatalf("Postgres 18 should store the two NOT ENFORCED constraints as not validated, found %s", n)
		}
		exec(t, tx, `SAVEPOINT ne`)
		if _, err := tx.Exec(`ALTER TABLE cat_ne_parts VALIDATE CONSTRAINT cat_ne_parts_weight_positive`); err == nil || !strings.Contains(err.Error(), "NOT ENFORCED") {
			t.Fatalf("validating a NOT ENFORCED check: %v, want the server's refusal", err)
		}
		exec(t, tx, `ROLLBACK TO SAVEPOINT ne`)
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_ne_parts"})
		if err != nil {
			t.Fatal(err)
		}
		p := snap.Tables["cat_ne_parts"]
		if len(p.Checks) != 2 || len(p.ForeignKeys) != 2 {
			t.Errorf("read %d checks and %d foreign keys, want 2 and 2", len(p.Checks), len(p.ForeignKeys))
		}
		if want := []string{"cat_ne_parts_maker_valid_fk", "cat_ne_parts_weight_small"}; !slices.Equal(p.NotValid, want) {
			t.Errorf("NotValid %v, want %v", p.NotValid, want)
		}
	})
}

// TestCatalog_PostgresReadsDependents reads what uses a table: an index on a
// column, a partial index through its predicate, an expression index on the
// table and its column, a check, the primary key's index, a view in another
// schema, and a foreign key from a table nobody named, which is the one a
// migration cannot otherwise see. One object using two columns is two rows,
// and a check, which pg_depend records twice per column, is one. A generated
// column is not a dependent, and on Postgres 18 neither is a NOT NULL
// constraint, contype 'n', which the case first proves is there.
func TestCatalog_PostgresReadsDependents(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		def := scalar(t, tx, `SELECT current_schema()`)
		exec(t, tx,
			`CREATE SCHEMA cat_reports`,
			`CREATE TABLE cat_gadgets (id bigint PRIMARY KEY, price int NOT NULL, note text,
				doubled int GENERATED ALWAYS AS (price * 2) STORED,
				CONSTRAINT cat_gadgets_price_positive CHECK (price > 0))`,
			`CREATE INDEX cat_gadgets_by_price ON cat_gadgets (price) WHERE note IS NOT NULL`,
			`CREATE INDEX cat_gadgets_lower ON cat_gadgets (lower(note))`,
			`CREATE TABLE cat_gadget_orders (id bigint PRIMARY KEY, gadget bigint REFERENCES cat_gadgets (id))`,
			`CREATE VIEW cat_reports.cheap AS SELECT id FROM cat_gadgets WHERE price < 10`,
		)
		if v := scalar(t, tx, `SHOW server_version_num`); v >= "180000" {
			if n := scalar(t, tx, `SELECT count(*) FROM pg_depend d JOIN pg_constraint c ON c.oid = d.objid
				WHERE d.refobjid = 'cat_gadgets'::regclass AND c.contype = 'n'`); n == "0" {
				t.Fatal("Postgres 18 should record the NOT NULL constraints as dependents of their columns")
			}
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_gadgets"})
		if err != nil {
			t.Fatal(err)
		}
		own := def + ".cat_gadgets"
		want := []catalog.Dependent{
			{Column: "", Kind: catalog.DependentIndex, Table: own, Name: "cat_gadgets_lower"},
			{Column: "id", Kind: catalog.DependentForeignKey, Table: def + ".cat_gadget_orders", Name: "cat_gadget_orders_gadget_fkey"},
			{Column: "id", Kind: catalog.DependentIndex, Table: own, Name: "cat_gadgets_pkey"},
			{Column: "id", Kind: catalog.DependentView, Table: "cat_reports.cheap", Name: "cheap"},
			{Column: "price", Kind: catalog.DependentCheck, Table: own, Name: "cat_gadgets_price_positive"},
			{Column: "price", Kind: catalog.DependentIndex, Table: own, Name: "cat_gadgets_by_price"},
			{Column: "price", Kind: catalog.DependentView, Table: "cat_reports.cheap", Name: "cheap"},
			{Column: "note", Kind: catalog.DependentIndex, Table: own, Name: "cat_gadgets_by_price"},
			{Column: "note", Kind: catalog.DependentIndex, Table: own, Name: "cat_gadgets_lower"},
		}
		if got := snap.Tables["cat_gadgets"].Dependents; !reflect.DeepEqual(got, want) {
			t.Errorf("dependents:\n got %+v\nwant %+v", got, want)
		}
	})
}

// TestCatalog_PostgresReadsExtensions reads every installed extension with
// its schema and version, whatever tables were named: plpgsql, which every
// database has, and one created in a schema of its own for the test.
func TestCatalog_PostgresReadsExtensions(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx, `CREATE SCHEMA cat_ext`, `CREATE EXTENSION citext SCHEMA cat_ext`)
		version := scalar(t, tx, `SELECT extversion FROM pg_extension WHERE extname = 'citext'`)
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Extensions["citext"]; got != (catalog.Extension{Schema: "cat_ext", Version: version}) {
			t.Errorf("citext: %+v, want cat_ext %s", got, version)
		}
		if got := snap.Extensions["plpgsql"]; got.Schema != "pg_catalog" || got.Version == "" {
			t.Errorf("plpgsql: %+v", got)
		}
	})
}

// typeSpellings is every spelling of a built-in type catalog's closed type
// table holds, each with a modifier where the type takes one, as a column of
// the table TestCatalog_PostgresReadsTypesWithTheirModifiers creates.
// catalog's TestPgTypeNames_AreEachExecuted fails on a spelling of the table
// missing here, so the table cannot grow a spelling the server never read.
var typeSpellings = []string{
	"smallint", "int2", "smallserial", "serial2",
	"integer", "int", "int4", "serial", "serial4",
	"bigint", "int8", "bigserial", "serial8",
	"real", "float4", "double precision", "float8", "float", "float(10)", "float(30)",
	"numeric", "numeric(10,2)", "numeric(5)", "decimal", "decimal(12, 3)",
	"boolean", "bool", "text",
	"character varying", "character varying(20)", "varchar", "varchar(40)",
	"character", "character(3)", "char", "char(2)",
	"bytea", "uuid", "json", "jsonb", "date",
	"timestamp", "timestamp(3)", "timestamp without time zone", "timestamptz", "timestamptz(3)", "timestamp with time zone",
	"time", "time(2)", "time without time zone", "timetz", "time with time zone",
	"interval", "interval(3)", "bit", "bit(8)", "bit varying", "bit varying(4)", "varbit", "varbit(6)",
	"inet", "cidr", "macaddr", "macaddr8", "money", "xml", "tsvector", "tsquery",
	"int[]", "varchar(20)[]", "interval day to second", `"char"`,
}

// TestCatalog_PostgresReadsTypesWithTheirModifiers creates a column of every
// spelling in typeSpellings and pins that catalog.Read reads its type as
// format_type prints it, with the length, precision and array marker
// data_type leaves out, and that catalog.CompareType calls the spelling the
// column was created with the same type, and an integer declared over a
// bigint a different one. It then makes each widening catalog.Widening knows
// on a table holding a row and pins the cost it claims by the table's file
// node: a rewrite moves it, a change in place does not.
func TestCatalog_PostgresReadsTypesWithTheirModifiers(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		cols := make([]string, len(typeSpellings))
		for i, s := range typeSpellings {
			cols[i] = fmt.Sprintf("c%d %s", i, s)
		}
		exec(t, tx, `CREATE TABLE cat_types (`+strings.Join(cols, ", ")+`)`)
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_types"})
		if err != nil {
			t.Fatal(err)
		}
		live := snap.Tables["cat_types"].Columns
		if len(live) != len(typeSpellings) {
			t.Fatalf("%d columns read, %d created", len(live), len(typeSpellings))
		}
		for i, s := range typeSpellings {
			want := scalar(t, tx, fmt.Sprintf(`SELECT format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 'cat_types'::regclass AND attname = 'c%d'`, i))
			if live[i].ColumnType != want {
				t.Errorf("%s: ColumnType %q, format_type %q", s, live[i].ColumnType, want)
			}
			if v := catalog.CompareType(render.DialectPostgres, schema.Column{Raw: s}, live[i]); v != catalog.TypeSame {
				t.Errorf("%s read back as %q: CompareType = %v, want TypeSame", s, live[i].ColumnType, v)
			}
		}
		bigint := live[slices.Index(typeSpellings, "bigint")]
		if v := catalog.CompareType(render.DialectPostgres, schema.Column{Raw: "integer"}, bigint); v != catalog.TypeDiffers {
			t.Errorf("integer declared over a live bigint: CompareType = %v, want TypeDiffers", v)
		}
	})
	for _, w := range []struct{ from, to string }{
		{"smallint", "integer"}, {"smallint", "bigint"}, {"integer", "bigint"},
		{"varchar(20)", "varchar(40)"}, {"varchar(20)", "varchar"}, {"varchar(20)", "text"}, {"varchar", "text"},
		{"numeric(10,2)", "numeric(12,2)"}, {"numeric(10,2)", "numeric"},
	} {
		inTx(t, func(tx *sql.Tx) {
			exec(t, tx, `CREATE TABLE cat_widen (v `+w.from+`)`, `INSERT INTO cat_widen VALUES ('7')`)
			snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_widen"})
			if err != nil {
				t.Fatal(err)
			}
			verdict := catalog.Widening(render.DialectPostgres, schema.Column{Raw: w.to}, snap.Tables["cat_widen"].Columns[0])
			before := scalar(t, tx, `SELECT pg_relation_filenode('cat_widen')`)
			exec(t, tx, `ALTER TABLE cat_widen ALTER COLUMN v SET DATA TYPE `+w.to)
			rewrote := scalar(t, tx, `SELECT pg_relation_filenode('cat_widen')`) != before
			if want := map[bool]catalog.TypeWidening{true: catalog.WidensWithRewrite, false: catalog.WidensInPlace}[rewrote]; verdict != want {
				t.Errorf("%s to %s: Widening = %v, the server rewrote: %v", w.from, w.to, verdict, rewrote)
			}
			if got := scalar(t, tx, `SELECT v::text FROM cat_widen`); !strings.HasPrefix(got, "7") {
				t.Errorf("%s to %s: the row holds %q", w.from, w.to, got)
			}
		})
	}
}

// TestCatalog_PostgresReadsNullsNotDistinct reads whether a unique index
// counts NULL as a value (Postgres 15's NULLS NOT DISTINCT), for a unique
// index and a UNIQUE constraint declared with it, and false for a unique
// index and a constraint declared without it and for a plain index.
func TestCatalog_PostgresReadsNullsNotDistinct(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	run := func(q string) error { _, err := db.ExecContext(ctx, q); return err }
	_ = run(`DROP SCHEMA IF EXISTS cat_nnd CASCADE`)
	t.Cleanup(func() { _ = run(`DROP SCHEMA IF EXISTS cat_nnd CASCADE`) })
	for _, q := range []string{
		`CREATE SCHEMA cat_nnd`,
		`CREATE TABLE cat_nnd.tags (a int, b int, c int, d int)`,
		`CREATE UNIQUE INDEX cat_nnd_a ON cat_nnd.tags (a) NULLS NOT DISTINCT`,
		`CREATE UNIQUE INDEX cat_nnd_b ON cat_nnd.tags (b)`,
		`CREATE INDEX cat_nnd_c ON cat_nnd.tags (c)`,
		`ALTER TABLE cat_nnd.tags ADD CONSTRAINT cat_nnd_cd UNIQUE NULLS NOT DISTINCT (c, d)`,
		`ALTER TABLE cat_nnd.tags ADD CONSTRAINT cat_nnd_d UNIQUE (d)`,
	} {
		if err := run(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := catalog.Read(ctx, db, postgres.Dialect{}, []string{"cat_nnd.tags"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, ix := range snap.Tables["cat_nnd.tags"].Indexes {
		got[ix.Name] = ix.NullsNotDistinct
	}
	want := map[string]bool{"cat_nnd_a": true, "cat_nnd_b": false, "cat_nnd_c": false, "cat_nnd_cd": true, "cat_nnd_d": false}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NULLS NOT DISTINCT read %v, want %v", got, want)
	}
}
