package enginetest

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// legacyWidgets is prefix_widgets on SQLite with a NOT NULL legacy column
// and a check of its length, rc_widgets_legacy_length, plus the extra
// constraints a later generation declares.
func legacyWidgets(prefix string, legacy bool, extra ...ddl.Constraint) migrate.Table {
	w := widgetsT(prefix)
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	ct := sqliteddl.CreateTable(w).Column(ddl.Column(id), ddl.Column(name)).Clause(sqliteddl.PrimaryKey(id)).
		Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: prefix + "_widgets_by_name"}, w).OnColumns(name))
	if legacy {
		col := sqlb.Col[string](w, "legacy")
		ct = ct.Column(ddl.Column(col)).Constraint(ddl.Check(legacyLength(prefix), sqlb.LessEq(sqliteddl.Length(col), int32(10))))
	}
	return ct.Constraint(extra...)
}

// legacyLength is the check on legacy's length.
func legacyLength(prefix string) ddl.TableConstraint {
	return ddl.TableConstraint{Table: widgetsT(prefix), Name: prefix + "_widgets_legacy_length"}
}

// checkNames is the names of the checks SQLite holds for table, from its
// CREATE TABLE text, sorted.
func checkNames(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var text string
	if err := db.QueryRow("SELECT sql FROM sqlite_schema WHERE type = 'table' AND name = ?", table).Scan(&text); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, part := range strings.Split(text, "CONSTRAINT ")[1:] {
		out = append(out, strings.Trim(strings.Fields(part)[0], `"`))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// TestRetiredColumn_SQLiteRebuildCarriesItsCheck retires a NOT NULL column
// that a check constrains, on a SQLite table holding rows. A rebuild of the
// table writes it from its declaration, which no longer holds the column or
// its check. Before the change the rebuild carried the column (so an insert
// that leaves it out succeeds) and refused to drop the check, so the split
// of a field with a length rule was refused with and without AllowDrop. The
// rebuild now carries the check with the column: without AllowDrop both
// stay and the check still refuses a long value; with AllowDrop and another
// difference that rebuilds the table, the column and its check are carried
// through that rebuild and dropped together at the end of the run. When the
// check is retired too, it is dropped first, by a rebuild that carries the
// column: that rebuild was refused for dropping the column early.
func TestRetiredColumn_SQLiteRebuildCarriesItsCheck(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	ctx := t.Context()

	t.Run("kept", func(t *testing.T) {
		db := freshAutoDB(t, e, "rc")
		cfg := autoConfig(e, "rc")
		gen1 := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{legacyWidgets("rc", true)}}
		if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO rc_widgets (id, name, legacy) VALUES (1, 'bolt', 'old-1')")
		gen2 := retire(migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{legacyWidgets("rc", false)}},
			migrate.RetireColumn(widgetsT("rc"), "legacy"))
		res, err := migrate.Auto(ctx, db, cfg, gen2)
		if err != nil {
			t.Fatal(err)
		}
		if got := appliedKinds(res); !slices.Equal(got, []string{`drop not null table "rc_widgets" column "legacy"`}) {
			t.Fatalf("applied %v", got)
		}
		if got := checkNames(t, db, "rc_widgets"); got != "rc_widgets_legacy_length" {
			t.Errorf("the checks are %q", got)
		}
		mustExec(t, db, "INSERT INTO rc_widgets (id, name) VALUES (2, 'nut')")
		if _, err := db.Exec("INSERT INTO rc_widgets (id, name, legacy) VALUES (3, 'gear', 'far-too-long')"); err == nil {
			t.Error("the carried check let a long legacy value in")
		}
		emptyPlan(t, db, cfg, gen2)

		// Versioned: the same rebuild, written once.
		vdb := freshAutoDB(t, e, "rc")
		var dir migrate.Directory
		at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		for i, c := range []migrate.Contribution{gen1, gen2, gen2} {
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "gen" + string(rune('1'+i)), Now: at.Add(time.Duration(i) * time.Hour)}, c)
			if err != nil {
				t.Fatalf("Diff %d: %v", i+1, err)
			}
			if i == 2 {
				if len(f.Ops) != 0 {
					t.Fatalf("a Diff on files that carried the check wrote %d operations again: %+v", len(f.Ops), f.Ops)
				}
				break
			}
			dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
			if _, err := migrate.Up(ctx, vdb, cfg, dir, migrate.UpOptions{}, c); err != nil {
				t.Fatalf("Up %d: %v", i+1, err)
			}
			if i == 0 {
				mustExec(t, vdb, "INSERT INTO rc_widgets (id, name, legacy) VALUES (1, 'bolt', 'old-1')")
			}
		}
		if got := checkNames(t, vdb, "rc_widgets"); got != "rc_widgets_legacy_length" {
			t.Errorf("versioned: the checks are %q", got)
		}
		if err := migrate.Check(ctx, vdb, cfg, gen2); err != nil {
			t.Fatalf("versioned: Auto would still change the database: %v", err)
		}
	})

	t.Run("dropped", func(t *testing.T) {
		db := freshAutoDB(t, e, "rd")
		cfg := allowDrop(autoConfig(e, "rd"))
		gen1 := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{legacyWidgets("rd", true)}}
		if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO rd_widgets (id, name, legacy) VALUES (1, 'bolt', 'old-1')")
		w := widgetsT("rd")
		named := ddl.Check(ddl.TableConstraint{Table: w, Name: "rd_widgets_name_set"}, sqlb.NotEq(sqlb.Col[string](w, "name"), ""))
		gen2 := retire(migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{legacyWidgets("rd", false, named)}},
			migrate.RetireColumn(w, "legacy"))
		res, err := migrate.Auto(ctx, db, cfg, gen2)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := db.QueryRow("SELECT group_concat(name, ' ') FROM pragma_table_info('rd_widgets')").Scan(&got); err != nil || got != "id name" {
			t.Errorf("the columns are %q, %v (applied %v)", got, err, appliedKinds(res))
		}
		if got := checkNames(t, db, "rd_widgets"); got != "rd_widgets_name_set" {
			t.Errorf("the checks are %q", got)
		}
		emptyPlan(t, db, cfg, gen2)
	})

	t.Run("both retired", func(t *testing.T) {
		db := freshAutoDB(t, e, "rb")
		cfg := allowDrop(autoConfig(e, "rb"))
		gen1 := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{legacyWidgets("rb", true)}}
		if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO rb_widgets (id, name, legacy) VALUES (1, 'bolt', 'old-1')")
		gen2 := retire(migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{legacyWidgets("rb", false)}},
			migrate.RetireColumn(widgetsT("rb"), "legacy"), migrate.RetireConstraint(legacyLength("rb")))
		res, err := migrate.Auto(ctx, db, cfg, gen2)
		if err != nil {
			t.Fatal(err)
		}
		if got := appliedKinds(res); !slices.Equal(got, []string{`drop constraint table "rb_widgets" constraint "rb_widgets_legacy_length"`, `drop column table "rb_widgets" column "legacy"`}) {
			t.Errorf("applied %v", got)
		}
		if got := checkNames(t, db, "rb_widgets"); got != "" {
			t.Errorf("the checks are %q", got)
		}
		emptyPlan(t, db, cfg, gen2)
	})
}

// TestRetiredColumn_KeptBesideAnotherOwnersRebuild is a table two owners
// share, whose core retires a required column in the release where the
// plugin's change rebuilds the table on SQLite: whichever rebuild runs, the
// column is kept with its values and is nullable at the end, so the release's
// insert goes in, the plugin's check has its new words, and nothing is left
// to do, in auto mode and from files, where a second Diff writes nothing.
func TestRetiredColumn_KeptBesideAnotherOwnersRebuild(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	ctx := t.Context()
	cfg := autoConfig(e, "rs")
	first := []migrate.Contribution{
		{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{legacyWidgets("rs", true)}},
		tierExtension(e, "rs", 1, "free", "pro")}
	next := []migrate.Contribution{
		retire(migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{legacyWidgets("rs", false)}},
			migrate.RetireColumn(widgetsT("rs"), "legacy")),
		tierExtension(e, "rs", 2, "free", "pro", "team")}
	fill := func(db *sql.DB) {
		t.Helper()
		mustExec(t, db, "INSERT INTO rs_widgets (id, name, legacy) VALUES (1, 'bolt', 'old-1')")
	}
	upgraded := func(db *sql.DB) {
		t.Helper()
		if err := insertWithoutLegacy(t, e, db, "rs", 2); err != nil {
			t.Errorf("the retiring release's insert: %v", err)
		}
		if got := legacyValues(t, e, db, "rs"); got != "old-1 -" {
			t.Errorf("legacy is %q", got)
		}
		if !accepts(e, db, "rs", "tier", "team") || accepts(e, db, "rs", "tier", "none") {
			t.Error("the plugin's check does not hold its new words")
		}
		if accepts(e, db, "rs", "legacy", "far-too-long") {
			t.Error("the kept column lost its check")
		}
		if err := migrate.Check(ctx, db, cfg, next...); err != nil {
			t.Errorf("Auto would still change the database: %v", err)
		}
	}

	db := freshAutoDB(t, e, "rs")
	if _, err := migrate.Auto(ctx, db, cfg, first...); err != nil {
		t.Fatal(err)
	}
	fill(db)
	if res, err := migrate.Auto(ctx, db, cfg, next...); err != nil {
		t.Fatalf("applied\n%s%s%v", res.Applied.Text(), planFindings(res), err)
	}
	upgraded(db)

	vdb := freshAutoDB(t, e, "rs")
	dir := migrate.Directory{Engine: migrate.EngineSQLite}
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	for i, cs := range [][]migrate.Contribution{first, next, next} {
		f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "step", Now: at.Add(time.Duration(i) * time.Hour)}, cs...)
		if err != nil {
			t.Fatalf("Diff %d: %v", i+1, err)
		}
		if i == 2 {
			if len(f.Ops) != 0 {
				t.Errorf("a Diff with nothing changed wrote %+v", f.Ops)
			}
			break
		}
		dir.Files = append(dir.Files, f)
		if _, err := migrate.Up(ctx, vdb, cfg, dir, migrate.UpOptions{}, cs...); err != nil {
			t.Fatalf("Up %d: %v", i+1, err)
		}
		if i == 0 {
			fill(vdb)
		}
	}
	upgraded(vdb)
}
