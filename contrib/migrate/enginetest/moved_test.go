package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The engine cases of a table moving between owners (Contribution.Moves): a
// plugin, acme/plugin, owns prefix_widgets; the next release declares the
// table in the core, acme/core, changed (another default, a column more),
// and the plugin is gone from the application. Each case reads the
// catalogue and the ledger back with SQL of its own.

// movedTable is table t on e: an id key, a nullable name (NOT NULL when
// nameNotNull), a color with the default def, and the extra columns.
func movedTable(e autoEngine, t sqlb.Table, def string, nameNotNull bool, extra ...ddl.ColumnSpec) migrate.Table {
	id := sqlb.Col[int64](t, "id")
	color := ddl.Column(sqlb.Col[string](t, "color")).Default(def)
	var name ddl.ColumnSpec = ddl.Column(sqlb.Col[*string](t, "name"))
	if nameNotNull {
		name = ddl.Column(sqlb.Col[string](t, "name"))
	}
	if e.name == render.DialectMySQL {
		// MySQL takes no literal default on a TEXT column.
		color = ddl.Column(sqlb.Col[string](t, "color")).As(ddl.RawType[string]("VARCHAR(20)")).Default(def)
	}
	cols := append([]ddl.ColumnSpec{ddl.Column(id), name, color}, extra...)
	switch e.name {
	case render.DialectPostgres:
		return pg.CreateTable(t).Columns(cols).Clause(pg.PrimaryKey(id))
	case render.DialectMySQL:
		return mysql.CreateTable(t).Columns(cols).Clause(mysql.PrimaryKey(id))
	default:
		return sqliteddl.CreateTable(t).Columns(cols).Clause(sqliteddl.PrimaryKey(id))
	}
}

// pluginOwner is the plugin at generation 1, owning prefix_widgets with the
// default 'red' and the extra columns.
func pluginOwner(e autoEngine, prefix string, extra ...ddl.ColumnSpec) migrate.Contribution {
	return migrate.Contribution{Owner: "acme/plugin", Generation: 1, Tables: []migrate.Table{movedTable(e, widgetsT(prefix), "red", false, extra...)}}
}

// noteColumn is the nullable column the core adds to the moved table.
func noteColumn(t sqlb.Table) ddl.ColumnSpec { return ddl.Column(sqlb.Col[*string](t, "note")) }

// coreOwner is the core at generation gen declaring prefix_widgets with the
// default 'blue' and a note, moved from the plugin when moved is true.
func coreOwner(e autoEngine, prefix string, gen int, moved, nameNotNull bool) migrate.Contribution {
	w := widgetsT(prefix)
	c := migrate.Contribution{Owner: "acme/core", Generation: gen, Tables: []migrate.Table{movedTable(e, w, "blue", nameNotNull, noteColumn(w))}}
	if moved {
		c.Moves = []migrate.Move{migrate.MovedFrom(w, "acme/plugin")}
	}
	return c
}

// rowsOf is the rows of the ledger whose owner and kind are given, as
// ledgerRows prints them, the name's sequence dropped.
func rowsOf(t *testing.T, e autoEngine, db *sql.DB, prefix, owner, kind string) []string {
	t.Helper()
	var out []string
	for _, r := range ledgerRows(t, e, db, prefix) {
		f := strings.SplitN(r, " ", 3)
		if f[0] != owner || !strings.HasPrefix(f[2], kind+" ") {
			continue
		}
		name, _, _ := strings.Cut(f[1], "/")
		out = append(out, f[0]+" "+name+" "+f[2])
	}
	return out
}

// moveTableCase is the engine case of ChangeMoveTable on e: the move is
// refused without the hint (the core would adopt a table of another shape),
// planned and applied with it, the core's changes made on the inherited
// record and the row kept; the plugin's state is written without the table
// one generation up, so the release that still has the plugin changes
// nothing; a second run does nothing and the hint is then stale.
func moveTableCase(t *testing.T, e autoEngine) {
	ctx := t.Context()
	db := freshAutoDB(t, e, "mv")
	cfg := autoConfig(e, "mv")
	if _, err := migrate.Auto(ctx, db, cfg, pluginOwner(e, "mv")); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO mv_widgets (id, name) VALUES (1, 'first')")

	if _, err := migrate.PlanDB(ctx, db, cfg, coreOwner(e, "mv", 1, false, false)); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "adopting it") {
		t.Fatalf("without the hint the core adopts a table of another shape, refused: %v", err)
	}
	// The move only writes ledger rows: the plan lists the core's changes,
	// planned on the plugin's record, and Inspect the move under Recording.
	plan, err := migrate.PlanDB(ctx, db, cfg, coreOwner(e, "mv", 1, true, false))
	if err != nil || len(plan) == 0 || slices.ContainsFunc(plan, func(c migrate.Change) bool { return c.Kind == migrate.ChangeMoveTable }) {
		t.Fatalf("the plan:\n%s(%v)", plan.Text(), err)
	}
	status, err := migrate.Inspect(ctx, db, cfg, coreOwner(e, "mv", 1, true, false))
	if err != nil || len(status) != 1 || len(status[0].Recording) != 1 || status[0].Recording[0].Kind != migrate.ChangeMoveTable || status[0].Recording[0].Detail != `moved from owner "acme/plugin"` {
		t.Fatalf("Inspect does not list the move under Recording: %+v, %v", status, err)
	}

	res, err := migrate.Auto(ctx, db, cfg, coreOwner(e, "mv", 1, true, false))
	if err != nil {
		t.Fatal(err)
	}
	if kinds := appliedKinds(res); len(kinds) < 2 || kinds[0] != `move table table "mv_widgets"` {
		t.Fatalf("applied %v", kinds)
	}
	if got := columnShape(t, e, db, "mv_widgets", "color"); !strings.Contains(got, "blue") {
		t.Errorf("color is %q after the move, want the core's default", got)
	}
	if got := columnShape(t, e, db, "mv_widgets", "note"); got == "" {
		t.Error("the core's note column was not added")
	}
	var name string
	if err := db.QueryRow("SELECT name FROM mv_widgets WHERE id = 1").Scan(&name); err != nil || name != "first" {
		t.Fatalf("the row did not survive the move: %q, %v", name, err)
	}
	if got := rowsOf(t, e, db, "mv", "acme/core", "change"); len(got) < 2 || got[0] != `acme/core change change 1 additive table "mv_widgets": moved from owner "acme/plugin"` {
		t.Errorf("the core's change rows: %q", got)
	}
	want := []string{
		"acme/plugin state state 1 - state: 1 tables",
		`acme/plugin state state 2 - state: 0 tables; table "mv_widgets" moved to owner "acme/core"`,
	}
	if got := rowsOf(t, e, db, "mv", "acme/plugin", "state"); !slices.Equal(got, want) {
		t.Errorf("the plugin's state rows:\n%q\nwant\n%q", got, want)
	}

	// The release that still has the plugin is older for it now: it changes
	// nothing, where its state at the same generation would have set the
	// default back to 'red'.
	older, err := migrate.Auto(ctx, db, cfg, pluginOwner(e, "mv"))
	if err != nil || len(older.Applied) != 0 || len(older.Older) != 1 || older.Older[0].Owner != "acme/plugin" {
		t.Fatalf("the older release: applied %v, older %+v, %v", appliedKinds(older), older.Older, err)
	}
	if got := columnShape(t, e, db, "mv_widgets", "color"); !strings.Contains(got, "blue") {
		t.Errorf("the older release moved the default back: %q", got)
	}

	again, err := migrate.Auto(ctx, db, cfg, coreOwner(e, "mv", 1, true, false))
	if err != nil || len(again.Applied) != 0 {
		t.Fatalf("a second run applied %v, %v", appliedKinds(again), err)
	}
	if got := rowsOf(t, e, db, "mv", "acme/core", "change"); strings.Count(strings.Join(got, "\n"), "moved from") != 1 {
		t.Errorf("the move is recorded more than once: %q", got)
	}
	stale, err := migrate.StaleHints(ctx, db, cfg, coreOwner(e, "mv", 1, true, false))
	if err != nil || len(stale) != 1 || stale[0].Code != migrate.LintStaleHint || stale[0].Object != `table "mv_widgets"` {
		t.Fatalf("the hint is stale once the move ran: %+v, %v", stale, err)
	}
}

// TestChangeMoveTable_Postgres is the move on Postgres.
func TestChangeMoveTable_Postgres(t *testing.T) {
	moveTableCase(t, autoEngines()[render.DialectPostgres])
}

// TestChangeMoveTable_SQLite is the move on SQLite, where the core's changes
// are a rebuild of the moved table.
func TestChangeMoveTable_SQLite(t *testing.T) {
	moveTableCase(t, autoEngines()[render.DialectSQLite])
}

// TestChangeMoveTable_MySQL is the move on MySQL, where the move runs in a
// transaction with its row although every DDL change runs alone.
func TestChangeMoveTable_MySQL(t *testing.T) {
	moveTableCase(t, autoEngines()[render.DialectMySQL])
}

// TestMove_WithARename moves the table and renames it in one release, with
// both hints: the rename runs, then the move, whose row names the old name,
// then the core's changes. The release that still has the plugin is older
// for it, so it never creates the old table again, empty.
func TestMove_WithARename(t *testing.T) {
	eachAutoEngine(t, "mr", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "mr")
		gadgets := sqlb.Table{Name: "mr_gadgets"}
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(gadgets.Name)) })
		if _, err := migrate.Auto(ctx, db, cfg, pluginOwner(e, "mr")); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO mr_widgets (id, name) VALUES (1, 'first')")
		core := migrate.Contribution{
			Owner: "acme/core", Generation: 1, Tables: []migrate.Table{movedTable(e, gadgets, "blue", false)},
			Renames: []migrate.Rename{migrate.RenameTable(gadgets, "mr_widgets")},
			Moves:   []migrate.Move{migrate.MovedFrom(gadgets, "acme/plugin")},
		}
		res, err := migrate.Auto(ctx, db, cfg, core)
		if err != nil {
			t.Fatal(err)
		}
		kinds := appliedKinds(res)
		if len(kinds) < 3 || kinds[0] != `rename table table "mr_gadgets"` || kinds[1] != `move table table "mr_gadgets"` || res.Applied[1].Detail != `moved from owner "acme/plugin", which held it as "mr_widgets"` {
			t.Fatalf("applied %v (%+v)", kinds, res.Applied)
		}
		if got := columnShape(t, e, db, "mr_gadgets", "color"); !strings.Contains(got, "blue") {
			t.Errorf("color is %q", got)
		}
		older, err := migrate.Auto(ctx, db, cfg, pluginOwner(e, "mr"))
		if err != nil || len(older.Applied) != 0 || len(older.Older) != 1 {
			t.Fatalf("the older release: applied %v, older %+v, %v", appliedKinds(older), older.Older, err)
		}
		if tableExists(t, e, db, "mr_widgets") {
			t.Error("the older release created the moved table again under its old name")
		}
		var n int
		if err := db.QueryRow("SELECT count(*) FROM mr_gadgets").Scan(&n); err != nil || n != 1 {
			t.Fatalf("the renamed table holds %d rows, %v", n, err)
		}
	})
}

// TestMove_ThePluginKeepsAColumn is the plugin still in the application: the
// core takes the table and the plugin keeps its own column as an extension.
// The move writes no state for the plugin, whose own plan writes it; the
// plugin's column is left as it is and nothing is planned afterwards.
func TestMove_ThePluginKeepsAColumn(t *testing.T) {
	eachAutoEngine(t, "mk", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "mk")
		w := widgetsT("mk")
		flag := ddl.Column(sqlb.Col[bool](w, "flagged")).Default(false)
		if _, err := migrate.Auto(ctx, db, cfg, pluginOwner(e, "mk", flag)); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO mk_widgets (id, name) VALUES (1, 'first')")
		core := migrate.Contribution{Owner: "acme/core", Generation: 1, Tables: []migrate.Table{movedTable(e, w, "blue", false)},
			Moves: []migrate.Move{migrate.MovedFrom(w, "acme/plugin")}}
		plugin := migrate.Contribution{Owner: "acme/plugin", Generation: 2, Extend: []migrate.TableExtension{{Table: w, Columns: []ddl.ColumnSpec{flag}}}}
		res, err := migrate.Auto(ctx, db, cfg, plugin, core)
		if err != nil {
			t.Fatal(err)
		}
		if kinds := appliedKinds(res); len(kinds) < 2 || kinds[0] != `move table table "mk_widgets"` {
			t.Fatalf("applied %v", kinds)
		}
		want := []string{
			"acme/plugin state state 1 - state: 1 tables",
			"acme/plugin state state 2 - state: 0 tables, 1 extended",
		}
		if got := rowsOf(t, e, db, "mk", "acme/plugin", "state"); !slices.Equal(got, want) {
			t.Errorf("the plugin's state rows:\n%q\nwant\n%q", got, want)
		}
		if got := columnShape(t, e, db, "mk_widgets", "flagged"); got == "" {
			t.Error("the plugin's column is gone")
		}
		if got := planText(t, db, cfg, plugin, core); got != "nothing to apply\n" {
			t.Errorf("planned again:\n%s", got)
		}
	})
}

// TestMove_OnAFreshDatabase is the hint on a database the plugin never
// held: the table is created as any other, with no move row and no row for
// the plugin.
func TestMove_OnAFreshDatabase(t *testing.T) {
	eachAutoEngine(t, "mf", func(t *testing.T, e autoEngine, db *sql.DB) {
		res, err := migrate.Auto(t.Context(), db, autoConfig(e, "mf"), coreOwner(e, "mf", 1, true, false))
		if err != nil {
			t.Fatal(err)
		}
		if kinds := appliedKinds(res); !slices.Equal(kinds, []string{`create table table "mf_widgets"`}) {
			t.Errorf("applied %v", kinds)
		}
		if got := rowsOf(t, e, db, "mf", "acme/plugin", "state"); len(got) != 0 {
			t.Errorf("rows for the plugin: %q", got)
		}
	})
}

// TestMove_ATableGoneIsRefused is the plugin's recorded table missing from
// the database: the move is refused, since creating it empty would hide that
// its rows are gone; without the hint the core creates it.
func TestMove_ATableGoneIsRefused(t *testing.T) {
	eachAutoEngine(t, "mg", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "mg")
		if _, err := migrate.Auto(ctx, db, cfg, pluginOwner(e, "mg")); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "DROP TABLE mg_widgets")
		_, err := migrate.Auto(ctx, db, cfg, coreOwner(e, "mg", 1, true, false))
		if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "its rows are gone") {
			t.Fatalf("the move of a missing table: %v", err)
		}
		if tableExists(t, e, db, "mg_widgets") {
			t.Error("the refused move created the table")
		}
		if got := planText(t, db, cfg, coreOwner(e, "mg", 1, false, false)); !strings.Contains(got, "create table") {
			t.Errorf("without the hint the core creates the table:\n%s", got)
		}
	})
}

// TestMove_StopsAndResumes stops a move half-way: the core declares the name
// NOT NULL, and a row with a NULL is written once the move is made, after the
// run asked its checks, so that change fails after the move row
// and the plugin's state are written. The next release, with the name left
// nullable, finishes on the record the core inherited, and the move is
// recorded once.
func TestMove_StopsAndResumes(t *testing.T) {
	eachAutoEngine(t, "ms", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "ms")
		if _, err := migrate.Auto(ctx, db, cfg, pluginOwner(e, "ms")); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO ms_widgets (id, name) VALUES (1, 'bolt')")
		beside := cfg
		beside.Report = slog.New(&onFirstReport{Handler: slog.DiscardHandler, run: func() { mustExec(t, db, "UPDATE ms_widgets SET name = NULL") }})
		res, err := migrate.Auto(ctx, db, beside, coreOwner(e, "ms", 1, true, true))
		if err == nil {
			t.Fatalf("a NOT NULL over a NULL ran: %v", appliedKinds(res))
		}
		if kinds := appliedKinds(res); len(kinds) == 0 || kinds[0] != `move table table "ms_widgets"` {
			t.Fatalf("before the failure applied %v (%v)", kinds, err)
		}
		if got := rowsOf(t, e, db, "ms", "acme/plugin", "state"); len(got) != 2 {
			t.Fatalf("the plugin's state was not written before the failure: %q", got)
		}
		if _, err := migrate.Auto(ctx, db, cfg, coreOwner(e, "ms", 1, true, false)); err != nil {
			t.Fatalf("the run after: %v", err)
		}
		if got := planText(t, db, cfg, coreOwner(e, "ms", 1, true, false)); got != "nothing to apply\n" {
			t.Errorf("planned again:\n%s", got)
		}
		if got := rowsOf(t, e, db, "ms", "acme/core", "change"); strings.Count(strings.Join(got, "\n"), "moved from") != 1 {
			t.Errorf("the move is recorded %d times: %q", strings.Count(strings.Join(got, "\n"), "moved from"), got)
		}
	})
}

// onFirstReport runs run at the first line a run reports: between its changes.
type onFirstReport struct {
	slog.Handler
	run func()
}

// Enabled is true for every line.
func (*onFirstReport) Enabled(context.Context, slog.Level) bool { return true }

// Handle runs run once.
func (h *onFirstReport) Handle(context.Context, slog.Record) error {
	if h.run != nil {
		h.run()
		h.run = nil
	}
	return nil
}

// moveReleases is the three releases of the versioned case: the plugin with
// a NOT NULL rank, the core taking its table with the rank nullable and a
// note added, and the core adding a column. The change the core inherits is
// on an integer column, whose restatement is the same in both modes: a
// folded catalogue writes a default as declared where Postgres prints it
// with a cast, and knows no collation a declaration does not state where
// MySQL's MODIFY COLUMN restates the live one, so a set default's detail and
// a string column's MODIFY differ between the modes by design (V10).
func moveReleases(e autoEngine, prefix string) [][]migrate.Contribution {
	w := widgetsT(prefix)
	plugin := migrate.Contribution{Owner: "acme/plugin", Generation: 1, Tables: []migrate.Table{movedTable(e, w, "red", false, ddl.Column(sqlb.Col[int64](w, "rank")))}}
	rank := ddl.Column(sqlb.Col[*int64](w, "rank"))
	moves := []migrate.Move{migrate.MovedFrom(w, "acme/plugin")}
	second := migrate.Contribution{Owner: "acme/core", Generation: 1, Moves: moves, Tables: []migrate.Table{movedTable(e, w, "red", false, rank, noteColumn(w))}}
	third := migrate.Contribution{Owner: "acme/core", Generation: 2, Moves: moves, Tables: []migrate.Table{movedTable(e, w, "red", false, rank, noteColumn(w), ddl.Column(sqlb.Col[*string](w, "colour")))}}
	return [][]migrate.Contribution{{plugin}, {second}, {third}}
}

// TestVersioned_MoveIsAuto makes the three releases once with Auto and once
// with a file each and Up, and requires the same columns and ledger rows
// after each. The third file holds only the column the third release adds:
// the folded state holds the moved table once, as the core's, where the
// plugin's last state left in place would have overwritten it and the
// core's changes would have been planned again.
func TestVersioned_MoveIsAuto(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vm", func(t *testing.T, e autoEngine, autoDB *sql.DB) {
		cfg := autoConfig(e, "vm")
		releases := moveReleases(e, "vm")
		var shapes, rows [][]string
		for i, cs := range releases {
			if _, err := migrate.Auto(ctx, autoDB, cfg, cs...); err != nil {
				t.Fatalf("Auto, release %d: %v", i+1, err)
			}
			shapes = append(shapes, widgetsShape(t, e, autoDB, "vm"))
			rows = append(rows, comparableRows(t, e, autoDB, "vm"))
		}
		db := freshAutoDB(t, e, "vm")
		var dir migrate.Directory
		at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		for i, cs := range releases {
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "release" + string(rune('1'+i)), Now: at.Add(time.Duration(i) * time.Hour)}, cs...)
			if err != nil {
				t.Fatalf("Diff, release %d: %v", i+1, err)
			}
			if i == 2 {
				var kinds []string
				for _, op := range f.Ops {
					if op.Row != migrate.RowState {
						kinds = append(kinds, op.Kind.String()+" "+op.Object)
					}
				}
				if !slices.Equal(kinds, []string{`add column table "vm_widgets" column "colour"`}) {
					t.Fatalf("the third file holds %v, want only the added column", kinds)
				}
			}
			dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
			if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...); err != nil {
				t.Fatalf("Up, release %d: %v", i+1, err)
			}
			if got := widgetsShape(t, e, db, "vm"); !slices.Equal(got, shapes[i]) {
				t.Fatalf("release %d: the columns differ:\nversioned %v\nauto      %v", i+1, got, shapes[i])
			}
			if got := comparableRows(t, e, db, "vm"); !slices.Equal(got, rows[i]) {
				t.Fatalf("release %d: the ledgers differ:\nversioned:\n%s\nauto:\n%s", i+1, strings.Join(got, "\n"), strings.Join(rows[i], "\n"))
			}
			if err := migrate.Check(ctx, db, cfg, cs...); err != nil {
				t.Fatalf("release %d: Auto would still change the versioned database: %v", i+1, err)
			}
		}
	})
}
