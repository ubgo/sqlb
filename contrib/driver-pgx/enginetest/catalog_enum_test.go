package enginetest

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

type catMood string

// TestCatalog_PostgresReadsEnumsAndTheirColumns reads native enums back from
// the server: their labels in the type's own order after an ADD VALUE
// BEFORE, which Postgres keeps as a fractional sort order rather than at the
// end; a type of another kind named by its kind; a name the database lacks
// left out; and each enum-typed column's TypeSchema, which is what lets
// CompareType call the "cat_status" a pg.Enum column declares the cat_status
// format_type prints, in the default schema and in a schema of its own.
func TestCatalog_PostgresReadsEnumsAndTheirColumns(t *testing.T) {
	ctx := context.Background()
	status := pg.Enum[catMood]{Name: "cat_status"}
	mood := pg.Enum[catMood]{Schema: "cat_enum", Name: "cat_mood"}
	tbl := sqlb.Table{Name: "cat_enum_people"}
	stCol, moodCol, noteCol := sqlb.Col[catMood](tbl, "status"), sqlb.Col[catMood](tbl, "mood"), sqlb.Col[string](tbl, "note")
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx, `CREATE SCHEMA cat_enum`, `CREATE DOMAIN cat_enum_money AS numeric(10,2)`)
		runB(t, tx, pg.CreateEnum(status, "new", "paid"))
		runB(t, tx, pg.CreateEnum(mood, "calm"))
		exec(t, tx, `ALTER TYPE cat_status ADD VALUE 'held' BEFORE 'paid'`)
		runB(t, tx, pg.CreateTable(tbl).Column(ddl.Column(stCol).As(status), ddl.Column(moodCol).As(mood), ddl.Column(noteCol)))

		got, err := catalog.Enums(ctx, tx, postgres.Dialect{}, []string{"cat_status", "cat_enum.cat_mood", "cat_enum_money", "cat_enum_gone"})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]catalog.Enum{
			"cat_status":        {Schema: "public", Kind: catalog.KindEnum, Labels: []string{"new", "held", "paid"}},
			"cat_enum.cat_mood": {Schema: "cat_enum", Kind: catalog.KindEnum, Labels: []string{"calm"}},
			"cat_enum_money":    {Schema: "public", Kind: "domain"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Enums = %+v\nwant %+v", got, want)
		}

		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cat_enum_people"})
		if err != nil {
			t.Fatal(err)
		}
		live := map[string]catalog.Column{}
		for _, c := range snap.Tables["cat_enum_people"].Columns {
			live[c.Name] = c
		}
		for name, wantSchema := range map[string]string{"status": "public", "mood": "cat_enum", "note": ""} {
			if got := live[name].TypeSchema; got != wantSchema {
				t.Errorf("%s: TypeSchema %q, want %q", name, got, wantSchema)
			}
		}
		desc, err := pg.CreateTable(tbl).Column(ddl.Column(stCol).As(status), ddl.Column(moodCol).As(mood), ddl.Column(noteCol)).Describe()
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range desc.Columns {
			if v := catalog.CompareType(render.DialectPostgres, c, live[c.Name]); v != catalog.TypeSame {
				t.Errorf("%s declared %q, live %q in %q: %v, want TypeSame", c.Name, c.Raw, live[c.Name].ColumnType, live[c.Name].TypeSchema, v)
			}
		}
		other := schema.Column{Name: "status", Raw: `"cat_enum"."cat_status"`}
		if v := catalog.CompareType(render.DialectPostgres, other, live["status"]); v != catalog.TypeDiffers {
			t.Errorf("a type of that name in another schema: %v, want TypeDiffers", v)
		}
	})
}
