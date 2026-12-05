package migrate

import (
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// TestDerivedKeyName_CutsAsPostgresDoes pins the primary key name a table
// rename looks for and renames to: <table>_pkey, the table's name cut so the
// whole fits 63 bytes, never inside a character.
func TestDerivedKeyName_CutsAsPostgresDoes(t *testing.T) {
	long := strings.Repeat("w", 60)
	accented := strings.Repeat("w", 57) + "é"
	for table, want := range map[string]string{
		"widgets": "widgets_pkey",
		long:      strings.Repeat("w", 58) + "_pkey",
		accented:  strings.Repeat("w", 57) + "_pkey",
	} {
		if got := derivedKeyName(table); got != want {
			t.Errorf("derivedKeyName(%q) = %q, want %q", table, got, want)
		}
		if len(derivedKeyName(table)) > 63 {
			t.Errorf("derivedKeyName(%q) is longer than 63 bytes", table)
		}
	}
}

// TestRecordedState_ReadThroughRenames reads a state recorded before a table
// and one of its columns were renamed through the hints: the table's paths,
// its other columns' and the renamed column's, and the column's recorded
// default, are found under the new names, and nothing is left under the old.
func TestRecordedState_ReadThroughRenames(t *testing.T) {
	gadgets := sqlb.Table{Name: "gadgets"}
	before := Contribution{Owner: "acme/widgets", Generation: 1, Tables: []Table{
		pg.CreateTable(sqlb.Table{Name: "widgets"}).Column(ddl.Column(sqlb.Col[int64](sqlb.Table{Name: "widgets"}, "id")), ddl.Column(sqlb.Col[string](sqlb.Table{Name: "widgets"}, "colour")).Default("red")),
	}}
	text, err := ownerState(pg.Dialect{}, before)
	if err != nil {
		t.Fatal(err)
	}
	prev, err := parseState(text)
	if err != nil {
		t.Fatal(err)
	}
	color := sqlb.Col[string](gadgets, "color")
	after := pg.CreateTable(gadgets).Column(ddl.Column(sqlb.Col[int64](gadgets, "id")), ddl.Column(color).Default("red"))
	o := ownedOf(t, Contribution{Owner: "acme/widgets", Generation: 2, Tables: []Table{after}, Renames: []Rename{RenameTable(gadgets, "widgets"), RenameColumn(color, "colour")}})
	h, err := newHints(descriptions(o.tables), o.c.Renames, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := prev.renamed(h)
	for _, p := range []string{`table "gadgets"`, `table "gadgets" column "id"`, `table "gadgets" column "color"`} {
		if !got.declares(p) {
			t.Errorf("%s is not declared through the renames; declared: %v", p, got.declared)
		}
	}
	for p := range got.declared {
		if strings.Contains(p, `"widgets"`) || strings.Contains(p, `"colour"`) {
			t.Errorf("%s is still under an old name", p)
		}
	}
	if d := got.defaultOf(`table "gadgets" column "color"`); d != "'red'" {
		t.Errorf("the renamed column's recorded default is %q, want 'red'", d)
	}
}
