package migrate_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Three rules about this package's own source, each a gate rather than a
// habit because breaking any of them compiles, passes the ordinary tests and
// fails only in production: a blocking lock call deadlocks a concurrent index
// build, a goroutine on the migration path races the pinned connection it
// shares, and an init runs work, or panics, in every program that imports the
// package. Each gate parses the package rather than grepping it, and fails
// closed when its scan finds nothing it knows to be there.

// packageSources parses every non-test Go file of this package.
func packageSources(t *testing.T) map[string]*ast.File {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	for _, must := range []string{"lock.go", "runner.go", "change.go", "ledger_txlock.go", "auto.go"} {
		if files[must] == nil {
			t.Fatalf("the scan did not find %s, so it is not scanning this package", must)
		}
	}
	return files
}

// blockingLock is a Postgres advisory lock function that waits inside its
// statement: pg_advisory_lock, pg_advisory_xact_lock and their _shared forms.
// The trying forms, pg_try_..., do not match.
var blockingLock = regexp.MustCompile(`\bpg_advisory_(xact_)?lock(_shared)?\b`)

// TestMigrate_NoBlockingLockCall fails on any string in the package's source
// that calls a blocking advisory lock. A statement blocked on a lock holds a
// snapshot for as long as it waits, and CREATE INDEX CONCURRENTLY waits for
// every older snapshot, so a process waiting for the migration key inside a
// statement, or inside an open transaction, deadlocks with another running a
// concurrent build under that key (40P01, reproduced on Postgres 17). Every
// wait is retryLock's series of single tries. Only string literals are read,
// because that is where SQL is, so prose about the old calls stays free.
func TestMigrate_NoBlockingLockCall(t *testing.T) {
	tries := map[string]bool{}
	for name, f := range packageSources(t) {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s: %s: %v", name, lit.Value, err)
			}
			if m := blockingLock.FindString(s); m != "" {
				t.Errorf("%s: %q calls %s, which waits inside a statement; try once and wait between tries with nothing held (retryLock)", name, s, m)
			}
			for _, try := range []string{"pg_try_advisory_lock", "pg_try_advisory_xact_lock"} {
				if strings.Contains(s, try) {
					tries[try] = true
				}
			}
			return true
		})
	}
	// Fail closed: the trying calls are known to be there, so a scan that did
	// not see them is reading something other than this package's SQL.
	for _, try := range []string{"pg_try_advisory_lock", "pg_try_advisory_xact_lock"} {
		if !tries[try] {
			t.Errorf("the scan found no %s, which lock.go uses: it is not reading the package's SQL", try)
		}
	}
}

// TestMigrate_CorePathStartsNoGoroutine fails on a go statement anywhere in
// the package's source, the change runner first among it. A run happens on
// one pinned connection, which database/sql does not let two goroutines use
// at once, and its order (lock, read, change, row, unlock) is the protocol;
// a goroutine on that path would race the connection or reorder the steps,
// and the race detector sees it only on a run that happens to interleave.
// Waiting is retryLock's sleep between tries, never a goroutine.
func TestMigrate_CorePathStartsNoGoroutine(t *testing.T) {
	funcs := 0
	for name, f := range packageSources(t) {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n.(type) {
			case *ast.FuncDecl:
				funcs++
			case *ast.GoStmt:
				t.Errorf("%s: a go statement; the migration path runs on one goroutine", name)
			}
			return true
		})
	}
	if funcs < 50 {
		t.Fatalf("the scan saw %d function declarations; it is not reading the package", funcs)
	}
}

// TestMigrate_NoInit fails on a func init in the package's source. Importing
// the migrator must do nothing: a library that hands over its table
// definitions imports it, and an init would run in every program that
// imports that library, whether or not it ever migrates.
func TestMigrate_NoInit(t *testing.T) {
	funcs := 0
	for name, f := range packageSources(t) {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			funcs++
			if fd.Recv == nil && fd.Name.Name == "init" {
				t.Errorf("%s: func init; importing the package must do nothing", name)
			}
		}
	}
	if funcs < 50 {
		t.Fatalf("the scan saw %d function declarations; it is not reading the package", funcs)
	}
}
