package migrate

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The extension phase judged without a database: what Config.Extensions may
// hold, how versions compare, what the pure planner creates and refuses, and
// the error a role that may not create an extension stops the run with. The
// phase's runs are proved on Postgres 17 and 18 in enginetest.

// TestValidExtensions_RefusesWhatARunCannotUse pins the declaration's own
// checks: none on SQLite or MySQL (ErrNotInPhase1, naming the engine), and on
// Postgres no entry without a name, no name declared twice and no AtLeast
// that is not dotted numbers, each refusal reported at once.
func TestValidExtensions_RefusesWhatARunCannotUse(t *testing.T) {
	good := []Extension{{Name: "citext"}, {Name: "pg_trgm", Schema: "extensions", AtLeast: "1.6"}, {Name: "vector", AtLeast: "0.7.4"}}
	if err := validExtensions(pg.Dialect{}, good); err != nil {
		t.Errorf("a valid declaration was refused: %v", err)
	}
	if err := validExtensions(sqliteddl.Dialect{}, nil); err != nil {
		t.Errorf("no extensions on SQLite were refused: %v", err)
	}
	for name, err := range map[string]error{
		"sqlite": validExtensions(sqliteddl.Dialect{}, good),
		"mysql":  validExtensions(mysql.Dialect{}, good),
	} {
		if !errors.Is(err, ErrNotInPhase1) || !strings.Contains(err.Error(), name+" has none") {
			t.Errorf("%s: %v, want ErrNotInPhase1 naming the engine", name, err)
		}
	}
	err := validExtensions(pg.Dialect{}, []Extension{{AtLeast: "1"}, {Name: "citext"}, {Name: "citext"}, {Name: "vector", AtLeast: "v0.7"}, {Name: "hstore", AtLeast: "1..8"}, {Name: "ltree", AtLeast: "01.1"}})
	if !errors.Is(err, errBadExtension) {
		t.Fatalf("refused with %v, want errBadExtension", err)
	}
	for _, want := range []string{"extension 1 has no name", `"citext" is declared twice`, `"vector": AtLeast "v0.7"`, `"hstore": AtLeast "1..8"`, `"ltree": AtLeast "01.1"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q:\n%v", want, err)
		}
	}
}

// TestBelow_ComparesNumberByNumber pins the version comparison: numbers, not
// text (1.10 is above 1.9), a missing number is zero (1.6 equals 1.6.0), and
// a version that is not dotted numbers cannot be compared.
func TestBelow_ComparesNumberByNumber(t *testing.T) {
	for _, c := range []struct {
		installed, atLeast string
		below, ok          bool
	}{
		{"1.6", "1.6", false, true},
		{"1.6", "1.6.0", false, true},
		{"1.6.0", "1.6", false, true},
		{"1.5", "1.6", true, true},
		{"1.10", "1.9", false, true},
		{"1.9", "1.10", true, true},
		{"0.8.0", "0.7.4", false, true},
		{"0.7.3", "0.7.4", true, true},
		{"2", "1.99", false, true},
		{"3.5.2dev", "3", false, false},
		{"1.0-beta", "1", false, false},
		{"", "1", false, false},
	} {
		isBelow, ok := below(c.installed, c.atLeast)
		if isBelow != c.below || ok != c.ok {
			t.Errorf("below(%q, %q) = %v, %v; want %v, %v", c.installed, c.atLeast, isBelow, ok, c.below, c.ok)
		}
	}
}

// TestPlanExtensions_CreatesWhatIsMissingAndRefusesTheRest plans one
// declaration against one catalogue: a missing extension is created in the
// declared order, in its schema when one is declared, under the owner "app",
// and one whose row an earlier run wrote replaces that row; one present
// where and as declared is nothing; one in another schema, below AtLeast or
// with a version that cannot be compared is refused with what to run, and is
// never changed.
func TestPlanExtensions_CreatesWhatIsMissingAndRefusesTheRest(t *testing.T) {
	declared := []Extension{
		{Name: "citext"},
		{Name: "pg_trgm", Schema: "extensions"},
		{Name: "vector", AtLeast: "0.7"},
		{Name: "hstore", Schema: "public", AtLeast: "1.8"},
		{Name: "postgis", AtLeast: "3"},
		{Name: "ltree", Schema: "extensions", AtLeast: "1.2"},
		{Name: "cube"},
	}
	live := map[string]catalog.Extension{
		"pg_trgm": {Schema: "public", Version: "1.6"},
		"vector":  {Schema: "public", Version: "0.5.1"},
		"hstore":  {Schema: "public", Version: "1.8"},
		"postgis": {Schema: "public", Version: "3.5.2dev"},
		"cube":    {Schema: "elsewhere", Version: "1.5"},
		"plpgsql": {Schema: "pg_catalog", Version: "1.0"},
	}
	rows := []AppliedMigration{{Owner: appOwner, Name: "extension/ltree", Kind: RowExtension, Checksum: "1.2"}}
	changes, findings, err := planExtensions(declared, live, rows)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range changes {
		if c.owner != appOwner || c.kind != RowExtension || c.changeKind != ChangeCreateExtension || c.step == nil || len(c.script) != 1 || !c.script.Transactional() {
			t.Errorf("%s: owner %q, kind %q, change %s, a version check %v, script %v", c.path, c.owner, c.kind, c.changeKind, c.step != nil, c.script)
		}
		got = append(got, fmt.Sprintf("%s: %s: %s replaces=%v", c.path, c.detail, c.script[0].SQL, c.replaces))
	}
	want := []string{
		`extension "citext": create extension: CREATE EXTENSION IF NOT EXISTS "citext" replaces=false`,
		`extension "ltree": create extension, in schema "extensions", version 1.2 or later: CREATE EXTENSION IF NOT EXISTS "ltree" SCHEMA "extensions" replaces=true`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("changes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var refused []string
	for _, f := range findings {
		if !f.Refused || f.Owner != appOwner {
			t.Errorf("%s is not a refusal of the app: %+v", f.Object, f)
		}
		refused = append(refused, f.Object+": "+f.Message)
	}
	for i, want := range []string{
		`extension "pg_trgm": the database has it in schema "public" and Config.Extensions declares schema "extensions"; a run never moves an extension, so move it (ALTER EXTENSION "pg_trgm" SET SCHEMA "extensions") or declare the schema it is in`,
		`extension "vector": the database has version 0.5.1, below the 0.7 Config.Extensions needs; a run never updates an extension, so update it (ALTER EXTENSION "vector" UPDATE) as a role that may, and start again`,
		`extension "postgis": the database has version "3.5.2dev", which cannot be compared with AtLeast "3"`,
	} {
		if i >= len(refused) || !strings.HasPrefix(refused[i], want) {
			t.Errorf("refusal %d is not\n%s\ngot\n%s", i, want, strings.Join(refused, "\n"))
		}
	}
	if len(refused) != 3 {
		t.Errorf("%d refusals, want 3 (hstore is as declared, and cube is accepted in any schema when none is declared):\n%s", len(refused), strings.Join(refused, "\n"))
	}
}

// TestPrivilegeError_SaysWhatToRun pins the stop of decision 9: a creation
// Postgres refused for want of privilege is ErrExtensionPrivilege, keeping
// the database's error, and names the statement a superuser runs, schema
// included; any other failure is returned as it was.
func TestPrivilegeError_SaysWhatToRun(t *testing.T) {
	c, err := createExtension(Extension{Name: "dblink", Schema: "extensions"}, false)
	if err != nil {
		t.Fatal(err)
	}
	denied := fmt.Errorf("migrate: app: %s: %w", c.path, sqlStateErr(sqlStateInsufficientPrivilege))
	got := privilegeError(c, denied)
	if !errors.Is(got, ErrExtensionPrivilege) || !errors.As(got, new(sqlStateErr)) {
		t.Errorf("errors.Is ErrExtensionPrivilege %v, the database's error kept %v", errors.Is(got, ErrExtensionPrivilege), errors.As(got, new(sqlStateErr)))
	}
	want := `migrate: extension "dblink": the role this run connects as may not create it (` + denied.Error() +
		`). Ask a superuser, or for a trusted extension the database's owner, to run CREATE EXTENSION IF NOT EXISTS "dblink" SCHEMA "extensions" and start again`
	if got.Error() != want {
		t.Errorf("the error reads\n%s\nwant\n%s", got, want)
	}
	other := fmt.Errorf("migrate: app: %s: %w", c.path, sqlStateErr("58P01"))
	if got := privilegeError(c, other); got != other {
		t.Errorf("another failure became %v", got)
	}
}
