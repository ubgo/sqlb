package catalog

import (
	"slices"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The comparers below judge the parts of a declared table that are names and
// spellings rather than SQL expressions: a column's portable type, an index's
// key orders, a foreign key's referenced table and its referential actions.
// They were contrib/vet's own until contrib/migrate needed the same answers to
// tell a live object it may adopt from one whose shape differs; a contrib
// module never depends on a sibling, and two copies of one rule drift, so they
// live here beside the default, predicate and collation comparers and both
// tools call them.

// TypeVerdict is how a declared column's type compares with the type a
// catalogue reports for it.
type TypeVerdict int

// The verdicts CompareType returns.
const (
	// TypeNotCompared: there is nothing to compare, a declaration with no
	// type or an engine schema.EngineType has no table for, or a MySQL raw
	// spelling that is not the one column_type prints, whose spellings this
	// package has no table for. A caller never treats it as a difference,
	// and one adopting a column says it was not compared.
	TypeNotCompared TypeVerdict = iota
	// TypeSame: the catalogue holds exactly the type the declaration's DDL
	// writes.
	TypeSame
	// TypeDiffers: the catalogue holds another type.
	TypeDiffers
)

// CompareType compares a described column's type, its portable type or its
// Raw spelling, with the column a catalogue reports, on the engine named by
// engine (a render.DialectName value). It is strict: the question is whether
// the column is the type the DDL created, so a timestamp without time zone is
// not a timestamptz, a real is not a double precision, a json is not a jsonb,
// a varchar(20) is not a varchar(40) and an unconstrained numeric is not a
// numeric(10, 2), because each reads back or holds values differently.
//
// Postgres compares the declared spelling with format_type's, both parsed
// against one closed table of built-in types and their aliases, so int4 is
// integer, varchar(20) is character varying(20) and numeric(10) is
// numeric(10,0); a spelling the table does not hold, an enum or an
// extension's type, is the same type only when it is spelled as format_type
// prints it, compared as an identifier: a quoted part as written, an
// unquoted one folded to lower case, so the "status" a pg.Enum column
// declares is the status format_type prints. Its schema is the type's
// (Column.TypeSchema): a declared schema must be it, and a spelling with
// none must be one format_type prints bare, a type the search path finds, as
// the CREATE TABLE that declared it found it. A raw spelling is compared
// like a portable one: an integer declared over a live bigint differs.
// SQLite keeps the declaration's own text, so a raw spelling is compared
// with it, and a portable type with schema.EngineType's spelling. MySQL
// compares a portable type with column_type, where BOOLEAN is tinyint(1), and
// a raw spelling of one of its built-in types (mysqlBuiltin) by meaning, both
// parsed: INTEGER is int, NUMERIC is decimal, an integer's display width is
// ignored but for tinyint(1), and a spelling that leaves out what column_type
// fills in, DECIMAL for decimal(10,0), is not compared; any other raw
// spelling is the same when it is column_type's text and not compared
// otherwise.
func CompareType(engine string, declared schema.Column, live Column) TypeVerdict {
	if _, ok := schema.EngineType(engine, schema.TypeText); !ok {
		return TypeNotCompared
	}
	spelling, ok := declaredSpelling(engine, declared)
	if !ok {
		return TypeNotCompared
	}
	same := false
	switch engine {
	case render.DialectPostgres:
		same = parsePgType(spelling).sameAs(parsePgType(liveSpelling(live)))
		if !same && live.TypeSchema != "" {
			same = samePgNamedType(spelling, live)
		}
	case render.DialectMySQL:
		if strings.EqualFold(spelling, mysqlBoolean) {
			spelling = mysqlBooleanColumnType
		}
		same = normaliseType(live.ColumnType) == normaliseType(spelling)
		if !same && declared.Raw != "" {
			return compareMySQLRaw(parseMySQLType(spelling), parseMySQLType(live.ColumnType))
		}
	default:
		same = normaliseType(live.Type) == normaliseType(spelling)
	}
	if same {
		return TypeSame
	}
	return TypeDiffers
}

// mysqlBuiltin is the MySQL built-in types a raw spelling is compared by
// meaning for, by parseMySQLType's name.
var mysqlBuiltin = map[string]bool{
	"tinyint": true, "smallint": true, "mediumint": true, "int": true, "bigint": true,
	"decimal": true, "float": true, "double": true, "bit": true,
	"char": true, "varchar": true, "binary": true, "varbinary": true,
	"tinytext": true, "text": true, "mediumtext": true, "longtext": true,
	"tinyblob": true, "blob": true, "mediumblob": true, "longblob": true,
	"date": true, "datetime": true, "timestamp": true, "time": true, "year": true, "json": true,
}

// mysqlAsPrinted is t with its modifiers as column_type prints them: a
// decimal's scale of 0 written out, a time's precision of 0 and a year's width
// left out, and a float's precision made the type it chooses.
func mysqlAsPrinted(t mysqlType) mysqlType {
	switch {
	case t.name == "decimal" && len(t.mods) == 1:
		t.mods = []int{t.mods[0], 0}
	case t.name == "year", slices.Contains([]string{"datetime", "timestamp", "time"}, t.name) && slices.Equal(t.mods, []int{0}):
		t.mods = nil
	case t.name == "float" && len(t.mods) == 1:
		if t.mods[0] > 24 {
			t.name = "double"
		}
		t.mods = nil
	}
	return t
}

// compareMySQLRaw compares a declared raw MySQL type with column_type's, both
// parsed, as CompareType says: not compared unless both are built-in types,
// or when the declaration leaves out modifiers column_type has; an integer's
// display width counts only for tinyint(1), MySQL's boolean.
func compareMySQLRaw(declared, live mysqlType) TypeVerdict {
	if !mysqlBuiltin[declared.name] || !mysqlBuiltin[live.name] {
		return TypeNotCompared
	}
	declared, live = mysqlAsPrinted(declared), mysqlAsPrinted(live)
	if declared.name != live.name || declared.unsigned != live.unsigned {
		return TypeDiffers
	}
	dm, lm := declared.mods, live.mods
	if mysqlIntRank[declared.name] > 0 {
		boolean := func(m []int) bool { return declared.name == "tinyint" && slices.Equal(m, []int{1}) }
		if boolean(dm) == boolean(lm) {
			return TypeSame
		}
		return TypeDiffers
	}
	if len(dm) == 0 && len(lm) > 0 {
		return TypeNotCompared
	}
	if slices.Equal(dm, lm) {
		return TypeSame
	}
	return TypeDiffers
}

// MySQL writes BOOLEAN as tinyint(1) and reports it that way in column_type.
const (
	mysqlBoolean           = "BOOLEAN"
	mysqlBooleanColumnType = "tinyint(1)"
)

// normaliseType lower-cases a type spelling and drops its spaces.
func normaliseType(s string) string {
	parts := strings.Split(s, "'")
	for i := 0; i < len(parts); i += 2 {
		parts[i] = strings.ReplaceAll(strings.ToLower(parts[i]), " ", "")
	}
	return strings.Join(parts, "'")
}

// OrderDifference compares the key orders of a declared index with those of
// the index a catalogue reports over the same columns, when the declaration
// states them; one that states none is not judged and has no difference. An
// unstated direction is ascending, which is what every engine does with it. A
// NULLS placement is judged only where the catalogue reports one (Postgres),
// an unstated one being Postgres's default for the direction: last ascending,
// first descending. It returns, for each key whose order differs, the key as
// declared and as the database has it ("name DESC NULLS LAST"), in key order,
// and two nil slices when nothing differs.
func OrderDifference(declared, live schema.Index) (declaredKeys, liveKeys []string) {
	if declared.Orders == nil {
		return nil, nil
	}
	for i, col := range declared.Columns {
		w := schema.KeyOrder{}
		if i < len(declared.Orders) {
			w = declared.Orders[i]
		}
		g := schema.KeyOrder{}
		if i < len(live.Orders) {
			g = live.Orders[i]
		}
		wDir, gDir := direction(w.Direction), direction(g.Direction)
		same := wDir == gDir
		wNulls, gNulls := "", ""
		if g.Nulls != "" {
			wNulls, gNulls = " "+string(nulls(w.Nulls, wDir)), " "+string(g.Nulls)
			same = same && wNulls == gNulls
		}
		if !same {
			declaredKeys = append(declaredKeys, col+" "+string(wDir)+wNulls)
			liveKeys = append(liveKeys, col+" "+string(gDir)+gNulls)
		}
	}
	return declaredKeys, liveKeys
}

// direction is an index key's direction with the unstated one as ascending.
func direction(d schema.Direction) schema.Direction {
	if d == "" {
		return schema.Ascending
	}
	return d
}

// nulls is a key's NULLS placement with the unstated one as Postgres's
// default for the direction.
func nulls(n schema.NullsOrder, d schema.Direction) schema.NullsOrder {
	switch {
	case n != "":
		return n
	case d == schema.Descending:
		return schema.NullsFirst
	}
	return schema.NullsLast
}

// SameReference reports whether a declared foreign key's RefTable and the
// one a catalogue reports, always "schema.table", name the same table: they
// are equal, or the declared name has no schema and is the catalogue's table
// in the connection's default schema, Snapshot.DefaultSchema.
func SameReference(declared, live, defaultSchema string) bool {
	return declared == live || (!strings.Contains(declared, ".") && defaultSchema+"."+declared == live)
}

// NormalAction is a referential action as the catalogues spell it, so a
// declared action compares with a live one by equality: an unstated action is
// NO ACTION, which every engine reports for it, and the spelling is upper
// case.
func NormalAction(a schema.Action) schema.Action {
	if a == "" {
		return schema.NoAction
	}
	return schema.Action(strings.ToUpper(string(a)))
}

// samePgNamedType reports whether a declared Postgres type spelling outside
// the built-in table names the type live has, a type in a schema
// (live.TypeSchema): the same name, compared as identifiers, the same
// modifiers and array marker, and the same schema, the type's own when the
// declaration names one, otherwise one the search path finds, which is when
// format_type prints the name bare.
func samePgNamedType(declared string, live Column) bool {
	d, ok := splitPgTypeName(declared)
	if !ok {
		return false
	}
	l, ok := splitPgTypeName(liveSpelling(live))
	if !ok || d.name != l.name || d.rest != l.rest {
		return false
	}
	if d.schema != "" {
		return d.schema == live.TypeSchema
	}
	return l.schema == ""
}

// pgTypeName is a type spelling split into its optional schema, its name,
// each as Postgres reads an identifier, and the rest (modifiers, array
// markers) without spaces.
type pgTypeName struct{ schema, name, rest string }

// splitPgTypeName splits a spelling such as "auth"."status"[] or
// vector(3) into a pgTypeName; false when it does not start with one or two
// identifiers separated by a dot.
func splitPgTypeName(s string) (pgTypeName, bool) {
	s = strings.TrimSpace(s)
	var parts []string
	for {
		part, rest, ok := pgIdentifier(s)
		if !ok {
			return pgTypeName{}, false
		}
		parts, s = append(parts, part), rest
		if !strings.HasPrefix(s, ".") {
			break
		}
		s = s[1:]
	}
	t := pgTypeName{name: parts[len(parts)-1], rest: normaliseType(s)}
	switch len(parts) {
	case 1:
	case 2:
		t.schema = parts[0]
	default:
		return pgTypeName{}, false
	}
	return t, true
}

// pgIdentifier reads one identifier from the start of s: a quoted one as
// written, a doubled quote standing for one, or an unquoted one folded to
// lower case, as Postgres reads both; and what follows it.
func pgIdentifier(s string) (string, string, bool) {
	if strings.HasPrefix(s, `"`) {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] != '"' {
				b.WriteByte(s[i])
				continue
			}
			if i+1 < len(s) && s[i+1] == '"' {
				b.WriteByte('"')
				i++
				continue
			}
			return b.String(), s[i+1:], b.Len() > 0
		}
		return "", "", false
	}
	end := 0
	for end < len(s) && (s[end] == '_' || s[end] == '$' || s[end] >= 'a' && s[end] <= 'z' || s[end] >= 'A' && s[end] <= 'Z' || s[end] >= '0' && s[end] <= '9' || s[end] >= 0x80) {
		end++
	}
	if end == 0 {
		return "", "", false
	}
	return strings.ToLower(s[:end]), s[end:], true
}
