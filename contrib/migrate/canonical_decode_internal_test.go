package migrate

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/schema"
)

// TestCanonicalDecode_RoundTripsEveryField decodes the encoding of each
// pinned definition and encodes the result again, requiring the same bytes.
// TestCanonicalEncoding_CoversEveryField holds the encoder to every field of
// the schema types, so a field the decoder does not read back changes the
// second encoding and fails here; the full definition sets every field.
func TestCanonicalDecode_RoundTripsEveryField(t *testing.T) {
	for name, tables := range map[string][]schema.Table{"frozen": frozenDefinition(), "full": fullDefinition(), "minimal": minimalDefinition()} {
		t.Run(name, func(t *testing.T) {
			enc := mustEncode(t, postgres.Dialect{}, tables)
			got, err := decodeEncoding(enc)
			if err != nil {
				t.Fatal(err)
			}
			if got.engine != "postgres" {
				t.Fatalf("engine %q, want postgres", got.engine)
			}
			if again := mustEncode(t, postgres.Dialect{}, got.tables); again != enc {
				t.Fatalf("decoded and encoded again:\n%s\nwant:\n%s", again, enc)
			}
		})
	}
}

// TestCanonicalDecode_KeepsUnnamedObjectsApart decodes two unnamed indexes and
// a named index called "#1" as three indexes, the unnamed ones with no name.
func TestCanonicalDecode_KeepsUnnamedObjectsApart(t *testing.T) {
	tables := []schema.Table{{Name: "w", Columns: []schema.Column{{Name: "a", Type: schema.TypeInt}, {Name: "b", Type: schema.TypeInt}}, Indexes: []schema.Index{
		{Columns: []string{"a"}}, {Columns: []string{"b"}}, {Name: "#1", Columns: []string{"a", "b"}},
	}}}
	got, err := decodeEncoding(mustEncode(t, postgres.Dialect{}, tables))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ix := range got.tables[0].Indexes {
		names = append(names, ix.Name+":"+strings.Join(ix.Columns, ","))
	}
	slices.Sort(names)
	if want := []string{"#1:a,b", ":a", ":b"}; !slices.Equal(names, want) {
		t.Fatalf("indexes %v, want %v", names, want)
	}
}

// TestCanonicalDecode_ReadsPastHintsAndStatements decodes the hints and
// statements fixtures: a retired object is not declared, so it is absent; a
// renamed one is present under its new name; statement and step lines name
// no table.
func TestCanonicalDecode_ReadsPastHintsAndStatements(t *testing.T) {
	got, err := decodeEncoding(readFixture(t, "v1-hints"))
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for _, tb := range got.tables {
		tables = append(tables, tb.Schema+"."+tb.Name)
		if tb.Name == "orders" {
			if _, ok := tb.Column("legacy"); ok {
				t.Fatal("the retired column legacy was decoded as declared")
			}
			if _, ok := tb.Column("title"); !ok {
				t.Fatal("the renamed column title is missing")
			}
		}
	}
	for _, retired := range []string{".audit", ".zz_old", "app.order_notes"} {
		if slices.Contains(tables, retired) {
			t.Fatalf("the retired table %s was decoded as declared: %v", retired, tables)
		}
	}
	if _, err := decodeEncoding(readFixture(t, "v1-statements")); err != nil {
		t.Fatal(err)
	}
}

// TestCanonicalDecode_SeparatesExtendedTables decodes a table the owner
// extends into extends, not tables.
func TestCanonicalDecode_SeparatesExtendedTables(t *testing.T) {
	own := []schema.Table{{Name: "plugin_things", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}, PrimaryKey: []string{"id"}}}
	ext := schema.Table{Name: "users", Columns: []schema.Column{{Name: "two_factor", Type: schema.TypeBool, Default: "false"}}}
	enc, err := canonicalEncoding(postgres.Dialect{}, own, hints{}, ext)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeEncoding(enc)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.tables) != 1 || got.tables[0].Name != "plugin_things" || len(got.extends) != 1 || got.extends[0].Name != "users" {
		t.Fatalf("tables %+v extends %+v", got.tables, got.extends)
	}
	again, err := canonicalEncoding(postgres.Dialect{}, got.tables, hints{}, got.extends...)
	if err != nil || again != enc {
		t.Fatalf("encoded again %q (%v), want %q", again, err, enc)
	}
}

// TestCanonicalDecode_RefusesWhatItCannotRead names the line of a field the
// decoder does not know and refuses an encoding of another format.
func TestCanonicalDecode_RefusesWhatItCannotRead(t *testing.T) {
	for _, text := range []string{
		"sqlb-def 2\nengine \"postgres\"\n",
		"sqlb-def 1\nengine \"postgres\"\ntable \"w\" colour \"red\"\n",
		"sqlb-def 1\nengine \"postgres\"\ntable \"w\" column \"a\" shape \"round\"\n",
		"sqlb-def 1\nengine \"postgres\"\ntable \"w\" primary_key \"id\"\n",
	} {
		if _, err := decodeEncoding(text); !errors.Is(err, errUndecodable) {
			t.Fatalf("%q: %v, want errUndecodable", text, err)
		}
	}
}

// TestCanonicalDecode_ReadsEnums decodes an owner's enum lines, in a schema
// and not, with their labels in order, and encodes them back to the same
// lines.
func TestCanonicalDecode_ReadsEnums(t *testing.T) {
	enums := "enum \"state\" labels [\"draft\" \"live\"]\nschema \"app\" enum \"kind\" labels [\"a\"]\n"
	got, err := decodeEncoding(canonicalHeader + "\nengine \"postgres\"\n" + enums + "table \"w\" column \"id\" type \"bigint\"\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Enum{{Name: "state", Labels: []string{"draft", "live"}}, {Schema: "app", Name: "kind", Labels: []string{"a"}}}
	if !reflect.DeepEqual(got.enums, want) || len(got.tables) != 1 {
		t.Fatalf("enums %+v tables %+v", got.enums, got.tables)
	}
	again, err := enumsEncoding(got.enums)
	if err != nil {
		t.Fatal(err)
	}
	sorted := "schema \"app\" enum \"kind\" labels [\"a\"]\nenum \"state\" labels [\"draft\" \"live\"]\n"
	if again != sorted && again != enums {
		t.Fatalf("encoded again:\n%s", again)
	}
}

// TestCanonicalDecode_RefusesAnUnbracketedValue refuses a list, a braced
// value and key orders missing either delimiter.
func TestCanonicalDecode_RefusesAnUnbracketedValue(t *testing.T) {
	for _, v := range []string{`"a"]`, `["a"`} {
		if _, err := decodeList(v); err == nil {
			t.Errorf("decodeList(%s) accepted it", v)
		}
		if _, err := decodeOrders(v); err == nil {
			t.Errorf("decodeOrders(%s) accepted it", v)
		}
	}
	for _, v := range []string{`expr "x"}`, `{expr "x"`} {
		if _, err := decodeBraced(v); err == nil {
			t.Errorf("decodeBraced(%s) accepted it", v)
		}
	}
}
