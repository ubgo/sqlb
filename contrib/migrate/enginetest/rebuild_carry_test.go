package enginetest

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// What a release retires, and what another owner declares, on a table SQLite
// rebuilds: the rebuild writes the table from its declaration, and carries
// what the declaration rightly lacks (plan_sqlite_carry.go). Before, each of
// these releases was refused on every start.

// carryShape is one release of the widgets table of these tests: id, name and
// color, whose default is color, and the columns and checks named. A check
// lists the words its column may hold.
type carryShape struct {
	color   string
	columns []string
	checks  []carryCheck
}

// carryCheck is a check named name that column holds one of words.
type carryCheck struct {
	name, column string
	words        []string
}

// carryTable is prefix's widgets table at shape s on e's engine.
func carryTable(e autoEngine, prefix string, s carryShape) migrate.Table {
	w := widgetsT(prefix)
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	text := func(c ddl.ColumnDef[string]) ddl.ColumnSpec {
		if e.name == render.DialectMySQL {
			return c.As(ddl.RawType[string]("VARCHAR(100)"))
		}
		return c
	}
	cols := []ddl.ColumnSpec{ddl.Column(id), text(ddl.Column(name)), text(ddl.Column(sqlb.Col[string](w, "color")).Default(s.color))}
	for _, c := range s.columns {
		cols = append(cols, text(ddl.Column(sqlb.Col[string](w, c)).Default("a")))
	}
	var cons []ddl.Constraint
	for _, c := range s.checks {
		cons = append(cons, ddl.OneOf(ddl.TableConstraint{Table: w, Name: c.name}, sqlb.Col[string](w, c.column), c.words...))
	}
	switch e.name {
	case render.DialectPostgres:
		return pg.CreateTable(w).Columns(cols).Clause(pg.PrimaryKey(id)).Constraint(cons...)
	case render.DialectMySQL:
		return mysql.CreateTable(w).Columns(cols).Clause(mysql.PrimaryKey(id)).Constraint(cons...)
	}
	return sqliteddl.CreateTable(w).Columns(cols).Clause(sqliteddl.PrimaryKey(id)).Constraint(cons...)
}

// carryAt is the owner of carryTable at generation gen.
func carryAt(e autoEngine, prefix string, gen int, s carryShape, retired ...migrate.Retirement) migrate.Contribution {
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{carryTable(e, prefix, s)}, Retired: retired}
}

// accepts reports whether prefix's widgets take value in column.
func accepts(e autoEngine, db *sql.DB, prefix, column, value string) bool {
	_, err := db.Exec("UPDATE " + e.d.QuoteIdent(prefix+"_widgets") + " SET " + e.d.QuoteIdent(column) + " = '" + value + "' WHERE id = 1")
	return err == nil
}

// settled fails the test unless a further start of cs applies nothing.
func settled(t *testing.T, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) {
	t.Helper()
	res, err := migrate.Auto(t.Context(), db, cfg, cs...)
	if err != nil || len(res.Applied) != 0 {
		t.Errorf("a further start applied\n%s%v", res.Applied.Text(), err)
	}
}

// TestAuto_RetiredKeptThroughARebuild retires a check, a column, and a column
// with a check on it in a release that changes another column's default,
// which SQLite makes by rebuilding the table. Without AllowDrop the release
// runs, and everything retired is still there and still enforced, the rows
// unchanged; a second start applies nothing. The next start, with AllowDrop,
// drops each, one change apiece, and nothing else: the check the declaration
// keeps still refuses, and the rows are all there.
func TestAuto_RetiredKeptThroughARebuild(t *testing.T) {
	eachAutoEngine(t, "rk", func(t *testing.T, e autoEngine, db *sql.DB) {
		w := widgetsT("rk")
		known := []string{"a", "b"}
		stays := carryCheck{"rk_kind_known", "kind", known}
		cfg := autoConfig(e, "rk")
		first := carryAt(e, "rk", 1, carryShape{"red", []string{"kind", "size", "size_unit", "note", "grade"}, []carryCheck{
			stays, {"rk_name_known", "name", known}, {"rk_color_known", "color", []string{"red", "blue"}}, {"rk_size_known", "size", known}, {"rk_grade_known", "grade", known}, {"rk_unit_known", "size_unit", known}}})
		if _, err := migrate.Auto(t.Context(), db, cfg, first); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO rk_widgets (id, name, size, note) VALUES (1, 'a', 'b', 'kept'), (2, 'b', 'a', 'too')")

		// size goes with the check on it, which nothing retires by name.
		// size_unit, whose name begins with it, stays, and so does its
		// check. grade and its check are each retired by name.
		next := carryAt(e, "rk", 2, carryShape{"blue", []string{"kind", "size_unit"}, []carryCheck{stays, {"rk_unit_known", "size_unit", known}}},
			migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "rk_name_known"}),
			migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "rk_color_known"}),
			migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "rk_grade_known"}),
			migrate.RetireColumn(w, "size"), migrate.RetireColumn(w, "note"), migrate.RetireColumn(w, "grade"))
		if res, err := migrate.Auto(t.Context(), db, cfg, next); err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeSetDefault {
			t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
		}
		for column, value := range map[string]string{"name": "z", "color": "green", "size": "z", "grade": "z", "kind": "z", "size_unit": "z"} {
			if accepts(e, db, "rk", column, value) {
				t.Errorf("without AllowDrop %s = %q was stored: its check is gone", column, value)
			}
		}
		rows := func(query string) string {
			t.Helper()
			var out []string
			r, err := db.Query(query)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			for r.Next() {
				var s string
				if err := r.Scan(&s); err != nil {
					t.Fatal(err)
				}
				out = append(out, s)
			}
			return strings.Join(out, ",")
		}
		if got := rows("SELECT size FROM rk_widgets ORDER BY id") + " " + rows("SELECT note FROM rk_widgets ORDER BY id"); got != "b,a kept,too" {
			t.Errorf("the retired columns hold %q after the rebuild", got)
		}
		mustExec(t, db, "INSERT INTO rk_widgets (id, name) VALUES (3, 'a')")
		if got := rows("SELECT size FROM rk_widgets WHERE id = 3"); got != "a" {
			t.Errorf("the retired column's default gave %q, want a", got)
		}
		settled(t, db, cfg, next)

		if e.name == render.DialectMySQL {
			// MySQL refuses to drop a column a check names; its check is
			// retired by name there.
			return
		}
		cfg.AllowDrop = true
		res, err := migrate.Auto(t.Context(), db, cfg, next)
		if e.name == render.DialectPostgres {
			// Postgres never cascades: a check on the dropped column is
			// named, and nothing is dropped.
			if !errors.Is(err, migrate.ErrRefused) || len(res.Applied) != 0 {
				t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
			}
			return
		}
		want := []string{
			`acme/widgets drop constraint table "rk_widgets" constraint "rk_color_known"`, `acme/widgets drop constraint table "rk_widgets" constraint "rk_grade_known"`, `acme/widgets drop constraint table "rk_widgets" constraint "rk_name_known"`,
			`acme/widgets drop column table "rk_widgets" column "grade"`, `acme/widgets drop column table "rk_widgets" column "note"`, `acme/widgets drop column table "rk_widgets" column "size"`}
		if got := appliedOwners(res); err != nil || !slices.Equal(got, want) {
			t.Fatalf("applied %q, %v, want %q", got, err, want)
		}
		if !accepts(e, db, "rk", "name", "z") || !accepts(e, db, "rk", "color", "green") {
			t.Error("a dropped check still refuses")
		}
		if accepts(e, db, "rk", "kind", "z") || accepts(e, db, "rk", "size_unit", "z") {
			t.Error("a drop lost a check the release declares")
		}
		if got := rows("SELECT id || kind || size_unit FROM rk_widgets ORDER BY id"); got != "1aa,2aa,3aa" {
			t.Errorf("rows %q after the drops", got)
		}
		settled(t, db, cfg, next)
	})
}

// TestAuto_RebuildRefusesTheUndeclared is the other half: a check or a column
// somebody added by hand, which no release declares or retires, still stops
// the rebuild and still stops a drop, with a message naming it and nothing
// changed, whatever is retired beside it and with AllowDrop or without. A
// check whose text only holds the retired column's name inside a longer one
// is not the retired column's, and is not dropped with it.
func TestAuto_RebuildRefusesTheUndeclared(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	w := widgetsT("ru")
	known := []string{"a", "b"}
	sizeKnown := carryCheck{"ru_size_known", "size", known}
	for _, c := range []struct{ name, byHand, lost string }{
		{"a check", `, CONSTRAINT "by_hand" CHECK (length("name") < 5)`, `check "by_hand"`},
		{"an unnamed check", `, CHECK (length("name") < 5)`, `an unnamed check`},
		{"an unnamed check beside one on the column", `, CHECK (length("name") < 5), CHECK ("size" <> 'q')`, `an unnamed check (length("name") < 5)`},
		{"a check naming a longer name", `, CONSTRAINT "by_hand" CHECK ("size_unit" <> 'size')`, `check "by_hand"`},
		{"a column", `, "by_hand" TEXT`, `column "by_hand"`},
		{"a unique constraint", `, UNIQUE ("name")`, `a UNIQUE constraint`},
	} {
		for _, allow := range []bool{false, true} {
			t.Run(c.name+map[bool]string{false: " kept", true: " with AllowDrop"}[allow], func(t *testing.T) {
				db := freshAutoDB(t, e, "ru")
				cfg := autoConfig(e, "ru")
				if _, err := migrate.Auto(t.Context(), db, cfg, carryAt(e, "ru", 1, carryShape{"red", []string{"size", "size_unit"}, []carryCheck{sizeKnown}})); err != nil {
					t.Fatal(err)
				}
				var create string
				read := func() (sql string) {
					t.Helper()
					if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE name = 'ru_widgets'").Scan(&sql); err != nil {
						t.Fatal(err)
					}
					return sql
				}
				create = read()
				at := strings.LastIndex(create, ")")
				if strings.HasPrefix(c.byHand, `, "`) {
					at = strings.Index(create, `, "color"`)
				}
				mustExec(t, db, "DROP TABLE ru_widgets")
				mustExec(t, db, create[:at]+c.byHand+create[at:])
				mustExec(t, db, "INSERT INTO ru_widgets (id, name) VALUES (1, 'a')")
				before := read()
				cfg.AllowDrop = allow
				retire := migrate.RetireColumn(w, "size")

				// The drop alone, then with a change that rebuilds.
				if allow {
					res, err := migrate.Auto(t.Context(), db, cfg, carryAt(e, "ru", 2, carryShape{"red", []string{"size_unit"}, nil}, retire))
					if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error()+planFindings(res), c.lost) {
						t.Errorf("the drop: applied\n%s%v", res.Applied.Text(), err)
					}
				}
				res, err := migrate.Auto(t.Context(), db, cfg, carryAt(e, "ru", 3, carryShape{"blue", []string{"size_unit"}, nil}, retire))
				if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error()+planFindings(res), c.lost) {
					t.Errorf("the rebuild: applied\n%s%v", res.Applied.Text(), err)
				}
				if after := read(); after != before {
					t.Errorf("a refused run changed the table:\n%s\nwas\n%s", after, before)
				}
			})
		}
	}
}

// planFindings is a result's findings as text.
func planFindings(res migrate.Result) string {
	var b strings.Builder
	for _, f := range res.Findings {
		b.WriteString(f.Object + " " + f.Message + "\n")
	}
	return b.String()
}

// TestExtend_ChecksThroughARebuild is a plugin's checked column on a table
// both owners go on changing. The core's change of its own default rebuilds
// the table on SQLite and keeps the plugin's check; the plugin adds a value
// to its set; both change in one release; and the plugin renames its column
// while the core changes its default, so the core's rebuild runs with the
// column under its old name or its new one. After each the check refuses what
// it should, a further start applies nothing, and no value is lost. Last,
// the plugin retires the column, which the core's rebuild keeps without
// AllowDrop and which goes with its check with it.
func TestExtend_ChecksThroughARebuild(t *testing.T) {
	eachAutoEngine(t, "xt", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "xt")
		core := func(gen int, color string) migrate.Contribution {
			return carryAt(e, "xt", gen, carryShape{color: color})
		}
		run := func(cs ...migrate.Contribution) migrate.Result {
			t.Helper()
			res, err := migrate.Auto(t.Context(), db, cfg, cs...)
			if err != nil {
				t.Fatalf("applied\n%s%s%v", res.Applied.Text(), planFindings(res), err)
			}
			settled(t, db, cfg, cs...)
			return res
		}
		run(core(1, "red"), tierExtension(e, "xt", 1, "free", "pro"))
		mustExec(t, db, "INSERT INTO xt_widgets (id, name, tier) VALUES (1, 'a', 'pro')")

		run(core(2, "blue"), tierExtension(e, "xt", 1, "free", "pro"))
		if accepts(e, db, "xt", "tier", "gold") || !accepts(e, db, "xt", "tier", "pro") {
			t.Error("the core's rebuild lost the plugin's check")
		}
		run(core(2, "blue"), tierExtension(e, "xt", 2, "free", "pro", "team"))
		if accepts(e, db, "xt", "tier", "gold") || !accepts(e, db, "xt", "tier", "team") {
			t.Error("the plugin's own change did not replace its check")
		}
		run(core(3, "green"), tierExtension(e, "xt", 3, "free", "pro", "team", "gold"))
		if accepts(e, db, "xt", "tier", "none") || !accepts(e, db, "xt", "tier", "gold") {
			t.Error("both changing in one release lost a change")
		}

		if e.name == render.DialectMySQL {
			// MySQL refuses to rename a column a check names (3959).
			return
		}

		// The plugin's tier becomes plan, checked under the same name.
		renamed := tierExtension(e, "xt", 4, "free", "pro", "team", "gold")
		w := widgetsT("xt")
		plan := sqlb.Col[string](w, "plan")
		con := ddl.TableConstraint{Table: w, Name: "xt_widgets_tier_known"}
		spec := ddl.Column(plan).Default("free")
		check := migrate.ExtensionCheck(sqliteddl.ColumnOneOf(con, plan, "free", "pro", "team", "gold"))
		if e.name == render.DialectPostgres {
			check = pg.ColumnOneOf(con, plan, "free", "pro", "team", "gold")
		}
		renamed.Extend[0].Columns, renamed.Extend[0].Checks = []ddl.ColumnSpec{spec}, []migrate.ExtensionCheck{check}
		renamed.Renames = []migrate.Rename{migrate.RenameColumn(plan, "tier")}
		run(core(4, "black"), renamed)
		if accepts(e, db, "xt", "plan", "none") || !accepts(e, db, "xt", "plan", "team") {
			t.Error("the renamed column lost its check")
		}

		retired := migrate.Contribution{Owner: "acme/tiers", Generation: 5, Extend: []migrate.TableExtension{{Table: w}},
			Retired: []migrate.Retirement{migrate.RetireColumn(w, "plan")}}
		run(core(5, "white"), retired)
		if accepts(e, db, "xt", "plan", "none") || !accepts(e, db, "xt", "plan", "team") {
			t.Error("the retired column lost its check without AllowDrop")
		}
		var held string
		if err := db.QueryRow("SELECT " + e.d.QuoteIdent("plan") + " FROM xt_widgets WHERE id = 1").Scan(&held); err != nil || held != "team" {
			t.Errorf("the plugin's column holds %q, %v", held, err)
		}
		if e.name != render.DialectSQLite {
			return
		}
		cfg.AllowDrop = true
		if got := appliedOwners(run(core(5, "white"), retired)); !slices.Equal(got, []string{`acme/tiers drop column table "xt_widgets" column "plan"`}) {
			t.Errorf("with AllowDrop: applied %q", got)
		}
	})
}

// TestExtend_CheckNamingADroppedColumn is a plugin's check that names a
// column of the core's besides its own. The core retires that column, and
// dropping it would take the plugin's check with it, which the plugin still
// declares: the drop is refused naming the check, and the check still holds.
func TestExtend_CheckNamingADroppedColumn(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "xd")
	cfg := autoConfig(e, "xd")
	w := widgetsT("xd")
	tier := sqlb.Col[string](w, "tier")
	plugin := tierExtension(e, "xd", 1, "free")
	plugin.Extend[0].Checks = []migrate.ExtensionCheck{sqliteddl.ColumnCheck(ddl.TableConstraint{Table: w, Name: "xd_tier_size"}, tier, expr.Compare(tier, "<>", sqlb.Col[string](w, "size")))}
	if _, err := migrate.Auto(t.Context(), db, cfg, carryAt(e, "xd", 1, carryShape{color: "red", columns: []string{"size"}}), plugin); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO xd_widgets (id, name) VALUES (1, 'a')")
	cfg.AllowDrop = true
	res, err := migrate.Auto(t.Context(), db, cfg, carryAt(e, "xd", 2, carryShape{color: "red"}, migrate.RetireColumn(w, "size")), plugin)
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error()+planFindings(res), `check "xd_tier_size"`) {
		t.Errorf("applied\n%s%v", res.Applied.Text(), err)
	}
	if accepts(e, db, "xd", "tier", "a") {
		t.Error("the plugin's check no longer refuses")
	}
}

// TestVersioned_RetiredThroughARebuild is the same releases written as
// files, which are planned from the files before them and never from a
// database: the second changes a default and retires a check and a column
// with a check on it, the third drops them. Both files apply, each passes
// CheckFiles, and between them the retired checks still refuse.
func TestVersioned_RetiredThroughARebuild(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "rv")
	w := widgetsT("rv")
	cfg := autoConfig(e, "rv")
	known := []string{"a", "b"}
	first := carryAt(e, "rv", 1, carryShape{"red", []string{"size"}, []carryCheck{{"rv_name_known", "name", known}, {"rv_size_known", "size", known}}})
	next := carryAt(e, "rv", 2, carryShape{color: "blue"},
		migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "rv_name_known"}), migrate.RetireColumn(w, "size"))
	dir := migrate.Directory{Engine: migrate.EngineSQLite}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for i, step := range []struct {
		c      migrate.Contribution
		allow  bool
		stored bool // whether a value the retired checks refuse is stored
	}{{first, false, false}, {next, false, false}, {next, true, true}} {
		cfg.AllowDrop = step.allow
		f, err := migrate.Diff(t.Context(), cfg, dir, migrate.DiffOptions{Name: "step", Now: at.Add(time.Duration(i) * time.Hour)}, step.c)
		if err != nil {
			t.Fatalf("step %d: %v", i+1, err)
		}
		dir.Files = append(dir.Files, f)
		if err := migrate.CheckFiles(t.Context(), cfg, dir, dir.Sum(), step.c); err != nil {
			t.Errorf("step %d: %v", i+1, err)
		}
		if _, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}); err != nil {
			t.Fatalf("step %d: %v", i+1, err)
		}
		if i == 0 {
			mustExec(t, db, "INSERT INTO rv_widgets (id, name) VALUES (1, 'a')")
		}
		if got := accepts(e, db, "rv", "name", "z"); got != step.stored {
			t.Errorf("step %d: a name outside the retired set stored: %v", i+1, got)
		}
		if accepts(e, db, "rv", "size", "z") {
			t.Errorf("step %d: a size outside the set stored", i+1)
		}
	}
	var name, color string
	if err := db.QueryRow("SELECT name, color FROM rv_widgets").Scan(&name, &color); err != nil || name != "z" || color != "red" {
		t.Errorf("the row is %q, %q, %v", name, color, err)
	}
}

// TestAuto_RetiredCheckOnARenamedColumn renames a column, keeps one check on
// it and retires another, and changes a default, in one release. The plan is
// made before the rename runs, so it reads both checks as the rename leaves
// them, and SQLite's rebuild carries the retired one under the column's new
// name: it still refuses without AllowDrop and is dropped with it. The check
// that stays is the same check, not a changed one.
func TestAuto_RetiredCheckOnARenamedColumn(t *testing.T) {
	eachAutoEngine(t, "rn", func(t *testing.T, e autoEngine, db *sql.DB) {
		if e.name == render.DialectMySQL {
			t.Skip("MySQL refuses to rename a column a check names (3959)")
		}
		w := widgetsT("rn")
		cfg := autoConfig(e, "rn")
		wide, tight := []string{"a", "b", "c"}, []string{"a", "b"}
		first := carryAt(e, "rn", 1, carryShape{"red", []string{"size"}, []carryCheck{{"rn_wide", "size", wide}, {"rn_tight", "size", tight}}})
		if _, err := migrate.Auto(t.Context(), db, cfg, first); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO rn_widgets (id, name, size) VALUES (1, 'x', 'b')")
		next := carryAt(e, "rn", 2, carryShape{"blue", []string{"width"}, []carryCheck{{"rn_wide", "width", wide}}},
			migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "rn_tight"}))
		next.Renames = []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](w, "width"), "size")}
		if text := planText(t, db, cfg, next); e.name == render.DialectSQLite && strings.Contains(text, "replace check") {
			t.Errorf("the plan replaces a check that only follows its column:\n%s", text)
		}
		if res, err := migrate.Auto(t.Context(), db, cfg, next); err != nil || slices.ContainsFunc(res.Applied, func(c migrate.Change) bool { return c.Kind == migrate.ChangeReplaceCheck }) {
			t.Fatalf("applied\n%s%s%v", res.Applied.Text(), planFindings(res), err)
		}
		if accepts(e, db, "rn", "width", "c") || !accepts(e, db, "rn", "width", "a") {
			t.Error("without AllowDrop the retired check does not refuse what it refused")
		}
		settled(t, db, cfg, next)
		cfg.AllowDrop = true
		if res, err := migrate.Auto(t.Context(), db, cfg, next); err != nil || !slices.Equal(appliedOwners(res), []string{`acme/widgets drop constraint table "rn_widgets" constraint "rn_tight"`}) {
			t.Fatalf("with AllowDrop: applied\n%s%v", res.Applied.Text(), err)
		}
		if !accepts(e, db, "rn", "width", "c") || accepts(e, db, "rn", "width", "z") {
			t.Error("the drop took the wrong check")
		}
		settled(t, db, cfg, next)
	})
}
