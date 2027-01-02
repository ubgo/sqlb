package enginetest

import (
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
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

// Every way a run is refused: each exported Err... of contrib/migrate, read
// from its source, has a case here, or a reason in words for having none. A
// case is a release whose first owner adds a column and rewrites rows, and
// whose second owner is refused; the database is then as it was before the
// release, its catalogue, its rows and its ledger.

// waysPrefix is the prefix of the cases' tables: widgets are the first
// owner's, orders and notes the refused one's.
const waysPrefix = "awy"

// refusedWay is one release refused with err.
type refusedWay struct {
	name string
	// err is the error by its name in contrib/migrate, and is its value.
	err string
	is  error
	// on are the engines of the case, every one when empty.
	on []string
	// from and to are what the refused owner declares in each release.
	from, to func(e autoEngine) migrate.Contribution
	// before is run between the releases, and config changes the second's.
	before func(e autoEngine) []string
	config func(cfg *migrate.Config)
	// auto and up are whether Auto and Up refuse so.
	auto, up bool
	// files changes the directory before the second Up.
	files func(t *testing.T, e autoEngine, dir *migrate.Directory)
	// ran is run on the database of files before the second Up.
	ran func(t *testing.T, db *sql.DB, cfg migrate.Config, first []migrate.Contribution)
}

// notCovered is why an error is in no case: what a run returns it for cannot be
// known before its first change, or no run returns it.
var notCovered = map[string]string{
	"ErrLockTimeout":             "another transaction holds the table at the moment of the change; nothing says so beforehand",
	"ErrLocked":                  "another process holds the migration lock, which on Postgres each change takes for itself, so it can be lost between two",
	"ErrLedgerUnsettled":         "the ledger moves each time a change is to run; known only once it did",
	"ErrExtensionPrivilege":      "only CREATE EXTENSION tells whether the role may: a trusted extension and a hosted server's own rules let roles that are no superuser, and asking by a rule of ours would refuse a release that passes. No owner ran before it",
	"ErrCheckFailed":             "a statement of the author's own that must return no row, asked where the author wrote it, after the statements before it",
	"ErrBrokenView":              "on SQLite only the drop itself shows which view no longer prepares; it is rolled back",
	"ErrRebuildLoses":            "the plan refuses a column no definition declares with ErrRefused; this is the last guard of the rebuild, for a column added by hand since, and for a file, which says nothing of the columns a table has",
	"ErrForeignKeyViolation":     "counted after the rebuild, over what it wrote; rolled back",
	"ErrPending":                 "Check returns it, which changes nothing, and Up once every file ran: whether the files made the definitions is read from the database they made",
	"ErrNoTypeMapping":           "Plan and Install print DDL of a schema.Set, and no run returns it",
	"ErrNilTable":                "Install and the definitions' encoding return it; a run refuses a nil table as ErrInvalid, before it reads the database",
	"ErrNoLedgerDialect":         "a Ledger used by itself returns it; a run refuses an unknown engine as ErrInvalid, before it reads the database",
	"ErrRendersDifferently":      "the check of a directory, which reads no database",
	"ErrPruneChanged":            "Prune is no release: it returns it before its first drop",
	"ErrLedgerSourceNotRecorded": "DropLedgerSource is no release: it returns it before it drops the one table",
}

// waysOrders is the refused owner's contribution at gen over its tables.
func waysOrders(gen int, tables ...migrate.Table) migrate.Contribution {
	return migrate.Contribution{Owner: "acme/orders", Generation: gen, After: []string{"acme/widgets"}, Tables: tables}
}

// refusedWays are the cases.
func refusedWays() []refusedWay {
	const p = waysPrefix
	o, n := ordersT(p), sqlb.Table{Name: p + "_notes"}
	pgOnly, liteOnly, notLite := []string{render.DialectPostgres}, []string{render.DialectSQLite}, []string{render.DialectPostgres, render.DialectMySQL}
	plain := func(gen int) func(e autoEngine) migrate.Contribution {
		return func(e autoEngine) migrate.Contribution { return waysOrders(gen, movedTable(e, o, "red", false)) }
	}
	with := func(gen int, f func(e autoEngine, c *migrate.Contribution), extra ...func(e autoEngine) ddl.ColumnSpec) func(e autoEngine) migrate.Contribution {
		return func(e autoEngine) migrate.Contribution {
			var cols []ddl.ColumnSpec
			for _, x := range extra {
				cols = append(cols, x(e))
			}
			c := waysOrders(gen, movedTable(e, o, "red", false, cols...))
			if f != nil {
				f(e, &c)
			}
			return c
		}
	}
	// keyed is orders with an index on name, unique when unique.
	keyed := func(name string, unique, concurrently bool) func(e autoEngine, c *migrate.Contribution) {
		return func(_ autoEngine, c *migrate.Contribution) {
			col := sqlb.Col[string](o, "color")
			switch ct := c.Tables[0].(type) {
			case *ddl.CreateTableReady[pg.Dialect]:
				ix := pg.CreateIndex(pg.Index{Name: name}, o)
				if unique {
					ix = ix.Unique()
				}
				if concurrently {
					ix = ix.Concurrently()
				}
				c.Tables[0] = ct.Index(ix.OnColumns(col))
			case *ddl.CreateTableReady[sqliteddl.Dialect]:
				ix := sqliteddl.CreateIndex(sqliteddl.Index{Name: name}, o)
				if unique {
					ix = ix.Unique()
				}
				c.Tables[0] = ct.Index(ix.OnColumns(col))
			case *ddl.CreateTableReady[mysql.Dialect]:
				ix := mysql.CreateIndex(mysql.Index{Name: name}, o)
				if unique {
					ix = ix.Unique()
				}
				c.Tables[0] = ct.Index(ix.OnColumns(col))
			}
		}
	}
	constrained := func(k ddl.Constraint) func(e autoEngine, c *migrate.Contribution) {
		return func(_ autoEngine, c *migrate.Contribution) {
			switch ct := c.Tables[0].(type) {
			case *ddl.CreateTableReady[pg.Dialect]:
				c.Tables[0] = ct.Constraint(k)
			case *ddl.CreateTableReady[sqliteddl.Dialect]:
				c.Tables[0] = ct.Constraint(k)
			case *ddl.CreateTableReady[mysql.Dialect]:
				c.Tables[0] = ct.Constraint(k)
			}
		}
	}
	count := func(typ string) func(e autoEngine) ddl.ColumnSpec {
		return func(e autoEngine) ddl.ColumnSpec {
			typ := typ
			if e.name == render.DialectMySQL {
				typ = map[string]string{"text": "VARCHAR(20)", "varchar(40)": "VARCHAR(40)", "integer": "INT"}[typ]
			}
			return ddl.Column(sqlb.Col[*string](o, "count")).As(ddl.RawType[*string](typ))
		}
	}
	noted := func(def int64) func(e autoEngine) ddl.ColumnSpec {
		return func(autoEngine) ddl.ColumnSpec {
			c := ddl.Column(sqlb.Col[int64](o, "note_id"))
			if def != 0 {
				return c.Default(def)
			}
			return c
		}
	}
	notes := func(e autoEngine, c *migrate.Contribution) {
		c.Tables = append(c.Tables, movedTable(e, n, "red", false))
	}
	// referring adds the foreign key from orders to notes.
	referring := func(e autoEngine, c *migrate.Contribution) {
		notes(e, c)
		tc := ddl.TableConstraint{Table: o, Name: p + "_orders_ref"}
		col, id := sqlb.Col[int64](o, "note_id"), sqlb.Col[int64](n, "id")
		switch ct := c.Tables[0].(type) {
		case *ddl.CreateTableReady[pg.Dialect]:
			c.Tables[0] = ct.Clause(pg.ForeignKey(tc, pg.RefPair(col, id)))
		case *ddl.CreateTableReady[sqliteddl.Dialect]:
			c.Tables[0] = ct.Clause(sqliteddl.ForeignKey(tc, sqliteddl.RefPair(col, id)))
		case *ddl.CreateTableReady[mysql.Dialect]:
			c.Tables[0] = ct.Clause(mysql.ForeignKey(tc, mysql.RefPair(col, id)))
		}
	}
	withNotes := func(gen int) func(e autoEngine) migrate.Contribution {
		return func(e autoEngine) migrate.Contribution {
			return waysOrders(gen, movedTable(e, o, "red", false), movedTable(e, n, "red", false))
		}
	}
	noNotes := with(2, func(_ autoEngine, c *migrate.Contribution) { c.Retired = []migrate.Retirement{migrate.RetireTable(n)} })
	migrated := func(gen int, sql string) func(e autoEngine) migrate.Contribution {
		return with(gen, func(_ autoEngine, c *migrate.Contribution) {
			c.Migrations = []migrate.Migration{migrationOf("0001_orders", sql)}
		})
	}
	invalid := func(f func(e autoEngine, c *migrate.Contribution)) func(e autoEngine) migrate.Contribution {
		return with(2, f)
	}
	drop := func(cfg *migrate.Config) { cfg.AllowDrop = true }
	types := func(cfg *migrate.Config) { cfg.AllowTypeChange = true }
	sqls := func(s ...string) func(autoEngine) []string { return func(autoEngine) []string { return s } }
	edited := func(f func(d *migrate.Directory)) func(*testing.T, autoEngine, *migrate.Directory) {
		return func(_ *testing.T, _ autoEngine, d *migrate.Directory) { f(d) }
	}
	return []refusedWay{
		{name: "a column that cannot be added", err: "ErrRefused", is: migrate.ErrRefused, from: plain(1), to: with(2, nil, noted(0)), auto: true},
		{name: "a drop with a view on it", err: "ErrRefused", is: migrate.ErrRefused, on: notLite, from: withNotes(1), to: noNotes, config: drop,
			before: sqls("CREATE VIEW awy_view AS SELECT id FROM awy_notes"), auto: true},
		{name: "a name taken", err: "ErrNameTaken", is: migrate.ErrNameTaken, on: []string{render.DialectPostgres, render.DialectSQLite}, from: plain(1), to: with(2, keyed(p+"_taken", false, false)),
			before: sqls("CREATE INDEX awy_taken ON awy_widgets (color)"), auto: true},
		{name: "a concurrent index with no direct connection", err: "ErrPoolerNeedsDirect", is: migrate.ErrPoolerNeedsDirect, on: pgOnly, from: plain(1), to: with(2, keyed(p+"_ix", false, true)), auto: true, up: true},
		{name: "a concurrent drop with no direct connection", err: "ErrPoolerNeedsDirect", is: migrate.ErrPoolerNeedsDirect, on: pgOnly, from: with(1, keyed(p+"_ix", false, false)), to: with(2, func(_ autoEngine, c *migrate.Contribution) {
			c.Retired = []migrate.Retirement{migrate.RetireIndex(o, p+"_ix").Concurrently()}
		}), config: drop, auto: true, up: true},
		{name: "a newer generation", err: "ErrNewerDatabase", is: migrate.ErrNewerDatabase, from: plain(3), to: plain(2), config: func(cfg *migrate.Config) { cfg.Newer = migrate.NewerRefuse }, auto: true},
		{name: "a file this directory lacks", err: "ErrNewerDatabase", is: migrate.ErrNewerDatabase, from: plain(1), to: plain(2), files: edited(func(d *migrate.Directory) { d.Files = d.Files[1:] }), up: true},
		{name: "a migration this release lacks", err: "ErrUnknownMigration", is: migrate.ErrUnknownMigration, from: migrated(1, "SELECT 1"), to: plain(2), auto: true},
		{name: "an old ledger with another checksum", err: "ErrChecksumMismatch", is: migrate.ErrChecksumMismatch, from: plain(1), to: plain(2), auto: true,
			before: func(_ autoEngine) []string {
				return []string{"CREATE TABLE awy_old (owner varchar(100), name varchar(100), checksum varchar(100), applied_at varchar(40))",
					"INSERT INTO awy_old (owner, name, checksum, applied_at) VALUES ('acme/orders', '0001_orders', 'other', '2026-11-03T10:00:00Z')"}
			},
			config: func(cfg *migrate.Config) {
				cfg.Legacy = []migrate.LegacyLedger{{Table: "awy_old", Owner: "acme/orders", Known: []migrate.Migration{migrationOf("0001_orders", "SELECT 1")}}}
			}},
		{name: "a file edited", err: "ErrChecksumMismatch", is: migrate.ErrChecksumMismatch, from: plain(1), to: plain(2), files: edited(func(d *migrate.Directory) {
			d.Files[0].Ops = slices.Clone(d.Files[0].Ops)
			d.Files[0].Ops[0].Detail += "!"
		}), up: true},
		{name: "a migration run with another script", err: "ErrChecksumMismatch", is: migrate.ErrChecksumMismatch, from: plain(1), to: migrated(2, "UPDATE awy_orders SET name = 'x' WHERE 1 = 0"), up: true,
			ran: func(t *testing.T, db *sql.DB, cfg migrate.Config, first []migrate.Contribution) {
				first[1].Migrations = []migrate.Migration{migrationOf("0001_orders", "UPDATE awy_orders SET name = 'y' WHERE 1 = 0")}
				if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "a key held twice", err: "ErrDuplicateKeys", is: migrate.ErrDuplicateKeys, from: plain(1), to: with(2, keyed(p+"_ix", true, false)), auto: true, up: true},
		{name: "a row that references nothing", err: "ErrOrphanRows", is: migrate.ErrOrphanRows, from: with(1, notes, noted(7)), to: with(2, referring, noted(7)), auto: true, up: true},
		{name: "a row a check refuses", err: "ErrCheckViolated", is: migrate.ErrCheckViolated, from: plain(1), auto: true, up: true,
			to: with(2, constrained(ddl.Check(ddl.TableConstraint{Table: o, Name: p + "_red"}, sqlb.NotEq(sqlb.Col[string](o, "color"), "red"))))},
		{name: "a NULL in the column", err: "ErrColumnHoldsNull", is: migrate.ErrColumnHoldsNull, from: plain(1), auto: true, up: true,
			to: func(e autoEngine) migrate.Contribution { return waysOrders(2, movedTable(e, o, "red", true)) }},
		{name: "a value that does not convert", err: "ErrValueDoesNotConvert", is: migrate.ErrValueDoesNotConvert, from: with(1, nil, count("text")), to: with(2, nil, count("integer")), config: types, auto: true, up: true,
			before: sqls("UPDATE awy_orders SET count = 'many'")},
		{name: "a column changed by hand", err: "ErrColumnDrifted", is: migrate.ErrColumnDrifted, on: notLite, from: with(1, nil, count("text")), to: with(2, nil, count("varchar(40)")), config: types, up: true,
			before: func(e autoEngine) []string {
				if e.name == render.DialectMySQL {
					return []string{"ALTER TABLE awy_orders MODIFY count VARCHAR(20) COLLATE utf8mb4_bin"}
				}
				return []string{`ALTER TABLE awy_orders ALTER COLUMN count TYPE text COLLATE "C"`}
			}},
		{name: "a table referenced by another", err: "ErrDropReferenced", is: migrate.ErrDropReferenced, on: liteOnly, from: withNotes(1), to: noNotes, config: drop,
			before: sqls("CREATE TABLE awy_hand (id INTEGER REFERENCES awy_notes (id))"), auto: true, up: true},
		{name: "a check of no kind", err: "ErrUnknownDataCheck", is: migrate.ErrUnknownDataCheck, from: plain(1), to: with(2, keyed(p+"_ix", true, false)), up: true, files: edited(func(d *migrate.Directory) {
			for i := range d.Files[1].Ops {
				for j := range d.Files[1].Ops[i].Checks {
					d.Files[1].Ops[i].Checks[j].Kind = 99
				}
			}
		})},
		{name: "a file older than the last", err: "ErrOutOfOrder", is: migrate.ErrOutOfOrder, from: plain(1), to: plain(2), up: true, files: edited(func(d *migrate.Directory) {
			early := d.Files[1]
			early.Version = "20000101000000"
			d.Files = []migrate.File{early, d.Files[0]}
		})},
		{name: "files for another engine", err: "ErrBadDirectory", is: migrate.ErrBadDirectory, from: plain(1), to: plain(2), up: true, files: edited(func(d *migrate.Directory) { d.Engine = "other" })},
		{name: "a database no file made", err: "ErrNotClean", is: migrate.ErrNotClean, from: plain(1), to: plain(2), up: true, before: sqls("DELETE FROM awy_ledger")},
		{name: "a contribution with no owner", err: "ErrInvalid", is: migrate.ErrInvalid, from: plain(1), to: invalid(func(_ autoEngine, c *migrate.Contribution) { c.Owner = "" }), auto: true},
		{name: "a migration with no name", err: "ErrBadMigration", is: migrate.ErrBadMigration, from: plain(1), to: invalid(func(_ autoEngine, c *migrate.Contribution) {
			c.Migrations = []migrate.Migration{migrationOf("", "SELECT 1")}
		}), auto: true},
		{name: "an extension on an engine with none", err: "ErrNotInPhase1", is: migrate.ErrNotInPhase1, on: []string{render.DialectSQLite, render.DialectMySQL}, from: plain(1), to: plain(2), auto: true,
			config: func(cfg *migrate.Config) { cfg.Extensions = []migrate.Extension{{Name: "tablefunc"}} }},
		{name: "a lock of no kind", err: "ErrBadLock", is: migrate.ErrBadLock, from: plain(1), to: plain(2), auto: true, config: func(cfg *migrate.Config) { cfg.Ledger.Lock.Kind = 9 }},
		{name: "owners that come after each other", err: "ErrOwnerCycle", is: migrate.ErrOwnerCycle, from: plain(1), to: plain(2), auto: true},
	}
}

// exportedErrors is every exported Err... contrib/migrate declares, read from
// its source.
func exportedErrors(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.VAR {
				continue
			}
			for _, s := range g.Specs {
				for _, n := range s.(*ast.ValueSpec).Names {
					if strings.HasPrefix(n.Name, "Err") {
						out = append(out, n.Name)
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// TestRefused_EveryWay takes every case by Auto and by Up, and requires every
// exported error to have one or a reason for having none.
func TestRefused_EveryWay(t *testing.T) {
	ways := refusedWays()
	all := exportedErrors(t)
	for _, name := range all {
		covered := slices.ContainsFunc(ways, func(w refusedWay) bool { return w.err == name })
		switch why, said := notCovered[name]; {
		case covered && said:
			t.Errorf("%s has a case, and a reason for having none", name)
		case !covered && why == "":
			t.Errorf("%s has no case that shows a run refused with it leaves the database as it was, and no reason in notCovered", name)
		}
	}
	for name := range notCovered {
		if !slices.Contains(all, name) {
			t.Errorf("notCovered names %s, which contrib/migrate does not have", name)
		}
	}
	for _, w := range ways {
		if !slices.Contains(all, w.err) {
			t.Errorf("%s: contrib/migrate has no %s", w.name, w.err)
		}
		t.Run(w.err+"/"+w.name, func(t *testing.T) {
			eachAutoEngine(t, waysPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				if len(w.on) > 0 && !slices.Contains(w.on, e.name) {
					t.Skip("another engine's")
				}
				if w.auto {
					t.Run("Auto", func(t *testing.T) { w.byAuto(t, e) })
				}
				if w.up {
					t.Run("Up", func(t *testing.T) { w.byUp(t, e) })
				}
			})
		})
	}
}

// releases are the two releases: the first owner adds a column and rewrites its
// rows, and the refused one is as the case has it.
func (w refusedWay) releases(e autoEngine) (first, second []migrate.Contribution) {
	table := widgetsT(waysPrefix)
	color := sqlb.Col[string](table, "color")
	at := func(gen int, extra ...ddl.ColumnSpec) migrate.Contribution {
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{movedTable(e, table, "red", false, extra...)}}
	}
	next := at(2, noteColumn(table))
	next.Statements = []migrate.Statement{migrate.Once("paint", migrate.Write(sqlb.NewUpdate(e.d).Table(table).Set(sqlb.Set(color, "blue")).Where(sqlb.Eq(color, "red"))))}
	if w.is == migrate.ErrOwnerCycle {
		next.After = []string{"acme/orders"}
	}
	first, second = []migrate.Contribution{at(1), w.from(e)}, []migrate.Contribution{next, w.to(e)}
	if w.is == migrate.ErrOwnerCycle {
		second[1].After = []string{"acme/widgets"}
	}
	return first, second
}

// open is a database with none of the case's objects.
func (w refusedWay) open(t *testing.T, e autoEngine) *sql.DB {
	t.Helper()
	db := e.open(t)
	drop := func() {
		_, _ = db.Exec("DROP VIEW IF EXISTS awy_view")
		for _, table := range []string{"_hand", "_old", "_orders", "_notes", "_widgets"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + waysPrefix + table)
		}
	}
	drop()
	db2 := freshAutoDB(t, e, waysPrefix)
	if e.name == render.DialectSQLite {
		db = db2
	}
	t.Cleanup(drop)
	return db
}

// fill gives both owners' tables rows and runs the case's own statements.
func (w refusedWay) fill(t *testing.T, e autoEngine, db *sql.DB) {
	t.Helper()
	mustExec(t, db, "INSERT INTO awy_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut')")
	mustExec(t, db, "INSERT INTO awy_orders (id, name) VALUES (1, NULL), (2, 'crate')")
	if w.before != nil {
		for _, q := range w.before(e) {
			mustExec(t, db, q)
		}
	}
}

// requireUntouched requires err to be the case's and the database to be as was.
func (w refusedWay) requireUntouched(t *testing.T, e autoEngine, db *sql.DB, was string, applied int, err error) {
	t.Helper()
	if !errors.Is(err, w.is) {
		t.Fatalf("want %s, got %v", w.err, err)
	}
	if applied != 0 {
		t.Errorf("the refused run reports %d as applied", applied)
	}
	if is := everythingOf(t, e, db, waysPrefix); is != was {
		t.Errorf("the refused run changed the database:\n%s", linesChanged(was, is))
	}
}

// byAuto takes the releases by Auto.
func (w refusedWay) byAuto(t *testing.T, e autoEngine) {
	db, cfg := w.open(t, e), autoConfig(e, waysPrefix)
	first, second := w.releases(e)
	if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
		t.Fatal(err)
	}
	w.fill(t, e, db)
	was := everythingOf(t, e, db, waysPrefix)
	if w.config != nil {
		w.config(&cfg)
	}
	res, err := migrate.Auto(t.Context(), db, cfg, second...)
	w.requireUntouched(t, e, db, was, len(res.Applied)+len(res.Adopted), err)
}

// byUp takes the releases by the files Diff writes for them.
func (w refusedWay) byUp(t *testing.T, e autoEngine) {
	db, cfg := w.open(t, e), autoConfig(e, waysPrefix)
	first, second := w.releases(e)
	dir := migrate.Directory{Engine: migrate.Engine(e.name)}
	dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, first)}
	if _, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, first...); err != nil {
		t.Fatal(err)
	}
	w.fill(t, e, db)
	if w.config != nil {
		w.config(&cfg)
	}
	written := cfg
	if e.name == render.DialectPostgres {
		written.Direct = db // Diff itself asks for none to be missing
	}
	dir.Files = append(slices.Clone(dir.Files), diffRelease(t, written, dir, 1, second))
	if w.files != nil {
		w.files(t, e, &dir)
	}
	if w.ran != nil {
		w.ran(t, db, cfg, first)
	}
	was := everythingOf(t, e, db, waysPrefix)
	res, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, second...)
	w.requireUntouched(t, e, db, was, len(res.Changes)+len(res.Applied), err)
}

// TestRefused_AsReported are the two releases the fault was seen with: a
// generated column computed anew beside a unique index two rows break, and one
// owner's statement before another owner's unique index.
func TestRefused_AsReported(t *testing.T) {
	const p = "aas"
	eachAutoEngine(t, p, func(t *testing.T, e autoEngine, _ *sql.DB) {
		name := nameCol(p)
		key := []releaseKey{{name: p + "_key", kind: uniqueIndex, cols: []string{"name"}}}
		refused := func(t *testing.T, first, second []migrate.Contribution) {
			t.Helper()
			db, cfg := freshAutoDB(t, e, p), autoConfig(e, p)
			if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, "INSERT INTO aas_widgets (id, name) VALUES (1, 'Bolt'), (2, 'Bolt')")
			was := everythingOf(t, e, db, p)
			res, err := migrate.Auto(t.Context(), db, cfg, second...)
			if !errors.Is(err, migrate.ErrDuplicateKeys) {
				t.Fatalf("want ErrDuplicateKeys, got %v\n%s", err, res.Applied.Text())
			}
			if is := everythingOf(t, e, db, p); is != was || len(res.Applied) != 0 {
				t.Errorf("the refused release applied %d and changed the database:\n%s", len(res.Applied), linesChanged(was, is))
			}
		}
		t.Run("within one owner", func(t *testing.T) {
			at := func(gen int, x sqlb.Expr[string], keys ...releaseKey) []migrate.Contribution {
				return []migrate.Contribution{gearAt(e, p, gen, releaseSpec{gen: []releaseGenerated{{"code", x, true}}, keys: keys})}
			}
			refused(t, at(1, sqlb.Upper(name)), at(2, sqlb.Lower(name), key...))
		})
		t.Run("across two owners", func(t *testing.T) {
			o := ordersT(p)
			color := sqlb.Col[string](o, "color")
			mark := migrate.Once("mark", migrate.Write(sqlb.NewUpdate(e.d).Table(o).Set(sqlb.Set(color, "new")).Where(sqlb.Eq(color, "red"))))
			at := func(gen int, keys []releaseKey, marks ...migrate.Statement) []migrate.Contribution {
				after := gearAt(e, p, gen, releaseSpec{keys: keys})
				after.After = []string{"acme/beside"}
				return []migrate.Contribution{{Owner: "acme/beside", Generation: gen, Tables: []migrate.Table{movedTable(e, o, "red", false)}, Statements: marks}, after}
			}
			refused(t, at(1, nil), at(2, key, mark))
		})
	})
}

// TestRefused_NotWhatTheRunClears takes releases whose plans are refused on the
// database as it is, and cleared by the run before it comes to them: an earlier
// owner gives up the name a later one takes, its migration drops the view that
// stands on what the later one drops. Each is made, as it always was.
func TestRefused_NotWhatTheRunClears(t *testing.T) {
	const p = "acs"
	type release func(e autoEngine, gen int) []migrate.Contribution
	o, n := ordersT(p), sqlb.Table{Name: p + "_notes"}
	index := func(name, column string) []releaseKey {
		return []releaseKey{{name: p + name, kind: plainIndex, cols: []string{column}}}
	}
	for _, c := range []struct {
		name   string
		on     []string
		before string
		at     release
	}{
		{name: "a name given up by a rename", on: []string{render.DialectPostgres, render.DialectSQLite}, at: func(e autoEngine, gen int) []migrate.Contribution {
			later := migrate.Contribution{Owner: "acme/later", Generation: gen, After: []string{"acme/widgets"}, Tables: []migrate.Table{movedTable(e, o, "red", false)}}
			if gen == 1 {
				return []migrate.Contribution{gearAt(e, p, 1, releaseSpec{keys: index("_ix", "name")}), later}
			}
			first := gearAt(e, p, 2, releaseSpec{keys: index("_ix_new", "name")})
			first.Renames = []migrate.Rename{migrate.RenameIndex(releaseIndex(e, p, index("_ix_new", "name")[0]).(migrate.NamedIndex), p+"_ix")}
			color := sqlb.Col[string](o, "color")
			switch ct := later.Tables[0].(type) {
			case *ddl.CreateTableReady[pg.Dialect]:
				later.Tables[0] = ct.Index(pg.CreateIndex(pg.Index{Name: p + "_ix"}, o).OnColumns(color))
			case *ddl.CreateTableReady[sqliteddl.Dialect]:
				later.Tables[0] = ct.Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: p + "_ix"}, o).OnColumns(color))
			}
			return []migrate.Contribution{first, later}
		}},
		{name: "a view dropped by a migration", on: []string{render.DialectPostgres, render.DialectMySQL}, before: "CREATE VIEW acs_view AS SELECT id FROM acs_notes", at: func(e autoEngine, gen int) []migrate.Contribution {
			first := gearAt(e, p, gen, releaseSpec{})
			later := migrate.Contribution{Owner: "acme/later", Generation: gen, After: []string{"acme/widgets"}, Tables: []migrate.Table{movedTable(e, o, "red", false)}}
			if gen == 1 {
				later.Tables = append(later.Tables, movedTable(e, n, "red", false))
			} else {
				first.Migrations = []migrate.Migration{migrationOf("drop_view", "DROP VIEW acs_view")}
				later.Retired = []migrate.Retirement{migrate.RetireTable(n)}
			}
			return []migrate.Contribution{first, later}
		}},
		{name: "a table's reference dropped with it", at: func(e autoEngine, gen int) []migrate.Contribution {
			ref := releaseRef{p + "_ref", "note_id"}
			if gen == 1 {
				return []migrate.Contribution{refsAt(e, p, 1, releaseSpec{cols: []ddl.ColumnSpec{refCol(p, "note_id")}}, ref),
					{Owner: "acme/later", Generation: 1, After: []string{"acme/widgets"}, Tables: []migrate.Table{movedTable(e, o, "red", false)}}}
			}
			return []migrate.Contribution{{Owner: "acme/widgets", Generation: 2, Retired: []migrate.Retirement{migrate.RetireTable(widgetsT(p)), migrate.RetireTable(n)}},
				{Owner: "acme/later", Generation: 2, After: []string{"acme/widgets"}, Tables: []migrate.Table{movedTable(e, o, "red", false, noteColumn(o))}}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachAutoEngine(t, p, func(t *testing.T, e autoEngine, db *sql.DB) {
				if len(c.on) > 0 && !slices.Contains(c.on, e.name) {
					t.Skip("another engine's")
				}
				cfg := autoConfig(e, p)
				cfg.AllowDrop = true
				if e.name != render.DialectSQLite {
					_, _ = db.Exec("DROP VIEW IF EXISTS acs_view")
					t.Cleanup(func() { _, _ = db.Exec("DROP VIEW IF EXISTS acs_view") })
				}
				if _, err := migrate.Auto(t.Context(), db, cfg, c.at(e, 1)...); err != nil {
					t.Fatal(err)
				}
				if c.before != "" {
					mustExec(t, db, c.before)
				}
				if res, err := migrate.Auto(t.Context(), db, cfg, c.at(e, 2)...); err != nil {
					t.Fatalf("%v\n%s", err, res.Applied.Text())
				}
				if text := planText(t, db, cfg, c.at(e, 2)...); text != "nothing to apply\n" {
					t.Errorf("the plan afterwards:\n%s", text)
				}
			})
		})
	}
}
