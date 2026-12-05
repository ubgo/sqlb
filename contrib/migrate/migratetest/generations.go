// Package migratetest holds the test helpers a library that contributes
// tables to contrib/migrate calls from its own tests.
//
// It is a package of its own, beside migrate rather than in it, because it
// imports testing, which a program that runs migrations at start-up has no
// reason to link.
package migratetest

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/render"
)

// updateEnv is the environment variable that lets Generations write its
// record. It is a variable and not a test flag because a flag in a helper
// package registers itself in every test binary that imports the package.
const updateEnv = "SQLB_UPDATE_GENERATIONS"

// fileHeader opens every record Generations writes.
const fileHeader = "# Each owner's generation and state checksum, per engine, written by migratetest.Generations.\n" +
	"# A state that changes needs a higher generation; rewrite this file with SQLB_UPDATE_GENERATIONS=1.\n"

// Generations holds a library to the one rule migrate's generations rest on:
// an owner's state does not change unless its Generation is raised. Auto
// keeps an older release from moving the schema back by comparing
// generations, so a change shipped under the generation it replaced would be
// undone by the older release, or would stop the newer one, in production.
// This makes forgetting the raise a test failure instead.
//
// It records, in file, one line per owner and engine: the owner, the engine
// d names, the contribution's Generation and its state checksum
// (Contribution.StateChecksum, over its tables, hints and statements). Lines
// of other engines are left as they are, so one file serves a library tested
// on several engines; for d's engine the
// file must record exactly the owners in cs, so a test passes every
// contribution the library makes. It fails the test:
//
//   - when an owner's state changed and its generation did not, and when a
//     generation is lower than the recorded one. These fail whatever the
//     environment says, and the file is not written: the fix is the
//     Generation, not the record;
//   - when the record is missing or out of date: a new owner, a raised
//     generation, an owner no longer contributed, or no file at all. The
//     failure lists the lines it expected and the lines the file holds.
//
// It never writes the file on its own, so a test that passes in CI passes
// against the record that was committed. Run the tests with the environment
// variable SQLB_UPDATE_GENERATIONS=1 to write an out-of-date record, then
// review and commit it. A contribution without an owner, a Generation below
// 1, two contributions of one owner, a state that cannot be computed and a
// malformed file also fail.
func Generations(t testing.TB, file string, d render.Dialect, cs ...migrate.Contribution) {
	t.Helper()
	rewrote, err := generations(file, d, os.Getenv(updateEnv) == "1", cs)
	if err != nil {
		t.Error(err)
		return
	}
	if rewrote {
		t.Logf("migratetest: wrote %s; review and commit it", file)
	}
}

// record is one line of the file: an owner's generation and state checksum
// on one engine.
type record struct {
	owner, engine string
	generation    int
	checksum      string
}

// line is the record as the file writes it: the owner quoted, since an owner
// may hold any character, then the engine, the generation and the checksum.
func (r record) line() string {
	return strconv.Quote(r.owner) + " " + r.engine + " " + strconv.Itoa(r.generation) + " " + r.checksum
}

// key is what a record is unique by.
type key struct{ owner, engine string }

// generations is Generations without the test: it reports whether it wrote
// file, which it does only when update is set and every difference is one a
// rewrite records, and an error for every failure.
func generations(file string, d render.Dialect, update bool, cs []migrate.Contribution) (bool, error) {
	engine := render.DialectName(d)
	if engine == render.DialectUnknown {
		return false, errors.New("migratetest: the dialect does not name its engine, so its owners have no state checksum")
	}
	want, err := expected(d, engine, cs)
	if err != nil {
		return false, err
	}
	recorded, err := read(file)
	if err != nil {
		return false, err
	}
	var fixes []string // differences a rewrite must not record
	stale := false
	for _, w := range want {
		r, ok := recorded[key{w.owner, engine}]
		switch {
		case !ok:
			stale = true
		case w.generation < r.generation:
			fixes = append(fixes, fmt.Sprintf("%s: generation %d is lower than the recorded %d; a generation never goes down", w.owner, w.generation, r.generation))
		case w.generation == r.generation && w.checksum != r.checksum:
			fixes = append(fixes, fmt.Sprintf("%s: its state on %s changed under generation %d; raise its Generation", w.owner, engine, w.generation))
		case w != r:
			stale = true
		}
	}
	for k := range recorded {
		if k.engine == engine && !slices.ContainsFunc(want, func(w record) bool { return w.owner == k.owner }) {
			stale = true
		}
	}
	if len(fixes) > 0 {
		return false, fmt.Errorf("migratetest: %s:\n  %s\n%s", file, strings.Join(fixes, "\n  "), compared(want, recorded, engine))
	}
	if !stale {
		return false, nil
	}
	if !update {
		return false, fmt.Errorf("migratetest: %s does not record the generations on %s; run the tests with %s=1 to write it, then commit it\n%s",
			file, engine, updateEnv, compared(want, recorded, engine))
	}
	for k := range recorded {
		if k.engine == engine {
			delete(recorded, k)
		}
	}
	for _, w := range want {
		recorded[key{w.owner, engine}] = w
	}
	return true, write(file, recorded)
}

// expected is the record of every contribution on engine, by owner.
func expected(d render.Dialect, engine string, cs []migrate.Contribution) ([]record, error) {
	out := make([]record, 0, len(cs))
	seen := map[string]bool{}
	for i, c := range cs {
		switch {
		case c.Owner == "":
			return nil, fmt.Errorf("migratetest: contribution %d has no owner", i)
		case seen[c.Owner]:
			return nil, fmt.Errorf("migratetest: %s is contributed twice", c.Owner)
		case c.Generation < 1:
			return nil, fmt.Errorf("migratetest: %s has generation %d; a generation is 1 or more", c.Owner, c.Generation)
		}
		seen[c.Owner] = true
		sum, err := c.StateChecksum(d)
		if err != nil {
			return nil, fmt.Errorf("migratetest: %w", err)
		}
		out = append(out, record{owner: c.Owner, engine: engine, generation: c.Generation, checksum: sum})
	}
	slices.SortFunc(out, func(a, b record) int { return strings.Compare(a.owner, b.owner) })
	return out, nil
}

// read is every record in file; a missing file records nothing.
func read(file string) (map[key]record, error) {
	out := map[key]record{}
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("migratetest: %w", err)
	}
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		r, err := parse(line)
		if err != nil {
			return nil, fmt.Errorf("migratetest: %s:%d: %w: %s", file, i+1, err, line)
		}
		k := key{r.owner, r.engine}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("migratetest: %s:%d: %s on %s is recorded twice", file, i+1, r.owner, r.engine)
		}
		out[k] = r
	}
	return out, nil
}

// errMalformed is a line that is not a record.
var errMalformed = errors.New(`not a record, want "<owner>" <engine> <generation> <checksum>`)

// parse reads one record line.
func parse(line string) (record, error) {
	quoted, err := strconv.QuotedPrefix(line)
	if err != nil {
		return record{}, errMalformed
	}
	owner, err := strconv.Unquote(quoted)
	if err != nil {
		return record{}, errMalformed
	}
	f := strings.Fields(line[len(quoted):])
	if len(f) != 3 {
		return record{}, errMalformed
	}
	gen, err := strconv.Atoi(f[1])
	if err != nil {
		return record{}, errMalformed
	}
	return record{owner: owner, engine: f[0], generation: gen, checksum: f[2]}, nil
}

// write writes records to file, sorted by owner then engine, creating its
// directory when it is missing.
func write(file string, records map[key]record) error {
	rs := slices.Collect(maps.Values(records))
	slices.SortFunc(rs, func(a, b record) int {
		return cmp.Or(strings.Compare(a.owner, b.owner), strings.Compare(a.engine, b.engine))
	})
	var b strings.Builder
	b.WriteString(fileHeader)
	for _, r := range rs {
		b.WriteString(r.line())
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("migratetest: %w", err)
	}
	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("migratetest: %w", err)
	}
	return nil
}

// compared is the lines expected on engine and the lines the file records
// for it, for a failure to show both.
func compared(want []record, recorded map[key]record, engine string) string {
	var exp, got []string
	for _, w := range want {
		exp = append(exp, w.line())
	}
	for k, r := range recorded {
		if k.engine == engine {
			got = append(got, r.line())
		}
	}
	slices.Sort(got)
	return "expected:\n  " + orNone(exp) + "\nthe file records:\n  " + orNone(got)
}

// orNone is lines, one per row, or "(none)".
func orNone(lines []string) string {
	if len(lines) == 0 {
		return "(none)"
	}
	return strings.Join(lines, "\n  ")
}
