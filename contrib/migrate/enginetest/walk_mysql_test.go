package enginetest

import (
	"cmp"
	"database/sql"
	"regexp"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
)

// walkMySQLViews are the tables of INFORMATION_SCHEMA the walk reads whole,
// each with what names a row of it.
var walkMySQLViews = map[string]string{
	"TABLES":                       "SELECT TABLE_NAME, x.* FROM information_schema.TABLES x WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wlk_widgets'",
	"STATISTICS":                   "SELECT CONCAT(TABLE_NAME, '.', INDEX_NAME, '.', SEQ_IN_INDEX), x.* FROM information_schema.STATISTICS x WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('wlk_widgets', 'wlk_notes')",
	"INNODB_INDEXES":               "SELECT CONCAT(t.NAME, '.', x.NAME), x.* FROM information_schema.INNODB_INDEXES x JOIN information_schema.INNODB_TABLES t USING (TABLE_ID) WHERE t.NAME IN (CONCAT(DATABASE(), '/wlk_widgets'), CONCAT(DATABASE(), '/wlk_notes'))",
	"COLUMNS":                      "SELECT CONCAT(TABLE_NAME, '.', COLUMN_NAME), x.* FROM information_schema.COLUMNS x WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('wlk_widgets', 'wlk_notes')",
	"COLUMNS_EXTENSIONS":           "SELECT CONCAT(TABLE_NAME, '.', COLUMN_NAME), x.* FROM information_schema.COLUMNS_EXTENSIONS x WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('wlk_widgets', 'wlk_notes')",
	"TABLE_CONSTRAINTS":            "SELECT CONCAT(TABLE_NAME, '.', CONSTRAINT_NAME), x.* FROM information_schema.TABLE_CONSTRAINTS x WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('wlk_widgets', 'wlk_notes')",
	"TABLE_CONSTRAINTS_EXTENSIONS": "SELECT CONCAT(TABLE_NAME, '.', CONSTRAINT_NAME), x.* FROM information_schema.TABLE_CONSTRAINTS_EXTENSIONS x WHERE CONSTRAINT_SCHEMA = DATABASE() AND TABLE_NAME IN ('wlk_widgets', 'wlk_notes')",
	"REFERENTIAL_CONSTRAINTS":      "SELECT CONCAT(TABLE_NAME, '.', CONSTRAINT_NAME), x.* FROM information_schema.REFERENTIAL_CONSTRAINTS x WHERE CONSTRAINT_SCHEMA = DATABASE() AND TABLE_NAME IN ('wlk_widgets', 'wlk_notes')",
	"CHECK_CONSTRAINTS":            "SELECT CONSTRAINT_NAME, x.* FROM information_schema.CHECK_CONSTRAINTS x WHERE CONSTRAINT_SCHEMA = DATABASE() AND CONSTRAINT_NAME LIKE 'wlk%'",
	"KEY_COLUMN_USAGE":             "SELECT CONCAT(TABLE_NAME, '.', CONSTRAINT_NAME, '.', ORDINAL_POSITION), x.* FROM information_schema.KEY_COLUMN_USAGE x WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('wlk_widgets', 'wlk_notes')",
}

// walkRows adds every row query selects, its first column naming the row, as
// the properties of source.
func walkRows(t *testing.T, db *sql.DB, out walkFacts, source, query string) {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		values := make([]sql.NullString, len(columns))
		into := make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		for i, c := range columns[1:] {
			value := "NULL"
			if v := values[i+1]; v.Valid {
				value = "= " + v.String
			}
			out.add(source+"."+c, values[0].String, value)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// walkMySQLText is the property that is a table's whole statement, which says
// what INFORMATION_SCHEMA has no column for: a FULLTEXT index's parser, a
// KEY_BLOCK_SIZE.
const walkMySQLText = "SHOW CREATE TABLE.statement"

// walkMySQLCounter is the next number of a table, which its rows move.
var walkMySQLCounter = regexp.MustCompile(` AUTO_INCREMENT=\d+`)

// walkMySQLIgnored are the properties no plan compares.
var walkMySQLIgnored = func() map[string]string {
	const (
		identity = "the server's name or number for the object and what it is in"
		work     = "the server's own bookkeeping"
		follows  = "follows from another property that is compared"
		engine   = "an attribute for another storage engine, no builder declares it; InnoDB takes none"
	)
	out := map[string]string{
		"TABLES.TABLE_TYPE": "always a table here", "TABLES.VERSION": work, "TABLES.TABLE_ROWS": work, "TABLES.AVG_ROW_LENGTH": work, "TABLES.DATA_LENGTH": work, "TABLES.MAX_DATA_LENGTH": work,
		"TABLES.INDEX_LENGTH": work, "TABLES.DATA_FREE": work, "TABLES.AUTO_INCREMENT": "the next number of the table, which its rows move", "TABLES.CREATE_TIME": work, "TABLES.UPDATE_TIME": work, "TABLES.CHECK_TIME": work, "TABLES.CHECKSUM": work,

		"STATISTICS.CARDINALITY": work, "STATISTICS.PACKED": "always NULL in MySQL 8", "STATISTICS.SEQ_IN_INDEX": follows,
		"STATISTICS.COMMENT":  "whether ALTER TABLE DISABLE KEYS turned the index off, which only MyISAM has",
		"STATISTICS.NULLABLE": follows,

		"INNODB_INDEXES.PAGE_NO": work, "INNODB_INDEXES.SPACE": work, "INNODB_INDEXES.NAME": identity,

		"COLUMNS.COLUMN_NAME": "the name is the column: another is another column, or a declared rename", "COLUMNS.PRIVILEGES": "what the reader of the view may do",
		"COLUMNS.ORDINAL_POSITION": "where the column stands, which no builder of a change declares; a column is added at the end, and kept where it is",

		"COLUMNS_EXTENSIONS.ENGINE_ATTRIBUTE": engine, "COLUMNS_EXTENSIONS.SECONDARY_ENGINE_ATTRIBUTE": engine, "COLUMNS_EXTENSIONS.COLUMN_NAME": identity,
		"TABLE_CONSTRAINTS_EXTENSIONS.ENGINE_ATTRIBUTE": engine, "TABLE_CONSTRAINTS_EXTENSIONS.SECONDARY_ENGINE_ATTRIBUTE": engine,
		"TABLE_CONSTRAINTS.CONSTRAINT_TYPE":              "another kind of constraint is another object",
		"REFERENTIAL_CONSTRAINTS.UNIQUE_CONSTRAINT_NAME": "the referenced table's key the server chose for the referenced columns, which are compared",
		"REFERENTIAL_CONSTRAINTS.MATCH_OPTION":           "always NONE: MySQL reads MATCH and keeps nothing of it",
		"KEY_COLUMN_USAGE.ORDINAL_POSITION":              follows,
		"KEY_COLUMN_USAGE.POSITION_IN_UNIQUE_CONSTRAINT": follows,
	}
	for _, c := range []string{"TABLE_CATALOG", "TABLE_SCHEMA", "TABLE_NAME", "CONSTRAINT_CATALOG", "CONSTRAINT_SCHEMA", "CONSTRAINT_NAME", "INDEX_SCHEMA", "INDEX_NAME", "INDEX_ID", "TABLE_ID",
		"UNIQUE_CONSTRAINT_CATALOG", "UNIQUE_CONSTRAINT_SCHEMA", "REFERENCED_TABLE_SCHEMA"} {
		for view := range walkMySQLViews {
			out[view+"."+c] = identity
		}
	}
	return out
}()

// walkMySQL is the walk on MySQL.
func walkMySQL() walkEngine {
	n := sqlb.Table{Name: walkPrefix + "_notes"}
	id, other := sqlb.Col[int64](n, "id"), sqlb.Col[int64](n, "other")
	return walkEngine{
		e: autoEngines()[render.DialectMySQL], ignored: walkMySQLIgnored, cases: walkMySQLCases(),
		notes: mysql.CreateTable(n).Column(ddl.Column(id), ddl.Column(other)).Clause(mysql.PrimaryKey(id),
			mysql.Unique(mysql.TableConstraint{Table: n, Name: "wlk_notes_other"}, other)),
		facts: func(t *testing.T, db *sql.DB) walkFacts {
			t.Helper()
			out := walkFacts{}
			for view, query := range walkMySQLViews {
				walkRows(t, db, out, view, query)
			}
			var name, text string
			if err := db.QueryRow("SHOW CREATE TABLE wlk_widgets").Scan(&name, &text); err != nil {
				t.Fatal(err)
			}
			out.add(walkMySQLText, name, sortedLines(walkMySQLCounter.ReplaceAllString(text, "")))
			return out
		},
	}
}

// myClause is a clause of a case's table.
type myClause = func(w sqlb.Table) mysql.TableClause

// myTable is the table of a case: id, name, size, n, note and doc, with
// clauses.
func myTable(clauses ...any) walkTables {
	return func(w sqlb.Table) migrate.Table {
		spec := map[string]ddl.ColumnSpec{}
		var tcs []mysql.TableClause
		var ix *mysql.CreateIndexReady
		key := mysql.PrimaryKey(sqlb.Col[int64](w, "id"))
		for _, c := range clauses {
			switch c := c.(type) {
			case func(sqlb.Table) ddl.ColumnSpec:
				s := c(w)
				spec[s.ColumnName()] = s
			case func(sqlb.Table) mysql.KeyClause:
				key = c(w)
			case myClause:
				tcs = append(tcs, c(w))
			case func(sqlb.Table) *mysql.CreateIndexReady:
				ix = c(w)
			default:
				panic("not a clause of myTable")
			}
		}
		cols := []ddl.ColumnSpec{
			ddl.Column(sqlb.Col[int64](w, "id")),
			ddl.Column(sqlb.Col[string](w, "name")).As(ddl.RawType[string]("VARCHAR(100)")),
			ddl.Column(sqlb.Col[*string](w, "size")).As(ddl.RawType[*string]("VARCHAR(40)")),
			ddl.Column(sqlb.Col[int32](w, "n")).Default(0),
			ddl.Column(sqlb.Col[*int64](w, "note")),
			ddl.Column(sqlb.Col[*string](w, "at")).As(ddl.RawType[*string]("DATETIME")),
		}
		for i, c := range cols {
			if s, ok := spec[c.ColumnName()]; ok {
				cols[i] = s
			}
		}
		ct := mysql.CreateTable(w).Columns(cols).Clause(append(tcs, key)...)
		if ix != nil {
			ct = ct.Index(ix)
		}
		return ct
	}
}

// myIndex is an index wlk_ix on a text column, its key changed by key and the
// index by with.
func myIndex(column string, key func(k mysql.IndexKeyElem[string]) mysql.IndexKeyElem[string], with func(x *mysql.CreateIndexReady) *mysql.CreateIndexReady) func(sqlb.Table) *mysql.CreateIndexReady {
	return func(w sqlb.Table) *mysql.CreateIndexReady {
		k := mysql.IndexKey(sqlb.Col[string](w, column))
		if key != nil {
			k = key(k)
		}
		ix := mysql.CreateIndex(mysql.Index{Name: "wlk_ix"}, w).On(k)
		if with != nil {
			ix = with(ix)
		}
		return ix
	}
}

// walkMySQLCases is the walk's cases on MySQL.
func walkMySQLCases() map[string]walkCase {
	plain := myTable()
	option := func(o mysql.IndexOption) walkTables {
		return myTable(myIndex("name", nil, func(x *mysql.CreateIndexReady) *mysql.CreateIndexReady { return x.With(o) }))
	}
	indexed := myTable(myIndex("name", nil, nil))
	compressed := func(o ...mysql.IndexOption) walkTables {
		return myTable(func(sqlb.Table) mysql.TableClause { return mysql.RowFormat(mysql.RowFormatCompressed) }, myIndex("name", nil, func(x *mysql.CreateIndexReady) *mysql.CreateIndexReady {
			if len(o) > 0 {
				x = x.With(o[0], o[1:]...)
			}
			return x
		}))
	}
	lowered := func(c string, o ...mysql.IndexOption) walkTables {
		return myTable(func(w sqlb.Table) *mysql.CreateIndexReady {
			x := mysql.CreateIndex(mysql.Index{Name: "wlk_ix"}, w).On(mysql.IndexExpr(sqlb.Lower(sqlb.Col[string](w, c))))
			if len(o) > 0 {
				x = x.With(o[0], o[1:]...)
			}
			return x
		})
	}
	inTable := func(with func(k mysql.KeyClause) mysql.KeyClause) walkTables {
		return myTable(func(w sqlb.Table) mysql.TableClause {
			return with(mysql.TableIndex(mysql.Index{Name: "wlk_ix"}, sqlb.Col[string](w, "name")))
		})
	}
	same := func(k mysql.KeyClause) mysql.KeyClause { return k }
	words := func(o ...mysql.IndexOption) walkTables {
		return myTable(func(w sqlb.Table) mysql.TableClause {
			k := mysql.TableFulltext(mysql.Index{Name: "wlk_ix"}, sqlb.Col[string](w, "name"))
			if len(o) > 0 {
				k = k.With(o[0], o[1:]...)
			}
			return k
		})
	}
	size := func(typ string, with func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string]) walkTables {
		return myTable(func(w sqlb.Table) ddl.ColumnSpec {
			c := ddl.Column(sqlb.Col[*string](w, "size")).As(ddl.RawType[*string](cmp.Or(typ, "VARCHAR(40)")))
			if with != nil {
				c = with(c)
			}
			return c
		})
	}
	at := func(typ string) walkTables {
		return myTable(func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[*string](w, "at")).As(ddl.RawType[*string](typ))
		})
	}
	n := func(typ string) walkTables {
		return myTable(func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[int32](w, "n")).As(ddl.RawType[int32](typ)).Default(0)
		})
	}
	with := func(c ...myClause) walkTables {
		all := make([]any, len(c))
		for i := range c {
			all[i] = c[i]
		}
		return myTable(all...)
	}
	computed := func(e func(c sqlb.Expr[string]) sqlb.Expr[string]) myClause {
		return func(w sqlb.Table) mysql.TableClause {
			return mysql.GeneratedStored(sqlb.Col[string](w, "size"), e(sqlb.Col[string](w, "name")))
		}
	}
	check := func(more int32, with func(c mysql.CheckClause) mysql.CheckClause) walkTables {
		return myTable(func(w sqlb.Table) mysql.TableClause {
			c := mysql.Check(mysql.TableConstraint{Table: w, Name: "wlk_con"}, sqlb.Greater(sqlb.Col[int32](w, "n"), more))
			if with != nil {
				c = with(c)
			}
			return c
		})
	}
	foreign := func(column, table, ref string, with func(f mysql.ForeignKeyClause) mysql.ForeignKeyClause) walkTables {
		return myTable(func(w sqlb.Table) mysql.TableClause {
			f := mysql.ForeignKey(mysql.TableConstraint{Table: w, Name: "wlk_con"}, mysql.RefPair(sqlb.Col[int64](w, column), sqlb.Col[int64](sqlb.Table{Name: walkPrefix + table}, ref)))
			if with != nil {
				f = with(f)
			}
			return f
		})
	}
	fk := foreign("note", "_notes", "id", nil)
	return map[string]walkCase{
		"index column": {from: indexed, to: myTable(myIndex("size", nil, nil))},
		"index prefix": {from: indexed, to: myTable(func(w sqlb.Table) *mysql.CreateIndexReady {
			return mysql.CreateIndex(mysql.Index{Name: "wlk_ix"}, w).On(mysql.IndexPrefix(sqlb.Col[string](w, "name"), 20))
		})},
		"index unique": {from: indexed, to: myTable(func(w sqlb.Table) *mysql.CreateIndexReady {
			return mysql.CreateIndex(mysql.Index{Name: "wlk_ix"}, w).Unique().On(mysql.IndexKey(sqlb.Col[string](w, "name")))
		})},
		"index order":                  {from: indexed, to: myTable(myIndex("name", func(k mysql.IndexKeyElem[string]) mysql.IndexKeyElem[string] { return k.Desc() }, nil))},
		"index invisible":              {from: indexed, to: option(mysql.IndexInvisible())},
		"index comment":                {from: indexed, to: option(mysql.IndexComment("by name"))},
		"index merge threshold":        {from: indexed, to: option(mysql.IndexComment("MERGE_THRESHOLD=40"))},
		"index key block size":         {from: compressed(), to: compressed(mysql.IndexKeyBlockSize(4))},
		"index expression":             {from: lowered("name"), to: lowered("size"), keeps: "taken as it is without comparing its key"},
		"index expression hidden":      {from: lowered("name"), to: lowered("name", mysql.IndexInvisible())},
		"index expression or column":   {from: indexed, to: lowered("name")},
		"index of the table invisible": {from: inTable(same), to: inTable(func(k mysql.KeyClause) mysql.KeyClause { return k.With(mysql.IndexInvisible()) })},
		"index of the table comment":   {from: inTable(same), to: inTable(func(k mysql.KeyClause) mysql.KeyClause { return k.With(mysql.IndexComment("by name")) }), told: "comment"},
		"index kind":                   {from: inTable(same), to: words(), told: "wlk_ix"},
		"index parser":                 {from: words(), to: words(mysql.IndexWithParser("ngram")), told: "parser"},

		"column type":      {from: plain, to: size("TEXT", nil)},
		"column length":    {from: plain, to: size("VARCHAR(60)", nil)},
		"column set":       {from: size("SET('a', 'b')", nil), to: size("SET('a', 'b', 'c')", nil)},
		"column enum":      {from: plain, to: size("ENUM('a', 'B')", nil)},
		"column enum case": {from: size("ENUM('a', 'b')", nil), to: size("ENUM('a', 'B')", nil)},
		"column precision": {from: at("DATETIME"), to: at("DATETIME(3)")},
		"column number":    {from: plain, to: n("BIGINT")},
		"column decimal":   {from: n("DECIMAL(8,2)"), to: n("DECIMAL(12,4)")},
		"column not null":  {from: plain, to: size("", func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] { return c.NotNull() })},
		"column default":   {from: plain, to: size("", func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] { s := "m"; return c.Default(&s) })},
		"column collation": {from: plain, to: with(func(w sqlb.Table) mysql.TableClause {
			return mysql.ColumnCollate(sqlb.Col[string](w, "size"), "utf8mb4_bin")
		})},
		"column charset": {from: plain, to: with(func(w sqlb.Table) mysql.TableClause {
			return mysql.ColumnCollate(sqlb.Col[string](w, "size"), "latin1_bin")
		})},
		"column comment": {from: plain, to: with(func(w sqlb.Table) mysql.TableClause {
			return mysql.ColumnComment(sqlb.Col[string](w, "size"), "how big")
		})},
		"column invisible": {from: plain, to: with(func(w sqlb.Table) mysql.TableClause { return mysql.ColumnInvisible(sqlb.Col[string](w, "size")) })},
		"column counter":   {from: plain, to: with(func(w sqlb.Table) mysql.TableClause { return mysql.AutoIncrement(sqlb.Col[int64](w, "id")) }), told: "identity"},
		"column generated": {from: with(computed(sqlb.Lower)), to: with(computed(sqlb.Upper))},
		"column on update": {from: plain, spoils: "ALTER TABLE wlk_widgets MODIFY COLUMN `at` DATETIME ON UPDATE CURRENT_TIMESTAMP", told: "on update"},
		"column srid":      {from: at("POINT"), to: at("POINT SRID 4326")},

		"check expression":   {from: check(1, nil), to: check(2, nil)},
		"check not enforced": {from: check(1, nil), to: check(1, mysql.CheckClause.NotEnforced)},

		"foreign key on delete":         {from: fk, to: foreign("note", "_notes", "id", func(f mysql.ForeignKeyClause) mysql.ForeignKeyClause { return f.OnDelete(mysql.RefCascade) }), told: "on delete"},
		"foreign key on update":         {from: fk, to: foreign("note", "_notes", "id", func(f mysql.ForeignKeyClause) mysql.ForeignKeyClause { return f.OnUpdate(mysql.RefCascade) }), told: "on update"},
		"foreign key column":            {from: fk, to: foreign("id", "_notes", "id", nil), told: "foreign key"},
		"foreign key referenced column": {from: fk, to: foreign("note", "_notes", "other", nil), told: "foreign key"},
		"foreign key referenced table":  {from: fk, to: foreign("note", "_widgets", "id", nil), told: "foreign key"},

		"table engine":     {from: plain, to: with(func(sqlb.Table) mysql.TableClause { return mysql.TableEngine(mysql.EngineMyISAM) }), told: "engine"},
		"table row format": {from: plain, to: with(func(sqlb.Table) mysql.TableClause { return mysql.RowFormat(mysql.RowFormatCompact) }), told: "row format"},
		"table option":     {from: plain, to: with(func(sqlb.Table) mysql.TableClause { return mysql.RawTableOption("STATS_PERSISTENT=1") }), told: "stats_persistent"},
		"table partition":  {from: plain, to: with(func(w sqlb.Table) mysql.TableClause { return mysql.PartitionByKey(4, sqlb.Col[int64](w, "id")) }), told: "partition by"},
		"table comment":    {from: plain, to: with(func(sqlb.Table) mysql.TableClause { return mysql.TableComment("what is sold") })},
		"table collation":  {from: plain, to: with(func(sqlb.Table) mysql.TableClause { return mysql.TableCollate("utf8mb4_bin") }), told: "collation"},

		"primary key columns": {from: plain, to: myTable(func(w sqlb.Table) mysql.KeyClause {
			return mysql.PrimaryKey(sqlb.Col[int64](w, "id"), sqlb.Col[int32](w, "n"))
		}), told: "primary key"},
		"primary key comment": {from: plain, to: myTable(func(w sqlb.Table) mysql.KeyClause {
			return mysql.PrimaryKey(sqlb.Col[int64](w, "id")).With(mysql.IndexComment("the key"))
		}), told: "comment"},
	}
}

// TestWalk_MySQL is the walk on MySQL.
func TestWalk_MySQL(t *testing.T) { walkMySQL().walk(t) }

// TestWalk_OldRelease_MySQL is the walk's cases on what an older release of
// contrib/migrate made on MySQL.
func TestWalk_OldRelease_MySQL(t *testing.T) { walkMySQL().oldRelease(t) }

// TestWalk_MoreThanKept_MySQL starts definitions that say more than InnoDB
// keeps, or say it in another way than MySQL prints it: each is at rest.
func TestWalk_MoreThanKept_MySQL(t *testing.T) {
	x := walkMySQL()
	column := func(name, typ string) func(sqlb.Table) ddl.ColumnSpec {
		return func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[*string](w, name)).As(ddl.RawType[*string](typ))
		}
	}
	for what, tb := range map[string]walkTables{
		"key block size": myTable(myIndex("name", nil, func(x *mysql.CreateIndexReady) *mysql.CreateIndexReady {
			return x.With(mysql.IndexKeyBlockSize(4))
		})),
		"method": myTable(func(w sqlb.Table) mysql.TableClause {
			return mysql.TableIndex(mysql.Index{Name: "wlk_ix"}, sqlb.Col[string](w, "name")).Using(mysql.Hash)
		}),
		"datetime": myTable(column("at", "DATETIME(0)")),
		"decimal":  myTable(column("at", "DECIMAL(5)")),
		"float":    myTable(column("at", "FLOAT(30)")),
		"year":     myTable(column("at", "YEAR")),
		"fulltext": myTable(func(w sqlb.Table) mysql.TableClause {
			return mysql.TableFulltext(mysql.Index{Name: "wlk_ix"}, sqlb.Col[string](w, "name"), sqlb.Col[string](w, "size"))
		}),
		"spatial": myTable(func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[string](w, "at")).As(ddl.RawType[string]("POINT SRID 0"))
		}, func(w sqlb.Table) mysql.TableClause {
			return mysql.TableSpatial(mysql.Index{Name: "wlk_ix"}, sqlb.Col[string](w, "at"))
		}),
		"memory key": myTable(func(sqlb.Table) mysql.TableClause { return mysql.TableEngine(mysql.EngineMemory) }, func(w sqlb.Table) mysql.TableClause {
			return mysql.TableIndex(mysql.Index{Name: "wlk_ix"}, sqlb.Col[string](w, "name")).Using(mysql.Hash)
		}),
	} {
		t.Run(what, func(t *testing.T) { x.rest(t, tb) })
	}
}
