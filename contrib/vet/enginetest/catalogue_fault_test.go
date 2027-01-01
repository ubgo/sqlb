package enginetest

import (
	"context"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/contrib/vet"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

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

// catalogueCols are the columns catalog's information_schema reader selects.
var catalogueCols = []string{"table_schema", "table_name", "column_name", "data_type", "nullable", "column_default", "extra", "column_type",
	"comment", "identity", "generated", "generation_expression", "collation_schema", "collation_name", "collation_visible", "table_comment",
	"table_charset", "table_collation", "estimate", "type_schema", "type_collation"}

// catRow is one canned column row: the eight values vet reads, followed by
// what catalog also reads for a plain column of a table with no estimate,
// which vet does not look at.
func catRow(sch, table, name, typ string, nullable bool, dflt driver.Value, extra string) []driver.Value {
	return []driver.Value{sch, table, name, typ, nullable, dflt, extra, "", "", "", "", nil, "", "", false, "", "", "", int64(-1), "", ""}
}

// The questions catalog asks besides columns, keys and foreign keys, each
// answered with no rows: Postgres's extensions, checks and dependents, and
// MySQL's checks, views and the foreign keys referencing a table; the last
// also reads key_column_usage, so it is listed before the foreign keys.
var (
	pgExtensions = fakeQuery{match: "FROM pg_extension", cols: []string{"n", "s", "v"}}
	pgChecks     = fakeQuery{match: "pg_get_expr(con.conbin", cols: []string{"s", "t", "n", "e", "v"}}
	pgDependents = fakeQuery{match: "FROM pg_depend", cols: []string{"s", "t", "a", "c", "k", "ds", "dt", "n"}}
	pgSettings   = fakeQuery{match: "s.kind, s.object", cols: []string{"s", "t", "k", "o", "n", "v", "d"}}
	myCreate     = fakeQuery{match: "SHOW CREATE TABLE", cols: []string{"Table", "Create Table"}}
	myChecks     = fakeQuery{match: "check_constraints", cols: []string{"s", "t", "n", "e"}}
	myViews      = fakeQuery{match: "view_table_usage", cols: []string{"s", "t", "vs", "v"}}
	myReferences = fakeQuery{match: "key_column_usage r", cols: []string{"s", "t", "c", "fs", "ft", "n"}}
)

// pgIndexCols and pgForeignKeyCols are the columns of catalog's Postgres
// index and foreign-key questions.
var (
	pgIndexCols      = []string{"s", "t", "p", "u", "c", "n", "o", "w", "x", "v", "r", "k", "nd", "uc", "am", "inc", "opc"}
	pgForeignKeyCols = []string{"s", "t", "n", "rs", "rt", "d", "u", "c", "rc", "v"}
)

// The texts that pick out catalog's questions, each matched as a substring. A
// table list comes first in a query list, because its text also names
// information_schema.columns.
const (
	tableList     = "SELECT DISTINCT"
	pgDefault     = "SELECT current_schema()"
	myDefault     = "SELECT DATABASE()"
	columnsOf     = "information_schema.columns"
	pgIndexes     = "FROM pg_index"
	pgForeignKeys = "con.confdeltype"
	myIndexes     = "information_schema.statistics"
	myForeignKeys = "key_column_usage"
)

// listing is a canned table list naming tables as "schema.table".
func listing(names ...[2]string) fakeQuery {
	q := fakeQuery{match: tableList, cols: []string{"s", "t"}}
	for _, n := range names {
		q.rows = append(q.rows, []driver.Value{n[0], n[1]})
	}
	return q
}

// TestReadCatalogue_ParsesEachEngine runs ReadCatalogue on canned catalogue
// rows for Postgres and MySQL, so the way it keys what catalog read runs on
// every go test and not only against a server: a default-schema table is
// under both keys, another schema's only qualified, a NULL default is none, a
// MySQL literal is quoted and a MySQL expression kept.
func TestReadCatalogue_ParsesEachEngine(t *testing.T) {
	ctx := context.Background()
	pg := (&faultDB{queries: []fakeQuery{
		pgSettings,
		listing([2]string{"auth", "users"}, [2]string{"public", "users"}),
		{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
		{match: columnsOf, cols: catalogueCols, rows: [][]driver.Value{
			catRow("public", "users", "id", "bigint", false, nil, ""),
			catRow("public", "users", "status", "text", false, "'a'::text", ""),
			catRow("auth", "users", "id", "text", true, nil, ""),
		}},
		{match: pgIndexes, cols: pgIndexCols},
		{match: pgForeignKeys, cols: pgForeignKeyCols},
		pgExtensions, pgChecks, pgDependents,
	}}).open()
	cat, err := vet.ReadCatalogue(ctx, pg, render.DialectPostgres)
	if err != nil {
		t.Fatal(err)
	}
	if cat["users"]["id"].Type != "bigint" || cat["public.users"]["id"].Type != "bigint" || cat["auth.users"]["id"].Type != "text" {
		t.Fatalf("keys: %+v", cat)
	}
	if cat["users"]["id"].Default != nil || *cat["users"]["status"].Default != "'a'::text" || !cat["auth.users"]["id"].Nullable {
		t.Fatalf("columns: %+v", cat)
	}

	my := (&faultDB{queries: []fakeQuery{
		listing([2]string{"app", "t"}),
		{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{"app"}}},
		{match: columnsOf, cols: catalogueCols, rows: [][]driver.Value{
			catRow("app", "t", "s", "varchar", true, "it's", ""),
			catRow("app", "t", "at", "datetime", true, "utc_timestamp()", "DEFAULT_GENERATED"),
		}},
		{match: myIndexes, cols: []string{"s", "t", "i", "u", "c", "o"}},
		myReferences,
		{match: myForeignKeys, cols: []string{"s", "t", "n", "c", "rs", "rt", "rc", "d", "u"}},
		myChecks, myViews, myCreate,
	}}).open()
	cat, err = vet.ReadCatalogue(ctx, my, render.DialectMySQL)
	if err != nil {
		t.Fatal(err)
	}
	if *cat["t"]["s"].Default != "'it''s'" || *cat["t"]["at"].Default != "utc_timestamp()" {
		t.Fatalf("mysql defaults: %q %q", *cat["t"]["s"].Default, *cat["t"]["at"].Default)
	}
	if _, err := vet.ReadCatalogue(ctx, my, "oracle"); err == nil {
		t.Error("an unknown dialect was read")
	}
}

// TestReadCatalogue_FailsOnEveryDatabaseError drives each error return of
// ReadCatalogue: the table list refused, the read of the listed tables
// refused, and a refused connection, on every engine. Every branch inside the
// reader is catalog's, driven by its TestRead_FailsOnEveryDatabaseError.
func TestReadCatalogue_FailsOnEveryDatabaseError(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		dialect string
		list    fakeQuery
		read    fakeQuery
	}{
		{render.DialectPostgres, listing([2]string{"public", "t"}), fakeQuery{match: pgDefault, err: errBoom}},
		{render.DialectMySQL, listing([2]string{"app", "t"}), fakeQuery{match: myDefault, err: errBoom}},
		{render.DialectSQLite, fakeQuery{match: "SELECT schema, name FROM pragma_table_list", cols: []string{"s", "t"}, rows: [][]driver.Value{{"main", "t"}}},
			fakeQuery{match: `SELECT "strict", wr FROM pragma_table_list`, err: errBoom}},
	} {
		refused := c.list
		refused.err = errBoom
		if _, err := vet.ReadCatalogue(ctx, (&faultDB{queries: []fakeQuery{refused}}).open(), c.dialect); !failedAsMeant(err, true) {
			t.Errorf("%s, the table list refused: %v", c.dialect, err)
		}
		if _, err := vet.ReadCatalogue(ctx, (&faultDB{queries: []fakeQuery{c.list, c.read}}).open(), c.dialect); !failedAsMeant(err, true) {
			t.Errorf("%s, the read refused: %v", c.dialect, err)
		}
		if _, err := vet.ReadCatalogue(ctx, (&faultDB{connectErr: errBoom}).open(), c.dialect); !errors.Is(err, errBoom) {
			t.Errorf("%s: a refused connection read a catalogue", c.dialect)
		}
	}
}

// TestReadKeys_ParsesAndFails runs ReadKeys on canned Postgres and MySQL key
// rows, so the keys catalog read are checked as vet keys them, and drives
// ReadKeys's and CheckTables's own error returns. Every branch inside the
// reader is catalog's, driven by its TestRead_FailsOnEveryDatabaseError.
func TestReadKeys_ParsesAndFails(t *testing.T) {
	ctx := context.Background()
	sep := "\x1f"
	pgList := listing([2]string{"public", "orders"}, [2]string{"auth", "users"}, [2]string{"public", "bare"}, [2]string{"public", "runs"}, [2]string{"public", "keyless"})
	pgDef := fakeQuery{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}}
	pgCols := fakeQuery{match: columnsOf, cols: catalogueCols, rows: [][]driver.Value{catRow("public", "keyless", "id", "bigint", false, nil, "")}}
	pgIdx := fakeQuery{match: pgIndexes, cols: pgIndexCols, rows: [][]driver.Value{
		{"public", "orders", true, true, "a" + sep + "b", "orders_pkey", "0" + sep + "0", nil, false, true, true, nil, false, false, "btree", nil, nil},
		{"public", "orders", false, true, "code", "orders_code", "0", nil, false, true, true, nil, false, false, "btree", nil, nil},
		{"auth", "users", true, true, "id", "users_pkey", "0", nil, false, true, true, nil, false, false, "btree", nil, nil},
		{"public", "bare", false, false, nil, "bare_idx", nil, nil, false, true, true, nil, false, false, "btree", nil, nil},
		{"public", "runs", false, false, "account_id" + sep + "started_at", "runs_recent", "0" + sep + "3", "(record_path IS NULL)", false, true, true, nil, false, false, "btree", nil, nil},
	}}
	pgFK := fakeQuery{match: pgForeignKeys, cols: pgForeignKeyCols, rows: [][]driver.Value{
		{"public", "orders", "orders_user_fk", "auth", "users", "c", "a", "user_id", "id", true},
	}}
	keys, err := vet.ReadKeys(ctx, (&faultDB{queries: []fakeQuery{pgSettings, pgList, pgDef, pgExtensions, pgCols, pgIdx, pgFK, pgChecks, pgDependents}}).open(), render.DialectPostgres)
	if err != nil {
		t.Fatal(err)
	}
	o := keys.Tables["orders"]
	if strings.Join(o.PrimaryKey, ",") != "a,b" || len(o.Indexes) != 1 || !o.Indexes[0].Unique || keys.Tables["auth.users"].PrimaryKey[0] != "id" {
		t.Fatalf("pg keys: %+v", keys)
	}
	if ix := keys.Tables["bare"].Indexes; len(ix) != 1 || ix[0].Columns != nil {
		t.Fatalf("a NULL column list must read as no columns: %+v", ix)
	}
	if fk := o.ForeignKeys[0]; fk.RefTable != "auth.users" || fk.OnDelete != schema.Cascade || fk.OnUpdate != schema.NoAction {
		t.Fatalf("pg foreign key: %+v", fk)
	}
	// indoption 3 is DESC (1) with NULLS FIRST (2); 0 is ASC NULLS LAST.
	runs := keys.Tables["runs"].Indexes
	wantOrders := []schema.KeyOrder{{Direction: schema.Ascending, Nulls: schema.NullsLast}, {Direction: schema.Descending, Nulls: schema.NullsFirst}}
	if len(runs) != 1 || !slices.Equal(runs[0].Orders, wantOrders) || runs[0].Where != "(record_path IS NULL)" {
		t.Fatalf("pg key orders and predicate: %+v", runs)
	}
	// A table with no key is in the catalogue, so the comparison sees that
	// it has none; until the reader moved to catalog, Postgres and MySQL
	// left such a table out and CompareKeys skipped it.
	if k, ok := keys.Tables["keyless"]; !ok || k.PrimaryKey != nil || k.Indexes != nil || k.ForeignKeys != nil {
		t.Fatalf("a table without keys: %+v, %v", k, ok)
	}
	badOption := pgIdx
	badOption.rows = [][]driver.Value{{"public", "runs", false, false, "a", "runs_a", "x", nil, false, true, true, nil}}
	if _, err := vet.ReadKeys(ctx, (&faultDB{queries: []fakeQuery{pgSettings, pgList, pgDef, pgExtensions, pgCols, badOption, pgFK, pgChecks, pgDependents}}).open(), render.DialectPostgres); err == nil {
		t.Error("an indoption word that is not a number read cleanly")
	}
	badAction := pgFK
	badAction.rows = [][]driver.Value{{"public", "orders", "fk", "public", "users", "z", "a", "user_id", "id", true}}
	if _, err := vet.ReadKeys(ctx, (&faultDB{queries: []fakeQuery{pgSettings, pgList, pgDef, pgExtensions, pgCols, pgIdx, badAction, pgChecks, pgDependents}}).open(), render.DialectPostgres); !errors.Is(err, vet.ErrUnknownAction) {
		t.Errorf("an unknown action letter: %v", err)
	}

	myList := listing([2]string{"app", "orders"})
	myDef := fakeQuery{match: myDefault, cols: []string{"d"}, rows: [][]driver.Value{{"app"}}}
	myCols := fakeQuery{match: columnsOf, cols: catalogueCols}
	myIdx := fakeQuery{match: myIndexes, cols: []string{"s", "t", "i", "u", "c", "o"}, rows: [][]driver.Value{
		{"app", "orders", "PRIMARY", true, "id", "A"},
		{"app", "orders", "orders_code", true, "code", "A"},
		{"app", "orders", "orders_expr", false, nil, "A"},
		{"app", "orders", "orders_ab", false, "a", "A"},
		{"app", "orders", "orders_ab", false, "b", "D"},
	}}
	myFK := fakeQuery{match: myForeignKeys, cols: []string{"s", "t", "n", "c", "rs", "rt", "rc", "d", "u"}, rows: [][]driver.Value{
		{"app", "orders", "fk", "a", "app", "p", "x", "CASCADE", "NO ACTION"},
		{"app", "orders", "fk", "b", "app", "p", "y", "CASCADE", "NO ACTION"},
	}}
	keys, err = vet.ReadKeys(ctx, (&faultDB{queries: []fakeQuery{myList, myDef, myCols, myIdx, myReferences, myFK, myChecks, myViews, myCreate}}).open(), render.DialectMySQL)
	if err != nil {
		t.Fatal(err)
	}
	o = keys.Tables["orders"]
	if o.PrimaryKey[0] != "id" || len(o.Indexes) != 2 || strings.Join(o.Indexes[1].Columns, ",") != "a,b" {
		t.Fatalf("mysql indexes (the expression index is not a vet index): %+v", o.Indexes)
	}
	if got := o.Indexes[1].Orders; len(got) != 2 || got[0].Direction != schema.Ascending || got[1].Direction != schema.Descending {
		t.Fatalf("mysql key directions: %+v", got)
	}
	if fk := o.ForeignKeys[0]; strings.Join(fk.Columns, ",") != "a,b" || strings.Join(fk.RefColumns, ",") != "x,y" || fk.RefTable != "app.p" {
		t.Fatalf("mysql foreign key: %+v", fk)
	}

	refusedList := pgList
	refusedList.err = errBoom
	for name, c := range map[string]struct {
		dialect string
		qs      []fakeQuery
	}{
		"pg table list refused":     {render.DialectPostgres, []fakeQuery{refusedList}},
		"pg keys refused":           {render.DialectPostgres, []fakeQuery{pgList, pgDef, pgExtensions, pgCols, {match: pgIndexes, err: errBoom}}},
		"mysql foreign keys fail":   {render.DialectMySQL, []fakeQuery{myList, myDef, myCols, myIdx, {match: myForeignKeys, cols: myFK.cols, rows: myFK.rows, closeErr: errBoom}}},
		"sqlite table list refused": {render.DialectSQLite, []fakeQuery{{match: "pragma_table_list", err: errBoom}}},
		"unknown dialect":           {"oracle", nil},
	} {
		_, err := vet.ReadKeys(ctx, (&faultDB{queries: c.qs}).open(), c.dialect)
		if c.dialect == "oracle" {
			if err == nil {
				t.Errorf("%s: no error", name)
			}
			continue
		}
		if !failedAsMeant(err, injected(c.qs)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := vet.CheckTables(ctx, (&faultDB{queries: []fakeQuery{{match: pgDefault, err: errBoom}}}).open(), render.DialectPostgres, nil); err == nil {
		t.Error("CheckTables: a refused catalogue passed")
	}
	if _, err := vet.CheckTables(ctx, (&faultDB{queries: []fakeQuery{pgDef, pgExtensions, pgCols, {match: pgIndexes, err: errBoom}}}).open(), render.DialectPostgres, []schema.Table{{Name: "keyless"}}); err == nil {
		t.Error("CheckTables: refused keys passed")
	}
	if _, err := vet.CheckTables(ctx, (&faultDB{}).open(), "oracle", nil); err == nil {
		t.Error("CheckTables: an unknown dialect was read")
	}
}

// TestCheckTables_ReadsOnlyTheDeclaredTables pins that the boot check asks
// for the tables it was given and never lists the database: the fake refuses
// the table list, so a CheckTables that read every table fails. It also pins that a declared primary key on a table with no
// key at all is reported on Postgres, as it always was on SQLite.
func TestCheckTables_ReadsOnlyTheDeclaredTables(t *testing.T) {
	ctx := context.Background()
	db := (&faultDB{queries: []fakeQuery{
		{match: tableList, err: errBoom},
		{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
		{match: columnsOf, cols: catalogueCols, rows: [][]driver.Value{catRow("public", "keyless", "id", "bigint", false, nil, "")}},
		{match: pgIndexes, cols: pgIndexCols},
		{match: pgForeignKeys, cols: pgForeignKeyCols},
		pgExtensions, pgChecks, pgDependents,
	}}).open()
	declared := []schema.Table{{Name: "keyless", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}, PrimaryKey: []string{"id"}}}
	fs, err := vet.CheckTables(ctx, db, render.DialectPostgres, declared)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 || fs[0].Pos != "keyless" || !strings.Contains(fs[0].Message, "the DDL's primary key is (id), the database's is ()") {
		t.Fatalf("findings: %+v", fs)
	}
}

// TestSchema_FailsWhereItsPartsFail pins that the --dsn mode surfaces each
// part's failure: packages that do not load, and a catalogue that cannot be
// read, rather than an empty diff that reads as clean.
func TestSchema_FailsWhereItsPartsFail(t *testing.T) {
	ctx := context.Background()
	db := (&faultDB{}).open()
	if _, err := vet.Schema(ctx, db, render.DialectSQLite, "..", "./internal/probe/nosuchpackage"); err == nil {
		t.Error("a package that does not load passed")
	}
	refused := (&faultDB{queries: []fakeQuery{{match: "pragma_table_list", err: errBoom}}}).open()
	if _, err := vet.Schema(ctx, refused, render.DialectSQLite, "..", "./internal/probe/schema"); !errors.Is(err, errBoom) {
		t.Errorf("a refused catalogue: %v", err)
	}
}
