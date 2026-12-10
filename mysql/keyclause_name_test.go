package mysql_test

import (
	"errors"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
)

// namedIndex is the shape contrib/migrate's RenameIndex takes, NamedIndex,
// spelt here because the core cannot import the contrib module: a key
// declared inside CREATE TABLE must be one, so a rename hint can name it.
type namedIndex interface {
	IndexName() string
	ddl.TableNamer
}

var _ namedIndex = mysql.KeyClause{}

// TestKeyClause_NamesItsIndexAndTable pins IndexName and ClauseTable for
// every key kind: a named index (TableIndex, TableFulltext) and a named
// unique key give their name and their table, so a rename hint can take the
// declared key; a primary key and an unnamed unique key name no object of
// their own and give neither, so CREATE TABLE's table check still skips them.
func TestKeyClause_NamesItsIndexAndTable(t *testing.T) {
	tb := sqlb.Table{Name: "widgets"}
	id, name := sqlb.Col[int64](tb, "id"), sqlb.Col[string](tb, "name")
	cases := []struct {
		what  string
		key   mysql.KeyClause
		name  string
		table string
	}{
		{"TableIndex", mysql.TableIndex(mysql.Index{Name: "widgets_by_name"}, name, id), "widgets_by_name", "widgets"},
		{"TableIndex with a method", mysql.TableIndex(mysql.Index{Name: "widgets_by_name"}, name).Using(mysql.BTree), "widgets_by_name", "widgets"},
		{"TableFulltext", mysql.TableFulltext(mysql.Index{Name: "widgets_text"}, name), "widgets_text", "widgets"},
		{"Unique", mysql.Unique(mysql.TableConstraint{Table: tb, Name: "widgets_name_key"}, name), "widgets_name_key", "widgets"},
		{"PrimaryKey", mysql.PrimaryKey(id), "", ""},
		{"UnnamedUnique", mysql.UnnamedUnique(name), "", ""},
		{"zero", mysql.KeyClause{}, "", ""},
	}
	for _, c := range cases {
		if got := c.key.IndexName(); got != c.name {
			t.Errorf("%s: IndexName %q, want %q", c.what, got, c.name)
		}
		if got := c.key.ClauseTable(); got.Name != c.table {
			t.Errorf("%s: ClauseTable %q, want %q", c.what, got.Name, c.table)
		}
	}
}

// TestTableIndex_OnAnotherTableIsRefused keeps CREATE TABLE refusing a named
// index whose columns are another table's, now that the index names its
// table, and building the same index on its own table.
func TestTableIndex_OnAnotherTableIsRefused(t *testing.T) {
	tb, other := sqlb.Table{Name: "widgets"}, sqlb.Table{Name: "gadgets"}
	id, name := sqlb.Col[int64](tb, "id"), sqlb.Col[string](tb, "name")
	foreign := sqlb.Col[string](other, "name")
	ct := mysql.CreateTable(tb).Column(ddl.Column(id), ddl.Column(name)).Clause(mysql.PrimaryKey(id))
	if _, err := ct.Clause(mysql.TableIndex(mysql.Index{Name: "x"}, foreign)).Build(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Errorf("an index on another table: %v", err)
	}
	got, err := ct.Clause(mysql.TableIndex(mysql.Index{Name: "widgets_by_name"}, name)).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := "CREATE TABLE `widgets` (`id` BIGINT NOT NULL, `name` VARCHAR(255) NOT NULL, PRIMARY KEY (`id`), INDEX `widgets_by_name` (`name`))"; got[0].SQL != want {
		t.Errorf("got  %s\nwant %s", got[0].SQL, want)
	}
}
