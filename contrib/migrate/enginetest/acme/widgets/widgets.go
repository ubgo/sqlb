// Package widgets is the acme example's first module: one table, declared once
// as the CREATE TABLE a fresh database runs, with its index and its comment,
// and returned to the application as a contribution. It never runs a
// migration itself; the application passes every contribution to one
// migrate.Auto call.
package widgets

import (
	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/sqlite"
)

// Owner is the name the ledger records this module's rows under, and the name
// every refusal and finding about its tables carries.
const Owner = "acme/widgets"

// T is the widgets table, as the queries and the declaration both name it.
var T = sqlb.Table{Name: "widgets"}

// The columns, typed: the queries select them and the declaration creates
// them, so a column has one name in one place.
var (
	// ID is the key.
	ID = sqlb.Col[int64](T, "id")
	// Name is what the catalogue shows; empty until someone names it.
	Name = sqlb.Col[string](T, "name")
	// Color is the column the second release adds. It is nullable, so it can
	// be added to a table that already has rows.
	Color = sqlb.Col[*string](T, "color")
)

// pgByName and sqliteByName are widgets_by_name, the index a search by name
// uses, in each engine's builder; the CREATE TABLE carries it, so a fresh
// database creates it and a compared one is checked for it.
var (
	pgByName     = pg.CreateIndex(pg.Index{Name: "widgets_by_name"}, T).OnColumns(Name)
	sqliteByName = sqlite.CreateIndex(sqlite.Index{Name: "widgets_by_name"}, T).OnColumns(Name)
)

// Release1 is the module as the first release declares it, generation 1. In a
// real repository the second release edits this function; the example keeps
// both releases so it can run one after the other.
func Release1(d render.Dialect) migrate.Contribution {
	return contribution(d, 1)
}

// Release2 is the module as the second release declares it: Color added to
// the table, so the generation is raised to 2. A release whose definitions
// changed and whose generation did not is what migratetest.Generations fails.
func Release2(d render.Dialect) migrate.Contribution {
	return contribution(d, 2, ddl.Column(Color))
}

// contribution is the module at generation gen, its table with the extra
// columns a later release added. The module supports two engines, and phase 1
// declares a table once per engine package, so the CREATE TABLE is written
// twice with the same columns.
func contribution(d render.Dialect, gen int, extra ...ddl.ColumnSpec) migrate.Contribution {
	cols := append([]ddl.ColumnSpec{ddl.Column(ID), ddl.Column(Name).Default("")}, extra...)
	var table migrate.Table
	if render.DialectName(d) == render.DialectSQLite {
		table = sqlite.CreateTable(T).Columns(cols).Clause(sqlite.PrimaryKey(ID)).Index(sqliteByName)
	} else {
		table = pg.CreateTable(T).Columns(cols).
			Clause(pg.PrimaryKey(ID), pg.TableComment(T, "every widget acme sells")).
			Index(pgByName)
	}
	return migrate.Contribution{
		Owner:      Owner,
		Generation: gen,
		Engines:    []migrate.Engine{migrate.EnginePostgres, migrate.EngineSQLite},
		Tables:     []migrate.Table{table},
	}
}
