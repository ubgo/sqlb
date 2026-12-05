package migrate

import (
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// addSQLiteColumn is the SQLite columnAdder: ALTER TABLE ... ADD COLUMN
// through sqlite.AddColumn, under SQLite's limits on it, which sqlite and ddl
// refuse at Build.
func addSQLiteColumn(def Table, c schema.Column, d render.Dialect) (ddl.Script, string, error) {
	ct, ok := def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	if !ok {
		return nil, "", errNotAlterable
	}
	spec, with, err := declaredColumn(ct, c.Name)
	if err != nil {
		return nil, "", err
	}
	script, err := sqliteddl.AlterTable(ct.Table()).Clause(sqliteddl.AddColumn(spec, with...)).Build()
	return script, ct.Table().Qualified(d), err
}
