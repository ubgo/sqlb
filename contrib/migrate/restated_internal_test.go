package migrate

import (
	"testing"

	"github.com/ubgo/sqlb/catalog"
)

// TestRestatedChanges_JudgesAgainstTheDatabaseDefault pins that a restating
// statement's check judges a Postgres column's collation against the
// database's default, never against the one its type brings: SET DATA TYPE
// with no COLLATE gives the column the new type's collation, so a column of
// a domain declared COLLATE "C" changed to text loses its "C" (measured on
// Postgres 17 and 18), though catalog.HasStatedCollation, rightly, calls "C"
// unstated for it while it keeps the domain.
func TestRestatedChanges_JudgesAgainstTheDatabaseDefault(t *testing.T) {
	domain := catalog.Column{Name: "code", Collation: "pg_catalog.C", TypeCollation: "pg_catalog.C"}
	if catalog.HasStatedCollation(domain, catalog.Table{}) {
		t.Fatal("a domain column's own collation read as stated")
	}
	if !restatedChanges(domain, catalog.Table{}) {
		t.Fatal("restating a domain column with no COLLATE was judged to keep its collation")
	}
	plain := catalog.Column{Name: "name", Collation: "pg_catalog.default", TypeCollation: "pg_catalog.default"}
	if restatedChanges(plain, catalog.Table{}) {
		t.Fatal("a column on the database's default was judged to lose it")
	}
}
