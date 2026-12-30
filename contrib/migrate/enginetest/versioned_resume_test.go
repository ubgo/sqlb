package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
)

// TestVersioned_UpAfterAutoFinished stops a file at a step that fails, has
// Auto do what is left of it, a second owner's changes and a drop included,
// and requires Up to count the file done, running nothing again: it failed on
// the step's row being there, and past it would have on the second owner's
// column. A file after that one is applied as ever.
func TestVersioned_UpAfterAutoFinished(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vra", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := allowDrop(autoConfig(e, "vra"))
		broken, ran := false, 0
		failure := errors.New("the step's service is down")
		step := migrate.Step("fill", 1, func(ctx context.Context, tx sqlb.DBTX) error {
			if broken {
				return failure
			}
			ran++
			_, err := tx.ExecContext(ctx, "UPDATE vra_widgets SET size = 'm'")
			return err
		})
		size, color := textCol(e, "vra", "size", "s"), textCol(e, "vra", "color", "red")
		grade, weight := textCol(e, "vra", "grade", "g"), textCol(e, "vra", "weight", "w")
		one := []migrate.Contribution{gearAt(e, "vra", 1, releaseSpec{cols: []ddl.ColumnSpec{color}}), gradesAt(e, "vra", 1, nil)}
		gear := retire(gearAt(e, "vra", 2, releaseSpec{cols: []ddl.ColumnSpec{size}}), migrate.RetireColumn(widgetsT("vra"), "color"))
		gear.Statements = []migrate.Statement{step}
		two := []migrate.Contribution{gear, gradesAt(e, "vra", 2, []ddl.ColumnSpec{grade})}
		three := []migrate.Contribution{gear, gradesAt(e, "vra", 3, []ddl.ColumnSpec{grade, weight})}

		dir := migrate.Directory{Engine: migrate.Engine(e.name)}
		for i, cs := range [][]migrate.Contribution{one, two} {
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "release", Now: time.Date(2026, 1, 1, i, 0, 0, 0, time.UTC)}, cs...)
			if err != nil {
				t.Fatal(err)
			}
			dir.Files = append(dir.Files, f)
			broken = i == 1
			_, err = migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...)
			if i == 0 && err != nil || i == 1 && !errors.Is(err, failure) {
				t.Fatalf("Up, file %d: %v", i+1, err)
			}
			if i == 0 {
				mustExec(t, db, "INSERT INTO vra_widgets (id, name) VALUES (1, 'bolt')")
			}
		}
		broken = false
		if res, err := migrate.Auto(ctx, db, cfg, two...); err != nil || len(res.Applied) == 0 {
			t.Fatalf("Auto after the failed file: %v, %d applied", err, len(res.Applied))
		}
		before := tableText(t, e, db, "vra_widgets")
		res, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, two...)
		if err != nil {
			t.Fatalf("Up after Auto finished the file: %v", err)
		}
		if len(res.Changes) != 0 || ran != 1 {
			t.Errorf("Up ran %s and the step %d times, want nothing and once", res.Changes.Text(), ran)
		}
		if after := tableText(t, e, db, "vra_widgets"); after != before {
			t.Errorf("Up changed the table\n%s\nto\n%s", before, after)
		}
		if again, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, two...); err != nil || len(again.Applied) != 0 {
			t.Fatalf("Up again: %v, applied %v", err, again.Applied)
		}
		f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "release", Now: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}, three...)
		if err != nil {
			t.Fatal(err)
		}
		dir.Files = append(dir.Files, f)
		if res, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, three...); err != nil || len(res.Applied) != 1 || len(res.Changes) != 1 {
			t.Fatalf("Up, the next file: %v, applied %v\n%s", err, res.Applied, res.Changes.Text())
		}
	})
}

// TestVersioned_UpRefusesAnotherStatement stops a file before a Once
// statement of another text than the one Auto recorded under its name: Up
// says so instead of failing on the row, and runs neither.
func TestVersioned_UpRefusesAnotherStatement(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vrb", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "vrb")
		at := func(text string) migrate.Contribution {
			c := gearAt(e, "vrb", 1, releaseSpec{})
			raw := migrate.RawSQL(text)
			c.Statements = []migrate.Statement{migrate.Once("fill", migrate.Raw(migrate.EnginePostgres, raw), migrate.Raw(migrate.EngineSQLite, raw), migrate.Raw(migrate.EngineMySQL, raw)).Idempotent()}
			return c
		}
		insert := func(name string) string { return "INSERT INTO vrb_widgets (id, name) VALUES (1, '" + name + "')" }
		f, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "release"}, at("INSERT INTO vrb_missing (id) VALUES (1)"))
		if err != nil {
			t.Fatal(err)
		}
		dir := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{f}}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); err == nil {
			t.Fatal("the statement on a missing table ran")
		}
		if _, err := migrate.Auto(ctx, db, cfg, at(insert("bolt"))); err != nil {
			t.Fatal(err)
		}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); !errors.Is(err, migrate.ErrChecksumMismatch) {
			t.Fatalf("Up with another text than Auto recorded: %v, want ErrChecksumMismatch", err)
		}
	})
}
