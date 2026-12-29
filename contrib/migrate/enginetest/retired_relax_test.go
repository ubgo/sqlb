package enginetest

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// requiredLegacy is a NOT NULL text column with no default, the required
// field a later generation removes.
func requiredLegacy(e autoEngine, prefix string) ddl.ColumnSpec {
	c := ddl.Column(sqlb.Col[string](widgetsT(prefix), "legacy"))
	if e.name == render.DialectMySQL {
		return c.As(ddl.RawType[string]("VARCHAR(50)"))
	}
	return c
}

// retiredLegacy is generation 2 of widgets: legacy no longer declared, and
// retired.
func retiredLegacy(e autoEngine, prefix string) migrate.Contribution {
	return retire(widgetsAt(e, prefix, 2), migrate.RetireColumn(widgetsT(prefix), "legacy"))
}

// insertWithoutLegacy is the insert of the release that retired legacy,
// which no longer names it.
func insertWithoutLegacy(t *testing.T, e autoEngine, db *sql.DB, prefix string, id int) error {
	t.Helper()
	q := e.d.QuoteIdent
	_, err := db.Exec("INSERT INTO "+q(prefix+"_widgets")+" ("+q("id")+", "+q("name")+") VALUES ("+placeholders(e, 2)+")", id, "gear")
	return err
}

// placeholders is n parameters in e's spelling.
func placeholders(e autoEngine, n int) string {
	var out []string
	for i := 1; i <= n; i++ {
		if e.name == render.DialectPostgres {
			out = append(out, "$"+string(rune('0'+i)))
		} else {
			out = append(out, "?")
		}
	}
	return strings.Join(out, ", ")
}

// legacyValues is legacy of every row, by id, NULL written as -.
func legacyValues(t *testing.T, e autoEngine, db *sql.DB, prefix string) string {
	t.Helper()
	q := e.d.QuoteIdent
	rows, err := db.Query("SELECT coalesce(" + q("legacy") + ", '-') FROM " + q(prefix+"_widgets") + " ORDER BY " + q("id"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " ")
}

// TestRetiredColumn_KeptNullableSoInsertsSucceed retires a NOT NULL column
// with no default on tables holding rows, with no Config.AllowDrop: before
// the change, the retiring release's insert, which leaves the column out,
// failed on every engine. Auto now makes the kept column nullable (one
// additive drop not null change; on SQLite a rebuild that carries it), the
// insert succeeds, the column and its values stay, and the next plan is
// empty. A run with AllowDrop then drops it. Versioned mode writes the same
// change once: a second Diff on the folded files writes nothing.
func TestRetiredColumn_KeptNullableSoInsertsSucceed(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "rk", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "rk")
		gen1 := widgetsAt(e, "rk", 1, requiredLegacy(e, "rk"))
		if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
			t.Fatal(err)
		}
		q := e.d.QuoteIdent
		mustExec(t, db, "INSERT INTO "+q("rk_widgets")+" ("+q("id")+", "+q("name")+", "+q("legacy")+") VALUES (1, 'bolt', 'old-1'), (2, 'nut', 'old-2')")
		if err := insertWithoutLegacy(t, e, db, "rk", 3); err == nil {
			t.Fatal("an insert leaving out a NOT NULL column with no default succeeded before the change")
		}
		gen2 := retiredLegacy(e, "rk")
		res, err := migrate.Auto(ctx, db, cfg, gen2)
		if err != nil {
			t.Fatal(err)
		}
		if got := appliedKinds(res); !slices.Equal(got, []string{`drop not null table "rk_widgets" column "legacy"`}) {
			t.Fatalf("applied %v", got)
		}
		if res.Applied[0].Effect != migrate.EffectAdditive {
			t.Errorf("the change is %v, want additive", res.Applied[0].Effect)
		}
		if err := insertWithoutLegacy(t, e, db, "rk", 3); err != nil {
			t.Fatalf("the retiring release's insert: %v", err)
		}
		if got := legacyValues(t, e, db, "rk"); got != "old-1 old-2 -" {
			t.Errorf("legacy is %q", got)
		}
		if got := findingsAbout(res, `table "rk_widgets" column "legacy"`); len(got) != 1 || !strings.Contains(got[0], "retired; left in place") {
			t.Errorf("the findings about legacy are %v", got)
		}
		emptyPlan(t, db, cfg, gen2)
		res, err = migrate.Auto(ctx, db, allowDrop(cfg), gen2)
		if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`drop column table "rk_widgets" column "legacy"`}) {
			t.Fatalf("under AllowDrop: applied %v, %v", got, err)
		}

		// Versioned: the same change, written once.
		vdb := freshAutoDB(t, e, "rk")
		var dir migrate.Directory
		at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		for i, c := range []migrate.Contribution{gen1, gen2, gen2} {
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "gen" + string(rune('1'+i)), Now: at.Add(time.Duration(i) * time.Hour)}, c)
			if err != nil {
				t.Fatalf("Diff %d: %v", i+1, err)
			}
			if i == 2 {
				if len(f.Ops) != 0 {
					t.Fatalf("a Diff on files that made legacy nullable wrote %d operations again: %+v", len(f.Ops), f.Ops)
				}
				break
			}
			dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
			if _, err := migrate.Up(ctx, vdb, cfg, dir, migrate.UpOptions{}, c); err != nil {
				t.Fatalf("Up %d: %v", i+1, err)
			}
			if i == 0 {
				mustExec(t, vdb, "INSERT INTO "+q("rk_widgets")+" ("+q("id")+", "+q("name")+", "+q("legacy")+") VALUES (1, 'bolt', 'old-1')")
			}
		}
		if err := insertWithoutLegacy(t, e, vdb, "rk", 3); err != nil {
			t.Fatalf("versioned: the retiring release's insert: %v", err)
		}
		if err := migrate.Check(ctx, vdb, cfg, gen2); err != nil {
			t.Fatalf("versioned: Auto would still change the database: %v", err)
		}
	})
}
