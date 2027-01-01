package pg_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

// CreateIndexReady is the table index the ddl statement takes.
var _ ddl.CarriedIndex[pg.Dialect] = (*pg.CreateIndexReady)(nil)

var (
	tWidgets   = sqlb.Table{Name: "widgets", Alias: "w"}
	tWidgetID  = sqlb.Col[int64](tWidgets, "id")
	tWidgetOrg = sqlb.Col[string](tWidgets, "org")
	tWidgetAt  = sqlb.Col[int64](tWidgets, "made_at")
	tOrders    = sqlb.Table{Name: "orders", Alias: "o"}
	tOrderID   = sqlb.Col[int64](tOrders, "id")
)

func widgetsTable() *pg.CreateTableReady {
	return pg.CreateTable(tWidgets).Columns([]ddl.ColumnSpec{ddl.Column(tWidgetID), ddl.Column(tWidgetOrg), ddl.Column(tWidgetAt)})
}

// TestOnColumns_IsOnWithPlainKeys pins fix two: plain columns of two Go types
// in one call render and describe exactly as On with IndexKey around each,
// and the checks On makes still hold, a column of another table and an
// expression that is not a column.
func TestOnColumns_IsOnWithPlainKeys(t *testing.T) {
	short := pg.CreateIndex(pg.Index{Name: "widgets_org_id"}, tWidgets).OnColumns(tWidgetOrg, tWidgetID)
	long := pg.CreateIndex(pg.Index{Name: "widgets_org_id"}, tWidgets).On(pg.IndexKey(tWidgetOrg), pg.IndexKey(tWidgetID))
	if got, want := scriptSQL(t, short), scriptSQL(t, long); got != want || got != `CREATE INDEX "widgets_org_id" ON "widgets" ("org", "id")` {
		t.Fatalf("OnColumns %s\nOn        %s", got, want)
	}
	ds, err := short.Describe()
	if err != nil {
		t.Fatal(err)
	}
	dl, err := long.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ds, dl) {
		t.Fatalf("descriptions differ: %+v %+v", ds, dl)
	}
	if _, err := pg.CreateIndex(pg.Index{Name: "x"}, tWidgets).OnColumns(tOrderID).Build(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Fatalf("another table's column: %v", err)
	}
	if _, err := pg.CreateIndex(pg.Index{Name: "x"}, tWidgets).OnColumns(sqlb.Lower(tWidgetOrg)).Build(); !errors.Is(err, ddl.ErrNotAColumn) {
		t.Fatalf("an expression: %v", err)
	}
	if _, err := pg.CreateIndex(pg.Index{Name: "x"}, tWidgets).OnColumns(nil).Build(); !errors.Is(err, ddl.ErrNotAColumn) {
		t.Fatalf("a nil column: %v", err)
	}
}

// TestOnColumns_DoesNotWriteToItsReceiver pins the builder invariant for the
// completing method, as TestCreateIndexQuery_ModifiersDoNotWriteToTheirReceiver
// does for the modifiers.
func TestOnColumns_DoesNotWriteToItsReceiver(t *testing.T) {
	q := pg.CreateIndex(pg.Index{Name: "i"}, tWidgets).Unique()
	before := scriptSQL(t, q.OnColumns(tWidgetID))
	_ = q.OnColumns(tWidgetOrg, tWidgetAt)
	if after := scriptSQL(t, q.OnColumns(tWidgetID)); after != before {
		t.Fatalf("OnColumns wrote to its receiver: %s", after)
	}
}

// TestCreateTable_CarriesPostgresIndexes pins fix three on Postgres: one value
// builds CREATE TABLE and its CREATE INDEX statements in order, a concurrent
// build keeps its own runner flag, and Describe lists the indexes, a partial
// one with its predicate and an expression one left out.
func TestCreateTable_CarriesPostgresIndexes(t *testing.T) {
	q := widgetsTable().Clause(pg.PrimaryKey(tWidgetID)).Index(
		pg.CreateIndex(pg.Index{Name: "widgets_org_made"}, tWidgets).OnColumns(tWidgetOrg, tWidgetAt),
		pg.CreateIndex(pg.Index{Name: "widgets_recent"}, tWidgets).On(pg.IndexKey(tWidgetAt).Desc()).Where(sqlb.Greater(tWidgetAt, int64(0))),
		pg.CreateIndex(pg.Index{Name: "widgets_lower_org"}, tWidgets).Concurrently().On(pg.IndexExpr(sqlb.Lower(tWidgetOrg))),
	)
	s, err := q.Build()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`CREATE TABLE "widgets" ("id" BIGINT NOT NULL, "org" TEXT NOT NULL, "made_at" BIGINT NOT NULL, PRIMARY KEY ("id"))`,
		`CREATE INDEX "widgets_org_made" ON "widgets" ("org", "made_at")`,
		`CREATE INDEX "widgets_recent" ON "widgets" ("made_at" DESC) WHERE "made_at" > 0`,
		`CREATE INDEX CONCURRENTLY "widgets_lower_org" ON "widgets" ((lower("org")))`,
	}
	if !reflect.DeepEqual(s.SQL(), want) {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(s.SQL(), "\n"), strings.Join(want, "\n"))
	}
	if !s[1].Transactional || s[3].Transactional {
		t.Fatalf("runner flags: %+v", s)
	}
	d, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	wantIx := []schema.Index{
		{Name: "widgets_org_made", Columns: []string{"org", "made_at"}, Orders: []schema.KeyOrder{{}, {}}, Method: "btree"},
		{Name: "widgets_recent", Columns: []string{"made_at"}, Orders: []schema.KeyOrder{{Direction: schema.Descending}}, Where: `"made_at" > 0`, Method: "btree"},
	}
	if !reflect.DeepEqual(d.Indexes, wantIx) || !reflect.DeepEqual(d.PrimaryKey, []string{"id"}) {
		t.Fatalf("described %+v", d)
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("the description does not validate: %v", err)
	}
}

// TestCreateTable_PostgresIndexIfNotExists pins the coherence rule on
// Postgres: a repeatable table writes IF NOT EXISTS on every index, and an
// index that asked for it on a table that did not keeps it.
func TestCreateTable_PostgresIndexIfNotExists(t *testing.T) {
	ix := pg.CreateIndex(pg.Index{Name: "widgets_org"}, tWidgets).OnColumns(tWidgetOrg)
	s, err := widgetsTable().IfNotExists().Index(ix).Build()
	if err != nil {
		t.Fatal(err)
	}
	if s[1].SQL != `CREATE INDEX IF NOT EXISTS "widgets_org" ON "widgets" ("org")` {
		t.Fatalf("got %s", s[1].SQL)
	}
	s, err = widgetsTable().Index(ix.IfNotExists()).Build()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s[0].SQL, `CREATE TABLE "widgets"`) || !strings.Contains(s[1].SQL, "IF NOT EXISTS") {
		t.Fatalf("got %v", s.SQL())
	}
	// The table's IfNotExists did not write to the index it was given.
	if got := scriptSQL(t, ix); strings.Contains(got, "IF NOT EXISTS") {
		t.Fatalf("the carried index changed: %s", got)
	}
}

// TestCreateTable_RefusesAnotherTablesPostgresIndex pins the refusals with the
// real builder: an index on another table, an index on a column the table
// does not define, a repeated name, and a nil and a zero index.
func TestCreateTable_RefusesAnotherTablesPostgresIndex(t *testing.T) {
	for name, tc := range map[string]struct {
		ix   *pg.CreateIndexReady
		want error
	}{
		"another table": {pg.CreateIndex(pg.Index{Name: "o"}, tOrders).OnColumns(tOrderID), ddl.ErrForeignColumn},
		"nil":           {nil, ddl.ErrZeroValue},
		"zero":          {&pg.CreateIndexReady{}, pg.ErrEmptyName},
	} {
		if _, err := widgetsTable().Index(tc.ix).Build(); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	undefined := sqlb.Col[string](tWidgets, "colour")
	if _, err := widgetsTable().Index(pg.CreateIndex(pg.Index{Name: "c"}, tWidgets).OnColumns(undefined)).Build(); !errors.Is(err, ddl.ErrUnknownColumn) {
		t.Errorf("undefined key column: %v", err)
	}
	if _, err := widgetsTable().Index(pg.CreateIndex(pg.Index{Name: "c"}, tWidgets).OnColumns(tWidgetID).Include(undefined)).Build(); !errors.Is(err, ddl.ErrUnknownColumn) {
		t.Errorf("undefined INCLUDE column: %v", err)
	}
	ix := pg.CreateIndex(pg.Index{Name: "dup"}, tWidgets).OnColumns(tWidgetOrg)
	if _, err := widgetsTable().Index(ix, ix).Describe(); !errors.Is(err, ddl.ErrDuplicateIndex) {
		t.Errorf("a repeated name: %v", err)
	}
}

// TestCreateTable_RefusesAConcurrentIndexOnARepeatableTable pins the one
// pairing a carried index refuses: Concurrently on a table that is
// IfNotExists, which would render CREATE INDEX CONCURRENTLY IF NOT EXISTS and
// skip a failed build's invalid index on every later run. The control, the
// same index on a table that is not IfNotExists, still builds.
func TestCreateTable_RefusesAConcurrentIndexOnARepeatableTable(t *testing.T) {
	ix := pg.CreateIndex(pg.Index{Name: "widgets_org"}, tWidgets).Concurrently().OnColumns(tWidgetOrg)
	for name, q := range map[string]*pg.CreateTableReady{
		"Ready.IfNotExists": widgetsTable().IfNotExists().Index(ix),
		"Query.IfNotExists": pg.CreateTable(tWidgets).IfNotExists().Index(ix).Columns([]ddl.ColumnSpec{ddl.Column(tWidgetID), ddl.Column(tWidgetOrg), ddl.Column(tWidgetAt)}),
	} {
		if _, err := q.Build(); !errors.Is(err, pg.ErrConcurrentIfNotExists) {
			t.Errorf("%s build: %v", name, err)
		}
		if _, err := q.Describe(); !errors.Is(err, pg.ErrConcurrentIfNotExists) {
			t.Errorf("%s describe: %v", name, err)
		}
	}
	s, err := widgetsTable().Index(ix).Build()
	if err != nil {
		t.Fatalf("the control failed, so the cases above test nothing: %v", err)
	}
	if s[1].SQL != `CREATE INDEX CONCURRENTLY "widgets_org" ON "widgets" ("org")` || s[1].Transactional {
		t.Fatalf("control: %+v", s[1])
	}
}

// TestCreateIndex_KeyCollate pins a key's own collation: written straight
// after the key, before the operator class and the order, as Postgres's
// grammar puts it (index_elem: column, COLLATE, opclass, ASC/DESC, NULLS),
// quoted as ColumnCollate quotes one, and described per key in Collations,
// nil when no key states one, so a description made before Collate existed
// reads the same.
func TestCreateIndex_KeyCollate(t *testing.T) {
	q := pg.CreateIndex(pg.Index{Name: "widgets_org_c"}, tWidgets).Unique().
		On(pg.IndexKey(tWidgetOrg).Collate("C").Opclass(pg.NewOpClass[string]("text_pattern_ops")).Desc().NullsLast(), pg.IndexKey(tWidgetAt))
	s, err := q.Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `CREATE UNIQUE INDEX "widgets_org_c" ON "widgets" ("org" COLLATE "C" "text_pattern_ops" DESC NULLS LAST, "made_at")`; s[0].SQL != want {
		t.Fatalf("got  %s\nwant %s", s[0].SQL, want)
	}
	d, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Collations, []string{"C", ""}) {
		t.Fatalf("described collations %q", d.Collations)
	}
	d, err = pg.CreateIndex(pg.Index{Name: "widgets_org"}, tWidgets).On(pg.IndexKey(tWidgetOrg)).Describe()
	if err != nil || d.Collations != nil {
		t.Fatalf("an index no key of which states a collation describes %q (%v)", d.Collations, err)
	}
	q = pg.CreateIndex(pg.Index{Name: "widgets_org_ci"}, tWidgets).On(pg.IndexKey(tWidgetOrg).Collation(pg.Collation{Schema: "app", Name: "ci"}))
	if s, err = q.Build(); err != nil || s[0].SQL != `CREATE INDEX "widgets_org_ci" ON "widgets" ("org" COLLATE "app"."ci")` {
		t.Fatalf("a qualified collation: %v %v", s, err)
	}
	if d, err = q.Describe(); err != nil || !reflect.DeepEqual(d.Collations, []string{"app.ci"}) {
		t.Fatalf("a qualified collation describes %q (%v)", d.Collations, err)
	}
	if _, err := pg.CreateIndex(pg.Index{Name: "i"}, tWidgets).On(pg.IndexKey(tWidgetOrg).Collation(pg.Collation{Schema: "app"})).Build(); !errors.Is(err, pg.ErrEmptyName) {
		t.Fatalf("a collation with a schema and no name: %v", err)
	}
	base := pg.IndexKey(tWidgetOrg)
	_ = base.Collate("C")
	s, err = pg.CreateIndex(pg.Index{Name: "widgets_org"}, tWidgets).On(base).Build()
	if err != nil || strings.Contains(s[0].SQL, "COLLATE") {
		t.Fatalf("Collate wrote to its receiver: %v %v", s, err)
	}
}
