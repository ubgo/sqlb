package enginetest

import (
	"context"
	"slices"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	driversqlite "github.com/ubgo/sqlb/contrib/driver-sqlite"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The catalog layer's end-to-end task: a library that owns a table checks, at
// boot, that the live table has the shape its own declaration describes.

var (
	catWidgets = sqlb.Table{Name: "cat_widgets", Alias: "w"}
	catID      = sqlb.Col[int64](catWidgets, "id")
	catSerial  = sqlb.Col[string](catWidgets, "serial")
	catStatus  = sqlb.Col[string](catWidgets, "status")
	catNote    = sqlb.Col[*string](catWidgets, "note")
)

// TestTask_ReadALiveTablesShape installs a table from its declaration, reads
// the live table back with catalog.Read, and compares it with the table's own
// description the way a boot check does: every described column present with
// its nullability and its default by meaning, the same primary key, and every
// described index there with its columns and uniqueness. Then the live table
// drifts, a column's default changed by hand, and the same comparison finds
// it.
func TestTask_ReadALiveTablesShape(t *testing.T) {
	ctx := context.Background()
	db, err := driversqlite.Memory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := sqliteddl.CreateTable(catWidgets).
		Columns([]ddl.ColumnSpec{ddl.Column(catID), ddl.Column(catSerial), ddl.Column(catStatus).Default("new"), ddl.Column(catNote)}).
		Clause(sqliteddl.PrimaryKey(catID)).
		Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: "cat_widgets_serial"}, catWidgets).Unique().OnColumns(catSerial))
	s, err := q.Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := runScript(ctx, db, s); err != nil {
		t.Fatal(err)
	}
	declared, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	// drift is what a boot check reports: the description against the live
	// table, one line per difference.
	drift := func() []string {
		snap, err := catalog.Read(ctx, db, sqlite.Dialect{}, []string{catalog.Key(declared.Schema, declared.Name)})
		if err != nil {
			t.Fatal(err)
		}
		live, ok := snap.Tables[declared.Name]
		if !ok {
			return []string{"the table is not in the database"}
		}
		var out []string
		for _, c := range declared.Columns {
			i := indexOfColumn(live.Columns, c.Name)
			if i < 0 {
				out = append(out, c.Name+" is missing")
				continue
			}
			got := live.Columns[i]
			if got.Nullable != c.Nullable {
				out = append(out, c.Name+" nullability differs")
			}
			if catalog.CompareDefault(c, got.Default) != catalog.DefaultsEqual {
				out = append(out, c.Name+" default differs")
			}
		}
		if !slices.Equal(live.PrimaryKey, declared.PrimaryKey) {
			out = append(out, "primary key differs")
		}
		for _, ix := range declared.Indexes {
			if !hasIndex(live.Indexes, ix) {
				out = append(out, "index "+ix.Name+" differs")
			}
		}
		return out
	}
	if d := drift(); len(d) != 0 {
		t.Fatalf("a table just installed from its declaration drifts: %v", d)
	}
	// SQLite cannot alter a default in place; a hand-made table under the
	// same name, with another default, is the drift a person would make.
	for _, stmt := range []string{
		`ALTER TABLE cat_widgets RENAME TO cat_widgets_old`,
		`CREATE TABLE cat_widgets (id INTEGER PRIMARY KEY, serial TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'old', note TEXT)`,
		`CREATE UNIQUE INDEX cat_widgets_serial_2 ON cat_widgets (serial)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if d := drift(); len(d) != 2 || d[0] != "status default differs" || d[1] != "index cat_widgets_serial differs" {
		t.Fatalf("drift found %v, want the default and the index's name", d)
	}
}

func indexOfColumn(cols []catalog.Column, name string) int {
	for i, c := range cols {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// hasIndex reports whether the live indexes hold one of the same name,
// columns and uniqueness.
func hasIndex(live []schema.Index, want schema.Index) bool {
	for _, ix := range live {
		if ix.Name == want.Name && ix.Unique == want.Unique && slices.Equal(ix.Columns, want.Columns) {
			return true
		}
	}
	return false
}
