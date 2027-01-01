package migrate

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/schema"
)

// A versioned directory's state ops hold an owner's canonical encoding, the
// text Auto writes into its state row. Folding the directory reads that text
// back into the tables it describes, so the planner can compare the
// definitions with them as it compares them with a live catalogue. The
// decoder is the encoder's inverse for every field it writes, and only for
// those: Alias is never encoded, so a decoded table has none; a column's
// declaration order is not kept (columns are written sorted by name), which
// nothing compared by the planner depends on. Hints (renamed_from, retired)
// and statement and step lines are read past: what is retired is not
// declared, and what ran is in the rows the directory writes.
// TestCanonicalDecode_RoundTripsEveryField fails when schema gains a field
// the decoder does not read back.

// decodedState is a canonical encoding read back: the engine it is for, the
// tables the owner declares, and the tables it extends, each holding only
// the extension's columns and indexes.
type decodedState struct {
	engine  string
	tables  []schema.Table
	extends []schema.Table
	// enums are the owner's named enum types, in the encoding's order.
	enums []schema.Enum
}

// errUndecodable is an encoding the decoder cannot read: one this release
// did not write, or damaged.
var errUndecodable = errors.New("migrate: a canonical encoding this release cannot read")

// decodeEncoding reads an owner's canonical encoding back into its tables.
func decodeEncoding(text string) (decodedState, error) {
	var out decodedState
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 2 || lines[0] != canonicalHeader || !strings.HasPrefix(lines[1], "engine ") {
		return out, fmt.Errorf("%w: it starts %q", errUndecodable, firstLine(text))
	}
	engine, err := strconv.Unquote(strings.TrimPrefix(lines[1], "engine "))
	if err != nil {
		return out, fmt.Errorf("%w: line 2: %w", errUndecodable, err)
	}
	out.engine = engine
	d := decoder{tables: map[string]*decodedTable{}}
	d.enums = &out.enums
	for i, line := range lines[2:] {
		if err := d.line(line); err != nil {
			return decodedState{}, fmt.Errorf("%w: line %d: %w", errUndecodable, i+3, err)
		}
	}
	for _, key := range d.order {
		dt := d.tables[key]
		if dt.retired {
			continue
		}
		t := dt.t
		for _, c := range dt.columns {
			t.Columns = append(t.Columns, *c)
		}
		for _, ix := range dt.indexes {
			t.Indexes = append(t.Indexes, *ix)
		}
		for _, fk := range dt.fks {
			t.ForeignKeys = append(t.ForeignKeys, *fk)
		}
		for _, c := range dt.checks {
			t.Checks = append(t.Checks, *c)
		}
		for _, n := range dt.engineIndexes {
			t.EngineIndexes = append(t.EngineIndexes, schema.EngineIndexRef{Name: n})
		}
		if dt.extends {
			out.extends = append(out.extends, t)
		} else {
			out.tables = append(out.tables, t)
		}
	}
	return out, nil
}

// decoder accumulates tables line by line, keeping the order they first
// appear in, which is the encoding's sorted order.
type decoder struct {
	tables map[string]*decodedTable
	order  []string
	// enums collects the enum lines.
	enums *[]schema.Enum
}

// decodedTable is one table being read, its objects keyed by their segment
// and kept in the order they appear.
type decodedTable struct {
	t       schema.Table
	retired bool
	extends bool
	columns []*schema.Column
	byCol   map[string]*schema.Column
	indexes []*schema.Index
	byIndex map[string]*schema.Index
	fks     []*schema.ForeignKey
	byFK    map[string]*schema.ForeignKey
	checks  []*schema.Check
	byCheck map[string]*schema.Check
	// engineIndexes are the engine indexes' names.
	engineIndexes []string
}

// segment is one kind word and its name, as a path holds it: name
// unquoted (an unnamed object keeps its number, #1), and raw as written,
// which keys an object so a named "#1" and the first unnamed one stay two.
type segment struct{ kind, name, raw string }

// segments splits a line into its path's segments, the field word and its
// value.
func segments(line string) ([]segment, string, string, error) {
	var segs []segment
	rest := line
	for {
		word, after, ok := strings.Cut(rest, " ")
		if !ok {
			return nil, "", "", errors.New("a line without a field")
		}
		if !pathWords[word] {
			if len(segs) == 0 {
				return nil, "", "", fmt.Errorf("a line without a path: %q", line)
			}
			return segs, word, after, nil
		}
		raw, after2, err := segmentName(after)
		if err != nil {
			return nil, "", "", err
		}
		name := ""
		if !strings.HasPrefix(raw, "#") {
			if name, err = strconv.Unquote(raw); err != nil {
				return nil, "", "", err
			}
		} else {
			// Unnamed objects keep their number as the key, so two of them
			// stay two; the name decoded is empty.
			name = raw
		}
		segs = append(segs, segment{kind: word, name: name, raw: raw})
		rest = after2
	}
}

// line reads one line of the encoding.
func (d *decoder) line(line string) error {
	segs, field, value, err := segments(line)
	if err != nil {
		return err
	}
	switch segs[0].kind {
	case "statement", "step":
		return nil
	}
	if e, ok := enumSegments(segs); ok {
		if field != "labels" {
			return fmt.Errorf("an enum field %q", field)
		}
		labels, err := decodeList(value)
		if err != nil {
			return err
		}
		e.Labels = labels
		*d.enums = append(*d.enums, e)
		return nil
	}
	var sch, name string
	switch {
	case segs[0].kind == "schema" && len(segs) >= 2 && segs[1].kind == "table":
		sch, name, segs = segs[0].name, segs[1].name, segs[2:]
	case segs[0].kind == "table":
		name, segs = segs[0].name, segs[1:]
	default:
		return fmt.Errorf("a path that names no table: %q", line)
	}
	key := sch + "." + name
	dt := d.tables[key]
	if dt == nil {
		dt = &decodedTable{t: schema.Table{Schema: sch, Name: name}, byCol: map[string]*schema.Column{}, byIndex: map[string]*schema.Index{}, byFK: map[string]*schema.ForeignKey{}, byCheck: map[string]*schema.Check{}}
		d.tables[key] = dt
		d.order = append(d.order, key)
	}
	if len(segs) == 0 {
		return dt.tableField(field, value)
	}
	if len(segs) != 1 {
		return fmt.Errorf("a path too deep: %q", line)
	}
	if field == "retired" || field == "renamed_from" {
		return nil
	}
	s := segs[0]
	objName := s.name
	if strings.HasPrefix(s.raw, "#") {
		objName = ""
	}
	switch s.kind {
	case "column":
		c := dt.byCol[s.raw]
		if c == nil {
			c = &schema.Column{Name: objName}
			dt.byCol[s.raw], dt.columns = c, append(dt.columns, c)
		}
		return columnField(c, field, value)
	case "index":
		ix := dt.byIndex[s.raw]
		if ix == nil {
			ix = &schema.Index{Name: objName}
			dt.byIndex[s.raw], dt.indexes = ix, append(dt.indexes, ix)
		}
		return indexField(ix, field, value)
	case "foreign_key":
		fk := dt.byFK[s.raw]
		if fk == nil {
			fk = &schema.ForeignKey{Name: objName}
			dt.byFK[s.raw], dt.fks = fk, append(dt.fks, fk)
		}
		return foreignKeyField(fk, field, value)
	case "check":
		c := dt.byCheck[s.raw]
		if c == nil {
			c = &schema.Check{Name: objName}
			dt.byCheck[s.raw], dt.checks = c, append(dt.checks, c)
		}
		if field != "expr" {
			return fmt.Errorf("a check field %q", field)
		}
		c.Expr, err = strconv.Unquote(value)
		return err
	case "engine_index":
		if field != "declared" {
			return fmt.Errorf("an engine index field %q", field)
		}
		dt.engineIndexes = append(dt.engineIndexes, objName)
		return nil
	case "constraint":
		return fmt.Errorf("a constraint line that is not a retirement: %q", line)
	}
	return fmt.Errorf("an object kind %q", s.kind)
}

// enumSegments is the enum a path names, `enum "x"` or `schema "s" enum
// "x"`, and whether it names one.
func enumSegments(segs []segment) (schema.Enum, bool) {
	switch {
	case len(segs) == 1 && segs[0].kind == "enum":
		return schema.Enum{Name: segs[0].name}, true
	case len(segs) == 2 && segs[0].kind == "schema" && segs[1].kind == "enum":
		return schema.Enum{Schema: segs[0].name, Name: segs[1].name}, true
	}
	return schema.Enum{}, false
}

// tableField reads one of a table's own fields.
func (dt *decodedTable) tableField(field, value string) error {
	var err error
	switch field {
	case "retired":
		dt.retired = true
	case "extends":
		dt.extends = true
	case "comment":
		dt.t.Comment, err = strconv.Unquote(value)
	case "charset":
		dt.t.Charset, err = strconv.Unquote(value)
	case "collation":
		dt.t.Collation, err = strconv.Unquote(value)
	case "primary_key":
		dt.t.PrimaryKey, err = decodeList(value)
	case "primary_key_collations":
		dt.t.PrimaryKeyCollations, err = decodeList(value)
	case "setting":
		var s schema.Setting
		s, err = decodeSetting(value)
		dt.t.Settings = append(dt.t.Settings, s)
	case "renamed_from":
	default:
		err = fmt.Errorf("a table field %q", field)
	}
	return err
}

// columnField reads one of a column's fields.
func columnField(c *schema.Column, field, value string) error {
	var err error
	var s string
	switch field {
	case "type":
		s, err = strconv.Unquote(value)
		c.Type = schema.Type(s)
	case "nullable":
		c.Nullable = value == "true"
	case "default":
		c.Default, err = strconv.Unquote(value)
	case "raw":
		c.Raw, err = strconv.Unquote(value)
	case "comment":
		c.Comment, err = strconv.Unquote(value)
	case "identity":
		s, err = strconv.Unquote(value)
		c.Identity = schema.IdentityKind(s)
	case "generated":
		var fields map[string]string
		if fields, err = decodeBraced(value); err == nil {
			c.Generated = schema.Generated{Stored: fields["stored"] == "true"}
			if e, ok := fields["expr"]; ok {
				c.Generated.Expr, err = strconv.Unquote(e)
			}
		}
	case "collation":
		c.Collation, err = strconv.Unquote(value)
	case "collation_schema":
		c.CollationSchema, err = strconv.Unquote(value)
	default:
		err = fmt.Errorf("a column field %q", field)
	}
	return err
}

// indexField reads one of an index's fields. A method is written only when it
// is not the default one, before the two that say there is one.
func indexField(ix *schema.Index, field, value string) error {
	var err error
	switch field {
	case "columns":
		ix.Columns, err = decodeList(value)
	case "unique":
		ix.Unique = value == "true"
	case "orders":
		ix.Orders, err = decodeOrders(value)
	case "collations":
		ix.Collations, err = decodeList(value)
	case "where":
		ix.Where, err = strconv.Unquote(value)
	case "nulls_not_distinct":
		ix.NullsNotDistinct = value == "true"
	case "method":
		ix.Method, err = strconv.Unquote(value)
	case "include":
		ix.Method = cmp.Or(ix.Method, defaultMethod)
		ix.Include, err = decodeList(value)
	case "operator_classes":
		ix.Method = cmp.Or(ix.Method, defaultMethod)
		var names []string
		names, err = decodeList(value)
		for _, n := range names {
			ix.OpClasses = append(ix.OpClasses, schema.OpClass{Name: n})
		}
	default:
		err = fmt.Errorf("an index field %q", field)
	}
	return err
}

// foreignKeyField reads one of a foreign key's fields.
func foreignKeyField(fk *schema.ForeignKey, field, value string) error {
	var err error
	var s string
	switch field {
	case "columns":
		fk.Columns, err = decodeList(value)
	case "ref_table":
		fk.RefTable, err = strconv.Unquote(value)
	case "ref_columns":
		fk.RefColumns, err = decodeList(value)
	case "on_delete":
		s, err = strconv.Unquote(value)
		fk.OnDelete = schema.Action(s)
	case "on_update":
		s, err = strconv.Unquote(value)
		fk.OnUpdate = schema.Action(s)
	default:
		err = fmt.Errorf("a foreign key field %q", field)
	}
	return err
}

// decodeList reads a list of quoted names: ["a" "b"].
func decodeList(value string) ([]string, error) {
	inner, okPrefix := strings.CutPrefix(value, "[")
	inner, okSuffix := strings.CutSuffix(inner, "]")
	if !okPrefix || !okSuffix {
		return nil, fmt.Errorf("a list that is not bracketed: %q", value)
	}
	var out []string
	for inner != "" {
		q, err := strconv.QuotedPrefix(inner)
		if err != nil {
			return nil, fmt.Errorf("a list item that is not quoted: %q", inner)
		}
		s, err := strconv.Unquote(q)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
		inner = strings.TrimPrefix(inner[len(q):], " ")
	}
	return out, nil
}

// decodeBraced reads a braced value, {expr "x" stored true}, into its fields,
// each value as written (a string still quoted).
func decodeBraced(value string) (map[string]string, error) {
	inner, okPrefix := strings.CutPrefix(value, "{")
	inner, okSuffix := strings.CutSuffix(inner, "}")
	if !okPrefix || !okSuffix {
		return nil, fmt.Errorf("a value that is not braced: %q", value)
	}
	out := map[string]string{}
	for inner != "" {
		word, rest, ok := strings.Cut(inner, " ")
		if !ok {
			return nil, fmt.Errorf("a braced field without a value: %q", inner)
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			q, err := strconv.QuotedPrefix(rest)
			if err != nil {
				return nil, err
			}
			v, rest = q, rest[len(q):]
		} else {
			v, rest, _ = strings.Cut(rest, " ")
		}
		out[word] = v
		inner = strings.TrimPrefix(rest, " ")
	}
	return out, nil
}

// decodeOrders reads an index's key orders: [{direction "DESC"} {}].
func decodeOrders(value string) ([]schema.KeyOrder, error) {
	inner, okPrefix := strings.CutPrefix(value, "[")
	inner, okSuffix := strings.CutSuffix(inner, "]")
	if !okPrefix || !okSuffix {
		return nil, fmt.Errorf("orders that are not bracketed: %q", value)
	}
	var out []schema.KeyOrder
	for inner != "" {
		end := braceEnd(inner)
		if end < 0 {
			return nil, fmt.Errorf("an order that is not braced: %q", inner)
		}
		fields, err := decodeBraced(inner[:end+1])
		if err != nil {
			return nil, err
		}
		var o schema.KeyOrder
		for k, v := range fields {
			s, err := strconv.Unquote(v)
			if err != nil {
				return nil, err
			}
			switch k {
			case "direction":
				o.Direction = schema.Direction(s)
			case "nulls":
				o.Nulls = schema.NullsOrder(s)
			default:
				return nil, fmt.Errorf("an order field %q", k)
			}
		}
		out = append(out, o)
		inner = strings.TrimPrefix(inner[end+1:], " ")
	}
	return out, nil
}

// braceEnd is the index of the brace closing the braced value s starts with,
// skipping quoted strings, or -1.
func braceEnd(s string) int {
	if !strings.HasPrefix(s, "{") {
		return -1
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			q, err := strconv.QuotedPrefix(s[i:])
			if err != nil {
				return -1
			}
			i += len(q) - 1
		case '}':
			return i
		}
	}
	return -1
}
