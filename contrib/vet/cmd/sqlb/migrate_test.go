package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestScaffold_IsTheCompiledCopy holds init's output for every engine to the
// copy contrib/migrate/enginetest/scaffold/<engine>/main.go keeps, byte for
// byte. That module builds the copy against contrib/migrate/cli, so a cli
// change that breaks the scaffold fails its build, and a template change
// made without the copy fails here. This module cannot import contrib/migrate
// itself: no contrib module depends on a sibling. The copies are rewritten
// with: sqlb migrate init --engine <engine> --dir
// contrib/migrate/enginetest/scaffold/<engine> --force.
func TestScaffold_IsTheCompiledCopy(t *testing.T) {
	if len(scaffoldEngines) != 3 {
		t.Fatalf("init writes for %d engines; every one needs its compiled copy here", len(scaffoldEngines))
	}
	for engine := range scaffoldEngines {
		t.Run(engine, func(t *testing.T) {
			got, err := scaffold(engine)
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join("..", "..", "..", "migrate", "enginetest", "scaffold", engine, "main.go"))
			if err != nil {
				t.Fatalf("the compiled copy is missing, so nothing builds the scaffold: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("init writes for %s:\n%s\nthe compiled copy is:\n%s", engine, got, want)
			}
		})
	}
}

// TestMigrateInit writes the scaffold where --dir says, prints the next
// step, writes the same file again without complaint, refuses another file
// there without --force and replaces it with it.
func TestMigrateInit(t *testing.T) {
	wd := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := runMigrate([]string{"init", "--engine", "postgres"}, wd, &stdout, &stderr); code != 0 || stderr.Len() > 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if want := "wrote cmd/migrate/main.go\nfill in contributions and config with what the start passes to migrate.Auto, then: go run ./cmd/migrate status\n"; stdout.String() != want {
		t.Errorf("printed %q, want %q", stdout.String(), want)
	}
	path := filepath.Join(wd, "cmd", "migrate", "main.go")
	written, err := os.ReadFile(path)
	if want, _ := scaffold("postgres"); err != nil || !bytes.Equal(written, want) {
		t.Fatalf("the file: %v\n%s", err, written)
	}
	if code := runMigrate([]string{"init", "--engine", "postgres"}, wd, &stdout, &stderr); code != 0 {
		t.Fatalf("the same file again: exit %d, stderr %q", code, stderr.String())
	}
	if err := os.WriteFile(path, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := runMigrate([]string{"init", "--engine", "sqlite"}, wd, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "is already there; --force replaces it") {
		t.Fatalf("over a file of the application's: exit %d, stderr %q", code, stderr.String())
	}
	if kept, _ := os.ReadFile(path); string(kept) != "package main\n" {
		t.Fatalf("the application's file was changed: %q", kept)
	}
	if code := runMigrate([]string{"init", "--engine", "sqlite", "--force"}, wd, &stdout, &stderr); code != 0 {
		t.Fatalf("--force: exit %d", code)
	}
	if replaced, _ := os.ReadFile(path); !bytes.Contains(replaced, []byte(`sql.Open("sqlite", url)`)) {
		t.Fatalf("--force did not replace it:\n%s", replaced)
	}
	stdout.Reset()
	if code := runMigrate([]string{"init", "--engine", "mysql", "--dir", "tools/migrate"}, wd, &stdout, &stderr); code != 0 || !strings.HasPrefix(stdout.String(), "wrote tools/migrate/main.go\n") {
		t.Fatalf("--dir: exit %d, printed %q", code, stdout.String())
	}
}

// TestMigrate_RefusesWhatItCannotRun is every migrate command line it does
// not run: exit 2, the reason on stderr, nothing written. A command the
// application's binary runs points there.
func TestMigrate_RefusesWhatItCannotRun(t *testing.T) {
	for _, c := range []struct {
		args []string
		says string
	}{
		{nil, "sqlb migrate: no command given"},
		{[]string{"apply", "--url", "x"}, "sqlb migrate apply: runs in the application's own command line, which imports its definitions: go run ./cmd/migrate apply --url x"},
		{[]string{"ledger", "split"}, "go run ./cmd/migrate ledger split"},
		{[]string{"init"}, "sqlb migrate init: --engine is required: one of mysql, postgres, sqlite"},
		{[]string{"init", "--engine", "oracle"}, `sqlb migrate init: --engine is one of mysql, postgres, sqlite, not "oracle"`},
		{[]string{"init", "--engine", "postgres", "extra"}, `sqlb migrate init: unexpected argument "extra"`},
		{[]string{"init", "--verbose"}, "sqlb migrate init: flag provided but not defined: -verbose"},
	} {
		wd := t.TempDir()
		var stdout, stderr bytes.Buffer
		if code := runMigrate(c.args, wd, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), c.says) || stdout.Len() > 0 {
			t.Errorf("%q: exit %d, stdout %q, stderr %q, want it to say %q", c.args, code, stdout.String(), stderr.String(), c.says)
		}
		if entries, _ := os.ReadDir(wd); len(entries) > 0 {
			t.Errorf("%q wrote %v", c.args, entries)
		}
	}
	for _, args := range [][]string{{"help"}, {"--help"}, {"init", "-h"}} {
		var stdout, stderr bytes.Buffer
		if code := runMigrate(args, t.TempDir(), &stdout, &stderr); code != 0 || stdout.String() != migrateUsage {
			t.Errorf("%q: exit %d, stdout %q", args, code, stdout.String())
		}
	}
}
