package enginetest

import (
	"context"
	"database/sql"
	"errors"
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

// Postgres keeps the tables, indexes, sequences and views of a schema in one
// namespace, and SQLite the tables, indexes and views of a database; MySQL
// keeps index names per table. Two owners planned by separate Auto calls, or
// an owner and an object no owner declares, can therefore both want one
// index name on Postgres and SQLite, and validation, which sees only the
// contributions of one call, cannot tell. Up to contrib/migrate 0.1.25 the
// plan said "add index", the declared CREATE INDEX IF NOT EXISTS was skipped
// by the engine without a word, Auto recorded the change, and every later
// run planned the same index again: the table never had it. The plan now
// refuses the index, naming the object that holds the name.

// takenPrefix is the prefix of the tables these tests make.
const takenPrefix = "nt"

// takenIndex is the index name both owners declare.
const takenIndex = takenPrefix + "_by_label"

// takenTable is prefix_<name> on e with an id, a label and, for each name in
// indexes, an index of that name on the label, declared IF NOT EXISTS as a
// library that installs its tables itself declares it.
func takenTable(e autoEngine, name string, indexes ...string) migrate.Table {
	tb := sqlb.Table{Name: takenPrefix + "_" + name}
	id, label := sqlb.Col[int64](tb, "id"), sqlb.Col[string](tb, "label")
	switch e.name {
	case render.DialectPostgres:
		ct := pg.CreateTable(tb).Column(ddl.Column(id), ddl.Column(label)).Clause(pg.PrimaryKey(id))
		for _, ix := range indexes {
			ct = ct.Index(pg.CreateIndex(pg.Index{Name: ix}, tb).OnColumns(label).IfNotExists())
		}
		return ct
	case render.DialectMySQL:
		ct := mysql.CreateTable(tb).Column(ddl.Column(id), ddl.Column(label).As(ddl.RawType[string]("VARCHAR(100)"))).Clause(mysql.PrimaryKey(id))
		for _, ix := range indexes {
			ct = ct.Index(mysql.CreateIndex(mysql.Index{Name: ix}, tb).OnColumns(label).IfNotExists())
		}
		return ct
	}
	ct := sqliteddl.CreateTable(tb).Column(ddl.Column(id), ddl.Column(label)).Clause(sqliteddl.PrimaryKey(id))
	for _, ix := range indexes {
		ct = ct.Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: ix}, tb).OnColumns(label).IfNotExists())
	}
	return ct
}

// takenIndexOn is the declared index name on prefix_<table>, for a rename
// hint.
func takenIndexOn(e autoEngine, table, name string) migrate.NamedIndex {
	tb := sqlb.Table{Name: takenPrefix + "_" + table}
	label := sqlb.Col[string](tb, "label")
	switch e.name {
	case render.DialectPostgres:
		return pg.CreateIndex(pg.Index{Name: name}, tb).OnColumns(label)
	case render.DialectMySQL:
		return mysql.CreateIndex(mysql.Index{Name: name}, tb).OnColumns(label)
	}
	return sqliteddl.CreateIndex(sqliteddl.Index{Name: name}, tb).OnColumns(label)
}

// takenDB is e's database with none of this file's tables, which are
// dropped again when the test ends.
func takenDB(t *testing.T, e autoEngine) *sql.DB {
	t.Helper()
	db := e.open(t)
	drop := func() {
		for _, table := range []string{"_widgets", "_gadgets", "_by_label", "_ledger", "_ledger_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(takenPrefix+table))
		}
	}
	drop()
	t.Cleanup(drop)
	return db
}

// sharedNamespace reports whether e keeps index names in one namespace with
// every other table's, which is when the plan must refuse.
func sharedNamespace(e autoEngine) bool { return e.name != render.DialectMySQL }

// holderText is how a refusal names index takenIndex on prefix_widgets.
func holderText(e autoEngine) string {
	switch e.name {
	case render.DialectPostgres:
		return `index "nt_by_label" on table "public.nt_widgets"`
	}
	return `index "nt_by_label" on table "nt_widgets"`
}

// wantTaken checks err is the refusal of the index named takenIndex on
// prefix_gadgets, naming holder, and that nothing of the owner ran.
func wantTaken(t *testing.T, e autoEngine, db *sql.DB, err error, holder string) {
	t.Helper()
	if !errors.Is(err, migrate.ErrRefused) || !errors.Is(err, migrate.ErrNameTaken) {
		t.Fatalf("err = %v, want ErrRefused and ErrNameTaken", err)
	}
	if !strings.Contains(err.Error(), holder) {
		t.Errorf("the refusal does not name %s:\n%v", holder, err)
	}
	if got := tableIndexes(t, e, db, takenPrefix+"_gadgets"); slices.Contains(got, takenIndex+"(label)") {
		t.Errorf("gadgets has the index the plan refused: %v", got)
	}
}

// TestIndexNameTaken_CreateTable declares, in a second Auto call, a new
// table whose index has the name of another owner's index. Postgres and
// SQLite refuse the plan and create nothing for the owner, on this run and
// the next; MySQL creates the table with its index.
func TestIndexNameTaken_CreateTable(t *testing.T) {
	for _, name := range []string{render.DialectMySQL, render.DialectPostgres, render.DialectSQLite} {
		t.Run(name, func(t *testing.T) {
			e := autoEngines()[name]
			db := takenDB(t, e)
			ctx := context.Background()
			cfg := autoConfig(e, takenPrefix)
			widgets := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{takenTable(e, "widgets", takenIndex)}}
			gadgets := migrate.Contribution{Owner: "acme/gadgets", Generation: 1, Tables: []migrate.Table{takenTable(e, "gadgets", takenIndex)}}
			if _, err := migrate.Auto(ctx, db, cfg, widgets); err != nil {
				t.Fatal(err)
			}
			for run := 1; run <= 2; run++ {
				_, err := migrate.Auto(ctx, db, cfg, gadgets)
				if !sharedNamespace(e) {
					if err != nil {
						t.Fatalf("run %d: %v", run, err)
					}
					if got := tableIndexes(t, e, db, takenPrefix+"_gadgets"); !slices.Equal(got, []string{takenIndex + "(label)"}) {
						t.Errorf("run %d: gadgets has %v", run, got)
					}
					continue
				}
				wantTaken(t, e, db, err, holderText(e))
				var n int
				if err := db.QueryRow("SELECT count(*) FROM " + e.d.QuoteIdent(takenPrefix+"_ledger") + " WHERE " + e.d.QuoteIdent("owner") + " = 'acme/gadgets'").Scan(&n); err != nil || n != 0 {
					t.Errorf("run %d: the ledger holds %d rows of acme/gadgets (%v)", run, n, err)
				}
			}
			if got := tableIndexes(t, e, db, takenPrefix+"_widgets"); !slices.Equal(got, []string{takenIndex + "(label)"}) {
				t.Errorf("widgets has %v", got)
			}
		})
	}
}

// takenSetup runs acme/widgets with its index named takenIndex and
// acme/gadgets at generation 1 with its index named nt_gadgets_by_label.
func takenSetup(t *testing.T, e autoEngine) (*sql.DB, migrate.Config, migrate.Contribution) {
	t.Helper()
	db := takenDB(t, e)
	cfg := autoConfig(e, takenPrefix)
	widgets := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{takenTable(e, "widgets", takenIndex)}}
	if _, err := migrate.Auto(context.Background(), db, cfg, widgets); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Auto(context.Background(), db, cfg, migrate.Contribution{Owner: "acme/gadgets", Generation: 1, Tables: []migrate.Table{takenTable(e, "gadgets", "nt_gadgets_by_label")}}); err != nil {
		t.Fatal(err)
	}
	return db, cfg, widgets
}

// TestIndexNameTaken_AddIndex adds, at generation 2, an index to an existing
// table under a name another owner's index holds, then under a name a table
// no owner declares holds. Postgres and SQLite refuse both, in the plan and
// in Auto; MySQL adds the index.
func TestIndexNameTaken_AddIndex(t *testing.T) {
	for _, name := range []string{render.DialectMySQL, render.DialectPostgres, render.DialectSQLite} {
		t.Run(name, func(t *testing.T) {
			e := autoEngines()[name]
			db, cfg, widgets := takenSetup(t, e)
			ctx := context.Background()
			gadgets := migrate.Contribution{Owner: "acme/gadgets", Generation: 2, Tables: []migrate.Table{takenTable(e, "gadgets", "nt_gadgets_by_label", takenIndex)}}
			if !sharedNamespace(e) {
				if _, err := migrate.Auto(ctx, db, cfg, gadgets); err != nil {
					t.Fatal(err)
				}
				if got := tableIndexes(t, e, db, takenPrefix+"_gadgets"); !slices.Equal(got, []string{takenIndex + "(label)", "nt_gadgets_by_label(label)"}) {
					t.Errorf("gadgets has %v", got)
				}
				return
			}
			_, err := migrate.PlanDB(ctx, db, cfg, gadgets)
			wantTaken(t, e, db, err, holderText(e))
			_, err = migrate.Auto(ctx, db, cfg, gadgets)
			wantTaken(t, e, db, err, holderText(e))

			// A name a table no owner declares holds.
			if _, err := db.Exec("DROP INDEX " + e.d.QuoteIdent(takenIndex)); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("CREATE TABLE " + e.d.QuoteIdent(takenPrefix+"_by_label") + " (x INTEGER)"); err != nil {
				t.Fatal(err)
			}
			schemaDot := ""
			if e.name == render.DialectPostgres {
				schemaDot = "public."
			}
			_, err = migrate.Auto(ctx, db, cfg, gadgets)
			wantTaken(t, e, db, err, `table "`+schemaDot+`nt_by_label"`)
			if _, err := db.Exec("DROP TABLE " + e.d.QuoteIdent(takenPrefix+"_by_label")); err != nil {
				t.Fatal(err)
			}
			// Once the name is free, the index is added.
			if _, err := migrate.Auto(ctx, db, cfg, gadgets); err != nil {
				t.Fatal(err)
			}
			if got := tableIndexes(t, e, db, takenPrefix+"_gadgets"); !slices.Equal(got, []string{takenIndex + "(label)", "nt_gadgets_by_label(label)"}) {
				t.Errorf("gadgets has %v once the name is free", got)
			}
			// And widgets, whose index is gone, is refused it in turn.
			_, err = migrate.Auto(ctx, db, cfg, widgets)
			if !errors.Is(err, migrate.ErrNameTaken) {
				t.Errorf("widgets' index under the name gadgets now holds: %v", err)
			}
		})
	}
}

// TestIndexNameTaken_RenameIndex renames acme/gadgets's index, at generation
// 2, to the name acme/widgets's index holds. Postgres and SQLite refuse it
// and leave the index as it was (SQLite, which has no ALTER INDEX, would
// have dropped it and skipped its CREATE INDEX IF NOT EXISTS); MySQL renames
// it.
func TestIndexNameTaken_RenameIndex(t *testing.T) {
	for _, name := range []string{render.DialectMySQL, render.DialectPostgres, render.DialectSQLite} {
		t.Run(name, func(t *testing.T) {
			e := autoEngines()[name]
			db, cfg, _ := takenSetup(t, e)
			renamed := migrate.Contribution{Owner: "acme/gadgets", Generation: 2, Tables: []migrate.Table{takenTable(e, "gadgets", takenIndex)},
				Renames: []migrate.Rename{migrate.RenameIndex(takenIndexOn(e, "gadgets", takenIndex), "nt_gadgets_by_label")}}
			_, err := migrate.Auto(context.Background(), db, cfg, renamed)
			if !sharedNamespace(e) {
				if err != nil {
					t.Fatal(err)
				}
				if got := tableIndexes(t, e, db, takenPrefix+"_gadgets"); !slices.Equal(got, []string{takenIndex + "(label)"}) {
					t.Errorf("gadgets has %v", got)
				}
				return
			}
			wantTaken(t, e, db, err, holderText(e))
			if got := tableIndexes(t, e, db, takenPrefix+"_gadgets"); !slices.Equal(got, []string{"nt_gadgets_by_label(label)"}) {
				t.Errorf("gadgets has %v after the refused rename", got)
			}
		})
	}
}

// TestIndexNameTaken_FreedByARename renames, at generation 2, the index of
// one of an owner's tables and gives its old name to a new index on another
// of its tables. The plan judges the name as the rename leaves it, so on
// every engine it lists the rename and the index, and Auto makes both.
func TestIndexNameTaken_FreedByARename(t *testing.T) {
	for _, name := range []string{render.DialectMySQL, render.DialectPostgres, render.DialectSQLite} {
		t.Run(name, func(t *testing.T) {
			e := autoEngines()[name]
			db := takenDB(t, e)
			ctx := context.Background()
			cfg := autoConfig(e, takenPrefix)
			gen1 := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{takenTable(e, "widgets", takenIndex), takenTable(e, "gadgets")}}
			if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
				t.Fatal(err)
			}
			gen2 := migrate.Contribution{Owner: "acme/widgets", Generation: 2,
				Tables:  []migrate.Table{takenTable(e, "widgets", "nt_widgets_by_label"), takenTable(e, "gadgets", takenIndex)},
				Renames: []migrate.Rename{migrate.RenameIndex(takenIndexOn(e, "widgets", "nt_widgets_by_label"), takenIndex)}}
			plan, err := migrate.PlanDB(ctx, db, cfg, gen2)
			if err != nil {
				t.Fatal(err)
			}
			var kinds []string
			for _, c := range plan {
				kinds = append(kinds, c.Kind.String())
			}
			if !slices.Equal(kinds, []string{"rename index", "add index"}) {
				t.Errorf("plan: %v", kinds)
			}
			if _, err := migrate.Auto(ctx, db, cfg, gen2); err != nil {
				t.Fatal(err)
			}
			if got := tableIndexes(t, e, db, takenPrefix+"_widgets"); !slices.Equal(got, []string{"nt_widgets_by_label(label)"}) {
				t.Errorf("widgets has %v", got)
			}
			if got := tableIndexes(t, e, db, takenPrefix+"_gadgets"); !slices.Equal(got, []string{takenIndex + "(label)"}) {
				t.Errorf("gadgets has %v", got)
			}
		})
	}
}
