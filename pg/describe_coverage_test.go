package pg_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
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
// that adds nothing to a CREATE TABLE's description, why. A clause with no
// reason must describe; a clause with one must not, so a constructor that
// starts describing has its reason removed rather than kept as a stale claim.
type clauseCase struct {
	sample  any
	nothing string
}

// Reasons shared by several clauses.
const (
	whyStorage   = "how the engine stores the table's rows, not its columns, keys or checks; schema.Table has no place for it"
	whyTemporary = "a temporary table belongs to one connection and is never compared with a database or migrated"
	whyPartition = "schema.Table has no place for partitioning; phase 1 neither plans nor compares it"
)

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
	"pg.ColumnStorage":     {sample: pg.ColumnStorage(ecName, pg.StorageExternal), nothing: "where a wide value is kept, a storage property of the column rather than its type or value; schema.Column has no place for it"},
	"pg.ColumnCompression": {sample: pg.ColumnCompression(ecName, "lz4"), nothing: "how a wide value is compressed, a storage property of the column; schema.Column has no place for it"},
	"pg.Exclude":           {sample: pg.Exclude(ecPgCon, pg.GiST, pg.ExcludeOn(ecID, pg.OpEquals)), nothing: "schema.Table has no place for an exclusion constraint; it is neither a key nor a check, and phase 1 neither plans nor compares one"},
	"pg.Unlogged":          {sample: pg.Unlogged(), nothing: whyStorage},
	"pg.Temporary":         {sample: pg.Temporary(), nothing: whyTemporary},
	"pg.OnCommit":          {sample: pg.OnCommit(pg.DeleteRows), nothing: whyTemporary},
	"pg.Inherits":          {sample: pg.Inherits(ecT), nothing: "the inherited columns are the parent's, described with the parent; schema.Table has no place for the relationship"},
	"pg.TableAccessMethod": {sample: pg.TableAccessMethod(pg.Heap), nothing: whyStorage},
	"pg.TableStorage":      {sample: pg.TableStorage(pg.IntParameter("fillfactor", 70)), nothing: whyStorage},
	"pg.PartitionByRange":  {sample: pg.PartitionByRange(ecID), nothing: whyPartition},
	"pg.PartitionByList":   {sample: pg.PartitionByList(ecID), nothing: whyPartition},
	"pg.PartitionByHash":   {sample: pg.PartitionByHash(ecID), nothing: whyPartition},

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
	"sqlite.NotNullOnConflict": {sample: sqlite.NotNullOnConflict(ecName, sqlite.OrAbort), nothing: "what SQLite does when a write breaks NOT NULL, not whether the column is NOT NULL, which the column's definition describes; schema.Column has no place for it"},
	"sqlite.Strict":            {sample: sqlite.Strict(), nothing: "whether SQLite enforces the declared types, a property of the table's storage; schema.Table has no place for it"},
	"sqlite.WithoutRowID":      {sample: sqlite.WithoutRowID(), nothing: whyStorage},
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
	"mysql.ColumnInvisible":         {sample: mysql.ColumnInvisible(ecName), nothing: "whether SELECT * returns the column, not what it holds; schema.Column has no place for it"},
	"mysql.ColumnVisible":           {sample: mysql.ColumnVisible(ecName), nothing: "the default visibility, stated so a MODIFY COLUMN keeps it; nothing to describe"},
	"mysql.DefaultCharset":          {sample: mysql.DefaultCharset("utf8mb4")},
	"mysql.TableCollate":            {sample: mysql.TableCollate("utf8mb4_bin")},
	"mysql.InnoDB":                  {sample: mysql.InnoDB(), nothing: whyStorage},
	"mysql.TableEngine":             {sample: mysql.TableEngine(mysql.EngineInnoDB), nothing: whyStorage},
	"mysql.RowFormat":               {sample: mysql.RowFormat(mysql.RowFormatDynamic), nothing: whyStorage},
	"mysql.RawTableOption":          {sample: mysql.RawTableOption("KEY_BLOCK_SIZE = 8"), nothing: "raw SQL this module does not read, so it cannot say what it means"},
	"mysql.Temporary":               {sample: mysql.Temporary(), nothing: whyTemporary},
	"mysql.PartitionByRange":        {sample: mysql.PartitionByRange(mysql.PartitionOn(ecID)), nothing: whyPartition},
	"mysql.PartitionByRangeColumns": {sample: mysql.PartitionByRangeColumns(ecID), nothing: whyPartition},
	"mysql.PartitionByList":         {sample: mysql.PartitionByList(mysql.PartitionOn(ecID)), nothing: whyPartition},
	"mysql.PartitionByListColumns":  {sample: mysql.PartitionByListColumns(ecID), nothing: whyPartition},
	"mysql.PartitionByHash":         {sample: mysql.PartitionByHash(mysql.PartitionOn(ecID), 4), nothing: whyPartition},
	"mysql.PartitionByKey":          {sample: mysql.PartitionByKey(4, ecID), nothing: whyPartition},
}

// TestEngineClauses_DescribeOrAreListed is the detector for a clause the
// description leaves out. Every function in pg, sqlite and mysql that returns
// a clause CREATE TABLE takes, found by parsing the packages' source, either
// adds to the description through one of ddl's describer interfaces or is in
// engineClauses with the reason it describes nothing. Before it existed a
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
		case c.nothing == "" && !describes(c.sample):
			problems = append(problems, name+" neither describes nor is listed as describing nothing")
		case c.nothing != "" && describes(c.sample):
			problems = append(problems, name+" describes, so its reason for describing nothing is stale")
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
