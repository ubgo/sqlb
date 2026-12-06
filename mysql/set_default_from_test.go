package mysql_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

// TestSetDefaultFrom_WritesTheDefinitionsOwnText pins that SetDefaultFrom
// writes the default as CREATE TABLE writes it after DEFAULT: a negative
// number and a quoted string bare, an expression in its one pair of
// parentheses, a JSON default as ('<json>'); and refuses a definition with no
// default and a nil one.
func TestSetDefaultFrom_WritesTheDefinitionsOwnText(t *testing.T) {
	for _, c := range []struct {
		spec ddl.ColumnSpec
		want string
	}{
		{ddl.Column(hits).Default(-5), "ALTER TABLE `items` ALTER COLUMN `hits` SET DEFAULT -5"},
		{ddl.Column(sku).Default("it's"), "ALTER TABLE `items` ALTER COLUMN `sku` SET DEFAULT 'it''s'"},
		{ddl.Column(sku).DefaultExpr(sqlb.Lower(sqlb.Literal[string]("'X'"))), "ALTER TABLE `items` ALTER COLUMN `sku` SET DEFAULT (lower('X'))"},
		{ddl.Column(doc).As(ddl.Portable[json.RawMessage](schema.TypeJSON)).Default(json.RawMessage(`{"a":1}`)), "ALTER TABLE `items` ALTER COLUMN `doc` SET DEFAULT ('{\"a\":1}')"},
	} {
		s, err := mysql.AlterTable(items).Clause(mysql.SetDefaultFrom(c.spec)).Build()
		if err != nil {
			t.Fatal(err)
		}
		if len(s) != 1 || s[0].SQL != c.want {
			t.Errorf("got %v\nwant %s", s, c.want)
		}
	}
	if _, err := mysql.AlterTable(items).Clause(mysql.SetDefaultFrom(ddl.Column(hits))).Build(); !errors.Is(err, ddl.ErrNoDefault) {
		t.Errorf("a definition with no default: %v, want ErrNoDefault", err)
	}
	if _, err := mysql.AlterTable(items).Clause(mysql.SetDefaultFrom(nil)).Build(); !errors.Is(err, ddl.ErrZeroValue) {
		t.Errorf("a nil definition: %v, want ErrZeroValue", err)
	}
}
