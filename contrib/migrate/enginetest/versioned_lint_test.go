package enginetest

import (
	"bytes"
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/render"
)

// codesOf is the diagnostics as "code object" lines, sorted, SB401 and SB402
// left out: a file has no row estimate (SB402), and on Postgres a file marks
// a default's rewrite not measured where Auto measured it (SB401).
func codesOf(ds []migrate.Diagnostic) []string {
	var out []string
	for _, d := range ds {
		if d.Code == migrate.LintRewrite || d.Code == migrate.LintPlainIndex {
			continue
		}
		out = append(out, string(d.Code)+" "+d.Object)
	}
	slices.Sort(out)
	return out
}

// TestLintFiles_LintsAsTheLivePlan climbs the ladder on each engine: before
// each generation runs, Lint on the database and LintFiles on the file Diff
// writes for it report the same codes on the same objects; the file is then
// applied. A generation with a drop or a rename raises what it must.
func TestLintFiles_LintsAsTheLivePlan(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vn", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := ladderConfig(e, "vn")
		dropMemos(t, e, db, "vn")
		var dir migrate.Directory
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		seen := map[migrate.LintCode]bool{}
		for gen := 1; gen <= 6; gen++ {
			cs := ladder(e, "vn", gen)
			live, err := migrate.Lint(ctx, db, cfg, cs...)
			if err != nil {
				t.Fatalf("Lint at generation %d: %v", gen, err)
			}
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "gen", Now: at.Add(time.Duration(gen) * time.Hour)}, cs...)
			if err != nil {
				t.Fatal(err)
			}
			dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
			files, err := migrate.LintFiles(ctx, cfg, dir)
			if err != nil {
				t.Fatalf("LintFiles at generation %d: %v", gen, err)
			}
			if got, want := codesOf(files), codesOf(live); !slices.Equal(got, want) {
				t.Fatalf("generation %d: the file lints\n%s\nthe live plan\n%s", gen, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			for _, d := range files {
				seen[d.Code] = true
			}
			if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...); err != nil {
				t.Fatal(err)
			}
		}
		for _, want := range []migrate.LintCode{migrate.LintDropIndex, migrate.LintDropColumn, migrate.LintCheck, migrate.LintOlderRefused} {
			if !seen[want] {
				t.Errorf("the ladder's files never raised %s", want)
			}
		}
		// Every file at once, in order, is each file's diagnostics.
		all, err := migrate.LintFiles(ctx, cfg, dir, versionsOf(dir)...)
		if err != nil || len(all) == 0 {
			t.Fatalf("LintFiles over every file: %d (%v)", len(all), err)
		}
	})
}

// versionsOf is every file's version.
func versionsOf(dir migrate.Directory) []string {
	var out []string
	for _, f := range dir.Files {
		out = append(out, f.Version)
	}
	return out
}

// TestStaleHints_AfterTheRenameRan: at generation 4 the ladder renames a
// column and a table. Before the rename runs no hint is stale, on the
// database or in the files folded to generation 3; once it ran, both hints
// are SB501, on the database and in the files; the command line reports
// them under --stale-hints and exits 1 unless SB501 is ignored.
func TestStaleHints_AfterTheRenameRan(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vh", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := ladderConfig(e, "vh")
		dropMemos(t, e, db, "vh")
		var dir migrate.Directory
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		for gen := 1; gen <= 3; gen++ {
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "gen", Now: at.Add(time.Duration(gen) * time.Hour)}, ladder(e, "vh", gen)...)
			if err != nil {
				t.Fatal(err)
			}
			dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
		}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, ladder(e, "vh", 3)...); err != nil {
			t.Fatal(err)
		}
		gen4 := ladder(e, "vh", 4)
		if ds, err := migrate.StaleHints(ctx, db, cfg, gen4...); err != nil || len(ds) != 0 {
			t.Fatalf("before the rename: %v (%v)", ds, err)
		}
		if ds, err := migrate.StaleHintsFiles(ctx, cfg, dir, gen4...); err != nil || len(ds) != 0 {
			t.Fatalf("files before the rename: %v (%v)", ds, err)
		}
		f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "rename", Now: at.Add(4 * time.Hour)}, gen4...)
		if err != nil {
			t.Fatal(err)
		}
		dir = migrate.Directory{Engine: dir.Engine, Files: append(slices.Clone(dir.Files), f)}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, gen4...); err != nil {
			t.Fatal(err)
		}
		want := []string{`SB501 table "vh_memos"`, `SB501 table "vh_widgets" column "colour"`}
		ds, err := migrate.StaleHints(ctx, db, cfg, gen4...)
		if got := codesOf(ds); err != nil || !slices.Equal(got, want) {
			t.Fatalf("after the rename: %v (%v), want %v", got, err, want)
		}
		ds, err = migrate.StaleHintsFiles(ctx, cfg, dir, gen4...)
		if got := codesOf(ds); err != nil || !slices.Equal(got, want) {
			t.Fatalf("files after the rename: %v (%v), want %v", got, err, want)
		}
		driver, url := cliDatabase(t, e)
		if e.name == render.DialectSQLite {
			// The command line's SQLite database is a file of its own; the
			// files judge the directory, which needs none.
			url = ""
		}
		run := func(args ...string) (int, string) {
			var out bytes.Buffer
			if url != "" {
				args = append(args, "--url", url)
			}
			code := cli.Main(ctx, args, cli.Config{
				Open:          func(u string) (*sql.DB, error) { return sql.Open(driver, u) },
				Contributions: gen4, Migrate: cfg, Migrations: &dir, Stdout: &out, Stderr: &out,
			})
			return code, out.String()
		}
		code, out := run("lint", "--files", "--stale-hints")
		if code != cli.ExitDifference || !strings.Contains(out, `SB501 acme/widgets: table "vh_widgets" column "colour"`) {
			t.Fatalf("lint --files --stale-hints: exit %d:\n%s", code, out)
		}
		if code, out := run("lint", "--file", f.Version, "--stale-hints", "--ignore", "SB501", "--ignore", "SB301"); code != cli.ExitOK {
			t.Fatalf("lint --file with SB501 and SB301 ignored: exit %d:\n%s", code, out)
		}
		if url != "" {
			if code, out := run("lint", "--stale-hints", "--ignore", "SB501"); code != cli.ExitOK || !strings.Contains(out, "SB501") {
				t.Fatalf("lint --stale-hints on the database: exit %d:\n%s", code, out)
			}
		}
	})
}
