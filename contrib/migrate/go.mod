module github.com/ubgo/sqlb/contrib/migrate

go 1.24

require github.com/ubgo/sqlb v0.1.5

// On the migrate-phase1 integration branch this module needs root code no tag
// holds yet (ddl.CreateTableReady.Dialect, ddl.ConstraintRef, pg.CheckOf,
// pg.CheckClause.Enforced and pg.ForeignKeyClause.Enforced, catalog's
// reading of NOT ENFORCED constraints and catalog.Table.PrimaryKeyName; its
// tests pg.TableComment and pg.ColumnComment). The release removes this line:
// the branch is squashed to main, the root is tagged, and one PR swaps the
// replace for that tag.
replace github.com/ubgo/sqlb => ../..
