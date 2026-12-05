package catalog_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"go/build"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/clickhouse"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// allowed is what catalog may import from this module. It reads a database
// into the shapes schema already has, asks render for the dialect's name and
// placeholders, and takes exec.DBTX, the interface sqlb.DBTX aliases, for the
// comparer that runs statements. Never the root facade, which would make the
// facade's import of any layer a cycle, and never an engine construct package.
var allowed = map[string]bool{
	"github.com/ubgo/sqlb/render": true,
	"github.com/ubgo/sqlb/schema": true,
	"github.com/ubgo/sqlb/exec":   true,
}

// TestCatalog_ImportsOnlyTheLayersBelow is this layer's import rule, stated as
// a test the way every other layer states it.
func TestCatalog_ImportsOnlyTheLayersBelow(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range pkg.Imports {
		if strings.Contains(imp, ".") && !allowed[imp] {
			t.Errorf("catalog imports %q; it may import only the standard library, render, schema and exec", imp)
		}
	}
}

var errBoom = errors.New("boom")

// failedAsMeant reports whether err is the injected failure: errBoom when one
// was injected, or any error that is not a query the fake did not expect.
func failedAsMeant(err error, injected bool) bool {
	if err == nil || errors.Is(err, errUnexpected) {
		return false
	}
	return !injected || errors.Is(err, errBoom)
}

func injected(qs []fakeQuery) bool {
	for _, q := range qs {
		if q.err != nil || q.rowErr != nil || q.closeErr != nil {
			return true
		}
	}
	return false
}

func str(s string) *string { return &s }

var columnCols = []string{"table_schema", "table_name", "column_name", "data_type", "nullable", "column_default", "extra", "column_type"}

// The match strings of each engine's questions.
const (
	pgDefault   = "SELECT current_schema()"
	pgColumns   = "column_name, lower(data_type)"
	pgIndexes   = "FROM pg_index"
	pgFKs       = "FROM pg_constraint"
	myDefault   = "SELECT DATABASE()"
	myColumns   = "column_name, lower(data_type)"
	myIndexes   = "information_schema.statistics"
	myFKs       = "key_column_usage"
	ltTable     = "'sqlite_%' AND name = ?"
	ltPKIndex   = "origin = 'pk'"
	ltColumns   = "ORDER BY cid"
	ltPK        = "WHERE pk > 0"
	ltIndexList = "origin <> 'pk'"
	ltIndexInfo = "pragma_index_xinfo"
	ltIndexSQL  = "sqlite_master"
	ltFKs       = "pragma_foreign_key_list"
)

// TestRead_Postgres runs the Postgres reader on canned rows: a name given bare
// is the default schema's and reads back qualified, a name in another schema
// is read there, a name the database lacks is absent rather than empty, two
// names for one table are both answered from one read, and every question
// filters on exactly the named tables in Postgres's numbered placeholders.
func TestRead_Postgres(t *testing.T) {
	sep := "\x1f"
	f := &faultDB{queries: []fakeQuery{
		{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
		{match: pgColumns, cols: columnCols, rows: [][]driver.Value{
			{"public", "orders", "id", "bigint", false, nil, "", ""},
			{"public", "orders", "status", "text", false, "'new'::text", "", ""},
			{"auth", "users", "id", "text", true, nil, "", ""},
		}},
		{match: pgIndexes, cols: []string{"s", "t", "p", "u", "c", "n", "o", "w"}, rows: [][]driver.Value{
			{"public", "orders", true, true, "id", "orders_pkey", "0", nil},
			{"public", "orders", false, false, "status" + sep + "id", "orders_recent", "0" + sep + "3", "(status <> 'done'::text)"},
			{"auth", "users", false, true, nil, "users_bare", nil, nil},
		}},
		{match: pgFKs, cols: []string{"s", "t", "n", "rs", "rt", "d", "u", "c", "rc"}, rows: [][]driver.Value{
			{"public", "orders", "orders_user_fk", "auth", "users", "c", "a", "user_id", "id"},
		}},
	}}
	snap, err := catalog.Read(context.Background(), f.open(), postgres.Dialect{}, []string{"orders", "auth.users", "public.orders", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if snap.DefaultSchema != "public" || len(snap.Tables) != 3 {
		t.Fatalf("snapshot: %+v", snap)
	}
	if _, ok := snap.Tables["missing"]; ok {
		t.Error("a table the database lacks is in the snapshot")
	}
	o := snap.Tables["orders"]
	want := catalog.Table{
		Schema: "public", Name: "orders",
		Columns: []catalog.Column{
			{Name: "id", Type: "bigint"},
			{Name: "status", Type: "text", Default: str("'new'::text")},
		},
		PrimaryKey: []string{"id"},
		Indexes: []schema.Index{{
			Name: "orders_recent", Columns: []string{"status", "id"},
			Orders: []schema.KeyOrder{{Direction: schema.Ascending, Nulls: schema.NullsLast}, {Direction: schema.Descending, Nulls: schema.NullsFirst}},
			Where:  "(status <> 'done'::text)",
		}},
		ForeignKeys: []schema.ForeignKey{{
			Name: "orders_user_fk", Columns: []string{"user_id"}, RefTable: "auth.users", RefColumns: []string{"id"},
			OnDelete: schema.Cascade, OnUpdate: schema.NoAction,
		}},
	}
	if !reflect.DeepEqual(o, want) {
		t.Fatalf("orders:\n got %+v\nwant %+v", o, want)
	}
	if !reflect.DeepEqual(snap.Tables["public.orders"], o) {
		t.Error("two names for one table read differently")
	}
	u := snap.Tables["auth.users"]
	if u.Schema != "auth" || !u.Columns[0].Nullable || len(u.Indexes) != 1 || u.Indexes[0].Columns != nil || !u.Indexes[0].Unique {
		t.Fatalf("auth.users (a NULL column list reads as no columns): %+v", u)
	}
	wantArgs := []any{"public", "orders", "auth", "users", "public", "missing"}
	filters := []string{
		"AND (table_schema::text, table_name::text) IN (($1, $2), ($3, $4), ($5, $6))\n",
		"AND (n.nspname::text, c.relname::text) IN (($1, $2), ($3, $4), ($5, $6))\n",
	}
	for _, s := range f.seen[1:] {
		if !slices.ContainsFunc(filters, func(w string) bool { return strings.Contains(s.sql, w) }) || !slices.Equal(s.args, wantArgs) {
			t.Errorf("a question not filtered on the named tables: %s %v", s.sql, s.args)
		}
	}
}

// TestRead_MySQL runs the MySQL reader on canned rows: a literal default is
// quoted and an expression kept, an expression index is skipped, a key's
// direction is read, a foreign key's columns are gathered in order, and the
// filter uses MySQL's ? placeholders.
func TestRead_MySQL(t *testing.T) {
	f := &faultDB{queries: []fakeQuery{
		{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{"app"}}},
		{match: myColumns, cols: columnCols, rows: [][]driver.Value{
			{"app", "orders", "s", "varchar", true, "it's", "", "varchar(255)"},
			{"app", "orders", "at", "datetime", true, "utc_timestamp()", "DEFAULT_GENERATED", "datetime(6)"},
		}},
		{match: myIndexes, cols: []string{"s", "t", "i", "u", "c", "o"}, rows: [][]driver.Value{
			{"app", "orders", "PRIMARY", true, "id", "A"},
			{"app", "orders", "orders_code", true, "code", "A"},
			{"app", "orders", "orders_expr", false, nil, "A"},
			{"app", "orders", "orders_ab", false, "a", "A"},
			{"app", "orders", "orders_ab", false, "b", "D"},
		}},
		{match: myFKs, cols: []string{"s", "t", "n", "c", "rs", "rt", "rc", "d", "u"}, rows: [][]driver.Value{
			{"app", "orders", "fk", "a", "app", "p", "x", "CASCADE", "NO ACTION"},
			{"app", "orders", "fk", "b", "app", "p", "y", "CASCADE", "NO ACTION"},
		}},
	}}
	snap, err := catalog.Read(context.Background(), f.open(), mysql.Dialect{}, []string{"orders"})
	if err != nil {
		t.Fatal(err)
	}
	o := snap.Tables["orders"]
	if *o.Columns[0].Default != "'it''s'" || *o.Columns[1].Default != "utc_timestamp()" || o.Columns[0].ColumnType != "varchar(255)" {
		t.Fatalf("mysql columns: %+v", o.Columns)
	}
	if o.PrimaryKey[0] != "id" || len(o.Indexes) != 2 || strings.Join(o.Indexes[1].Columns, ",") != "a,b" {
		t.Fatalf("mysql indexes (the expression index must be skipped): %+v", o.Indexes)
	}
	if got := o.Indexes[1].Orders; len(got) != 2 || got[0].Direction != schema.Ascending || got[1].Direction != schema.Descending {
		t.Fatalf("mysql key directions: %+v", got)
	}
	if fk := o.ForeignKeys[0]; strings.Join(fk.Columns, ",") != "a,b" || strings.Join(fk.RefColumns, ",") != "x,y" || fk.RefTable != "app.p" || fk.OnDelete != schema.Cascade {
		t.Fatalf("mysql foreign key: %+v", fk)
	}
	filters := []string{"AND (table_schema, table_name) IN ((?, ?))\n", "AND (k.table_schema, k.table_name) IN ((?, ?))\n"}
	for _, s := range f.seen[1:] {
		if !slices.ContainsFunc(filters, func(w string) bool { return strings.Contains(s.sql, w) }) || !slices.Equal(s.args, []any{"app", "orders"}) {
			t.Errorf("a question not filtered on the named table: %s %v", s.sql, s.args)
		}
	}
}

// sqliteTable is the canned answers for one SQLite table, by name.
func sqliteTable(name string, strict, wr, pkIndexes int64, cols [][]driver.Value) []fakeQuery {
	a := []any{name}
	return []fakeQuery{
		{match: ltTable, args: a, cols: []string{"strict", "wr"}, rows: [][]driver.Value{{strict, wr}}},
		{match: ltPKIndex, args: a, cols: []string{"n"}, rows: [][]driver.Value{{pkIndexes}}},
		{match: ltColumns, args: a, cols: []string{"name", "type", "notnull", "pk", "dflt"}, rows: cols},
	}
}

// TestRead_SQLite runs the SQLite reader on canned rows: the primary key in
// key order and SQLite's own nullability rule for it, a partial index's
// predicate read from its CREATE INDEX, an expression index skipped, a foreign
// key with no column list resolved to the referenced key, both for a table
// that was read and one that was not, and names outside main never asked.
func TestRead_SQLite(t *testing.T) {
	var qs []fakeQuery
	// A rowid table whose TEXT key has its own index: the key may hold NULL.
	qs = append(qs, sqliteTable("widgets", 0, 0, 1, [][]driver.Value{
		{"sku", "text", int64(0), int64(2), nil},
		{"shop", "text", int64(0), int64(1), nil},
		{"name", "text", int64(1), int64(0), "'unnamed'"},
	})...)
	// A STRICT table: its key is NOT NULL whatever it says.
	qs = append(qs, sqliteTable("orders", 1, 0, 1, [][]driver.Value{
		{"id", "text", int64(0), int64(1), nil},
		{"widget_shop", "text", int64(0), int64(0), nil},
		{"widget_sku", "text", int64(0), int64(0), nil},
		{"maker", "text", int64(0), int64(0), nil},
	})...)
	qs = append(qs,
		fakeQuery{match: ltTable, args: []any{"gone"}, cols: []string{"strict", "wr"}},
		fakeQuery{match: ltIndexList, args: []any{"widgets"}, cols: []string{"name", "unique", "partial"}, rows: [][]driver.Value{
			{"widgets_named", int64(0), int64(1)},
			{"widgets_lower", int64(0), int64(0)},
		}},
		fakeQuery{match: ltIndexList, args: []any{"orders"}, cols: []string{"name", "unique", "partial"}},
		fakeQuery{match: ltIndexInfo, args: []any{"widgets_named"}, cols: []string{"name", "desc"}, rows: [][]driver.Value{{"name", int64(1)}}},
		fakeQuery{match: ltIndexInfo, args: []any{"widgets_lower"}, cols: []string{"name", "desc"}, rows: [][]driver.Value{{nil, int64(0)}}},
		fakeQuery{match: ltIndexSQL, args: []any{"widgets_named"}, cols: []string{"sql"}, rows: [][]driver.Value{{`CREATE INDEX widgets_named ON widgets (name DESC) WHERE name <> 'unnamed'`}}},
		fakeQuery{match: ltFKs, args: []any{"widgets"}, cols: []string{"id", "table", "from", "to", "on_delete", "on_update"}},
		fakeQuery{match: ltFKs, args: []any{"orders"}, cols: []string{"id", "table", "from", "to", "on_delete", "on_update"}, rows: [][]driver.Value{
			{int64(1), "makers", "maker", nil, "NO ACTION", "NO ACTION"},
			{int64(0), "widgets", "widget_shop", nil, "CASCADE", "NO ACTION"},
			{int64(0), "widgets", "widget_sku", nil, "CASCADE", "NO ACTION"},
		}},
		fakeQuery{match: ltPK, args: []any{"makers"}, cols: []string{"name"}, rows: [][]driver.Value{{"code"}}},
	)
	f := &faultDB{queries: qs}
	snap, err := catalog.Read(context.Background(), f.open(), sqlite.Dialect{}, []string{"widgets", "main.orders", "gone", "aux.widgets"})
	if err != nil {
		t.Fatal(err)
	}
	if snap.DefaultSchema != "main" || len(snap.Tables) != 2 {
		t.Fatalf("snapshot: %v", snap.Tables)
	}
	w := snap.Tables["widgets"]
	if w.Schema != "main" || !slices.Equal(w.PrimaryKey, []string{"shop", "sku"}) {
		t.Fatalf("widgets key in key order: %+v", w)
	}
	if !w.Columns[0].Nullable || !w.Columns[1].Nullable || w.Columns[2].Nullable || *w.Columns[2].Default != "'unnamed'" {
		t.Fatalf("a rowid table's TEXT key holds NULL unless NOT NULL: %+v", w.Columns)
	}
	if len(w.Indexes) != 1 || w.Indexes[0].Where != "name <> 'unnamed'" || w.Indexes[0].Orders[0].Direction != schema.Descending {
		t.Fatalf("widgets indexes (the expression index skipped): %+v", w.Indexes)
	}
	o := snap.Tables["main.orders"]
	if o.Columns[0].Nullable {
		t.Error("a STRICT table's key read as nullable")
	}
	wantFKs := []schema.ForeignKey{
		{Columns: []string{"widget_shop", "widget_sku"}, RefTable: "main.widgets", RefColumns: []string{"shop", "sku"}, OnDelete: schema.Cascade, OnUpdate: schema.NoAction},
		{Columns: []string{"maker"}, RefTable: "main.makers", RefColumns: []string{"code"}, OnDelete: schema.NoAction, OnUpdate: schema.NoAction},
	}
	if !reflect.DeepEqual(o.ForeignKeys, wantFKs) {
		t.Fatalf("orders foreign keys:\n got %+v\nwant %+v", o.ForeignKeys, wantFKs)
	}
	for _, s := range f.seen {
		if slices.Contains(s.args, any("aux.widgets")) || slices.Contains(s.args, any("aux")) {
			t.Errorf("a table outside main was asked about: %s %v", s.sql, s.args)
		}
		if strings.Contains(s.sql, ltPK) && fmt.Sprint(s.args) != "[makers]" {
			t.Errorf("a key read from the catalogue for a table already read: %v", s.args)
		}
	}
}

// TestRead_NothingNamedReadsNothing pins Ent's rule from the other side: an
// empty list asks for the default schema and nothing else, on every engine.
func TestRead_NothingNamedReadsNothing(t *testing.T) {
	for _, c := range []struct {
		d     render.Dialect
		first fakeQuery
		asked int
	}{
		{postgres.Dialect{}, fakeQuery{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}}, 1},
		{mysql.Dialect{}, fakeQuery{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{nil}}}, 1},
		{sqlite.Dialect{}, fakeQuery{}, 0},
	} {
		f := &faultDB{queries: []fakeQuery{c.first}}
		snap, err := catalog.Read(context.Background(), f.open(), c.d, nil)
		if err != nil || len(snap.Tables) != 0 || snap.Tables == nil {
			t.Errorf("%s: %+v, %v", render.DialectName(c.d), snap, err)
		}
		if n := len(f.seen); n != c.asked {
			t.Errorf("%s: %d questions asked: %v", render.DialectName(c.d), n, f.statements())
		}
	}
}

// TestRead_FailsOnEveryDatabaseError drives each error return of the three
// readers: a question refused, a row that fails mid-read, a row that does not
// scan, Close failing, and the catalogue values the readers refuse.
func TestRead_FailsOnEveryDatabaseError(t *testing.T) {
	ctx := context.Background()
	pgDef := fakeQuery{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}}
	pgCol := fakeQuery{match: pgColumns, cols: columnCols, rows: [][]driver.Value{{"public", "t", "c", "text", true, nil, "", ""}, {"public", "t", "d", "text", true, nil, "", ""}}}
	pgIdx := fakeQuery{match: pgIndexes, cols: []string{"s", "t", "p", "u", "c", "n", "o", "w"}, rows: [][]driver.Value{{"public", "t", false, false, "c", "t_c", "0", nil}}}
	pgFK := fakeQuery{match: pgFKs, cols: []string{"s", "t", "n", "rs", "rt", "d", "u", "c", "rc"}}
	myDef := fakeQuery{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{"app"}}}
	myCol := fakeQuery{match: myColumns, cols: columnCols}
	myIdx := fakeQuery{match: myIndexes, cols: []string{"s", "t", "i", "u", "c", "o"}, rows: [][]driver.Value{{"app", "t", "t_c", true, "c", "A"}}}
	myFK := fakeQuery{match: myFKs, cols: []string{"s", "t", "n", "c", "rs", "rt", "rc", "d", "u"}, rows: [][]driver.Value{{"app", "t", "fk", "c", "app", "p", "x", "CASCADE", "NO ACTION"}}}
	ltT := fakeQuery{match: ltTable, cols: []string{"strict", "wr"}, rows: [][]driver.Value{{int64(0), int64(0)}}}
	ltPKI := fakeQuery{match: ltPKIndex, cols: []string{"n"}, rows: [][]driver.Value{{int64(0)}}}
	ltCol := fakeQuery{match: ltColumns, cols: []string{"name", "type", "notnull", "pk", "dflt"}, rows: [][]driver.Value{{"c", "text", int64(0), int64(0), nil}}}
	ltIdx := fakeQuery{match: ltIndexList, cols: []string{"name", "unique", "partial"}, rows: [][]driver.Value{{"i", int64(0), int64(1)}}}
	ltInfo := fakeQuery{match: ltIndexInfo, cols: []string{"name", "desc"}, rows: [][]driver.Value{{"c", int64(0)}}}
	ltSQL := fakeQuery{match: ltIndexSQL, cols: []string{"sql"}, rows: [][]driver.Value{{"CREATE INDEX i ON t (c) WHERE c > 0"}}}
	ltFK := fakeQuery{match: ltFKs, cols: []string{"id", "table", "from", "to", "on_delete", "on_update"}, rows: [][]driver.Value{{int64(0), "p", "c", nil, "NO ACTION", "NO ACTION"}}}
	ltRefPK := fakeQuery{match: ltPK, cols: []string{"name"}, rows: [][]driver.Value{{"id"}}}
	with := func(q fakeQuery, change func(*fakeQuery)) fakeQuery { change(&q); return q }
	refuse := func(q fakeQuery) fakeQuery { return with(q, func(q *fakeQuery) { q.err = errBoom }) }
	failRow := func(q fakeQuery) fakeQuery {
		return with(q, func(q *fakeQuery) { q.failAt, q.rowErr = 1, errBoom })
	}
	failClose := func(q fakeQuery) fakeQuery { return with(q, func(q *fakeQuery) { q.closeErr = errBoom }) }
	noScan := func(q fakeQuery) fakeQuery {
		return with(q, func(q *fakeQuery) { q.cols, q.rows = []string{"x"}, [][]driver.Value{{"x"}} })
	}
	cases := []struct {
		name string
		d    render.Dialect
		qs   []fakeQuery
	}{
		{"pg default schema refused", postgres.Dialect{}, []fakeQuery{refuse(pgDef)}},
		{"pg default schema has no row", postgres.Dialect{}, []fakeQuery{with(pgDef, func(q *fakeQuery) { q.rows = nil })}},
		{"pg columns refused", postgres.Dialect{}, []fakeQuery{pgDef, refuse(pgCol)}},
		{"pg column row fails", postgres.Dialect{}, []fakeQuery{pgDef, with(pgCol, func(q *fakeQuery) { q.failAt, q.rowErr = 2, errBoom })}},
		{"pg column does not scan", postgres.Dialect{}, []fakeQuery{pgDef, noScan(pgCol)}},
		{"pg columns close fails", postgres.Dialect{}, []fakeQuery{pgDef, failClose(pgCol)}},
		{"pg indexes refused", postgres.Dialect{}, []fakeQuery{pgDef, pgCol, refuse(pgIdx)}},
		{"pg index row fails", postgres.Dialect{}, []fakeQuery{pgDef, pgCol, failRow(pgIdx)}},
		{"pg index does not scan", postgres.Dialect{}, []fakeQuery{pgDef, pgCol, noScan(pgIdx)}},
		{"pg indoption not a number", postgres.Dialect{}, []fakeQuery{pgDef, pgCol, with(pgIdx, func(q *fakeQuery) {
			q.rows = [][]driver.Value{{"public", "t", false, false, "c", "t_c", "x", nil}}
		})}},
		{"pg foreign keys refused", postgres.Dialect{}, []fakeQuery{pgDef, pgCol, pgIdx, refuse(pgFK)}},
		{"pg foreign key does not scan", postgres.Dialect{}, []fakeQuery{pgDef, pgCol, pgIdx, noScan(pgFK)}},
		{"mysql database refused", mysql.Dialect{}, []fakeQuery{refuse(myDef)}},
		{"mysql columns refused", mysql.Dialect{}, []fakeQuery{myDef, refuse(myCol)}},
		{"mysql indexes refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, refuse(myIdx)}},
		{"mysql index does not scan", mysql.Dialect{}, []fakeQuery{myDef, myCol, noScan(myIdx)}},
		{"mysql foreign keys refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, refuse(myFK)}},
		{"mysql foreign key does not scan", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, noScan(myFK)}},
		{"mysql foreign keys close fails", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, failClose(myFK)}},
		{"sqlite table refused", sqlite.Dialect{}, []fakeQuery{refuse(ltT)}},
		{"sqlite table row fails", sqlite.Dialect{}, []fakeQuery{failRow(ltT)}},
		{"sqlite table does not scan", sqlite.Dialect{}, []fakeQuery{noScan(ltT)}},
		{"sqlite pk index refused", sqlite.Dialect{}, []fakeQuery{ltT, refuse(ltPKI)}},
		{"sqlite columns refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, refuse(ltCol)}},
		{"sqlite column row fails", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, failRow(ltCol)}},
		{"sqlite columns close fails", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, failClose(ltCol)}},
		{"sqlite column does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, noScan(ltCol)}},
		{"sqlite index list refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, refuse(ltIdx)}},
		{"sqlite index list does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, noScan(ltIdx)}},
		{"sqlite index info refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, refuse(ltInfo)}},
		{"sqlite index info does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, noScan(ltInfo)}},
		{"sqlite index sql refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, ltInfo, refuse(ltSQL)}},
		{"sqlite index sql has no WHERE", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, ltInfo, with(ltSQL, func(q *fakeQuery) {
			q.rows = [][]driver.Value{{"CREATE INDEX i ON t (c)"}}
		})}},
		{"sqlite foreign keys refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, ltInfo, ltSQL, refuse(ltFK)}},
		{"sqlite foreign key does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, ltInfo, ltSQL, noScan(ltFK)}},
		{"sqlite referenced key refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, ltInfo, ltSQL, ltFK, refuse(ltRefPK)}},
		{"sqlite referenced key does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, ltInfo, ltSQL, ltFK, with(ltRefPK, func(q *fakeQuery) {
			q.cols, q.rows = []string{"a", "b"}, [][]driver.Value{{"x", "y"}}
		})}},
	}
	for _, c := range cases {
		_, err := catalog.Read(ctx, (&faultDB{queries: c.qs}).open(), c.d, []string{"t"})
		if !failedAsMeant(err, injected(c.qs)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// The controls: every list above minus its failure reads cleanly, so each
	// case fails where it meant to and not on a question the fake lacked.
	for name, c := range map[string]struct {
		d  render.Dialect
		qs []fakeQuery
	}{
		"postgres": {postgres.Dialect{}, []fakeQuery{pgDef, pgCol, pgIdx, pgFK}},
		"mysql":    {mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myFK}},
		"sqlite":   {sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltCol, ltIdx, ltInfo, ltSQL, ltFK, ltRefPK}},
	} {
		if _, err := catalog.Read(ctx, (&faultDB{queries: c.qs}).open(), c.d, []string{"t"}); err != nil {
			t.Errorf("the %s control failed, so the cases above test nothing: %v", name, err)
		}
	}
	badAction := with(pgFK, func(q *fakeQuery) {
		q.rows = [][]driver.Value{{"public", "t", "fk", "public", "p", "z", "a", "c", "id"}}
	})
	if _, err := catalog.Read(ctx, (&faultDB{queries: []fakeQuery{pgDef, pgCol, pgIdx, badAction}}).open(), postgres.Dialect{}, []string{"t"}); !errors.Is(err, catalog.ErrUnknownAction) {
		t.Errorf("an unknown action letter: %v", err)
	}
	if _, err := catalog.Read(ctx, (&faultDB{connectErr: errBoom}).open(), postgres.Dialect{}, []string{"t"}); !errors.Is(err, errBoom) {
		t.Errorf("a refused connection: %v", err)
	}
}

// TestRead_RefusesAnEngineItCannotRead pins that an engine with no reader is
// an error naming it, from both entry points, and never an empty snapshot.
func TestRead_RefusesAnEngineItCannotRead(t *testing.T) {
	db := (&faultDB{}).open()
	if _, err := catalog.Read(context.Background(), db, clickhouse.Dialect{}, []string{"t"}); !errors.Is(err, render.ErrUnsupportedDialect) || !strings.Contains(err.Error(), "clickhouse") {
		t.Errorf("Read: %v", err)
	}
	if _, err := catalog.Tables(context.Background(), db, clickhouse.Dialect{}); !errors.Is(err, render.ErrUnsupportedDialect) {
		t.Errorf("Tables: %v", err)
	}
}

// TestTables_ListsEveryUserTable pins the whole-database listing contrib/vet
// reads with: every table qualified, on every engine, and its failures.
func TestTables_ListsEveryUserTable(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		d     render.Dialect
		match string
		rows  [][]driver.Value
		want  []string
	}{
		{postgres.Dialect{}, "SELECT DISTINCT table_schema::text", [][]driver.Value{{"auth", "users"}, {"public", "orders"}}, []string{"auth.users", "public.orders"}},
		{mysql.Dialect{}, "SELECT DISTINCT table_schema, table_name", [][]driver.Value{{"app", "orders"}}, []string{"app.orders"}},
		{sqlite.Dialect{}, "SELECT schema, name FROM pragma_table_list", [][]driver.Value{{"main", "orders"}, {"main", "widgets"}}, []string{"main.orders", "main.widgets"}},
	} {
		q := fakeQuery{match: c.match, cols: []string{"s", "t"}, rows: c.rows}
		got, err := catalog.Tables(ctx, (&faultDB{queries: []fakeQuery{q}}).open(), c.d)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, %v", render.DialectName(c.d), got, err)
		}
		q.err = errBoom
		if _, err := catalog.Tables(ctx, (&faultDB{queries: []fakeQuery{q}}).open(), c.d); !errors.Is(err, errBoom) {
			t.Errorf("%s refused: %v", render.DialectName(c.d), err)
		}
		q.err, q.cols = nil, []string{"s"}
		q.rows = [][]driver.Value{{"x"}}
		if _, err := catalog.Tables(ctx, (&faultDB{queries: []fakeQuery{q}}).open(), c.d); !failedAsMeant(err, false) {
			t.Errorf("%s does not scan: %v", render.DialectName(c.d), err)
		}
	}
}

// TestKey pins the name a table is given and kept under.
func TestKey(t *testing.T) {
	if catalog.Key("", "orders") != "orders" || catalog.Key("auth", "users") != "auth.users" {
		t.Error(catalog.Key("", "orders"), catalog.Key("auth", "users"))
	}
}
