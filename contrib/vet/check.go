package vet

import (
	"fmt"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// TB is the part of testing.TB Check needs, so it is callable from a test
// without importing testing here.
type TB interface {
	Helper()
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// Finding is one diagnostic, positioned. A Warning is reported but does not
// fail a check: it names something worth a look that the code may be right
// to do, such as a column the database has that nothing declares.
type Finding struct {
	Pos      string
	Analyzer string
	Message  string
	Warning  bool
	// Kind classifies a finding a program may want to act on by type rather
	// than by its message. It is empty for every finding this version does
	// not classify.
	Kind FindingKind
}

// FindingKind is the type of a Finding, for the findings that have one.
type FindingKind string

// The classified findings, all from comparing an index's description with
// the database (CompareKeys and CheckTables).
const (
	// FindingIndexOrder: a key of the index sorts in another direction, or
	// puts NULLs elsewhere, than the description states. An error.
	FindingIndexOrder FindingKind = "index-order"
	// FindingIndexPredicate: one side is partial and the other is not, or
	// the two predicates are different. An error.
	FindingIndexPredicate FindingKind = "index-predicate"
	// FindingIndexPredicateNotCompared: both sides are partial and the
	// predicates could not be compared, so nothing is claimed about them. A
	// warning, never a silent pass.
	FindingIndexPredicateNotCompared FindingKind = "index-predicate-not-compared"
	// FindingKeyCollation: a key of the index, or a part of the primary key,
	// compares under another collation of its own than the description
	// states (pg.IndexKey(...).Collate, SQLite's Collate): a unique key that
	// ignores case in one and not the other enforces something else. An
	// error.
	FindingKeyCollation FindingKind = "key-collation"
	// FindingIndexNullsDistinct: a unique index counts NULL as a value
	// (Postgres NULLS NOT DISTINCT) on one side and not on the other, so one
	// accepts two rows with a NULL in the same place of their keys and the
	// other refuses them. An error.
	FindingIndexNullsDistinct FindingKind = "index-nulls-distinct"
)

// Failing reports whether any finding is an error rather than a warning,
// which is what decides a process exit code and a test's outcome.
func Failing(fs []Finding) bool {
	for _, f := range fs {
		if !f.Warning {
			return true
		}
	}
	return false
}

// Run loads the packages the patterns name and runs every analyzer over
// them, returning the findings. It is what Check and cmd/sqlb share.
func Run(dir string, patterns ...string) ([]Finding, error) {
	return RunWith(dir, Analyzers(), patterns...)
}

// RunWith is Run over a chosen set of analyzers, which is how cmd/sqlb adds
// the escape-hatch listing on request without making it a default.
func RunWith(dir string, analyzers []*analysis.Analyzer, patterns ...string) ([]Finding, error) {
	cfg := &packages.Config{
		// The checker needs syntax and type information for the dependencies
		// too, not only the roots, which is what LoadAllSyntax spells out.
		Mode:  packages.LoadAllSyntax | packages.NeedModule,
		Dir:   dir,
		Tests: true,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("sqlb vet: load: %w", err)
	}
	if n := packages.PrintErrors(pkgs); n > 0 {
		return nil, fmt.Errorf("sqlb vet: %d package(s) had errors", n)
	}
	graph, err := checker.Analyze(analyzers, pkgs, nil)
	if err != nil {
		return nil, fmt.Errorf("sqlb vet: analyze: %w", err)
	}
	// A package and its test variant are two actions over the same files,
	// so a finding in a non-test file arrives twice; keep one.
	seen := map[Finding]bool{}
	var out []Finding
	for act := range graph.All() {
		if act.Err != nil {
			return nil, fmt.Errorf("sqlb vet: %s on %s: %w", act.Analyzer.Name, act.Package.PkgPath, act.Err)
		}
		for _, d := range act.Diagnostics {
			f := Finding{
				Pos:      act.Package.Fset.Position(d.Pos).String(),
				Analyzer: act.Analyzer.Name,
				Message:  d.Message,
				Warning:  act.Analyzer == Escapes,
			}
			if seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	return out, nil
}

// Check runs the analyzers over the patterns from inside a test and fails it
// on any finding. An application includes the check at build time with one
// test function and no binary installed:
//
//	func TestSQL(t *testing.T) { vet.Check(t, "./...") }
func Check(t TB, patterns ...string) {
	t.Helper()
	findings, err := Run(".", patterns...)
	if err != nil {
		t.Fatalf("%v", err)
	}
	for _, f := range findings {
		if f.Warning {
			t.Logf("%s: %s: warning: %s", f.Pos, f.Analyzer, f.Message)
			continue
		}
		t.Errorf("%s: %s: %s", f.Pos, f.Analyzer, f.Message)
	}
}
