package catalog

import (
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
	// TypeNotCompared: the declaration gives no portable type to compare,
	// because it is a raw engine spelling, which phase 1 reads no length or
	// precision to judge, or because the engine has no spelling table. A
	// caller never treats it as a difference.
	TypeNotCompared TypeVerdict = iota
	// TypeSame: the catalogue holds exactly the type the declaration's DDL
	// writes.
	TypeSame
	// TypeDiffers: the catalogue holds another type.
	TypeDiffers
)

// CompareType compares a described column's portable type, declared.Type,
// with the column a catalogue reports, on the engine named by engine (a
// render.DialectName value). It is strict: the question is whether the column
// is the type the DDL created, so a timestamp without time zone is not a
// timestamptz, a real is not a double precision and a json is not a jsonb,
// because each reads back differently. Postgres's type is read from
// information_schema's data_type, MySQL's from column_type, where BOOLEAN is
// tinyint(1), and SQLite's from the declared type; spellings compare without
// case or spaces, so DECIMAL(38, 10) is decimal(38,10). A declaration with a
// Raw spelling, or with no Type, is TypeNotCompared, as is an engine
// schema.EngineType has no table for.
func CompareType(engine string, declared schema.Column, live Column) TypeVerdict {
	if declared.Raw != "" || declared.Type == "" {
		return TypeNotCompared
	}
	spelling, ok := schema.EngineType(engine, declared.Type)
	if !ok {
		return TypeNotCompared
	}
	have := live.Type
	switch engine {
	case render.DialectPostgres:
		have = pgStrictTypes[live.Type]
	case render.DialectMySQL:
		have = live.ColumnType
		if strings.EqualFold(spelling, mysqlBoolean) {
			spelling = mysqlBooleanColumnType
		}
	}
	if normaliseType(have) == normaliseType(spelling) {
		return TypeSame
	}
	return TypeDiffers
}

// pgStrictTypes maps information_schema.columns.data_type onto the spelling
// schema.EngineType writes, for exactly the types that table writes; any other
// data_type maps to nothing and so differs from every portable type.
var pgStrictTypes = map[string]string{
	"text": "TEXT", "integer": "INTEGER", "bigint": "BIGINT", "boolean": "BOOLEAN",
	"double precision": "DOUBLE PRECISION", "bytea": "BYTEA", "timestamp with time zone": "TIMESTAMPTZ",
	"date": "DATE", "uuid": "UUID", "jsonb": "JSONB", "numeric": "NUMERIC",
}

// MySQL writes BOOLEAN as tinyint(1) and reports it that way in column_type.
const (
	mysqlBoolean           = "BOOLEAN"
	mysqlBooleanColumnType = "tinyint(1)"
)

// normaliseType lower-cases a type spelling and drops its spaces.
func normaliseType(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), " ", "")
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
