package enginetest

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

var (
	tiWidgets = sqlb.Table{Name: "ti_widgets", Alias: "w"}
	tiID      = sqlb.Col[int64](tiWidgets, "id")
	tiOrg     = sqlb.Col[string](tiWidgets, "org")
	tiSerial  = sqlb.Col[string](tiWidgets, "serial")
	tiMadeAt  = sqlb.Col[int64](tiWidgets, "made_at")
)

// tiTable is the table the three fixes are written for: its columns from a
// slice, its keys as plain columns, and its indexes carried by the table.
func tiTable() *pg.CreateTableReady {
	cols := []ddl.ColumnSpec{ddl.Column(tiID), ddl.Column(tiOrg), ddl.Column(tiSerial), ddl.Column(tiMadeAt)}
	return pg.CreateTable(tiWidgets).IfNotExists().Columns(cols).Clause(pg.PrimaryKey(tiID)).Index(
		pg.CreateIndex(pg.Index{Name: "ti_widgets_serial"}, tiWidgets).Unique().OnColumns(tiSerial),
		pg.CreateIndex(pg.Index{Name: "ti_widgets_org_made"}, tiWidgets).On(pg.IndexKey(tiOrg), pg.IndexKey(tiMadeAt).Desc()),
		pg.CreateIndex(pg.Index{Name: "ti_widgets_lower_org"}, tiWidgets).On(pg.IndexExpr(sqlb.Lower(tiOrg))),
	)
}

// TestTask_CreateATableWithItsIndexesOnPostgres runs the table carrying its
// indexes twice in one transaction, as a library does on every boot, proves
// the unique index is enforced, and reads the indexes back from pg_indexes
// against the table's description, the expression index included in the
// catalogue and named in the description's EngineIndexes rather than its
// Indexes.
func TestTask_CreateATableWithItsIndexesOnPostgres(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		ctx := context.Background()
		for boot := 0; boot < 2; boot++ {
			s, err := tiTable().Build()
			runTx(t, tx, s, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ti_widgets VALUES (1, 'acme', 'a-1', 1)`); err != nil {
			t.Fatal(err)
		}
		if !failsAt(t, tx, `INSERT INTO ti_widgets VALUES (2, 'acme', 'a-1', 2)`) {
			t.Fatal("the carried unique index did not refuse a duplicate")
		}
		d, err := tiTable().Describe()
		if err != nil {
			t.Fatal(err)
		}
		var described []string
		for _, ix := range d.Indexes {
			described = append(described, ix.Name)
		}
		if !reflect.DeepEqual(described, []string{"ti_widgets_serial", "ti_widgets_org_made"}) {
			t.Fatalf("described %v", described)
		}
		if len(d.EngineIndexes) != 1 || d.EngineIndexes[0].Name != "ti_widgets_lower_org" {
			t.Fatalf("engine indexes %+v", d.EngineIndexes)
		}
		rows, err := tx.QueryContext(ctx, `SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'ti_widgets' AND indexname <> 'ti_widgets_pkey' ORDER BY indexname`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		got := map[string]string{}
		for rows.Next() {
			var name, def string
			if err := rows.Scan(&name, &def); err != nil {
				t.Fatal(err)
			}
			i := strings.Index(def, "USING")
			if i < 0 {
				t.Fatalf("index %s: definition %q has no USING", name, def)
			}
			got[name] = def[i:]
		}
		want := map[string]string{
			"ti_widgets_serial":    "USING btree (serial)",
			"ti_widgets_org_made":  "USING btree (org, made_at DESC)",
			"ti_widgets_lower_org": "USING btree (lower(org))",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("catalogue %v\nwant      %v", got, want)
		}
	})
}
