package enginetest

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// exprKeyWidgets is prefix_widgets with a nullable size and, from generation
// 2, the unique index ix makes of it on e.
func exprKeyWidgets(e autoEngine, prefix string, gen int, ix func(w sqlb.Table) migrate.ExtensionIndex) []migrate.Contribution {
	w := widgetsT(prefix)
	size := shortText(e, ddl.Column(sqlb.Col[string](w, "size"))).Nullable()
	var index migrate.ExtensionIndex
	if gen > 1 {
		index = ix(w)
	}
	return []migrate.Contribution{{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{widgetsWith(e, prefix, size, index)}}}
}

// widgetsWith is prefix_widgets with a column size and, unless nil, index.
func widgetsWith(e autoEngine, prefix string, size ddl.ColumnSpec, index migrate.ExtensionIndex) migrate.Table {
	w := widgetsT(prefix)
	id := sqlb.Col[int64](w, "id")
	cols := []ddl.ColumnSpec{ddl.Column(id), shortText(e, ddl.Column(sqlb.Col[string](w, "name"))), size}
	switch e.name {
	case render.DialectPostgres:
		ct := pg.CreateTable(w).Columns(cols).Clause(pg.PrimaryKey(id))
		if index != nil {
			ct = ct.Index(index.(ddl.CarriedIndex[pg.Dialect]))
		}
		return ct
	case render.DialectSQLite:
		ct := sqliteddl.CreateTable(w).Columns(cols).Clause(sqliteddl.PrimaryKey(id))
		if index != nil {
			ct = ct.Index(index.(ddl.CarriedIndex[sqliteddl.Dialect]))
		}
		return ct
	}
	ct := mysql.CreateTable(w).Columns(cols).Clause(mysql.PrimaryKey(id))
	if index != nil {
		ct = ct.Index(index.(ddl.CarriedIndex[mysql.Dialect]))
	}
	return ct
}

// TestKeys_ExpressionJudgesTheRowsAsTheIndexDoes adds unique indexes whose
// keys are not all columns to filled tables: the check finds a double exactly
// where the engine would, and names it.
func TestKeys_ExpressionJudgesTheRowsAsTheIndexDoes(t *testing.T) {
	name := func(w sqlb.Table) sqlb.Expr[string] { return sqlb.Col[string](w, "name") }
	size := func(w sqlb.Table) sqlb.Expr[string] { return sqlb.Col[string](w, "size") }
	one := sqlb.Literal[int64]("1")
	type indexes map[string]func(w sqlb.Table) migrate.ExtensionIndex
	pgIx := func(w sqlb.Table) *pg.CreateIndexQuery { return pg.CreateIndex(pg.Index{Name: "kse_key"}, w).Unique() }
	liteIx := func(w sqlb.Table) *sqliteddl.CreateIndexQuery {
		return sqliteddl.CreateIndex(sqliteddl.Index{Name: "kse_key"}, w).Unique()
	}
	myIx := func(w sqlb.Table) *mysql.CreateIndexQuery {
		return mysql.CreateIndex(mysql.Index{Name: "kse_key"}, w).Unique()
	}
	eachAutoEngine(t, "kse", func(t *testing.T, e autoEngine, _ *sql.DB) {
		for _, c := range []struct {
			name string
			ix   indexes
			rows string
			// says is what the refusal names, empty for rows the index takes.
			says string
		}{
			{"a column beside an expression", indexes{
				render.DialectPostgres: func(w sqlb.Table) migrate.ExtensionIndex {
					return pgIx(w).On(pg.IndexKey(size(w)).Desc(), pg.IndexExpr(sqlb.Lower(name(w))))
				},
				render.DialectSQLite: func(w sqlb.Table) migrate.ExtensionIndex {
					return liteIx(w).On(sqliteddl.IndexKey(size(w)).Desc(), sqliteddl.IndexExpr(sqlb.Lower(name(w))))
				},
				render.DialectMySQL: func(w sqlb.Table) migrate.ExtensionIndex {
					return myIx(w).On(mysql.IndexKey(size(w)).Desc(), mysql.IndexExpr(sqlb.Lower(name(w))))
				},
			}, "(1, 'Bolt', 's'), (2, 'BOLT', 'm'), (3, 'bolt', 's')", `("s", "bolt")`},
			{"rows with a NULL in the key", indexes{
				render.DialectPostgres: func(w sqlb.Table) migrate.ExtensionIndex { return pgIx(w).On(pg.IndexExpr(sqlb.Lower(size(w)))) },
				render.DialectSQLite: func(w sqlb.Table) migrate.ExtensionIndex {
					return liteIx(w).On(sqliteddl.IndexExpr(sqlb.Lower(size(w))))
				},
				render.DialectMySQL: func(w sqlb.Table) migrate.ExtensionIndex { return myIx(w).On(mysql.IndexExpr(sqlb.Lower(size(w)))) },
			}, "(1, 'bolt', NULL), (2, 'bolt', NULL)", ""},
			{"a NULL that is a value", indexes{
				render.DialectPostgres: func(w sqlb.Table) migrate.ExtensionIndex {
					return pgIx(w).On(pg.IndexExpr(sqlb.Lower(size(w)))).NullsNotDistinct()
				},
			}, "(1, 'bolt', NULL), (2, 'bolt', NULL)", "(NULL)"},
			{"a constant, for a table of one row", indexes{
				render.DialectPostgres: func(w sqlb.Table) migrate.ExtensionIndex { return pgIx(w).On(pg.IndexExpr(one)) },
				render.DialectSQLite:   func(w sqlb.Table) migrate.ExtensionIndex { return liteIx(w).On(sqliteddl.IndexExpr(one)) },
			}, "(1, 'bolt', NULL), (2, 'nut', NULL)", `("1")`},
			{"a collation on an expression", indexes{
				render.DialectSQLite: func(w sqlb.Table) migrate.ExtensionIndex {
					return liteIx(w).On(sqliteddl.IndexExpr(sqlb.Coalesce(size(w), name(w))).Collate(sqliteddl.NoCase))
				},
			}, "(1, 'bolt', NULL), (2, 'BOLT', NULL)", `("bolt")`},
			{"some of the rows", indexes{
				render.DialectPostgres: func(w sqlb.Table) migrate.ExtensionIndex {
					return pgIx(w).On(pg.IndexExpr(sqlb.Lower(name(w)))).Where(sqlb.NotEq(size(w), "old"))
				},
				render.DialectSQLite: func(w sqlb.Table) migrate.ExtensionIndex {
					return liteIx(w).On(sqliteddl.IndexExpr(sqlb.Lower(name(w)))).Where(sqlb.NotEq(size(w), "old"))
				},
			}, "(1, 'bolt', 'old'), (2, 'bolt', 's')", ""},
			{"an operator class of the key's own", indexes{
				render.DialectPostgres: func(w sqlb.Table) migrate.ExtensionIndex {
					return pgIx(w).On(pg.IndexExpr(sqlb.Lower(name(w))).Opclass(pg.NewOpClass[string]("text_pattern_ops")))
				},
			}, "(1, 'bolt', NULL), (2, 'nut', NULL)", ""},
		} {
			ix, ok := c.ix[e.name]
			if !ok {
				continue
			}
			t.Run(c.name, func(t *testing.T) {
				db := freshAutoDB(t, e, "kse")
				if _, err := migrate.Auto(t.Context(), db, autoConfig(e, "kse"), exprKeyWidgets(e, "kse", 1, ix)...); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, "INSERT INTO kse_widgets (id, name, size) VALUES "+c.rows)
				_, err := migrate.Auto(t.Context(), db, autoConfig(e, "kse"), exprKeyWidgets(e, "kse", 2, ix)...)
				if c.says == "" {
					if err != nil {
						t.Errorf("rows the index takes: %v", err)
					}
					return
				}
				if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), c.says) {
					t.Errorf("%v, want ErrDuplicateKeys naming %s", err, c.says)
				}
			})
		}
	})
}
