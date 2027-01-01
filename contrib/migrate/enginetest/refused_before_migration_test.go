package enginetest

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// judgedAgain is what a finding says of a refusal a pending hand-written
// migration may clear.
const judgedAgain = "judged again once"

// TestAuto_AMigrationClearsTheWay: the database has an index made by hand of
// the shape the release declares under another name, which a plan refuses, and
// the release's hand-written migration drops it. Auto refused the plan it made
// before the migration, which then never ran. The read-only calls say what
// stands in the way and stop at nothing, since Auto does not.
func TestAuto_AMigrationClearsTheWay(t *testing.T) {
	eachAutoEngine(t, "cwa", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "cwa")
		q := e.d.QuoteIdent
		drop := "DROP INDEX " + q("cwa_hand")
		if e.name == render.DialectMySQL {
			drop += " ON " + q("cwa_widgets")
		}
		release := func(gen int, ms ...migrate.Migration) migrate.Contribution {
			spec := releaseSpec{}
			if gen > 1 {
				spec.keys = []releaseKey{{name: "cwa_by_name", kind: plainIndex, cols: []string{"name"}}}
			}
			return withMigrations(gearAt(e, "cwa", gen, spec), ms...)
		}
		if _, err := migrate.Auto(t.Context(), db, cfg, release(1)); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "CREATE INDEX "+q("cwa_hand")+" ON "+q("cwa_widgets")+" ("+q("name")+")")

		if _, err := migrate.Auto(t.Context(), db, cfg, release(2)); !errors.Is(err, migrate.ErrRefused) {
			t.Fatalf("with no migration: %v, want ErrRefused", err)
		}
		second := release(2, migrationOf("drop_hand", drop))
		if plan, err := migrate.PlanDB(t.Context(), db, cfg, second); err != nil || len(plan) != 1 {
			t.Errorf("PlanDB: %v, %d changes, want the migration", err, len(plan))
		}
		if err := migrate.Check(t.Context(), db, cfg, second); !errors.Is(err, migrate.ErrPending) || errors.Is(err, migrate.ErrRefused) {
			t.Errorf("Check: %v, want ErrPending", err)
		}
		st, err := migrate.Inspect(t.Context(), db, cfg, second)
		if err != nil || st[0].Refusal != nil || len(st[0].Findings) == 0 {
			t.Fatalf("Inspect: %+v (%v), want a finding and no refusal", st, err)
		}
		for _, f := range st[0].Findings {
			if strings.Contains(f.Message, "would make a second copy") && (f.Refused || !strings.Contains(f.Message, judgedAgain)) {
				t.Errorf("Inspect finds %s, want it %s", f, judgedAgain)
			}
		}
		if _, err := migrate.Auto(t.Context(), db, cfg, second); err != nil {
			t.Fatalf("with the migration: %v", err)
		}
		if err := migrate.Check(t.Context(), db, cfg, second); err != nil {
			t.Errorf("after it: %v", err)
		}
	})
}

// TestAuto_AMigrationDoesNotClearTheWay: what the migration leaves in the way
// is refused once it ran, as it is by every start after.
func TestAuto_AMigrationDoesNotClearTheWay(t *testing.T) {
	eachAutoEngine(t, "cwb", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "cwb")
		if _, err := migrate.Auto(t.Context(), db, cfg, gearAt(e, "cwb", 1, releaseSpec{})); err != nil {
			t.Fatal(err)
		}
		required := ddl.Column(sqlb.Col[string](widgetsT("cwb"), "code"))
		second := withMigrations(gearAt(e, "cwb", 2, releaseSpec{cols: []ddl.ColumnSpec{shortText(e, required)}}), migrationOf("look", "UPDATE cwb_widgets SET name = name"))
		for i, want := range []int{1, 0} {
			res, err := migrate.Auto(t.Context(), db, cfg, second)
			if !errors.Is(err, migrate.ErrRefused) || len(res.Applied) != want {
				t.Fatalf("start %d: %v, applied\n%s, want ErrRefused after %d", i+1, err, res.Applied.Text(), want)
			}
		}
	})
}

// TestAuto_AMigrationDropsTheView_Postgres widens a column a view reads: the
// release drops the view by hand, and makes it again in a statement. The next
// drops the view and the column.
func TestAuto_AMigrationDropsTheView_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "cwc")
	t.Cleanup(func() { _, _ = db.Exec("DROP VIEW IF EXISTS cwc_names") })
	w := widgetsT("cwc")
	label := func(n string) ddl.ColumnSpec {
		return ddl.Column(sqlb.Col[string](w, "label")).As(ddl.RawType[string]("varchar(" + n + ")")).Default("")
	}
	view := migrate.Postgres(pg.CreateView(pg.View{Name: "cwc_names"}).OrReplace().As(pg.Select(sqlb.Col[string](w, "label")).From(w)))
	release := func(gen int, n string, ms ...migrate.Migration) migrate.Contribution {
		c := withMigrations(gearAt(e, "cwc", gen, releaseSpec{cols: []ddl.ColumnSpec{label(n)}}), ms...)
		c.Statements = []migrate.Statement{migrate.OnChange("names_"+n, view)}
		c.Engines = []migrate.Engine{migrate.EnginePostgres}
		return c
	}
	cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: autoConfig(e, "cwc").Ledger}
	if _, err := migrate.Auto(t.Context(), db, cfg, release(1, "40")); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Auto(t.Context(), db, cfg, release(2, "80", migrationOf("drop_names", "DROP VIEW cwc_names"))); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO cwc_widgets (id, name, label) VALUES (1, 'bolt', repeat('x', 80))")
	var n int
	if err := db.QueryRow("SELECT length(label) FROM cwc_names").Scan(&n); err != nil || n != 80 {
		t.Fatalf("the view reads %d (%v), want 80", n, err)
	}
	// The drop of the column the view reads is refused the same way.
	third := withMigrations(gearAt(e, "cwc", 3, releaseSpec{}), migrationOf("drop_names", "DROP VIEW cwc_names"), migrationOf("drop_names_again", "DROP VIEW cwc_names"))
	third.Retired = []migrate.Retirement{migrate.RetireColumn(w, "label")}
	cfg.AllowDrop = true
	if plan, err := migrate.PlanDB(t.Context(), db, cfg, third); err != nil || len(plan) != 1 {
		t.Errorf("PlanDB of the drop: %v\n%s, want the migration", err, plan.Text())
	}
	if res, err := migrate.Auto(t.Context(), db, cfg, third); err != nil || len(res.Applied) != 2 {
		t.Fatalf("the drop: %v, applied\n%s", err, res.Applied.Text())
	}
}
