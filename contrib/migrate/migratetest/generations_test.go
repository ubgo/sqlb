package migratetest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/sqlite"
)

// The record Generations keeps, driven through the function it wraps so every
// outcome is an error value to compare, and through Generations itself to
// show the test sees each one. Every case starts from a record written by a
// first run, then moves one thing.

var (
	widgets  = sqlb.Table{Name: "widgets"}
	widgetID = sqlb.Col[int64](widgets, "id")
	color    = sqlb.Col[*string](widgets, "color")
	orders   = sqlb.Table{Name: "orders"}
	orderID  = sqlb.Col[int64](orders, "id")
)

// widgetsOwner is the widgets owner at gen on d, with the color column when
// withColor is set.
func widgetsOwner(d render.Dialect, gen int, withColor bool) migrate.Contribution {
	cols := []ddl.ColumnSpec{ddl.Column(widgetID)}
	if withColor {
		cols = append(cols, ddl.Column(color))
	}
	var t migrate.Table
	switch d.(type) {
	case pg.Dialect:
		t = pg.CreateTable(widgets).Columns(cols)
	default:
		t = sqlite.CreateTable(widgets).Columns(cols)
	}
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{t}}
}

// ordersOwner is the orders owner at generation 1 on Postgres.
func ordersOwner() migrate.Contribution {
	return migrate.Contribution{Owner: "acme/orders", Generation: 1, Tables: []migrate.Table{pg.CreateTable(orders).Column(ddl.Column(orderID))}}
}

// recordFile is a file path in a fresh directory, holding the record of
// widgets at generation 1 and orders, both on Postgres, written by a run
// with the update variable set.
func recordFile(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "testdata", "generations.txt")
	if wrote, err := generations(file, pg.Dialect{}, true, []migrate.Contribution{widgetsOwner(pg.Dialect{}, 1, false), ordersOwner()}); err != nil || !wrote {
		t.Fatalf("the first record: wrote %v, %v", wrote, err)
	}
	return file
}

// contents is file's text.
func contents(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// checksum is c's state checksum on d.
func checksum(t *testing.T, c migrate.Contribution, d render.Dialect) string {
	t.Helper()
	sum, err := c.StateChecksum(d)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// TestGenerations_WritesTheRecordOnlyWhenAskedTo writes a record from
// nothing: without the variable the run fails, lists the lines it expected,
// and writes nothing; with it the file holds a header and one sorted line per
// owner, and a run after it passes.
func TestGenerations_WritesTheRecordOnlyWhenAskedTo(t *testing.T) {
	file := filepath.Join(t.TempDir(), "testdata", "generations.txt")
	cs := []migrate.Contribution{widgetsOwner(pg.Dialect{}, 1, false), ordersOwner()}
	wantLines := []string{
		fmt.Sprintf(`"acme/orders" postgres 1 %s`, checksum(t, cs[1], pg.Dialect{})),
		fmt.Sprintf(`"acme/widgets" postgres 1 %s`, checksum(t, cs[0], pg.Dialect{})),
	}
	wrote, err := generations(file, pg.Dialect{}, false, cs)
	if wrote || err == nil {
		t.Fatalf("no record and no variable: wrote %v, %v", wrote, err)
	}
	for _, part := range []string{"SQLB_UPDATE_GENERATIONS=1", "expected:\n  " + wantLines[0] + "\n  " + wantLines[1], "the file records:\n  (none)"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the failure does not say %q:\n%s", part, err)
		}
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a run without the variable wrote the file: %v", err)
	}
	if wrote, err := generations(file, pg.Dialect{}, true, cs); !wrote || err != nil {
		t.Fatalf("with the variable: wrote %v, %v", wrote, err)
	}
	if got, want := contents(t, file), fileHeader+wantLines[0]+"\n"+wantLines[1]+"\n"; got != want {
		t.Fatalf("the record is\n%s\nwant\n%s", got, want)
	}
	for _, update := range []bool{false, true} {
		if wrote, err := generations(file, pg.Dialect{}, update, cs); wrote || err != nil {
			t.Fatalf("a current record, update %v: wrote %v, %v", update, wrote, err)
		}
	}
}

// TestGenerations_AChangedStateNeedsARaisedGeneration is the rule itself: a
// column added under the recorded generation fails, names the owner and the
// fix, and is not recorded even with the variable set; raised, it is a stale
// record, written only with the variable.
func TestGenerations_AChangedStateNeedsARaisedGeneration(t *testing.T) {
	file := recordFile(t)
	before := contents(t, file)
	for _, update := range []bool{false, true} {
		wrote, err := generations(file, pg.Dialect{}, update, []migrate.Contribution{widgetsOwner(pg.Dialect{}, 1, true), ordersOwner()})
		if wrote || err == nil || !strings.Contains(err.Error(), "acme/widgets: its state on postgres changed under generation 1; raise its Generation") {
			t.Fatalf("a changed state under generation 1, update %v: wrote %v, %v", update, wrote, err)
		}
		if contents(t, file) != before {
			t.Fatalf("update %v: a changed state under one generation was recorded", update)
		}
	}
	raised := []migrate.Contribution{widgetsOwner(pg.Dialect{}, 2, true), ordersOwner()}
	wrote, err := generations(file, pg.Dialect{}, false, raised)
	if wrote || err == nil {
		t.Fatalf("a raised generation, no variable: wrote %v, %v", wrote, err)
	}
	newLine := fmt.Sprintf(`"acme/widgets" postgres 2 %s`, checksum(t, raised[0], pg.Dialect{}))
	oldLine := fmt.Sprintf(`"acme/widgets" postgres 1 %s`, checksum(t, widgetsOwner(pg.Dialect{}, 1, false), pg.Dialect{}))
	for _, part := range []string{"does not record", newLine, oldLine} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the stale failure does not say %q:\n%s", part, err)
		}
	}
	if wrote, err := generations(file, pg.Dialect{}, true, raised); !wrote || err != nil {
		t.Fatalf("a raised generation with the variable: wrote %v, %v", wrote, err)
	}
	if !strings.Contains(contents(t, file), newLine+"\n") {
		t.Fatalf("the record does not hold %s:\n%s", newLine, contents(t, file))
	}
	// The same state under a raised generation is recorded too: the record
	// is the generation as well as the state.
	same := []migrate.Contribution{widgetsOwner(pg.Dialect{}, 3, true), ordersOwner()}
	if wrote, err := generations(file, pg.Dialect{}, false, same); wrote || err == nil {
		t.Fatalf("a raised generation with the same state: wrote %v, %v", wrote, err)
	}
}

// TestGenerations_AStatementNeedsARaisedGeneration pins that statements are
// part of the state the record holds: a Once added under the recorded
// generation fails like a changed table.
func TestGenerations_AStatementNeedsARaisedGeneration(t *testing.T) {
	file := recordFile(t)
	widgets := widgetsOwner(pg.Dialect{}, 1, false)
	widgets.Statements = []migrate.Statement{migrate.Once("seed_widgets", migrate.Raw(migrate.EnginePostgres, "INSERT INTO widgets (id) VALUES (1)"))}
	wrote, err := generations(file, pg.Dialect{}, true, []migrate.Contribution{widgets, ordersOwner()})
	if wrote || err == nil || !strings.Contains(err.Error(), "acme/widgets: its state on postgres changed under generation 1") {
		t.Fatalf("a statement added under generation 1: wrote %v, %v", wrote, err)
	}
}

// TestGenerations_AGenerationNeverGoesDown fails a lowered generation with or
// without the variable, whether or not the state changed.
func TestGenerations_AGenerationNeverGoesDown(t *testing.T) {
	file := filepath.Join(t.TempDir(), "generations.txt")
	if _, err := generations(file, pg.Dialect{}, true, []migrate.Contribution{widgetsOwner(pg.Dialect{}, 3, false)}); err != nil {
		t.Fatal(err)
	}
	before := contents(t, file)
	for _, withColor := range []bool{false, true} {
		for _, update := range []bool{false, true} {
			wrote, err := generations(file, pg.Dialect{}, update, []migrate.Contribution{widgetsOwner(pg.Dialect{}, 2, withColor)})
			if wrote || err == nil || !strings.Contains(err.Error(), "acme/widgets: generation 2 is lower than the recorded 3") {
				t.Fatalf("color %v, update %v: wrote %v, %v", withColor, update, wrote, err)
			}
		}
	}
	if contents(t, file) != before {
		t.Fatal("a lowered generation was recorded")
	}
}

// TestGenerations_EachEngineKeepsItsOwnLines records the same owner on two
// engines in one file: writing one engine's lines leaves the other's alone,
// and a state that differs per engine fails on neither.
func TestGenerations_EachEngineKeepsItsOwnLines(t *testing.T) {
	file := recordFile(t)
	lite := []migrate.Contribution{widgetsOwner(sqlite.Dialect{}, 1, false)}
	if wrote, err := generations(file, sqlite.Dialect{}, false, lite); wrote || err == nil || !strings.Contains(err.Error(), "does not record the generations on sqlite") {
		t.Fatalf("a new engine, no variable: wrote %v, %v", wrote, err)
	}
	if wrote, err := generations(file, sqlite.Dialect{}, true, lite); !wrote || err != nil {
		t.Fatalf("a new engine with the variable: wrote %v, %v", wrote, err)
	}
	got := contents(t, file)
	for _, line := range []string{
		fmt.Sprintf(`"acme/orders" postgres 1 %s`, checksum(t, ordersOwner(), pg.Dialect{})),
		fmt.Sprintf(`"acme/widgets" postgres 1 %s`, checksum(t, widgetsOwner(pg.Dialect{}, 1, false), pg.Dialect{})),
		fmt.Sprintf(`"acme/widgets" sqlite 1 %s`, checksum(t, lite[0], sqlite.Dialect{})),
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("the record does not hold %s:\n%s", line, got)
		}
	}
	if _, err := generations(file, pg.Dialect{}, false, []migrate.Contribution{widgetsOwner(pg.Dialect{}, 1, false), ordersOwner()}); err != nil {
		t.Fatalf("Postgres after SQLite was recorded: %v", err)
	}
	if _, err := generations(file, sqlite.Dialect{}, false, lite); err != nil {
		t.Fatalf("SQLite again: %v", err)
	}
}

// TestGenerations_AnOwnerNoLongerContributedIsStale drops an owner: its line
// makes the record stale, and a rewrite removes it.
func TestGenerations_AnOwnerNoLongerContributedIsStale(t *testing.T) {
	file := recordFile(t)
	only := []migrate.Contribution{widgetsOwner(pg.Dialect{}, 1, false)}
	if wrote, err := generations(file, pg.Dialect{}, false, only); wrote || err == nil || !strings.Contains(err.Error(), `"acme/orders" postgres 1`) {
		t.Fatalf("an owner dropped, no variable: wrote %v, %v", wrote, err)
	}
	if wrote, err := generations(file, pg.Dialect{}, true, only); !wrote || err != nil {
		t.Fatalf("an owner dropped with the variable: wrote %v, %v", wrote, err)
	}
	if strings.Contains(contents(t, file), "acme/orders") {
		t.Fatal("the dropped owner is still recorded")
	}
}

// TestGenerations_Refusals is every input that has no record.
func TestGenerations_Refusals(t *testing.T) {
	dir := t.TempDir()
	malformed := filepath.Join(dir, "malformed.txt")
	twice := filepath.Join(dir, "twice.txt")
	if err := os.WriteFile(malformed, []byte("# a comment\n\nacme/widgets postgres 1 d1:x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(twice, []byte("\"acme/widgets\" postgres 1 d1:x\n\"acme/widgets\" postgres 2 d1:y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "good.txt")
	w := widgetsOwner(pg.Dialect{}, 1, false)
	noOwner, zero, nilTable := w, w, w
	noOwner.Owner = ""
	zero.Generation = 0
	nilTable.Tables = []migrate.Table{nil}
	cases := []struct {
		name string
		file string
		d    render.Dialect
		cs   []migrate.Contribution
		says string
	}{
		{"a dialect naming no engine", good, unnamed{}, []migrate.Contribution{w}, "does not name its engine"},
		{"no owner", good, pg.Dialect{}, []migrate.Contribution{noOwner}, "contribution 0 has no owner"},
		{"an owner twice", good, pg.Dialect{}, []migrate.Contribution{w, w}, "acme/widgets is contributed twice"},
		{"generation zero", good, pg.Dialect{}, []migrate.Contribution{zero}, "acme/widgets has generation 0; a generation is 1 or more"},
		{"a nil table", good, pg.Dialect{}, []migrate.Contribution{nilTable}, "nil"},
		{"an unquoted owner", malformed, pg.Dialect{}, []migrate.Contribution{w}, "malformed.txt:3: not a record"},
		{"a line twice", twice, pg.Dialect{}, []migrate.Contribution{w}, "twice.txt:2: acme/widgets on postgres is recorded twice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, update := range []bool{false, true} {
				wrote, err := generations(tc.file, tc.d, update, tc.cs)
				if wrote || err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Fatalf("update %v: wrote %v, %v; want it to say %q", update, wrote, err, tc.says)
				}
			}
			if _, err := os.Stat(good); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("a refused run wrote a record")
			}
		})
	}
}

// TestParse_ReadsWhatLineWrites round-trips a record whose owner needs
// quoting.
func TestParse_ReadsWhatLineWrites(t *testing.T) {
	r := record{owner: "acme/widgets@tenant b", engine: "postgres", generation: 12, checksum: "d1:ab"}
	got, err := parse(r.line())
	if err != nil || got != r {
		t.Fatalf("parse(%q) = %+v, %v", r.line(), got, err)
	}
	for _, bad := range []string{`"acme" postgres`, `"acme" postgres x d1:a`, `"acme" postgres 1 d1:a extra`, `"acme postgres 1 d1:a`} {
		if _, err := parse(bad); !errors.Is(err, errMalformed) {
			t.Errorf("parse(%q) = %v, want errMalformed", bad, err)
		}
	}
}

// unnamed is a dialect that does not name its engine.
type unnamed struct{ render.Dialect }

// recorder is a testing.TB that keeps what Generations reports.
type recorder struct {
	testing.TB
	errs, logs []string
}

func (r *recorder) Helper()           {}
func (r *recorder) Error(args ...any) { r.errs = append(r.errs, fmt.Sprint(args...)) }
func (r *recorder) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

// TestGenerations_ReportsThroughTheTest drives the exported helper: a stale
// record is a test error, SQLB_UPDATE_GENERATIONS=1 writes it and logs where,
// and a changed state under one generation is an error even with it set.
func TestGenerations_ReportsThroughTheTest(t *testing.T) {
	file := filepath.Join(t.TempDir(), "generations.txt")
	w := widgetsOwner(pg.Dialect{}, 1, false)

	t.Setenv(updateEnv, "")
	r := &recorder{TB: t}
	Generations(r, file, pg.Dialect{}, w)
	if len(r.errs) != 1 || !strings.Contains(r.errs[0], "does not record") || len(r.logs) != 0 {
		t.Fatalf("no record: errors %q, logs %q", r.errs, r.logs)
	}

	t.Setenv(updateEnv, "1")
	r = &recorder{TB: t}
	Generations(r, file, pg.Dialect{}, w)
	if len(r.errs) != 0 || len(r.logs) != 1 || !strings.Contains(r.logs[0], "wrote "+file) {
		t.Fatalf("with the variable: errors %q, logs %q", r.errs, r.logs)
	}

	r = &recorder{TB: t}
	Generations(r, file, pg.Dialect{}, widgetsOwner(pg.Dialect{}, 1, true))
	if len(r.errs) != 1 || !strings.Contains(r.errs[0], "raise its Generation") {
		t.Fatalf("a changed state with the variable: errors %q", r.errs)
	}

	t.Setenv(updateEnv, "")
	r = &recorder{TB: t}
	Generations(r, file, pg.Dialect{}, w)
	if len(r.errs) != 0 || len(r.logs) != 0 {
		t.Fatalf("a current record: errors %q, logs %q", r.errs, r.logs)
	}
}
