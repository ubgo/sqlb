package pg_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

// clauseConstructors parses every non-test file of the engine package in dir
// and returns the exported top-level functions whose result is a clause a
// CREATE TABLE takes, keyed prefix+name. A clause type is the package's
// TableClause alias, ddl.TableClause, ddl.ColumnClause or ddl.ColumnCheckClause of any type
// argument, or a type of the package with a TableClauseOf method, the marker
// every table clause carries. It parses rather than greps, so a signature
// gofmt aligned or wrapped, and one with type parameters, is still found.
func clauseConstructors(t *testing.T, dir, prefix string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, af)
	}
	clauseTypes := map[string]bool{"TableClause": true}
	for _, af := range parsed {
		for _, d := range af.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && fd.Name.Name == "TableClauseOf" {
				clauseTypes[baseName(fd.Recv.List[0].Type)] = true
			}
		}
	}
	found := map[string]string{}
	for _, af := range parsed {
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || !fd.Name.IsExported() || fd.Type.Results == nil || len(fd.Type.Results.List) != 1 {
				continue
			}
			res := fd.Type.Results.List[0].Type
			if ix, ok := res.(*ast.IndexExpr); ok {
				if sel, ok := ix.X.(*ast.SelectorExpr); ok {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "ddl" && (sel.Sel.Name == "TableClause" || sel.Sel.Name == "ColumnClause" || sel.Sel.Name == "ColumnCheckClause") {
						found[prefix+fd.Name.Name] = fset.Position(fd.Pos()).String()
						continue
					}
				}
			}
			if clauseTypes[baseName(res)] {
				found[prefix+fd.Name.Name] = fset.Position(fd.Pos()).String()
			}
		}
	}
	return found
}

// baseName is the name of a type expression's named type, with any pointer
// and type arguments removed, or "" for a type that has none.
func baseName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return baseName(x.X)
	case *ast.IndexExpr:
		return baseName(x.X)
	case *ast.IndexListExpr:
		return baseName(x.X)
	}
	return ""
}

// describes reports whether a clause adds to a CREATE TABLE's description,
// through any of the three describer interfaces ddl reads.
func describes(c any) bool {
	switch c.(type) {
	case ddl.Describer, ddl.RenderingDescriber, ddl.ColumnClauseDescriber:
		return true
	}
	return false
}

var (
	ecT     = sqlb.Table{Name: "t", Alias: "t"}
	ecID    = sqlb.Col[int64](ecT, "id")
	ecName  = sqlb.Col[string](ecT, "name")
	ecPgCon = pg.TableConstraint{Table: ecT, Name: "t_c"}
	ecMyCon = mysql.TableConstraint{Table: ecT, Name: "t_c"}
	ecLtCon = sqlite.TableConstraint{Table: ecT, Name: "t_c"}
)

// clauseCase is one clause constructor: a value it returns, and, for a clause
// that describes nothing itself, the schema.Setting its statement is read as,
// or why it says nothing worth one. A clause with neither must describe; a
// clause with one must not, so a constructor that starts describing has it
// removed rather than kept as a stale claim.
type clauseCase struct {
	sample  any
	setting string
	nothing string
}

// whyTemporary is the reason shared by what only a temporary table says.
const whyTemporary = "a temporary table belongs to one connection and is never compared with a database or migrated"

// engineClauses classifies every clause constructor a CREATE TABLE takes in
// pg, sqlite and mysql. TestEngineClauses_DescribeOrAreListed fails on a
// constructor missing here, so a new clause cannot ship without someone
// deciding whether migrate and the vet must see it.
var engineClauses = map[string]clauseCase{
	"pg.PrimaryKey":        {sample: pg.PrimaryKey(ecID)},
	"pg.Unique":            {sample: pg.Unique(ecPgCon, ecName)},
	"pg.ForeignKey":        {sample: pg.ForeignKey(ecPgCon, pg.RefPair(ecID, ecID))},
	"pg.References":        {sample: pg.References(ecID, ecID)},
	"pg.Check":             {sample: pg.Check(ecPgCon, sqlb.Greater(ecID, 0))},
	"pg.CheckOf":           {sample: pg.CheckOf(ddl.Check(ecPgCon, sqlb.Greater(ecID, 0)))},
	"pg.Identity":          {sample: pg.Identity(ecID, pg.Always)},
	"pg.GeneratedStored":   {sample: pg.GeneratedStored(ecID, ecID)},
	"pg.GeneratedVirtual":  {sample: pg.GeneratedVirtual(ecID, ecID)},
	"pg.ColumnCollate":     {sample: pg.ColumnCollate(ecName, "C")},
	"pg.ColumnCheck":       {sample: pg.ColumnCheck(ecPgCon, ecID, sqlb.Greater(ecID, 0))},
	"pg.ColumnOneOf":       {sample: pg.ColumnOneOf(ecPgCon, ecName, "a")},
	"pg.TableComment":      {sample: pg.TableComment(ecT, "c")},
	"pg.ColumnComment":     {sample: pg.ColumnComment(ecName, "c")},
	"pg.ColumnCollation":   {sample: pg.ColumnCollation(ecName, pg.Collation{Name: "ci"})},
	"pg.ColumnStorage":     {sample: pg.ColumnStorage(ecName, pg.StorageExternal), setting: schema.SettingStorage},
	"pg.ColumnCompression": {sample: pg.ColumnCompression(ecName, "lz4"), setting: schema.SettingCompression},
	"pg.Exclude":           {sample: pg.Exclude(ecPgCon, pg.GiST, pg.ExcludeOn(ecID, pg.OpEquals)), setting: schema.SettingExclusion},
	"pg.Unlogged":          {sample: pg.Unlogged(), setting: schema.SettingPersistence},
	"pg.Temporary":         {sample: pg.Temporary(), nothing: whyTemporary},
	"pg.OnCommit":          {sample: pg.OnCommit(pg.DeleteRows), nothing: whyTemporary},
	"pg.Inherits":          {sample: pg.Inherits(ecT), setting: schema.SettingInherits},
	"pg.TableAccessMethod": {sample: pg.TableAccessMethod(pg.Heap), setting: schema.SettingAccessMethod},
	"pg.TableStorage":      {sample: pg.TableStorage(pg.IntParameter("fillfactor", 70)), setting: schema.SettingStorageParameter + " fillfactor"},
	"pg.PartitionByRange":  {sample: pg.PartitionByRange(ecID), setting: schema.SettingPartitionBy},
	"pg.PartitionByList":   {sample: pg.PartitionByList(ecID), setting: schema.SettingPartitionBy},
	"pg.PartitionByHash":   {sample: pg.PartitionByHash(ecID), setting: schema.SettingPartitionBy},

	"sqlite.PrimaryKey":        {sample: sqlite.PrimaryKey(ecID)},
	"sqlite.PrimaryKeyOn":      {sample: sqlite.PrimaryKeyOn(sqlite.Key(ecID))},
	"sqlite.Unique":            {sample: sqlite.Unique(ecName)},
	"sqlite.UniqueOn":          {sample: sqlite.UniqueOn(sqlite.Key(ecName))},
	"sqlite.ColumnKey":         {sample: sqlite.ColumnKey(ecID)},
	"sqlite.AutoincrementKey":  {sample: sqlite.AutoincrementKey(ecID)},
	"sqlite.ForeignKey":        {sample: sqlite.ForeignKey(ecLtCon, sqlite.RefPair(ecID, ecID))},
	"sqlite.References":        {sample: sqlite.References(ecID, ecID)},
	"sqlite.GeneratedStored":   {sample: sqlite.GeneratedStored(ecID, ecID)},
	"sqlite.GeneratedVirtual":  {sample: sqlite.GeneratedVirtual(ecID, ecID)},
	"sqlite.ColumnCollate":     {sample: sqlite.ColumnCollate(ecName, sqlite.NoCase)},
	"sqlite.ColumnCheck":       {sample: sqlite.ColumnCheck(ecLtCon, ecID, sqlb.Greater(ecID, 0))},
	"sqlite.ColumnOneOf":       {sample: sqlite.ColumnOneOf(ecLtCon, ecName, "a")},
	"sqlite.NotNullOnConflict": {sample: sqlite.NotNullOnConflict(ecName, sqlite.OrIgnore), setting: schema.SettingNotNullConflict},
	"sqlite.Strict":            {sample: sqlite.Strict(), setting: schema.SettingStrict},
	"sqlite.WithoutRowID":      {sample: sqlite.WithoutRowID(), setting: schema.SettingWithoutRowID},
	"sqlite.Temporary":         {sample: sqlite.Temporary(), nothing: whyTemporary},

	"mysql.PrimaryKey":              {sample: mysql.PrimaryKey(ecID)},
	"mysql.Unique":                  {sample: mysql.Unique(ecMyCon, ecName)},
	"mysql.UnnamedUnique":           {sample: mysql.UnnamedUnique(ecName)},
	"mysql.TableIndex":              {sample: mysql.TableIndex(mysql.Index{Name: "t_i"}, ecName)},
	"mysql.TableFulltext":           {sample: mysql.TableFulltext(mysql.Index{Name: "t_f"}, ecName)},
	"mysql.TableSpatial":            {sample: mysql.TableSpatial(mysql.Index{Name: "t_s"}, ecName)},
	"mysql.ForeignKey":              {sample: mysql.ForeignKey(ecMyCon, mysql.RefPair(ecID, ecID))},
	"mysql.References":              {sample: mysql.References(ecID, ecID)},
	"mysql.Check":                   {sample: mysql.Check(ecMyCon, sqlb.Greater(ecID, 0))},
	"mysql.CheckOf":                 {sample: mysql.CheckOf(ddl.Check(ecMyCon, sqlb.Greater(ecID, 0)))},
	"mysql.AutoIncrement":           {sample: mysql.AutoIncrement(ecID)},
	"mysql.GeneratedStored":         {sample: mysql.GeneratedStored(ecID, ecID)},
	"mysql.GeneratedVirtual":        {sample: mysql.GeneratedVirtual(ecID, ecID)},
	"mysql.ColumnCollate":           {sample: mysql.ColumnCollate(ecName, "utf8mb4_bin")},
	"mysql.ColumnCheck":             {sample: mysql.ColumnCheck(ecMyCon, ecID, sqlb.Greater(ecID, 0))},
	"mysql.ColumnOneOf":             {sample: mysql.ColumnOneOf(ecMyCon, ecName, "a")},
	"mysql.ColumnComment":           {sample: mysql.ColumnComment(ecName, "c")},
	"mysql.TableComment":            {sample: mysql.TableComment("c")},
	"mysql.ColumnInvisible":         {sample: mysql.ColumnInvisible(ecName), setting: schema.SettingInvisible},
	"mysql.ColumnVisible":           {sample: mysql.ColumnVisible(ecName), nothing: "the default visibility, stated so a MODIFY COLUMN keeps it; nothing to describe"},
	"mysql.DefaultCharset":          {sample: mysql.DefaultCharset("utf8mb4")},
	"mysql.TableCollate":            {sample: mysql.TableCollate("utf8mb4_bin")},
	"mysql.InnoDB":                  {sample: mysql.InnoDB(), setting: schema.SettingEngine},
	"mysql.TableEngine":             {sample: mysql.TableEngine(mysql.EngineInnoDB), setting: schema.SettingEngine},
	"mysql.RowFormat":               {sample: mysql.RowFormat(mysql.RowFormatDynamic), setting: schema.SettingRowFormat},
	"mysql.RawTableOption":          {sample: mysql.RawTableOption("KEY_BLOCK_SIZE = 8"), setting: schema.SettingOption + " key_block_size"},
	"mysql.Temporary":               {sample: mysql.Temporary(), nothing: whyTemporary},
	"mysql.PartitionByRange":        {sample: mysql.PartitionByRange(mysql.PartitionOn(ecID)).With(mysql.LessThan("p", 1)), setting: schema.SettingPartitionBy},
	"mysql.PartitionByRangeColumns": {sample: mysql.PartitionByRangeColumns(ecID).With(mysql.LessThan("p", 1)), setting: schema.SettingPartitionBy},
	"mysql.PartitionByList":         {sample: mysql.PartitionByList(mysql.PartitionOn(ecID)).With(mysql.In("p", 1)), setting: schema.SettingPartitionBy},
	"mysql.PartitionByListColumns":  {sample: mysql.PartitionByListColumns(ecID).With(mysql.In("p", 1)), setting: schema.SettingPartitionBy},
	"mysql.PartitionByHash":         {sample: mysql.PartitionByHash(mysql.PartitionOn(ecID), 4), setting: schema.SettingPartitionBy},
	"mysql.PartitionByKey":          {sample: mysql.PartitionByKey(4, ecID), setting: schema.SettingPartitionBy},
}

// TestEngineClauses_DescribeOrAreListed is the detector for a clause the
// description leaves out. Every function in pg, sqlite and mysql that returns
// a clause CREATE TABLE takes, found by parsing the packages' source, either
// adds to the description through one of ddl's describer interfaces or is in
// engineClauses with the setting it is read as, or the reason it is nothing. Before it existed a
// CHECK, an identity, a generated column and a collation were all silently
// absent from Describe, and migrate's planner and checksum, which read only
// the description, could not see them. It fails closed on a scan that finds
// nothing in any package, and on an entry that names a constructor which no
// longer exists.
func TestEngineClauses_DescribeOrAreListed(t *testing.T) {
	found := map[string]string{}
	for _, pkg := range []struct{ dir, prefix string }{{".", "pg."}, {"../sqlite", "sqlite."}, {"../mysql", "mysql."}} {
		got := clauseConstructors(t, pkg.dir, pkg.prefix)
		if len(got) == 0 {
			t.Fatalf("found no clause constructor in %s; the scan is broken", pkg.dir)
		}
		for name, pos := range got {
			found[name] = pos
		}
	}
	var problems []string
	for name, pos := range found {
		c, ok := engineClauses[name]
		switch {
		case !ok:
			problems = append(problems, name+" ("+pos+") is not classified: make it describe, or list it with the reason it describes nothing")
		case c.nothing == "" && c.setting == "" && !describes(c.sample):
			problems = append(problems, name+" neither describes nor is listed with its setting or as describing nothing")
		case (c.nothing != "" || c.setting != "") && describes(c.sample):
			problems = append(problems, name+" describes, so its setting or its reason for describing nothing is stale")
		}
	}
	for name := range engineClauses {
		if _, ok := found[name]; !ok {
			problems = append(problems, name+" is classified but no such constructor was found")
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

// createSettings is what a CREATE TABLE of a table with an id and a name column
// and the one clause c describes beside its fields.
func createSettings[D render.Dialect](create *ddl.CreateTable[D], c any) ([]schema.Setting, error) {
	clause, ok := c.(ddl.TableClause[D])
	if !ok {
		return nil, fmt.Errorf("%T is not a clause of the engine's CREATE TABLE", c)
	}
	desc, err := create.Column(ddl.Column(ecID), ddl.Column(ecName)).Clause(clause).Describe()
	return desc.Settings, err
}

// TestEngineClauses_SettingsAreDescribed builds a CREATE TABLE with each clause
// listed with a setting and asks its description for that setting: what a
// clause says and no field of schema.Table holds is in Table.Settings, so a
// tool comparing it with a database is never silent about it.
func TestEngineClauses_SettingsAreDescribed(t *testing.T) {
	asked := 0
	for name, c := range engineClauses {
		if c.setting == "" {
			continue
		}
		asked++
		var got []schema.Setting
		var err error
		switch {
		case strings.HasPrefix(name, "pg."):
			got, err = createSettings(pg.CreateTable(ecT), c.sample)
		case strings.HasPrefix(name, "mysql."):
			got, err = createSettings(mysql.CreateTable(ecT), c.sample)
		default:
			got, err = createSettings(sqlite.CreateTable(ecT), c.sample)
		}
		if err != nil || !slices.ContainsFunc(got, func(s schema.Setting) bool { return s.Name == c.setting && s.Value != "" }) {
			t.Errorf("%s: no setting %q in %+v (%v)", name, c.setting, got, err)
		}
	}
	if asked == 0 {
		t.Fatal("no clause is listed with a setting")
	}
}
