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

	"github.com/ubgo/sqlb/pg"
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
// A contribution's hints are written at the path of the object they are
// about, as fields of that object, so the day schema carries them on the
// object itself the encoding does not move:
//
//	table "gadgets" renamed_from ["widgets"]
//	table "gadgets" column "title" renamed_from ["name"]
//	table "gadgets" column "legacy" retired true
//	table "gadgets" constraint "gadgets_old_ck" retired true
//	table "old_widgets" retired true
//
// renamed_from follows the object's own fields and lists every old name,
// sorted and without repeats. A retired object is no longer declared, so its
// path holds only `retired true`, sorted among the declared objects of its
// kind; a retired constraint's kind is not known once it is gone, so it is
// written under the word constraint, after the checks. An owner with no hints
// writes none of these lines, which is why adding hints moved no existing
// encoding.
//
// An owner's statements and steps follow its tables, sorted by name, one line
// each, saying what decides whether each runs: a Once statement runs once
// whatever its text, so only its name is written, and, when DoneBy names
// the migrations that already did its work, which decide whether it runs on
// a database that ran them, their names, sorted and without repeats; an
// OnChange statement runs again when its text changes, so its text's
// checksum is; a step runs again when its version is raised, so its version
// is:
//
//	statement "backfill_paid" once true
//	statement "order_totals" once true
//	statement "order_totals" is_migration ["0003_order_totals"]
//	statement "prices_in_cents" once true
//	statement "prices_in_cents" done_by ["0006_prices_in_cents"]
//	statement "orders_total_fn" on_change "9f2c..."
//	step "index_labels" version "2"
//
// A table the owner extends (Contribution.Extend) is written among its
// tables, sorted with them, as a line `extends true` at the table's path and
// then the extension's columns and indexes as a declared table's; it has no
// key, comment, foreign key or check of its own, so it writes none, and its
// renamed and retired columns and indexes are hints at their paths as for a
// declared table:
//
//	table "users" extends true
//	table "users" column "two_factor_enabled" type "boolean"
//	table "users" column "two_factor_enabled" default "false"
//
// An owner that extends nothing writes no such line, which is why adding
// extensions moved no existing encoding.
//
// An owner with no statements writes none of these lines, which is why
// adding them moved no existing encoding, and a Once with no DoneBy writes no
// done_by line, which is why adding DoneBy moved none either. IsMigration
// decides whether a Once runs on a database older than its migration, so the
// migration it names is written as is_migration, and only when set, which is
// why adding it moved no encoding either.
//
// What a definition says of a table or an object of it that no field of schema's
// types holds, a storage parameter or UNLOGGED, is a setting line of the table
// (writeSettings), written only when there is one.
//
// An index or foreign key may be unnamed, because an unnamed constraint is
// legal SQL and Describe reports one with an empty name. Unnamed objects of
// one kind are sorted by their own lines and written as `index #1`, `index
// #2`, so two of them never read as one object and their declaration order
// does not matter. Two tables, columns, or named indexes or foreign keys of
// one name are refused, because the encoding could not tell them apart. The
// one unnamed index a run accepts is a key on MySQL (checkNamed): its lines
// start with its columns, so its number follows them whatever the
// declaration order, and a plan knows it by its columns rather than its
// number (keyPath).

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

// errBadHint reports a rename or retirement hint the encoding has no place
// for: one not made by its constructor, one naming no object, or one about a
// table or object the owner does not declare. Validation refuses each with
// the owner and the object; this is the encoder's own refusal, for a caller
// that asks for a checksum without validating first.
var errBadHint = errors.New("migrate: a rename or retirement hint names no object the owner declares")

// canonicalEncoding is the version 1 encoding of tables as the dialect's
// engine defines them, with an owner's hints at their objects' paths, and the
// tables the owner extends, each holding only the extension's columns and
// indexes. The same tables, extensions and hints in any order give the same
// bytes.
func canonicalEncoding(d render.Dialect, tables []schema.Table, h hints, extends ...schema.Table) (string, error) {
	engine := render.DialectName(d)
	if engine == render.DialectUnknown {
		return "", errNoEngineName
	}
	// A retired table is an entry with no table, sorted among the declared
	// ones so its line sits where the table would.
	type entry struct {
		t       schema.Table
		retired bool
		// extends is a table the owner extends rather than declares.
		extends bool
	}
	sorted := make([]entry, 0, len(tables)+len(h.retiredTables)+len(extends))
	for _, t := range tables {
		sorted = append(sorted, entry{t: t})
	}
	for _, t := range extends {
		sorted = append(sorted, entry{t: t, extends: true})
	}
	for _, t := range h.retiredTables {
		sorted = append(sorted, entry{t: schema.Table{Schema: t.Schema, Name: t.Name}, retired: true})
	}
	slices.SortStableFunc(sorted, func(a, b entry) int {
		return cmp.Or(strings.Compare(a.t.Schema, b.t.Schema), strings.Compare(a.t.Name, b.t.Name))
	})
	e := encoder{engine: engine}
	e.raw(canonicalHeader)
	e.raw("engine " + quote(engine))
	for i, en := range sorted {
		if i > 0 && en.t.Schema == sorted[i-1].t.Schema && en.t.Name == sorted[i-1].t.Name {
			return "", fmt.Errorf("%w: %s", errAmbiguousDefinition, tablePath(en.t))
		}
		if en.retired {
			e.line(tablePath(en.t), "retired", "true")
			continue
		}
		if en.extends {
			e.line(tablePath(en.t), "extends", "true")
		}
		if err := e.table(en.t, h); err != nil {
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
// checks, retired constraints and engine indexes, each followed by the hints
// at its path. Alias is not written: it names the table in queries and is not
// part of what the database holds.
func (e *encoder) table(t schema.Table, h hints) error {
	path := tablePath(t)
	e.text(path, "comment", t.Comment)
	e.text(path, "charset", t.Charset)
	e.text(path, "collation", t.Collation)
	e.list(path, "primary_key", t.PrimaryKey)
	e.collations(path, "primary_key_collations", t.PrimaryKeyCollations)
	writeSettings(e, path, e.engine, t)
	e.list(path, "renamed_from", h.renamedFrom[path])
	if err := writeObjects(e, h, path, "column", false, t.Columns, func(c schema.Column) string { return c.Name }, writeColumn); err != nil {
		return err
	}
	if err := writeObjects(e, h, path, "index", true, t.Indexes, func(ix schema.Index) string { return ix.Name }, writeIndex); err != nil {
		return err
	}
	if err := writeObjects(e, h, path, "foreign_key", true, t.ForeignKeys, func(fk schema.ForeignKey) string { return fk.Name }, writeForeignKey); err != nil {
		return err
	}
	if err := writeObjects(e, h, path, "check", false, t.Checks, func(c schema.Check) string { return c.Name }, writeCheck); err != nil {
		return err
	}
	if err := writeObjects(e, h, path, "constraint", false, nil, func(struct{}) string { return "" }, func(*encoder, string, struct{}) {}); err != nil {
		return err
	}
	return writeObjects(e, h, path, "engine_index", false, t.EngineIndexes, func(ix schema.EngineIndexRef) string { return ix.Name }, writeEngineIndex)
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
// under its own path segment and followed by its renamed_from hint. When
// unnamed is true an empty name means the object has none: unnamed objects
// come first, sorted by their own lines and numbered, as the format comment
// explains. The names h retires for this kind are sorted in among them, each
// writing only `retired true`; one that is also declared is two objects of
// one name and refused like any other pair.
func writeObjects[T any](e *encoder, h hints, parent, kind string, unnamed bool, items []T, name func(T) string, write func(*encoder, string, T)) error {
	type keyed struct {
		name, lines string
		item        T
		retired     bool
	}
	retired := h.retired[parent+" "+kind]
	ks := make([]keyed, 0, len(items)+len(retired))
	for _, it := range items {
		var lines encoder
		write(&lines, "", it)
		ks = append(ks, keyed{name: name(it), lines: lines.b.String(), item: it})
	}
	for _, n := range retired {
		ks = append(ks, keyed{name: n, retired: true})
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
		path := parent + " " + kind + " " + segment
		if k.retired {
			e.line(path, "retired", "true")
			continue
		}
		write(e, path, k.item)
		e.list(path, "renamed_from", h.renamedFrom[path])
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
	e.text(path, "collation_schema", c.CollationSchema)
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
// by its name, which is in its path, and its settings, which writeSettings
// writes, so the line says only that it is declared; without it an index no
// setting says more of would leave no trace in the encoding.
func writeEngineIndex(e *encoder, path string, _ schema.EngineIndexRef) {
	e.line(path, "declared", "true")
}

// writeIndex writes an index's fields. Its name is in its path. Orders is
// written whenever it is set, even when every key takes the default order,
// because a stated order is judged by a comparison and an unstated one is not.
// Collations is written only when a key states one (collations), so an index
// that states none encodes as it did before key collations were encoded, and
// NullsNotDistinct only when it is set (nulls_not_distinct), for the same
// reason. Last come the method, the included columns and the operator classes,
// each only when it is not what an index that names none has, so an index
// without them encodes as it did before they were; that a state says nothing of
// them is therefore no word on what the index is (fold_index_facts.go).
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
	e.collations(path, "collations", ix.Collations)
	e.text(path, "where", ix.Where)
	e.flag(path, "nulls_not_distinct", ix.NullsNotDistinct)
	if ix.Method != defaultMethod {
		e.text(path, "method", ix.Method)
	}
	e.list(path, "include", ix.Include)
	classes := make([]string, len(ix.OpClasses))
	for i, c := range ix.OpClasses {
		classes[i] = c.Name
	}
	e.collations(path, "operator_classes", classes)
}

// defaultMethod is the access method of a Postgres index that names none.
const defaultMethod = string(pg.BTree)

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
type encoder struct {
	b strings.Builder
	// engine is the one the definitions are for.
	engine string
}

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
	e.line(path, field, listText(v))
}

// collations writes the collations a key's parts state of their own, one
// per part, "" for a part that states none, only when one does: a key that
// states none writes no line, which keeps every encoding written before key
// collations were compared byte for byte the same.
func (e *encoder) collations(path, field string, v []string) {
	if slices.ContainsFunc(v, func(c string) bool { return c != "" }) {
		e.line(path, field, listText(v))
	}
}

// listText is a list of names as the encoding writes it: each quoted, in
// brackets, separated by spaces.
func listText(v []string) string {
	quoted := make([]string, len(v))
	for i, s := range v {
		quoted[i] = quote(s)
	}
	return "[" + strings.Join(quoted, " ") + "]"
}

// flag writes a boolean field when it is true.
func (e *encoder) flag(path, field string, v bool) {
	if v {
		e.line(path, field, "true")
	}
}

// statementsEncoding is the lines of ss in d's engine, sorted by name, as the
// format comment shows; empty for none. A statement not made by a
// constructor, two of one name and one that does not render are errors:
// validation refuses each, and this is the encoder's own refusal for a
// caller that asks for a checksum without validating first.
func statementsEncoding(d render.Dialect, ss []Statement) (string, error) {
	sorted := slices.Clone(ss)
	slices.SortStableFunc(sorted, func(a, b Statement) int { return strings.Compare(a.name, b.name) })
	var e encoder
	for i, s := range sorted {
		if i > 0 && s.name == sorted[i-1].name {
			return "", fmt.Errorf("%w: statement %s", errAmbiguousDefinition, quote(s.name))
		}
		switch s.kind {
		case runOnce:
			e.line(s.path(), "once", "true")
			doneBy := slices.Clone(s.doneBy)
			slices.Sort(doneBy)
			e.list(s.path(), "done_by", slices.Compact(doneBy))
			e.list(s.path(), "is_migration", s.migration)
		case runOnChange:
			script, _, err := s.render(d)
			if err != nil {
				return "", fmt.Errorf("%s: %w", s.path(), err)
			}
			e.line(s.path(), "on_change", quote(Checksum(script)))
		case runStep:
			e.line(s.path(), "version", quote(strconv.Itoa(s.version)))
		default:
			return "", errNotAStatement
		}
	}
	return e.b.String(), nil
}

// errNotAStatement reports a Statement not made by Once, OnChange or Step,
// which names nothing the encoding could write.
var errNotAStatement = errors.New("migrate: a Statement not made by Once, OnChange or Step names nothing to run")

// quote writes a name or string value, escaping every non-ASCII rune so the
// result does not depend on the Go release's Unicode tables.
func quote(s string) string { return strconv.QuoteToASCII(s) }
