package enginetest

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/enginetest/versioneddir"
	"github.com/ubgo/sqlb/render"
)

// updateVersioned rewrites versioneddir from what Diff writes today.
var updateVersioned = flag.Bool("update-versioned", false, "rewrite versioneddir from what Diff and the generator write today")

// TestVersioned_GeneratedDirectory writes the ladder's six generations on
// Postgres as Diff and the generator would, and requires versioneddir, which
// the module compiles, to be exactly that: each file's bytes, index.go,
// migrations.sum, and the compiled Directory hashing to the same sum.
func TestVersioned_GeneratedDirectory(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()[render.DialectPostgres]
	cfg := ladderConfig(e, "vg")
	var dir migrate.Directory
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for gen := 1; gen <= 6; gen++ {
		f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "gen" + string(rune('0'+gen)), Now: at.Add(time.Duration(gen) * time.Hour)}, ladder(e, "vg", gen)...)
		if err != nil {
			t.Fatal(err)
		}
		dir = migrate.Directory{Engine: migrate.EnginePostgres, Files: append(dir.Files, f)}
	}
	want := map[string][]byte{"migrations.sum": dir.Sum()}
	idx, err := migrate.GenerateIndex(dir, "versioneddir")
	if err != nil {
		t.Fatal(err)
	}
	want["index.go"] = idx
	for _, f := range dir.Files {
		src, err := migrate.GenerateFile(f, "versioneddir")
		if err != nil {
			t.Fatal(err)
		}
		want[f.Version+"_"+f.Name+".go"] = src
	}
	if *updateVersioned {
		for name, b := range want {
			if err := os.WriteFile(filepath.Join("versioneddir", name), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Skip("versioneddir rewritten; run again without -update-versioned")
	}
	for name, b := range want {
		got, err := os.ReadFile(filepath.Join("versioneddir", name))
		if err != nil {
			t.Fatalf("%v (regenerate with -update-versioned)", err)
		}
		if !bytes.Equal(got, b) {
			t.Errorf("versioneddir/%s is not what the generator writes today (regenerate with -update-versioned):\n%s", name, b)
		}
	}
	if got := versioneddir.Directory.Sum(); !bytes.Equal(got, want["migrations.sum"]) {
		t.Fatalf("the compiled directory's sum:\n%s\nwant:\n%s", got, want["migrations.sum"])
	}
	if err := migrate.CheckFiles(ctx, cfg, versioneddir.Directory, want["migrations.sum"], ladder(e, "vg", 6)...); err != nil {
		t.Fatal(err)
	}
}
