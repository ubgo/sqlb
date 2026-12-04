package enginetest

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	driversqlite "github.com/ubgo/sqlb/contrib/driver-sqlite"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/sqlite"
)

var (
	tiWidgets = sqlb.Table{Name: "ti_widgets", Alias: "w"}
	tiID      = sqlb.Col[int64](tiWidgets, "id")
	tiOrg     = sqlb.Col[string](tiWidgets, "org")
	tiSerial  = sqlb.Col[string](tiWidgets, "serial")
)

// tiTable is the table the three fixes are written for: its columns from a
// slice, its keys as plain columns, and its indexes carried by the table.
func tiTable(t sqlb.Table, id, org, serial ddl.ColumnRef, cols []ddl.ColumnSpec) *sqlite.CreateTableReady {
	return sqlite.CreateTable(t).IfNotExists().Columns(cols).Clause(sqlite.PrimaryKey(id)).Index(
		sqlite.CreateIndex(sqlite.Index{Name: "ti_widgets_serial"}, t).Unique().OnColumns(serial),
		sqlite.CreateIndex(sqlite.Index{Name: "ti_widgets_org_serial"}, t).OnColumns(org, serial),
	)
}

// TestTask_CreateATableWithItsIndexesOnSQLite runs the table carrying its
// indexes twice, as a library does on every boot, proves the unique index is
// enforced, and reads the indexes back from the catalogue against the
// table's own description.
func TestTask_CreateATableWithItsIndexesOnSQLite(t *testing.T) {
	ctx := context.Background()
	db, err := driversqlite.Memory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := tiTable(tiWidgets, tiID, tiOrg, tiSerial, []ddl.ColumnSpec{ddl.Column(tiID), ddl.Column(tiOrg), ddl.Column(tiSerial)})
	for boot := 0; boot < 2; boot++ {
		s, err := q.Build()
		if err != nil {
			t.Fatal(err)
		}
		if err := runScript(ctx, db, s); err != nil {
			t.Fatalf("boot %d: %v", boot, err)
		}
	}
	for i, serial := range []string{"a-1", "a-1"} {
		ins, err := sqlite.Insert(tiWidgets).Row(sqlb.Set(tiID, int64(i+1)), sqlb.Set(tiOrg, "acme"), sqlb.Set(tiSerial, serial)).Build()
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.ExecContext(ctx, ins.SQL, ins.Args...)
		if i == 0 && err != nil {
			t.Fatal(err)
		}
		if i == 1 && (err == nil || !strings.Contains(err.Error(), "UNIQUE")) {
			t.Fatalf("the carried unique index did not refuse a duplicate: %v", err)
		}
	}
	d, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	rows, err := db.QueryContext(ctx, `SELECT il.name, il."unique", group_concat(ii.name, ',') FROM pragma_index_list('ti_widgets') il JOIN pragma_index_info(il.name) ii WHERE il.origin = 'c' GROUP BY il.name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, cols string
		var unique bool
		if err := rows.Scan(&name, &unique, &cols); err != nil {
			t.Fatal(err)
		}
		got[name] = cols + map[bool]string{true: " unique", false: ""}[unique]
	}
	want := map[string]string{}
	for _, ix := range d.Indexes {
		want[ix.Name] = strings.Join(ix.Columns, ",") + map[bool]string{true: " unique", false: ""}[ix.Unique]
	}
	if len(want) != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("catalogue %v\ndescribed %v", got, want)
	}
}

// TestTask_RebuildATableWithItsIndexesOnSQLite rebuilds the table into a
// definition carrying indexes of the same names as the old table's, which
// only works because the rebuild creates them after the old table is dropped,
// and checks they end up on the renamed table.
func TestTask_RebuildATableWithItsIndexesOnSQLite(t *testing.T) {
	ctx := context.Background()
	db, err := driversqlite.Memory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := tiTable(tiWidgets, tiID, tiOrg, tiSerial, []ddl.ColumnSpec{ddl.Column(tiID), ddl.Column(tiOrg), ddl.Column(tiSerial)}).Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := runScript(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO ti_widgets (id, org, serial) VALUES (1, 'acme', 'a-1')`); err != nil {
		t.Fatal(err)
	}
	next := sqlb.Table{Name: "ti_widgets_next"}
	nID, nOrg, nSerial := sqlb.Col[int64](next, "id"), sqlb.Col[string](next, "org"), sqlb.Col[string](next, "serial")
	def := sqlite.CreateTable(next).Columns([]ddl.ColumnSpec{ddl.Column(nID), ddl.Column(nOrg), ddl.Column(nSerial)}).Clause(sqlite.PrimaryKey(nID)).Index(
		sqlite.CreateIndex(sqlite.Index{Name: "ti_widgets_serial"}, next).Unique().OnColumns(nSerial),
		sqlite.CreateIndex(sqlite.Index{Name: "ti_widgets_org_serial"}, next).OnColumns(nOrg, nSerial),
	)
	rb, err := sqlite.Rebuild(tiWidgets).Into(def).Copy(sqlite.CopyAs(nID, tiID), sqlite.CopyAs(nOrg, tiOrg), sqlite.CopyAs(nSerial, tiSerial)).Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := runScript(ctx, db, rb); err != nil {
		t.Fatal(err)
	}
	var objs string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(name || '@' || tbl_name, ',') FROM (SELECT name, tbl_name FROM sqlite_schema WHERE type = 'index' AND sql IS NOT NULL ORDER BY name)`).Scan(&objs); err != nil {
		t.Fatal(err)
	}
	if objs != "ti_widgets_org_serial@ti_widgets,ti_widgets_serial@ti_widgets" {
		t.Fatalf("indexes after the rebuild: %s", objs)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO ti_widgets (id, org, serial) VALUES (2, 'acme', 'a-1')`); err == nil {
		t.Fatal("the rebuilt unique index did not refuse a duplicate")
	}
}
