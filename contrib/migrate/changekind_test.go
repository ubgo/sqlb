package migrate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/render"
)

// allKinds is every ChangeKind from the first to the last constant, found by
// walking up from ChangeCreateTable until a value has no name, so a constant
// added at the end is in it without anyone listing it here.
func allKinds() []ChangeKind {
	var out []ChangeKind
	for k := ChangeCreateTable; ; k++ {
		if _, ok := changeKindNames[k]; !ok {
			return out
		}
		out = append(out, k)
	}
}

// TestChangeKinds_MapToThemselves pins the closed set: every kind has one
// name, unique, a class and a line in the engine table saying what happens to
// it on each engine, and none of the tables holds a kind the set does not.
func TestChangeKinds_MapToThemselves(t *testing.T) {
	kinds := allKinds()
	if len(kinds) != len(changeKindNames) {
		t.Fatalf("changeKindNames has %d kinds and the constants from ChangeCreateTable run to %d: a gap in the numbering, or a name for no constant", len(changeKindNames), len(kinds))
	}
	names := map[string]ChangeKind{}
	for _, k := range kinds {
		name := k.String()
		if other, dup := names[name]; dup {
			t.Errorf("%d and %d are both named %q", other, k, name)
		}
		names[name] = k
		if _, ok := changeClasses[k]; !ok {
			t.Errorf("%s has no class", k)
		}
		s, ok := changeEngines[k]
		if !ok {
			t.Errorf("%s has no line in changeEngines", k)
			continue
		}
		for _, engine := range []string{render.DialectPostgres, render.DialectSQLite, render.DialectMySQL} {
			if s.on(engine) == 0 {
				t.Errorf("%s: nothing said for %s", k, engine)
			}
		}
	}
	if len(changeClasses) != len(kinds) || len(changeEngines) != len(kinds) {
		t.Errorf("changeClasses has %d kinds and changeEngines %d; the set has %d", len(changeClasses), len(changeEngines), len(kinds))
	}
	if got := ChangeKind(0).String(); got != "unknown change kind" {
		t.Errorf("the zero kind is %q", got)
	}
}

// kindsToCome is every kind no engine case applies yet, with the PR that
// brings the case. Each PR of the change-kind group (14 to 20) takes its kinds
// off this list as it adds their engine cases; the phase 1 docs PR requires it
// empty. Create table and add column are on it until Auto runs changes (PR 12):
// an engine case applies a change through Auto, which does not exist yet.
var kindsToCome = map[ChangeKind]string{
	ChangeCreateTable:        "PR 12, Auto",
	ChangeAddColumn:          "PR 12, Auto",
	ChangeAddIndex:           "PR 14",
	ChangeRebuildIndex:       "PR 14",
	ChangeReplaceIndex:       "PR 14",
	ChangeSetDefault:         "PR 15",
	ChangeDropDefault:        "PR 15",
	ChangeSetNotNull:         "PR 15",
	ChangeDropNotNull:        "PR 15",
	ChangeAlterType:          "PR 16",
	ChangeAddForeignKey:      "PR 17",
	ChangeAddCheck:           "PR 17",
	ChangeReplaceCheck:       "PR 17",
	ChangeValidateConstraint: "PR 17",
	ChangeRenameTable:        "PR 18",
	ChangeRenameColumn:       "PR 18",
	ChangeRenameIndex:        "PR 18",
	ChangeRenameConstraint:   "PR 18",
	ChangeDropTable:          "PR 19",
	ChangeDropColumn:         "PR 19",
	ChangeDropIndex:          "PR 19",
	ChangeDropConstraint:     "PR 19",
	ChangeComment:            "PR 20",
	ChangeCreateExtension:    "PR 20",
	ChangeUpdateExtension:    "PR 20",
}

// engineCaseDir holds the engine cases, a module of its own beside this one.
const engineCaseDir = "enginetest"

// engineSuffix is the suffix an engine case's name carries for each engine.
var engineSuffix = map[string]string{
	render.DialectPostgres: "Postgres",
	render.DialectSQLite:   "SQLite",
	render.DialectMySQL:    "MySQL",
}

// caseName is the name of kind k's engine case on one engine,
// TestChangeAddColumn_Postgres for add column; a case may add a description
// after another underscore, TestChangeAddColumn_Postgres_VolatileDefault.
func caseName(k ChangeKind, engine string) string {
	var b strings.Builder
	b.WriteString("TestChange")
	for _, w := range strings.Fields(k.String()) {
		b.WriteString(strings.ToUpper(w[:1]) + w[1:])
	}
	return b.String() + "_" + engineSuffix[engine]
}

// engineCases is the name of every test function in the engine-case module.
func engineCases(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(engineCaseDir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	test := regexp.MustCompile(`^Test[A-Z_]`)
	fset := token.NewFileSet()
	for _, path := range files {
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && test.MatchString(fn.Name.Name) {
				out = append(out, fn.Name.Name)
			}
		}
	}
	return out
}

// TestChangeKinds_HaveEngineCases is the ratchet: a kind off kindsToCome must
// have an engine case, named by caseName, on every engine that applies it;
// a kind on the list must have none, so the list shrinks the moment a case
// lands; and a kind this release has not built must be on the list.
func TestChangeKinds_HaveEngineCases(t *testing.T) {
	if _, err := os.Stat("../../go.work"); err != nil {
		t.Skip("SKIPPED, NOT PASSED: not a checkout of the repository, so the engine cases are not here to scan")
	}
	cases := engineCases(t)
	if len(cases) == 0 {
		t.Fatalf("no test functions found in %s", engineCaseDir)
	}
	has := func(prefix string) bool {
		for _, c := range cases {
			if c == prefix || strings.HasPrefix(c, prefix+"_") {
				return true
			}
		}
		return false
	}
	for _, k := range allKinds() {
		s := changeEngines[k]
		_, toCome := kindsToCome[k]
		for engine := range engineSuffix {
			name := caseName(k, engine)
			switch {
			case s.on(engine) == supportNotBuilt && !toCome:
				t.Errorf("%s is not built on %s and is not on kindsToCome", k, engine)
			case toCome && has(name):
				t.Errorf("%s has an engine case, %s; take it off kindsToCome", k, name)
			case !toCome && s.on(engine) == supportRuns && !has(name):
				t.Errorf("%s runs on %s and has no engine case %s in %s", k, engine, name, engineCaseDir)
			}
		}
	}
	for k := range kindsToCome {
		if _, ok := changeKindNames[k]; !ok {
			t.Errorf("kindsToCome holds %d, which is not a kind", k)
		}
	}
}
