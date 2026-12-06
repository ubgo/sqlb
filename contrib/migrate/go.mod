module github.com/ubgo/sqlb/contrib/migrate

go 1.24

require github.com/ubgo/sqlb v0.1.9

// This module needs root code no tag holds yet (schema.Table's Charset and
// Collation, mysql.DefaultCharset and TableCollate describing them, and
// catalog's reading and comparing of them). The release removes this line:
// the root is tagged, and one PR swaps the replace for that tag.
replace github.com/ubgo/sqlb => ../..
