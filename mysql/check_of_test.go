package mysql_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
)

// TestCheckOf_AddsAPortableCheckToAnExistingTable renders a check declared
// for every engine, through ddl.Check and ddl.OneOf, as MySQL's ADD
// CONSTRAINT and drops one by the name it was declared with; the clause
// writes what CREATE TABLE writes for the same constraint. A nil constraint
// is ddl.ErrZeroValue and an empty OneOf fails with its own error.
func TestCheckOf_AddsAPortableCheckToAnExistingTable(t *testing.T) {
	known := ddl.OneOf(mysql.TableConstraint{Table: items, Name: "items_sku_known"}, sku, "a", "b")
	positive := ddl.Check(mysql.TableConstraint{Table: items, Name: "items_hits_positive"}, sqlb.Greater(hits, 0))
	s, err := mysql.AlterTable(items).Clause(mysql.DropCheck(mysql.TableConstraint{Table: items, Name: "items_sku_known"}),
		mysql.AddConstraint(mysql.CheckOf(known)), mysql.AddConstraint(mysql.CheckOf(positive))).Build()
	if err != nil {
		t.Fatal(err)
	}
	want := "ALTER TABLE `items` DROP CHECK `items_sku_known`, ADD CONSTRAINT `items_sku_known` CHECK (`sku` IN ('a', 'b')), ADD CONSTRAINT `items_hits_positive` CHECK (`hits` > 0)"
	if got := strings.Join(s.SQL(), "; "); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	created, err := mysql.CreateTable(items).Column(ddl.Column(sku)).Constraint(known).Build()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(created[0].SQL, "CONSTRAINT `items_sku_known` CHECK (`sku` IN ('a', 'b'))") {
		t.Errorf("CREATE TABLE writes the check otherwise: %s", created[0].SQL)
	}
	if _, err := mysql.AlterTable(items).Clause(mysql.AddConstraint(mysql.CheckOf(nil))).Build(); !errors.Is(err, ddl.ErrZeroValue) {
		t.Errorf("nil: got %v, want ErrZeroValue", err)
	}
	empty := ddl.OneOf(mysql.TableConstraint{Table: items, Name: "items_sku_known"}, sku)
	if _, err := mysql.AlterTable(items).Clause(mysql.AddConstraint(mysql.CheckOf(empty))).Build(); !errors.Is(err, ddl.ErrEmptyOneOf) {
		t.Errorf("empty OneOf: got %v, want ErrEmptyOneOf", err)
	}
}
