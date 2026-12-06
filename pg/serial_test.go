package pg_test

import (
	"errors"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

// TestSerial_RendersTheWordAndDescribesWhatItMakes writes serial and
// bigserial as the column's type, and describes each column as Postgres makes
// it and catalog.Read reports it: the integer type, NOT NULL, IdentitySerial
// and no default.
func TestSerial_RendersTheWordAndDescribesWhatItMakes(t *testing.T) {
	tb := sqlb.Table{Name: "widgets"}
	id, n := sqlb.Col[int64](tb, "id"), sqlb.Col[int32](tb, "n")
	ct := pg.CreateTable(tb).Column(ddl.Column(id).As(pg.BigSerial[int64]()), ddl.Column(n).As(pg.Serial[int32]())).Clause(pg.PrimaryKey(id))
	got, err := ct.Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `CREATE TABLE "widgets" ("id" bigserial NOT NULL, "n" serial NOT NULL, PRIMARY KEY ("id"))`; got[0].SQL != want {
		t.Errorf("got  %s\nwant %s", got[0].SQL, want)
	}
	desc, err := ct.Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Column{
		{Name: "id", Type: schema.TypeBigInt, Identity: schema.IdentitySerial},
		{Name: "n", Type: schema.TypeInt, Identity: schema.IdentitySerial},
	}
	for i, c := range desc.Columns {
		if c != want[i] {
			t.Errorf("column %d described %+v, want %+v", i, c, want[i])
		}
	}
	// Nullable by definition, NOT NULL by Postgres: described as Postgres
	// makes it.
	nullable, err := ddl.Column(id).As(pg.BigSerial[int64]()).Nullable().DescribeColumn(pg.Dialect{})
	if err != nil || nullable.Nullable {
		t.Errorf("a serial declared nullable described %+v, %v; want NOT NULL", nullable, err)
	}
}

// TestSerial_RefusesADefaultAndAnotherEngine refuses a default beside a
// serial type, which is a default itself, in Build and in DescribeColumn, and
// the type on a SQLite table, which has no serial.
func TestSerial_RefusesADefaultAndAnotherEngine(t *testing.T) {
	tb := sqlb.Table{Name: "widgets"}
	id := sqlb.Col[int64](tb, "id")
	withDefault := ddl.Column(id).As(pg.BigSerial[int64]()).Default(1)
	if _, err := pg.CreateTable(tb).Column(withDefault).Build(); !errors.Is(err, ddl.ErrDefaultOnGenerated) {
		t.Errorf("a default beside bigserial built: %v", err)
	}
	if _, err := withDefault.DescribeColumn(pg.Dialect{}); !errors.Is(err, ddl.ErrDefaultOnGenerated) {
		t.Errorf("a default beside bigserial described: %v", err)
	}
	// Asked of the type itself: a SQLite statement holding it is what
	// sqlb vet reports, and the repository keeps no such statement.
	if _, err := pg.BigSerial[int64]().Spelling(sqlite.Dialect{}); !errors.Is(err, sqlb.ErrUnsupportedDialect) {
		t.Errorf("bigserial spelled for SQLite: %v", err)
	}
}
