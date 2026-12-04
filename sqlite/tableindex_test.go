package sqlite_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

// CreateIndexReady is the table index the ddl statement takes.
var _ ddl.CarriedIndex[sqlite.Dialect] = (*sqlite.CreateIndexReady)(nil)

var (
	liWidgets = sqlb.Table{Name: "widgets", Alias: "w"}
	liID      = sqlb.Col[int64](liWidgets, "id")
	liOrg     = sqlb.Col[string](liWidgets, "org")
	liOrders  = sqlb.Table{Name: "orders", Alias: "o"}
	liOrderID = sqlb.Col[int64](liOrders, "id")
)

func liScript(t *testing.T, b interface{ Build() (ddl.Script, error) }) []string {
	t.Helper()
	s, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	return s.SQL()
}

// TestOnColumns_IsOnWithPlainKeysOnSQLite pins fix two on SQLite.
func TestOnColumns_IsOnWithPlainKeysOnSQLite(t *testing.T) {
	short := sqlite.CreateIndex(sqlite.Index{Name: "w_org_id"}, liWidgets).OnColumns(liOrg, liID)
	long := sqlite.CreateIndex(sqlite.Index{Name: "w_org_id"}, liWidgets).On(sqlite.IndexKey(liOrg), sqlite.IndexKey(liID))
	if got, want := liScript(t, short), liScript(t, long); !reflect.DeepEqual(got, want) || got[0] != `CREATE INDEX "w_org_id" ON "widgets" ("org", "id")` {
		t.Fatalf("OnColumns %v\nOn        %v", got, want)
	}
	ds, err1 := short.Describe()
	dl, err2 := long.Describe()
	if err1 != nil || err2 != nil || !reflect.DeepEqual(ds, dl) {
		t.Fatalf("descriptions differ: %+v %v / %+v %v", ds, err1, dl, err2)
	}
	if _, err := sqlite.CreateIndex(sqlite.Index{Name: "x"}, liWidgets).OnColumns(liOrderID).Build(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Fatalf("another table's column: %v", err)
	}
	if _, err := sqlite.CreateIndex(sqlite.Index{Name: "x"}, liWidgets).OnColumns(sqlb.Lower(liOrg)).Build(); !errors.Is(err, ddl.ErrNotAColumn) {
		t.Fatalf("an expression: %v", err)
	}
	q := sqlite.CreateIndex(sqlite.Index{Name: "i"}, liWidgets)
	before := liScript(t, q.OnColumns(liID))
	_ = q.Unique().OnColumns(liOrg)
	if after := liScript(t, q.OnColumns(liID)); !reflect.DeepEqual(after, before) {
		t.Fatalf("OnColumns wrote to its receiver: %v", after)
	}
}

// TestCreateTable_CarriesSQLiteIndexes pins fix three on SQLite: the table
// and its indexes in order, IF NOT EXISTS reaching the indexes, the
// description, and the refusals.
func TestCreateTable_CarriesSQLiteIndexes(t *testing.T) {
	ix := sqlite.CreateIndex(sqlite.Index{Name: "w_org"}, liWidgets).Unique().OnColumns(liOrg)
	q := sqlite.CreateTable(liWidgets).Column(ddl.Column(liID), ddl.Column(liOrg)).IfNotExists().Index(ix)
	want := []string{
		`CREATE TABLE IF NOT EXISTS "widgets" ("id" INTEGER NOT NULL, "org" TEXT NOT NULL)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "w_org" ON "widgets" ("org")`,
	}
	if got := liScript(t, q); !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%s", strings.Join(got, "\n"))
	}
	d, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Indexes, []schema.Index{{Name: "w_org", Columns: []string{"org"}, Unique: true, Orders: []schema.KeyOrder{{}}}}) {
		t.Fatalf("described %+v", d.Indexes)
	}
	base := sqlite.CreateTable(liWidgets).Column(ddl.Column(liID))
	for name, tc := range map[string]struct {
		ix   *sqlite.CreateIndexReady
		want error
	}{
		"another table":    {sqlite.CreateIndex(sqlite.Index{Name: "o"}, liOrders).OnColumns(liOrderID), ddl.ErrForeignColumn},
		"undefined column": {ix, ddl.ErrUnknownColumn},
		"nil":              {nil, ddl.ErrZeroValue},
		"zero":             {&sqlite.CreateIndexReady{}, sqlite.ErrEmptyName},
	} {
		if _, err := base.Index(tc.ix).Build(); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// TestRebuild_CreatesCarriedIndexesAfterTheDrop pins where a rebuild puts the
// indexes its new definition carries: after the old table is dropped, whose
// indexes of the same names would refuse them, and before the rename that
// moves them to the old name. The execution test proves the sequence runs.
func TestRebuild_CreatesCarriedIndexesAfterTheDrop(t *testing.T) {
	next := sqlb.Table{Name: "widgets_next"}
	nID, nOrg := sqlb.Col[int64](next, "id"), sqlb.Col[string](next, "org")
	def := sqlite.CreateTable(next).Column(ddl.Column(nID), ddl.Column(nOrg)).
		Index(sqlite.CreateIndex(sqlite.Index{Name: "w_org"}, next).OnColumns(nOrg))
	got := liScript(t, sqlite.Rebuild(liWidgets).Into(def).Copy(sqlite.CopyAs(nID, liID), sqlite.CopyAs(nOrg, liOrg)))
	at := func(prefix string) int {
		for i, s := range got {
			if strings.HasPrefix(s, prefix) {
				return i
			}
		}
		t.Fatalf("no %q in %v", prefix, got)
		return -1
	}
	drop, ix, rename := at(`DROP TABLE "widgets"`), at(`CREATE INDEX "w_org" ON "widgets_next"`), at(`ALTER TABLE "widgets_next" RENAME TO`)
	if drop >= ix || ix >= rename || at(`CREATE TABLE "widgets_next"`) >= drop {
		t.Fatalf("order: %s", strings.Join(got, "\n"))
	}
}
