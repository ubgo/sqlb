package migrate

import (
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
)

// addMySQLColumn is the MySQL columnAdder: ALTER TABLE ... ADD COLUMN through
// mysql.AddColumn, at the end of the table, with the column's clauses from
// the CREATE TABLE.
func addMySQLColumn(def Table, name string, d render.Dialect) (ddl.Script, string, error) {
	ct, ok := def.(*ddl.CreateTableReady[mysql.Dialect])
	if !ok {
		return nil, "", errNotAlterable
	}
	spec, with, err := declaredColumn(ct, name)
	if err != nil {
		return nil, "", err
	}
	script, err := mysql.AlterTable(ct.Table()).Clause(mysql.AddColumn(spec, with...)).Build()
	return script, ct.Table().Qualified(d), err
}
