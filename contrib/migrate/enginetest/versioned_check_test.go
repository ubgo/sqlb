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
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// releaseFiles writes each release of cs as a file and applies it to db, and
// fails the test when a second Diff of a release writes anything or the
// database is not what the release declares. It returns each file's changes.
func releaseFiles(t *testing.T, db *sql.DB, cfg migrate.Config, e autoEngine, between func(release int), cs ...[]migrate.Contribution) [][]string {
	t.Helper()
	dir := migrate.Directory{Engine: migrate.Engine(e.name)}
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	diff := func(c []migrate.Contribution) migrate.File {
		t.Helper()
		at = at.Add(time.Hour)
		f, err := migrate.Diff(t.Context(), cfg, dir, migrate.DiffOptions{Name: "release", Now: at}, c...)
		if err != nil {
			t.Fatalf("Diff: %v", err)
		}
		return f
	}
	var out [][]string
	for i, c := range cs {
		f := diff(c)
		var made []string
		for _, op := range f.Ops {
			if op.Row == migrate.RowChange {
				made = append(made, op.Kind.String()+" "+op.Object)
			}
		}
		out = append(out, made)
		dir.Files = append(dir.Files, f)
		if again := diff(c); len(again.Ops) != 0 {
			t.Errorf("release %d: a second Diff wrote %d operations: %s %s", i+1, len(again.Ops), again.Ops[0].Kind, again.Ops[0].Object)
		}
		if _, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, c...); err != nil {
			t.Fatalf("release %d: Up: %v", i+1, err)
		}
		if err := migrate.Check(t.Context(), db, cfg, c...); err != nil {
			t.Errorf("release %d: Auto would still change the database: %v", i+1, err)
		}
		between(i + 1)
	}
	return out
}

// TestVersioned_ChangedCheckIsWritten gives a choice one more value, in the
// core's own check and in a plugin's on the core's table, in a release
// written as a file. Before the change the file held no change of the core's
// check on Postgres and SQLite, so Up refused and named migrate diff, which
// again wrote nothing; and every file added the plugin's check once more,
// which Postgres and MySQL refuse.
func TestVersioned_ChangedCheckIsWritten(t *testing.T) {
	eachAutoEngine(t, "vc", func(t *testing.T, e autoEngine, db *sql.DB) {
		q := e.d.QuoteIdent
		files := releaseFiles(t, db, autoConfig(e, "vc"), e, func(release int) {
			if release == 1 {
				mustExec(t, db, "INSERT INTO "+q("vc_widgets")+" ("+q("id")+", "+q("name")+") VALUES (1, 'bolt')")
			}
			if got := accepts(e, db, "vc", "name", "gear"); got != (release >= 2) {
				t.Errorf("release %d: the core's new value stored: %v", release, got)
			}
			if got := accepts(e, db, "vc", "tier", "team"); got != (release == 3) {
				t.Errorf("release %d: the plugin's new value stored: %v", release, got)
			}
			if accepts(e, db, "vc", "name", "none") || accepts(e, db, "vc", "tier", "none") {
				t.Errorf("release %d: a value outside its set was stored", release)
			}
		},
			[]migrate.Contribution{withNameIn(e, "vc", 1, "bolt", "nut"), tierExtension(e, "vc", 1, "free", "pro")},
			[]migrate.Contribution{withNameIn(e, "vc", 2, "bolt", "nut", "gear"), tierExtension(e, "vc", 1, "free", "pro")},
			[]migrate.Contribution{withNameIn(e, "vc", 2, "bolt", "nut", "gear"), tierExtension(e, "vc", 2, "free", "pro", "team")},
		)
		for i, want := range []string{`table "vc_widgets" check "vc_widgets_name_in"`, `table "vc_widgets" check "vc_widgets_tier_known"`} {
			if got := files[i+1]; len(got) == 0 || slices.ContainsFunc(got, func(c string) bool { return !strings.HasSuffix(c, want) }) {
				t.Errorf("release %d wrote %q, want only changes of %s", i+2, got, want)
			}
		}
	})
}

// TestVersioned_ChangedPredicateAndRename changes a partial index's
// predicate, then renames the column that it and a check name: the first
// file replaces the index, the second renames and changes neither.
func TestVersioned_ChangedPredicateAndRename(t *testing.T) {
	eachAutoEngine(t, "vp", func(t *testing.T, e autoEngine, db *sql.DB) {
		if e.name == render.DialectMySQL {
			t.Skip("MySQL has no partial index and refuses to rename a column a check names (3959)")
		}
		w := widgetsT("vp")
		at := func(gen int, column, where string, renames ...migrate.Rename) []migrate.Contribution {
			id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, column)
			known := ddl.OneOf(ddl.TableConstraint{Table: w, Name: "vp_known"}, name, "bolt", "nut", "gear")
			var tb migrate.Table
			if e.name == render.DialectPostgres {
				tb = pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name)).Clause(pg.PrimaryKey(id)).Constraint(known).
					Index(pg.CreateIndex(pg.Index{Name: "vp_part"}, w).Unique().OnColumns(name).Where(sqlb.Eq(name, where)))
			} else {
				tb = sqliteddl.CreateTable(w).Column(ddl.Column(id), ddl.Column(name)).Clause(sqliteddl.PrimaryKey(id)).Constraint(known).
					Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: "vp_part"}, w).Unique().OnColumns(name).Where(sqlb.Eq(name, where)))
			}
			return []migrate.Contribution{{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{tb}, Renames: renames}}
		}
		files := releaseFiles(t, db, autoConfig(e, "vp"), e, func(release int) {
			// The unique index covers one word at a time: the one its
			// predicate names is stored once, any other twice.
			column := map[bool]string{true: "label", false: "name"}[release == 3]
			for _, word := range []string{"bolt", "nut"} {
				mustExec(t, db, "DELETE FROM vp_widgets")
				mustExec(t, db, "INSERT INTO vp_widgets (id, "+column+") VALUES (1, '"+word+"')")
				_, err := db.Exec("INSERT INTO vp_widgets (id, " + column + ") VALUES (2, '" + word + "')")
				if covered := word == "bolt" && release == 1 || word == "nut" && release > 1; (err != nil) != covered {
					t.Errorf("release %d: a second %s: %v", release, word, err)
				}
			}
			mustExec(t, db, "DELETE FROM vp_widgets WHERE id = 2")
			if accepts(e, db, "vp", column, "none") {
				t.Errorf("release %d: the check is gone", release)
			}
		}, at(1, "name", "bolt"), at(2, "name", "nut"), at(3, "label", "nut", migrate.RenameColumn(sqlb.Col[string](w, "label"), "name")))
		if got := files[2]; !slices.Equal(got, []string{`rename column table "vp_widgets" column "label"`}) {
			t.Errorf("the rename's file wrote %q", got)
		}
	})
}
