package catalog_test

import (
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestWidening_SQLiteKeepsAnAffinity holds SQLite's widening table to its
// rule: two spellings of one affinity widen, through a rebuild; another
// affinity, or the same spelling, does not.
func TestWidening_SQLiteKeepsAnAffinity(t *testing.T) {
	cases := []struct {
		declared, live string
		want           catalog.TypeWidening
	}{
		{"BIGINT", "integer", catalog.WidensWithRewrite},
		{"TEXT", "varchar(20)", catalog.WidensWithRewrite},
		{"DOUBLE", "real", catalog.WidensWithRewrite},
		{"INTEGER", "integer", catalog.NotWidening},
		{"INTEGER", "text", catalog.NotWidening},
		{"TEXT", "integer", catalog.NotWidening},
		{"REAL", "integer", catalog.NotWidening},
		{"BLOB", "text", catalog.NotWidening},
	}
	for _, c := range cases {
		got := catalog.Widening(render.DialectSQLite, schema.Column{Name: "c", Raw: c.declared}, catalog.Column{Name: "c", Type: c.live})
		if got != c.want {
			t.Errorf("%s over a live %s: %v, want %v", c.declared, c.live, got, c.want)
		}
	}
	for decl, want := range map[string]string{"BIGINT": "INTEGER", "varchar(9)": "TEXT", "": "BLOB", "float": "REAL", "decimal(5,2)": "NUMERIC", "CHARINT": "INTEGER"} {
		if got := catalog.SQLiteAffinity(decl); got != want {
			t.Errorf("SQLiteAffinity(%q) = %s, want %s", decl, got, want)
		}
	}
}
