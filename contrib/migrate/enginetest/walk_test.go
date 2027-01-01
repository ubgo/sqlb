package enginetest

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// The walk: everything an engine's own catalogue says of an index, a column or
// a constraint is compared by a plan, or is named here with why it is not
// (issue #37). The properties are the columns of the running server's catalogue
// tables, read from the server, so one a new version adds fails the walk until
// it has a case or a reason. A property is compared when a case changes it
// under one name: two databases made by the two definitions differ in it, and
// Auto, and files, take the one to the other, which the next start leaves
// alone. Every property, compared or not, is as the definition makes it at the
// end of each case, the ignored ones aside.

// walkPrefix is the prefix of the walk's tables.
const walkPrefix = "wlk"

// walkTables are the tables a case declares: w is prefix_widgets, and n
// prefix_notes, which every case declares the same.
type walkTables func(w sqlb.Table) migrate.Table

// walkCase is one change of a table under the same names.
type walkCase struct {
	from, to walkTables
	// told is what the release is told of a change no plan makes, empty for
	// one a plan makes: Diff refuses it, and Auto refuses it or reports it
	// and leaves the database as it is.
	told string
	// spoils is run by hand on a database of from in place of a second
	// release, and Auto takes it back, or reports it when told is set.
	spoils string
	// keeps is what Auto reports of a database of from, when an older
	// release, which recorded no settings, passed over that to no longer
	// states one: nothing says any more that a definition ever did.
	keeps string
}

// walkFacts is what a server's catalogue says of the walk's tables: for each
// property, its value for each object that has it.
type walkFacts map[string]map[string]string

// add adds one value.
func (f walkFacts) add(property, object, value string) {
	if f[property] == nil {
		f[property] = map[string]string{}
	}
	f[property][object] = value
}

// walkEngine is how the walk runs on one engine.
type walkEngine struct {
	e     autoEngine
	notes migrate.Table
	facts func(t *testing.T, db *sql.DB) walkFacts
	cases map[string]walkCase
	// ignored are the properties no plan compares, each with why.
	ignored map[string]string
}

// at is the release of generation gen declaring tb.
func (x walkEngine) at(gen int, tb walkTables) []migrate.Contribution {
	return []migrate.Contribution{{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{x.notes, tb(widgetsT(walkPrefix))}}}
}

// config is the walk's Config.
func (x walkEngine) config() migrate.Config {
	cfg := autoConfig(x.e, walkPrefix)
	cfg.AllowDrop, cfg.AllowTypeChange = true, true
	return cfg
}

// made is the facts of a database x makes of tb alone.
func (x walkEngine) made(t *testing.T, tb walkTables) walkFacts {
	t.Helper()
	db := freshAutoDB(t, x.e, walkPrefix)
	if _, err := migrate.Auto(t.Context(), db, x.config(), x.at(1, tb)...); err != nil {
		t.Fatal(err)
	}
	return x.facts(t, db)
}

// compared is the properties a and b differ in for an object both have.
func (x walkEngine) compared(a, b walkFacts) []string {
	var out []string
	for p, objects := range a {
		if _, ok := x.ignored[p]; ok {
			continue
		}
		for o, v := range objects {
			if w, ok := b[p][o]; ok && w != v {
				out = append(out, p)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// same requires got to be want in every property compared.
func (x walkEngine) same(t *testing.T, when string, got, want walkFacts) {
	t.Helper()
	for p := range want {
		if _, ok := x.ignored[p]; !ok && !maps.Equal(got[p], want[p]) {
			t.Errorf("%s: %s is %q, want %q", when, p, got[p], want[p])
		}
	}
}

// requireTold requires a start of a release whose change no plan makes to say so.
func (c walkCase) requireTold(t *testing.T, res migrate.Result, err error) {
	t.Helper()
	said := ""
	switch {
	case errors.Is(err, migrate.ErrRefused):
		said = err.Error()
	case err != nil:
		t.Fatal(err)
	case len(res.Applied) != 0:
		t.Errorf("Auto applied %s", res.Applied.Text())
	}
	said += fmt.Sprint(res.Findings)
	if !strings.Contains(said, c.told) {
		t.Errorf("Auto does not say %q: %s", c.told, said)
	}
}

// walk runs every case of x and requires every property the server has to be
// compared by one of them or ignored with a reason.
func (x walkEngine) walk(t *testing.T) {
	x.e.open(t)
	cfg, by, seen := x.config(), map[string][]string{}, map[string]bool{}
	all := true
	for _, name := range slices.Sorted(maps.Keys(x.cases)) {
		c := x.cases[name]
		ran := false
		t.Run(name, func(t *testing.T) {
			ran = true
			from := x.made(t, c.from)
			for p := range from {
				seen[p] = true
			}
			if c.spoils != "" {
				db := freshAutoDB(t, x.e, walkPrefix)
				if _, err := migrate.Auto(t.Context(), db, cfg, x.at(1, c.from)...); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, c.spoils)
				spoiled := x.facts(t, db)
				for _, p := range x.compared(from, spoiled) {
					by[p] = append(by[p], name)
				}
				if c.told != "" {
					res, err := migrate.Auto(t.Context(), db, cfg, x.at(1, c.from)...)
					c.requireTold(t, res, err)
					x.same(t, "Auto", x.facts(t, db), spoiled)
					return
				}
				cfg := cfg
				cfg.Direct = db
				if err := migrate.Check(t.Context(), db, cfg, x.at(1, c.from)...); err == nil {
					t.Error("Check passes the spoiled database")
				}
				if _, err := migrate.Auto(t.Context(), db, cfg, x.at(1, c.from)...); err != nil {
					t.Fatal(err)
				}
				x.same(t, "Auto", x.facts(t, db), from)
				return
			}
			to := x.made(t, c.to)
			compared := x.compared(from, to)
			if len(compared) == 0 {
				t.Fatal("the two databases have no difference")
			}
			for _, p := range compared {
				by[p] = append(by[p], name)
			}
			if c.told == "" {
				x.take(t, c, from, to)
				return
			}
			for _, way := range []struct {
				a, b walkTables
				have walkFacts
			}{{c.from, c.to, from}, {c.to, c.from, to}} {
				db := freshAutoDB(t, x.e, walkPrefix)
				if _, err := migrate.Auto(t.Context(), db, cfg, x.at(1, way.a)...); err != nil {
					t.Fatal(err)
				}
				res, err := migrate.Auto(t.Context(), db, cfg, x.at(2, way.b)...)
				c.requireTold(t, res, err)
				x.same(t, "Auto", x.facts(t, db), way.have)
				dir := migrate.Directory{Engine: migrate.Engine(x.e.name)}
				dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, x.at(1, way.a))}
				if f, err := migrate.Diff(t.Context(), cfg, dir, migrate.DiffOptions{Name: "release"}, x.at(2, way.b)...); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), c.told) {
					t.Errorf("Diff does not refuse with %q: %v%s", c.told, err, opsText(f))
				}
			}
		})
		all = all && ran && !t.Failed()
	}
	if !all {
		return
	}
	for _, p := range slices.Sorted(maps.Keys(seen)) {
		why, ignored := x.ignored[p]
		switch {
		case ignored && why == "":
			t.Errorf("%s is ignored without a reason", p)
		case !ignored && len(by[p]) == 0:
			t.Errorf("%s is neither compared by a case nor ignored with a reason", p)
		case ignored:
			t.Logf("%s: ignored, %s", p, why)
		default:
			t.Logf("%s: compared, by %s", p, strings.Join(by[p], ", "))
		}
	}
}

// take takes a database from c.from to c.to and back, by Auto and by files.
func (x walkEngine) take(t *testing.T, c walkCase, from, to walkFacts) {
	t.Helper()
	ctx, cfg := t.Context(), x.config()
	releases := []struct {
		tb   walkTables
		want walkFacts
	}{{c.from, from}, {c.to, to}, {c.from, from}}
	db := freshAutoDB(t, x.e, walkPrefix)
	for i, r := range releases {
		cs := x.at(i+1, r.tb)
		if err := migrate.Check(ctx, db, cfg, cs...); err == nil {
			t.Errorf("Check passes release %d before it is applied", i+1)
		}
		if _, err := migrate.Auto(ctx, db, cfg, cs...); err != nil {
			t.Fatalf("Auto, release %d: %v", i+1, err)
		}
		x.same(t, fmt.Sprintf("Auto, release %d", i+1), x.facts(t, db), r.want)
		if err := migrate.Check(ctx, db, cfg, cs...); err != nil {
			t.Errorf("Check, release %d: %v", i+1, err)
		}
		if res, err := migrate.Auto(ctx, db, cfg, cs...); err != nil || len(res.Applied) != 0 {
			t.Fatalf("Auto, release %d again: %v\n%s", i+1, err, res.Applied.Text())
		}
	}
	db = freshAutoDB(t, x.e, walkPrefix)
	dir := migrate.Directory{Engine: migrate.Engine(x.e.name)}
	for i, r := range releases {
		cs := x.at(i+1, r.tb)
		dir.Files = append(slices.Clone(dir.Files), diffRelease(t, cfg, dir, i, cs))
		if _, err := migrate.LintFiles(ctx, cfg, dir); err != nil {
			t.Fatalf("LintFiles, release %d: %v", i+1, err)
		}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...); err != nil {
			t.Fatalf("Up, release %d: %v", i+1, err)
		}
		x.same(t, fmt.Sprintf("Up, release %d", i+1), x.facts(t, db), r.want)
		if again := diffRelease(t, cfg, dir, i, cs); len(again.Ops) != 0 {
			t.Fatalf("Diff, release %d again, wrote %s", i+1, opsText(again))
		}
	}
}

// rest starts tb twice, and writes its files twice: the second of each changes
// nothing.
func (x walkEngine) rest(t *testing.T, tb walkTables) {
	t.Helper()
	cfg, cs := x.config(), x.at(1, tb)
	db := freshAutoDB(t, x.e, walkPrefix)
	for i := range 3 {
		if res, err := migrate.Auto(t.Context(), db, cfg, cs...); err != nil || i > 0 && len(res.Applied) != 0 {
			t.Fatalf("Auto, start %d: %v\n%s", i+1, err, res.Applied.Text())
		}
	}
	dir := migrate.Directory{Engine: migrate.Engine(x.e.name)}
	dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, cs)}
	if f := diffRelease(t, cfg, dir, 1, cs); len(f.Ops) != 0 {
		t.Fatalf("Diff again wrote %s", opsText(f))
	}
}

// settingLines are the lines of a recorded state contrib/migrate up to v0.1.42
// did not write.
var settingLines = regexp.MustCompile(`(?m)^table "[^"]*" setting .*\n`)

// old takes the setting lines out of the states recorded in db.
func (x walkEngine) old(t *testing.T, db *sql.DB) {
	t.Helper()
	ledger, state, holder := x.e.d.QuoteIdent(walkPrefix+"_ledger"), x.e.d.QuoteIdent("state"), "?"
	if x.e.name == render.DialectPostgres {
		holder = "$1"
	}
	rows, err := db.Query("SELECT " + state + " FROM " + ledger + " WHERE " + state + " IS NOT NULL")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, settingLines.FindAllString(s, -1)...)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		mustExec(t, db, "UPDATE "+ledger+" SET "+state+" = replace("+state+", "+holder+", '')", l)
	}
}

// oldRelease starts every case's releases on a database, and on files, that
// contrib/migrate up to v0.1.42 made, whose states say nothing of settings:
// what it holds as declared stays as it is, and a change that release passed
// over is made, or told.
func (x walkEngine) oldRelease(t *testing.T) {
	x.e.open(t)
	ctx, cfg := t.Context(), x.config()
	for name, c := range x.cases {
		if c.spoils != "" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			to := x.made(t, c.to)
			db := freshAutoDB(t, x.e, walkPrefix)
			if _, err := migrate.Auto(ctx, db, cfg, x.at(1, c.to)...); err != nil {
				t.Fatal(err)
			}
			x.old(t, db)
			for range 2 {
				if res, err := migrate.Auto(ctx, db, cfg, x.at(1, c.to)...); err != nil || len(res.Applied) != 0 {
					t.Fatalf("Auto on a database at rest: %v\n%s", err, res.Applied.Text())
				}
			}
			x.same(t, "at rest", x.facts(t, db), to)

			db = freshAutoDB(t, x.e, walkPrefix)
			if _, err := migrate.Auto(ctx, db, cfg, x.at(1, c.from)...); err != nil {
				t.Fatal(err)
			}
			from := x.facts(t, db)
			x.old(t, db)
			res, err := migrate.Auto(ctx, db, cfg, x.at(1, c.to)...)
			if c.told == "" {
				if err != nil {
					t.Fatalf("Auto on a change passed over: %v", err)
				}
				if c.keeps == "" {
					x.same(t, "a change passed over", x.facts(t, db), to)
				} else if !strings.Contains(fmt.Sprint(res.Findings), c.keeps) {
					t.Errorf("Auto does not say %q: %v", c.keeps, res.Findings)
				}
			} else {
				c.requireTold(t, res, err)
				x.same(t, "a change passed over", x.facts(t, db), from)
			}

			dir := migrate.Directory{Engine: migrate.Engine(x.e.name)}
			before := x.oldFile(diffRelease(t, cfg, dir, 0, x.at(1, c.from)))
			f := x.oldFile(diffRelease(t, cfg, dir, 0, x.at(1, c.to)))
			dir.Files = []migrate.File{f}
			for _, op := range diffRelease(t, cfg, dir, 1, x.at(1, c.to)).Ops {
				if op.Row != migrate.RowState {
					t.Errorf("Diff on files at rest wrote %s %s %s", op.Row, op.Object, op.Detail)
				}
			}
			if !slices.Equal(states(before), states(f)) {
				// That release saw the change and made it.
				return
			}
			dir.Files = []migrate.File{before}
			f, err = migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "release"}, x.at(2, c.to)...)
			switch {
			case c.told == "" && err != nil:
				t.Errorf("Diff on a change passed over: %v", err)
			case c.told == "" && !slices.ContainsFunc(f.Ops, func(op migrate.Op) bool { return op.Row != migrate.RowState }):
				t.Error("Diff passes over the change")
			case c.told != "" && !errors.Is(err, migrate.ErrRefused):
				t.Errorf("Diff does not refuse the change: %v%s", err, opsText(f))
			}
		})
	}
}

// states is the states f records.
func states(f migrate.File) []string {
	var out []string
	for _, op := range f.Ops {
		if op.Row == migrate.RowState {
			out = append(out, op.State)
		}
	}
	return out
}

// oldFile is f without the setting lines in its states.
func (x walkEngine) oldFile(f migrate.File) migrate.File {
	f.Ops = slices.Clone(f.Ops)
	for i := range f.Ops {
		f.Ops[i].State = settingLines.ReplaceAllString(f.Ops[i].State, "")
	}
	return f
}

// walkColumns is w's key column, name and more.
func walkColumns(w sqlb.Table, name ddl.ColumnSpec, more ...ddl.ColumnSpec) []ddl.ColumnSpec {
	return append([]ddl.ColumnSpec{ddl.Column(sqlb.Col[int64](w, "id")), name}, more...)
}
