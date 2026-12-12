package migrate

import (
	"cmp"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The diff, judged byte for byte without a database: each case is a pair, the
// owner's definitions and the database as the catalogue read it, planned on
// each engine the case names, and the changes, with their SQL, and the
// findings are compared with testdata/diff/plans.golden. Run with
// -update-diff to rewrite the file after a deliberate change, and read the
// diff of it before committing.

var updateDiff = flag.Bool("update-diff", false, "rewrite testdata/diff/plans.golden")

// The columns the cases declare, beside widgetsT and ordersT.
var (
	wID      = sqlb.Col[int64](widgetsT, "id")
	wName    = sqlb.Col[string](widgetsT, "name")
	wColor   = sqlb.Col[*string](widgetsT, "color")
	wSku     = sqlb.Col[string](widgetsT, "sku")
	wQty     = sqlb.Col[int64](widgetsT, "qty")
	wToken   = sqlb.Col[string](widgetsT, "token")
	wWeight  = sqlb.Col[float64](widgetsT, "weight")
	wSeq     = sqlb.Col[int64](widgetsT, "seq")
	oID      = sqlb.Col[int64](ordersT, "id")
	oWidget  = sqlb.Col[int64](ordersT, "widget_id")
	byName   = "widgets_by_name"
	ordersFK = ddl.TableConstraint{Table: ordersT, Name: "orders_widget_fk"}
)

// fixture builds the two tables on one engine: widgets, its key, its name and
// an index on it, with the extra columns and column clauses a case adds, and
// orders, referencing widgets.
type fixture struct {
	engine  string
	d       render.Dialect
	widgets func(extra []ddl.ColumnSpec, pgClauses ...ddl.TableClause[pg.Dialect]) Table
	orders  func() Table
	// defaultSchema is the schema a bare reference means, as the catalogue
	// reports it.
	defaultSchema string
}

// fixtures is one fixture per engine.
var fixtures = []fixture{
	{
		engine: render.DialectPostgres, d: pg.Dialect{}, defaultSchema: "public",
		widgets: func(extra []ddl.ColumnSpec, cl ...ddl.TableClause[pg.Dialect]) Table {
			cols := append([]ddl.ColumnSpec{ddl.Column(wID), ddl.Column(wName)}, extra...)
			return pg.CreateTable(widgetsT).Columns(cols).Clause(append([]ddl.TableClause[pg.Dialect]{pg.PrimaryKey(wID)}, cl...)...).
				Index(pg.CreateIndex(pg.Index{Name: byName}, widgetsT).OnColumns(wName))
		},
		orders: func() Table {
			return pg.CreateTable(ordersT).Column(ddl.Column(oID), ddl.Column(oWidget)).
				Clause(pg.PrimaryKey(oID), pg.ForeignKey(ordersFK, pg.RefPair(oWidget, wID)))
		},
	},
	{
		engine: render.DialectSQLite, d: sqliteddl.Dialect{}, defaultSchema: "main",
		widgets: func(extra []ddl.ColumnSpec, _ ...ddl.TableClause[pg.Dialect]) Table {
			cols := append([]ddl.ColumnSpec{ddl.Column(wID), ddl.Column(wName)}, extra...)
			return sqliteddl.CreateTable(widgetsT).Columns(cols).Clause(sqliteddl.PrimaryKey(wID)).
				Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: byName}, widgetsT).OnColumns(wName))
		},
		orders: func() Table {
			return sqliteddl.CreateTable(ordersT).Column(ddl.Column(oID), ddl.Column(oWidget)).
				Clause(sqliteddl.PrimaryKey(oID), sqliteddl.ForeignKey(ordersFK, sqliteddl.RefPair(oWidget, wID)))
		},
	},
	{
		engine: render.DialectMySQL, d: mysql.Dialect{}, defaultSchema: "app",
		widgets: func(extra []ddl.ColumnSpec, _ ...ddl.TableClause[pg.Dialect]) Table {
			cols := append([]ddl.ColumnSpec{ddl.Column(wID), ddl.Column(wName).As(ddl.RawType[string]("VARCHAR(100)"))}, extra...)
			return mysql.CreateTable(widgetsT).Columns(cols).Clause(mysql.PrimaryKey(wID)).
				Index(mysql.CreateIndex(mysql.Index{Name: byName}, widgetsT).OnColumns(wName))
		},
		orders: func() Table {
			return mysql.CreateTable(ordersT).Column(ddl.Column(oID), ddl.Column(oWidget)).
				Clause(mysql.PrimaryKey(oID), mysql.ForeignKey(ordersFK, mysql.RefPair(oWidget, wID)))
		},
	},
}

// describe is t's description, failing the test on an error.
func describe(t *testing.T, tbl Table) schema.Table {
	t.Helper()
	desc, err := tbl.Describe()
	if err != nil {
		t.Fatal(err)
	}
	return desc
}

// liveOf is the catalogue's reading of a table exactly as its declaration
// creates it on the fixture's engine: the type each engine reports, the
// nullability it gives a key column, references qualified with the default
// schema. A case then changes it to the database it means.
func liveOf(t *testing.T, f fixture, tbl Table) catalog.Table {
	t.Helper()
	desc := describe(t, tbl)
	lt := catalog.Table{Schema: f.defaultSchema, Name: desc.Name, PrimaryKey: desc.PrimaryKey, Comment: desc.Comment, EstimatedRows: -1}
	for _, c := range desc.Columns {
		lc := catalog.Column{Name: c.Name, Nullable: declaredNullable(f.engine, desc, c), Identity: c.Identity, Generated: c.Generated, Comment: c.Comment}
		spelling := c.Raw
		if spelling == "" {
			spelling, _ = schema.EngineType(f.engine, c.Type)
		}
		spelling = strings.ToLower(spelling)
		switch f.engine {
		case render.DialectPostgres:
			lc.Type = map[string]string{"bigint": "bigint", "text": "text", "double precision": "double precision", "timestamptz": "timestamp with time zone"}[spelling]
		case render.DialectMySQL:
			lc.Type, _, _ = strings.Cut(spelling, "(")
			lc.ColumnType = spelling
		default:
			lc.Type = spelling
		}
		if c.Default != "" {
			def := c.Default
			lc.Default = &def
		}
		lt.Columns = append(lt.Columns, lc)
	}
	lt.Indexes = slices.Clone(desc.Indexes)
	lt.EngineIndexes = slices.Clone(desc.EngineIndexes)
	lt.Checks = slices.Clone(desc.Checks)
	for _, fk := range desc.ForeignKeys {
		fk.RefTable = f.defaultSchema + "." + fk.RefTable
		if f.engine == render.DialectSQLite {
			fk.Name = ""
		}
		lt.ForeignKeys = append(lt.ForeignKeys, fk)
		if f.engine == render.DialectMySQL {
			lt.Indexes = append(lt.Indexes, schema.Index{Name: fk.Name, Columns: fk.Columns})
		}
	}
	return lt
}

// ownedOf is c with its tables described, as validation builds it.
func ownedOf(t *testing.T, c Contribution) owned {
	t.Helper()
	o := owned{c: c, label: c.Owner}
	for _, tbl := range c.Tables {
		o.tables = append(o.tables, ownedTable{def: tbl, desc: describe(t, tbl)})
	}
	return o
}

// recordedOf is the recorded state of c as its state row holds it.
func recordedOf(t *testing.T, d render.Dialect, c Contribution) recordedState {
	t.Helper()
	text, err := ownerState(d, c)
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseState(text)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// diffCase is one definition pair. build gives, on one engine, the owner's
// contribution, the database as read, what canonicalise answered and the
// recorded state; a nil engines list means every engine.
type diffCase struct {
	name    string
	engines []string
	// allowTypeChange is the run's Config.AllowTypeChange.
	allowTypeChange bool
	// allowDrop is the run's Config.AllowDrop.
	allowDrop bool
	build     func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState)
}

// planned is the owner's plan as session.plan makes it from live: its
// renames, then the diff against the snapshot as it reads once they ran.
func planned(t *testing.T, o owned, live catalog.Snapshot, canon canonical, prev recordedState, cfg Config) ([]change, []Finding) {
	t.Helper()
	h, err := newHints(descriptions(o.tables), o.c.Renames, o.c.Retired)
	if err != nil {
		t.Fatal(err)
	}
	r := planRenames(o, live, h, referencesOf([]owned{o}), cfg)
	changes, findings := diff(o, r.after, canon, prev, cfg)
	return append(r.changes, changes...), append(r.findings, findings...)
}

// ptr is a pointer to v.
func ptr[T any](v T) *T { return &v }

// snapshot is a snapshot of the given tables in the fixture's default schema.
func snapshot(f fixture, tables ...catalog.Table) catalog.Snapshot {
	s := catalog.Snapshot{DefaultSchema: f.defaultSchema, Tables: map[string]catalog.Table{}}
	for _, lt := range tables {
		s.Tables[lt.Name] = lt
	}
	return s
}

// widgetsOwner is acme/widgets at generation 2 with the given tables.
func widgetsOwner(tables ...Table) Contribution {
	return Contribution{Owner: "acme/widgets", Generation: 2, Tables: tables}
}

// noCanon is a canonicalise that answered nothing.
var noCanon = canonical{}

// postgresOnly names the Postgres fixture alone, for the cases of a change only
// Postgres makes in phase 1.
var postgresOnly = []string{render.DialectPostgres}

// mysqlOnly names the MySQL fixture alone, for MySQL's table options.
var mysqlOnly = []string{render.DialectMySQL}

// mysqlWidgetsWithOptions is the MySQL fixture's widgets with its default
// charset and collation stated.
func mysqlWidgetsWithOptions(charset, collation string) Table {
	return mysql.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName).As(ddl.RawType[string]("VARCHAR(100)"))).
		Clause(mysql.PrimaryKey(wID), mysql.DefaultCharset(charset), mysql.TableCollate(collation)).
		Index(mysql.CreateIndex(mysql.Index{Name: byName}, widgetsT).OnColumns(wName))
}

// narrowedQty is widgets with qty declared integer, which the owner recorded,
// over a live bigint: a narrowing.
func narrowedQty(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
	c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wQty).As(ddl.RawType[int64]("integer"))}))
	lt := liveOf(t, f, c.Tables[0])
	lt.Columns[2].Type, lt.Columns[2].ColumnType = "bigint", "bigint"
	return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
}

// diffCases are the definition pairs, one per row of the planner's table of
// changes this release writes or refuses.
var diffCases = []diffCase{
	{name: "an empty database: both tables created, widgets first", build: func(_ *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.orders(), f.widgets(nil))
		return c, snapshot(f), noCanon, recordedState{}
	}},
	{name: "nothing differs: an empty plan", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil), f.orders())
		return c, snapshot(f, liveOf(t, f, c.Tables[0]), liveOf(t, f, c.Tables[1])), noCanon, recordedState{}
	}},
	{name: "add a nullable column", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}))
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedOf(t, f.d, widgetsOwner(f.widgets(nil)))
	}},
	{name: "add a NOT NULL column with a literal default", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSku).Default("")}))
		canon := canonical{rewrites: map[columnKey]rewrite{{table: "widgets", column: "sku"}: {}}}
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), canon, recordedState{}
	}},
	{name: "add a NOT NULL column with no default: refused", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor), ddl.Column(wQty)}))
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedState{}
	}},
	{name: "add a column with an expression default", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wToken).DefaultExpr(sqlb.Lower(sqlb.Literal[string]("'X'")))}))
		canon := canonical{rewrites: map[columnKey]rewrite{{table: "widgets", column: "token"}: {}}}
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), canon, recordedState{}
	}},
	{name: "add a column with a volatile default: flagged", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wWeight).DefaultExpr(pg.Random())}))
		canon := canonical{rewrites: map[columnKey]rewrite{{table: "widgets", column: "weight"}: {rewrites: true, why: "the default is volatile, so Postgres computes it for every row"}}}
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), canon, recordedState{}
	}},
	{name: "add a column whose default was not measured: flagged", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wWeight).DefaultExpr(pg.Random())}))
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedState{}
	}},
	{name: "add an identity column: flagged", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSeq)}, pg.Identity(wSeq, pg.ByDefault)))
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedState{}
	}},
	{name: "a table that is not the engine's builder: created, but not altered", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		w := f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)})
		desc := describe(t, w)
		script, err := w.Build()
		if err != nil {
			t.Fatal(err)
		}
		orders := f.orders()
		ordersScript, err := orders.Build()
		if err != nil {
			t.Fatal(err)
		}
		c := widgetsOwner(definedTable{t: desc, d: f.d, script: script}, definedTable{t: describe(t, orders), d: f.d, script: ordersScript})
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedState{}
	}},
	{name: "adopting a column of another type: refused", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[0].Type, lt.Columns[0].ColumnType = "text", "text"
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a recorded column whose type changed", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[0].Type, lt.Columns[0].ColumnType = "text", "text"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a raw type adopted: compared by meaning, an integer over a bigint refused", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wQty).As(ddl.RawType[int64]("integer")), ddl.Column(wSku).As(ddl.RawType[string]("VARCHAR(20)"))}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Type, lt.Columns[2].ColumnType = "bigint", "bigint"
		lt.Columns[3].Type, lt.Columns[3].ColumnType = "character varying", "character varying(20)"
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a raw type MySQL prints in another spelling: not compared, reported", engines: []string{render.DialectMySQL}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wQty).As(ddl.RawType[int64]("INTEGER"))}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Type, lt.Columns[2].ColumnType = "int", "int"
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "recorded columns widened: a wider integer rewrites, a longer varchar, varchar to text and a wider numeric in place", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wQty), ddl.Column(wSku).As(ddl.RawType[string]("varchar(40)")), ddl.Column(wWeight).As(ddl.RawType[float64]("numeric(12,2)"))}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[1].Type, lt.Columns[1].ColumnType, lt.Columns[1].Collation = "character varying", "character varying(20)", "pg_catalog.default"
		lt.Columns[2].Type, lt.Columns[2].ColumnType = "integer", "integer"
		lt.Columns[3].Type, lt.Columns[3].ColumnType, lt.Columns[3].Collation = "character varying", "character varying(20)", "pg_catalog.default"
		lt.Columns[4].Type, lt.Columns[4].ColumnType = "numeric", "numeric(10,2)"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded raw column narrowed: refused without AllowTypeChange", engines: postgresOnly, build: narrowedQty},
	{name: "a recorded raw column narrowed under AllowTypeChange: converted, checked, breaking", engines: postgresOnly, allowTypeChange: true, build: narrowedQty},
	{name: "a type change that would drop the column's collation: refused", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSku).As(ddl.RawType[string]("varchar(40)"))}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Type, lt.Columns[2].ColumnType, lt.Columns[2].Collation = "character varying", "character varying(20)", "pg_catalog.C"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a type change keeps a declared collation", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSku).As(ddl.RawType[string]("varchar(40)"))}, pg.ColumnCollate(wSku, "C")))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Type, lt.Columns[2].ColumnType, lt.Columns[2].Collation, lt.Columns[2].CollationVisible = "character varying", "character varying(20)", "pg_catalog.C", true
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a table whose default charset and collation are the declared ones", engines: mysqlOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(mysqlWidgetsWithOptions("utf8", "UTF8_BIN"))
		lt := liveOf(t, f, c.Tables[0])
		lt.Charset, lt.Collation = "utf8mb3", "utf8mb3_bin"
		lt.Columns[1].Collation = "utf8mb3_bin"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a table whose default charset and collation drifted: refused", engines: mysqlOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(mysqlWidgetsWithOptions("utf8mb4", "utf8mb4_bin"))
		lt := liveOf(t, f, c.Tables[0])
		lt.Charset, lt.Collation = "latin1", "latin1_swedish_ci"
		lt.Columns[1].Collation = "latin1_swedish_ci"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a column collation the definition does not state: reported", engines: mysqlOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Charset, lt.Collation = "utf8mb4", "utf8mb4_0900_ai_ci"
		lt.Columns[1].Collation = "utf8mb4_bin"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a column with the table's default collation: nothing", engines: mysqlOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Charset, lt.Collation = "utf8mb4", "utf8mb4_0900_ai_ci"
		lt.Columns[1].Collation = "UTF8MB4_0900_AI_CI"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a column with the database's default collation: nothing", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[1].Collation = "pg_catalog.default"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded column's declared collation changed: alter collation, the keys checked, breaking", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		from, to := collationsOf(f)
		c := widgetsOwner(skuCollated(f, to, "VARCHAR(40)"))
		lt := liveOf(t, f, c.Tables[0])
		liveCollation(f, &lt, from, "varchar(40)")
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, widgetsOwner(skuCollated(f, from, "VARCHAR(40)")))
	}},
	{name: "a declared collation the definition did not change, the column's drifted: refused (reported where none was declared)", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		from, to := collationsOf(f)
		c := widgetsOwner(skuCollated(f, from, "VARCHAR(40)"))
		lt := liveOf(t, f, c.Tables[0])
		liveCollation(f, &lt, to, "varchar(40)")
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a column already given the newly declared collation: nothing", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		from, to := collationsOf(f)
		c := widgetsOwner(skuCollated(f, to, "VARCHAR(40)"))
		lt := liveOf(t, f, c.Tables[0])
		liveCollation(f, &lt, to, "varchar(40)")
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, widgetsOwner(skuCollated(f, from, "VARCHAR(40)")))
	}},
	{name: "a declared collation changed while the column holds a third: refused", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(skuCollated(f, "POSIX", "VARCHAR(40)"))
		lt := liveOf(t, f, c.Tables[0])
		liveCollation(f, &lt, "C", "varchar(40)")
		lt.Columns[2].Collation, lt.Columns[2].CollationVisible = "public.other", false
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, widgetsOwner(skuCollated(f, "C", "VARCHAR(40)")))
	}},
	{name: "a declared collation changed with the column's type: folded into the type change, one statement", engines: []string{render.DialectPostgres, render.DialectMySQL}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		from, to := collationsOf(f)
		c := widgetsOwner(skuCollated(f, to, "VARCHAR(80)"))
		lt := liveOf(t, f, c.Tables[0])
		liveCollation(f, &lt, from, "varchar(40)")
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, widgetsOwner(skuCollated(f, from, "VARCHAR(40)")))
	}},
	{name: "a type change on a column a view uses: refused", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wQty)}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Type, lt.Columns[2].ColumnType = "integer", "integer"
		lt.Dependents = []catalog.Dependent{{Column: "qty", Kind: catalog.DependentView, Table: "public.widget_totals", Name: "widget_totals"}}
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded column whose nullability and default changed", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSku).Default("")}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Nullable, lt.Columns[2].Default = true, nil
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded literal default dropped", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSku)}))
		lt := liveOf(t, f, f.widgets([]ddl.ColumnSpec{ddl.Column(wSku).Default("x")}))
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded column made nullable", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Nullable = false
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "adopting a column whose nullability differs: refused", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSku)}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Nullable = true
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "an expression default the catalogue prints otherwise, unchanged since the recorded state: nothing", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{expiresIn("1 day")}))
		return c, snapshot(f, reprintedExpiry(t, f, "1 day")), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "an expression default changed since the recorded state: set", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{expiresIn("7 days")}))
		return c, snapshot(f, reprintedExpiry(t, f, "1 day")), noCanon, recordedOf(t, f.d, widgetsOwner(f.widgets([]ddl.ColumnSpec{expiresIn("1 day")})))
	}},
	{name: "an expression default adopted that may differ: reported", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{expiresIn("1 day")}))
		return c, snapshot(f, reprintedExpiry(t, f, "1 day")), noCanon, recordedState{}
	}},
	{name: "set not null resumed: the temporary check left NOT VALID", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c, lt := skuWithTemporaryCheck(t, f, true)
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "set not null resumed: the temporary check left validated", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c, lt := skuWithTemporaryCheck(t, f, false)
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a temporary check left on a column now declared nullable: dropped", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Checks = append(lt.Checks, schema.Check{Name: "widgets_color_sqlb_nn", Expr: "color IS NOT NULL"})
		lt.NotValid = []string{"widgets_color_sqlb_nn"}
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "undeclared objects: reported and left in place", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns = append(lt.Columns, catalog.Column{Name: "legacy", Type: "text", Nullable: true}, catalog.Column{Name: "notes", Type: "text", Nullable: true})
		lt.Indexes = append(lt.Indexes, schema.Index{Name: "widgets_by_legacy", Columns: []string{"legacy"}})
		lt.Checks = append(lt.Checks, schema.Check{Name: "widgets_name_ok", Expr: "name <> ''"})
		fk := schema.ForeignKey{Name: "widgets_self_fk", Columns: []string{"legacy"}, RefTable: f.defaultSchema + ".widgets", RefColumns: []string{"name"}}
		if f.engine == render.DialectSQLite {
			fk.Name = ""
		}
		lt.ForeignKeys = append(lt.ForeignKeys, fk)
		c.Retired = []Retirement{RetireColumn(widgetsT, "legacy")}
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "retired objects under AllowDrop: the drop phase's, so not reported; the undeclared ones are", allowDrop: true, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns = append(lt.Columns, catalog.Column{Name: "legacy", Type: "text", Nullable: true}, catalog.Column{Name: "notes", Type: "text", Nullable: true})
		lt.Indexes = append(lt.Indexes, schema.Index{Name: "widgets_by_legacy", Columns: []string{"legacy"}}, schema.Index{Name: "widgets_legacy_key", Columns: []string{"legacy"}, Unique: true})
		lt.Checks = append(lt.Checks, schema.Check{Name: "widgets_name_ok", Expr: "name <> ''"})
		c.Retired = []Retirement{
			RetireColumn(widgetsT, "legacy"), RetireIndex(widgetsT, "widgets_by_legacy"),
			RetireConstraint(ddl.TableConstraint{Table: widgetsT, Name: "widgets_name_ok"}), RetireConstraint(ddl.TableConstraint{Table: widgetsT, Name: "widgets_legacy_key"}),
			RetireTable(sqlb.Table{Name: "widget_tags"}),
		}
		tags := catalog.Table{Name: "widget_tags", Schema: f.defaultSchema, Columns: []catalog.Column{{Name: "id", Type: "integer"}}}
		return c, snapshot(f, lt, tags), noCanon, recordedState{}
	}},
	{name: "an index the database has under another name: refused, RenameIndex suggested", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Indexes[0].Name = "idx_widgets_name"
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a missing index", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Indexes = nil
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "an invalid index", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.InvalidIndexes = []catalog.InvalidIndex{{Name: byName, Ready: true}}
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a missing unique partial index, built concurrently", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(indexedWidgets(nil, pg.CreateIndex(pg.Index{Name: "widgets_sku"}, widgetsT).Unique().Concurrently().OnColumns(wSku).Where(sqlb.IsNotNull(wColor))))
		lt := liveOf(t, f, indexedWidgets(nil))
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a missing index, its temporary name left by an interrupted replace", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Indexes[0].Name = identifierLimits[render.DialectPostgres].temporaryIndexName(byName)
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded index whose columns changed: replaced", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(indexedWidgets(nil, pg.CreateIndex(pg.Index{Name: "widgets_by_sku"}, widgetsT).OnColumns(wSku, wColor)))
		lt := liveOf(t, f, indexedWidgets(nil, pg.CreateIndex(pg.Index{Name: "widgets_by_sku"}, widgetsT).OnColumns(wSku)))
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded concurrent index made unique, its interrupted replace left behind", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(indexedWidgets(nil, pg.CreateIndex(pg.Index{Name: "widgets_by_sku"}, widgetsT).Unique().Concurrently().OnColumns(wSku)))
		lt := liveOf(t, f, indexedWidgets(nil, pg.CreateIndex(pg.Index{Name: "widgets_by_sku"}, widgetsT).OnColumns(wSku)))
		lt.Indexes = append(lt.Indexes, schema.Index{Name: "widgets_by_sku_sqlb_new", Columns: []string{"sku"}, Unique: true})
		lt.InvalidIndexes = []catalog.InvalidIndex{{Name: "widgets_by_sku_sqlb_new"}}
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a recorded 63-byte index whose columns changed, its interrupted replace left behind: built under a cut temporary name", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		long := "widgets_by_sku_and_color_" + strings.Repeat("x", 38)
		c := widgetsOwner(indexedWidgets(nil, pg.CreateIndex(pg.Index{Name: long}, widgetsT).OnColumns(wSku, wColor)))
		lt := liveOf(t, f, indexedWidgets(nil, pg.CreateIndex(pg.Index{Name: long}, widgetsT).OnColumns(wSku)))
		lt.Indexes = append(lt.Indexes, schema.Index{Name: identifierLimits[render.DialectPostgres].temporaryIndexName(long), Columns: []string{"sku", "color"}})
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "engine indexes: one missing, one invalid", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(indexedWidgets(nil,
			pg.CreateIndex(pg.Index{Name: "widgets_lower_name"}, widgetsT).On(pg.IndexExpr(sqlb.Lower(wName))),
			pg.CreateIndex(pg.Index{Name: "widgets_lower_sku"}, widgetsT).Concurrently().On(pg.IndexExpr(sqlb.Lower(wSku)))))
		lt := liveOf(t, f, indexedWidgets(nil))
		lt.EngineIndexes = []schema.EngineIndexRef{{Name: "widgets_lower_sku"}}
		lt.InvalidIndexes = []catalog.InvalidIndex{{Name: "widgets_lower_sku", Ready: false}}
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a missing UNIQUE constraint: added as a constraint", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(indexedWidgets([]ddl.TableClause[pg.Dialect]{pg.Unique(ddl.TableConstraint{Table: widgetsT, Name: "widgets_sku_key"}, wSku)}))
		return c, snapshot(f, liveOf(t, f, indexedWidgets(nil))), noCanon, recordedState{}
	}},
	{name: "a recorded UNIQUE constraint whose columns changed: refused", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(indexedWidgets([]ddl.TableClause[pg.Dialect]{pg.Unique(ddl.TableConstraint{Table: widgetsT, Name: "widgets_sku_key"}, wSku, wColor)}))
		lt := liveOf(t, f, indexedWidgets([]ddl.TableClause[pg.Dialect]{pg.Unique(ddl.TableConstraint{Table: widgetsT, Name: "widgets_sku_key"}, wSku)}))
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a missing index on a table that is not the engine's builder: refused", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		w := f.widgets(nil)
		script, err := w.Build()
		if err != nil {
			t.Fatal(err)
		}
		c := widgetsOwner(definedTable{t: describe(t, w), d: f.d, script: script})
		lt := liveOf(t, f, w)
		lt.Indexes = nil
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a renamed column whose old name the database has", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}))
		c.Renames = []Rename{RenameColumn(wColor, "colour")}
		lt := liveOf(t, f, f.widgets(nil))
		old := liveOf(t, f, c.Tables[0]).Columns[2]
		old.Name = "colour"
		lt.Columns = append(lt.Columns, old)
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a column dropped and one of its type added, no hint: added, the hint suggested", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Name = "colour"
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a column dropped and one of another type added, no hint: added, nothing suggested", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Name, lt.Columns[2].Type = "colour", "bigint"
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a renamed table, its primary key and a foreign key to it", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil), f.orders())
		c.Renames = []Rename{RenameTable(widgetsT, "old_widgets")}
		w := liveOf(t, f, c.Tables[0])
		w.Name, w.PrimaryKeyName = "old_widgets", "old_widgets_pkey"
		o := liveOf(t, f, c.Tables[1])
		o.ForeignKeys[0].RefTable = "public.old_widgets"
		return c, snapshot(f, w, o), noCanon, recordedOf(t, f.d, widgetsOwner(f.widgets(nil), f.orders()))
	}},
	{name: "a renamed table whose primary key has a name of its own: the key keeps it", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		c.Renames = []Rename{RenameTable(widgetsT, "old_widgets")}
		w := liveOf(t, f, c.Tables[0])
		w.Name, w.PrimaryKeyName = "old_widgets", "widgets_key"
		return c, snapshot(f, w), noCanon, recordedState{}
	}},
	{name: "a renamed table, column, index, foreign key and check, each from its hint", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		ix := pg.CreateIndex(pg.Index{Name: "widgets_by_sku"}, widgetsT).OnColumns(wSku)
		w := checkedWidgets(qtyPositive()).(*ddl.CreateTableReady[pg.Dialect]).Index(ix)
		c := widgetsOwner(w, f.orders())
		c.Renames = []Rename{
			RenameTable(widgetsT, "old_widgets"),
			RenameColumn(wSku, "code"),
			RenameIndex(ix, "widgets_by_code"),
			RenameConstraint(ddl.TableConstraint{Table: widgetsT, Name: "widgets_qty_positive"}, "widgets_qty_check"),
			RenameConstraint(ordersFK, "orders_widgets_fkey"),
		}
		lw := liveOf(t, f, w)
		lw.Name, lw.PrimaryKeyName = "old_widgets", "old_widgets_pkey"
		lw.Columns[2].Name = "code"
		lw.Indexes[0].Name, lw.Indexes[0].Columns = "widgets_by_code", []string{"code"}
		lw.Checks[0].Name = "widgets_qty_check"
		lo := liveOf(t, f, c.Tables[1])
		lo.ForeignKeys[0].Name, lo.ForeignKeys[0].RefTable = "orders_widgets_fkey", "public.old_widgets"
		return c, snapshot(f, lw, lo), noCanon, recordedState{}
	}},
	{name: "a renamed column whose default changed in the same generation: set, not refused as adopted", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor).Default(ptr("red"))}))
		c.Renames = []Rename{RenameColumn(wColor, "colour")}
		before := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(sqlb.Col[*string](widgetsT, "colour"))}))
		lt := liveOf(t, f, before.Tables[0])
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, before)
	}},
	{name: "a table under both its name and its old name: refused", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		c.Renames = []Rename{RenameTable(widgetsT, "old_widgets")}
		w, old := liveOf(t, f, c.Tables[0]), liveOf(t, f, c.Tables[0])
		old.Name = "old_widgets"
		return c, snapshot(f, w, old), noCanon, recordedState{}
	}},
	{name: "a column under both its name and its old name: refused", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}))
		c.Renames = []Rename{RenameColumn(wColor, "colour")}
		lt := liveOf(t, f, c.Tables[0])
		old := lt.Columns[2]
		old.Name = "colour"
		lt.Columns = append(lt.Columns, old)
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "an index, a check and a foreign key each under both names: refused", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		ix := pg.CreateIndex(pg.Index{Name: "widgets_by_sku"}, widgetsT).OnColumns(wSku)
		w := checkedWidgets(qtyPositive()).(*ddl.CreateTableReady[pg.Dialect]).Index(ix)
		c := widgetsOwner(w, f.orders())
		c.Renames = []Rename{
			RenameIndex(ix, "widgets_by_code"),
			RenameConstraint(ddl.TableConstraint{Table: widgetsT, Name: "widgets_qty_positive"}, "widgets_qty_check"),
			RenameConstraint(ordersFK, "orders_widgets_fkey"),
		}
		lw := liveOf(t, f, w)
		ixOld, ckOld := lw.Indexes[0], lw.Checks[0]
		ixOld.Name, ckOld.Name = "widgets_by_code", "widgets_qty_check"
		lw.Indexes, lw.Checks = append(lw.Indexes, ixOld), append(lw.Checks, ckOld)
		lo := liveOf(t, f, c.Tables[1])
		fkOld := lo.ForeignKeys[0]
		fkOld.Name = "orders_widgets_fkey"
		lo.ForeignKeys = append(lo.ForeignKeys, fkOld)
		return c, snapshot(f, lw, lo), noCanon, recordedOf(t, f.d, widgetsOwner(w, f.orders()))
	}},
	{name: "a primary key that differs: refused", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.PrimaryKey = []string{"id", "name"}
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "an identity the database lacks: refused", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSeq)}, pg.Identity(wSeq, pg.ByDefault)))
		lt := liveOf(t, f, c.Tables[0])
		lt.Columns[2].Identity = schema.IdentityNone
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a unique constraint SQLite reports under its own name", engines: []string{render.DialectSQLite}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		w := sqliteddl.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName)).
			Clause(sqliteddl.PrimaryKey(wID), sqliteddl.Unique(wName).Named(ddl.TableConstraint{Table: widgetsT, Name: "widgets_name_key"}))
		c := widgetsOwner(w)
		lt := liveOf(t, f, w)
		lt.Indexes[0].Name = "sqlite_autoindex_widgets_1"
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a partial index the engine reprints: the same by the engine's answer", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c, lt, pair := partialIndex(t, f)
		canon := canonical{predicates: map[predicatePair]predicateVerdict{pair: {match: catalog.PredicateSame}}}
		return c, snapshot(f, lt), canon, recordedState{}
	}},
	{name: "a partial index the engine was not asked about: adopted, reported", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c, lt, _ := partialIndex(t, f)
		return c, snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a partial index whose predicate differs: refused", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c, lt, pair := partialIndex(t, f)
		canon := canonical{predicates: map[predicatePair]predicateVerdict{pair: {match: catalog.PredicateDifferent}}}
		return c, snapshot(f, lt), canon, recordedState{}
	}},
	{name: "a foreign key the database has differently", engines: []string{render.DialectPostgres, render.DialectMySQL}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil), f.orders())
		lo := liveOf(t, f, c.Tables[1])
		lo.ForeignKeys[0].OnDelete = schema.Cascade
		return c, snapshot(f, liveOf(t, f, c.Tables[0]), lo), noCanon, recordedState{}
	}},
	{name: "a foreign key held NOT VALID", engines: []string{render.DialectPostgres}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil), f.orders())
		lo := liveOf(t, f, c.Tables[1])
		lo.NotValid = []string{"orders_widget_fk"}
		return c, snapshot(f, liveOf(t, f, c.Tables[0]), lo), noCanon, recordedState{}
	}},
	{name: "a missing foreign key: added NOT VALID, then validated, both checked for orphans", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil), f.orders())
		lo := liveOf(t, f, c.Tables[1])
		lo.ForeignKeys, lo.Indexes = nil, nil
		return c, snapshot(f, liveOf(t, f, c.Tables[0]), lo), noCanon, recordedState{}
	}},
	{name: "a missing foreign key beside a column another table gains: the constraint runs after it", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor)}), f.orders())
		lo := liveOf(t, f, c.Tables[1])
		lo.ForeignKeys = nil
		return c, snapshot(f, liveOf(t, f, f.widgets(nil)), lo), noCanon, recordedState{}
	}},
	{name: "a missing foreign key declared NOT ENFORCED: added plainly, nothing to validate", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		o := pg.CreateTable(ordersT).Column(ddl.Column(oID), ddl.Column(oWidget)).
			Clause(pg.PrimaryKey(oID), pg.ForeignKey(ordersFK, pg.RefPair(oWidget, wID)).NotEnforced())
		c := widgetsOwner(f.widgets(nil), o)
		lo := liveOf(t, f, o)
		lo.ForeignKeys = nil
		return c, snapshot(f, liveOf(t, f, c.Tables[0]), lo), noCanon, recordedState{}
	}},
	{name: "missing checks: a pg.Check, a portable ddl.OneOf, and one NOT ENFORCED", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(checkedWidgets(qtyPositive(), skuKnown(), pg.Check(ddl.TableConstraint{Table: widgetsT, Name: "widgets_qty_small"}, sqlb.Less(wQty, 1000)).NotEnforced()))
		return c, snapshot(f, liveOf(t, f, checkedWidgets())), noCanon, recordedState{}
	}},
	{name: "a missing check on MySQL: not in phase 1", engines: []string{render.DialectMySQL}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		w := mysql.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wQty)).Clause(mysql.PrimaryKey(wID)).
			Constraint(ddl.Check(ddl.TableConstraint{Table: widgetsT, Name: "widgets_qty_positive"}, sqlb.Greater(wQty, 0)))
		lt := liveOf(t, f, w)
		lt.Checks = nil
		return widgetsOwner(w), snapshot(f, lt), noCanon, recordedState{}
	}},
	{name: "a recorded check whose predicate changed: dropped and added NOT VALID, then validated", engines: postgresOnly, build: changedCheck(true)},
	{name: "adopting a check whose predicate differs: refused", engines: postgresOnly, build: changedCheck(false)},
	{name: "a check held NOT VALID: validated, not added again", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(checkedWidgets(qtyPositive()))
		lt := liveOf(t, f, c.Tables[0])
		lt.NotValid = []string{"widgets_qty_positive"}
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "a missing check on a table that is not the engine's builder: refused", engines: postgresOnly, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		w := checkedWidgets(qtyPositive())
		script, err := w.Build()
		if err != nil {
			t.Fatal(err)
		}
		return widgetsOwner(definedTable{t: describe(t, w), d: f.d, script: script}), snapshot(f, liveOf(t, f, checkedWidgets())), noCanon, recordedState{}
	}},
	{name: "comments declared on an empty database: created with the table", build: func(_ *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		return widgetsOwner(commented(f, nil, "things for sale", "shown on the label")), snapshot(f), noCanon, recordedState{}
	}},
	{name: "a column declared with a comment: added with it", engines: []string{render.DialectPostgres, render.DialectMySQL}, build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		color := []ddl.ColumnSpec{ddl.Column(wColor)}
		w := mysql.CreateTable(widgetsT).Columns(append([]ddl.ColumnSpec{ddl.Column(wID), ddl.Column(wName).As(ddl.RawType[string]("VARCHAR(100)"))}, color...)).
			Clause(mysql.PrimaryKey(wID), mysql.ColumnComment(wColor, "as painted")).Index(mysql.CreateIndex(mysql.Index{Name: byName}, widgetsT).OnColumns(wName))
		c := widgetsOwner(w)
		if f.engine == render.DialectPostgres {
			c = widgetsOwner(f.widgets(color, pg.ColumnComment(wColor, "as painted")))
		}
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedOf(t, f.d, widgetsOwner(f.widgets(nil)))
	}},
	{name: "a recorded table whose comments changed: set", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(commented(f, nil, "things for sale", "shown on the label"))
		return c, snapshot(f, liveOf(t, f, commented(f, nil, "old", "it's old"))), noCanon, recordedOf(t, f.d, c)
	}},
	{name: "adopting a table without the comments it declares: set, not refused", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(commented(f, nil, "things for sale", "shown on the label"))
		return c, snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedState{}
	}},
	{name: "comments the database has and no definition declares: reported, left in place", build: func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Comment, lt.Columns[1].Comment = "written by hand", "also by hand"
		return c, snapshot(f, lt), noCanon, recordedOf(t, f.d, c)
	}},
}

// wExpires is a column whose default is an expression Postgres prints in a
// form of its own.
var wExpires = sqlb.Col[time.Time](widgetsT, "expires_at")

// expiresIn is expires_at with the default now() + interval '<span>'.
func expiresIn(span string) ddl.ColumnSpec {
	return ddl.Column(wExpires).DefaultExpr(sqlb.Literal[time.Time]("now() + interval '" + span + "'"))
}

// reprintedExpiry is the fixture's widgets with expires_at as Postgres's
// catalogue prints a default of now() + interval '<span>':
// (now() + '<span>'::interval), which no normalisation of the two texts
// makes equal.
func reprintedExpiry(t *testing.T, f fixture, span string) catalog.Table {
	t.Helper()
	lt := liveOf(t, f, f.widgets([]ddl.ColumnSpec{expiresIn(span)}))
	printed := "(now() + '" + span + "'::interval)"
	lt.Columns[2].Default = &printed
	return lt
}

// skuWithTemporaryCheck is widgets declaring sku NOT NULL over a live sku
// that is still nullable, with the temporary check of an interrupted SET NOT
// NULL left NOT VALID or validated.
func skuWithTemporaryCheck(t *testing.T, f fixture, notValid bool) (Contribution, catalog.Table) {
	t.Helper()
	c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wSku)}))
	lt := liveOf(t, f, c.Tables[0])
	lt.Columns[2].Nullable = true
	lt.Checks = append(lt.Checks, schema.Check{Name: "widgets_sku_sqlb_nn", Expr: "sku IS NOT NULL"})
	if notValid {
		lt.NotValid = []string{"widgets_sku_sqlb_nn"}
	}
	return c, lt
}

// commented is the fixture's widgets with a table comment and a comment on
// its name column, each left out when empty, and the extra columns, declared
// the engine's way: Postgres's COMMENT ON clauses, MySQL's inline ones. SQLite
// has no comment to declare, so its table is the plain one described as if
// another source had given it the comments, which the diff must never judge.
func commented(f fixture, extra []ddl.ColumnSpec, table, name string) Table {
	switch f.engine {
	case render.DialectPostgres:
		var cl []ddl.TableClause[pg.Dialect]
		if table != "" {
			cl = append(cl, pg.TableComment(widgetsT, table))
		}
		if name != "" {
			cl = append(cl, pg.ColumnComment(wName, name))
		}
		return f.widgets(extra, cl...)
	case render.DialectMySQL:
		cl := []ddl.TableClause[mysql.Dialect]{mysql.PrimaryKey(wID)}
		if table != "" {
			cl = append(cl, mysql.TableComment(table))
		}
		if name != "" {
			cl = append(cl, mysql.ColumnComment(wName, name))
		}
		cols := append([]ddl.ColumnSpec{ddl.Column(wID), ddl.Column(wName).As(ddl.RawType[string]("VARCHAR(100)"))}, extra...)
		return mysql.CreateTable(widgetsT).Columns(cols).Clause(cl...).
			Index(mysql.CreateIndex(mysql.Index{Name: byName}, widgetsT).OnColumns(wName))
	}
	w := f.widgets(extra)
	desc, err := w.Describe()
	if err != nil {
		panic(err)
	}
	script, err := w.Build()
	if err != nil {
		panic(err)
	}
	desc.Comment, desc.Columns[1].Comment = table, name
	return definedTable{t: desc, d: f.d, script: script}
}

// checkedWidgets is widgets on Postgres with an id and a qty, holding the
// given checks: pg's own clauses, or ddl's portable constraints, which it
// passes through Constraint.
func checkedWidgets(checks ...any) Table {
	ct := pg.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wQty), ddl.Column(wSku)).Clause(pg.PrimaryKey(wID))
	for _, c := range checks {
		switch c := c.(type) {
		case ddl.TableClause[pg.Dialect]:
			ct = ct.Clause(c)
		case ddl.Constraint:
			ct = ct.Constraint(c)
		}
	}
	return ct
}

// qtyPositive is the check widgets_qty_positive, qty > 0, as pg declares it.
func qtyPositive() pg.CheckClause {
	return pg.Check(ddl.TableConstraint{Table: widgetsT, Name: "widgets_qty_positive"}, sqlb.Greater(wQty, 0))
}

// skuKnown is the portable check widgets_sku_known, sku one of two values.
func skuKnown() ddl.Constraint {
	return ddl.OneOf(ddl.TableConstraint{Table: widgetsT, Name: "widgets_sku_known"}, wSku, "A-1", "B-2")
}

// changedCheck is widgets declaring qty > 0 over a database whose check of
// that name says qty > 1, which canonicalise judged different; recorded says
// whether the owner declared the check before (a change) or not (adopting).
func changedCheck(recorded bool) func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
	return func(t *testing.T, f fixture) (Contribution, catalog.Snapshot, canonical, recordedState) {
		c := widgetsOwner(checkedWidgets(qtyPositive()))
		lt := liveOf(t, f, c.Tables[0])
		declared := lt.Checks[0].Expr
		lt.Checks[0].Expr = "(qty > 1)"
		canon := canonical{predicates: map[predicatePair]predicateVerdict{{table: "widgets", declared: declared, live: "(qty > 1)"}: {match: catalog.PredicateDifferent}}}
		prev := recordedState{}
		if recorded {
			prev = recordedOf(t, f.d, c)
		}
		return c, snapshot(f, lt), canon, prev
	}
}

// indexedWidgets is widgets on Postgres with a colour and a sku, the given
// clauses and the given indexes in place of the fixture's index on its name.
func indexedWidgets(clauses []ddl.TableClause[pg.Dialect], ixs ...ddl.CarriedIndex[pg.Dialect]) Table {
	return pg.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName), ddl.Column(wColor), ddl.Column(wSku)).
		Clause(append([]ddl.TableClause[pg.Dialect]{pg.PrimaryKey(wID)}, clauses...)...).Index(ixs...)
}

// partialIndex is widgets on Postgres with a partial index on its colour,
// the database's table holding the same index with the predicate as an
// engine might reprint it, NOT (color IS NULL), which no text comparison
// equates, and the pair canonicalise would have been asked about.
func partialIndex(t *testing.T, f fixture) (Contribution, catalog.Table, predicatePair) {
	t.Helper()
	w := pg.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName), ddl.Column(wColor)).Clause(pg.PrimaryKey(wID)).
		Index(pg.CreateIndex(pg.Index{Name: "widgets_coloured"}, widgetsT).OnColumns(wName).Where(sqlb.IsNotNull(wColor)))
	lt := liveOf(t, f, w)
	declared := lt.Indexes[0].Where
	lt.Indexes[0].Where = "NOT (color IS NULL)"
	return widgetsOwner(w), lt, predicatePair{table: "widgets", declared: declared, live: lt.Indexes[0].Where}
}

// planText is one case's plan on one engine as the golden file holds it.
func planText(changes []change, findings []Finding) string {
	var b strings.Builder
	for _, c := range changes {
		b.WriteString("change: ")
		b.WriteString(changeLine(c))
		b.WriteString("\n")
	}
	for _, f := range findings {
		b.WriteString("finding: ")
		b.WriteString(f.String())
		if f.Err != nil {
			b.WriteString(" [")
			b.WriteString(f.Err.Error())
			b.WriteString("]")
		}
		b.WriteString("\n")
	}
	if len(changes) == 0 && len(findings) == 0 {
		b.WriteString("(nothing to do)\n")
	}
	return b.String()
}

// changeLine is one change as the golden file writes it: its kind and path,
// its effect, whether it rewrites the table, its detail, then each statement
// on a line of its own.
func changeLine(c change) string {
	var b strings.Builder
	b.WriteString(c.changeKind.String() + " " + c.path + " [" + string(c.effect))
	if c.rewrites {
		b.WriteString(", rewrites")
	}
	b.WriteString("] " + strconv.Quote(c.detail))
	if c.table != "" {
		b.WriteString(" locks " + c.table)
	}
	if c.check != nil {
		b.WriteString(" (data check)")
	}
	for _, st := range c.script {
		b.WriteString("\n    " + st.SQL)
	}
	return b.String()
}

// allPlans is every case on every engine it names, in order.
func allPlans(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, dc := range diffCases {
		for _, f := range fixtures {
			if dc.engines != nil && !slices.Contains(dc.engines, f.engine) {
				continue
			}
			c, live, canon, prev := dc.build(t, f)
			changes, findings := planned(t, ownedOf(t, c), live, canon, prev, Config{Dialect: f.d, AllowTypeChange: dc.allowTypeChange, AllowDrop: dc.allowDrop})
			b.WriteString("== " + dc.name + " (" + f.engine + ")\n")
			b.WriteString(planText(changes, findings))
			b.WriteString("\n")
		}
	}
	return b.String()
}

// TestDiff_GoldenPlans plans every definition pair on every engine it names
// and compares the changes, their SQL and the findings with the golden file.
func TestDiff_GoldenPlans(t *testing.T) {
	got := allPlans(t)
	path := filepath.Join("testdata", "diff", "plans.golden")
	if *updateDiff {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update-diff to create it)", err)
	}
	if got != string(want) {
		t.Errorf("the plans differ from %s; run with -update-diff and read the diff.\n--- got\n%s", path, got)
	}
}

// TestDiff_SameBytesEveryRun plans every case a hundred times: a map
// iterated in the wrong place would reorder a plan between runs.
func TestDiff_SameBytesEveryRun(t *testing.T) {
	first := allPlans(t)
	for range 100 {
		if got := allPlans(t); got != first {
			t.Fatal("a plan differed between two runs")
		}
	}
}

// TestDiff_RefusesNotNullWithoutDefault pins the refusal that matters most
// directly, on every engine: a NOT NULL column with no default is refused and
// no change is planned for it, while a nullable column beside it is planned.
func TestDiff_RefusesNotNullWithoutDefault(t *testing.T) {
	for _, f := range fixtures {
		c := widgetsOwner(f.widgets([]ddl.ColumnSpec{ddl.Column(wColor), ddl.Column(wQty)}))
		changes, findings := diff(ownedOf(t, c), snapshot(f, liveOf(t, f, f.widgets(nil))), noCanon, recordedState{}, Config{Dialect: f.d})
		for _, ch := range changes {
			if strings.Contains(ch.path, `"qty"`) {
				t.Errorf("%s: a NOT NULL column with no default was planned: %s", f.engine, changeLine(ch))
			}
		}
		if !slices.ContainsFunc(findings, func(fi Finding) bool {
			return fi.Refused && strings.Contains(fi.Object, `"qty"`) && strings.Contains(fi.Message, "NOT NULL column with no default")
		}) {
			t.Errorf("%s: no refusal for the NOT NULL column with no default: %v", f.engine, findings)
		}
		if !slices.ContainsFunc(changes, func(ch change) bool { return strings.Contains(ch.path, `"color"`) }) {
			t.Errorf("%s: the nullable column beside it was not planned", f.engine)
		}
	}
}

// TestDiff_RefusesADuplicateOfAnUndeclaredIndex pins decision A12 on every
// engine: a declared index the database has under another name is refused
// naming both and suggesting RenameIndex, and no index is planned.
func TestDiff_RefusesADuplicateOfAnUndeclaredIndex(t *testing.T) {
	for _, f := range fixtures {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Indexes[0].Name = "idx_widgets_name"
		_, findings := diff(ownedOf(t, c), snapshot(f, lt), noCanon, recordedState{}, Config{Dialect: f.d})
		if !slices.ContainsFunc(findings, func(fi Finding) bool {
			return fi.Refused && strings.Contains(fi.Message, `"idx_widgets_name"`) && strings.Contains(fi.Message, `"widgets_by_name"`) && strings.Contains(fi.Message, "RenameIndex")
		}) {
			t.Errorf("%s: no A12 refusal naming both indexes: %v", f.engine, findings)
		}
		if slices.ContainsFunc(findings, func(fi Finding) bool { return strings.Contains(fi.Message, ChangeAddIndex.String()+" (") }) {
			t.Errorf("%s: the duplicate was also planned as a new index: %v", f.engine, findings)
		}
	}
}

// TestDiff_IndexChangesOnEveryEngine pins that every engine adds and
// replaces an index (phase 2): a missing index is planned on all three, and
// an index the owner declared before and the database has with other
// columns is replaced, on MySQL by the declared index built under its
// temporary name and one ALTER TABLE dropping the old and renaming the new.
func TestDiff_IndexChangesOnEveryEngine(t *testing.T) {
	for _, f := range fixtures {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		missing := lt
		missing.Indexes = slices.DeleteFunc(slices.Clone(lt.Indexes), func(ix schema.Index) bool { return ix.Name == byName })
		changes, findings := diff(ownedOf(t, c), snapshot(f, missing), noCanon, recordedState{}, Config{Dialect: f.d})
		if len(findings) != 0 || len(changes) != 1 || changes[0].changeKind != ChangeAddIndex {
			t.Errorf("%s: the missing index is not planned alone: %v %v", f.engine, changes, findings)
		}
		changed := lt
		changed.Indexes = slices.Clone(lt.Indexes)
		at := slices.IndexFunc(changed.Indexes, func(ix schema.Index) bool { return ix.Name == byName })
		changed.Indexes[at].Columns = []string{"id"}
		changes, findings = diff(ownedOf(t, c), snapshot(f, changed), noCanon, recordedOf(t, f.d, c), Config{Dialect: f.d})
		if len(findings) != 0 || len(changes) != 1 || changes[0].changeKind != ChangeReplaceIndex {
			t.Errorf("%s: the changed index is not replaced alone: %v %v", f.engine, changes, findings)
			continue
		}
		if f.engine == render.DialectMySQL {
			want := "CREATE INDEX `widgets_by_name_sqlb_new` ON `widgets` (`name`); ALTER TABLE `widgets` DROP INDEX `widgets_by_name`, RENAME INDEX `widgets_by_name_sqlb_new` TO `widgets_by_name`"
			if got := strings.Join(changes[0].script.SQL(), "; "); got != want {
				t.Errorf("mysql: the replace is\n%s\nwant\n%s", got, want)
			}
		}
	}
}

// TestParseState_ReadsWhatTheOwnerDeclared pins the recorded state the
// adoption rule reads: every object a state row declares, the tables and
// columns its retired lines sit in, and not the retired objects themselves.
func TestParseState_ReadsWhatTheOwnerDeclared(t *testing.T) {
	f := fixtures[0]
	c := widgetsOwner(f.widgets(nil), f.orders())
	c.Retired = []Retirement{RetireColumn(widgetsT, "legacy"), RetireTable(sqlb.Table{Name: "widget_tags"})}
	r := recordedOf(t, f.d, c)
	for _, p := range []string{`table "widgets"`, `table "widgets" column "name"`, `table "widgets" index "widgets_by_name"`, `table "orders" foreign_key "orders_widget_fk"`} {
		if !r.declares(p) {
			t.Errorf("%s is not declared", p)
		}
	}
	for _, p := range []string{`table "widgets" column "legacy"`, `table "widget_tags"`, `table "widgets" column "color"`} {
		if r.declares(p) {
			t.Errorf("%s is declared", p)
		}
	}
	for _, bad := range []string{"sqlb-def 2\nengine \"postgres\"\n", "sqlb-def 1\nengine \"postgres\"\ntable widgets type \"x\"\n", "sqlb-def 1\nengine \"postgres\"\ncomment \"x\"\n", "sqlb-def 1\nengine \"postgres\"\ntable \"w\"\n"} {
		if _, err := parseState(bad); !errors.Is(err, errBadState) {
			t.Errorf("parseState(%q) = %v, want errBadState", bad, err)
		}
	}
	if r, err := parseState(""); err != nil || r.declares(`table "widgets"`) {
		t.Errorf("an empty state declares something or fails: %v", err)
	}
}

// TestOwnerOrder_FollowsForeignKeysAcrossOwners pins the order owners are
// planned in: an owner after every owner its foreign keys reference, ties by
// name whatever order the application lists them in, and two owners that
// reference each other refused naming both.
func TestOwnerOrder_FollowsForeignKeysAcrossOwners(t *testing.T) {
	f := fixtures[0]
	orders := Contribution{Owner: "acme/orders", Generation: 1, Tables: []Table{f.orders()}}
	widgets := Contribution{Owner: "acme/widgets", Generation: 1, Tables: []Table{f.widgets(nil)}}
	audit := Contribution{Owner: "acme/audit", Generation: 1, Tables: []Table{pg.CreateTable(sqlb.Table{Name: "audit_log"}).Column(ddl.Column(sqlb.Col[int64](sqlb.Table{Name: "audit_log"}, "id")))}}
	for _, list := range [][]Contribution{{orders, widgets, audit}, {audit, widgets, orders}, {widgets, orders, audit}} {
		var owners []owned
		for _, c := range list {
			owners = append(owners, ownedOf(t, c))
		}
		got, err := ownerOrder(owners)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, o := range got {
			names = append(names, o.c.Owner)
		}
		if want := []string{"acme/audit", "acme/widgets", "acme/orders"}; !slices.Equal(names, want) {
			t.Errorf("ownerOrder = %v, want %v", names, want)
		}
	}
	a := sqlb.Table{Name: "a_items"}
	b := sqlb.Table{Name: "b_items"}
	aID, aB := sqlb.Col[int64](a, "id"), sqlb.Col[int64](a, "b_id")
	bID, bA := sqlb.Col[int64](b, "id"), sqlb.Col[int64](b, "a_id")
	ca := Contribution{Owner: "acme/a", Generation: 1, Tables: []Table{pg.CreateTable(a).Column(ddl.Column(aID), ddl.Column(aB)).Clause(pg.PrimaryKey(aID), pg.ForeignKey(ddl.TableConstraint{Table: a, Name: "a_b_fk"}, pg.RefPair(aB, bID)))}}
	cb := Contribution{Owner: "acme/b", Generation: 1, Tables: []Table{pg.CreateTable(b).Column(ddl.Column(bID), ddl.Column(bA)).Clause(pg.PrimaryKey(bID), pg.ForeignKey(ddl.TableConstraint{Table: b, Name: "b_a_fk"}, pg.RefPair(bA, aID)))}}
	_, err := ownerOrder([]owned{ownedOf(t, ca), ownedOf(t, cb)})
	if !errors.Is(err, ErrOwnerCycle) || !strings.Contains(err.Error(), "acme/a, acme/b") {
		t.Errorf("a cycle between owners = %v, want ErrOwnerCycle naming both", err)
	}
}

// TestOwnerOrder_FollowsAfter pins Contribution.After in the order: an owner
// after every owner it names, whatever the order the application lists them
// in and however their names sort, alongside its foreign keys; an After that
// closes a loop is ErrOwnerCycle naming both; a name no contribution has
// orders nothing (validation refuses it before a run orders anything).
func TestOwnerOrder_FollowsAfter(t *testing.T) {
	table := func(name string) Table {
		tb := sqlb.Table{Name: name}
		return pg.CreateTable(tb).Column(ddl.Column(sqlb.Col[int64](tb, "id")))
	}
	app := Contribution{Owner: "acme/app", Generation: 1, Tables: []Table{table("app_owners")}, After: []string{"zeta/lib"}}
	lib := Contribution{Owner: "zeta/lib", Generation: 1, Tables: []Table{table("lib_owners")}}
	mid := Contribution{Owner: "mid/other", Generation: 1, Tables: []Table{table("other_rows")}}
	order := func(list ...Contribution) []string {
		t.Helper()
		var owners []owned
		for _, c := range list {
			owners = append(owners, ownedOf(t, c))
		}
		got, err := ownerOrder(owners)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, o := range got {
			names = append(names, o.c.Owner)
		}
		return names
	}
	for _, list := range [][]Contribution{{app, lib, mid}, {lib, mid, app}, {mid, app, lib}} {
		if got, want := order(list...), []string{"mid/other", "zeta/lib", "acme/app"}; !slices.Equal(got, want) {
			t.Errorf("ownerOrder = %v, want %v", got, want)
		}
	}
	noAfter := app
	noAfter.After = nil
	if got, want := order(noAfter, lib), []string{"acme/app", "zeta/lib"}; !slices.Equal(got, want) {
		t.Errorf("without After, ownerOrder = %v, want %v (by name)", got, want)
	}
	unknown := app
	unknown.After = []string{"zeta/nobody"}
	if got, want := order(unknown, lib), []string{"acme/app", "zeta/lib"}; !slices.Equal(got, want) {
		t.Errorf("an After no contribution has: ownerOrder = %v, want %v", got, want)
	}
	loop := lib
	loop.After = []string{"acme/app"}
	_, err := ownerOrder([]owned{ownedOf(t, app), ownedOf(t, loop)})
	if !errors.Is(err, ErrOwnerCycle) || !strings.Contains(err.Error(), "acme/app, zeta/lib") {
		t.Errorf("an After loop = %v, want ErrOwnerCycle naming both", err)
	}
}

// skuCollated is widgets with sku, of the type spelling, under the
// collation coll (none for empty) and a unique index widgets_sku_key on it.
func skuCollated(f fixture, coll, spelling string) Table {
	sku := ddl.Column(wSku).As(ddl.RawType[string](spelling))
	key := "widgets_sku_key"
	switch f.engine {
	case render.DialectPostgres:
		cl := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(wID)}
		if coll != "" {
			cl = append(cl, pg.ColumnCollate(wSku, coll))
		}
		return pg.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName), sku).Clause(cl...).
			Index(pg.CreateIndex(pg.Index{Name: byName}, widgetsT).OnColumns(wName), pg.CreateIndex(pg.Index{Name: key}, widgetsT).Unique().OnColumns(wSku))
	case render.DialectSQLite:
		cl := []ddl.TableClause[sqliteddl.Dialect]{sqliteddl.PrimaryKey(wID)}
		if coll != "" {
			cl = append(cl, sqliteddl.ColumnCollate(wSku, sqliteddl.NoCase))
		}
		return sqliteddl.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName), sku).Clause(cl...).
			Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: byName}, widgetsT).OnColumns(wName), sqliteddl.CreateIndex(sqliteddl.Index{Name: key}, widgetsT).Unique().OnColumns(wSku))
	}
	cl := []ddl.TableClause[mysql.Dialect]{mysql.PrimaryKey(wID)}
	if coll != "" {
		cl = append(cl, mysql.ColumnCollate(wSku, coll))
	}
	return mysql.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName).As(ddl.RawType[string]("VARCHAR(100)")), sku).Clause(cl...).
		Index(mysql.CreateIndex(mysql.Index{Name: byName}, widgetsT).OnColumns(wName), mysql.CreateIndex(mysql.Index{Name: key}, widgetsT).Unique().OnColumns(wSku))
}

// collationsOf is, on f's engine, a declared collation and another the
// collation cases change sku from and to: on Postgres "C" to "POSIX", on
// SQLite none to NOCASE, on MySQL utf8mb4_bin to none, the table's default.
func collationsOf(f fixture) (from, to string) {
	switch f.engine {
	case render.DialectPostgres:
		return "C", "POSIX"
	case render.DialectSQLite:
		return "", "NOCASE"
	}
	return "utf8mb4_bin", ""
}

// liveCollation gives lt's sku the type spelling (lower-case, as MySQL's
// column_type prints it) and the declared collation coll as f's catalogue
// reads them, and on MySQL the table utf8mb4_0900_ai_ci as its default.
func liveCollation(f fixture, lt *catalog.Table, coll, spelling string) {
	c := &lt.Columns[2]
	switch f.engine {
	case render.DialectPostgres:
		// format_type's spelling.
		c.Type, c.ColumnType = "character varying", strings.Replace(spelling, "varchar", "character varying", 1)
		c.Collation, c.CollationVisible = "pg_catalog.default", false
		if coll != "" {
			c.Collation, c.CollationVisible = "pg_catalog."+coll, true
		}
	case render.DialectSQLite:
		lt.Collation = catalog.SQLiteDefaultCollation
		c.Collation = cmp.Or(coll, catalog.SQLiteDefaultCollation)
	default:
		c.Type, c.ColumnType = "varchar", spelling
		lt.Charset, lt.Collation = "utf8mb4", "utf8mb4_0900_ai_ci"
		lt.Columns[1].Collation = lt.Collation
		c.Collation = cmp.Or(coll, lt.Collation)
	}
}
