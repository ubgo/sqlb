package schema_test

import (
	"strings"
	"testing"

	"github.com/ubgo/sqlb/schema"
)

// TestTable_ValidateReportsTheStructuralProblemsToo extends the one-sitting
// rule to the problems a declaration has before its columns are looked at: a
// table with no name, a table with no columns, a column with no name, an index
// over no columns, a foreign key naming no table, and a foreign key naming a
// column of its own table that does not exist. Each is reported in the same
// pass, so a declaration written by hand is corrected once rather than six
// times, and each has its own sentence, so the report says which one it found.
func TestTable_ValidateReportsTheStructuralProblemsToo(t *testing.T) {
	err := schema.Table{
		Columns: []schema.Column{{Type: schema.TypeText}},
		Indexes: []schema.Index{{Name: "empty"}},
		ForeignKeys: []schema.ForeignKey{
			{Name: "nowhere", Columns: []string{"missing"}, RefColumns: []string{"id"}},
		},
	}.Validate()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		"table has no name",
		"has a column with no name",
		`index "empty"`,
		"names no columns",
		`foreign key "nowhere"`,
		"names no referenced table",
		`names column "missing" that the table does not declare`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the report does not mention %q:\n%v", want, err)
		}
	}
	// A table with no columns at all is the other half: the case above has one
	// column, so it cannot say this.
	empty := schema.Table{Name: "empty"}.Validate()
	if empty == nil || !strings.Contains(empty.Error(), "declares no columns") {
		t.Errorf("a table with no columns: got %v", empty)
	}
}

// TestCol_DoesNotCheckWhatItCannotKnow pins the two Go types Col accepts
// without checking. An interface target, `any` among them, has no concrete
// type to compare, so the caller has opted out and the type table is not
// consulted; and a column declared with a portable type this package does not
// constrain has no list of Go types to check against. Both must be accepted:
// refusing them would make Raw and an untyped scan target unusable, and both
// are documented escape hatches.
func TestCol_DoesNotCheckWhatItCannotKnow(t *testing.T) {
	// An interface target against a column whose type does constrain.
	text := schema.Table{Name: "t", Columns: []schema.Column{{Name: "c", Type: schema.TypeText}}}
	if _, err := schema.Col[any](text, "c"); err != nil {
		t.Errorf("an interface target must be accepted: %v", err)
	}
	// A concrete target against a portable type with no Go types listed. A
	// dialect package may declare one this module's table does not cover.
	exotic := schema.Table{Name: "t", Columns: []schema.Column{{Name: "c", Type: schema.Type("citext")}}}
	if _, err := schema.Col[int64](exotic, "c"); err != nil {
		t.Errorf("an unconstrained column type must be accepted: %v", err)
	}
	// The control: a type that is constrained still refuses the wrong target,
	// so the two acceptances above are about the absence of a rule rather than
	// about a check that never runs.
	if _, err := schema.Col[int64](text, "c"); err == nil {
		t.Error("a text column accepted an int64 target")
	}
}

// TestSet_ZeroValueTakesItsFirstTables pins that a Set declared rather than
// made by New is usable: Add creates its maps on the first call. A migration
// runner holds a Set as a field, and a zero value that panicked on the first
// contribution would make `var s schema.Set` a trap with no compiler warning.
func TestSet_ZeroValueTakesItsFirstTables(t *testing.T) {
	var s schema.Set
	if err := s.Add("first", schema.Table{Name: "a", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("second", schema.Table{Name: "b", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tbl := range s.Tables() {
		names = append(names, tbl.Name)
	}
	if strings.Join(names, " ") != "a b" {
		t.Fatalf("got %v, want a b", names)
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
}

// TestSet_ValidateNamesTheOwnerOfABrokenTable pins that a Set's report says
// who contributed the table that is wrong. A Set exists because no contributor
// can see the others, so "column has neither Type nor Raw" without an owner
// sends every team to read every declaration.
func TestSet_ValidateNamesTheOwnerOfABrokenTable(t *testing.T) {
	var s schema.Set
	if err := s.Add("ubgo/auth", schema.Table{Name: "broken", Columns: []schema.Column{{Name: "id"}}}); err != nil {
		t.Fatal(err)
	}
	err := s.Validate()
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "ubgo/auth") {
		t.Errorf("the report must name the owner, got %v", err)
	}
	if !strings.Contains(err.Error(), "neither Type nor Raw") {
		t.Errorf("the report must carry the table's own error, got %v", err)
	}
}

// TestSet_AReferenceToAColumnTheOtherTableDoesNotDeclare pins the other half
// of the cross-table check. A foreign key naming a table nobody contributed is
// ErrMissingTable; one naming a table that exists and a column it does not
// declare is the mistake that survives a rename, and it is caught here rather
// than by the server halfway through a migration.
func TestSet_AReferenceToAColumnTheOtherTableDoesNotDeclare(t *testing.T) {
	var s schema.Set
	err := s.Add("app",
		schema.Table{Name: "invoice", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}},
		schema.Table{
			Name:    "line",
			Columns: []schema.Column{{Name: "invoice_id", Type: schema.TypeBigInt}},
			ForeignKeys: []schema.ForeignKey{{
				Name: "line_invoice_fk", Columns: []string{"invoice_id"},
				RefTable: "invoice", RefColumns: []string{"invoice_number"},
			}},
		})
	if err != nil {
		t.Fatal(err)
	}
	got := s.Validate()
	if got == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"line_invoice_fk", "invoice.invoice_number", "not declared"} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("the report does not mention %q:\n%v", want, got)
		}
	}
}

// TestIndex_ValidateChecksOrders pins the checks on an index's key orders:
// one per column when stated, and only the directions and NULLS placements
// the package defines. An index that states none is valid, as it always was.
func TestIndex_ValidateChecksOrders(t *testing.T) {
	base := schema.Table{Name: "runs", Columns: []schema.Column{{Name: "a", Type: schema.TypeInt}, {Name: "b", Type: schema.TypeInt}}}
	ok := base
	ok.Indexes = []schema.Index{
		{Name: "plain", Columns: []string{"a", "b"}},
		{Name: "ordered", Columns: []string{"a", "b"}, Orders: []schema.KeyOrder{{}, {Direction: schema.Descending, Nulls: schema.NullsLast}}, Where: "b IS NULL"},
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid orders refused: %v", err)
	}
	bad := base
	bad.Indexes = []schema.Index{
		{Name: "short", Columns: []string{"a", "b"}, Orders: []schema.KeyOrder{{}}},
		{Name: "odd", Columns: []string{"a"}, Orders: []schema.KeyOrder{{Direction: "UP", Nulls: "NULLS SOMEWHERE"}}},
	}
	err := bad.Validate()
	for _, want := range []string{`index "short" on "runs" has 2 columns but 1 key orders`, `unknown direction "UP"`, `unknown nulls order "NULLS SOMEWHERE"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the report does not mention %q: %v", want, err)
		}
	}
}

// TestIndex_ValidateChecksItsFacts pins the checks on what an index states
// beside its keys: included columns the table has, one operator class per
// key, and neither without the method that says they are stated.
func TestIndex_ValidateChecksItsFacts(t *testing.T) {
	base := schema.Table{Name: "runs", Columns: []schema.Column{{Name: "a", Type: schema.TypeInt}, {Name: "b", Type: schema.TypeInt}}}
	ok := base
	ok.Indexes = []schema.Index{{Name: "covering", Columns: []string{"a"}, Method: "btree", Include: []string{"b"}, OpClasses: []schema.OpClass{{Name: "int4_ops"}}}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid facts refused: %v", err)
	}
	bad := base
	bad.Indexes = []schema.Index{
		{Name: "short", Columns: []string{"a", "b"}, Method: "btree", OpClasses: []schema.OpClass{{}}},
		{Name: "stray", Columns: []string{"a"}, Method: "btree", Include: []string{"c"}},
		{Name: "silent", Columns: []string{"a"}, Include: []string{"b"}},
	}
	err := bad.Validate()
	for _, want := range []string{`index "short" on "runs" has 2 columns but 1 operator classes`, `index "stray" on "runs" includes column "c"`, `index "silent" on "runs" states included columns or operator classes but no method`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the report does not mention %q: %v", want, err)
		}
	}
}

// TestTable_ValidateChecksTheValueSourcesAndChecks pins what Validate says
// about the fields a CREATE TABLE's description gained for checks, identity,
// generated columns and engine indexes: every problem in one pass, each in its
// own sentence, and a table using each field correctly is valid, so a zero
// value of every new field changes nothing for a table that never set it.
func TestTable_ValidateChecksTheValueSourcesAndChecks(t *testing.T) {
	err := schema.Table{
		Name: "t",
		Columns: []schema.Column{
			{Name: "a", Type: schema.TypeBigInt, Identity: "SOMETIMES"},
			{Name: "b", Type: schema.TypeBigInt, Generated: schema.Generated{Stored: true}},
			{Name: "c", Type: schema.TypeBigInt, Identity: schema.IdentityAlways, Generated: schema.Generated{Expr: `"a" + 1`}},
			{Name: "d", Type: schema.TypeBigInt, Default: "0", Generated: schema.Generated{Expr: `"a" + 1`, Stored: true}},
			{Name: "e", Type: schema.TypeBigInt, Default: "0", Identity: schema.IdentityByDefault},
		},
		Indexes:       []schema.Index{{Name: "t_a", Columns: []string{"a"}}},
		Checks:        []schema.Check{{Expr: `"a" > 0`}, {Name: "t_pos", Expr: `"a" > 0`}, {Name: "t_pos", Expr: `"b" > 0`}, {Name: "t_empty"}},
		EngineIndexes: []schema.EngineIndexRef{{}, {Name: "t_a"}, {Name: "t_fts"}, {Name: "t_fts"}},
	}.Validate()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		`column t.a has an unknown identity kind "SOMETIMES"`,
		"column t.b is a stored generated column with no expression",
		"column t.c is both an identity and generated",
		"column t.d has a default and a generated value",
		"column t.e has a default and a generated value",
		`table "t" has a check with no name`,
		`table "t" declares check "t_pos" twice`,
		`check "t_empty" on "t" has no expression`,
		`table "t" has an engine index with no name`,
		`table "t" declares index "t_a" twice`,
		`table "t" declares index "t_fts" twice`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the report does not mention %q:\n%v", want, err)
		}
	}
	if n := strings.Count(err.Error(), "\n") + 1; n != 11 {
		t.Errorf("want exactly 11 problems, got %d:\n%v", n, err)
	}

	valid := schema.Table{
		Name: "t",
		Columns: []schema.Column{
			{Name: "id", Type: schema.TypeBigInt, Identity: schema.IdentityAlways},
			{Name: "n", Type: schema.TypeBigInt, Identity: schema.IdentityByDefault},
			{Name: "seq", Type: schema.TypeBigInt, Identity: schema.IdentitySerial},
			{Name: "twice", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: `"n" * 2`, Stored: true}},
			{Name: "thrice", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: `"n" * 3`}},
			{Name: "name", Type: schema.TypeText, Collation: "C"},
		},
		Checks:        []schema.Check{{Name: "t_n", Expr: `"n" > 0`}},
		EngineIndexes: []schema.EngineIndexRef{{Name: "t_name_lower"}},
	}
	if err := valid.Validate(); err != nil {
		t.Errorf("a table using every new field correctly: %v", err)
	}
}
