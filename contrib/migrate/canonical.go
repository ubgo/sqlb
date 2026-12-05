package migrate

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The canonical encoding is the text a definition's checksum is taken over.
// It is written into every database's ledger, so it can never change once
// released: a sqlb upgrade that moved one byte would make every install look
// changed. That is why it is hand-written field by field rather than derived
// by reflection or from rendered SQL, and why its format is versioned.
//
// The format, version 1:
//
//	sqlb-def 1
//	engine "postgres"
//	<path> <field> <value>
//	...
//
// A path is one or more segments, each a kind word and a name: `table
// "widgets"`, `schema "app" table "orders" column "id"`. A field is a fixed
// lower-case word. A value is a quoted string, a list of them in brackets
// (`["a" "b"]`), `true`, a braced value for a generated column
// (`{expr "(price * 2)" stored true}`), or for index key orders a list of
// braced values (`[{direction "DESC"} {}]`). Names and strings are written with
// strconv.QuoteToASCII rather than strconv.Quote: Quote leaves a printable
// non-ASCII rune as it is, and which runes are printable follows the Unicode
// tables of the Go release, so a comment holding a newly assigned character
// would encode differently after a Go upgrade. QuoteToASCII escapes every
// non-ASCII rune by its value, which no release changes.
//
// Three rules keep an encoding stable as schema grows and as a definition is
// rearranged:
//
//   - A field equal to its zero value writes no line, so a field schema adds
//     later is absent from every encoding until a definition uses it.
//   - Tables are sorted by schema then name, and columns, indexes, foreign
//     keys, checks and engine indexes by name, all by byte order, so
//     declaration order never matters.
//   - The engine is in the header (decision A4): an expression such as a
//     default or a partial-index predicate is encoded as the text Describe
//     gave, which is in the definition's own dialect.
//
// An index or foreign key may be unnamed, because an unnamed constraint is
// legal SQL and Describe reports one with an empty name. Unnamed objects of
// one kind are sorted by their own lines and written as `index #1`, `index
// #2`, so two of them never read as one object and their declaration order
// does not matter. Two tables, columns, or named indexes or foreign keys of
// one name are refused, because the encoding could not tell them apart.

// canonicalHeader is the format line every encoding starts with. A later
// format raises the number, and its checksums get a new prefix, so a recorded
// checksum is recognised as an older format rather than mistaken for a change.
const canonicalHeader = "sqlb-def 1"

// checksumPrefix marks a checksum taken over a version 1 encoding.
const checksumPrefix = "d1:"

// errNoEngineName reports a dialect that does not name its engine, whose
// definitions cannot say which engine their expressions are written for.
var errNoEngineName = errors.New("migrate: the dialect does not name its engine, so its definitions have no canonical encoding")

// errAmbiguousDefinition reports two objects of one kind with one name, which
// the canonical encoding cannot tell apart.
var errAmbiguousDefinition = errors.New("migrate: two objects of one kind share a name, so the canonical encoding cannot tell them apart")

// canonicalEncoding is the version 1 encoding of tables as the dialect's
// engine defines them. The same tables in any order give the same bytes.
func canonicalEncoding(d render.Dialect, tables []schema.Table) (string, error) {
	engine := render.DialectName(d)
	if engine == render.DialectUnknown {
		return "", errNoEngineName
	}
	sorted := slices.Clone(tables)
	slices.SortStableFunc(sorted, func(a, b schema.Table) int {
		return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name))
	})
	var e encoder
	e.raw(canonicalHeader)
	e.raw("engine " + quote(engine))
	for i, t := range sorted {
		if i > 0 && t.Schema == sorted[i-1].Schema && t.Name == sorted[i-1].Name {
			return "", fmt.Errorf("%w: %s", errAmbiguousDefinition, tablePath(t))
		}
		if err := e.table(t); err != nil {
			return "", err
		}
	}
	return e.b.String(), nil
}

// checksumD1 is the checksum of a version 1 encoding: "d1:" and the hex
// SHA-256 of its bytes.
func checksumD1(encoding string) string {
	sum := sha256.Sum256([]byte(encoding))
	return checksumPrefix + hex.EncodeToString(sum[:])
}

// table writes a table's own fields, then its columns, indexes, foreign keys,
// checks and engine indexes. Alias is not written: it names the table in
// queries and is not part of what the database holds.
func (e *encoder) table(t schema.Table) error {
	path := tablePath(t)
	e.text(path, "comment", t.Comment)
	e.list(path, "primary_key", t.PrimaryKey)
	if err := writeObjects(e, path, "column", false, t.Columns, func(c schema.Column) string { return c.Name }, writeColumn); err != nil {
		return err
	}
	if err := writeObjects(e, path, "index", true, t.Indexes, func(ix schema.Index) string { return ix.Name }, writeIndex); err != nil {
		return err
	}
	if err := writeObjects(e, path, "foreign_key", true, t.ForeignKeys, func(fk schema.ForeignKey) string { return fk.Name }, writeForeignKey); err != nil {
		return err
	}
	if err := writeObjects(e, path, "check", false, t.Checks, func(c schema.Check) string { return c.Name }, writeCheck); err != nil {
		return err
	}
	return writeObjects(e, path, "engine_index", false, t.EngineIndexes, func(ix schema.EngineIndexRef) string { return ix.Name }, writeEngineIndex)
}

// tablePath is a table's path: its schema segment when it has one, then its
// name.
func tablePath(t schema.Table) string {
	if t.Schema == "" {
		return "table " + quote(t.Name)
	}
	return "schema " + quote(t.Schema) + " table " + quote(t.Name)
}

// writeObjects writes one kind of a table's objects sorted by name, each
// under its own path segment. When unnamed is true an empty name means the
// object has none: unnamed objects come first, sorted by their own lines and
// numbered, as the format comment explains.
func writeObjects[T any](e *encoder, parent, kind string, unnamed bool, items []T, name func(T) string, write func(*encoder, string, T)) error {
	type keyed struct {
		name, lines string
		item        T
	}
	ks := make([]keyed, len(items))
	for i, it := range items {
		var lines encoder
		write(&lines, "", it)
		ks[i] = keyed{name: name(it), lines: lines.b.String(), item: it}
	}
	slices.SortStableFunc(ks, func(a, b keyed) int {
		return cmp.Or(strings.Compare(a.name, b.name), strings.Compare(a.lines, b.lines))
	})
	numbered := 0
	for i, k := range ks {
		segment := quote(k.name)
		switch {
		case unnamed && k.name == "":
			numbered++
			segment = "#" + strconv.Itoa(numbered)
		case i > 0 && k.name == ks[i-1].name:
			return fmt.Errorf("%w: %s %s %s", errAmbiguousDefinition, parent, kind, segment)
		}
		write(e, parent+" "+kind+" "+segment, k.item)
	}
	return nil
}

// writeColumn writes a column's fields. Its name is in its path.
func writeColumn(e *encoder, path string, c schema.Column) {
	e.text(path, "type", string(c.Type))
	e.flag(path, "nullable", c.Nullable)
	e.text(path, "default", c.Default)
	e.text(path, "raw", c.Raw)
	e.text(path, "comment", c.Comment)
	e.text(path, "identity", string(c.Identity))
	if c.Generated != (schema.Generated{}) {
		e.line(path, "generated", generatedValue(c.Generated))
	}
	e.text(path, "collation", c.Collation)
}

// generatedValue is a generated column's expression and storage as one
// braced value, its zero fields left out, so the two are one line and a
// column's generation is added or removed as a whole.
func generatedValue(g schema.Generated) string {
	var fields []string
	if g.Expr != "" {
		fields = append(fields, "expr "+quote(g.Expr))
	}
	if g.Stored {
		fields = append(fields, "stored true")
	}
	return "{" + strings.Join(fields, " ") + "}"
}

// writeCheck writes a check's predicate. Its name is in its path.
func writeCheck(e *encoder, path string, c schema.Check) {
	e.text(path, "expr", c.Expr)
}

// writeEngineIndex writes the one line an engine index has. It is described
// by its name alone, which is in its path, so the line says only that it is
// declared; without it the index would leave no trace in the encoding.
func writeEngineIndex(e *encoder, path string, _ schema.EngineIndexRef) {
	e.line(path, "declared", "true")
}

// writeIndex writes an index's fields. Its name is in its path. Orders is
// written whenever it is set, even when every key takes the default order,
// because a stated order is judged by a comparison and an unstated one is not.
func writeIndex(e *encoder, path string, ix schema.Index) {
	e.list(path, "columns", ix.Columns)
	e.flag(path, "unique", ix.Unique)
	if len(ix.Orders) > 0 {
		values := make([]string, len(ix.Orders))
		for i, o := range ix.Orders {
			values[i] = keyOrderValue(o)
		}
		e.line(path, "orders", "["+strings.Join(values, " ")+"]")
	}
	e.text(path, "where", ix.Where)
}

// keyOrderValue is one index key's order as a braced value, its zero fields
// left out, so the default order is `{}`.
func keyOrderValue(o schema.KeyOrder) string {
	var fields []string
	if o.Direction != "" {
		fields = append(fields, "direction "+quote(string(o.Direction)))
	}
	if o.Nulls != "" {
		fields = append(fields, "nulls "+quote(string(o.Nulls)))
	}
	return "{" + strings.Join(fields, " ") + "}"
}

// writeForeignKey writes a foreign key's fields. Its name is in its path.
func writeForeignKey(e *encoder, path string, fk schema.ForeignKey) {
	e.list(path, "columns", fk.Columns)
	e.text(path, "ref_table", fk.RefTable)
	e.list(path, "ref_columns", fk.RefColumns)
	e.text(path, "on_delete", string(fk.OnDelete))
	e.text(path, "on_update", string(fk.OnUpdate))
}

// encoder accumulates an encoding's lines. Each writer leaves out a zero
// value, which is the rule that keeps a field schema adds later out of every
// existing encoding.
type encoder struct{ b strings.Builder }

// raw writes one line as given.
func (e *encoder) raw(s string) {
	e.b.WriteString(s)
	e.b.WriteByte('\n')
}

// line writes one field's line.
func (e *encoder) line(path, field, value string) { e.raw(path + " " + field + " " + value) }

// text writes a string field unless it is empty.
func (e *encoder) text(path, field, v string) {
	if v != "" {
		e.line(path, field, quote(v))
	}
}

// list writes a list of names unless it is empty. The order is kept, because
// in every list schema has (key columns, referenced columns) it is meaning.
func (e *encoder) list(path, field string, v []string) {
	if len(v) == 0 {
		return
	}
	quoted := make([]string, len(v))
	for i, s := range v {
		quoted[i] = quote(s)
	}
	e.line(path, field, "["+strings.Join(quoted, " ")+"]")
}

// flag writes a boolean field when it is true.
func (e *encoder) flag(path, field string, v bool) {
	if v {
		e.line(path, field, "true")
	}
}

// quote writes a name or string value, escaping every non-ASCII rune so the
// result does not depend on the Go release's Unicode tables.
func quote(s string) string { return strconv.QuoteToASCII(s) }
