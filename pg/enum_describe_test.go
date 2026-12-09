package pg_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

// TestCreateEnum_DescribesTheTypeItCreates pins that the description is the
// statement's own type and labels, in their order, so a migration compares a
// database with the one declaration.
func TestCreateEnum_DescribesTheTypeItCreates(t *testing.T) {
	got, err := pg.CreateEnum(oStatusType, oActive, oBanned, oSuspended).Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := schema.Enum{Schema: "auth", Name: "user_status", Labels: []string{"active", "banned", "suspended"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Describe = %+v, want %+v", got, want)
	}
	if _, err := (&pg.CreateEnumStatement[oStatus]{}).Describe(); !errors.Is(err, pg.ErrEmptyName) {
		t.Fatalf("a zero statement described with %v, want ErrEmptyName, as Build fails", err)
	}
	if _, err := (&pg.CreateEnumStatement[oStatus]{}).Build(); !errors.Is(err, pg.ErrEmptyName) {
		t.Fatalf("a zero statement built with %v; Describe must fail where Build does", err)
	}
}

// TestPostgresTypes_RefuseAnotherEngine pins that every Postgres type value a
// column can be declared with fails its spelling under SQLite and MySQL, so
// a CREATE TABLE there fails at Build instead of writing a type name the
// engine reads as something else (SQLite takes any word as a type).
func TestPostgresTypes_RefuseAnotherEngine(t *testing.T) {
	type spelled interface {
		Spelling(sqlb.Dialect) (string, error)
	}
	types := map[string]spelled{
		"Enum":      pg.Enum[oStatus]{Name: "e"},
		"RangeType": pg.RangeType[int64]{Name: "r"},
		"BaseType":  pg.BaseType[string]{Name: "b"},
		"Domain":    pg.Domain[string]{Name: "d"},
		"Composite": pg.Composite[string]{Name: "c"},
	}
	for name, ty := range types {
		if _, err := ty.Spelling(pg.Dialect{}); err != nil {
			t.Errorf("%s under Postgres: %v", name, err)
		}
		for _, d := range []sqlb.Dialect{sqlite.Dialect{}, mysql.Dialect{}} {
			if _, err := ty.Spelling(d); !errors.Is(err, sqlb.ErrUnsupportedDialect) {
				t.Errorf("%s under %s: %v, want ErrUnsupportedDialect", name, sqlb.DialectName(d), err)
			}
		}
	}
	_, err := sqlite.CreateTable(tUsers).Columns([]ddl.ColumnSpec{ddl.Column(oStatCol).As(oStatusType)}).Build()
	if !errors.Is(err, sqlb.ErrUnsupportedDialect) {
		t.Fatalf("a SQLite CREATE TABLE with a Postgres enum column built with %v, want ErrUnsupportedDialect", err)
	}
}
