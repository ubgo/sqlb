package migrate

import (
	"slices"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/schema"
)

// TestGenerated_ChainOrder: a column computed from one computed from another
// is dropped before it, whatever their names, and added after a column the
// table lacks.
func TestGenerated_ChainOrder(t *testing.T) {
	lt := catalog.Table{Schema: "main", Name: "w", Columns: []catalog.Column{
		{Name: "a"}, {Name: "b", Generated: schema.Generated{Expr: `upper("a")`}},
		{Name: "c", Generated: schema.Generated{Expr: "lower(b) || 'a'"}}, {Name: "d"},
	}}
	live := catalog.Snapshot{Tables: map[string]catalog.Table{"w": lt}}
	var targets []dropTarget
	for _, n := range []string{"a", "b", "c", "d"} {
		targets = append(targets, dropTarget{kind: ChangeDropColumn, table: sqlb.Table{Name: "w"}, name: n})
	}
	var got []string
	for _, d := range dropOrder(targets, live) {
		got = append(got, d.name)
	}
	if want := []string{"c", "b", "a", "d"}; !slices.Equal(got, want) {
		t.Errorf("dropped in the order %v, want %v", got, want)
	}
	desc := schema.Table{Name: "w", Columns: []schema.Column{
		{Name: "f", Generated: schema.Generated{Expr: `lower("g")`}},
		{Name: "g", Generated: schema.Generated{Expr: `lower("x")`}}, {Name: "h", Generated: schema.Generated{Expr: `lower("a") || 'x'`}}, {Name: "a"}, {Name: "x"},
	}}
	got = nil
	for _, c := range inComparedOrder(desc, lt) {
		got = append(got, c.Name)
	}
	if want := []string{"h", "a", "x", "g", "f"}; !slices.Equal(got, want) {
		t.Errorf("compared in the order %v, want %v", got, want)
	}
}

// TestGenerated_RecordedFollowsARename: the recorded expression names a
// renamed column as it is now, of its own table only.
func TestGenerated_RecordedFollowsARename(t *testing.T) {
	state := canonicalHeader + "\nengine sqlite\n" +
		`table "w" column "code" generated {expr "upper(\"name\") || 'name'" stored true}` + "\n" +
		`table "v" column "code" generated {expr "upper(\"name\")"}` + "\n"
	r, err := parseState(state)
	if err != nil {
		t.Fatal(err)
	}
	r = r.renamed(hints{objectsFrom: map[string][]string{`table "w" column "title"`: {`table "w" column "name"`}}})
	if got := r.generatedOf(`table "w" column "code"`); !sameGeneratedText(got, `upper("title") || 'name'`) {
		t.Errorf("w's expression is %q", got)
	}
	if got := r.generatedOf(`table "v" column "code"`); got != `upper("name")` {
		t.Errorf("v's expression is %q", got)
	}
	if _, err := parseState(canonicalHeader + "\nengine sqlite\ntable \"w\" column \"code\" generated {expr upper}\n"); err == nil {
		t.Error("an unreadable expression is read")
	}
}
