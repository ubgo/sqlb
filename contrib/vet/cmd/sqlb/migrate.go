package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// sqlb migrate. The migration command line is the application's own
// binary, because the definitions it compares the database with are the
// application's Go code, which a binary built elsewhere cannot import
// (github.com/ubgo/sqlb/contrib/migrate/cli). What a tool installed on its
// own can do is write that binary: init scaffolds cmd/migrate/main.go, the
// ten lines that hand cli.Main the application's driver, contributions and
// migrate.Config. Every other migrate command runs there.

// scaffoldEngine is what init writes for one engine: the driver imported
// for its side effect and the name it registers, and the sqlb engine
// package whose Dialect the run uses.
type scaffoldEngine struct {
	driverImport, driverName string
	dialectImport, dialect   string
}

// scaffoldEngines is every engine init writes for, by its --engine name.
var scaffoldEngines = map[string]scaffoldEngine{
	"postgres": {driverImport: "github.com/jackc/pgx/v5/stdlib", driverName: "pgx", dialectImport: "github.com/ubgo/sqlb/pg", dialect: "pg.Dialect{}"},
	"mysql":    {driverImport: "github.com/go-sql-driver/mysql", driverName: "mysql", dialectImport: "github.com/ubgo/sqlb/mysql", dialect: "mysql.Dialect{}"},
	"sqlite":   {driverImport: "modernc.org/sqlite", driverName: "sqlite", dialectImport: "github.com/ubgo/sqlb/sqlite", dialect: "sqlite.Dialect{}"},
}

// engineNames is the --engine values, in order, for messages.
func engineNames() string {
	var names []string
	for n := range scaffoldEngines {
		names = append(names, n)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// scaffoldTemplate is cmd/migrate/main.go before the engine's names are
// put in and gofmt sorts the imports.
const scaffoldTemplate = `// Command migrate is this application's migration command line, run as
// go run ./cmd/migrate <command>: plan, sql, status, drift, apply, ledger
// split and ledger drop-source (help lists them). It is embedded with
// cli.Main, so it plans exactly as the application's start runs when both
// are given the same contributions and the same migrate.Config. Written by
// sqlb migrate init.
package main

import (
	"context"
	"database/sql"
	"os"

	_ "{{driverImport}}"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"{{dialectImport}}"
)

// contributions is every contribution the application's start passes to
// migrate.Auto. Return the start's own list rather than a copy of it.
func contributions() []migrate.Contribution {
	return nil
}

// config is the migrate.Config the start passes to migrate.Auto with them:
// the same Dialect, Ledger, Legacy and Extensions.
func config() migrate.Config {
	return migrate.Config{Dialect: {{dialect}}}
}

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:], cli.Config{
		Open:          func(url string) (*sql.DB, error) { return sql.Open("{{driverName}}", url) },
		Contributions: contributions(),
		Migrate:       config(),
	}))
}
`

// scaffold is cmd/migrate/main.go for engine, gofmt-formatted.
func scaffold(engine string) ([]byte, error) {
	e, ok := scaffoldEngines[engine]
	if !ok {
		return nil, fmt.Errorf("--engine is one of %s, not %q", engineNames(), engine)
	}
	src := strings.NewReplacer(
		"{{driverImport}}", e.driverImport, "{{driverName}}", e.driverName,
		"{{dialectImport}}", e.dialectImport, "{{dialect}}", e.dialect,
	).Replace(scaffoldTemplate)
	return format.Source([]byte(src))
}

// migrateUsage is what sqlb migrate help prints.
const migrateUsage = `usage: sqlb migrate init --engine postgres|mysql|sqlite [--dir cmd/migrate] [--force]

init writes <dir>/main.go, the application's migration command line, which
hands github.com/ubgo/sqlb/contrib/migrate/cli its driver, its contributions
and its migrate.Config. Fill in contributions and config with what the
application's start passes to migrate.Auto, then run it:

  go run ./cmd/migrate status
  go run ./cmd/migrate help

Every other migrate command (plan, sql, status, drift, apply, ledger split,
ledger drop-source) runs there, because only the application's own binary
can import its definitions.
`

// runMigrate is sqlb migrate with args, the words after "migrate", run in
// the directory wd; it returns the exit code: 0 written or help, 2 refused.
func runMigrate(args []string, wd string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, "sqlb migrate: no command given\n\n"+migrateUsage)
		return 2
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		_, _ = fmt.Fprint(stdout, migrateUsage)
		return 0
	case "init":
	default:
		_, _ = fmt.Fprintf(stderr, "sqlb migrate %s: runs in the application's own command line, which imports its definitions: go run ./cmd/migrate %s (sqlb migrate init writes it)\n", args[0], strings.Join(args, " "))
		return 2
	}
	path, err := initScaffold(args[1:], wd)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprint(stdout, migrateUsage)
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "sqlb migrate init: %v\n", err)
		return 2
	}
	rel, err := filepath.Rel(wd, path)
	if err != nil {
		rel = path
	}
	dir := filepath.ToSlash(filepath.Dir(rel))
	if !strings.HasPrefix(dir, "../") && !filepath.IsAbs(dir) {
		dir = "./" + dir
	}
	_, _ = fmt.Fprintf(stdout, "wrote %s\nfill in contributions and config with what the start passes to migrate.Auto, then: go run %s status\n", filepath.ToSlash(rel), dir)
	return 0
}

// initScaffold parses init's flags and writes the scaffold, returning the
// file written. It refuses a file already there unless --force, so a
// command line the application has filled in is never overwritten by
// mistake.
func initScaffold(args []string, wd string) (string, error) {
	fs := flag.NewFlagSet("sqlb migrate init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	engine := fs.String("engine", "", "")
	dir := fs.String("dir", filepath.Join("cmd", "migrate"), "")
	force := fs.Bool("force", false, "")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *engine == "" {
		return "", fmt.Errorf("--engine is required: one of %s", engineNames())
	}
	src, err := scaffold(*engine)
	if err != nil {
		return "", err
	}
	target := *dir
	if !filepath.IsAbs(target) {
		target = filepath.Join(wd, target)
	}
	path := filepath.Join(target, "main.go")
	if old, err := os.ReadFile(path); err == nil && !*force {
		if bytes.Equal(old, src) {
			return path, nil
		}
		return "", fmt.Errorf("%s is already there; --force replaces it", path)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, src, 0o644); err != nil {
		return "", err
	}
	return path, nil
}
