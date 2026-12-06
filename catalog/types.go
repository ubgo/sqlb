package catalog

import (
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// A Postgres type has several spellings, int4, int and integer among them,
// and carries its length or precision in a modifier, varchar(20) or
// numeric(10, 2), which data_type leaves out and format_type writes. A
// declaration may use any spelling: a portable type writes the one
// schema.EngineType holds and ddl.RawType the author's own. So a declared
// spelling is compared with the live one by parsing both against one closed
// table, pgTypeNames, into the name format_type prints, the modifier and
// whether it is an array; a spelling the table does not hold, an enum, a
// domain or an extension's type, is compared as text, which is how
// format_type prints it when it is visible on the search path. Nothing is
// left uncompared: a type the table does not know is the same type only
// when it is spelled the same, and a raw spelling is a type like any other.

// TypeWidening is whether changing a column from its live type to its
// declared type keeps every value the column holds, and at what cost. A
// migration makes such a change without asking, because no row can fail it
// and code written for the old type still reads the new one; any other type
// change narrows or converts, and needs the caller's allowance and a check
// of the values first.
type TypeWidening int

// The answers [Widening] gives.
const (
	// NotWidening: the change is not one this package knows keeps every
	// value, a narrowing or a conversion, or the engine has no widening
	// table. It is also the answer for two types that are the same.
	NotWidening TypeWidening = iota
	// WidensInPlace: every value is kept and the engine changes only its
	// catalogue, rewriting no row: a longer varchar, varchar to text, a
	// numeric of greater precision and the same scale, or an unconstrained
	// numeric. Measured on Postgres 17 and 18 by the table's file node,
	// which does not move.
	WidensInPlace
	// WidensWithRewrite: every value is kept, but the engine rewrites every
	// row, holding the table's strongest lock throughout: a smallint or
	// integer made wider, whose stored width changes. Measured the same way,
	// the file node moves.
	WidensWithRewrite
)

// Widening judges a declared column's type against the live column's, on the
// engine named by engine (a render.DialectName value): whether changing the
// live type to the declared one keeps every value, against a closed table of
// widenings per engine. On Postgres both types are parsed as [CompareType]
// parses them; a type the table does not know, an array, or a pair of types
// that are already the same is NotWidening. On SQLite a value is stored by
// the column's type affinity, not its spelling, so a change between two
// spellings of one affinity (integer to bigint, varchar(20) to text) keeps
// every value as it is, and anything else converts; SQLite changes a type
// only by rebuilding the table, so a widening there is WidensWithRewrite.
// On MySQL the live type is column_type and the table is mysqlWidening's.
func Widening(engine string, declared schema.Column, live Column) TypeWidening {
	if engine == render.DialectMySQL {
		spelling, ok := declaredSpelling(engine, declared)
		if !ok {
			return NotWidening
		}
		return mysqlWidening(parseMySQLType(liveSpelling(live)), parseMySQLType(spelling))
	}
	if engine == render.DialectSQLite {
		spelling, ok := declaredSpelling(engine, declared)
		if !ok || normaliseType(spelling) == normaliseType(live.Type) || SQLiteAffinity(spelling) != SQLiteAffinity(live.Type) {
			return NotWidening
		}
		return WidensWithRewrite
	}
	if engine != render.DialectPostgres {
		return NotWidening
	}
	spelling, ok := declaredSpelling(engine, declared)
	if !ok {
		return NotWidening
	}
	from, to := parsePgType(liveSpelling(live)), parsePgType(spelling)
	if !from.known || !to.known || from.array || to.array {
		return NotWidening
	}
	switch {
	case intWidth[from.name] > 0 && intWidth[to.name] > intWidth[from.name]:
		return WidensWithRewrite
	case from.name == pgVarchar && to.name == pgText:
		return WidensInPlace
	case from.name == pgVarchar && to.name == pgVarchar:
		if from.mods != nil && (to.mods == nil || to.mods[0] > from.mods[0]) {
			return WidensInPlace
		}
	case from.name == pgNumeric && to.name == pgNumeric:
		if from.mods != nil && (to.mods == nil || to.mods[1] == from.mods[1] && to.mods[0] > from.mods[0]) {
			return WidensInPlace
		}
	}
	return NotWidening
}

// mysqlType is a MySQL type spelling taken apart: its name, lower-cased,
// with NUMERIC and INTEGER read as DECIMAL and INT, the numbers in its
// parentheses, and whether it is UNSIGNED.
type mysqlType struct {
	name     string
	mods     []int
	unsigned bool
}

// parseMySQLType takes a MySQL type spelling apart, as column_type prints
// one ("int unsigned", "varchar(100)", "decimal(10,2)") or a declaration
// writes it; a modifier that is not a number leaves mods empty.
func parseMySQLType(spelling string) mysqlType {
	s := strings.ToLower(strings.TrimSpace(spelling))
	var t mysqlType
	if rest, ok := strings.CutSuffix(s, " unsigned"); ok {
		s, t.unsigned = strings.TrimSpace(rest), true
	}
	name, mods, _ := strings.Cut(s, "(")
	t.name = strings.TrimSpace(name)
	switch t.name {
	case "numeric":
		t.name = "decimal"
	case "integer":
		t.name = "int"
	}
	if mods, ok := strings.CutSuffix(mods, ")"); ok {
		for _, m := range strings.Split(mods, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(m))
			if err != nil {
				return mysqlType{name: t.name, unsigned: t.unsigned}
			}
			t.mods = append(t.mods, n)
		}
	}
	return t
}

// MySQL's integer types by width, and its text and blob types by how many
// bytes they hold.
var (
	mysqlIntRank = map[string]int{"tinyint": 1, "smallint": 2, "mediumint": 3, "int": 4, "bigint": 5}
	mysqlTextCap = map[string]int{"tinytext": 255, "text": 65535, "mediumtext": 16777215, "longtext": 4294967295}
	mysqlBlobCap = map[string]int{"tinyblob": 255, "blob": 65535, "mediumblob": 16777215, "longblob": 4294967295}
)

// mysqlMaxCharBytes is the most bytes one character takes in any character
// set MySQL has, utf8mb4's four: a VARCHAR(n) is judged to need n times that,
// since column_type does not say the column's character set.
const mysqlMaxCharBytes = 4

// mysqlWidening is MySQL's closed table of widenings, live type from to the
// declared type to, every one a MODIFY COLUMN that keeps every value:
//
//   - an integer made wider of the same signedness, or an unsigned integer
//     made a wider signed one (an INT UNSIGNED fits a BIGINT), the table
//     copied;
//   - a longer VARCHAR or VARBINARY: in place while both lengths need the
//     same number of length bytes, which MySQL's in-place rule asks, judged
//     without the character set (both at most 255 bytes at four bytes a
//     character, or both at least 256 characters), and the table copied
//     otherwise;
//   - a VARCHAR to a TEXT type, or a VARBINARY to a BLOB type, that holds its
//     length at four bytes a character, and a TEXT or BLOB type to a larger
//     one, the table copied;
//   - a DECIMAL of greater precision and the same scale, and FLOAT to
//     DOUBLE, the table copied.
//
// Anything else, two equal types included, is NotWidening.
func mysqlWidening(from, to mysqlType) TypeWidening {
	length := func(t mysqlType) int {
		if len(t.mods) != 1 {
			return -1
		}
		return t.mods[0]
	}
	switch {
	case mysqlIntRank[from.name] > 0 && mysqlIntRank[to.name] > mysqlIntRank[from.name] && (from.unsigned == to.unsigned || from.unsigned && !to.unsigned):
		return WidensWithRewrite
	case (from.name == "varchar" && to.name == "varchar") || (from.name == "varbinary" && to.name == "varbinary"):
		n, m := length(from), length(to)
		if n < 0 || m <= n {
			return NotWidening
		}
		if m*mysqlMaxCharBytes <= 255 || n >= 256 {
			return WidensInPlace
		}
		return WidensWithRewrite
	case from.name == "varchar" && mysqlTextCap[to.name] > 0:
		if n := length(from); n >= 0 && n*mysqlMaxCharBytes <= mysqlTextCap[to.name] {
			return WidensWithRewrite
		}
	case from.name == "varbinary" && mysqlBlobCap[to.name] > 0:
		if n := length(from); n >= 0 && n <= mysqlBlobCap[to.name] {
			return WidensWithRewrite
		}
	case mysqlTextCap[from.name] > 0 && mysqlTextCap[to.name] > mysqlTextCap[from.name],
		mysqlBlobCap[from.name] > 0 && mysqlBlobCap[to.name] > mysqlBlobCap[from.name]:
		return WidensWithRewrite
	case from.name == "decimal" && to.name == "decimal" && from.unsigned == to.unsigned:
		if len(from.mods) == 2 && len(to.mods) == 2 && to.mods[1] == from.mods[1] && to.mods[0] > from.mods[0] {
			return WidensWithRewrite
		}
	case from.name == "float" && to.name == "double" && len(from.mods) == 0 && len(to.mods) == 0 && from.unsigned == to.unsigned:
		return WidensWithRewrite
	}
	return NotWidening
}

// SQLiteAffinity is the type affinity SQLite gives a column declared with
// the type spelling decl, by the five rules of its documentation
// (https://www.sqlite.org/datatype3.html, 3.1), in their order: INTEGER when
// it holds INT, TEXT for CHAR, CLOB or TEXT, BLOB for BLOB or no type, REAL
// for REAL, FLOA or DOUB, and NUMERIC otherwise. It is how SQLite stores a
// value, so two spellings with one affinity hold every value alike.
func SQLiteAffinity(decl string) string {
	u := strings.ToUpper(decl)
	switch {
	case strings.Contains(u, "INT"):
		return "INTEGER"
	case strings.Contains(u, "CHAR"), strings.Contains(u, "CLOB"), strings.Contains(u, "TEXT"):
		return "TEXT"
	case strings.Contains(u, "BLOB"), strings.TrimSpace(u) == "":
		return "BLOB"
	case strings.Contains(u, "REAL"), strings.Contains(u, "FLOA"), strings.Contains(u, "DOUB"):
		return "REAL"
	}
	return "NUMERIC"
}

// The names of the types the widening table speaks of, as format_type
// prints them.
const (
	pgVarchar = "character varying"
	pgText    = "text"
	pgNumeric = "numeric"
)

// intWidth orders the integer types by width; a type that is not one has
// none.
var intWidth = map[string]int{"smallint": 2, "integer": 4, "bigint": 8}

// pgTypeNames maps every spelling of a built-in type this package knows,
// lower-cased with its modifier and array marker removed, to the name
// format_type prints for it. It is closed: a spelling outside it is compared
// as text. The serial types are the integer they create, because format_type
// reports the column's type and the sequence is its default.
var pgTypeNames = map[string]string{
	"smallint": "smallint", "int2": "smallint", "smallserial": "smallint", "serial2": "smallint",
	"integer": "integer", "int": "integer", "int4": "integer", "serial": "integer", "serial4": "integer",
	"bigint": "bigint", "int8": "bigint", "bigserial": "bigint", "serial8": "bigint",
	"real": "real", "float4": "real",
	"double precision": "double precision", "float8": "double precision",
	"numeric": pgNumeric, "decimal": pgNumeric,
	"boolean": "boolean", "bool": "boolean",
	"text":              pgText,
	"character varying": pgVarchar, "varchar": pgVarchar,
	"character": "character", "char": "character",
	"bytea": "bytea", "uuid": "uuid", "json": "json", "jsonb": "jsonb", "date": "date",
	"timestamp": "timestamp without time zone", "timestamp without time zone": "timestamp without time zone",
	"timestamptz": "timestamp with time zone", "timestamp with time zone": "timestamp with time zone",
	"time": "time without time zone", "time without time zone": "time without time zone",
	"timetz": "time with time zone", "time with time zone": "time with time zone",
	"interval": "interval",
	"bit":      "bit", "bit varying": "bit varying", "varbit": "bit varying",
	"inet": "inet", "cidr": "cidr", "macaddr": "macaddr", "macaddr8": "macaddr8", "money": "money",
	"xml": "xml", "tsvector": "tsvector", "tsquery": "tsquery",
}

// pgFloat is float, whose precision picks real or double precision
// (https://www.postgresql.org/docs/current/datatype-numeric.html#DATATYPE-FLOAT).
const pgFloat = "float"

// pgType is a Postgres type spelling, parsed.
type pgType struct {
	// known is whether the spelling is in pgTypeNames; the fields below are
	// set only when it is.
	known bool
	// name is the type as format_type prints it, without its modifier.
	name string
	// mods is the modifier, nil for none: a length, a precision, or a
	// numeric's precision and scale, with the default a type gives an
	// omitted one written in, character's length 1 and numeric's scale 0.
	mods []int
	// array is whether it is an array of name, of any number of
	// dimensions, which Postgres does not enforce and format_type prints as
	// one [].
	array bool
	// text is the spelling lower-cased without spaces, which is what a type
	// the table does not hold is compared by.
	text string
}

// sameAs reports whether two parsed spellings name the same type.
func (t pgType) sameAs(u pgType) bool {
	if t.known && u.known {
		return t.name == u.name && t.array == u.array && slices.Equal(t.mods, u.mods)
	}
	return t.text == u.text
}

// parsePgType parses one Postgres type spelling, as a declaration writes it
// or format_type prints it.
func parsePgType(spelling string) pgType {
	s := strings.ToLower(strings.TrimSpace(spelling))
	t := pgType{text: normaliseType(s)}
	for strings.HasSuffix(s, "]") {
		open := strings.LastIndex(s, "[")
		if open < 0 {
			return t
		}
		s, t.array = strings.TrimSpace(s[:open]), true
	}
	var mods []int
	if open := strings.Index(s, "("); open >= 0 {
		end := strings.Index(s[open:], ")")
		if end < 0 {
			return t
		}
		for m := range strings.SplitSeq(s[open+1:open+end], ",") {
			n, err := strconv.Atoi(strings.TrimSpace(m))
			if err != nil {
				return t
			}
			mods = append(mods, n)
		}
		s = s[:open] + " " + s[open+end+1:]
	}
	words := strings.Join(strings.Fields(s), " ")
	name, ok := pgTypeNames[words]
	switch {
	case words == pgFloat && len(mods) <= 1:
		name = "double precision"
		if len(mods) == 1 && mods[0] <= 24 {
			name = "real"
		}
		mods = nil
	case !ok:
		return t
	case name == "character" || name == "bit":
		if mods == nil {
			mods = []int{1}
		}
	case name == pgNumeric && len(mods) == 1:
		mods = append(mods, 0)
	}
	t.known, t.name, t.mods = true, name, mods
	return t
}

// declaredSpelling is the spelling a described column's DDL writes on the
// engine: its Raw spelling, or its portable type's from schema.EngineType,
// and whether it has one.
func declaredSpelling(engine string, c schema.Column) (string, bool) {
	if c.Raw != "" {
		return c.Raw, true
	}
	if c.Type == "" {
		return "", false
	}
	return schema.EngineType(engine, c.Type)
}

// liveSpelling is a live Postgres column's type with its modifier, its
// ColumnType, or its data_type for a Column read without one.
func liveSpelling(live Column) string {
	if live.ColumnType != "" {
		return live.ColumnType
	}
	return live.Type
}
