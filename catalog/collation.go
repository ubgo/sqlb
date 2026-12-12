package catalog

import "strings"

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
// collation, the one a column of a collatable type has unless it states
// another.
const pgDefaultCollation = "pg_catalog.default"

// HasStatedCollation reports whether live's collation is one a column only
// has when its definition, or a change since, stated it: not the one a
// column that states none takes. That one is, on Postgres, the database's
// default (pg_catalog.default); on MySQL the table's default collation,
// table's Collation; on SQLite BINARY, which the catalogue gives as every
// table's Collation. A column with no collation, of a type that takes none,
// has none stated.
func HasStatedCollation(live Column, table Table) bool {
	switch {
	case live.Collation == "" || live.Collation == pgDefaultCollation:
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
