package enginetest

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// What a release retires Always goes without Config.AllowDrop, and nothing
// else does: takeReleases runs these with keep, which drops nothing else.

// TestRetired_Always retires a check, a foreign key, a unique index and a
// UNIQUE constraint Always beside a column retired plainly, in the release
// that stops declaring them or in one after it, and writes what each refused.
// The column and its values stay.
func TestRetired_Always(t *testing.T) {
	eachAutoEngine(t, "raa", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("raa")
		stage := textCol(e, "raa", "stage", "draft")
		ref := releaseRef{"raa_boss", "boss_id"}
		one := releaseSpec{
			cols:   []ddl.ColumnSpec{refCol("raa", "boss_id"), stage, textCol(e, "raa", "code", "x"), textCol(e, "raa", "old", "kept")},
			checks: []releaseCheck{{"raa_stage_in", sqlb.In(sqlb.Col[string](w, "stage"), "draft", "shown")}},
			keys:   []releaseKey{{name: "raa_by_name", kind: uniqueIndex, cols: []string{"name"}}, {name: "raa_code", kind: uniqueConstraint, cols: []string{"code"}}},
		}
		two := releaseSpec{cols: one.cols[:3]}
		// Another default is a rebuild on SQLite, before the drops.
		changed := releaseSpec{cols: []ddl.ColumnSpec{one.cols[0], textCol(e, "raa", "stage", "shown"), one.cols[2]}}
		first := []migrate.Contribution{refsAt(e, "raa", 1, one, ref)}
		plain := []migrate.Retirement{
			migrate.RetireConstraint(constraintOf("raa", "raa_stage_in")), migrate.RetireConstraint(constraintOf("raa", ref.name)),
			migrate.RetireIndex(w, "raa_by_name"), migrate.RetireConstraint(constraintOf("raa", "raa_code")),
		}
		var always []migrate.Retirement
		for _, r := range plain {
			always = append(always, r.Always())
		}
		old := migrate.RetireColumn(w, "old")
		rc := releasesConfig{keep: true, autoOnly: leavesAnIndex(e), fill: "INSERT INTO raa_widgets (id, name) VALUES (1, 'bolt')"}
		second := func(gen int, two releaseSpec, rs []migrate.Retirement) []migrate.Contribution {
			return []migrate.Contribution{retire(refsAt(e, "raa", gen, two), append([]migrate.Retirement{old}, rs...)...)}
		}
		for _, c := range []struct {
			name     string
			releases [][]migrate.Contribution
		}{
			{"in the release that retires them", [][]migrate.Contribution{first, second(2, two, always)}},
			{"beside a change of the table", [][]migrate.Contribution{first, second(2, changed, always)}},
			// No new generation: how a drop is allowed is not what the schema is.
			{"said later", [][]migrate.Contribution{first, second(2, two, plain), second(2, two, always)}},
		} {
			t.Run(c.name, func(t *testing.T) {
				db := takeReleases(t, e, "raa", rc, c.releases...)
				mustExec(t, db, "INSERT INTO raa_widgets (id, name, stage, boss_id, code) VALUES (2, 'bolt', 'lost', 77, 'x')")
				var kept string
				if err := db.QueryRow("SELECT old FROM raa_widgets WHERE id = 1").Scan(&kept); err != nil || kept != "kept" {
					t.Fatalf("the column retired without Always: %q (%v), want its value kept", kept, err)
				}
			})
		}
	})
}

// TestRetired_AlwaysBesideAForeignKeyThatStays: on SQLite no rebuild keeps a
// foreign key, so a check retired Always beside a foreign key retired without
// it is refused, saying what lets it go, and a foreign key retired Always
// waits. Once the other says Always too, both go.
func TestRetired_AlwaysBesideAForeignKeyThatStays(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	w := widgetsT("rab")
	refs := []releaseRef{{"rab_boss", "boss_id"}, {"rab_buddy", "buddy_id"}}
	cols := []ddl.ColumnSpec{refCol("rab", "boss_id"), refCol("rab", "buddy_id")}
	checked := releaseSpec{cols: cols, checks: []releaseCheck{{"rab_name_in", sqlb.NotEq(sqlb.Col[string](w, "name"), "none")}}}
	check := migrate.RetireConstraint(constraintOf("rab", "rab_name_in")).Always()
	boss, buddy := migrate.RetireConstraint(constraintOf("rab", "rab_boss")), migrate.RetireConstraint(constraintOf("rab", "rab_buddy"))
	cfg := autoConfig(e, "rab")
	start := func(rs ...migrate.Retirement) (*sql.DB, migrate.Result, error) {
		db := freshAutoDB(t, e, "rab")
		if _, err := migrate.Auto(t.Context(), db, cfg, refsAt(e, "rab", 1, checked, refs...)); err != nil {
			t.Fatal(err)
		}
		res, err := migrate.Auto(t.Context(), db, cfg, retire(refsAt(e, "rab", 2, releaseSpec{cols: cols}), rs...))
		return db, res, err
	}
	db, _, err := start(check, boss, buddy)
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "retire that with Always too") || foreignKeysOf(t, db, "rab") != 2 {
		t.Fatalf("a check beside foreign keys that stay: %v, %d foreign keys; want it refused, naming Always", err, foreignKeysOf(t, db, "rab"))
	}
	db, res, err := start(boss.Always(), buddy, migrate.RetireConstraint(constraintOf("rab", "rab_name_in")))
	if err != nil || foreignKeysOf(t, db, "rab") != 2 || !strings.Contains(strings.Join(findingsAbout(res, `table "rab_widgets" constraint "rab_boss"`), ""), "waits") {
		t.Fatalf("a foreign key beside one that stays: %v, %d foreign keys, found %v; want it waiting", err, foreignKeysOf(t, db, "rab"), res.Findings)
	}
	db, _, err = start(check, boss.Always(), buddy.Always())
	if err != nil || foreignKeysOf(t, db, "rab") != 0 {
		t.Fatalf("all three Always: %v, %d foreign keys left", err, foreignKeysOf(t, db, "rab"))
	}
	mustExec(t, db, "INSERT INTO rab_widgets (id, name, boss_id) VALUES (1, 'none', 77)")
}
