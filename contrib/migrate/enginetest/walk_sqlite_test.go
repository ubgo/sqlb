package enginetest

import (
	"database/sql"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// walkSQLitePragmas are the pragmas the walk reads whole, with the table and
// the schema, each with what names a row of it. What only a statement says is
// in sqlite_schema's sql.
var walkSQLitePragmas = map[string]string{
	"index_list":       "SELECT x.name, x.* FROM pragma_index_list('wlk_widgets') x",
	"index_xinfo":      "SELECT i.name || '.' || x.seqno, x.* FROM pragma_index_list('wlk_widgets') i, pragma_index_xinfo(i.name) x",
	"table_xinfo":      "SELECT x.name, x.* FROM pragma_table_xinfo('wlk_widgets') x",
	"foreign_key_list": "SELECT x.id || '.' || x.seq, x.* FROM pragma_foreign_key_list('wlk_widgets') x",
	"table_list":       "SELECT x.name, x.* FROM pragma_table_list('wlk_widgets') x",
	"sqlite_schema":    "SELECT type || ' ' || name, type, name, tbl_name, rootpage, replace(sql, '\"', '') AS sql FROM sqlite_schema WHERE tbl_name = 'wlk_widgets'",
}

// walkSQLiteIgnored are the properties no plan compares.
var walkSQLiteIgnored = func() map[string]string {
	const (
		name    = "the name is the object: another is another object"
		work    = "where the object stands in the file or the list"
		follows = "follows from another property that is compared"
	)
	return map[string]string{
		"index_list.seq": work, "index_list.name": name, "index_list.origin": "the index of a constraint has a name of SQLite's own, so it is another object than one of a CREATE INDEX",
		"index_xinfo.seqno": follows, "index_xinfo.key": follows,
		"table_xinfo.cid": "where the column stands, which no builder of a change declares; a column is added at the end, and a rebuild keeps the declared order", "table_xinfo.name": name,
		"foreign_key_list.id": work, "foreign_key_list.seq": follows, "foreign_key_list.match": "SQLite reads MATCH and keeps nothing of it",
		"table_list.schema": name, "table_list.name": name, "table_list.type": "always a table here", "table_list.ncol": follows,
		"sqlite_schema.type": name, "sqlite_schema.name": name, "sqlite_schema.tbl_name": name, "sqlite_schema.rootpage": work,
	}
}()

// walkSQLite is the walk on SQLite.
func walkSQLite() walkEngine {
	n := sqlb.Table{Name: walkPrefix + "_notes"}
	id, other := sqlb.Col[int64](n, "id"), sqlb.Col[int64](n, "other")
	return walkEngine{
		e: autoEngines()[render.DialectSQLite], ignored: walkSQLiteIgnored, cases: walkSQLiteCases(),
		notes: sqliteddl.CreateTable(n).Column(ddl.Column(id), ddl.Column(other)).Clause(sqliteddl.PrimaryKey(id), sqliteddl.Unique(other).Named(sqliteddl.TableConstraint{Table: n, Name: "wlk_notes_other"})),
		facts: func(t *testing.T, db *sql.DB) walkFacts {
			t.Helper()
			out := walkFacts{}
			for pragma, query := range walkSQLitePragmas {
				walkRows(t, db, out, pragma, query)
			}
			return out
		},
	}
}

// liteClause is a clause of a case's table.
type liteClause = func(w sqlb.Table) sqliteddl.TableClause

// liteTable is the table of a case: id, name, size, n and note, with clauses.
func liteTable(clauses ...any) walkTables {
	return func(w sqlb.Table) migrate.Table {
		spec := map[string]ddl.ColumnSpec{}
		var tcs []sqliteddl.TableClause
		var ix *sqliteddl.CreateIndexReady
		key := sqliteddl.TableClause(sqliteddl.PrimaryKey(sqlb.Col[int64](w, "id")))
		for _, c := range clauses {
			switch c := c.(type) {
			case func(sqlb.Table) ddl.ColumnSpec:
				s := c(w)
				spec[s.ColumnName()] = s
			case func(sqlb.Table) sqliteddl.KeyClause:
				key = c(w)
			case func(sqlb.Table) ddl.ColumnClause[sqliteddl.Dialect]:
				key = c(w)
			case liteClause:
				tcs = append(tcs, c(w))
			case func(sqlb.Table) *sqliteddl.CreateIndexReady:
				ix = c(w)
			default:
				panic("not a clause of liteTable")
			}
		}
		cols := []ddl.ColumnSpec{
			ddl.Column(sqlb.Col[int64](w, "id")), ddl.Column(sqlb.Col[string](w, "name")), ddl.Column(sqlb.Col[*string](w, "size")),
			ddl.Column(sqlb.Col[int32](w, "n")).Default(0), ddl.Column(sqlb.Col[*int64](w, "note")),
		}
		for i, c := range cols {
			if s, ok := spec[c.ColumnName()]; ok {
				cols[i] = s
			}
		}
		ct := sqliteddl.CreateTable(w).Columns(cols).Clause(append(tcs, key)...)
		if ix != nil {
			ct = ct.Index(ix)
		}
		return ct
	}
}

// walkSQLiteCases is the walk's cases on SQLite.
func walkSQLiteCases() map[string]walkCase {
	plain := liteTable()
	index := func(column string, key func(k sqliteddl.IndexKeyElem[string]) sqliteddl.IndexKeyElem[string], with func(x *sqliteddl.CreateIndexReady) *sqliteddl.CreateIndexReady) walkTables {
		return liteTable(func(w sqlb.Table) *sqliteddl.CreateIndexReady {
			k := sqliteddl.IndexKey(sqlb.Col[string](w, column))
			if key != nil {
				k = key(k)
			}
			x := sqliteddl.CreateIndex(sqliteddl.Index{Name: "wlk_ix"}, w).On(k)
			if with != nil {
				x = with(x)
			}
			return x
		})
	}
	indexed := index("name", nil, nil)
	lowered := func(c string, with func(x *sqliteddl.CreateIndexReady) *sqliteddl.CreateIndexReady) walkTables {
		return liteTable(func(w sqlb.Table) *sqliteddl.CreateIndexReady {
			x := sqliteddl.CreateIndex(sqliteddl.Index{Name: "wlk_ix"}, w).On(sqliteddl.IndexExpr(sqlb.Lower(sqlb.Col[string](w, c))))
			if with != nil {
				x = with(x)
			}
			return x
		})
	}
	over := func(x *sqliteddl.CreateIndexReady) *sqliteddl.CreateIndexReady {
		return x.Where(sqlb.Greater(sqlb.Col[int32](widgetsT(walkPrefix), "n"), 1))
	}
	with := func(c ...liteClause) walkTables {
		all := make([]any, len(c))
		for i := range c {
			all[i] = c[i]
		}
		return liteTable(all...)
	}
	size := func(c func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string]) walkTables {
		return liteTable(func(w sqlb.Table) ddl.ColumnSpec { return c(ddl.Column(sqlb.Col[*string](w, "size"))) })
	}
	computed := func(e func(c sqlb.Expr[string]) sqlb.Expr[string], stored bool) walkTables {
		return with(func(w sqlb.Table) sqliteddl.TableClause {
			if stored {
				return sqliteddl.GeneratedStored(sqlb.Col[string](w, "size"), e(sqlb.Col[string](w, "name")))
			}
			return sqliteddl.GeneratedVirtual(sqlb.Col[string](w, "size"), e(sqlb.Col[string](w, "name")))
		})
	}
	con := func(w sqlb.Table) sqliteddl.TableConstraint {
		return sqliteddl.TableConstraint{Table: w, Name: "wlk_con"}
	}
	check := func(more int32) walkTables {
		return with(func(w sqlb.Table) sqliteddl.TableClause {
			return sqliteddl.ColumnCheck(con(w), sqlb.Col[int32](w, "n"), sqlb.Greater(sqlb.Col[int32](w, "n"), more))
		})
	}
	unique := func(u func(k sqliteddl.KeyClause) sqliteddl.KeyClause) walkTables {
		return with(func(w sqlb.Table) sqliteddl.TableClause {
			k := sqliteddl.Unique(sqlb.Col[string](w, "name")).Named(con(w))
			if u != nil {
				k = u(k)
			}
			return k
		})
	}
	foreign := func(column, table, ref string, f func(f sqliteddl.ForeignKeyClause) sqliteddl.ForeignKeyClause) walkTables {
		return with(func(w sqlb.Table) sqliteddl.TableClause {
			x := sqliteddl.ForeignKey(con(w), sqliteddl.RefPair(sqlb.Col[int64](w, column), sqlb.Col[int64](sqlb.Table{Name: walkPrefix + table}, ref)))
			if f != nil {
				x = f(x)
			}
			return x
		})
	}
	fk := foreign("note", "_notes", "id", nil)
	note := func(f func(f sqliteddl.ForeignKeyClause) sqliteddl.ForeignKeyClause) walkTables {
		return foreign("note", "_notes", "id", f)
	}
	return map[string]walkCase{
		"index column":  {from: indexed, to: index("size", nil, nil)},
		"index unique":  {from: indexed, to: index("name", nil, func(x *sqliteddl.CreateIndexReady) *sqliteddl.CreateIndexReady { return x.Unique() })},
		"index partial": {from: indexed, to: index("name", nil, over)},
		"index order":   {from: indexed, to: index("name", func(k sqliteddl.IndexKeyElem[string]) sqliteddl.IndexKeyElem[string] { return k.Desc() }, nil)},
		"index collation": {from: indexed, to: index("name", func(k sqliteddl.IndexKeyElem[string]) sqliteddl.IndexKeyElem[string] {
			return k.Collate(sqliteddl.NoCase)
		}, nil)},
		"index expression":           {from: lowered("name", nil), to: lowered("size", nil)},
		"index expression or column": {from: indexed, to: lowered("name", nil)},
		"index expression unique":    {from: lowered("name", nil), to: lowered("name", func(x *sqliteddl.CreateIndexReady) *sqliteddl.CreateIndexReady { return x.Unique() })},
		"index expression partial":   {from: lowered("name", nil), to: lowered("name", over)},

		"column type": {from: plain, to: size(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] {
			return c.As(ddl.RawType[*string]("VARCHAR(40)"))
		})},
		"column not null": {from: plain, to: size(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] { return c.NotNull() })},
		"column default":  {from: plain, to: size(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] { s := "m"; return c.Default(&s) })},
		"column collation": {from: plain, to: with(func(w sqlb.Table) sqliteddl.TableClause {
			return sqliteddl.ColumnCollate(sqlb.Col[string](w, "size"), sqliteddl.NoCase)
		})},
		"column generated":        {from: computed(sqlb.Lower, false), to: computed(sqlb.Upper, false)},
		"column generated stored": {from: computed(sqlb.Lower, false), to: computed(sqlb.Lower, true)},
		"column not null on conflict": {
			from: with(func(w sqlb.Table) sqliteddl.TableClause {
				return sqliteddl.NotNullOnConflict(sqlb.Col[int32](w, "n"), sqliteddl.OrIgnore)
			}),
			to:    plain,
			keeps: "the database has the not null on conflict IGNORE",
		},

		"check expression":   {from: check(1), to: check(2)},
		"unique on conflict": {from: unique(nil), to: unique(func(k sqliteddl.KeyClause) sqliteddl.KeyClause { return k.OnConflict(sqliteddl.OrReplace) })},
		"unique collation": {from: unique(nil), to: with(func(w sqlb.Table) sqliteddl.TableClause {
			return sqliteddl.UniqueOn(sqliteddl.Key(sqlb.Col[string](w, "name")).Collate(sqliteddl.NoCase)).Named(con(w))
		})},

		"foreign key on delete":         {from: fk, to: note(func(f sqliteddl.ForeignKeyClause) sqliteddl.ForeignKeyClause { return f.OnDelete(sqliteddl.RefCascade) }), told: "on delete"},
		"foreign key on update":         {from: fk, to: note(func(f sqliteddl.ForeignKeyClause) sqliteddl.ForeignKeyClause { return f.OnUpdate(sqliteddl.RefCascade) }), told: "on update"},
		"foreign key deferrable":        {from: fk, to: note(sqliteddl.ForeignKeyClause.Deferred)},
		"foreign key column":            {from: fk, to: foreign("id", "_notes", "id", nil), told: "columns:"},
		"foreign key referenced column": {from: fk, to: foreign("note", "_notes", "other", nil), told: "references:"},
		"foreign key referenced table":  {from: fk, to: foreign("note", "_widgets", "id", nil), told: "references:"},

		"primary key columns": {from: plain, to: liteTable(func(w sqlb.Table) sqliteddl.KeyClause {
			return sqliteddl.PrimaryKey(sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"))
		}), told: "primary key"},
		"primary key on conflict": {from: plain, to: liteTable(func(w sqlb.Table) sqliteddl.KeyClause {
			return sqliteddl.PrimaryKey(sqlb.Col[int64](w, "id")).OnConflict(sqliteddl.OrReplace)
		})},
		"primary key order": {
			from: liteTable(func(w sqlb.Table) sqliteddl.KeyClause {
				return sqliteddl.PrimaryKeyOn(sqliteddl.Key(sqlb.Col[int64](w, "id")), sqliteddl.Key(sqlb.Col[string](w, "name")))
			}),
			to: liteTable(func(w sqlb.Table) sqliteddl.KeyClause {
				return sqliteddl.PrimaryKeyOn(sqliteddl.Key(sqlb.Col[int64](w, "id")), sqliteddl.Key(sqlb.Col[string](w, "name")).Desc())
			}),
		},
		"autoincrement": {from: plain, to: liteTable(func(w sqlb.Table) ddl.ColumnClause[sqliteddl.Dialect] {
			return sqliteddl.AutoincrementKey(sqlb.Col[int64](w, "id"))
		})},
		"strict":        {from: plain, to: with(func(sqlb.Table) sqliteddl.TableClause { return sqliteddl.Strict() })},
		"without rowid": {from: plain, to: with(func(sqlb.Table) sqliteddl.TableClause { return sqliteddl.WithoutRowID() })},
	}
}

// TestWalk_SQLite is the walk on SQLite.
func TestWalk_SQLite(t *testing.T) { walkSQLite().walk(t) }

// TestWalk_OldRelease_SQLite is the walk's cases on what an older release of
// contrib/migrate made on SQLite.
func TestWalk_OldRelease_SQLite(t *testing.T) { walkSQLite().oldRelease(t) }
