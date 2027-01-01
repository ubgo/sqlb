package catalog_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
)

// fieldRead is where one field of a Snapshot is proved read on one engine:
// the engine case that asserts it, or the reason no engine case can.
type fieldRead struct{ test, reason string }

// by names the engine case that reads a field against a real server.
func by(test string) fieldRead { return fieldRead{test: test} }

// none says why an engine has no case for a field: it has nothing to read
// there, or the read is left to phase 2 (see the package doc).
func none(reason string) fieldRead { return fieldRead{reason: reason} }

// engineDirs is where each engine's catalogue cases live, from this package.
var engineDirs = map[string]string{
	"postgres": "../contrib/driver-pgx/enginetest",
	"mysql":    "../contrib/driver-mysql/enginetest",
	"sqlite":   "../contrib/driver-sqlite/enginetest",
}

// The engine cases the table below names.
const (
	pgOwnSchema   = "TestCatalog_PostgresReadsATableInItsOwnSchema"
	pgDescribed   = "TestCatalog_PostgresReadsWhatSchemaDescribes"
	pgCollations  = "TestCatalog_PostgresComparesCollationsInOneForm"
	pgComments    = "TestCatalog_PostgresReadsCommentsAndEstimatedRows"
	pgValidity    = "TestCatalog_PostgresReadsIndexValidity"
	pgChecksCase  = "TestCatalog_PostgresReadsChecksAndNotValidConstraints"
	pgDependsCase = "TestCatalog_PostgresReadsDependents"
	pgExtsCase    = "TestCatalog_PostgresReadsExtensions"
	pgTypes       = "TestCatalog_PostgresReadsTypesWithTheirModifiers"
	pgEnums       = "TestCatalog_PostgresReadsEnumsAndTheirColumns"
	myOwnSchema   = "TestCatalog_MySQLReadsATableInItsOwnSchema"
	myFacts       = "TestCatalog_MySQLReadsColumnFactsChecksAndComments"
	myUnmodelled  = "TestCatalog_MySQLReadsUnmodelledColumnAttributes"
	myTableOpts   = "TestCatalog_MySQLReadsTableCharsetAndCollation"
	myDepends     = "TestCatalog_MySQLReadsDependents"
	ltNamed       = "TestCatalog_SQLiteReadsOnlyTheNamedTables"
	ltNullability = "TestCatalog_SQLiteKeyNullabilityIsTheEngines"
	ltCollations  = "TestCatalog_SQLiteReadsColumnCollations"
	ltGenerated   = "TestCatalog_SQLiteReadsGeneratedColumns"
	pgKeyColls    = "TestCatalog_PostgresReadsDomainAndKeyCollations"
	ltKeyColls    = "TestCatalog_SQLiteReadsKeyCollations"
	pgUniques     = "TestCatalog_PostgresReadsUniqueConstraints"
	ltUniques     = "TestCatalog_SQLiteReadsUniqueConstraints"
	pgSettingsOf  = "TestCatalog_PostgresReadsSettings"
	mySettingsOf  = "TestCatalog_MySQLReadsSettings"
	ltSettingsOf  = "TestCatalog_SQLiteReadsSettings"
)

// The reasons an engine has no case for a field.
var (
	noColumnType   = none("SQLite's Type is the declaration, which already carries the length")
	noVisibility   = none("only Postgres finds a collation through a search path")
	noValidity     = none("only Postgres has an index left invalid by a failed build or a NOT VALID constraint")
	noExtensions   = none("only Postgres has extensions")
	noComments     = none("SQLite keeps no comments")
	noTableDefault = none("only MySQL has a table's default character set and collation; a Postgres column takes the database's default, and SQLite's table Collation is BINARY, the one every column that states none has, with no character set")
	noKeyName      = none("only Postgres names a primary key per table; MySQL's is always PRIMARY and SQLite names none")
	sqlitePhase2   = none("phase 2: SQLite keeps it only in the CREATE TABLE text in sqlite_master, which would have to be parsed")
	noTypeSchema   = none("only Postgres puts a type in a schema")
	noKeyColl      = none("MySQL's index key part takes no COLLATE (1064 on 8.4.13); a functional key part (c COLLATE x) can, and that index is an expression index, named in EngineIndexes")
	noPKColl       = none("Postgres's PRIMARY KEY takes no COLLATE (a syntax error), and ADD PRIMARY KEY USING INDEX refuses an index whose key has one (\"does not have default sorting behavior\", measured on 17), so its key compares as its columns do")
	noTypeColl     = none("only a Postgres type brings a collation of its own (typcollation, a domain's COLLATE)")
	noUniqueKind   = none("MySQL's UNIQUE constraint is its unique index and nothing says which was written")
	noConflict     = none("only SQLite's key takes an ON CONFLICT action")
	settingsRead   = none("only MySQL asks for a privilege to print a table's statement; a Postgres catalogue and sqlite_master are read by anyone")
	onlyMySQLExtra = none("only MySQL restates a whole column (MODIFY COLUMN), the statement an attribute no schema.Column field holds would be lost by")
)

// fieldReads maps every field reachable from a Snapshot, as Type.Field, to
// where each engine reads it.
var fieldReads = map[string]map[string]fieldRead{
	"Snapshot.DefaultSchema":     {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Snapshot.Tables":            {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Snapshot.Extensions":        {"postgres": by(pgExtsCase), "mysql": noExtensions, "sqlite": noExtensions},
	"Extension.Schema":           {"postgres": by(pgExtsCase), "mysql": noExtensions, "sqlite": noExtensions},
	"Extension.Version":          {"postgres": by(pgExtsCase), "mysql": noExtensions, "sqlite": noExtensions},
	"Table.Schema":               {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Table.Name":                 {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Table.Comment":              {"postgres": by(pgComments), "mysql": by(myFacts), "sqlite": noComments},
	"Table.EstimatedRows":        {"postgres": by(pgComments), "mysql": by(myFacts), "sqlite": by(ltNamed)},
	"Table.Charset":              {"postgres": noTableDefault, "mysql": by(myTableOpts), "sqlite": noTableDefault},
	"Table.Collation":            {"postgres": noTableDefault, "mysql": by(myTableOpts), "sqlite": by(ltCollations)},
	"Table.Columns":              {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Table.PrimaryKey":           {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Table.PrimaryKeyName":       {"postgres": by(pgOwnSchema), "mysql": noKeyName, "sqlite": noKeyName},
	"Table.PrimaryKeyCollations": {"postgres": noPKColl, "mysql": noKeyColl, "sqlite": by(ltKeyColls)},
	"Table.VisibleCollations":    {"postgres": by(pgKeyColls), "mysql": noVisibility, "sqlite": noVisibility},
	"Table.Indexes":              {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Table.EngineIndexes":        {"postgres": by(pgDescribed), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Table.InvalidIndexes":       {"postgres": by(pgValidity), "mysql": noValidity, "sqlite": noValidity},
	"InvalidIndex.Name":          {"postgres": by(pgValidity), "mysql": noValidity, "sqlite": noValidity},
	"InvalidIndex.Ready":         {"postgres": by(pgValidity), "mysql": noValidity, "sqlite": noValidity},
	"Table.UniqueConstraints":    {"postgres": by(pgUniques), "mysql": noUniqueKind, "sqlite": by(ltUniques)},
	"UniqueConstraint.Name":      {"postgres": by(pgUniques), "mysql": noUniqueKind, "sqlite": by(ltUniques)},
	"UniqueConstraint.Index":     {"postgres": by(pgUniques), "mysql": noUniqueKind, "sqlite": by(ltUniques)},
	"UniqueConstraint.Columns":   {"postgres": by(pgUniques), "mysql": noUniqueKind, "sqlite": by(ltUniques)},
	"UniqueConstraint.Conflict":  {"postgres": noConflict, "mysql": noConflict, "sqlite": by(ltUniques)},
	"Table.ForeignKeys":          {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Table.Checks":               {"postgres": by(pgChecksCase), "mysql": by(myFacts), "sqlite": sqlitePhase2},
	"Table.NotValid":             {"postgres": by(pgChecksCase), "mysql": noValidity, "sqlite": noValidity},
	"Table.Dependents":           {"postgres": by(pgDependsCase), "mysql": by(myDepends), "sqlite": sqlitePhase2},
	"Table.Settings":             {"postgres": by(pgSettingsOf), "mysql": by(mySettingsOf), "sqlite": by(ltSettingsOf)},
	"Table.SettingsUnread":       {"postgres": settingsRead, "mysql": by(mySettingsOf), "sqlite": settingsRead},
	"Dependent.Column":           {"postgres": by(pgDependsCase), "mysql": by(myDepends), "sqlite": sqlitePhase2},
	"Dependent.Kind":             {"postgres": by(pgDependsCase), "mysql": by(myDepends), "sqlite": sqlitePhase2},
	"Dependent.Table":            {"postgres": by(pgDependsCase), "mysql": by(myDepends), "sqlite": sqlitePhase2},
	"Dependent.Name":             {"postgres": by(pgDependsCase), "mysql": by(myDepends), "sqlite": sqlitePhase2},
	"Column.Name":                {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Column.Type":                {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Column.ColumnType":          {"postgres": by(pgTypes), "mysql": by(myOwnSchema), "sqlite": noColumnType},
	"Column.Nullable":            {"postgres": by(pgDescribed), "mysql": by(myFacts), "sqlite": by(ltNullability)},
	"Column.Default":             {"postgres": by(pgOwnSchema), "mysql": by(myOwnSchema), "sqlite": by(ltNamed)},
	"Column.Comment":             {"postgres": by(pgComments), "mysql": by(myFacts), "sqlite": noComments},
	"Column.Identity":            {"postgres": by(pgDescribed), "mysql": by(myFacts), "sqlite": sqlitePhase2},
	"Column.Generated":           {"postgres": by(pgDescribed), "mysql": by(myFacts), "sqlite": by(ltGenerated)},
	"Column.Collation":           {"postgres": by(pgCollations), "mysql": by(myFacts), "sqlite": by(ltCollations)},
	"Column.CollationVisible":    {"postgres": by(pgCollations), "mysql": noVisibility, "sqlite": noVisibility},
	"Column.TypeSchema":          {"postgres": by(pgEnums), "mysql": noTypeSchema, "sqlite": noTypeSchema},
	"Column.TypeCollation":       {"postgres": by(pgKeyColls), "mysql": noTypeColl, "sqlite": noTypeColl},
	"Column.Unmodelled":          {"postgres": onlyMySQLExtra, "mysql": by(myUnmodelled), "sqlite": onlyMySQLExtra},
}

// TestSnapshot_EveryFieldIsRead is the detector for a field nothing reads:
// it walks every field reachable from a Snapshot through this package's own
// types and fails on one fieldReads does not place, on a placed field that
// no longer exists, and on an engine case that does not exist or does not
// name the field it is said to read. Naming is by the field's bare name, so
// a name two types share (Comment, Name, Schema) is satisfied by either:
// the detector finds a case that never touches a field, and review judges
// whether its assertion is the right one. A field added to a Snapshot therefore
// fails the build until someone writes its engine case per engine or says
// why that engine has none. The cases live in the driver modules' enginetest
// packages, which only a checkout of the repository has; there, the scan
// must find them, so a moved directory fails rather than passing vacuously.
func TestSnapshot_EveryFieldIsRead(t *testing.T) {
	if _, err := os.Stat("../go.work"); err != nil {
		t.Skip("SKIPPED, NOT PASSED: not a checkout of the repository, so the engine cases are not here to scan")
	}
	fields := snapshotFields(reflect.TypeFor[catalog.Snapshot]())
	if len(fields) == 0 {
		t.Fatal("the walk found no fields")
	}
	bodies := map[string]map[string]string{}
	for engine, dir := range engineDirs {
		bodies[engine] = testBodies(t, dir)
		if len(bodies[engine]) == 0 {
			t.Fatalf("no test functions found in %s", dir)
		}
	}
	for _, f := range fields {
		reads, ok := fieldReads[f]
		if !ok {
			t.Errorf("%s: no engine case reads it; place it in fieldReads, per engine, with a case or a reason", f)
			continue
		}
		name := regexp.MustCompile(`\b` + f[strings.Index(f, ".")+1:] + `\b`)
		for engine := range engineDirs {
			r, ok := reads[engine]
			switch {
			case !ok:
				t.Errorf("%s: nothing said for %s", f, engine)
			case r.test == "" && r.reason == "":
				t.Errorf("%s on %s: neither a case nor a reason", f, engine)
			case r.test == "":
			case bodies[engine][r.test] == "":
				t.Errorf("%s on %s: %s is not a test in %s", f, engine, r.test, engineDirs[engine])
			case !name.MatchString(bodies[engine][r.test]):
				t.Errorf("%s on %s: %s does not name the field", f, engine, r.test)
			}
		}
	}
	for f := range fieldReads {
		if !slices.Contains(fields, f) {
			t.Errorf("fieldReads places %s, which a Snapshot no longer has", f)
		}
	}
}

// snapshotFields is every field reachable from t, as Type.Field, through
// struct, slice, map and pointer types this package defines. A type from
// another package, a schema.Index say, is a value whose fields that package
// owns, so it is a field here and not walked.
func snapshotFields(t reflect.Type) []string {
	var out []string
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Slice || t.Kind() == reflect.Map || t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || t.PkgPath() != reflect.TypeFor[catalog.Snapshot]().PkgPath() || seen[t] {
			return
		}
		seen[t] = true
		for i := range t.NumField() {
			f := t.Field(i)
			out = append(out, t.Name()+"."+f.Name)
			walk(f.Type)
		}
	}
	walk(t)
	return out
}

// testBodies is the source of every Test function in dir's test files, by
// name, read through the parser so a formatting change cannot hide one.
func testBodies(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Body == nil {
				continue
			}
			out[fn.Name.Name] = string(src[fset.Position(fn.Body.Pos()).Offset:fset.Position(fn.Body.End()).Offset])
		}
	}
	return out
}
