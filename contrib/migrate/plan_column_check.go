package migrate

import (
	"slices"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A CHECK declared inside its column (pg.ColumnCheck, sqlite.ColumnCheck,
// mysql.ColumnCheck, all ddl.ColumnChecker) is described as a check of the
// table, as every engine stores it, so the planner compares it as one. Three
// places treat it as a column clause instead: ADD COLUMN writes it inside the
// column, so it is not added again (addedWithItsColumn); a MODIFY COLUMN that
// restates a column leaves it out, since the table keeps it and a second one
// of its name is refused (withoutColumnChecks); and a replaced or validated
// check is restated as the table check it is (declaredChecks).

// withoutColumnChecks is with less every ddl.ColumnChecker, for a statement
// that restates a column the table already has.
func withoutColumnChecks[D render.Dialect](with []ddl.ColumnClause[D]) []ddl.ColumnClause[D] {
	return slices.DeleteFunc(slices.Clone(with), func(cc ddl.ColumnClause[D]) bool {
		_, ok := cc.(ddl.ColumnChecker)
		return ok
	})
}

// declaredChecks is a CREATE TABLE's universal constraints followed by every
// check declared inside a column, as the table constraint it is.
func declaredChecks[D render.Dialect](cons []ddl.Constraint, cls []ddl.TableClause[D]) []ddl.Constraint {
	out := slices.Clone(cons)
	for _, cl := range cls {
		if cc, ok := cl.(ddl.ColumnChecker); ok {
			out = append(out, cc.ColumnCheck())
		}
	}
	return out
}

// addedWithItsColumn reports whether the check named name is declared inside
// a column the live table lt does not have: the change that adds the column
// creates the check with it, through ADD COLUMN or SQLite's rebuild, so no
// change of its own is planned.
func addedWithItsColumn(def Table, name string, lt catalog.Table) bool {
	var column string
	switch ct := def.(type) {
	case *ddl.CreateTableReady[pg.Dialect]:
		column = columnOfCheck(ct.TableClauses(), name)
	case *ddl.CreateTableReady[mysql.Dialect]:
		column = columnOfCheck(ct.TableClauses(), name)
	case *ddl.CreateTableReady[sqliteddl.Dialect]:
		column = columnOfCheck(ct.TableClauses(), name)
	}
	return column != "" && !slices.ContainsFunc(lt.Columns, func(c catalog.Column) bool { return c.Name == column })
}

// columnOfCheck is the column whose definition declares the check named
// name, or "" when no column does.
func columnOfCheck[D render.Dialect](cls []ddl.TableClause[D], name string) string {
	for _, cl := range cls {
		cc, ok := cl.(ddl.ColumnClause[D])
		if !ok || cc.Target() == nil {
			continue
		}
		if ch, ok := cl.(ddl.ColumnChecker); ok {
			if ref, ok := ddl.ConstraintRef(ch.ColumnCheck()); ok && ref.Name == name {
				return cc.Target().Name()
			}
		}
	}
	return ""
}
