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

var columnCols = []string{"table_schema", "table_name", "column_name", "data_type", "nullable", "column_default", "extra", "column_type",
	"comment", "identity", "generated", "generation_expression", "collation_schema", "collation_name", "collation_visible", "table_comment",
	"table_charset", "table_collation", "estimate", "type_schema", "type_collation"}

// colRow is one row of the columns question, with every field a test does
// not set at the value a plain column of a table with no estimate reads as.
type colRow struct {
	schema, table, name, typ string
	nullable                 bool
	dflt                     driver.Value
	extra, colType, comment  string
	identity, generated      string
	genExpr                  driver.Value
	collSchema, collName     string
	collVisible              bool
	tableComment             string
	charset, collation       string
	estimate                 int64
	estimateSet              bool
	typeSchema, typeColl     string
}

func (r colRow) values() []driver.Value {
	if !r.estimateSet {
		r.estimate = -1
	}
	return []driver.Value{r.schema, r.table, r.name, r.typ, r.nullable, r.dflt, r.extra, r.colType,
		r.comment, r.identity, r.generated, r.genExpr, r.collSchema, r.collName, r.collVisible, r.tableComment, r.charset, r.collation, r.estimate, r.typeSchema, r.typeColl}
}

func colRows(rs ...colRow) [][]driver.Value {
	out := make([][]driver.Value, len(rs))
	for i, r := range rs {
		out[i] = r.values()
	}
	return out
}

// The match strings of each engine's questions.
const (
	pgDefault    = "SELECT current_schema()"
	pgExtensions = "FROM pg_extension"
	pgColumns    = "lower(c.data_type)"
	pgIndexes    = "FROM pg_index"
	pgFKs        = "con.confdeltype"
	pgChecks     = "pg_get_expr(con.conbin"
	pgDependents = "FROM pg_depend"
	pgSettings   = "s.kind, s.object"
	myDefault    = "SELECT DATABASE()"
	myColumns    = "lower(c.data_type)"
	myIndexes    = "information_schema.statistics"
	myFKs        = "key_column_usage"
	myChecks     = "check_constraints"
	myViews      = "view_table_usage"
	myCreate     = "SHOW CREATE TABLE"
	myReferences = "key_column_usage r"
	ltTable      = "'sqlite_%' AND name = ?"
	ltPKIndex    = "origin = 'pk'"
	ltColumns    = "ORDER BY cid"
	ltPK         = "WHERE pk > 0"
	ltIndexList  = "origin <> 'pk'"
	ltIndexInfo  = "pragma_index_xinfo"
	ltIndexSQL   = "sqlite_master"
	ltFKs        = "pragma_foreign_key_list"
	ltTableSQL   = "type = 'table' AND name = ?"
)

// TestRead_Postgres runs the Postgres reader on canned rows: a name given bare
// is the default schema's and reads back qualified, a name in another schema
// is read there, a name the database lacks is absent rather than empty, two
// names for one table are both answered from one read, every table question
// filters on exactly the named tables in Postgres's numbered placeholders,
// and the extensions are read whatever was named. It pins each column fact
// (comment, identity, generated, the collation qualified with its
// visibility), the table's comment and estimate, an expression index named
// and an invalid one listed, checks, NOT VALID constraints in name order,
// and dependents.
func TestRead_Postgres(t *testing.T) {
	sep := "\x1f"
	f := &faultDB{queries: []fakeQuery{
		// The settings question reads the catalogues of the others too, so it
		// is matched before them.
		{match: pgSettings, cols: []string{"s", "t", "k", "o", "n", "v", "d"}, rows: [][]driver.Value{
			{"public", "orders", "column", "status", "storage", "EXTENDED", true},
			{"public", "orders", "index", "orders_lower", "key 1", "lower(status)", false},
		}},
		{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
		{match: pgExtensions, cols: []string{"n", "s", "v"}, rows: [][]driver.Value{{"citext", "ext", "1.6"}, {"plpgsql", "pg_catalog", "1.0"}}},
		{match: pgColumns, cols: columnCols, rows: colRows(
			colRow{schema: "public", table: "orders", name: "id", typ: "bigint", identity: "a", tableComment: "the orders", estimate: 42, estimateSet: true},
			colRow{schema: "public", table: "orders", name: "status", typ: "text", dflt: "'new'::text", comment: "where it is",
				collSchema: "pg_catalog", collName: "default", collVisible: true, tableComment: "the orders", estimate: 42, estimateSet: true, typeColl: "pg_catalog.default"},
			colRow{schema: "public", table: "orders", name: "total", typ: "bigint", generated: "s", genExpr: "(price * 2)", tableComment: "the orders", estimate: 42, estimateSet: true},
			colRow{schema: "public", table: "orders", name: "half", typ: "bigint", nullable: true, generated: "v", genExpr: "(price / 2)", tableComment: "the orders", estimate: 42, estimateSet: true},
			colRow{schema: "auth", table: "users", name: "id", typ: "text", nullable: true, identity: "d", collSchema: "auth", collName: "ci"},
		)},
		{match: pgIndexes, cols: []string{"s", "t", "p", "u", "c", "n", "o", "w", "x", "v", "r", "k", "nd", "uc", "am", "inc", "opc"}, rows: [][]driver.Value{
			{"public", "orders", true, true, "id", "orders_pkey", "0", nil, false, true, true, "", false, false, "btree", nil, "int8_ops\x1et"},
			// NULLS NOT DISTINCT is a unique index's, so a flag on one that
			// is not unique reads false.
			{"public", "orders", false, false, "status" + sep + "id", "orders_recent", "0" + sep + "3", "(status <> 'done'::text)", false, true, true, "pg_catalog.C\x1et" + sep, true, false, "btree", "total" + sep + "half", "text_pattern_ops\x1ef" + sep + "int8_ops\x1et"},
			{"public", "orders", false, false, nil, "orders_lower", "0", nil, true, false, false, nil, false, false, "btree", nil, "text_ops\x1et"},
			{"auth", "users", false, true, nil, "users_bare", nil, nil, false, false, true, nil, true, true, "btree", nil, nil},
		}},
		{match: pgFKs, cols: []string{"s", "t", "n", "rs", "rt", "d", "u", "c", "rc", "v"}, rows: [][]driver.Value{
			{"public", "orders", "orders_user_fk", "auth", "users", "c", "a", "user_id", "id", false},
		}},
		{match: pgChecks, cols: []string{"s", "t", "n", "e", "v"}, rows: [][]driver.Value{
			{"public", "orders", "orders_a_check", "(total > 0)", false},
			{"public", "orders", "orders_b_check", "(total < 10)", true},
		}},
		{match: pgDependents, cols: []string{"s", "t", "a", "c", "k", "ds", "dt", "n"}, rows: [][]driver.Value{
			{"public", "orders", int64(0), "", "index", "public", "orders", "orders_lower"},
			{"public", "orders", int64(1), "id", "view", "reports", "recent", "recent"},
			{"public", "orders", int64(1), "id", "foreign key", "public", "returns", "returns_order_fk"},
			{"public", "orders", int64(2), "status", "check", "public", "orders", "orders_a_check"},
		}},
	}}
	snap, err := catalog.Read(context.Background(), f.open(), postgres.Dialect{}, []string{"orders", "auth.users", "public.orders", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if snap.DefaultSchema != "public" || len(snap.Tables) != 3 {
		t.Fatalf("snapshot: %+v", snap)
	}
	wantExt := map[string]catalog.Extension{"citext": {Schema: "ext", Version: "1.6"}, "plpgsql": {Schema: "pg_catalog", Version: "1.0"}}
	if !reflect.DeepEqual(snap.Extensions, wantExt) {
		t.Errorf("extensions: %+v", snap.Extensions)
	}
	if _, ok := snap.Tables["missing"]; ok {
		t.Error("a table the database lacks is in the snapshot")
	}
	o := snap.Tables["orders"]
	want := catalog.Table{
		Schema: "public", Name: "orders", Comment: "the orders", EstimatedRows: 42,
		Columns: []catalog.Column{
			{Name: "id", Type: "bigint", Identity: schema.IdentityAlways},
			{Name: "status", Type: "text", Default: str("'new'::text"), Comment: "where it is", Collation: "pg_catalog.default", CollationVisible: true, TypeCollation: "pg_catalog.default"},
			{Name: "total", Type: "bigint", Generated: schema.Generated{Expr: "(price * 2)", Stored: true}},
			{Name: "half", Type: "bigint", Nullable: true, Generated: schema.Generated{Expr: "(price / 2)"}},
		},
		PrimaryKey:     []string{"id"},
		PrimaryKeyName: "orders_pkey",
		Indexes: []schema.Index{{
			Name: "orders_recent", Columns: []string{"status", "id"},
			Orders:     []schema.KeyOrder{{Direction: schema.Ascending, Nulls: schema.NullsLast}, {Direction: schema.Descending, Nulls: schema.NullsFirst}},
			Collations: []string{"pg_catalog.C", ""},
			Where:      "(status <> 'done'::text)",
			Method:     "btree", Include: []string{"total", "half"},
			OpClasses: []schema.OpClass{{Name: "text_pattern_ops"}, {Name: "int8_ops", Default: true}},
		}},
		VisibleCollations: map[string]bool{"pg_catalog.C": true},
		EngineIndexes:     []schema.EngineIndexRef{{Name: "orders_lower"}},
		InvalidIndexes:    []catalog.InvalidIndex{{Name: "orders_lower"}},
		ForeignKeys: []schema.ForeignKey{{
			Name: "orders_user_fk", Columns: []string{"user_id"}, RefTable: "auth.users", RefColumns: []string{"id"},
			OnDelete: schema.Cascade, OnUpdate: schema.NoAction,
		}},
		Checks:   []schema.Check{{Name: "orders_a_check", Expr: "(total > 0)"}, {Name: "orders_b_check", Expr: "(total < 10)"}},
		NotValid: []string{"orders_a_check", "orders_user_fk"},
		Dependents: []catalog.Dependent{
			{Kind: catalog.DependentIndex, Table: "public.orders", Name: "orders_lower"},
			{Column: "id", Kind: catalog.DependentView, Table: "reports.recent", Name: "recent"},
			{Column: "id", Kind: catalog.DependentForeignKey, Table: "public.returns", Name: "returns_order_fk"},
			{Column: "status", Kind: catalog.DependentCheck, Table: "public.orders", Name: "orders_a_check"},
		},
		Settings: []schema.Setting{
			{Of: schema.SettingOfColumn, Object: "status", Name: schema.SettingStorage, Value: "EXTENDED", Default: true},
			{Of: schema.SettingOfIndex, Object: "orders_lower", Name: schema.SettingKey + " 1", Value: "lower(status)"},
		},
	}
	if !reflect.DeepEqual(o, want) {
		t.Fatalf("orders:\n got %+v\nwant %+v", o, want)
	}
	if !reflect.DeepEqual(snap.Tables["public.orders"], o) {
		t.Error("two names for one table read differently")
	}
	u := snap.Tables["auth.users"]
	if u.Schema != "auth" || !u.Columns[0].Nullable || len(u.Indexes) != 1 || u.Indexes[0].Columns != nil || !u.Indexes[0].Unique || !u.Indexes[0].NullsNotDistinct {
		t.Fatalf("auth.users (a NULL column list reads as no columns): %+v", u)
	}
	if c := u.Columns[0]; c.Identity != schema.IdentityByDefault || c.Collation != "auth.ci" || c.CollationVisible || u.EstimatedRows != -1 {
		t.Fatalf("auth.users column facts: %+v", u)
	}
	if want := []catalog.UniqueConstraint{{Name: "users_bare", Index: "users_bare"}}; !reflect.DeepEqual(u.UniqueConstraints, want) {
		t.Errorf("the index of a UNIQUE constraint: %+v", u.UniqueConstraints)
	}
	if want := []catalog.InvalidIndex{{Name: "users_bare", Ready: true}}; !reflect.DeepEqual(u.InvalidIndexes, want) {
		t.Errorf("an invalid index writes still maintain: %+v", u.InvalidIndexes)
	}
	wantArgs := []any{"public", "orders", "auth", "users", "public", "missing"}
	filters := []string{
		"AND (c.table_schema::text, c.table_name::text) IN (($1, $2), ($3, $4), ($5, $6))\n",
		"AND (n.nspname::text, c.relname::text) IN (($1, $2), ($3, $4), ($5, $6))\n",
	}
	for _, s := range f.seen[2:] {
		if !slices.ContainsFunc(filters, func(w string) bool { return strings.Contains(s.sql, w) }) || !slices.Equal(s.args, wantArgs) {
			t.Errorf("a question not filtered on the named tables: %s %v", s.sql, s.args)
		}
	}
	if s := f.seen[3]; !strings.Contains(s.sql, pgIndexes) {
		t.Fatalf("the questions are not in the order this test reads them: %v", f.statements())
	}
	if deps := f.seen[len(f.seen)-2].sql; strings.Count(deps, filters[1]) != 3 {
		t.Errorf("every dependents branch must filter on the named tables: %s", deps)
	}
}

// TestRead_MySQL runs the MySQL reader on canned rows: a literal default is
// quoted and an expression kept, the column and table facts read, an
// expression index named, a key's direction read, a foreign key's columns
// gathered in order, checks read, and the filter in MySQL's ? placeholders.
func TestRead_MySQL(t *testing.T) {
	f := &faultDB{queries: []fakeQuery{
		{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{"app"}}},
		{match: myColumns, cols: columnCols, rows: colRows(
			colRow{schema: "app", table: "orders", name: "s", typ: "varchar", nullable: true, dflt: "it's", colType: "varchar(255)", comment: "a note",
				collName: "utf8mb4_bin", tableComment: "the orders", charset: "utf8mb4", collation: "utf8mb4_0900_ai_ci", estimateSet: true},
			colRow{schema: "app", table: "orders", name: "at", typ: "datetime", nullable: true, dflt: "utc_timestamp()", extra: "DEFAULT_GENERATED", colType: "datetime(6)",
				tableComment: "the orders", charset: "utf8mb4", collation: "utf8mb4_0900_ai_ci", estimateSet: true},
			colRow{schema: "app", table: "orders", name: "id", typ: "bigint", extra: "auto_increment", identity: "d", tableComment: "the orders", charset: "utf8mb4", collation: "utf8mb4_0900_ai_ci", estimateSet: true},
			colRow{schema: "app", table: "orders", name: "g", typ: "bigint", extra: "VIRTUAL GENERATED", generated: "v", genExpr: "(`id` * 2)", tableComment: "the orders", charset: "utf8mb4", collation: "utf8mb4_0900_ai_ci", estimateSet: true},
		)},
		{match: myIndexes, cols: []string{"s", "t", "i", "u", "c", "o"}, rows: [][]driver.Value{
			{"app", "orders", "PRIMARY", true, "id", "A"},
			{"app", "orders", "orders_code", true, "code", "A"},
			{"app", "orders", "orders_expr", false, nil, "A"},
			{"app", "orders", "orders_ab", false, "a", "A"},
			{"app", "orders", "orders_ab", false, "b", "D"},
		}},
		// The references query also reads key_column_usage, so it is matched
		// before the foreign keys.
		{match: myReferences, cols: []string{"s", "t", "c", "fs", "ft", "n"}, rows: [][]driver.Value{{"app", "orders", "id", "app", "lines", "lines_order_fk"}}},
		{match: myFKs, cols: []string{"s", "t", "n", "c", "rs", "rt", "rc", "d", "u"}, rows: [][]driver.Value{
			{"app", "orders", "fk", "a", "app", "p", "x", "CASCADE", "NO ACTION"},
			{"app", "orders", "fk", "b", "app", "p", "y", "CASCADE", "NO ACTION"},
		}},
		{match: myChecks, cols: []string{"s", "t", "n", "e"}, rows: [][]driver.Value{{"app", "orders", "orders_id_positive", "(`id` > 0)"}}},
		{match: myViews, cols: []string{"s", "t", "vs", "v"}, rows: [][]driver.Value{{"app", "orders", "app", "recent"}}},
		{match: myCreate, cols: []string{"Table", "Create Table"}, rows: [][]driver.Value{{"orders", "CREATE TABLE `orders` (\n  `id` bigint NOT NULL,\n  `s` varchar(255) DEFAULT 'it''s' /*!80023 INVISIBLE */,\n" +
			"  PRIMARY KEY (`id`),\n  KEY `orders_expr` ((lower(`s`))) COMMENT 'by name'\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='the orders'"}}},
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
		t.Fatalf("mysql indexes (the expression index named elsewhere): %+v", o.Indexes)
	}
	if want := []schema.EngineIndexRef{{Name: "orders_expr"}}; !reflect.DeepEqual(o.EngineIndexes, want) {
		t.Errorf("mysql engine indexes: %+v", o.EngineIndexes)
	}
	// What only SHOW CREATE TABLE says, by the names a definition has it under.
	if want := []schema.Setting{
		{Name: schema.SettingEngine, Value: "INNODB", Default: true},
		{Of: schema.SettingOfColumn, Object: "s", Name: schema.SettingInvisible, Value: "true"},
		{Of: schema.SettingOfIndex, Object: "orders_expr", Name: schema.SettingKey + " 1", Value: "lower(`s`)"},
		{Of: schema.SettingOfIndex, Object: "orders_expr", Name: schema.SettingComment, Value: "by name"},
	}; !reflect.DeepEqual(o.Settings, want) || o.SettingsUnread != "" {
		t.Errorf("mysql settings:\n%+v\nwant\n%+v (%s)", o.Settings, want, o.SettingsUnread)
	}
	if c := o.Columns[0]; c.Comment != "a note" || c.Collation != "utf8mb4_bin" || c.CollationVisible || o.Comment != "the orders" || o.EstimatedRows != 0 ||
		o.Charset != "utf8mb4" || o.Collation != "utf8mb4_0900_ai_ci" {
		t.Errorf("mysql column and table facts: %+v, %q, %d, %q, %q", c, o.Comment, o.EstimatedRows, o.Charset, o.Collation)
	}
	if c := o.Columns[2]; c.Identity != schema.IdentityByDefault {
		t.Errorf("mysql AUTO_INCREMENT: %+v", c)
	}
	if c := o.Columns[3]; c.Generated != (schema.Generated{Expr: "(`id` * 2)"}) {
		t.Errorf("mysql virtual generated: %+v", c)
	}
	if want := []schema.Check{{Name: "orders_id_positive", Expr: "(`id` > 0)"}}; !reflect.DeepEqual(o.Checks, want) {
		t.Errorf("mysql checks: %+v", o.Checks)
	}
	if snap.Extensions != nil {
		t.Errorf("MySQL has no extensions: %+v", snap.Extensions)
	}
	if got := o.Indexes[1].Orders; len(got) != 2 || got[0].Direction != schema.Ascending || got[1].Direction != schema.Descending {
		t.Fatalf("mysql key directions: %+v", got)
	}
	if fk := o.ForeignKeys[0]; strings.Join(fk.Columns, ",") != "a,b" || strings.Join(fk.RefColumns, ",") != "x,y" || fk.RefTable != "app.p" || fk.OnDelete != schema.Cascade {
		t.Fatalf("mysql foreign key: %+v", fk)
	}
	if want := []catalog.Dependent{
		{Kind: catalog.DependentIndex, Table: "app.orders", Name: "orders_expr"},
		{Kind: catalog.DependentView, Table: "app.recent", Name: "recent"},
		{Column: "a", Kind: catalog.DependentForeignKey, Table: "app.orders", Name: "fk"},
		{Column: "a", Kind: catalog.DependentIndex, Table: "app.orders", Name: "orders_ab"},
		{Column: "b", Kind: catalog.DependentForeignKey, Table: "app.orders", Name: "fk"},
		{Column: "b", Kind: catalog.DependentIndex, Table: "app.orders", Name: "orders_ab"},
		{Column: "code", Kind: catalog.DependentIndex, Table: "app.orders", Name: "orders_code"},
		{Column: "id", Kind: catalog.DependentCheck, Table: "app.orders", Name: "orders_id_positive"},
		{Column: "id", Kind: catalog.DependentForeignKey, Table: "app.lines", Name: "lines_order_fk"},
		{Column: "id", Kind: catalog.DependentIndex, Table: "app.orders", Name: "PRIMARY"},
	}; !reflect.DeepEqual(o.Dependents, want) {
		t.Errorf("mysql dependents:\n%+v\nwant\n%+v", o.Dependents, want)
	}
	filters := []string{"AND (c.table_schema, c.table_name) IN ((?, ?))\n", "AND (table_schema, table_name) IN ((?, ?))\n",
		"AND (k.table_schema, k.table_name) IN ((?, ?))\n", "AND (tc.table_schema, tc.table_name) IN ((?, ?))\n",
		"WHERE (table_schema, table_name) IN ((?, ?))\n", "AND (r.referenced_table_schema, r.referenced_table_name) IN ((?, ?))\n"}
	for _, s := range f.seen[1:] {
		if s.sql == "SHOW CREATE TABLE `app`.`orders`" {
			continue
		}
		if !slices.ContainsFunc(filters, func(w string) bool { return strings.Contains(s.sql, w) }) || !slices.Equal(s.args, []any{"app", "orders"}) {
			t.Errorf("a question not filtered on the named table: %s %v", s.sql, s.args)
		}
	}
}

// sqliteTable is the canned answers for one SQLite table, by name.
func sqliteTable(name string, strict, wr int64, pkIndex string, cols [][]driver.Value) []fakeQuery {
	a := []any{name}
	var pk [][]driver.Value
	if pkIndex != "" {
		pk = [][]driver.Value{{pkIndex}}
	}
	return []fakeQuery{
		{match: ltTable, args: a, cols: []string{"strict", "wr"}, rows: [][]driver.Value{{strict, wr}}},
		{match: ltPKIndex, args: a, cols: []string{"n"}, rows: pk},
		{match: ltColumns, args: a, cols: []string{"name", "type", "notnull", "pk", "dflt", "hidden"}, rows: withHidden(cols)},
	}
}

// withHidden is cols with pragma_table_xinfo's hidden, 0 for an ordinary
// column, for a row that does not say it.
func withHidden(cols [][]driver.Value) [][]driver.Value {
	out := make([][]driver.Value, len(cols))
	for i, c := range cols {
		if len(c) == 5 {
			c = append(slices.Clone(c), int64(0))
		}
		out[i] = c
	}
	return out
}

// TestRead_SQLite runs the SQLite reader on canned rows: the primary key in
// key order and SQLite's own nullability rule for it, a partial index's
// predicate read from its CREATE INDEX, an expression index named, a foreign
// key with no column list resolved to the referenced key, both for a table
// that was read and one that was not, and names outside main never asked.
func TestRead_SQLite(t *testing.T) {
	var qs []fakeQuery
	// A rowid table whose TEXT key has its own index: the key may hold NULL.
	qs = append(qs, sqliteTable("widgets", 0, 0, "sqlite_autoindex_widgets_1", [][]driver.Value{
		{"sku", "text", int64(0), int64(2), nil},
		{"shop", "text", int64(0), int64(1), nil},
		{"name", "text", int64(1), int64(0), "'unnamed'"},
	})...)
	// A STRICT table: its key is NOT NULL whatever it says.
	qs = append(qs, sqliteTable("orders", 1, 0, "sqlite_autoindex_orders_1", [][]driver.Value{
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
		fakeQuery{match: ltIndexInfo, args: []any{"widgets_named"}, cols: []string{"name", "desc", "coll"}, rows: [][]driver.Value{{"name", int64(1), "BINARY"}}},
		fakeQuery{match: ltIndexInfo, args: []any{"widgets_lower"}, cols: []string{"name", "desc", "coll"}, rows: [][]driver.Value{{nil, int64(0), "BINARY"}}},
		fakeQuery{match: ltIndexInfo, args: []any{"sqlite_autoindex_widgets_1"}, cols: []string{"name", "desc", "coll"}, rows: [][]driver.Value{{"shop", int64(0), "rtrim"}, {"sku", int64(0), "BINARY"}}},
		fakeQuery{match: ltIndexInfo, args: []any{"sqlite_autoindex_orders_1"}, cols: []string{"name", "desc", "coll"}, rows: [][]driver.Value{{"id", int64(0), "BINARY"}}},
		fakeQuery{match: ltIndexSQL, args: []any{"widgets_named"}, cols: []string{"sql"}, rows: [][]driver.Value{{`CREATE INDEX widgets_named ON widgets (name DESC) WHERE name <> 'unnamed'`}}},
		fakeQuery{match: ltIndexSQL, args: []any{"widgets_lower"}, cols: []string{"sql"}, rows: [][]driver.Value{{`CREATE INDEX widgets_lower ON widgets (lower(name) DESC)`}}},
		fakeQuery{match: ltFKs, args: []any{"widgets"}, cols: []string{"id", "table", "from", "to", "on_delete", "on_update"}},
		fakeQuery{match: ltFKs, args: []any{"orders"}, cols: []string{"id", "table", "from", "to", "on_delete", "on_update"}, rows: [][]driver.Value{
			{int64(1), "makers", "maker", nil, "NO ACTION", "NO ACTION"},
			{int64(0), "widgets", "widget_shop", nil, "CASCADE", "NO ACTION"},
			{int64(0), "widgets", "widget_sku", nil, "CASCADE", "NO ACTION"},
		}},
		fakeQuery{match: ltPK, args: []any{"makers"}, cols: []string{"name"}, rows: [][]driver.Value{{"code"}}},
		fakeQuery{match: ltTableSQL, args: []any{"widgets"}, cols: []string{"sql"}, rows: [][]driver.Value{{`CREATE TABLE widgets (sku TEXT, "Shop" TEXT collate nocase, name TEXT NOT NULL DEFAULT 'unnamed', CONSTRAINT "widgets_named" CHECK (name <> ''), PRIMARY KEY (shop COLLATE RTRIM, sku))`}}},
		fakeQuery{match: ltTableSQL, args: []any{"orders"}, cols: []string{"sql"}, rows: [][]driver.Value{{`CREATE TABLE orders (id TEXT PRIMARY KEY) STRICT`}}},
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
	// shop's column is NOCASE and its key part RTRIM, its own; sku's part
	// compares as its column does.
	if !slices.Equal(w.PrimaryKeyCollations, []string{"RTRIM", ""}) || snap.Tables["orders"].PrimaryKeyCollations != nil {
		t.Fatalf("primary key collations: widgets %q, orders %q", w.PrimaryKeyCollations, snap.Tables["orders"].PrimaryKeyCollations)
	}
	if !w.Columns[0].Nullable || !w.Columns[1].Nullable || w.Columns[2].Nullable || *w.Columns[2].Default != "'unnamed'" {
		t.Fatalf("a rowid table's TEXT key holds NULL unless NOT NULL: %+v", w.Columns)
	}
	if len(w.Indexes) != 1 || w.Indexes[0].Where != "name <> 'unnamed'" || w.Indexes[0].Orders[0].Direction != schema.Descending {
		t.Fatalf("widgets indexes (the expression index named elsewhere): %+v", w.Indexes)
	}
	if want := []schema.EngineIndexRef{{Name: "widgets_lower"}}; !reflect.DeepEqual(w.EngineIndexes, want) || w.EstimatedRows != -1 {
		t.Fatalf("widgets: engine indexes %+v, estimate %d", w.EngineIndexes, w.EstimatedRows)
	}
	if want := []schema.Setting{
		{Of: schema.SettingOfIndex, Object: "widgets_lower", Name: schema.SettingKey + " 1", Value: "lower(name)"},
		{Of: schema.SettingOfIndex, Object: "widgets_lower", Name: schema.SettingKeyOrder + " 1", Value: "DESC"},
	}; !reflect.DeepEqual(w.Settings, want) {
		t.Fatalf("widgets settings, read from its CREATE INDEX: %+v", w.Settings)
	}
	if want := []schema.Setting{{Name: schema.SettingStrict, Value: "true"}}; !reflect.DeepEqual(snap.Tables["main.orders"].Settings, want) {
		t.Fatalf("orders settings, read from its CREATE TABLE: %+v", snap.Tables["main.orders"].Settings)
	}
	if want := []schema.Check{{Name: "widgets_named", Expr: "name <> ''"}}; !reflect.DeepEqual(w.Checks, want) {
		t.Fatalf("widgets checks, read from its CREATE TABLE: %+v", w.Checks)
	}
	// Collations, from the same text: the column's own COLLATE, matched to
	// pragma_table_info's name without case, never a key's; BINARY for one
	// that states none, which is also the table's.
	if got := []string{w.Columns[0].Collation, w.Columns[1].Collation, w.Columns[2].Collation, w.Collation}; !slices.Equal(got, []string{"BINARY", "NOCASE", "BINARY", "BINARY"}) {
		t.Fatalf("widgets collations (sku, shop, name, table), read from its CREATE TABLE: %v", got)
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

// TestRead_NothingNamedReadsNothing pins the rule from the other side: an
// empty list asks no table question on any engine, only for the default
// schema and, on Postgres, the extensions, which belong to the database.
func TestRead_NothingNamedReadsNothing(t *testing.T) {
	for _, c := range []struct {
		d     render.Dialect
		qs    []fakeQuery
		asked int
	}{
		{postgres.Dialect{}, []fakeQuery{
			{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
			{match: pgExtensions, cols: []string{"n", "s", "v"}},
		}, 2},
		{mysql.Dialect{}, []fakeQuery{{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{nil}}}}, 1},
		{sqlite.Dialect{}, nil, 0},
	} {
		f := &faultDB{queries: c.qs}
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
	pgExt := fakeQuery{match: pgExtensions, cols: []string{"n", "s", "v"}, rows: [][]driver.Value{{"plpgsql", "pg_catalog", "1.0"}}}
	pgCol := fakeQuery{match: pgColumns, cols: columnCols, rows: colRows(
		colRow{schema: "public", table: "t", name: "c", typ: "text", nullable: true},
		colRow{schema: "public", table: "t", name: "d", typ: "text", nullable: true},
	)}
	pgIdx := fakeQuery{match: pgIndexes, cols: []string{"s", "t", "p", "u", "c", "n", "o", "w", "x", "v", "r", "k", "nd", "uc", "am", "inc", "opc"}, rows: [][]driver.Value{{"public", "t", false, false, "c", "t_c", "0", nil, false, true, true, nil, false, false, "btree", nil, "int8_ops\x1et"}}}
	pgFK := fakeQuery{match: pgFKs, cols: []string{"s", "t", "n", "rs", "rt", "d", "u", "c", "rc", "v"}}
	pgChk := fakeQuery{match: pgChecks, cols: []string{"s", "t", "n", "e", "v"}, rows: [][]driver.Value{{"public", "t", "t_check", "(c > 0)", true}}}
	pgDep := fakeQuery{match: pgDependents, cols: []string{"s", "t", "a", "c", "k", "ds", "dt", "n"}, rows: [][]driver.Value{{"public", "t", int64(1), "c", "index", "public", "t", "t_c"}}}
	pgSet := fakeQuery{match: pgSettings, cols: []string{"s", "t", "k", "o", "n", "v", "d"}, rows: [][]driver.Value{{"public", "t", "", "", "access method", "heap", true}}}
	myDef := fakeQuery{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{"app"}}}
	myCol := fakeQuery{match: myColumns, cols: columnCols, rows: colRows(colRow{schema: "app", table: "t", name: "c", typ: "text", nullable: true})}
	myChk := fakeQuery{match: myChecks, cols: []string{"s", "t", "n", "e"}, rows: [][]driver.Value{{"app", "t", "t_check", "(`c` > 0)"}}}
	myIdx := fakeQuery{match: myIndexes, cols: []string{"s", "t", "i", "u", "c", "o"}, rows: [][]driver.Value{{"app", "t", "t_c", true, "c", "A"}}}
	mySet := fakeQuery{match: myCreate, cols: []string{"Table", "Create Table"}, rows: [][]driver.Value{{"t", "CREATE TABLE `t` (\n  `c` text\n) ENGINE=InnoDB"}}}
	myView := fakeQuery{match: myViews, cols: []string{"s", "t", "vs", "v"}, rows: [][]driver.Value{{"app", "t", "app", "v"}}}
	myRef := fakeQuery{match: myReferences, cols: []string{"s", "t", "c", "fs", "ft", "n"}, rows: [][]driver.Value{{"app", "t", "c", "app", "u", "u_fk"}}}
	myFK := fakeQuery{match: myFKs, cols: []string{"s", "t", "n", "c", "rs", "rt", "rc", "d", "u"}, rows: [][]driver.Value{{"app", "t", "fk", "c", "app", "p", "x", "CASCADE", "NO ACTION"}}}
	ltT := fakeQuery{match: ltTable, cols: []string{"strict", "wr"}, rows: [][]driver.Value{{int64(0), int64(0)}}}
	ltPKI := fakeQuery{match: ltPKIndex, cols: []string{"n"}}
	ltTSQL := fakeQuery{match: ltTableSQL, cols: []string{"sql"}, rows: [][]driver.Value{{"CREATE TABLE t (c TEXT COLLATE NOCASE)"}}}
	ltCol := fakeQuery{match: ltColumns, cols: []string{"name", "type", "notnull", "pk", "dflt", "hidden"}, rows: [][]driver.Value{{"c", "text", int64(0), int64(0), nil, int64(0)}}}
	ltIdx := fakeQuery{match: ltIndexList, cols: []string{"name", "unique", "partial"}, rows: [][]driver.Value{{"i", int64(0), int64(1)}}}
	ltInfo := fakeQuery{match: ltIndexInfo, cols: []string{"name", "desc", "coll"}, rows: [][]driver.Value{{"c", int64(0), "NOCASE"}}}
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
		{"pg extensions refused", postgres.Dialect{}, []fakeQuery{pgDef, refuse(pgExt)}},
		{"pg extension does not scan", postgres.Dialect{}, []fakeQuery{pgDef, noScan(pgExt)}},
		{"pg columns refused", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, refuse(pgCol)}},
		{"pg column row fails", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, with(pgCol, func(q *fakeQuery) { q.failAt, q.rowErr = 2, errBoom })}},
		{"pg column does not scan", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, noScan(pgCol)}},
		{"pg columns close fails", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, failClose(pgCol)}},
		{"pg indexes refused", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, refuse(pgIdx)}},
		{"pg index row fails", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, failRow(pgIdx)}},
		{"pg index does not scan", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, noScan(pgIdx)}},
		{"pg indoption not a number", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, with(pgIdx, func(q *fakeQuery) {
			q.rows = [][]driver.Value{{"public", "t", false, false, "c", "t_c", "x", nil, false, true, true, nil}}
		})}},
		{"pg foreign keys refused", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, pgIdx, refuse(pgFK)}},
		{"pg foreign key does not scan", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, pgIdx, noScan(pgFK)}},
		{"pg checks refused", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, pgIdx, pgFK, refuse(pgChk)}},
		{"pg check does not scan", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, pgIdx, pgFK, noScan(pgChk)}},
		{"pg dependents refused", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, pgIdx, pgFK, pgChk, refuse(pgDep)}},
		{"pg dependent does not scan", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, pgIdx, pgFK, pgChk, noScan(pgDep)}},
		{"pg dependent of an unknown kind", postgres.Dialect{}, []fakeQuery{pgDef, pgExt, pgCol, pgIdx, pgFK, pgChk, with(pgDep, func(q *fakeQuery) {
			q.rows = [][]driver.Value{{"public", "t", int64(1), "c", "trigger", "public", "t", "t_trg"}}
		})}},
		{"pg settings refused", postgres.Dialect{}, []fakeQuery{refuse(pgSet), pgDef, pgExt, pgCol, pgIdx, pgFK, pgChk, pgDep}},
		{"pg setting does not scan", postgres.Dialect{}, []fakeQuery{noScan(pgSet), pgDef, pgExt, pgCol, pgIdx, pgFK, pgChk, pgDep}},
		{"mysql database refused", mysql.Dialect{}, []fakeQuery{refuse(myDef)}},
		{"mysql columns refused", mysql.Dialect{}, []fakeQuery{myDef, refuse(myCol)}},
		{"mysql indexes refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, refuse(myIdx)}},
		{"mysql index does not scan", mysql.Dialect{}, []fakeQuery{myDef, myCol, noScan(myIdx)}},
		{"mysql foreign keys refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, refuse(myFK)}},
		{"mysql foreign key does not scan", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, noScan(myFK)}},
		{"mysql foreign keys close fails", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, failClose(myFK)}},
		{"mysql checks refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myFK, refuse(myChk)}},
		{"mysql check does not scan", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myFK, noScan(myChk)}},
		{"mysql create table refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myFK, myChk, refuse(mySet), myView}},
		{"mysql create table row fails", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myFK, myChk, failRow(mySet), myView}},
		{"mysql views refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myFK, myChk, mySet, refuse(myView)}},
		{"mysql view does not scan", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myFK, myChk, mySet, noScan(myView)}},
		{"mysql references refused", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, refuse(myRef), myFK, myChk, mySet, myView}},
		{"mysql reference does not scan", mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, noScan(myRef), myFK, myChk, mySet, myView}},
		{"sqlite table refused", sqlite.Dialect{}, []fakeQuery{refuse(ltT)}},
		{"sqlite table row fails", sqlite.Dialect{}, []fakeQuery{failRow(ltT)}},
		{"sqlite table does not scan", sqlite.Dialect{}, []fakeQuery{noScan(ltT)}},
		{"sqlite pk index refused", sqlite.Dialect{}, []fakeQuery{ltT, refuse(ltPKI)}},
		{"sqlite table sql refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, refuse(ltTSQL)}},
		{"sqlite columns refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, refuse(ltCol)}},
		{"sqlite column row fails", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, failRow(ltCol)}},
		{"sqlite columns close fails", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, failClose(ltCol)}},
		{"sqlite column does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, noScan(ltCol)}},
		{"sqlite index list refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, refuse(ltIdx)}},
		{"sqlite index list does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, noScan(ltIdx)}},
		{"sqlite index info refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, refuse(ltInfo)}},
		{"sqlite index info does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, noScan(ltInfo)}},
		{"sqlite index sql refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, ltInfo, refuse(ltSQL)}},
		{"sqlite index sql has no WHERE", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, ltInfo, with(ltSQL, func(q *fakeQuery) {
			q.rows = [][]driver.Value{{"CREATE INDEX i ON t (c)"}}
		})}},
		{"sqlite foreign keys refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, ltInfo, ltSQL, refuse(ltFK)}},
		{"sqlite foreign key does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, ltInfo, ltSQL, noScan(ltFK)}},
		{"sqlite referenced key refused", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, ltInfo, ltSQL, ltFK, refuse(ltRefPK)}},
		{"sqlite referenced key does not scan", sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, ltInfo, ltSQL, ltFK, with(ltRefPK, func(q *fakeQuery) {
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
		"postgres": {postgres.Dialect{}, []fakeQuery{pgSet, pgDef, pgExt, pgCol, pgIdx, pgFK, pgChk, pgDep}},
		"mysql":    {mysql.Dialect{}, []fakeQuery{myDef, myCol, myIdx, myRef, myFK, myChk, mySet, myView}},
		"sqlite":   {sqlite.Dialect{}, []fakeQuery{ltT, ltPKI, ltTSQL, ltCol, ltIdx, ltInfo, ltSQL, ltFK, ltRefPK}},
	} {
		if _, err := catalog.Read(ctx, (&faultDB{queries: c.qs}).open(), c.d, []string{"t"}); err != nil {
			t.Errorf("the %s control failed, so the cases above test nothing: %v", name, err)
		}
	}
	badAction := with(pgFK, func(q *fakeQuery) {
		q.rows = [][]driver.Value{{"public", "t", "fk", "public", "p", "z", "a", "c", "id", true}}
	})
	if _, err := catalog.Read(ctx, (&faultDB{queries: []fakeQuery{pgDef, pgExt, pgCol, pgIdx, badAction}}).open(), postgres.Dialect{}, []string{"t"}); !errors.Is(err, catalog.ErrUnknownAction) {
		t.Errorf("an unknown action letter: %v", err)
	}
	for _, r := range []colRow{
		{schema: "public", table: "t", name: "c", typ: "bigint", identity: "x"},
		{schema: "public", table: "t", name: "c", typ: "bigint", generated: "x", genExpr: "(a)"},
	} {
		col := with(pgCol, func(q *fakeQuery) { q.rows = colRows(r) })
		if _, err := catalog.Read(ctx, (&faultDB{queries: []fakeQuery{pgDef, pgExt, col}}).open(), postgres.Dialect{}, []string{"t"}); !errors.Is(err, catalog.ErrUnknownColumnKind) {
			t.Errorf("an unknown identity %q or generated %q letter: %v", r.identity, r.generated, err)
		}
	}
	if _, err := catalog.Read(ctx, (&faultDB{connectErr: errBoom}).open(), postgres.Dialect{}, []string{"t"}); !errors.Is(err, errBoom) {
		t.Errorf("a refused connection: %v", err)
	}
}

// TestRead_MySQLTableItMayNotPrint pins that a connection refused SHOW CREATE
// TABLE still reads everything else of the table, and that the refusal is said
// rather than read as a table that states nothing.
func TestRead_MySQLTableItMayNotPrint(t *testing.T) {
	f := &faultDB{queries: []fakeQuery{
		{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{"app"}}},
		{match: myColumns, cols: columnCols, rows: colRows(colRow{schema: "app", table: "t", name: "c", typ: "text", nullable: true})},
		{match: myIndexes, cols: []string{"s", "t", "i", "u", "c", "o"}},
		{match: myReferences, cols: []string{"s", "t", "c", "fs", "ft", "n"}},
		{match: myFKs, cols: []string{"s", "t", "n", "c", "rs", "rt", "rc", "d", "u"}},
		{match: myChecks, cols: []string{"s", "t", "n", "e"}},
		{match: myViews, cols: []string{"s", "t", "vs", "v"}},
		{match: myCreate, err: errors.New("Error 1142 (42000): SELECT command denied")},
	}}
	snap, err := catalog.Read(context.Background(), f.open(), mysql.Dialect{}, []string{"t"})
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Tables["t"]; got.Settings != nil || !strings.Contains(got.SettingsUnread, "1142") || len(got.Columns) != 1 {
		t.Errorf("a table whose statement is refused: %+v", got)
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
