package catalog_test

import (
	"testing"

	"github.com/ubgo/sqlb/catalog"
)

// TestSameCollation_ComparesInOneForm pins engine fact 4 without a server: a
// declaration names a collation bare or qualified, Postgres reports it
// qualified with whether search_path finds it by its bare name, and MySQL
// reports a name with no schema whose case does not matter. A bare name
// with a dot in it, a libc collation's, is never split.
func TestSameCollation_ComparesInOneForm(t *testing.T) {
	visible := catalog.Column{Collation: "public.widgets_ci", CollationVisible: true}
	hidden := catalog.Column{Collation: "shop.widgets_ci"}
	libc := catalog.Column{Collation: "pg_catalog.en_US.utf8", CollationVisible: true}
	mysqlBin := catalog.Column{Collation: "utf8mb4_bin"}
	for _, c := range []struct {
		declared string
		live     catalog.Column
		want     bool
	}{
		{"", hidden, true},                   // a definition stating none is not judged
		{"widgets_ci", visible, true},        // bare, and search_path finds it
		{"public.widgets_ci", visible, true}, // qualified, the same collation
		{"widgets_ci", hidden, false},        // bare, but search_path finds another one or none
		{"shop.widgets_ci", hidden, true},    // qualified, not on the path
		{"other.widgets_ci", visible, false}, // another schema's collation of the same name
		{"Widgets_CI", visible, false},       // Postgres names are case-sensitive
		{"en_US.utf8", libc, true},           // a bare name holding a dot
		{"pg_catalog.en_US.utf8", libc, true},
		{"en_US", libc, false},
		{"UTF8MB4_BIN", mysqlBin, true}, // MySQL names are not case-sensitive
		{"utf8mb4_0900_ai_ci", mysqlBin, false},
		{"C", catalog.Column{}, false}, // a column that takes no collation
	} {
		if got := catalog.SameCollation(c.declared, c.live); got != c.want {
			t.Errorf("SameCollation(%q, %+v) = %v, want %v", c.declared, c.live, got, c.want)
		}
	}
}
