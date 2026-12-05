package enginetest

import (
	"bytes"
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// The command line an application embeds, run against each engine as the
// application would run it: its own binary, its driver's opener, its
// contributions and its migrate.Config. Each engine's whole session, every
// command with its exit code and output, is one golden transcript, so a
// change to any command's output is read as a diff.

// updateCLI rewrites the transcripts in testdata/cli.
var updateCLI = flag.Bool("update-cli", false, "rewrite testdata/cli/*.golden from this run")

// cliDatabase is where an engine's command line connects: the driver name
// and the URL, the same database freshAutoDB gives the test.
func cliDatabase(t *testing.T, e autoEngine) (driver, url string) {
	t.Helper()
	switch e.name {
	case render.DialectSQLite:
		return "sqlite", filepath.Join(t.TempDir(), "cli.db") + "?_pragma=foreign_keys(1)"
	case render.DialectPostgres:
		return "pgx", os.Getenv("SQLB_PG_DSN")
	default:
		return "mysql", os.Getenv("SQLB_MYSQL_DSN")
	}
}

// session is one engine's command line: an application with a release's
// contributions, run command by command, its transcript kept.
type session struct {
	t      *testing.T
	driver string
	url    string
	cfg    migrate.Config
	cs     []migrate.Contribution
	log    strings.Builder
}

// run is `migrate args...` against the session's database, as the
// application's binary runs it; the URL is passed as --url and left out of
// the transcript. It returns the exit code.
func (s *session) run(args ...string) int {
	s.t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), append(args, "--url", s.url), cli.Config{
		Open:          func(url string) (*sql.DB, error) { return sql.Open(s.driver, url) },
		Contributions: s.cs,
		Migrate:       s.cfg,
		Stdout:        &stdout, Stderr: &stderr,
	})
	fmt.Fprintf(&s.log, "$ migrate %s\nexit %d\n%s", strings.Join(args, " "), code, stdout.String())
	for _, line := range strings.SplitAfter(stderr.String(), "\n") {
		if line != "" {
			s.log.WriteString("stderr: " + line)
		}
	}
	s.log.WriteString("\n")
	return code
}

// expect runs args and requires exit code want.
func (s *session) expect(want int, args ...string) {
	s.t.Helper()
	if got := s.run(args...); got != want {
		s.t.Errorf("migrate %s: exit %d, want %d", strings.Join(args, " "), got, want)
	}
}

// note writes a line of the test's own into the transcript: what changed
// between commands.
func (s *session) note(format string, args ...any) {
	fmt.Fprintf(&s.log, "# "+format+"\n\n", args...)
}

// TestCLI_EveryCommandOnEveryEngine is an application's whole life on the
// command line: a fresh database planned, checked and applied, the next
// release's column added, a refused release, an undeclared column found by
// drift, and every command's text and JSON on the way, each with the exit
// code it returns. SQLite always; Postgres and MySQL with their DSN.
func TestCLI_EveryCommandOnEveryEngine(t *testing.T) {
	const p = "cli"
	eachAutoEngine(t, p, func(t *testing.T, e autoEngine, db *sql.DB) {
		driver, url := cliDatabase(t, e)
		if e.name == render.DialectSQLite {
			db = openURL(t, driver, url)
		}
		s := &session{t: t, driver: driver, url: url, cfg: autoConfig(e, p), cs: []migrate.Contribution{widgetsAt(e, p, 1), ordersAt(e, p)}}

		s.note("a fresh database, release 1")
		s.expect(cli.ExitOK, "status")
		s.expect(cli.ExitDifference, "status", "--strict")
		s.expect(cli.ExitOK, "plan")
		s.expect(cli.ExitOK, "plan", "--format", "json")
		s.expect(cli.ExitOK, "sql", "--owner", "acme/widgets")
		s.expect(cli.ExitDifference, "drift")
		s.expect(cli.ExitOK, "apply")

		s.note("release 1 applied")
		s.expect(cli.ExitOK, "status", "--strict", "--format", "json")
		s.expect(cli.ExitOK, "drift")
		s.expect(cli.ExitOK, "plan", "--owner", "acme/orders")
		s.expect(cli.ExitOK, "apply")

		s.note("release 2 adds widgets.color")
		s.cs = []migrate.Contribution{widgetsAt(e, p, 2, colorColumn(p)), ordersAt(e, p)}
		s.expect(cli.ExitDifference, "status", "--strict", "--owner", "acme/widgets")
		s.expect(cli.ExitOK, "sql")
		s.expect(cli.ExitOK, "apply", "--format", "json")
		s.expect(cli.ExitOK, "status")

		s.note("a column no definition declares, added by hand")
		q := e.d.QuoteIdent
		if _, err := db.Exec("ALTER TABLE " + q(p+"_widgets") + " ADD COLUMN " + q("legacy_note") + " text NULL"); err != nil {
			t.Fatal(err)
		}
		s.expect(cli.ExitDifference, "drift")
		s.expect(cli.ExitDifference, "drift", "--format", "json")

		s.note("release 3 adds widgets.sku NOT NULL with no default, which is refused")
		sku := ddl.Column(sqlb.Col[string](widgetsT(p), "sku"))
		s.cs = []migrate.Contribution{widgetsAt(e, p, 3, colorColumn(p), sku), ordersAt(e, p)}
		s.expect(cli.ExitRefused, "plan")
		s.expect(cli.ExitRefused, "status", "--strict")
		s.expect(cli.ExitRefused, "drift")
		s.expect(cli.ExitRefused, "apply")

		golden(t, filepath.Join("testdata", "cli", e.name+".golden"), s.log.String())
	})
}

// TestCLI_LockedIsExitLocked holds the migration lock from another
// connection, as a second release job would, and runs apply with a
// --lock-wait that tries once: exit 3, nothing applied, and the same apply
// once the lock is let go is exit 0. On Postgres, whose default lock is
// taken in each change's transaction.
func TestCLI_LockedIsExitLocked(t *testing.T) {
	const p = "clilock"
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, p)
	driver, url := cliDatabase(t, e)
	s := &session{t: t, driver: driver, url: url, cfg: autoConfig(e, p), cs: []migrate.Contribution{widgetsAt(e, p, 1)}}

	ctx := context.Background()
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", migrate.AdvisoryKey(p+"_ledger")); err != nil {
		t.Fatal(err)
	}
	s.expect(cli.ExitLocked, "apply", "--lock-wait", "-1ns")
	if tableExists(t, e, db, p+"_widgets") {
		t.Error("a locked apply created the table")
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	s.expect(cli.ExitOK, "apply", "--lock-wait", "-1ns")
	if !tableExists(t, e, db, p+"_widgets") {
		t.Error("the apply after the lock was let go created nothing")
	}
	if !strings.Contains(s.log.String(), "another process holds the migration lock") {
		t.Errorf("the locked apply did not say why:\n%s", s.log.String())
	}
}

// openURL opens driver's url for the test, closed when it ends.
func openURL(t *testing.T, driver, url string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// golden compares got with the file at path, and rewrites the file first
// under -update-cli.
func golden(t *testing.T, path, got string) {
	t.Helper()
	if *updateCLI {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update-cli to create it)", err)
	}
	if got != string(want) {
		t.Errorf("the transcript differs from %s; run with -update-cli and read the diff.\n--- got\n%s", path, got)
	}
}
