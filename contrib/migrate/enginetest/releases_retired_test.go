package enginetest

import (
	"database/sql"
	"errors"
	"fmt"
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

// Several things retired on one table, and one retired beside a change of the
// table. On SQLite each is a rebuild from the declaration, which carries what
// is retired and cannot restate a foreign key: one it leaves is a rule lost,
// so what a rebuild may leave out, and when, is what these tests hold.

// releaseRef is a foreign key a release declares, from a nullable column of
// prefix_widgets to prefix_notes.
type releaseRef struct{ name, col string }

// refCol is the column of a releaseRef.
func refCol(prefix, name string) ddl.ColumnSpec {
	return ddl.Column(sqlb.Col[*int64](widgetsT(prefix), name))
}

// refsAt is the widgets owner at gen declaring spec, and prefix_notes, which
// refs references.
func refsAt(e autoEngine, prefix string, gen int, spec releaseSpec, refs ...releaseRef) migrate.Contribution {
	n := sqlb.Table{Name: prefix + "_notes"}
	id := sqlb.Col[int64](n, "id")
	c := gearAt(e, prefix, gen, spec)
	w := widgetsT(prefix)
	switch ct := c.Tables[0].(type) {
	case *ddl.CreateTableReady[pg.Dialect]:
		for _, r := range refs {
			ct = ct.Clause(pg.ForeignKey(ddl.TableConstraint{Table: w, Name: r.name}, pg.RefPair(sqlb.Col[int64](w, r.col), id)))
		}
		c.Tables = []migrate.Table{pg.CreateTable(n).Column(ddl.Column(id)).Clause(pg.PrimaryKey(id)), ct}
	case *ddl.CreateTableReady[sqliteddl.Dialect]:
		for _, r := range refs {
			ct = ct.Clause(sqliteddl.ForeignKey(ddl.TableConstraint{Table: w, Name: r.name}, sqliteddl.RefPair(sqlb.Col[int64](w, r.col), id)))
		}
		c.Tables = []migrate.Table{sqliteddl.CreateTable(n).Column(ddl.Column(id)).Clause(sqliteddl.PrimaryKey(id)), ct}
	case *ddl.CreateTableReady[mysql.Dialect]:
		for _, r := range refs {
			ct = ct.Clause(mysql.ForeignKey(ddl.TableConstraint{Table: w, Name: r.name}, mysql.RefPair(sqlb.Col[int64](w, r.col), id)))
		}
		c.Tables = []migrate.Table{mysql.CreateTable(n).Column(ddl.Column(id)).Clause(mysql.PrimaryKey(id)), ct}
	}
	return c
}

// constraintOf is the constraint of prefix_widgets named name.
func constraintOf(prefix, name string) ddl.TableConstraint {
	return ddl.TableConstraint{Table: widgetsT(prefix), Name: name}
}

// leavesAnIndex reports whether e's files end at another table than Auto when
// a foreign key is dropped: MySQL makes an index for one, which Auto sees and
// drops with it, and files, written without the database, leave.
func leavesAnIndex(e autoEngine) bool { return e.name == render.DialectMySQL }

// retireRefs retires each of refs by name.
func retireRefs(prefix string, refs ...releaseRef) []migrate.Retirement {
	out := make([]migrate.Retirement, len(refs))
	for i, r := range refs {
		out[i] = migrate.RetireConstraint(constraintOf(prefix, r.name))
	}
	return out
}

// foreignKeysOf is how many foreign keys SQLite has on prefix_widgets.
func foreignKeysOf(t *testing.T, db *sql.DB, prefix string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(DISTINCT id) FROM pragma_foreign_key_list('" + prefix + "_widgets')").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// uniqueKey is a UNIQUE constraint on name.
func uniqueKey(name string) []releaseKey {
	return []releaseKey{{name: name, kind: uniqueConstraint, cols: []string{"name"}}}
}

// TestRetired_ForeignKeysTogether retires two foreign keys of one table, by
// name and with their columns. On SQLite the first one's drop called the other
// what no definition declares, and every start was refused.
func TestRetired_ForeignKeysTogether(t *testing.T) {
	eachAutoEngine(t, "rta", func(t *testing.T, e autoEngine, _ *sql.DB) {
		refs := []releaseRef{{"rta_boss", "boss_id"}, {"rta_buddy", "buddy_id"}}
		both := releaseSpec{cols: []ddl.ColumnSpec{refCol("rta", "boss_id"), refCol("rta", "buddy_id")}}
		first := []migrate.Contribution{refsAt(e, "rta", 1, both, refs...)}
		fill := "INSERT INTO rta_widgets (id, name) VALUES (1, 'bolt')"
		t.Run("by name", func(t *testing.T) {
			second := []migrate.Contribution{retire(refsAt(e, "rta", 2, both), retireRefs("rta", refs...)...)}
			db := takeReleases(t, e, "rta", releasesConfig{autoOnly: leavesAnIndex(e), fill: fill}, first, second)
			if e.name == render.DialectSQLite {
				cfg := allowDrop(autoConfig(e, "rta"))
				dir := migrate.Directory{Engine: migrate.EngineSQLite}
				dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, first)}
				if f := diffRelease(t, cfg, dir, 1, second); strings.Count(opsText(f), "drop constraint") != 1 {
					t.Errorf("the file drops the two in more than one rebuild:%s", opsText(f))
				}
			}
			mustExec(t, db, "UPDATE rta_widgets SET boss_id = 77, buddy_id = 78")
			db = takeReleases(t, e, "rta", releasesConfig{autoOnly: leavesAnIndex(e), fill: fill, keep: true}, first, second)
			if _, err := db.Exec("UPDATE rta_widgets SET boss_id = 77"); e.name != render.DialectSQLite && err == nil {
				t.Error("a run that drops nothing dropped the foreign keys")
			}
			if e.name == render.DialectSQLite && foreignKeysOf(t, db, "rta") != 2 {
				t.Error("a run that drops nothing dropped a foreign key")
			}
		})
		t.Run("with their columns", func(t *testing.T) {
			rs := []migrate.Retirement{migrate.RetireColumn(widgetsT("rta"), "boss_id"), migrate.RetireColumn(widgetsT("rta"), "buddy_id")}
			if e.name != render.DialectSQLite {
				// A drop never cascades there.
				rs = append(rs, retireRefs("rta", refs...)...)
			}
			takeReleases(t, e, "rta", releasesConfig{autoOnly: leavesAnIndex(e), fill: fill}, first, []migrate.Contribution{retire(refsAt(e, "rta", 2, releaseSpec{}), rs...)})
		})
	})
}

// TestRetired_ForeignKeyAndARename retires a foreign key in a release that
// renames a key of its table. SQLite renames a constraint only by the table's
// rebuild, which cannot carry the foreign key: with AllowDrop both are done,
// and without it the rename waits, and is said, until a run that may drop.
func TestRetired_ForeignKeyAndARename(t *testing.T) {
	eachAutoEngine(t, "rtb", func(t *testing.T, e autoEngine, db *sql.DB) {
		ref := releaseRef{"rtb_boss", "boss_id"}
		cols := []ddl.ColumnSpec{refCol("rtb", "boss_id")}
		first := []migrate.Contribution{refsAt(e, "rtb", 1, releaseSpec{cols: cols, keys: uniqueKey("rtb_old")}, ref)}
		c := retire(refsAt(e, "rtb", 2, releaseSpec{cols: cols, keys: uniqueKey("rtb_new")}), retireRefs("rtb", ref)...)
		c.Renames = []migrate.Rename{migrate.RenameConstraint(constraintOf("rtb", "rtb_new"), "rtb_old")}
		if e.name == render.DialectMySQL {
			c.Renames = []migrate.Rename{migrate.RenameIndex(mysql.Unique(constraintOf("rtb", "rtb_new"), sqlb.Col[string](widgetsT("rtb"), "name")), "rtb_old")}
		}
		second := []migrate.Contribution{c}
		fill := "INSERT INTO rtb_widgets (id, name) VALUES (1, 'bolt')"
		takeReleases(t, e, "rtb", releasesConfig{autoOnly: leavesAnIndex(e), fill: fill}, first, second)
		if e.name != render.DialectSQLite {
			takeReleases(t, e, "rtb", releasesConfig{autoOnly: leavesAnIndex(e), fill: fill, keep: true}, first, second)
			return
		}
		cfg := autoConfig(e, "rtb")
		db = freshAutoDB(t, e, "rtb")
		if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, fill)
		waits(t, db, cfg, "rtb", "rtb_new", "Config.AllowDrop", second...)
		if _, err := migrate.Auto(t.Context(), db, allowDrop(cfg), second...); err != nil {
			t.Fatal(err)
		}
		if got := tableText(t, e, db, "rtb_widgets"); strings.Contains(got, "rtb_old") || !strings.Contains(got, "rtb_new") || strings.Contains(got, "rtb_boss") {
			t.Errorf("with AllowDrop the table is\n%s", got)
		}
		emptyPlan(t, db, allowDrop(cfg), second...)

		// What the release changes without a rebuild does not wait with it.
		db = freshAutoDB(t, e, "rtb")
		if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
			t.Fatal(err)
		}
		more := retire(refsAt(e, "rtb", 2, releaseSpec{cols: append(slices.Clone(cols), refCol("rtb", "more_id")), keys: uniqueKey("rtb_new")}), retireRefs("rtb", ref)...)
		more.Renames = c.Renames
		if res, err := migrate.Auto(t.Context(), db, cfg, more); err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeAddColumn {
			t.Errorf("a column added beside the rename: applied\n%s%v", res.Applied.Text(), err)
		}
		waits(t, db, cfg, "rtb", "rtb_new", "Config.AllowDrop", more)

		// By files: the file written without AllowDrop leaves the table, the
		// next one, with it, makes both.
		db = freshAutoDB(t, e, "rtb")
		dir := migrate.Directory{Engine: migrate.EngineSQLite}
		for i, step := range []struct {
			cs  []migrate.Contribution
			cfg migrate.Config
			key string
		}{{first, cfg, "rtb_old"}, {second, cfg, "rtb_old"}, {second, allowDrop(cfg), "rtb_new"}} {
			if f := diffRelease(t, step.cfg, dir, i, step.cs); len(f.Ops) > 0 {
				dir.Files = append(slices.Clone(dir.Files), f)
			}
			if _, err := migrate.Up(t.Context(), db, step.cfg, dir, migrate.UpOptions{}, step.cs...); err != nil {
				t.Fatalf("Up, file %d: %v", i+1, err)
			}
			if got := tableText(t, e, db, "rtb_widgets"); !strings.Contains(got, step.key) || strings.Contains(got, "rtb_boss") != (step.key == "rtb_old") {
				t.Errorf("after file %d the table is\n%s", i+1, got)
			}
		}
	})
}

// TestRetired_ForeignKeyAndACheckRenamed renames a check beside a retired
// foreign key. A name alone waits, as a key's does. A check that also says
// something new is a rule the release counts on, so it is refused instead.
func TestRetired_ForeignKeyAndACheckRenamed(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	ref := releaseRef{"rtg_boss", "boss_id"}
	at := func(gen int, check, not string, refs ...releaseRef) migrate.Contribution {
		return refsAt(e, "rtg", gen, releaseSpec{cols: []ddl.ColumnSpec{refCol("rtg", "boss_id")}, checks: []releaseCheck{{check, sqlb.NotEq(nameCol("rtg"), not)}}}, refs...)
	}
	first := []migrate.Contribution{at(1, "rtg_old", "", ref)}
	second := func(not string) []migrate.Contribution {
		c := retire(at(2, "rtg_new", not), retireRefs("rtg", ref)...)
		c.Renames = []migrate.Rename{migrate.RenameConstraint(constraintOf("rtg", "rtg_new"), "rtg_old")}
		return []migrate.Contribution{c}
	}
	db := freshAutoDB(t, e, "rtg")
	cfg := autoConfig(e, "rtg")
	if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
		t.Fatal(err)
	}
	waits(t, db, cfg, "rtg", "rtg_new", "Config.AllowDrop", second("")...)
	if _, err := migrate.Auto(t.Context(), db, cfg, second("nut")...); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "AllowDrop") {
		t.Errorf("a check that changed with its name: %v, want ErrRefused", err)
	}
	for _, not := range []string{"", "nut"} {
		takeReleases(t, e, "rtg", releasesConfig{}, first, second(not))
	}
}

// TestRetired_AForeignKeyOfAnotherOwner changes a plugin's column while the
// table's owner has retired a foreign key: the plugin's rebuild does not drop
// what is not its own to drop, and nothing is changed.
func TestRetired_AForeignKeyOfAnotherOwner(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	ref := releaseRef{"rth_boss", "boss_id"}
	spec := releaseSpec{cols: []ddl.ColumnSpec{refCol("rth", "boss_id")}}
	grade := func(def string) []ddl.ColumnSpec { return []ddl.ColumnSpec{textCol(e, "rth", "grade", def)} }
	first := []migrate.Contribution{refsAt(e, "rth", 1, spec, ref), gradesAt(e, "rth", 1, grade("a"))}
	retired := retire(refsAt(e, "rth", 2, spec), retireRefs("rth", ref)...)
	refuseRelease(t, e, "rth", releasesConfig{}, first, []migrate.Contribution{retired, gradesAt(e, "rth", 2, grade("b"))}, "boss_id")
	// One release after the other ends.
	takeReleases(t, e, "rth", releasesConfig{}, first, []migrate.Contribution{retired, gradesAt(e, "rth", 1, grade("a"))}, []migrate.Contribution{retired, gradesAt(e, "rth", 2, grade("b"))})
}

// waits requires a run of cs, twice, to end well with nothing done to
// prefix_widgets and to say that object waits, and says, what for.
func waits(t *testing.T, db *sql.DB, cfg migrate.Config, prefix, object, says string, cs ...migrate.Contribution) {
	t.Helper()
	before := sqliteText(t, db, prefix+"_widgets")
	for range 2 {
		res, err := migrate.Auto(t.Context(), db, cfg, cs...)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(res.Findings, func(f migrate.Finding) bool {
			return !f.Refused && strings.Contains(f.Object, object) && strings.Contains(f.Message, "waits") && strings.Contains(f.Message, says)
		}) {
			t.Errorf("nothing says %s waits for %s: %+v", object, says, res.Findings)
		}
		if after := sqliteText(t, db, prefix+"_widgets"); after != before {
			t.Errorf("the run changed\n%s\nto\n%s", before, after)
		}
	}
}

// olderSQLite is a database the library before 0.1.41 took to c: the ledger
// says c, and prefix_widgets still has its key under the name old and the
// foreign keys c retires, which that library neither renamed nor dropped.
func olderSQLite(t *testing.T, e autoEngine, prefix, old string, c migrate.Contribution, foreignKeys string) *sql.DB {
	t.Helper()
	db := freshAutoDB(t, e, prefix)
	if _, err := migrate.Auto(t.Context(), db, autoConfig(e, prefix), c); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "DROP TABLE "+prefix+"_widgets")
	mustExec(t, db, fmt.Sprintf(`CREATE TABLE "%[1]s_widgets" ("id" INTEGER NOT NULL, "name" TEXT NOT NULL, "boss_id" INTEGER, "buddy_id" INTEGER, PRIMARY KEY ("id"), CONSTRAINT "%[2]s" UNIQUE ("name")%[3]s)`, prefix, old, foreignKeys))
	mustExec(t, db, "INSERT INTO "+prefix+"_notes (id) VALUES (1)")
	mustExec(t, db, "INSERT INTO "+prefix+"_widgets (id, name, boss_id) VALUES (1, 'bolt', 1)")
	return db
}

// TestRetired_TheLibraryAloneIsNewer starts the release a database has, on a
// database the library before 0.1.41 left with a renamed key under its old
// name and a retired foreign key: nothing but the library changed, and the
// start has to be as good as before. It was refused.
func TestRetired_TheLibraryAloneIsNewer(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	const boss = `, CONSTRAINT "rtc_boss" FOREIGN KEY ("boss_id") REFERENCES "rtc_notes" ("id")`
	const buddy = `, CONSTRAINT "rtc_buddy" FOREIGN KEY ("buddy_id") REFERENCES "rtc_notes" ("id")`
	spec := releaseSpec{cols: []ddl.ColumnSpec{refCol("rtc", "boss_id"), refCol("rtc", "buddy_id")}, keys: uniqueKey("rtc_new")}
	c := retire(refsAt(e, "rtc", 2, spec), retireRefs("rtc", releaseRef{name: "rtc_boss"}, releaseRef{name: "rtc_buddy"})...)
	c.Renames = []migrate.Rename{migrate.RenameConstraint(constraintOf("rtc", "rtc_new"), "rtc_old")}
	cfg := autoConfig(e, "rtc")
	for _, fks := range []string{boss, boss + buddy} {
		t.Run(fmt.Sprintf("%d foreign keys", strings.Count(fks, "FOREIGN")), func(t *testing.T) {
			db := olderSQLite(t, e, "rtc", "rtc_old", c, fks)
			waits(t, db, cfg, "rtc", "rtc_new", "Config.AllowDrop", c)
			if _, err := db.Exec("INSERT INTO rtc_widgets (id, name) VALUES (2, 'bolt')"); err == nil {
				t.Error("the key is gone")
			}
			if res, err := migrate.Auto(t.Context(), db, allowDrop(cfg), c); err != nil || len(res.Applied) != 1 {
				t.Fatalf("applied, want one rebuild\n%s%v", res.Applied.Text(), err)
			}
			if got := tableText(t, e, db, "rtc_widgets"); strings.Contains(got, "rtc_old") || !strings.Contains(got, "rtc_new") || strings.Contains(got, "rtc_b") {
				t.Errorf("with AllowDrop the table is\n%s", got)
			}
			var n int
			if err := db.QueryRow("SELECT count(*) FROM rtc_widgets WHERE name = 'bolt' AND boss_id = 1").Scan(&n); err != nil || n != 1 {
				t.Errorf("%d rows are left, %v", n, err)
			}
			emptyPlan(t, db, allowDrop(cfg), c)
		})
	}
}

// TestRetired_AnUndeclaredForeignKeyRefuses holds what the refusal is for: a
// foreign key made by hand, which nobody declares or retires, is a rule of
// somebody's, and no rebuild leaves it out, that of a change beside a new name
// or of the drop of a retired column, with AllowDrop or without it.
func TestRetired_AnUndeclaredForeignKeyRefuses(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	const boss = `, CONSTRAINT "rtd_boss" FOREIGN KEY ("boss_id") REFERENCES "rtd_notes" ("id")`
	const byHand = `, CONSTRAINT "by_hand" FOREIGN KEY ("buddy_id") REFERENCES "rtd_notes" ("id")`
	const unnamed = `, FOREIGN KEY ("buddy_id") REFERENCES "rtd_notes" ("id")`
	at := func(gen int, key, check string) migrate.Contribution {
		spec := releaseSpec{cols: []ddl.ColumnSpec{refCol("rtd", "boss_id"), refCol("rtd", "buddy_id")}, keys: uniqueKey(key)}
		if check != "" {
			spec.checks = []releaseCheck{{check, sqlb.NotEq(nameCol("rtd"), "")}}
		}
		c := retire(refsAt(e, "rtd", gen, spec), retireRefs("rtd", releaseRef{name: "rtd_boss"})...)
		if key != "rtd_old" {
			c.Renames = []migrate.Rename{migrate.RenameConstraint(constraintOf("rtd", key), "rtd_old")}
		}
		return c
	}
	column := refsAt(e, "rtd", 3, releaseSpec{cols: []ddl.ColumnSpec{refCol("rtd", "buddy_id")}, keys: uniqueKey("rtd_old")})
	column = retire(column, migrate.RetireColumn(widgetsT("rtd"), "boss_id"))
	for _, hand := range []string{byHand, unnamed} {
		for _, c := range []struct {
			name string
			c    migrate.Contribution
			fks  string
			drop bool
		}{
			{"a new check beside a rename", at(3, "rtd_new", "rtd_ok"), hand, false},
			{"a new check beside a rename, AllowDrop", at(3, "rtd_new", "rtd_ok"), hand, true},
			{"a new check beside a rename and a retired one, AllowDrop", at(3, "rtd_new", "rtd_ok"), boss + hand, true},
			{"the drop of a retired column", column, boss + hand, true},
		} {
			t.Run(c.name, func(t *testing.T) {
				db := olderSQLite(t, e, "rtd", "rtd_old", at(2, "rtd_new", ""), c.fks)
				before := tableText(t, e, db, "rtd_widgets")
				cfg := autoConfig(e, "rtd")
				cfg.AllowDrop = c.drop
				_, err := migrate.Auto(t.Context(), db, cfg, c.c)
				if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "what no definition declares") || !strings.Contains(err.Error(), "buddy_id") {
					t.Errorf("Auto: %v, want a refusal that names the foreign key", err)
				}
				if after := tableText(t, e, db, "rtd_widgets"); after != before {
					t.Errorf("a refused run changed\n%s\nto\n%s", before, after)
				}
			})
		}
	}
}

// byHand is every kind of thing a person can add to prefix_widgets on SQLite
// that no definition declares: sql goes in the place of the last at of its
// CREATE TABLE, and says is how a message names it.
func byHand(prefix string) []struct{ name, at, sql, says string } {
	return []struct{ name, at, sql, says string }{
		{"a foreign key", `)`, `, CONSTRAINT "by_hand" FOREIGN KEY ("id") REFERENCES "` + prefix + `_notes" ("id"))`, "a foreign key (id)"},
		{"a foreign key without a name", `)`, `, FOREIGN KEY ("id") REFERENCES "` + prefix + `_notes" ("id"))`, "a foreign key (id)"},
		{"a check", `)`, `, CONSTRAINT "by_hand" CHECK ("name" <> ''))`, `check "by_hand"`},
		{"a check without a name", `)`, `, CHECK ("name" <> ''))`, "an unnamed check"},
		{"a UNIQUE constraint", `)`, `, CONSTRAINT "by_hand" UNIQUE ("id", "boss_id"))`, "a UNIQUE constraint on (id, boss_id)"},
		{"a column", `"buddy_id" INTEGER`, `"buddy_id" INTEGER, "extra" TEXT`, `column "extra"`},
		{"a collation", `"name" TEXT NOT NULL`, `"name" TEXT COLLATE NOCASE NOT NULL`, `the collation NOCASE of column "name"`},
	}
}

// TestRetired_WaitsForTheUndeclared starts the release a database has, on a
// database the library before 0.1.41 left with a renamed key under its old
// name, or with a retired foreign key or UNIQUE constraint, where somebody
// added a thing by hand no definition declares. The rebuild would drop that,
// so the name, or the drop, waits and is reported, and the start is as good as
// before; once the thing is gone, the next run makes it. It was refused.
func TestRetired_WaitsForTheUndeclared(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	at := func(gen int, keys []releaseKey) migrate.Contribution {
		return refsAt(e, "rti", gen, releaseSpec{cols: []ddl.ColumnSpec{refCol("rti", "boss_id"), refCol("rti", "buddy_id")}, keys: keys})
	}
	renamed := at(2, uniqueKey("rti_new"))
	renamed.Renames = []migrate.Rename{migrate.RenameConstraint(constraintOf("rti", "rti_new"), "rti_old")}
	const boss = `, CONSTRAINT "rti_boss" FOREIGN KEY ("boss_id") REFERENCES "rti_notes" ("id")`
	plain := autoConfig(e, "rti")
	for _, w := range []struct {
		name string
		c    migrate.Contribution
		fks  string
		// waits is the object that waits, and cfgs the runs it waits in.
		waits string
		cfgs  []migrate.Config
		kind  migrate.ChangeKind
	}{
		{"a name", renamed, "", "rti_new", []migrate.Config{plain, allowDrop(plain)}, migrate.ChangeRenameConstraint},
		{"the drop of a foreign key", retire(at(2, uniqueKey("rti_old")), retireRefs("rti", releaseRef{name: "rti_boss"})...), boss, "rti_boss", []migrate.Config{allowDrop(plain)}, migrate.ChangeDropConstraint},
		{"the drop of a UNIQUE constraint retired as an index", retire(at(2, nil), migrate.RetireIndex(widgetsT("rti"), "rti_old")), "", "rti_old", []migrate.Config{allowDrop(plain)}, migrate.ChangeDropIndex},
		{"the drop of a UNIQUE constraint", retire(at(2, nil), migrate.RetireConstraint(constraintOf("rti", "rti_old"))), "", "rti_old", []migrate.Config{allowDrop(plain)}, migrate.ChangeDropConstraint},
	} {
		for _, u := range byHand("rti") {
			t.Run(w.name+", "+u.name, func(t *testing.T) {
				db := olderSQLite(t, e, "rti", "rti_old", w.c, w.fks)
				was := sqliteText(t, db, "rti_widgets")
				i := strings.LastIndex(was, u.at)
				if i < 0 {
					t.Fatalf("no %s in %s", u.at, was)
				}
				remadeSQLite(t, db, "rti_widgets", was[:i]+u.sql+was[i+len(u.at):])
				for _, cfg := range w.cfgs {
					waits(t, db, cfg, "rti", w.waits, "what no definition declares: "+u.says, w.c)
				}
				remadeSQLite(t, db, "rti_widgets", was)
				last := w.cfgs[len(w.cfgs)-1]
				if res, err := migrate.Auto(t.Context(), db, last, w.c); err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != w.kind {
					t.Fatalf("with it gone: applied\n%s%v", res.Applied.Text(), err)
				}
				if got := sqliteText(t, db, "rti_widgets"); strings.Contains(got, "rti_old") && w.waits != "rti_boss" || strings.Contains(got, "rti_boss") {
					t.Errorf("with it gone the table is\n%s", got)
				}
				emptyPlan(t, db, last, w.c)
			})
		}
	}
}

// TestRetired_AWaitingDropHoldsUpNoOther retires a foreign key and an index
// beside a foreign key made by hand: the first waits and is reported once, by
// a run and by its plan, and the index is dropped.
func TestRetired_AWaitingDropHoldsUpNoOther(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	at := func(gen int, keys ...releaseKey) migrate.Contribution {
		return refsAt(e, "rtj", gen, releaseSpec{cols: []ddl.ColumnSpec{refCol("rtj", "boss_id"), refCol("rtj", "buddy_id")}, keys: append(uniqueKey("rtj_key"), keys...)})
	}
	first := at(1)
	db := olderSQLite(t, e, "rtj", "rtj_key", first, `, CONSTRAINT "rtj_boss" FOREIGN KEY ("boss_id") REFERENCES "rtj_notes" ("id"), FOREIGN KEY ("buddy_id") REFERENCES "rtj_notes" ("id")`)
	mustExec(t, db, "CREATE INDEX rtj_ix ON rtj_widgets (name)")
	c := retire(at(2), append(retireRefs("rtj", releaseRef{name: "rtj_boss"}), migrate.RetireIndex(widgetsT("rtj"), "rtj_ix"))...)
	cfg := allowDrop(autoConfig(e, "rtj"))
	said := func(by string, fs []migrate.Finding) {
		t.Helper()
		n := 0
		for _, f := range fs {
			if strings.Contains(f.Object, "rtj_boss") && strings.Contains(f.Message, "waits") && !f.Refused {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s says the drop waits %d times: %+v", by, n, fs)
		}
	}
	st, err := migrate.Inspect(t.Context(), db, cfg, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range st {
		said("Status", o.Findings)
		if o.Refusal != nil {
			t.Errorf("Status: refused: %v", o.Refusal)
		}
	}
	res, err := migrate.Auto(t.Context(), db, cfg, c)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeDropIndex {
		t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
	}
	said("Auto", res.Findings)
}

// sqliteText is the CREATE TABLE SQLite keeps of table.
func sqliteText(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var s string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE name = ?", table).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// remadeSQLite makes the widgets table anew from create, as a person would,
// with the rows it had.
func remadeSQLite(t *testing.T, db *sql.DB, table, create string) {
	t.Helper()
	for _, q := range []string{
		"CREATE TABLE was AS SELECT * FROM " + table, "DROP TABLE " + table, create,
		"INSERT INTO " + table + " (id, name, boss_id, buddy_id) SELECT id, name, boss_id, buddy_id FROM was", "DROP TABLE was",
	} {
		mustExec(t, db, q)
	}
}

// TestRetired_AnotherChangeIsNotPutOff retires a foreign key beside a change
// the release needs. Without AllowDrop the release is refused, since it would
// run on a table that is not what it declares, and is told what lets it.
func TestRetired_AnotherChangeIsNotPutOff(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	ref := releaseRef{"rte_boss", "boss_id"}
	cols := func(def string) []ddl.ColumnSpec {
		return []ddl.ColumnSpec{refCol("rte", "boss_id"), textCol(e, "rte", "color", def)}
	}
	keys := func(name string) []releaseKey { return uniqueKey(name) }
	first := []migrate.Contribution{refsAt(e, "rte", 1, releaseSpec{cols: cols("red"), keys: keys("rte_old")}, ref)}
	c := retire(refsAt(e, "rte", 2, releaseSpec{cols: cols("blue"), keys: keys("rte_new")}), retireRefs("rte", ref)...)
	c.Renames = []migrate.Rename{migrate.RenameConstraint(constraintOf("rte", "rte_new"), "rte_old")}
	refuseRelease(t, e, "rte", releasesConfig{keep: true}, first, []migrate.Contribution{c}, "boss_id", "AllowDrop")
	takeReleases(t, e, "rte", releasesConfig{}, first, []migrate.Contribution{c})
}

// retirable is one thing the table of pairs retires: what the first release
// declares of it, its words in p's names, and how it is retired. cascades is a
// retirement SQLite needs no other for, since the constraint goes with its
// column there.
type retirable struct {
	name     string
	spec     func(e autoEngine, p string) releaseSpec
	refs     func(p string) []releaseRef
	retire   func(p string) []migrate.Retirement
	cascades func(p string) []migrate.Retirement
	// skip is an engine without it.
	skip string
}

// retirables is everything a table can hold that an owner can retire. Each has
// names of its own, so any two stand on one table.
func retirables() []retirable {
	column := func(p, name string) migrate.Retirement { return migrate.RetireColumn(widgetsT(p), name) }
	constraint := func(p, name string) migrate.Retirement {
		return migrate.RetireConstraint(constraintOf(p, p+name))
	}
	one := func(e autoEngine, p, name string) []ddl.ColumnSpec {
		return []ddl.ColumnSpec{textCol(e, p, name, "a")}
	}
	not := func(p, name string) sqlb.Predicate { return sqlb.NotEq(sqlb.Col[string](widgetsT(p), name), "z") }
	key := func(name string, kind keyKind, cols ...string) func(autoEngine, string) releaseSpec {
		return func(_ autoEngine, p string) releaseSpec {
			return releaseSpec{keys: []releaseKey{{name: p + name, kind: kind, cols: cols}}}
		}
	}
	index := func(name string) func(p string) []migrate.Retirement {
		return func(p string) []migrate.Retirement {
			return []migrate.Retirement{migrate.RetireIndex(widgetsT(p), p+name)}
		}
	}
	return []retirable{
		{
			name:   "a foreign key",
			refs:   func(p string) []releaseRef { return []releaseRef{{p + "_fk", "stays_id"}} },
			retire: func(p string) []migrate.Retirement { return []migrate.Retirement{constraint(p, "_fk")} },
		},
		{
			name: "a column with a foreign key",
			spec: func(_ autoEngine, p string) releaseSpec {
				return releaseSpec{cols: []ddl.ColumnSpec{refCol(p, "boss_id")}}
			},
			refs:     func(p string) []releaseRef { return []releaseRef{{p + "_boss", "boss_id"}} },
			retire:   func(p string) []migrate.Retirement { return []migrate.Retirement{column(p, "boss_id")} },
			cascades: func(p string) []migrate.Retirement { return []migrate.Retirement{constraint(p, "_boss")} },
		},
		{
			name:   "a UNIQUE constraint",
			spec:   key("_place", uniqueConstraint, "name", "color"),
			retire: func(p string) []migrate.Retirement { return []migrate.Retirement{constraint(p, "_place")} },
		},
		{name: "a unique index", spec: key("_uix", uniqueIndex, "name", "size"), retire: index("_uix")},
		{name: "an index", spec: key("_ix", plainIndex, "color"), retire: index("_ix")},
		{name: "a partial index", spec: key("_pix", partialIndex, "size", "name"), retire: index("_pix"), skip: render.DialectMySQL},
		{name: "an index over an expression", spec: key("_low", lowerIndex, "name"), retire: index("_low")},
		{
			name: "a check",
			spec: func(_ autoEngine, p string) releaseSpec {
				return releaseSpec{checks: []releaseCheck{{p + "_ok", not(p, "name")}}}
			},
			retire: func(p string) []migrate.Retirement { return []migrate.Retirement{constraint(p, "_ok")} },
		},
		{
			name:   "a column",
			spec:   func(e autoEngine, p string) releaseSpec { return releaseSpec{cols: one(e, p, "note")} },
			retire: func(p string) []migrate.Retirement { return []migrate.Retirement{column(p, "note")} },
		},
		{
			name: "a column with a check",
			spec: func(e autoEngine, p string) releaseSpec {
				return releaseSpec{cols: one(e, p, "kind"), checks: []releaseCheck{{p + "_kind", not(p, "kind")}}}
			},
			retire:   func(p string) []migrate.Retirement { return []migrate.Retirement{column(p, "kind")} },
			cascades: func(p string) []migrate.Retirement { return []migrate.Retirement{constraint(p, "_kind")} },
		},
		{
			name: "a column in a key",
			spec: func(e autoEngine, p string) releaseSpec {
				return releaseSpec{cols: one(e, p, "room"), keys: []releaseKey{{name: p + "_room", kind: uniqueConstraint, cols: []string{"name", "room"}}}}
			},
			retire:   func(p string) []migrate.Retirement { return []migrate.Retirement{column(p, "room")} },
			cascades: func(p string) []migrate.Retirement { return []migrate.Retirement{constraint(p, "_room")} },
		},
		{
			name: "a generated column",
			spec: func(_ autoEngine, p string) releaseSpec {
				return releaseSpec{gen: []releaseGenerated{{name: "loud", expr: sqlb.Upper(sqlb.Col[string](widgetsT(p), "name")), stored: true}}}
			},
			retire: func(p string) []migrate.Retirement { return []migrate.Retirement{column(p, "loud")} },
		},
	}
}

// TestRetired_AnyTwoTogether retires every two things a table can hold in one
// release, alone, beside a key's new name, and beside a changed default, which
// SQLite each makes by a rebuild: with AllowDrop every release ends, by Auto
// and by files at the same table with neither of the two, so none is in the
// other's way. Without it nothing is dropped, and only a foreign key, which a
// rebuild cannot carry, refuses the changed default.
func TestRetired_AnyTwoTogether(t *testing.T) {
	all := retirables()
	eachAutoEngine(t, "rtf", func(t *testing.T, e autoEngine, _ *sql.DB) {
		p := "rtf"
		base := func(key, def string) releaseSpec {
			return releaseSpec{
				cols: []ddl.ColumnSpec{refCol(p, "stays_id"), textCol(e, p, "color", def), textCol(e, p, "size", "m")},
				keys: []releaseKey{{name: key, kind: uniqueConstraint, cols: []string{"name"}}},
			}
		}
		for i, a := range all {
			for _, b := range all[i:] {
				if a.skip == e.name || b.skip == e.name {
					continue
				}
				two := []retirable{a, b}
				if a.name == b.name {
					two = two[:1]
				}
				first := base(p+"_old", "red")
				var refs []releaseRef
				var rs []migrate.Retirement
				for _, x := range two {
					if x.spec != nil {
						s := x.spec(e, p)
						first.cols, first.keys = append(first.cols, s.cols...), append(first.keys, s.keys...)
						first.checks, first.gen = append(first.checks, s.checks...), append(first.gen, s.gen...)
					}
					if x.refs != nil {
						refs = append(refs, x.refs(p)...)
					}
					rs = append(rs, x.retire(p)...)
					if x.cascades != nil && e.name != render.DialectSQLite {
						rs = append(rs, x.cascades(p)...)
					}
				}
				for _, beside := range []struct{ name, key, def string }{{"alone", p + "_old", "red"}, {"a rename", p + "_new", "red"}, {"a default", p + "_old", "blue"}} {
					if e.name != render.DialectSQLite && beside.name != "alone" {
						// Only SQLite makes one change of the two.
						continue
					}
					t.Run(a.name+", "+b.name+", "+beside.name, func(t *testing.T) {
						if e.name == render.DialectSQLite {
							// Each has files of its own.
							t.Parallel()
						}
						c := retire(refsAt(e, p, 2, base(beside.key, beside.def)), rs...)
						if beside.key != p+"_old" {
							c.Renames = []migrate.Rename{migrate.RenameConstraint(constraintOf(p, beside.key), p+"_old")}
							if e.name == render.DialectMySQL {
								c.Renames = []migrate.Rename{migrate.RenameIndex(mysql.Unique(constraintOf(p, beside.key), sqlb.Col[string](widgetsT(p), "name")), p+"_old")}
							}
						}
						before, after := []migrate.Contribution{refsAt(e, p, 1, first, refs...)}, []migrate.Contribution{c}
						fill := "INSERT INTO rtf_widgets (id, name) VALUES (1, 'bolt')"
						db := takeReleases(t, e, p, releasesConfig{autoOnly: len(refs) > 0 && leavesAnIndex(e), fill: fill}, before, after)
						mustExec(t, db, "INSERT INTO rtf_widgets (id, name) VALUES (2, 'nut')")
						if e.name != render.DialectSQLite {
							return
						}
						if len(refs) > 0 && beside.def == "blue" {
							refuseRelease(t, e, p, releasesConfig{fill: fill, keep: true}, before, after, "AllowDrop")
							return
						}
						if len(refs) > 0 && beside.key != p+"_old" {
							cfg := autoConfig(e, p)
							db := freshAutoDB(t, e, p)
							for _, cs := range [][]migrate.Contribution{before, after} {
								if _, err := migrate.Auto(t.Context(), db, cfg, cs...); err != nil {
									t.Fatal(err)
								}
							}
							if got := foreignKeysOf(t, db, p); got != len(refs) {
								t.Errorf("%d foreign keys are left of %d", got, len(refs))
							}
							return
						}
						takeReleases(t, e, p, releasesConfig{fill: fill, keep: true, anyOrder: true}, before, after)
					})
				}
			}
		}
	})
}
