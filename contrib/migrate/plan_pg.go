package migrate

import (
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// addPostgresColumn is the Postgres columnAdder: ALTER TABLE ... ADD COLUMN
// through pg.AddColumn, with the column's identity, generated expression or
// collation from the CREATE TABLE.
func addPostgresColumn(def Table, name string, d render.Dialect) (ddl.Script, string, error) {
	ct, ok := def.(*ddl.CreateTableReady[pg.Dialect])
	if !ok {
		return nil, "", errNotAlterable
	}
	spec, with, err := declaredColumn(ct, name)
	if err != nil {
		return nil, "", err
	}
	script, err := pg.AlterTable(ct.Table()).Clause(pg.AddColumn(spec, with...)).Build()
	return script, ct.Table().Qualified(d), err
}
