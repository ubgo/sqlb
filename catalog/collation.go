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
// after its schema, and the declared name is never split. MySQL's collations have no schema and their names are not
// case-sensitive, so a live collation with no schema is compared by name
// without case.
//
// An empty declared collation is always the same: a definition that states
// none takes the table's or the database's default and is not judged, which
// is what schema.Column says of it.
func SameCollation(declared string, live Column) bool {
	if declared == "" {
		return true
	}
	_, liveName, qualified := strings.Cut(live.Collation, ".")
	if !qualified {
		return strings.EqualFold(declared, live.Collation)
	}
	return declared == live.Collation || (live.CollationVisible && declared == liveName)
}
