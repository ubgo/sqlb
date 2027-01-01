package migrate

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/sqlite"
)

// versionedWidgets is a widgets table at gen on the engine of d: id and name,
// an index on name, and from generation 2 a nullable color.
func versionedWidgets(d render.Dialect, gen int) Contribution {
	t := sqlb.Table{Name: "widgets"}
	id, name, color := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "name"), sqlb.Col[*string](t, "color")
	cols := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(name).Default("")}
	if gen >= 2 {
		cols = append(cols, ddl.Column(color))
	}
	var table Table
	switch render.DialectName(d) {
	case render.DialectSQLite:
		table = sqlite.CreateTable(t).Columns(cols).Clause(sqlite.PrimaryKey(id)).Index(sqlite.CreateIndex(sqlite.Index{Name: "widgets_by_name"}, t).OnColumns(name))
	case render.DialectMySQL:
		table = mysql.CreateTable(t).Columns(cols).Clause(mysql.PrimaryKey(id)).Index(mysql.CreateIndex(mysql.Index{Name: "widgets_by_name"}, t).OnColumns(name))
	default:
		table = pg.CreateTable(t).Columns(cols).Clause(pg.PrimaryKey(id)).Index(pg.CreateIndex(pg.Index{Name: "widgets_by_name"}, t).OnColumns(name))
	}
	return Contribution{Owner: "acme/widgets", Generation: gen, Tables: []Table{table}}
}

// versionedDialects is every engine versioned mode writes files for.
var versionedDialects = map[string]render.Dialect{"postgres": pg.Dialect{}, "sqlite": sqlite.Dialect{}, "mysql": mysql.Dialect{}}

// TestDiff_FoldsToTheDefinitions writes a first file, folds it, and requires
// the same definitions to need nothing more; then a second generation's
// file holds exactly its new column and the owner's new state.
func TestDiff_FoldsToTheDefinitions(t *testing.T) {
	ctx := context.Background()
	for engine, d := range versionedDialects {
		t.Run(engine, func(t *testing.T) {
			cfg := Config{Dialect: d}
			at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
			first, err := Diff(ctx, cfg, Directory{}, DiffOptions{Name: "initial", Now: at}, versionedWidgets(d, 1))
			if err != nil {
				t.Fatal(err)
			}
			if len(first.Ops) != 2 || first.Ops[0].Kind != ChangeCreateTable || first.Ops[1].Row != RowState {
				t.Fatalf("first file: %+v", first.Ops)
			}
			if first.Version != "20261209100000" || first.Engine != Engine(engine) {
				t.Fatalf("version %s engine %s", first.Version, first.Engine)
			}
			dir := Directory{Engine: Engine(engine), Files: []File{first}}
			again, err := Diff(ctx, cfg, dir, DiffOptions{Name: "again", Now: at.Add(time.Minute)}, versionedWidgets(d, 1))
			if err != nil {
				t.Fatal(err)
			}
			if len(again.Ops) != 0 {
				t.Fatalf("the folded directory needs more of the same definitions: %+v", again.Ops)
			}
			second, err := Diff(ctx, cfg, dir, DiffOptions{Name: "color", Now: at.Add(time.Hour)}, versionedWidgets(d, 2))
			if err != nil {
				t.Fatal(err)
			}
			if len(second.Ops) != 2 || second.Ops[0].Kind != ChangeAddColumn || second.Ops[1].Row != RowState || second.Ops[1].Generation != 2 {
				t.Fatalf("second file: %+v", second.Ops)
			}
			if sql := second.Ops[0].SQL[0].SQL; !strings.Contains(sql, "ADD COLUMN") || !strings.Contains(sql, "color") {
				t.Fatalf("second file's SQL: %q", sql)
			}
			dir.Files = append(dir.Files, second)
			if after, err := Diff(ctx, cfg, dir, DiffOptions{Name: "after", Now: at.Add(2 * time.Hour)}, versionedWidgets(d, 2)); err != nil || len(after.Ops) != 0 {
				t.Fatalf("after the second file: %+v %v", after.Ops, err)
			}
			if _, err := Diff(ctx, cfg, dir, DiffOptions{Name: "older", Now: at.Add(3 * time.Hour)}, versionedWidgets(d, 1)); !errors.Is(err, ErrNewerDatabase) {
				t.Fatalf("an older code against the directory: %v, want ErrNewerDatabase", err)
			}
		})
	}
}

// everyFieldFile is a file whose every field, and every field of every value
// it holds, is set, to a value each closed set has a constant for.
func everyFieldFile() File {
	script := ddl.Script{{SQL: "CREATE TABLE \"w\" (\n  \"id\" bigint\n)", Transactional: true, OutsideTransaction: true, MustReturnNoRows: true, SkipIf: "SELECT 1"}}
	return File{
		Version: "20261209100000", Name: "every_field", Engine: EnginePostgres, Baseline: true,
		Ops: []Op{{
			Owner: "acme/widgets", Row: RowChange, Kind: ChangeAddIndex, Object: `table "w"`, Table: `"w"`, Effect: EffectBreaking,
			Generation: 3, Detail: "add index", Rewrites: true, Name: "n", LeavesTables: true, Drops: []string{`table "w" constraint "w_u"`}, Version: 2, Replaces: true, DoneBy: "0001_x", Text: slices.Clone(script),
			Rows: true, CheckViews: true, SQL: script,
			Checks: []DataCheck{{
				Kind: CheckOrphans, Table: `"w"`, Name: "fk", Column: `"c"`, Columns: []string{"a"}, Where: "a > 0", Expr: "a <> b",
				RefTable: "public.v", RefColumns: []string{"id"}, Key: []string{"id"}, Spelling: "integer", Affinity: "INTEGER", Collation: "C", From: "POSIX",
				Collations: []string{"und-ci"}, Exprs: []string{"lower(a)"}, NullsNotDistinct: true, Settings: []string{"on update"},
			}},
			Rebuild: &Rebuild{Table: "w", DeclaredIndexes: []string{"w_by_a"}, Loses: []string{"old"}, Drops: []string{`table "w" foreign_key "w_v"`},
				Adds: []RebuildColumn{{Name: "stage", Definition: "text", Default: "'draft'"}}},
			State: "sqlb-def 1\nengine \"postgres\"\n",
		}},
	}
}

// leaves calls fn with the path and a setter that zeroes it, for every leaf
// field of v (a pointer to a struct): every field that is not a struct, a
// slice of structs or a pointer to a struct, inside each of those too.
func leaves(t *testing.T, path string, v reflect.Value, fn func(path string, zero func())) {
	t.Helper()
	switch v.Kind() {
	case reflect.Pointer:
		if v.Elem().Kind() == reflect.Struct {
			leaves(t, path, v.Elem(), fn)
			return
		}
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Field(i)
			if !f.CanSet() {
				continue
			}
			leaves(t, path+"."+v.Type().Field(i).Name, f, fn)
		}
		return
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Struct && v.Type() != reflect.TypeFor[ddl.Script]() || v.Type() == reflect.TypeFor[ddl.Script]() {
			if v.Len() == 0 {
				t.Fatalf("%s is empty, so its fields are not set", path)
			}
			for i := range v.Len() {
				leaves(t, path+"["+strconv.Itoa(i)+"]", v.Index(i), fn)
			}
			return
		}
	}
	if v.IsZero() {
		t.Fatalf("%s is not set in the every-field file", path)
	}
	fn(path, func() { v.Set(reflect.Zero(v.Type())) })
}

// TestFileHash_CoversEveryField zeroes each leaf field of a file that sets
// them all and requires the hash to move, so a field Op, DataCheck, Rebuild
// or ddl.Statement gains is covered by migrations.sum or fails here.
func TestFileHash_CoversEveryField(t *testing.T) {
	full := everyFieldFile().Hash()
	n := 0
	f0 := everyFieldFile()
	leaves(t, "File", reflect.ValueOf(&f0), func(path string, _ func()) {
		n++
		f := everyFieldFile()
		var found bool
		leaves(t, "File", reflect.ValueOf(&f), func(p string, zero func()) {
			if p == path {
				zero()
				found = true
			}
		})
		if !found {
			t.Fatalf("%s not found again", path)
		}
		if f.Hash() == full {
			t.Errorf("zeroing %s does not move the file's hash", path)
		}
	})
	if n < 30 {
		t.Fatalf("the walk found %d fields; it is not walking the file", n)
	}
}

// TestFileHash_UnchangedWithoutACollation pins the hash of the every-field
// file with no DataCheck.Collation, DataCheck.From, DataCheck.Collations,
// DataCheck.NullsNotDistinct, DataCheck.Exprs or DataCheck.Settings, no Rebuild.Adds or Rebuild.Drops
// and no Op.LeavesTables or Op.Drops to the one it had
// before any of them existed, so every file written by an earlier release still matches
// the hash its ledger row was recorded under (V6: a changed hash is
// ErrChecksumMismatch on every database that applied it).
func TestFileHash_UnchangedWithoutACollation(t *testing.T) {
	f := everyFieldFile()
	f.Ops[0].Checks[0].Collation, f.Ops[0].Checks[0].From, f.Ops[0].Checks[0].Collations = "", "", nil
	f.Ops[0].Checks[0].NullsNotDistinct, f.Ops[0].Checks[0].Exprs, f.Ops[0].Checks[0].Settings = false, nil, nil
	f.Ops[0].Rebuild.Adds, f.Ops[0].Rebuild.Drops = nil, nil
	f.Ops[0].LeavesTables, f.Ops[0].Drops = false, nil
	const before = "h1:2bd53bff924fdc6f80fbc4f435e04225f53af95b88a5044bfcb98addb41ab625"
	if got := f.Hash(); got != before {
		t.Fatalf("a file with no collation hashes %s, want %s as before DataCheck.Collation", got, before)
	}
}

// TestGenerate_WritesEveryField generates the every-field file and requires
// each leaf field's name in the source, the source to be formatted Go, and
// index.go to list it; a field the writer leaves out fails here.
func TestGenerate_WritesEveryField(t *testing.T) {
	f := everyFieldFile()
	src, err := GenerateFile(f, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	leaves(t, "File", reflect.ValueOf(&f), func(path string, _ func()) {
		name := path[strings.LastIndex(path, ".")+1:]
		if !strings.Contains(text, "\t"+name+":") && !strings.Contains(text, "{"+name+":") {
			t.Errorf("the generated file does not write %s:\n%s", path, text)
		}
	})
	if !strings.HasPrefix(text, generatedHeader) || !strings.Contains(text, "var m20261209100000 = migrate.File{") {
		t.Fatalf("the generated file:\n%s", text)
	}
	if !strings.Contains(text, "`CREATE TABLE \"w\" (\n  \"id\" bigint\n)`") {
		t.Fatalf("multi-line SQL is not written as a raw literal:\n%s", text)
	}
	idx, err := GenerateIndex(Directory{Engine: EnginePostgres, Files: []File{f}}, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(idx), "m20261209100000,") || !strings.Contains(string(idx), "Engine: migrate.EnginePostgres") {
		t.Fatalf("index.go:\n%s", idx)
	}
	f.Ops[0].Kind = ChangeKind(200)
	if _, err := GenerateFile(f, "migrations"); !errors.Is(err, errNoConstant) {
		t.Fatalf("a kind with no constant: %v, want errNoConstant", err)
	}
}

// TestGenerate_NamesEveryConstant holds the generator's constant tables to
// the closed sets: every change kind and row kind has its constant.
func TestGenerate_NamesEveryConstant(t *testing.T) {
	for k := range changeKindNames {
		if _, ok := changeKindConsts[k]; !ok {
			t.Errorf("change kind %s has no constant in the generator", k)
		}
	}
	for _, k := range []RowKind{RowMigration, RowBaseline, RowState, RowChange, RowExtension, RowStatement, RowStep} {
		if _, ok := rowKindConsts[k]; !ok {
			t.Errorf("row kind %s has no constant in the generator", k)
		}
	}
	for k := CheckDuplicates; k <= lastCheckKind; k++ {
		if _, ok := checkKindConsts[k]; !ok {
			t.Errorf("check kind %d has no constant in the generator", k)
		}
	}
}

// TestCheckFiles_AMigrationThatLaterSaysWhatItDrops: a library may say
// Migration.OnlyDrops of a migration a file already holds, and the file
// passes the gate as it is.
func TestCheckFiles_AMigrationThatLaterSaysWhatItDrops(t *testing.T) {
	ctx := context.Background()
	cfg := Config{Dialect: pg.Dialect{}}
	c := versionedWidgets(cfg.Dialect, 1)
	dir := Directory{Engine: EnginePostgres}
	f, err := Diff(ctx, cfg, dir, DiffOptions{Name: "one", Now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}, c)
	if err != nil {
		t.Fatal(err)
	}
	dir.Files = append(dir.Files, f)
	m := Migration{Name: "look", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}
	c.Migrations = []Migration{m}
	if f, err = Diff(ctx, cfg, dir, DiffOptions{Name: "two", Now: time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)}, c); err != nil {
		t.Fatal(err)
	}
	dir.Files = append(dir.Files, f)
	c.Migrations = []Migration{m.OnlyDrops(ddl.TableConstraint{Table: sqlb.Table{Name: "widgets"}, Name: "widgets_old"})}
	if err := CheckFiles(ctx, cfg, dir, dir.Sum(), c); err != nil {
		t.Fatal(err)
	}
}

// TestCheckFiles_AndRebase runs the gate on a directory Diff wrote, then on
// each way it fails: a stale sum, definitions ahead of the files, a newest
// file edited, and two branches' files of one owner, which rebase mends.
func TestCheckFiles_AndRebase(t *testing.T) {
	ctx := context.Background()
	d := pg.Dialect{}
	cfg := Config{Dialect: d}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	a, err := Diff(ctx, cfg, Directory{}, DiffOptions{Name: "initial", Now: at}, versionedWidgets(d, 1))
	if err != nil {
		t.Fatal(err)
	}
	dir := Directory{Engine: EnginePostgres, Files: []File{a}}
	if err := CheckFiles(ctx, cfg, dir, dir.Sum(), versionedWidgets(d, 1)); err != nil {
		t.Fatal(err)
	}
	if err := CheckFiles(ctx, cfg, dir, []byte("h1:stale\n"), versionedWidgets(d, 1)); !errors.Is(err, ErrBadDirectory) {
		t.Fatalf("a stale sum: %v", err)
	}
	if err := CheckFiles(ctx, cfg, dir, nil, versionedWidgets(d, 2)); !errors.Is(err, ErrPending) {
		t.Fatalf("definitions ahead of the files: %v", err)
	}
	edited := Directory{Engine: EnginePostgres, Files: []File{a}}
	edited.Files[0].Ops = slices.Clone(a.Ops)
	edited.Files[0].Ops[0].SQL = ddl.Script{{SQL: "CREATE TABLE widgets (id bigint)", Transactional: true}}
	if err := CheckFiles(ctx, cfg, edited, nil, versionedWidgets(d, 1)); !errors.Is(err, ErrRendersDifferently) {
		t.Fatalf("an edited newest file: %v", err)
	}
	// A newest file from before a check of the rows was written is not
	// refused for it; one whose own check was edited is.
	lower, err := Diff(ctx, cfg, dir, DiffOptions{Name: "lower", Now: at.Add(time.Hour)}, versionedLower(2))
	if err != nil {
		t.Fatal(err)
	}
	byExpr := func(c DataCheck) bool { return len(c.Exprs) > 0 }
	i := slices.IndexFunc(lower.Ops, func(op Op) bool { return slices.ContainsFunc(op.Checks, byExpr) })
	if i < 0 {
		t.Fatalf("no check of the expression's rows in %+v", lower.Ops)
	}
	older := Directory{Engine: EnginePostgres, Files: []File{a, lower}}
	older.Files[1].Ops = slices.Clone(lower.Ops)
	older.Files[1].Ops[i].Checks = nil
	if err := CheckFiles(ctx, cfg, older, nil, versionedLower(2)); err != nil {
		t.Fatalf("a file without the check: %v", err)
	}
	older.Files[1].Ops[i].Checks = checks{{Kind: CheckDuplicates, Table: lower.Ops[i].Checks[0].Table, Name: "widgets_lower", Exprs: []string{"1"}}}
	if err := CheckFiles(ctx, cfg, older, nil, versionedLower(2)); !errors.Is(err, ErrRendersDifferently) {
		t.Fatalf("a file with another check: %v", err)
	}
	// Two branches from a: one adds color (generation 2), the other a size
	// column (generation 2); merged, the definitions have both (3).
	color, err := Diff(ctx, cfg, dir, DiffOptions{Name: "color", Now: at.Add(time.Hour)}, versionedWidgets(d, 2))
	if err != nil {
		t.Fatal(err)
	}
	size, err := Diff(ctx, cfg, dir, DiffOptions{Name: "size", Now: at.Add(2 * time.Hour)}, versionedSize(2, false))
	if err != nil {
		t.Fatal(err)
	}
	one := Directory{Engine: EnginePostgres, Files: []File{a, color}}
	two := Directory{Engine: EnginePostgres, Files: []File{a, size}}
	if firstLine(string(one.Sum())) == firstLine(string(two.Sum())) {
		t.Fatal("two branches' sums share their total line, so git would not stop their merge")
	}
	merged := Directory{Engine: EnginePostgres, Files: []File{a, color, size}}
	if err := CheckFiles(ctx, cfg, merged, nil, versionedSize(3, true)); !errors.Is(err, ErrPending) {
		t.Fatalf("the merged directory before the rebase: %v, want ErrPending", err)
	}
	rebased, err := Rebase(ctx, cfg, merged, size.Version, DiffOptions{Now: at.Add(3 * time.Hour)}, versionedSize(3, true))
	if err != nil {
		t.Fatal(err)
	}
	if rebased.Name != "size" || rebased.Version != "20261209130000" || len(rebased.Ops) != 2 || !strings.Contains(rebased.Ops[0].SQL[0].SQL, `"size"`) {
		t.Fatalf("the rebased file: %+v", rebased)
	}
	mended := Directory{Engine: EnginePostgres, Files: []File{a, color, rebased}}
	if err := CheckFiles(ctx, cfg, mended, mended.Sum(), versionedSize(3, true)); err != nil {
		t.Fatal(err)
	}
}

// versionedSize is widgets at gen with a size column, and color too when
// withColor.
func versionedSize(gen int, withColor bool) Contribution {
	t := sqlb.Table{Name: "widgets"}
	id, name := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "name")
	cols := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(name).Default("")}
	if withColor {
		cols = append(cols, ddl.Column(sqlb.Col[*string](t, "color")))
	}
	cols = append(cols, ddl.Column(sqlb.Col[*int64](t, "size")))
	table := pg.CreateTable(t).Columns(cols).Clause(pg.PrimaryKey(id)).Index(pg.CreateIndex(pg.Index{Name: "widgets_by_name"}, t).OnColumns(name))
	return Contribution{Owner: "acme/widgets", Generation: gen, Tables: []Table{table}}
}

// versionedLower is versionedWidgets' first generation at gen with a unique
// index over lower(name).
func versionedLower(gen int) Contribution {
	t := sqlb.Table{Name: "widgets"}
	id, name := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "name")
	table := pg.CreateTable(t).Columns([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name).Default("")}).Clause(pg.PrimaryKey(id)).
		Index(pg.CreateIndex(pg.Index{Name: "widgets_by_name"}, t).OnColumns(name), pg.CreateIndex(pg.Index{Name: "widgets_lower"}, t).Unique().On(pg.IndexExpr(sqlb.Lower(name))))
	return Contribution{Owner: "acme/widgets", Generation: gen, Tables: []Table{table}}
}

// TestDiff_VersionSortsLast: a file generated in the same second as the
// newest, or on a clock behind it, gets the version one second after it.
func TestDiff_VersionSortsLast(t *testing.T) {
	ctx := context.Background()
	d := pg.Dialect{}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	first, err := Diff(ctx, Config{Dialect: d}, Directory{}, DiffOptions{Name: "initial", Now: at}, versionedWidgets(d, 1))
	if err != nil {
		t.Fatal(err)
	}
	dir := Directory{Engine: EnginePostgres, Files: []File{first}}
	for _, now := range []time.Time{at.Add(500 * time.Millisecond), at.Add(-time.Hour)} {
		f, err := Diff(ctx, Config{Dialect: d}, dir, DiffOptions{Name: "color", Now: now}, versionedWidgets(d, 2))
		if err != nil || f.Version != "20261209100001" {
			t.Fatalf("now %s: version %s (%v), want 20261209100001", now, f.Version, err)
		}
	}
}

// TestOp_CarriesEveryChangeField sets every field of a change and requires
// it back from its operation: a field the change struct gains that opOf and
// Op.change do not carry fails here, so a versioned file never drops what a
// run reads. step and file are exempt: a step is looked up by its owner,
// name and version (or is the view check CheckViews names), file is what Up
// attaches while it applies, and moved asks for a new plan, which a file,
// whose operations are fixed, has none of: its CREATE EXTENSION IF NOT EXISTS
// is run and recorded either way.
func TestOp_CarriesEveryChangeField(t *testing.T) {
	exempt := map[string]bool{"step": true, "file": true, "moved": true}
	var c change
	v := reflect.ValueOf(&c).Elem()
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		f := reflect.NewAt(v.Field(i).Type(), v.Field(i).Addr().UnsafePointer()).Elem()
		switch {
		case exempt[name]:
			continue
		case name == "kind":
			c.kind = RowChange
		case name == "changeKind":
			c.changeKind = ChangeAddIndex
		case name == "effect":
			c.effect = EffectBreaking
		case name == "script" || name == "text":
			f.Set(reflect.ValueOf(ddl.Script{{SQL: name, Transactional: true}}))
		case name == "drops":
			c.drops = []string{name}
		case name == "check":
			c.check = checks{{Kind: CheckNulls, Table: "t", Column: "c"}}
		case name == "rebuild":
			c.rebuild = &rebuildSpec{table: "t", declaredIndexes: []string{"i"}, loses: []string{"l"}, adds: []RebuildColumn{{Name: "a", Definition: "text", Default: "1"}}}
		case f.Kind() == reflect.String:
			f.SetString(name)
		case f.Kind() == reflect.Bool:
			f.SetBool(true)
		case f.Kind() == reflect.Int || f.Kind() == reflect.Int64:
			f.SetInt(7)
		default:
			t.Fatalf("change.%s is of a kind this test cannot set (%s); set it here", name, f.Kind())
		}
	}
	back, err := opOf(c).change(Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if back.step == nil {
		t.Fatal("CheckViews did not give the view check back")
	}
	back.step = nil
	if !reflect.DeepEqual(back, c) {
		t.Fatalf("a change through its operation:\n%+v\nwant:\n%+v", back, c)
	}
}
