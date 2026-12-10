package enginetest

import (
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// An extended table its owner renames. The core owner renames xr_widgets to
// xrn_widgets (and its index) with hints; the plugin extends the table under
// its new name with the rating column it added before. A plan made from one
// snapshot (PlanDB, Status) lists only the core's renames: the plugin's
// column is read on the table under its old name, not reported missing and
// added again. Auto renames, adds nothing, keeps the column and its rows, and
// a second run is silent.

// byNameIndex is the core's index on the name column under prefix, written
// for e.
func byNameIndex(e autoEngine, prefix string) migrate.NamedIndex {
	w, name := widgetsT(prefix), prefix+"_widgets_by_name"
	switch e.name {
	case render.DialectSQLite:
		return sqliteddl.CreateIndex(sqliteddl.Index{Name: name}, w).OnColumns(nameCol(prefix))
	case render.DialectMySQL:
		return mysql.CreateIndex(mysql.Index{Name: name}, w).OnColumns(nameCol(prefix))
	}
	return pg.CreateIndex(pg.Index{Name: name}, w).OnColumns(nameCol(prefix))
}

func TestExtend_RenamedTablePostgres(t *testing.T) {
	extendRenamed(t, autoEngines()[render.DialectPostgres])
}
func TestExtend_RenamedTableSQLite(t *testing.T) {
	extendRenamed(t, autoEngines()[render.DialectSQLite])
}
func TestExtend_RenamedTableMySQL(t *testing.T) { extendRenamed(t, autoEngines()[render.DialectMySQL]) }

func extendRenamed(t *testing.T, e autoEngine) {
	ctx := t.Context()
	db := freshAutoDB(t, e, "xr")
	dropNew := func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent("xrn_widgets")) }
	dropNew()
	t.Cleanup(dropNew)
	cfg := autoConfig(e, "xr")
	if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "xr", 1), reviewsAt(e, "xr", 1, false)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO xr_widgets (id, name, rating) VALUES (1, 'bolt', 5)")

	core := widgetsAt(e, "xrn", 2)
	core.Renames = []migrate.Rename{migrate.RenameTable(widgetsT("xrn"), "xr_widgets"), migrate.RenameIndex(byNameIndex(e, "xrn"), "xr_widgets_by_name")}
	plugin := reviewsAt(e, "xrn", 2, false)
	plan, err := migrate.PlanDB(ctx, db, cfg, plugin, core)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range plan {
		if c.Owner != "acme/widgets" || !strings.HasPrefix(c.Kind.String(), "rename") {
			t.Errorf("the plan before the rename lists %s %s %s; want only the core's renames", c.Owner, c.Kind, c.Object)
		}
	}
	res, err := migrate.Auto(ctx, db, cfg, plugin, core)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`acme/widgets rename table table "xrn_widgets"`, `acme/widgets rename index table "xrn_widgets" index "xrn_widgets_by_name"`}
	if got := appliedOwners(res); !slices.Equal(got, want) {
		t.Errorf("applied %q, want %q", got, want)
	}
	if len(res.Findings) != 0 {
		t.Errorf("findings: %v", res.Findings)
	}
	if got := scalarOf(t, db, "SELECT rating FROM xrn_widgets WHERE id = 1"); got != "5" {
		t.Errorf("the plugin's column on the renamed table reads %q, want 5", got)
	}
	res, err = migrate.Auto(ctx, db, cfg, plugin, core)
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("a second run: applied %v, findings %v, %v", appliedOwners(res), res.Findings, err)
	}
}
