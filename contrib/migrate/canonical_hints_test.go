package migrate

import (
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

// A contribution's rename and retirement hints are part of its state, so
// their lines are pinned byte for byte like the tables' (v1-hints.txt), and
// held to the same rules: any order gives the same bytes, an owner with no
// hints writes none, and a hint the encoding has no place for is refused
// rather than dropped.

// checksumHints is v1-hints.txt's checksum.
const checksumHints = "d1:dc91c5ea7ee30f08f62e087eec28bb5d7d0e40a4e3fbc80ae9f91ac864fc702d"

// hintsTables are the tables the hints are about: app.orders with a column, a
// unique constraint, a foreign key and a check to rename, and widgets.
func hintsTables() []schema.Table {
	return []schema.Table{
		{
			Name: "orders", Schema: "app",
			Columns:     []schema.Column{{Name: "id", Type: schema.TypeBigInt}, {Name: "title", Type: schema.TypeText}},
			Indexes:     []schema.Index{{Name: "orders_code_key", Columns: []string{"title"}, Unique: true}, {Name: "orders_by_title", Columns: []string{"title"}}},
			ForeignKeys: []schema.ForeignKey{{Name: "orders_widget_fk", Columns: []string{"id"}, RefTable: "widgets", RefColumns: []string{"id"}}},
			Checks:      []schema.Check{{Name: "orders_id_ok", Expr: `"id" > 0`}},
		},
		{Name: "widgets", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}},
	}
}

// hintsOfEveryKind is a rename of every kind, a column with two old names,
// a retirement of every kind, retired tables sorted before, between and
// after the declared ones, and one hint given twice.
func hintsOfEveryKind() ([]Rename, []Retirement) {
	orders := sqlb.Table{Schema: "app", Name: "orders"}
	byTitle := pg.CreateIndex(pg.Index{Schema: "app", Name: "orders_by_title"}, orders).OnColumns(sqlb.Col[string](orders, "title"))
	renames := []Rename{
		RenameTable(orders, "purchases"),
		RenameColumn(sqlb.Col[string](orders, "title"), "name"),
		RenameColumn(sqlb.Col[string](orders, "title"), "label"),
		RenameColumn(sqlb.Col[string](orders, "title"), "name"),
		RenameIndex(byTitle, "orders_title_idx"),
		RenameConstraint(ddl.TableConstraint{Table: orders, Name: "orders_widget_fk"}, "orders_widgets_fk"),
		RenameConstraint(ddl.TableConstraint{Table: orders, Name: "orders_code_key"}, "orders_code_uniq"),
		RenameConstraint(ddl.TableConstraint{Table: orders, Name: "orders_id_ok"}, "orders_id_check"),
	}
	retired := []Retirement{
		RetireTable(sqlb.Table{Schema: "app", Name: "order_notes"}),
		RetireTable(sqlb.Table{Name: "zz_old"}),
		RetireTable(sqlb.Table{Name: "audit"}),
		RetireColumn(orders, "legacy"),
		RetireColumn(orders, "a_first"),
		RetireIndex(orders, "orders_by_day"),
		RetireConstraint(ddl.TableConstraint{Table: orders, Name: "orders_old_ck"}),
		RetireColumn(orders, "legacy"),
	}
	return renames, retired
}

func TestCanonicalEncoding_HintsAtTheirObjects(t *testing.T) {
	renames, retired := hintsOfEveryKind()
	h, err := newHints(hintsTables(), renames, retired)
	if err != nil {
		t.Fatal(err)
	}
	got, err := canonicalEncoding(postgres.Dialect{}, hintsTables(), h)
	if err != nil {
		t.Fatal(err)
	}
	if want := readFixture(t, "v1-hints"); got != want {
		t.Fatalf("encoding differs from testdata/canonical/v1-hints.txt\n--- got\n%s--- want\n%s", got, want)
	}
	if sum := checksumD1(got); sum != checksumHints {
		t.Fatalf("checksum = %s, want %s", sum, checksumHints)
	}
	// The hints add lines and change none: without them the tables encode
	// to exactly the lines that are not hints.
	bare := mustEncode(t, postgres.Dialect{}, hintsTables())
	var kept []string
	for _, l := range lines(got) {
		if !strings.Contains(l, " renamed_from ") && !strings.HasSuffix(l, " retired true") {
			kept = append(kept, l)
		}
	}
	if !slices.Equal(kept, lines(bare)) {
		t.Fatalf("the hints moved a table's lines\n--- without hint lines\n%s\n--- bare\n%s", strings.Join(kept, "\n"), bare)
	}
}

// TestCanonicalEncoding_HintsInAnyOrder pins that the order hints are given
// in never moves a byte, as for tables and objects.
func TestCanonicalEncoding_HintsInAnyOrder(t *testing.T) {
	renames, retired := hintsOfEveryKind()
	want := checksumHints
	r := rand.New(rand.NewPCG(1, 2))
	for range 50 {
		shuffle(r, renames)
		shuffle(r, retired)
		c := Contribution{Owner: "acme/orders", Tables: describedAll(hintsTables()), Renames: renames, Retired: retired}
		got, err := c.StateChecksum(postgres.Dialect{})
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("hints in another order: %s, want %s", got, want)
		}
	}
}

// describedAll is a Table per description.
func describedAll(ts []schema.Table) []Table {
	out := make([]Table, len(ts))
	for i, t := range ts {
		out[i] = described{t: t}
	}
	return out
}

// TestStateChecksum_AHintIsAChange pins that adding a hint changes the
// owner's state, so it needs a new generation like any other change.
func TestStateChecksum_AHintIsAChange(t *testing.T) {
	c := Contribution{Owner: "acme/orders", Tables: describedAll(hintsTables())}
	before, err := c.StateChecksum(postgres.Dialect{})
	if err != nil {
		t.Fatal(err)
	}
	c.Retired = []Retirement{RetireColumn(sqlb.Table{Schema: "app", Name: "orders"}, "legacy")}
	after, err := c.StateChecksum(postgres.Dialect{})
	if err != nil || after == before {
		t.Fatalf("a retirement left the state %s (err %v)", after, err)
	}
}

// TestCanonicalEncoding_RefusesAHintWithNoPlace pins the encoder's own
// refusals, for a caller asking for a checksum without validating: a hint
// that resolves to no object is errBadHint, and a retired object that is
// still declared is two objects of one name.
func TestCanonicalEncoding_RefusesAHintWithNoPlace(t *testing.T) {
	orders := sqlb.Table{Schema: "app", Name: "orders"}
	bad := map[string]Contribution{
		"zero rename":         {Renames: []Rename{{}}},
		"zero retirement":     {Retired: []Retirement{{}}},
		"undeclared column":   {Renames: []Rename{RenameColumn(sqlb.Col[string](orders, "label"), "name")}},
		"undeclared table":    {Retired: []Retirement{RetireColumn(sqlb.Table{Name: "gadgets"}, "x")}},
		"retired, declared":   {Retired: []Retirement{RetireIndex(orders, "orders_by_title")}},
		"old name declared":   {Renames: []Rename{RenameTable(orders, "orders")}},
		"unknown constraint":  {Renames: []Rename{RenameConstraint(ddl.TableConstraint{Table: orders, Name: "nope"}, "x")}},
		"unnamed retirement":  {Retired: []Retirement{RetireColumn(orders, "")}},
		"rename with no from": {Renames: []Rename{RenameTable(orders, "")}},
	}
	for name, c := range bad {
		c.Owner, c.Tables = "acme/orders", describedAll(hintsTables())
		if _, err := c.StateChecksum(postgres.Dialect{}); !errors.Is(err, errBadHint) {
			t.Errorf("%s: err = %v, want errBadHint", name, err)
		}
	}
	h := hints{retired: map[string][]string{`schema "app" table "orders" column`: {"title"}}}
	if _, err := canonicalEncoding(postgres.Dialect{}, hintsTables(), h); !errors.Is(err, errAmbiguousDefinition) {
		t.Errorf("a retired column still declared: err = %v, want errAmbiguousDefinition", err)
	}
	h = hints{retiredTables: []sqlb.Table{{Name: "widgets"}}}
	if _, err := canonicalEncoding(postgres.Dialect{}, hintsTables(), h); !errors.Is(err, errAmbiguousDefinition) {
		t.Errorf("a retired table still declared: err = %v, want errAmbiguousDefinition", err)
	}
}
