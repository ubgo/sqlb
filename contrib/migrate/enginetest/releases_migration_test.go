package enginetest

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// A release that holds a hand-written migration beside changed definitions of
// the same owner. Auto runs the migration and reads what it left; files are
// written without running it, so Migration.OnlyDrops says what it leaves.

// migrationOf is a migration named name running each statement of sql.
func migrationOf(name string, sql ...string) migrate.Migration {
	m := migrate.Migration{Name: name}
	for _, s := range sql {
		m.Script = append(m.Script, ddl.Statement{SQL: s, Transactional: true})
	}
	return m
}

// withMigrations is c with its hand-written migrations.
func withMigrations(c migrate.Contribution, ms ...migrate.Migration) migrate.Contribution {
	c.Migrations = ms
	return c
}

// dropForeignKey drops prefix_widgets's foreign key named name by hand.
func dropForeignKey(e autoEngine, prefix, name string) migrate.Migration {
	word := "CONSTRAINT"
	if e.name == render.DialectMySQL {
		word = "FOREIGN KEY"
	}
	q := e.d.QuoteIdent
	return migrationOf("drop_"+name, "ALTER TABLE "+q(prefix+"_widgets")+" DROP "+word+" "+q(name)).OnlyDrops(constraintOf(prefix, name))
}

// TestReleases_AMigrationThatOnlyDrops drops a foreign key by a hand-written
// migration in a release that adds a column. Diff took the migration to have
// made the definitions, so its file held no column and Up refused it.
func TestReleases_AMigrationThatOnlyDrops(t *testing.T) {
	eachAutoEngine(t, "rma", func(t *testing.T, e autoEngine, _ *sql.DB) {
		if e.name == render.DialectSQLite {
			t.Skip("SQLite has no statement that drops a constraint")
		}
		ref := releaseRef{"rma_boss", "boss_id"}
		fill := "INSERT INTO rma_widgets (id, name) VALUES (1, 'bolt')"
		one := releaseSpec{cols: []ddl.ColumnSpec{refCol("rma", "boss_id")}}
		two := releaseSpec{cols: []ddl.ColumnSpec{refCol("rma", "boss_id"), textCol(e, "rma", "stage", "draft")}}
		first := []migrate.Contribution{refsAt(e, "rma", 1, one, ref)}
		drop := dropForeignKey(e, "rma", ref.name)
		t.Run("gone", func(t *testing.T) {
			db := takeReleases(t, e, "rma", releasesConfig{fill: fill}, first, []migrate.Contribution{withMigrations(refsAt(e, "rma", 2, two), drop)})
			mustExec(t, db, "UPDATE rma_widgets SET boss_id = 77, stage = 'shown'")
		})
		t.Run("made again under its name", func(t *testing.T) {
			db := takeReleases(t, e, "rma", releasesConfig{fill: fill}, first, []migrate.Contribution{withMigrations(refsAt(e, "rma", 2, two, ref), drop)})
			if _, err := db.Exec("UPDATE rma_widgets SET boss_id = 77"); err == nil {
				t.Error("the foreign key the release declares still is not in the database")
			}
		})
		t.Run("beside one that says nothing", func(t *testing.T) {
			// What the other makes is not known, so the definitions are
			// taken for made, as before.
			cfg := autoConfig(e, "rma")
			dir := migrate.Directory{Engine: migrate.Engine(e.name)}
			dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, first)}
			f := diffRelease(t, cfg, dir, 1, []migrate.Contribution{withMigrations(refsAt(e, "rma", 2, two), drop, migrationOf("more", "SELECT 1"))})
			if got := opsText(f); strings.Contains(got, "stage") {
				t.Errorf("the file:%s", got)
			}
		})
	})
}

// TestReleases_AMigrationThatTouchesNoTable makes a table of no definition by
// hand in the first release, which the definitions' tables are made beside,
// and looks at the rows by hand in the second, which adds a column and stops
// declaring another. The third retires that one, which the files still hold:
// the second migration did not take it away.
func TestReleases_AMigrationThatTouchesNoTable(t *testing.T) {
	eachAutoEngine(t, "rmb", func(t *testing.T, e autoEngine, _ *sql.DB) {
		side := migrationOf("side", "DROP TABLE IF EXISTS rmb_orders", "CREATE TABLE rmb_orders (id INTEGER)").OnlyDrops()
		look := migrationOf("look", "UPDATE rmb_widgets SET name = 'nut' WHERE name = 'bolt'").OnlyDrops()
		at := func(gen int, cols []ddl.ColumnSpec, ms ...migrate.Migration) migrate.Contribution {
			return withMigrations(gearAt(e, "rmb", gen, releaseSpec{cols: cols}), ms...)
		}
		stage := textCol(e, "rmb", "stage", "draft")
		third := retire(at(3, []ddl.ColumnSpec{stage}, side, look), migrate.RetireColumn(widgetsT("rmb"), "old"))
		db := takeReleases(t, e, "rmb", releasesConfig{fill: "INSERT INTO rmb_widgets (id, name) VALUES (1, 'bolt')"},
			[]migrate.Contribution{at(1, []ddl.ColumnSpec{textCol(e, "rmb", "old", "x")}, side)},
			[]migrate.Contribution{at(2, []ddl.ColumnSpec{stage}, side, look)},
			[]migrate.Contribution{third})
		var got string
		if err := db.QueryRow("SELECT name FROM rmb_widgets WHERE stage = 'draft'").Scan(&got); err != nil || got != "nut" {
			t.Fatalf("the row: %q (%v), want nut", got, err)
		}
	})
}
