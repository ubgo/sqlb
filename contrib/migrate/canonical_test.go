package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The canonical encoding is written into every database's ledger and can
// never change once released, so these tests pin it byte for byte and hold
// the encoder to every field of the schema types it reads.
//
// The fixtures live in testdata/canonical:
//
//   - v1-frozen.txt is frozenDefinition encoded. It may never change: a
//     failure there is a change to the format, which needs a new version.
//   - v1-full.txt is fullDefinition encoded. A PR that encodes a new schema
//     field sets it in fullDefinition and adds its lines here; it never
//     changes or removes a line, which
//     TestCanonicalEncoding_FullKeepsEveryFrozenLine enforces.
//   - v1-minimal.txt is minimalDefinition encoded: zero values, unnamed
//     objects, empty lists.

// The pinned checksums. checksumFrozen may never change.
const (
	checksumFrozen  = "d1:d5cf583559b290991f3b46f09c7519567e5d55b1799eb46a97f80bdf4a813e4c"
	checksumFull    = "d1:168ab577f167be9d714ef61552e2e5fdf63778585fffcf5674de7dae760f56bd"
	checksumMinimal = "d1:a21c07a4ede6042b99395977c501cf7cbc2e43d0dd0569bc258ec0e821edf4a0"
)

// frozenDefinition uses every field the version 1 encoder writes, with
// values that need escaping, tables and objects declared out of order, and
// unnamed indexes and foreign keys. It may never change.
func frozenDefinition() []schema.Table {
	return []schema.Table{
		{
			Name: "orders", Schema: "app", Alias: "o",
			Comment: "One order per checkout.\nNever deleted.",
			Columns: []schema.Column{
				{Name: "total", Type: schema.TypeDecimal, Default: "0"},
				{Name: "id", Type: schema.TypeUUID},
				{Name: "widget_id", Type: schema.TypeBigInt, Nullable: true},
				{Name: "note", Raw: "varchar(80)", Nullable: true, Default: "'n/a'", Comment: "Shown as \"note\" in the café\t\\"},
				{Name: "created_at", Type: schema.TypeTimestamp, Default: "now()"},
			},
			PrimaryKey: []string{"id"},
			Indexes: []schema.Index{
				{Name: "orders_recent", Columns: []string{"created_at", "id"}, Orders: []schema.KeyOrder{{Direction: schema.Descending, Nulls: schema.NullsLast}, {}}, Where: "note IS NOT NULL"},
				{Columns: []string{"widget_id"}},
				{Name: "orders_note_key", Columns: []string{"note"}, Unique: true},
				{Columns: []string{"total"}, Unique: true, Orders: []schema.KeyOrder{{Direction: schema.Ascending, Nulls: schema.NullsFirst}}},
			},
			ForeignKeys: []schema.ForeignKey{
				{Name: "orders_widget_fk", Columns: []string{"widget_id"}, RefTable: "widgets", RefColumns: []string{"id"}, OnDelete: schema.SetNull, OnUpdate: schema.Cascade},
			},
		},
		{
			Name: "widgets", Alias: "w",
			Comment: "Things for sale.",
			Columns: []schema.Column{
				{Name: "name", Type: schema.TypeText, Comment: "Unique per parent."},
				{Name: "id", Type: schema.TypeBigInt},
				{Name: "parent_id", Type: schema.TypeBigInt, Nullable: true},
				{Name: "flags", Type: schema.TypeJSON, Default: "('{}')"},
			},
			PrimaryKey: []string{"id"},
			Indexes: []schema.Index{
				{Name: "widgets_parent_name_key", Columns: []string{"parent_id", "name"}, Unique: true},
			},
			ForeignKeys: []schema.ForeignKey{
				{Columns: []string{"parent_id"}, RefTable: "widgets", RefColumns: []string{"id"}, OnDelete: schema.Restrict},
				{Columns: []string{"id", "name"}, RefTable: "app.catalogue", RefColumns: []string{"widget_id", "label"}, OnDelete: schema.NoAction, OnUpdate: schema.SetDefault},
			},
		},
		{
			Name: "audit", Schema: "app",
			Columns: []schema.Column{
				{Name: "at", Type: schema.TypeDate},
				{Name: "payload", Type: schema.TypeBytes},
				{Name: "seen", Type: schema.TypeBool},
				{Name: "n", Type: schema.TypeInt},
				{Name: "score", Type: schema.TypeFloat},
			},
		},
	}
}

// fullDefinition uses every field the encoder writes today. It starts equal
// to frozenDefinition; a PR that encodes a new schema field sets it here and
// adds its lines to v1-full.txt, leaving frozenDefinition alone.
//
// Added with the fields for checks, identities, generated columns, collations
// and engine indexes: an identity of each kind, a stored and a virtual
// generated column, a collation, a check on two tables and an engine index;
// then a table's default charset and collation (MySQL's table options); then
// the collations an index key and a primary key's part state of their own;
// then a unique index that counts NULL as a value (NULLS NOT DISTINCT);
// then a collation qualified by its schema, which the state records so a
// versioned plan can tell a respelling from a change; then an index's method,
// included columns and operator classes; then the settings of a table and its
// objects.
func fullDefinition() []schema.Table {
	tables := frozenDefinition()
	for i := range tables {
		t := &tables[i]
		switch t.Name {
		case "widgets":
			setColumn(t, "id", func(c *schema.Column) { c.Identity = schema.IdentityAlways })
			setColumn(t, "name", func(c *schema.Column) { c.Collation = "C" })
			t.Charset, t.Collation = "utf8mb4", "utf8mb4_bin"
			t.Checks = []schema.Check{{Name: "widgets_name_ok", Expr: `"name" <> ''`}}
			t.EngineIndexes = []schema.EngineIndexRef{{Name: "widgets_name_trgm"}}
			t.PrimaryKeyCollations = []string{"BINARY"}
			t.Indexes[0].Collations = []string{"", "NOCASE"}
			t.Indexes[0].Method, t.Indexes[0].Include = "gist", []string{"flags"}
			t.Indexes[0].OpClasses = []schema.OpClass{{}, {Name: "gist_trgm_ops"}}
			t.Settings = []schema.Setting{
				{Of: schema.SettingOfIndex, Object: "widgets_name_trgm", Name: schema.SettingKey + " 1", Value: `lower("name")`},
				{Of: schema.SettingOfColumn, Object: "flags", Name: schema.SettingStorage, Value: "EXTERNAL"},
				{Name: schema.SettingPersistence, Value: "UNLOGGED"},
				{Of: schema.SettingOfPrimaryKey, Name: schema.SettingStorageParameter + " fillfactor", Value: "70"},
				// What an object that states none has is written by none.
				{Name: schema.SettingAccessMethod, Value: "heap", Default: true},
			}
		case "audit":
			setColumn(t, "n", func(c *schema.Column) { c.Identity = schema.IdentityByDefault })
			setColumn(t, "score", func(c *schema.Column) { c.Generated = schema.Generated{Expr: `("n" * 2)`, Stored: true} })
			setColumn(t, "seen", func(c *schema.Column) { c.Generated = schema.Generated{Expr: `("n" > 0)`} })
		case "orders":
			setColumn(t, "note", func(c *schema.Column) { c.Collation, c.CollationSchema = "app.ci.v1", "app" })
			t.Checks = []schema.Check{{Name: "orders_total_ok", Expr: `"total" >= 0`}, {Name: "orders_note_ok", Expr: `"note" <> E'a\b'`}}
			for j := range t.Indexes {
				if t.Indexes[j].Name == "orders_note_key" {
					t.Indexes[j].NullsNotDistinct = true
				}
			}
		}
	}
	return tables
}

// setColumn applies f to the column of t named name.
func setColumn(t *schema.Table, name string, f func(*schema.Column)) {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			f(&t.Columns[i])
			return
		}
	}
	panic("fullDefinition: no column " + name)
}

// minimalDefinition is the zero-value case: one column with only a name and
// a type, an empty primary key list, and an unnamed index and foreign key
// carrying only what they cannot do without, the index with its keys in the
// default order stated.
func minimalDefinition() []schema.Table {
	return []schema.Table{{
		Name:        "widgets",
		Columns:     []schema.Column{{Name: "id", Type: schema.TypeBigInt}},
		PrimaryKey:  []string{},
		Indexes:     []schema.Index{{Columns: []string{"id"}, Orders: []schema.KeyOrder{{}}}},
		ForeignKeys: []schema.ForeignKey{{Columns: []string{"id"}, RefTable: "widgets", RefColumns: []string{"id"}}},
	}}
}

func TestCanonicalEncoding_IsByteForByte(t *testing.T) {
	cases := []struct {
		fixture string
		tables  []schema.Table
		sum     string
	}{
		{"v1-frozen", frozenDefinition(), checksumFrozen},
		{"v1-full", fullDefinition(), checksumFull},
		{"v1-minimal", minimalDefinition(), checksumMinimal},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			want := readFixture(t, c.fixture)
			got := mustEncode(t, postgres.Dialect{}, c.tables)
			if got != want {
				t.Fatalf("encoding differs from testdata/canonical/%s.txt\n--- got\n%s--- want\n%s", c.fixture, got, want)
			}
			if sum := checksumD1(got); sum != c.sum {
				t.Fatalf("checksum = %s, want %s", sum, c.sum)
			}
		})
	}
}

// TestCanonicalEncoding_FullKeepsEveryFrozenLine holds v1-full to growing by
// added lines only: every line of v1-frozen is in it, in the same order.
func TestCanonicalEncoding_FullKeepsEveryFrozenLine(t *testing.T) {
	if missing := notSubsequence(lines(readFixture(t, "v1-frozen")), lines(readFixture(t, "v1-full"))); missing != "" {
		t.Fatalf("v1-full.txt lost or moved a v1-frozen line: %s", missing)
	}
}

// TestCanonicalEncoding_IsTheSameInAnyDeclarationOrder encodes the full
// definition 100 times, its tables, columns, indexes and foreign keys
// shuffled each time, and requires the same bytes every time.
func TestCanonicalEncoding_IsTheSameInAnyDeclarationOrder(t *testing.T) {
	want := mustEncode(t, postgres.Dialect{}, fullDefinition())
	r := rand.New(rand.NewPCG(1, 2))
	for run := range 100 {
		tables := fullDefinition()
		shuffle(r, tables)
		for i := range tables {
			shuffle(r, tables[i].Columns)
			shuffle(r, tables[i].Indexes)
			shuffle(r, tables[i].ForeignKeys)
			shuffle(r, tables[i].Checks)
			shuffle(r, tables[i].EngineIndexes)
			shuffle(r, tables[i].Settings)
		}
		if got := mustEncode(t, postgres.Dialect{}, tables); got != want {
			t.Fatalf("run %d: the encoding depends on declaration order\n--- got\n%s--- want\n%s", run, got, want)
		}
	}
}

// canonicalField is one field of a schema type and how the version 1
// encoding treats it.
type canonicalField struct {
	// how is "line" for a field written as a line of its own, "path" for a
	// name written as a path segment, "value" for a field written inside
	// another field's value, or "skipped".
	how string
	// wire is the field word of a "line" field.
	wire string
	// reason says why a "skipped" field is not encoded.
	reason string
}

// canonicalFields lists every field of the five schema types the encoder
// reads. TestCanonicalEncoding_CoversEveryField fails on a field missing from
// it, so a field schema gains is a decision, never an omission.
var canonicalFields = map[reflect.Type]map[string]canonicalField{
	reflect.TypeFor[schema.Table](): {
		"Name":                 {how: "path"},
		"Schema":               {how: "path"},
		"Alias":                {how: "skipped", reason: "it names the table in queries and is not part of what the database holds"},
		"Columns":              {how: "line", wire: "column"},
		"PrimaryKey":           {how: "line", wire: "primary_key"},
		"PrimaryKeyCollations": {how: "line", wire: "primary_key_collations"},
		"Indexes":              {how: "line", wire: "index"},
		"ForeignKeys":          {how: "line", wire: "foreign_key"},
		"Comment":              {how: "line", wire: "comment"},
		"Charset":              {how: "line", wire: "charset"},
		"Collation":            {how: "line", wire: "collation"},
		"Checks":               {how: "line", wire: "check"},
		"EngineIndexes":        {how: "line", wire: "engine_index"},
		"Settings":             {how: "line", wire: "setting"},
	},
	reflect.TypeFor[schema.Setting](): {
		"Of":      {how: "value"},
		"Object":  {how: "value"},
		"Name":    {how: "value"},
		"Value":   {how: "value"},
		"Default": {how: "value"},
	},
	reflect.TypeFor[schema.Column](): {
		"Name":            {how: "path"},
		"Type":            {how: "line", wire: "type"},
		"Nullable":        {how: "line", wire: "nullable"},
		"Default":         {how: "line", wire: "default"},
		"Raw":             {how: "line", wire: "raw"},
		"Comment":         {how: "line", wire: "comment"},
		"Identity":        {how: "line", wire: "identity"},
		"Generated":       {how: "line", wire: "generated"},
		"Collation":       {how: "line", wire: "collation"},
		"CollationSchema": {how: "line", wire: "collation_schema"},
	},
	reflect.TypeFor[schema.Generated](): {
		"Expr":   {how: "value"},
		"Stored": {how: "value"},
	},
	reflect.TypeFor[schema.Check](): {
		"Name": {how: "path"},
		"Expr": {how: "line", wire: "expr"},
	},
	reflect.TypeFor[schema.EngineIndexRef](): {
		"Name": {how: "path"},
	},
	reflect.TypeFor[schema.Index](): {
		"Name":             {how: "path"},
		"Columns":          {how: "line", wire: "columns"},
		"Unique":           {how: "line", wire: "unique"},
		"Orders":           {how: "line", wire: "orders"},
		"Collations":       {how: "line", wire: "collations"},
		"Where":            {how: "line", wire: "where"},
		"NullsNotDistinct": {how: "line", wire: "nulls_not_distinct"},
		"Method":           {how: "line", wire: "method"},
		"Include":          {how: "line", wire: "include"},
		"OpClasses":        {how: "line", wire: "operator_classes"},
	},
	reflect.TypeFor[schema.OpClass](): {
		"Name":    {how: "value"},
		"Default": {how: "skipped", reason: "the catalogue alone sets it, of the class a database's index has"},
	},
	reflect.TypeFor[schema.KeyOrder](): {
		"Direction": {how: "value"},
		"Nulls":     {how: "value"},
	},
	reflect.TypeFor[schema.ForeignKey](): {
		"Name":       {how: "path"},
		"Columns":    {how: "line", wire: "columns"},
		"RefTable":   {how: "line", wire: "ref_table"},
		"RefColumns": {how: "line", wire: "ref_columns"},
		"OnDelete":   {how: "line", wire: "on_delete"},
		"OnUpdate":   {how: "line", wire: "on_update"},
	},
}

// kindWords maps the kind word of a path segment to the schema type it names,
// and the table's own lines to schema.Table.
var kindWords = map[string]reflect.Type{
	"table":        reflect.TypeFor[schema.Table](),
	"column":       reflect.TypeFor[schema.Column](),
	"index":        reflect.TypeFor[schema.Index](),
	"foreign_key":  reflect.TypeFor[schema.ForeignKey](),
	"check":        reflect.TypeFor[schema.Check](),
	"engine_index": reflect.TypeFor[schema.EngineIndexRef](),
}

// TestCanonicalEncoding_CoversEveryField reflects over the five schema types
// and fails on a field the list above does not place. Each placement is then
// held to what it claims against the full definition: an encoded field moves
// the encoding when it is zeroed everywhere, and a skipped one does not move
// it when it is set.
func TestCanonicalEncoding_CoversEveryField(t *testing.T) {
	full := mustEncode(t, postgres.Dialect{}, fullDefinition())
	for typ, fields := range canonicalFields {
		for i := range typ.NumField() {
			f := typ.Field(i)
			if _, ok := fields[f.Name]; !ok {
				t.Errorf("%s.%s is neither encoded nor listed as skipped with a reason in canonicalFields", typ, f.Name)
			}
		}
		for name, cf := range fields {
			if _, ok := typ.FieldByName(name); !ok {
				t.Errorf("canonicalFields lists %s.%s, which the type does not have", typ, name)
				continue
			}
			switch cf.how {
			case "skipped":
				if cf.reason == "" {
					t.Errorf("%s.%s is skipped without a reason", typ, name)
				}
				tables := fullDefinition()
				eachField(&tables, typ, name, setProbe(t))
				if got := mustEncode(t, postgres.Dialect{}, tables); got != full {
					t.Errorf("%s.%s is listed as skipped, but setting it changes the encoding", typ, name)
				}
			case "path":
				// A name zeroed everywhere would make names collide, which
				// is refused, so every name that is set is changed instead.
				tables := fullDefinition()
				eachField(&tables, typ, name, func(v reflect.Value) {
					if v.String() != "" {
						v.SetString(v.String() + "_renamed")
					}
				})
				if got := mustEncode(t, postgres.Dialect{}, tables); got == full {
					t.Errorf("%s.%s is listed as a path segment, but changing it leaves the encoding as it was", typ, name)
				}
			case "line", "value":
				tables := fullDefinition()
				eachField(&tables, typ, name, func(v reflect.Value) { v.SetZero() })
				if got := mustEncode(t, postgres.Dialect{}, tables); got == full {
					t.Errorf("%s.%s is listed as encoded, but zeroing it everywhere leaves the encoding as it was: the encoder does not write it, or fullDefinition does not set it", typ, name)
				}
			default:
				t.Errorf("%s.%s has an unknown placement %q", typ, name, cf.how)
			}
		}
	}
}

// TestCanonicalEncoding_AZeroFieldKeepsTheChecksum proves the rule that lets
// schema grow: a field left at its zero value writes nothing and changes no
// other line. For every field written as a line, the full definition with
// that field zeroed everywhere encodes exactly as the full encoding with that
// field's lines removed, so a field schema adds later, while zero, leaves
// every existing encoding and checksum as it was.
//
// Its definition names every object. Zeroing an existing field of an unnamed
// object can renumber it, because unnamed objects are sorted by their lines;
// a new field left zero adds no line, so it never can.
func TestCanonicalEncoding_AZeroFieldKeepsTheChecksum(t *testing.T) {
	full := lines(mustEncode(t, postgres.Dialect{}, namedDefinition()))
	for typ, fields := range canonicalFields {
		for name, cf := range fields {
			if cf.how != "line" {
				continue
			}
			var want []string
			for _, l := range full {
				if owner, field, ok := lineField(l); ok && (owner == typ && field == cf.wire || isInside(l, typ, cf.wire)) {
					continue
				}
				want = append(want, l)
			}
			tables := namedDefinition()
			eachField(&tables, typ, name, func(v reflect.Value) { v.SetZero() })
			got := lines(mustEncode(t, postgres.Dialect{}, tables))
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("zeroing %s.%s did not just remove its lines\n--- got\n%s\n--- want\n%s", typ, name, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		}
	}
}

// TestCanonicalEncoding_UnnamedObjectsNeverMerge pins the case a plain sort
// by name would get wrong: two unnamed foreign keys, one with only columns
// and one with only a referenced table, would otherwise write the same lines
// as one foreign key with both.
func TestCanonicalEncoding_UnnamedObjectsNeverMerge(t *testing.T) {
	table := func(fks ...schema.ForeignKey) []schema.Table {
		return []schema.Table{{Name: "widgets", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}, ForeignKeys: fks}}
	}
	two := mustEncode(t, postgres.Dialect{}, table(schema.ForeignKey{Columns: []string{"id"}}, schema.ForeignKey{RefTable: "orders"}))
	one := mustEncode(t, postgres.Dialect{}, table(schema.ForeignKey{Columns: []string{"id"}, RefTable: "orders"}))
	if two == one {
		t.Fatalf("two unnamed foreign keys encode as one:\n%s", two)
	}
}

// TestCanonicalEncoding_RefusesWhatItCannotTellApart pins every refusal: a
// dialect with no engine name, and two tables, columns, indexes, foreign
// keys, checks or engine indexes of one name.
func TestCanonicalEncoding_RefusesWhatItCannotTellApart(t *testing.T) {
	col := []schema.Column{{Name: "id", Type: schema.TypeBigInt}}
	cases := map[string][]schema.Table{
		"table":        {{Name: "widgets", Schema: "app", Columns: col}, {Name: "widgets", Schema: "app", Columns: col}},
		"column":       {{Name: "widgets", Columns: append(col, col...)}},
		"index":        {{Name: "widgets", Columns: col, Indexes: []schema.Index{{Name: "ix", Columns: []string{"id"}}, {Name: "ix", Unique: true}}}},
		"foreign_key":  {{Name: "widgets", Columns: col, ForeignKeys: []schema.ForeignKey{{Name: "fk", RefTable: "a"}, {Name: "fk", RefTable: "b"}}}},
		"check":        {{Name: "widgets", Columns: col, Checks: []schema.Check{{Name: "ck", Expr: "a"}, {Name: "ck", Expr: "b"}}}},
		"engine_index": {{Name: "widgets", Columns: col, EngineIndexes: []schema.EngineIndexRef{{Name: "ix"}, {Name: "ix"}}}},
	}
	for name, tables := range cases {
		if _, err := canonicalEncoding(postgres.Dialect{}, tables, hints{}); !errors.Is(err, errAmbiguousDefinition) {
			t.Errorf("two of one %s: err = %v, want errAmbiguousDefinition", name, err)
		}
	}
	if _, err := canonicalEncoding(unnamedDialect{}, minimalDefinition(), hints{}); !errors.Is(err, errNoEngineName) {
		t.Errorf("a dialect with no name: err = %v, want errNoEngineName", err)
	}
	// The same names in different schemas are different tables.
	if _, err := canonicalEncoding(postgres.Dialect{}, []schema.Table{{Name: "widgets", Columns: col}, {Name: "widgets", Schema: "app", Columns: col}}, hints{}); err != nil {
		t.Errorf("one name in two schemas: %v", err)
	}
}

// TestCanonicalEncoding_NamesTheEngine pins that the engine is in the header
// and nowhere else: the same tables for another engine differ in that one
// line, and so in their checksum.
func TestCanonicalEncoding_NamesTheEngine(t *testing.T) {
	pg := mustEncode(t, postgres.Dialect{}, minimalDefinition())
	lite := mustEncode(t, sqlite.Dialect{}, minimalDefinition())
	if want := strings.Replace(pg, "engine \"postgres\"\n", "engine \"sqlite\"\n", 1); lite != want {
		t.Fatalf("the engines' encodings differ beyond the engine line\n--- sqlite\n%s--- want\n%s", lite, want)
	}
	if checksumD1(pg) == checksumD1(lite) {
		t.Fatal("two engines share a checksum")
	}
}

func TestChecksumD1_IsThePrefixedSHA256OfTheEncoding(t *testing.T) {
	enc := mustEncode(t, postgres.Dialect{}, minimalDefinition())
	sum := sha256.Sum256([]byte(enc))
	if got, want := checksumD1(enc), "d1:"+hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("checksumD1 = %s, want %s", got, want)
	}
}

// unnamedDialect is a dialect that does not name its engine.
type unnamedDialect struct{}

func (unnamedDialect) Placeholder(n int) string       { return "$" + strconv.Itoa(n) }
func (unnamedDialect) QuoteIdent(ident string) string { return render.Quote(ident, '"') }

// namedDefinition is fullDefinition with a name on every unnamed index and
// foreign key.
func namedDefinition() []schema.Table {
	tables := fullDefinition()
	for i := range tables {
		for j := range tables[i].Indexes {
			if tables[i].Indexes[j].Name == "" {
				tables[i].Indexes[j].Name = "unnamed_index_" + strconv.Itoa(j)
			}
		}
		for j := range tables[i].ForeignKeys {
			if tables[i].ForeignKeys[j].Name == "" {
				tables[i].ForeignKeys[j].Name = "unnamed_fk_" + strconv.Itoa(j)
			}
		}
	}
	return tables
}

func mustEncode(t *testing.T, d render.Dialect, tables []schema.Table) string {
	t.Helper()
	enc, err := canonicalEncoding(d, tables, hints{})
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "canonical", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lines(s string) []string { return strings.Split(strings.TrimSuffix(s, "\n"), "\n") }

// notSubsequence returns the first line of sub that is not found, in order,
// in full, or "" when every line is.
func notSubsequence(sub, full []string) string {
	i := 0
	for _, l := range sub {
		for i < len(full) && full[i] != l {
			i++
		}
		if i == len(full) {
			return l
		}
		i++
	}
	return ""
}

func shuffle[T any](r *rand.Rand, s []T) {
	r.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
}

// lineField parses a line's path and returns the schema type of its last
// segment and its field word. A segment's name is a quoted string or #n.
func lineField(l string) (reflect.Type, string, bool) {
	var owner reflect.Type
	rest := l
	for {
		word, after, ok := strings.Cut(rest, " ")
		if !ok {
			return nil, "", false
		}
		typ, isKind := kindWords[word]
		if word != "schema" && !isKind {
			return owner, word, owner != nil
		}
		var name string
		if strings.HasPrefix(after, "#") {
			name, _, _ = strings.Cut(after, " ")
		} else {
			q, err := strconv.QuotedPrefix(after)
			if err != nil {
				return nil, "", false
			}
			name = q
		}
		rest = strings.TrimPrefix(after[len(name):], " ")
		if isKind {
			owner = typ
		}
	}
}

// isInside reports whether a line belongs to an object written under the
// field: every line of a column when the field is a table's columns.
func isInside(l string, typ reflect.Type, wire string) bool {
	if typ != reflect.TypeFor[schema.Table]() {
		return false
	}
	owner, _, ok := lineField(l)
	return ok && kindWords[wire] == owner
}

// eachField calls f on the named field of every value of type typ inside
// tables, which must be a pointer so the field can be set.
func eachField(tables *[]schema.Table, typ reflect.Type, name string, f func(reflect.Value)) {
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i))
			}
		case reflect.Struct:
			for i := range v.NumField() {
				walk(v.Field(i))
			}
			if v.Type() == typ {
				f(v.FieldByName(name))
			}
		}
	}
	walk(reflect.ValueOf(tables).Elem())
}

// setProbe sets a skipped field to a value no fixture uses.
func setProbe(t *testing.T) func(reflect.Value) {
	return func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			v.SetString("probe")
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Slice:
			if v.Type().Elem().Kind() != reflect.String {
				t.Fatalf("no probe value for a slice of %s field; add one", v.Type().Elem().Kind())
			}
			v.Set(reflect.ValueOf([]string{"probe"}))
		default:
			t.Fatalf("no probe value for a %s field; add one", v.Kind())
		}
	}
}
