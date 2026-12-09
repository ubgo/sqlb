package migrate

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/pg"
)

// TestLintFiles_ReadsTheLedgerTheFileMeets: widgets' second file retires its
// color under the generation its first file already recorded, so its drop is
// SB102, SB301 and SB302, the last read from the state the first file folds
// to; the first file alone raises nothing. A version the directory lacks
// and Config.Legacy are refused.
func TestLintFiles_ReadsTheLedgerTheFileMeets(t *testing.T) {
	ctx := context.Background()
	d := pg.Dialect{}
	cfg := Config{Dialect: d, AllowDrop: true}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	first, err := Diff(ctx, cfg, Directory{}, DiffOptions{Name: "initial", Now: at}, versionedWidgets(d, 2))
	if err != nil {
		t.Fatal(err)
	}
	dir := Directory{Engine: EnginePostgres, Files: []File{first}}
	retired := versionedWidgets(d, 1)
	retired.Generation = 2
	retired.Retired = []Retirement{RetireColumn(sqlb.Table{Name: "widgets"}, "color")}
	second, err := Diff(ctx, cfg, dir, DiffOptions{Name: "drop_color", Now: at.Add(time.Hour)}, retired)
	if err != nil {
		t.Fatal(err)
	}
	dir.Files = append(dir.Files, second)
	ds, err := LintFiles(ctx, cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	var codes []LintCode
	for _, dg := range ds {
		codes = append(codes, dg.Code)
	}
	if want := []LintCode{LintDropColumn, LintOlderRefused, LintGenerationNotRaised}; !slices.Equal(codes, want) {
		t.Fatalf("codes %v, want %v", codes, want)
	}
	if ds, err := LintFiles(ctx, cfg, dir, first.Version); err != nil || len(ds) != 0 {
		t.Fatalf("the first file: %v (%v)", ds, err)
	}
	if _, err := LintFiles(ctx, cfg, dir, "19990101000000"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown version: %v", err)
	}
	legacy := cfg
	legacy.Legacy = []LegacyLedger{{Owner: "acme/widgets"}}
	if _, err := LintFiles(ctx, legacy, dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Config.Legacy: %v", err)
	}
}

// TestHintStale_OnlyWhenTheOldNameIsGone judges table and column hints
// against catalogues: stale with the declared name alone, not with both
// names (the rename has not run, or ran beside a table remade by hand), not
// with the old name alone.
func TestHintStale_OnlyWhenTheOldNameIsGone(t *testing.T) {
	table := func(name string, cols ...string) catalog.Table {
		lt := catalog.Table{Schema: "public", Name: name}
		for _, c := range cols {
			lt.Columns = append(lt.Columns, catalog.Column{Name: c})
		}
		return lt
	}
	snap := func(ts ...catalog.Table) catalog.Snapshot {
		s := catalog.Snapshot{DefaultSchema: "public", Tables: map[string]catalog.Table{}}
		for _, lt := range ts {
			s.Tables[lt.Name] = lt
		}
		return s
	}
	for _, c := range []struct {
		name string
		live catalog.Snapshot
		path string
		old  []string
		want bool
	}{
		{"table renamed", snap(table("memos")), `table "memos"`, []string{"notes"}, true},
		{"table under both names", snap(table("memos"), table("notes")), `table "memos"`, []string{"notes"}, false},
		{"table not renamed yet", snap(table("notes")), `table "memos"`, []string{"notes"}, false},
		{"column renamed", snap(table("w", "colour")), `table "w" column "colour"`, []string{"color"}, true},
		{"column under both names", snap(table("w", "colour", "color")), `table "w" column "colour"`, []string{"color"}, false},
		{"column not renamed yet", snap(table("w", "color")), `table "w" column "colour"`, []string{"color"}, false},
		{"column under neither name", snap(table("w", "other")), `table "w" column "colour"`, []string{"color"}, false},
		{"table under neither name", snap(table("other")), `table "memos"`, []string{"notes"}, false},
	} {
		got, err := hintStale(c.live, c.path, c.old)
		if err != nil || got != c.want {
			t.Errorf("%s: %v (%v), want %v", c.name, got, err, c.want)
		}
	}
}
