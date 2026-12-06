module github.com/ubgo/sqlb/contrib/migrate

go 1.24

require github.com/ubgo/sqlb v0.1.7

// On the migrate-phase2 integration branch this module needs root code no tag
// holds yet (ddl.CreateTableReady.BuildUnder, sqlite.Rebuild's IntoDeclared,
// catalog's reading of SQLite checks, catalog.SQLiteAffinity and SQLite's
// widening table). The release removes this line: the branch is squashed to
// main, the root is tagged, and one PR swaps the replace for that tag.
replace github.com/ubgo/sqlb => ../..
