module github.com/ubgo/sqlb/contrib/vet

go 1.24.0

require (
	github.com/ubgo/sqlb v0.1.3
	golang.org/x/tools v0.37.0
)

require (
	golang.org/x/mod v0.28.0 // indirect
	golang.org/x/sync v0.17.0 // indirect
)

// On the migrate-phase1 integration branch this module needs root code no tag
// holds yet (the catalog package). The release removes this line: the branch
// is squashed to main, the root is tagged, and one PR swaps the replace for
// that tag.
replace github.com/ubgo/sqlb => ../..
