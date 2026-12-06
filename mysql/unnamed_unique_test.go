package mysql_test

import (
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

// TestUnnamedUnique_WritesNoNameAndDescribesNone writes UNIQUE with no
// CONSTRAINT head, so MySQL names the key, and describes it as a unique
// index with no name, which contrib/migrate matches by its columns.
func TestUnnamedUnique_WritesNoNameAndDescribesNone(t *testing.T) {
	tb := sqlb.Table{Name: "widgets"}
	id, a, b := sqlb.Col[int64](tb, "id"), sqlb.Col[int64](tb, "a"), sqlb.Col[int64](tb, "b")
	ct := mysql.CreateTable(tb).Column(ddl.Column(id), ddl.Column(a), ddl.Column(b)).
		Clause(mysql.PrimaryKey(id), mysql.UnnamedUnique(a, b), mysql.UnnamedUnique(a).Using(mysql.BTree))
	got, err := ct.Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := "CREATE TABLE `widgets` (`id` BIGINT NOT NULL, `a` BIGINT NOT NULL, `b` BIGINT NOT NULL, PRIMARY KEY (`id`), UNIQUE (`a`, `b`), UNIQUE USING BTREE (`a`))"; got[0].SQL != want {
		t.Errorf("got  %s\nwant %s", got[0].SQL, want)
	}
	desc, err := ct.Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Index{{Columns: []string{"a", "b"}, Unique: true}, {Columns: []string{"a"}, Unique: true}}
	if len(desc.Indexes) != 2 || desc.Indexes[0].Name != "" || desc.Indexes[1].Name != "" ||
		len(desc.Indexes[0].Columns) != 2 || desc.Indexes[1].Columns[0] != "a" || !desc.Indexes[0].Unique || !desc.Indexes[1].Unique {
		t.Errorf("described %+v, want %+v", desc.Indexes, want)
	}
}
