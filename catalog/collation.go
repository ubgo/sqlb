package catalog

import (
	"slices"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// SameCollation reports whether the collation a declaration states, a
// schema.Column's Collation, is the one live has, comparing both in one
// form: qualified.
//
// The two sides spell one collation differently. A declaration names a
// collation found through search_path bare (pg.ColumnCollate("widgets_ci")
// describes "widgets_ci"), and one in a schema as "schema.name"; Postgres
// always reports "schema.name". A declared name therefore means live's
// collation when it equals live's qualified name, or when it equals live's
// bare name and live's collation is visible, the one Postgres would find by
// that bare name today. A bare name may itself hold a dot, as the libc
// collation "en_US.utf8" does, which is why live is split at its first dot,
// after its schema, and the declared name is never split. MySQL's and
// SQLite's collations have no schema and their names are not case-sensitive,
// so a live collation with no schema is compared by name without case, and
// with MySQL's old utf8 spelled as 8.4 reports it: a column declared
// COLLATE utf8_bin reads back utf8mb3_bin (measured), which is the same
// collation and not drift.
//
// An empty declared collation is always the same: a definition that states
// none takes the table's or the database's default and is not judged, which
// is what schema.Column says of it. [CollationIs] is the comparer that does
// judge it, against the default.
func SameCollation(declared string, live Column) bool {
	if declared == "" {
		return true
	}
	_, liveName, qualified := strings.Cut(live.Collation, ".")
	if !qualified {
		return strings.EqualFold(mysqlCharsetAlias(declared), mysqlCharsetAlias(live.Collation))
	}
	return declared == live.Collation || (live.CollationVisible && declared == liveName)
}

// pgDefaultCollation is how Postgres's catalogue names the database's default
// collation, the one a column of a built-in collatable type has unless it
// states another.
const pgDefaultCollation = "pg_catalog.default"

// HasStatedCollation reports whether live's collation is one a column only
// has when its definition, or a change since, stated it: not the one a
// column that states none takes. That one is, on Postgres, the collation the
// column's type brings, live's TypeCollation: the database's default
// (pg_catalog.default) for a built-in type, and a domain's own for a column
// of a domain declared with a COLLATE, which the column has without stating
// it; where TypeCollation is not known, a column described rather than read,
// the database's default. On MySQL it is the table's default collation,
// table's Collation; on SQLite BINARY, which the catalogue gives as every
// table's Collation. A column with no collation, of a type that takes none,
// has none stated.
func HasStatedCollation(live Column, table Table) bool {
	switch {
	case live.Collation == "":
		return false
	case live.TypeCollation != "":
		return live.Collation != live.TypeCollation
	case live.Collation == pgDefaultCollation:
		return false
	case !strings.Contains(live.Collation, "."):
		return !strings.EqualFold(mysqlCharsetAlias(live.Collation), mysqlCharsetAlias(table.Collation))
	default:
		return true
	}
}

// CollationIs reports whether live, a column of table, has the collation a
// declaration states, declared, judging an empty one too: a declared
// collation is compared by [SameCollation], and an empty one, which
// SameCollation never judges, means the one a column that states none takes,
// so live has it unless its collation is one only a definition or a hand
// change gives, [HasStatedCollation]. It is the question a check of a live
// database against its definitions asks of every column, contrib/vet's
// CheckTables and contrib/migrate's planner alike: a column made
// COLLATE "C" by hand while its definition states none is not the column
// the definition describes, though SameCollation calls it the same.
func CollationIs(declared string, live Column, table Table) bool {
	if declared == "" {
		return !HasStatedCollation(live, table)
	}
	return SameCollation(declared, live)
}

// SameDeclaredCollation reports whether two declarations, a and b, state one
// collation: the question a migration asks of two columns a foreign key
// joins, both declared, before it changes them together. Neither side is
// read from a database, so neither is in the catalogue's qualified form, and
// two spellings of one collation must be told apart from two collations.
//
// On Postgres a collation is an identifier: its name, case-sensitive as
// written, since a declared one is always written quoted, and the schema
// schema.Column.CollationSchema names, the text never split at a dot (the
// libc "en_US.utf8" holds one of its own). A collation declared bare is the
// one the search path finds, which is resolved as Postgres resolves it:
// pg_catalog, searched first unless the search path names it later, and
// otherwise defaultSchema, the connection's current_schema(), the first
// schema of the search path that exists, so a bare "widgets_ci" and
// "public.widgets_ci" are one collation where public is the default schema,
// and a bare "C" is "pg_catalog.C". A collation the search path finds only
// in a later schema of it is judged a different one from its qualified
// spelling, which is the safe reading: the caller then treats the columns
// as declaring different collations, as it did before this comparer. So is
// the one case the rule reads wrongly, a collation of the default schema
// with the name of one in pg_catalog ("public.C"), which the bare name does
// not find.
// MySQL's and SQLite's collations have no schema and their names no case,
// so they are compared as [SameCollation] compares a live one with no
// schema: without case, with MySQL's utf8 read as utf8mb3.
//
// Empty means the default, which only equals empty: on MySQL, where the
// default is the table's, the caller resolves it to the table's collation
// first, since the two columns may be in tables with different defaults.
func SameDeclaredCollation(engine, defaultSchema string, a, b schema.Column) bool {
	if a.Collation == "" || b.Collation == "" {
		return a.Collation == b.Collation
	}
	if engine != render.DialectPostgres {
		return strings.EqualFold(mysqlCharsetAlias(a.Collation), mysqlCharsetAlias(b.Collation))
	}
	as, an := declaredCollationParts(a)
	bs, bn := declaredCollationParts(b)
	switch {
	case an != bn:
		return false
	case as == bs:
		return true
	case as == "":
		return bs == pgCatalogSchema || bs == defaultSchema
	case bs == "":
		return as == pgCatalogSchema || as == defaultSchema
	}
	return false
}

// pgCatalogSchema is the schema of Postgres's built-in objects, which the
// search path searches first unless it names it later.
const pgCatalogSchema = "pg_catalog"

// declaredCollationParts is the Postgres collation c declares as its schema,
// empty for one declared bare, and its name: Collation with the schema
// CollationSchema names cut off, never split at a dot.
func declaredCollationParts(c schema.Column) (sch, name string) {
	if c.CollationSchema != "" {
		if n, ok := strings.CutPrefix(c.Collation, c.CollationSchema+"."); ok {
			return c.CollationSchema, n
		}
	}
	return "", c.Collation
}

// SameCharset reports whether the character set a declaration states, a
// schema.Table's Charset, is the live table's default one. MySQL's names are
// not case-sensitive, and it reports utf8 as utf8mb3, its name since 8.0, so
// both are compared in that form. An empty declared charset is always the
// same: the definition states none.
func SameCharset(declared string, live Table) bool {
	return declared == "" || strings.EqualFold(mysqlCharsetAlias(declared), mysqlCharsetAlias(live.Charset))
}

// SameTableCollation reports whether the default collation a declaration
// states, a schema.Table's Collation, is the live table's, compared as
// SameCharset compares a charset: without case, utf8_ read as utf8mb3_. An
// empty declared collation is always the same.
func SameTableCollation(declared string, live Table) bool {
	return declared == "" || strings.EqualFold(mysqlCharsetAlias(declared), mysqlCharsetAlias(live.Collation))
}

// mysqlCharsetAlias is a MySQL charset or collation name with the old utf8
// spelled as MySQL 8.4 reports it, utf8mb3, measured: DEFAULT CHARSET=utf8
// reads back as utf8mb3 and COLLATE utf8_bin as utf8mb3_bin.
func mysqlCharsetAlias(name string) string {
	lower := strings.ToLower(name)
	switch {
	case lower == "utf8":
		return "utf8mb3"
	case strings.HasPrefix(lower, "utf8_"):
		return "utf8mb3_" + lower[len("utf8_"):]
	}
	return lower
}

// KeyCollationDifference compares the collations the keys of a declared index
// or primary key state of their own, declared, with those a catalogue reports
// of the same key over columns, live, both one entry per column, nil or empty
// for a key that states none: a key that states none compares as its column
// does. Two keys are the same when they compare under the same collation, so
// a declared key stating its own column's collation is the same as a live key
// that states none, and the reverse. A declared collation is matched to a
// live one as [SameCollation] matches a column's, a bare Postgres name
// meaning the qualified one the search path finds (lt's VisibleCollations);
// a key's column is lt's column of that name, and one lt does not have is not
// judged. It returns, for each key that differs, the key as declared and as
// the database has it ("email COLLATE C" or "email"), in key order, and two
// nil slices when nothing differs. The columns themselves are the caller's to
// compare first: this judges collations of keys already matched.
func KeyCollationDifference(columns, declared, live []string, lt Table) (declaredKeys, liveKeys []string) {
	at := func(s []string, i int) string {
		if i < len(s) {
			return s[i]
		}
		return ""
	}
	for i, col := range columns {
		d, l := at(declared, i), at(live, i)
		j := slices.IndexFunc(lt.Columns, func(c Column) bool { return c.Name == col })
		if j < 0 || d == l {
			continue
		}
		lc := lt.Columns[j]
		var same bool
		switch {
		case d == "":
			same = SameCollation(l, lc)
		case l == "":
			same = SameCollation(d, lc)
		default:
			same = SameCollation(d, Column{Collation: l, CollationVisible: lt.VisibleCollations[l]})
		}
		if !same {
			declaredKeys = append(declaredKeys, keyText(col, d))
			liveKeys = append(liveKeys, keyText(col, l))
		}
	}
	return declaredKeys, liveKeys
}

// keyText is a key with its own collation for a message, the column alone
// for none.
func keyText(column, collation string) string {
	if collation == "" {
		return column
	}
	return column + " COLLATE " + collation
}
