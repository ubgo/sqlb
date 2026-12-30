package mysql_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

// CreateIndexReady is the table index the ddl statement takes.
var _ ddl.CarriedIndex[mysql.Dialect] = (*mysql.CreateIndexReady)(nil)

var (
	myWidgets = sqlb.Table{Name: "widgets", Alias: "w"}
	myID      = sqlb.Col[int64](myWidgets, "id")
	myOrg     = sqlb.Col[string](myWidgets, "org")
	myNote    = sqlb.Col[string](myWidgets, "note")
	myOrders  = sqlb.Table{Name: "orders", Alias: "o"}
	myOrderID = sqlb.Col[int64](myOrders, "id")
)

func myScript(t *testing.T, b interface{ Build() (ddl.Script, error) }) ddl.Script {
	t.Helper()
	s, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestOnColumns_IsOnWithPlainKeysOnMySQL pins fix two on MySQL.
func TestOnColumns_IsOnWithPlainKeysOnMySQL(t *testing.T) {
	short := mysql.CreateIndex(mysql.Index{Name: "w_org_id"}, myWidgets).OnColumns(myOrg, myID)
	long := mysql.CreateIndex(mysql.Index{Name: "w_org_id"}, myWidgets).On(mysql.IndexKey(myOrg), mysql.IndexKey(myID))
	if got, want := myScript(t, short).SQL(), myScript(t, long).SQL(); !reflect.DeepEqual(got, want) || got[0] != "CREATE INDEX `w_org_id` ON `widgets` (`org`, `id`)" {
		t.Fatalf("OnColumns %v\nOn        %v", got, want)
	}
	if _, err := mysql.CreateIndex(mysql.Index{Name: "x"}, myWidgets).OnColumns(myOrderID).Build(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Fatalf("another table's column: %v", err)
	}
	if _, err := mysql.CreateIndex(mysql.Index{Name: "x"}, myWidgets).OnColumns(sqlb.Lower(myOrg)).Build(); !errors.Is(err, ddl.ErrNotAColumn) {
		t.Fatalf("an expression: %v", err)
	}
	q := mysql.CreateIndex(mysql.Index{Name: "i"}, myWidgets)
	before := myScript(t, q.OnColumns(myID)).SQL()
	_ = q.Unique().OnColumns(myOrg)
	if after := myScript(t, q.OnColumns(myID)).SQL(); !reflect.DeepEqual(after, before) {
		t.Fatalf("OnColumns wrote to its receiver: %v", after)
	}
}

// TestDescribe_MySQLCreateIndex pins the description a MySQL CREATE INDEX
// gives, which a CREATE TABLE carrying it needs: plain, unique, a descending
// part and a prefix part described as their columns, FULLTEXT, SPATIAL and an
// expression part refused as not describable, and a statement Build refuses
// not described.
func TestDescribe_MySQLCreateIndex(t *testing.T) {
	got, err := mysql.CreateIndex(mysql.Index{Name: "w_org"}, myWidgets).Unique().
		On(mysql.IndexKey(myOrg).Desc(), mysql.IndexPrefix(myNote, 8)).Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := schema.Index{Name: "w_org", Columns: []string{"org", "note"}, Unique: true, Orders: []schema.KeyOrder{{Direction: schema.Descending}, {}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	plain, err := mysql.CreateIndex(mysql.Index{Name: "w_id"}, myWidgets).OnColumns(myID).Describe()
	if err != nil || !reflect.DeepEqual(plain, schema.Index{Name: "w_id", Columns: []string{"id"}, Orders: []schema.KeyOrder{{}}}) {
		t.Fatalf("plain: %+v %v", plain, err)
	}
	for name, ix := range map[string]*mysql.CreateIndexReady{
		"fulltext":   mysql.CreateIndex(mysql.Index{Name: "f"}, myWidgets).Fulltext().OnColumns(myNote),
		"spatial":    mysql.CreateIndex(mysql.Index{Name: "s"}, myWidgets).Spatial().OnColumns(myNote),
		"expression": mysql.CreateIndex(mysql.Index{Name: "e"}, myWidgets).On(mysql.IndexExpr(sqlb.Lower(myOrg))),
	} {
		if _, err := ix.Describe(); !errors.Is(err, ddl.ErrNotDescribable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := mysql.CreateIndex(mysql.Index{Name: "x"}, myWidgets).OnColumns(myOrderID).Describe(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Fatalf("a statement Build refuses: %v", err)
	}
}

// TestCreateTable_CarriesMySQLIndexes pins fix three on MySQL: the table and
// its indexes in order, IF NOT EXISTS reaching each index as the catalogue
// SkipIf MySQL needs, a FULLTEXT index built and named in the description's
// EngineIndexes rather than its Indexes, and the refusals.
func TestCreateTable_CarriesMySQLIndexes(t *testing.T) {
	q := mysql.CreateTable(myWidgets).Column(ddl.Column(myID), ddl.Column(myOrg), ddl.Column(myNote)).IfNotExists().Index(
		mysql.CreateIndex(mysql.Index{Name: "w_org"}, myWidgets).OnColumns(myOrg),
		mysql.CreateIndex(mysql.Index{Name: "w_note"}, myWidgets).Fulltext().OnColumns(myNote),
	)
	s := myScript(t, q)
	if len(s) != 3 || !strings.HasPrefix(s[0].SQL, "CREATE TABLE IF NOT EXISTS `widgets`") ||
		s[1].SQL != "CREATE INDEX `w_org` ON `widgets` (`org`)" || s[2].SQL != "CREATE FULLTEXT INDEX `w_note` ON `widgets` (`note`)" {
		t.Fatalf("got\n%s", strings.Join(s.SQL(), "\n"))
	}
	if s[0].SkipIf != "" || !strings.Contains(s[1].SkipIf, "index_name = 'w_org'") || !strings.Contains(s[2].SkipIf, "index_name = 'w_note'") {
		t.Fatalf("SkipIf: %+v", s)
	}
	d, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Indexes, []schema.Index{{Name: "w_org", Columns: []string{"org"}, Orders: []schema.KeyOrder{{}}}}) ||
		!reflect.DeepEqual(d.EngineIndexes, []schema.EngineIndexRef{{Name: "w_note"}}) {
		t.Fatalf("described %+v, engine indexes %+v", d.Indexes, d.EngineIndexes)
	}
	base := mysql.CreateTable(myWidgets).Column(ddl.Column(myID))
	for name, tc := range map[string]struct {
		ix   *mysql.CreateIndexReady
		want error
	}{
		"another table":    {mysql.CreateIndex(mysql.Index{Name: "o"}, myOrders).OnColumns(myOrderID), ddl.ErrForeignColumn},
		"undefined column": {mysql.CreateIndex(mysql.Index{Name: "w_org"}, myWidgets).OnColumns(myOrg), ddl.ErrUnknownColumn},
		"nil":              {nil, ddl.ErrZeroValue},
		"zero":             {&mysql.CreateIndexReady{}, mysql.ErrEmptyName},
	} {
		if _, err := base.Index(tc.ix).Build(); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// TestUniqueKey_MySQL: a prefix part reads as the prefix it compares, a key
// part over an array is not read, and an index that is not unique has none.
func TestUniqueKey_MySQL(t *testing.T) {
	key, err := mysql.CreateIndex(mysql.Index{Name: "u"}, myWidgets).Unique().
		On(mysql.IndexKey(myOrg).Desc(), mysql.IndexPrefix(myNote, 8), mysql.IndexExpr(sqlb.Lower(myNote))).UniqueKey()
	if want := []string{"`org`", "LEFT(`note`, 8)", "(lower(`note`))"}; err != nil || !reflect.DeepEqual(key, ddl.UniqueKey{Exprs: want}) {
		t.Fatalf("%+v (%v), want %q", key, err, want)
	}
	plain, err := mysql.CreateIndex(mysql.Index{Name: "u"}, myWidgets).Unique().OnColumns(myID).UniqueKey()
	if err != nil || !reflect.DeepEqual(plain, ddl.UniqueKey{Exprs: []string{"`id`"}}) {
		t.Fatalf("a column alone: %+v (%v)", plain, err)
	}
	for name, ix := range map[string]*mysql.CreateIndexReady{
		"not unique": mysql.CreateIndex(mysql.Index{Name: "u"}, myWidgets).OnColumns(myID),
		"an array":   mysql.CreateIndex(mysql.Index{Name: "u"}, myWidgets).Unique().On(mysql.IndexExpr(sqlb.Literal[string]("CAST(note AS UNSIGNED ARRAY)"))),
	} {
		if key, err := ix.UniqueKey(); !errors.Is(err, ddl.ErrNotDescribable) {
			t.Errorf("%s: %+v (%v)", name, key, err)
		}
	}
	if _, err := mysql.CreateIndex(mysql.Index{Name: "u"}, myWidgets).Unique().OnColumns(myOrderID).UniqueKey(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Errorf("a statement Build refuses: %v", err)
	}
}
