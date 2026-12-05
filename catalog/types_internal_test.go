package catalog

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"testing"
)

// typeSpellingsFile is the Postgres engine case that creates a column of
// every spelling in pgTypeNames and reads it back.
const typeSpellingsFile = "../contrib/driver-pgx/enginetest/catalog_test.go"

// TestPgTypeNames_AreEachExecuted holds the closed type table to the server:
// every spelling pgTypeNames holds, and float, must be in typeSpellings in
// the Postgres engine case, which creates a column of each and requires
// CompareType to find the type it was created with, so no spelling enters
// the table that Postgres never read. It reads the list through the parser
// and fails closed on a list it cannot find.
func TestPgTypeNames_AreEachExecuted(t *testing.T) {
	if _, err := os.Stat("../go.work"); err != nil {
		t.Skip("SKIPPED, NOT PASSED: not a checkout of the repository, so the engine case is not here to read")
	}
	file, err := parser.ParseFile(token.NewFileSet(), typeSpellingsFile, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var walked []string
	ast.Inspect(file, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "typeSpellings" || len(vs.Values) != 1 {
			return true
		}
		for _, e := range vs.Values[0].(*ast.CompositeLit).Elts {
			if lit, ok := e.(*ast.BasicLit); ok {
				if s, err := strconv.Unquote(lit.Value); err == nil {
					walked = append(walked, s)
				}
			}
		}
		return false
	})
	if len(walked) == 0 {
		t.Fatalf("no typeSpellings list found in %s", typeSpellingsFile)
	}
	spellings := []string{pgFloat}
	for s := range pgTypeNames {
		spellings = append(spellings, s)
	}
	for _, s := range spellings {
		if !slices.Contains(walked, s) {
			t.Errorf("pgTypeNames holds %q, which typeSpellings in %s never creates", s, typeSpellingsFile)
		}
	}
}
