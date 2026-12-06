package enginetest

import (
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

// Contribution.Extend on real databases: a core owner declares the widgets
// table, and a plugin, an owner of its own, adds a rating column and an index
// on it and the table's name to it. Through Auto: a fresh database gets the
// table from the core and the column from the plugin, each recorded under its
// own owner; a second run is silent, for both owners; a plugin added to an
// existing table adds only its own; and a plugin that retires its column has
// it dropped under AllowDrop. SQLite and MySQL add the column; an index added
// to an existing table there is ErrNotInPhase1, as it is for an owned table,
// and so is a drop.

// reviewsOwner is the plugin's owner name.
const reviewsOwner = "acme/reviews"

// ratingCol is the column the plugin adds to prefix's widgets.
func ratingCol(prefix string) sqlb.Expr[int64] { return sqlb.Col[int64](widgetsT(prefix), "rating") }

// ratingIndex is the plugin's index on the rating and the core's name
// column, written for e.
func ratingIndex(e autoEngine, prefix string) migrate.ExtensionIndex {
	w, name := widgetsT(prefix), prefix+"_widgets_by_rating"
	switch e.name {
	case render.DialectSQLite:
		return sqliteddl.CreateIndex(sqliteddl.Index{Name: name}, w).OnColumns(ratingCol(prefix), nameCol(prefix))
	case render.DialectMySQL:
		return mysql.CreateIndex(mysql.Index{Name: name}, w).OnColumns(ratingCol(prefix), nameCol(prefix))
	}
	return pg.CreateIndex(pg.Index{Name: name}, w).OnColumns(ratingCol(prefix), nameCol(prefix))
}

// reviewsAt is the plugin at generation gen, extending widgets with the
// rating column, and with its index when withIndex is true.
func reviewsAt(e autoEngine, prefix string, gen int, withIndex bool) migrate.Contribution {
	x := migrate.TableExtension{Table: widgetsT(prefix), Columns: []ddl.ColumnSpec{ddl.Column(ratingCol(prefix)).Default(0)}}
	if withIndex {
		x.Indexes = []migrate.ExtensionIndex{ratingIndex(e, prefix)}
	}
	return migrate.Contribution{Owner: reviewsOwner, Generation: gen, Extend: []migrate.TableExtension{x}}
}

// appliedOwners is each applied change as "owner kind object".
func appliedOwners(res migrate.Result) []string {
	var out []string
	for _, c := range res.Applied {
		out = append(out, c.Owner+" "+c.Kind.String()+" "+c.Object)
	}
	return out
}

func TestExtend_Postgres(t *testing.T) { extendFresh(t, autoEngines()[render.DialectPostgres]) }
func TestExtend_SQLite(t *testing.T)   { extendFresh(t, autoEngines()[render.DialectSQLite]) }
func TestExtend_MySQL(t *testing.T)    { extendFresh(t, autoEngines()[render.DialectMySQL]) }

// extendFresh is the core and the plugin on a new database, then again, then
// the core's view without the plugin.
func extendFresh(t *testing.T, e autoEngine) {
	ctx := t.Context()
	db := freshAutoDB(t, e, "xf")
	cfg := autoConfig(e, "xf")
	onPostgres := e.name == render.DialectPostgres
	core, plugin := widgetsAt(e, "xf", 1), reviewsAt(e, "xf", 1, onPostgres)
	// The plugin is listed first and sorts first; it still runs after the
	// table exists.
	res, err := migrate.Auto(ctx, db, cfg, plugin, core)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`acme/widgets create table table "xf_widgets"`, `acme/reviews add column table "xf_widgets" column "rating"`}
	if onPostgres {
		want = append(want, `acme/reviews add index table "xf_widgets" index "xf_widgets_by_rating"`)
	}
	if got := appliedOwners(res); !slices.Equal(got, want) {
		t.Fatalf("applied %q, want %q", got, want)
	}
	if len(res.Findings) != 0 {
		t.Errorf("findings on a fresh database: %v", res.Findings)
	}
	if got := columnShape(t, e, db, "xf_widgets", "rating"); got != "not null 0" {
		t.Errorf("the plugin's column is %q", got)
	}
	if onPostgres {
		if got := indexDef(t, db, "xf_widgets_by_rating"); got != "valid CREATE INDEX xf_widgets_by_rating ON xf_widgets USING btree (rating, name)" {
			t.Errorf("the plugin's index is %q", got)
		}
	}
	rows := ledgerRows(t, e, db, "xf")
	var reviews []string
	for _, r := range rows {
		if strings.HasPrefix(r, reviewsOwner+" ") {
			reviews = append(reviews, r)
		}
		if strings.HasPrefix(r, "acme/widgets ") && strings.Contains(r, "rating") {
			t.Errorf("a core row names the plugin's column: %s", r)
		}
	}
	if n := len(want); len(reviews) != n {
		// The plugin's changes and its state row.
		t.Errorf("the plugin's ledger rows: %q, want %d", reviews, n)
	}
	if last := reviews[len(reviews)-1]; !strings.Contains(last, " state 1 ") {
		t.Errorf("the plugin's last row is not its state at generation 1: %s", last)
	}
	mustExec(t, db, "INSERT INTO xf_widgets (id, name) VALUES (1, 'bolt')")

	// A second start is silent for both owners.
	res, err = migrate.Auto(ctx, db, cfg, core, plugin)
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("a second run: applied %v, findings %v, %v", appliedOwners(res), res.Findings, err)
	}
	emptyPlan(t, db, cfg, core, plugin)

	// The core alone sees the plugin's column as undeclared, left in place:
	// it is the plugin's only while the plugin is contributed.
	res, err = migrate.Auto(ctx, db, cfg, core)
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("the core alone: applied %v, %v", appliedOwners(res), err)
	}
	if got := findingsAbout(res, `table "xf_widgets" column "rating"`); len(got) != 1 || !strings.Contains(got[0], "no definition declares it; left in place") {
		t.Errorf("the core alone, about the plugin's column: %q", got)
	}
	if got := columnShape(t, e, db, "xf_widgets", "rating"); got != "not null 0" {
		t.Errorf("the core alone changed the plugin's column to %q", got)
	}
}

func TestExtend_LaterPostgres(t *testing.T) { extendLater(t, autoEngines()[render.DialectPostgres]) }
func TestExtend_LaterSQLite(t *testing.T)   { extendLater(t, autoEngines()[render.DialectSQLite]) }
func TestExtend_LaterMySQL(t *testing.T)    { extendLater(t, autoEngines()[render.DialectMySQL]) }

// extendLater is a plugin added to a table that holds rows: it adds only its
// own column (and its index, on Postgres; refused on the others, with nothing
// of the plugin applied), and the rows keep their values.
func extendLater(t *testing.T, e autoEngine) {
	ctx := t.Context()
	db := freshAutoDB(t, e, "xl")
	cfg := autoConfig(e, "xl")
	core := widgetsAt(e, "xl", 1)
	if _, err := migrate.Auto(ctx, db, cfg, core); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO xl_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut')")
	if e.name != render.DialectPostgres {
		_, err := migrate.Auto(ctx, db, cfg, core, reviewsAt(e, "xl", 1, true))
		if !errors.Is(err, migrate.ErrRefused) || !errors.Is(err, migrate.ErrNotInPhase1) || !strings.Contains(err.Error(), reviewsOwner) {
			t.Fatalf("an index added to an existing table on %s: %v, want the plugin refused with ErrNotInPhase1", e.name, err)
		}
		if got := columnShape(t, e, db, "xl_widgets", "rating"); got != "" {
			t.Fatalf("the refused plugin added its column: %q", got)
		}
	}
	plugin := reviewsAt(e, "xl", 1, e.name == render.DialectPostgres)
	res, err := migrate.Auto(ctx, db, cfg, core, plugin)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Applied {
		if c.Owner != reviewsOwner {
			t.Errorf("adding the plugin applied a change of %s: %s %s", c.Owner, c.Kind, c.Object)
		}
	}
	if got := appliedOwners(res); len(got) == 0 || got[0] != `acme/reviews add column table "xl_widgets" column "rating"` {
		t.Errorf("applied %q", got)
	}
	var sum int64
	if err := db.QueryRow("SELECT sum(rating) + count(*) FROM xl_widgets").Scan(&sum); err != nil || sum != 2 {
		t.Errorf("the rows after the column was added: %d, %v; want two rows rated 0", sum, err)
	}
	emptyPlan(t, db, cfg, core, plugin)
}

// TestExtend_RemovedPostgres is a plugin that stops declaring its column:
// it keeps the extension, empty, and retires the column and the index. The
// core never reports them; without AllowDrop the plugin reports them left in
// place; with it they are dropped under the plugin, breaking, and the core's
// rows stay.
func TestExtend_RemovedPostgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xr")
	cfg := autoConfig(e, "xr")
	ctx := t.Context()
	core := widgetsAt(e, "xr", 1)
	if _, err := migrate.Auto(ctx, db, cfg, core, reviewsAt(e, "xr", 1, true)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO xr_widgets (id, name, rating) VALUES (1, 'bolt', 5)")
	w := widgetsT("xr")
	removed := migrate.Contribution{
		Owner: reviewsOwner, Generation: 2, Extend: []migrate.TableExtension{{Table: w}},
		Retired: []migrate.Retirement{migrate.RetireColumn(w, "rating"), migrate.RetireIndex(w, "xr_widgets_by_rating")},
	}
	res, err := migrate.Auto(ctx, db, cfg, core, removed)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Findings {
		if f.Owner != reviewsOwner || !strings.Contains(f.Message, "retired; left in place") {
			t.Errorf("without AllowDrop: %s", f)
		}
	}
	if len(res.Findings) != 2 {
		t.Errorf("without AllowDrop: findings %v, want the column and the index", res.Findings)
	}
	res, err = migrate.Auto(ctx, db, allowDrop(cfg), core, removed)
	want := []string{`acme/reviews drop index table "xr_widgets" index "xr_widgets_by_rating"`, `acme/reviews drop column table "xr_widgets" column "rating"`}
	if got := appliedOwners(res); err != nil || !slices.Equal(got, want) {
		t.Fatalf("under AllowDrop: applied %q, %v; want %q", got, err, want)
	}
	if got := columnShape(t, e, db, "xr_widgets", "rating"); got != "" {
		t.Errorf("the dropped column is %q", got)
	}
	var name string
	if err := db.QueryRow("SELECT name FROM xr_widgets WHERE id = 1").Scan(&name); err != nil || name != "bolt" {
		t.Errorf("the core's row after the drop: %q, %v", name, err)
	}
	for _, r := range ledgerRows(t, e, db, "xr") {
		if strings.Contains(r, "drop ") && (!strings.HasPrefix(r, reviewsOwner+" ") || !strings.Contains(r, " breaking ")) {
			t.Errorf("a drop row not the plugin's breaking change: %s", r)
		}
	}
	emptyPlan(t, db, allowDrop(cfg), core, removed)
}

// TestExtend_RemovedSQLite is the same removal on SQLite: the plugin's
// retired column, which nothing else uses, is dropped by DROP COLUMN under
// the plugin, and a second start drops nothing.
func TestExtend_RemovedSQLite(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "xs")
	cfg := autoConfig(e, "xs")
	ctx := t.Context()
	core := widgetsAt(e, "xs", 1)
	if _, err := migrate.Auto(ctx, db, cfg, core, reviewsAt(e, "xs", 1, false)); err != nil {
		t.Fatal(err)
	}
	w := widgetsT("xs")
	removed := migrate.Contribution{Owner: reviewsOwner, Generation: 2, Extend: []migrate.TableExtension{{Table: w}}, Retired: []migrate.Retirement{migrate.RetireColumn(w, "rating")}}
	res, err := migrate.Auto(ctx, db, allowDrop(cfg), core, removed)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeDropColumn || res.Applied[0].Owner != reviewsOwner {
		t.Fatalf("a drop on SQLite: applied\n%s%v", res.Applied.Text(), err)
	}
	if got := columnShape(t, e, db, "xs_widgets", "rating"); got != "" {
		t.Errorf("the dropped column is still there: %q", got)
	}
	again, err := migrate.Auto(ctx, db, allowDrop(cfg), core, removed)
	if err != nil || len(again.Applied) != 0 {
		t.Errorf("a second start applied\n%s%v", again.Applied.Text(), err)
	}
}

// TestExtend_ChangesPostgres is the plugin changing its own column as an
// owner changes a table's: at generation 2 it renames rating to score and
// raises its default, and both changes run under the plugin, the rename
// breaking, while the core's generation and state rows do not move.
func TestExtend_ChangesPostgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xc")
	cfg := autoConfig(e, "xc")
	ctx := t.Context()
	core := widgetsAt(e, "xc", 1)
	if _, err := migrate.Auto(ctx, db, cfg, core, reviewsAt(e, "xc", 1, true)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO xc_widgets (id, name, rating) VALUES (1, 'bolt', 4)")
	coreRows := len(ledgerRows(t, e, db, "xc"))
	w := widgetsT("xc")
	score := sqlb.Col[int64](w, "score")
	gen2 := migrate.Contribution{
		Owner: reviewsOwner, Generation: 2,
		Extend:  []migrate.TableExtension{{Table: w, Columns: []ddl.ColumnSpec{ddl.Column(score).Default(3)}, Indexes: []migrate.ExtensionIndex{pg.CreateIndex(pg.Index{Name: "xc_widgets_by_rating"}, w).OnColumns(score, nameCol("xc"))}}},
		Renames: []migrate.Rename{migrate.RenameColumn(score, "rating")},
	}
	res, err := migrate.Auto(ctx, db, cfg, core, gen2)
	want := []string{`acme/reviews rename column table "xc_widgets" column "score"`, `acme/reviews set default table "xc_widgets" column "score"`}
	if got := appliedOwners(res); err != nil || !slices.Equal(got, want) {
		t.Fatalf("generation 2: applied %q, %v; want %q", got, err, want)
	}
	if len(res.Findings) != 0 {
		t.Errorf("generation 2: findings %v", res.Findings)
	}
	if got := columnShape(t, e, db, "xc_widgets", "score"); got != "not null 3" {
		t.Errorf("the renamed column is %q", got)
	}
	var rating int64
	if err := db.QueryRow("SELECT score FROM xc_widgets WHERE id = 1").Scan(&rating); err != nil || rating != 4 {
		t.Errorf("the row's value after the rename: %d, %v", rating, err)
	}
	rows := ledgerRows(t, e, db, "xc")
	for _, r := range rows[coreRows:] {
		if !strings.HasPrefix(r, reviewsOwner+" ") {
			t.Errorf("generation 2 wrote a row of another owner: %s", r)
		}
	}
	if !slices.ContainsFunc(rows[coreRows:], func(r string) bool { return strings.Contains(r, "rename column") && strings.Contains(r, " breaking ") }) {
		t.Errorf("no breaking rename row: %q", rows[coreRows:])
	}
	emptyPlan(t, db, cfg, core, gen2)
}
