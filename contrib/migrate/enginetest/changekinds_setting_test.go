package enginetest

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// ChangeAlterSetting, what a definition says of a table or an object of it that
// schema's types have no field for, changed in place. Each setting's change is
// the walk's (walk_test.go); these are what the walk does not show: the rows
// kept, the rows that refuse a change, settings beside another change, under a
// rename, and set by a hand-written migration.

// TestChangeAlterSetting_Postgres changes settings of a table, a column, two
// indexes and a foreign key in one release, each by its own statement, and
// keeps the rows; then renames the column and the index, which changes no
// setting; then changes the column's type, which on Postgres would give it the
// new type's storage.
func TestChangeAlterSetting_Postgres(t *testing.T) {
	x := walkPostgres(t)
	ctx, cfg := t.Context(), x.config()
	size := func(column, typ string) func(sqlb.Table) ddl.ColumnSpec {
		return func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[*string](w, column)).As(ddl.RawType[*string](typ))
		}
	}
	stored := func(w sqlb.Table, column string) pg.TableClause {
		return pg.ColumnStorage(sqlb.Col[string](w, column), pg.StorageExternal)
	}
	gin := func(name string, params ...pg.IndexParam) func(sqlb.Table) *pg.CreateIndexReady {
		return func(w sqlb.Table) *pg.CreateIndexReady {
			return pg.CreateIndex(pg.Index{Name: name}, w).On(pg.IndexKey(sqlb.Col[string](w, "words"))).Using(pg.GIN).With(params...)
		}
	}
	rest := []any{
		pgClause(func(sqlb.Table) pg.TableClause { return pg.TableStorage(pg.IntParameter("fillfactor", 80)) }),
		pgUnique(func(u pg.UniqueClause) pg.UniqueClause { return u.With(pg.IntParameter("fillfactor", 70)) }),
	}
	plain := pgTable(size("size", "varchar(40)"), pgUnique(nil), gin("wlk_ix"))
	set := pgTable(append(slices.Clone(rest), size("size", "varchar(40)"), gin("wlk_ix", pg.NewIndexParam("fastupdate", 0)),
		pgClause(func(w sqlb.Table) pg.TableClause { return stored(w, "size") }))...)

	db := freshAutoDB(t, x.e, walkPrefix)
	if _, err := migrate.Auto(ctx, db, cfg, x.at(1, plain)...); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO wlk_widgets (id, name, size) VALUES (1, 'bolt', 'm')")
	res, err := migrate.Auto(ctx, db, cfg, x.at(2, set)...)
	want := []string{`alter setting table "wlk_widgets"`, `alter setting table "wlk_widgets" column "size"`, `alter setting table "wlk_widgets" index "wlk_con"`, `alter setting table "wlk_widgets" index "wlk_ix"`}
	got := appliedKinds(res)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("applied %q, %v, want %q", got, err, want)
	}
	external := func(column string) {
		t.Helper()
		if s := scalarOf(t, db, "SELECT attstorage::text || (SELECT count(*) FROM wlk_widgets) FROM pg_attribute WHERE attrelid = 'wlk_widgets'::regclass AND attname = '"+column+"'"); s != "e1" {
			t.Errorf("%s's storage and the rows are %s, want e1", column, s)
		}
	}
	external("size")

	// pgTable has no column of the new name.
	renamed := func(gen int, typ string) []migrate.Contribution {
		w := widgetsT(walkPrefix)
		cs := x.at(gen, func(w sqlb.Table) migrate.Table {
			cols := []ddl.ColumnSpec{ddl.Column(sqlb.Col[int64](w, "id")), ddl.Column(sqlb.Col[string](w, "name")), size("length", typ)(w), ddl.Column(sqlb.Col[int32](w, "n")).Default(0),
				ddl.Column(sqlb.Col[*int64](w, "note")), ddl.Column(sqlb.Col[*string](w, "doc")).As(ddl.RawType[*string]("jsonb")), ddl.Column(sqlb.Col[*string](w, "words")).As(ddl.RawType[*string]("tsvector")),
				ddl.Column(sqlb.Col[*string](w, "during")).As(ddl.RawType[*string]("int4range"))}
			clauses := []pg.TableClause{pg.PrimaryKey(sqlb.Col[int64](w, "id")), stored(w, "length")}
			for _, c := range rest {
				clauses = append(clauses, c.(pgClause)(w))
			}
			return pg.CreateTable(w).Columns(cols).Clause(clauses...).Index(gin("wlk_words", pg.NewIndexParam("fastupdate", 0))(w))
		})
		cs[0].Renames = []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](w, "length"), "size"), migrate.RenameIndex(gin("wlk_words")(w), "wlk_ix")}
		return cs
	}
	res, err = migrate.Auto(ctx, db, cfg, renamed(3, "varchar(40)")...)
	if err != nil || slices.ContainsFunc(appliedKinds(res), func(k string) bool { return !strings.HasPrefix(k, "rename ") }) {
		t.Fatalf("the renames applied %q, %v", appliedKinds(res), err)
	}
	external("length")
	if _, err = migrate.Auto(ctx, db, cfg, renamed(4, "text")...); err != nil {
		t.Fatal(err)
	}
	external("length")
}

// TestChangeAlterSetting_MySQL enforces a check its rows break: refused, and
// made once they do not. An index made invisible keeps its definition.
func TestChangeAlterSetting_MySQL(t *testing.T) {
	x := walkMySQL()
	ctx, cfg := t.Context(), x.config()
	check := func(with func(c mysql.CheckClause) mysql.CheckClause, o ...mysql.IndexOption) walkTables {
		return myTable(func(w sqlb.Table) mysql.TableClause {
			return with(mysql.Check(mysql.TableConstraint{Table: w, Name: "wlk_con"}, sqlb.Greater(sqlb.Col[int32](w, "n"), 1)))
		}, myIndex("name", nil, func(ix *mysql.CreateIndexReady) *mysql.CreateIndexReady {
			if len(o) > 0 {
				ix = ix.With(o[0], o[1:]...)
			}
			return ix
		}))
	}
	same := func(c mysql.CheckClause) mysql.CheckClause { return c }
	db := freshAutoDB(t, x.e, walkPrefix)
	if _, err := migrate.Auto(ctx, db, cfg, x.at(1, check(mysql.CheckClause.NotEnforced))...); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO wlk_widgets (id, name, n) VALUES (1, 'bolt', 0)")
	if _, err := migrate.Auto(ctx, db, cfg, x.at(2, check(same))...); !errors.Is(err, migrate.ErrCheckViolated) {
		t.Fatalf("enforcing a check a row breaks: %v", err)
	}
	mustExec(t, db, "UPDATE wlk_widgets SET n = 2")
	res, err := migrate.Auto(ctx, db, cfg, x.at(2, check(same, mysql.IndexInvisible()))...)
	want := []string{`alter setting table "wlk_widgets" check "wlk_con"`, `alter setting table "wlk_widgets" index "wlk_ix"`}
	got := appliedKinds(res)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("applied %q, %v, want %q", got, err, want)
	}
}

// TestChangeAlterSetting_SQLite makes a table STRICT: with a row of another
// type the rebuild fails and the table is as it was, and without it the rows
// are kept.
func TestChangeAlterSetting_SQLite(t *testing.T) {
	x := walkSQLite()
	ctx, cfg := t.Context(), x.config()
	db := freshAutoDB(t, x.e, walkPrefix)
	strict := liteTable(func(sqlb.Table) sqliteddl.TableClause { return sqliteddl.Strict() })
	if _, err := migrate.Auto(ctx, db, cfg, x.at(1, liteTable())...); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO wlk_widgets (id, name, n) VALUES (1, 'bolt', 'many')")
	was := x.facts(t, db)
	if _, err := migrate.Auto(ctx, db, cfg, x.at(2, strict)...); err == nil {
		t.Fatal("a row of another type was taken into a STRICT table")
	}
	x.same(t, "after the refused rebuild", x.facts(t, db), was)
	mustExec(t, db, "UPDATE wlk_widgets SET n = 2")
	res, err := migrate.Auto(ctx, db, cfg, x.at(2, strict)...)
	if err != nil || !strings.Contains(res.Applied.Text(), "alter setting") || scalarOf(t, db, "SELECT count(*) FROM wlk_widgets") != "1" {
		t.Fatalf("%v\n%s", err, res.Applied.Text())
	}
}

// handWritten is x's release gen with a hand-written migration running sql.
func handWritten(x walkEngine, gen int, tb walkTables, sql string) []migrate.Contribution {
	cs := x.at(gen, tb)
	cs[0].Migrations = []migrate.Migration{{Name: "0001_by_hand", Script: ddl.Script{{SQL: sql, Transactional: true}}}}
	return cs
}

// TestSettings_ByHandInFiles_Postgres: what a hand-written migration sets and
// no definition states is left in place by the files written after it, as on a
// database.
func TestSettings_ByHandInFiles_Postgres(t *testing.T) {
	x := walkPostgres(t)
	cfg := x.config()
	const byHand = "ALTER TABLE wlk_widgets SET (autovacuum_vacuum_scale_factor = 0.01), ALTER COLUMN size SET STORAGE EXTERNAL"
	dir := migrate.Directory{Engine: migrate.Engine(x.e.name)}
	dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, x.at(1, pgTable()))}
	dir.Files = append(slices.Clone(dir.Files), diffRelease(t, cfg, dir, 1, handWritten(x, 2, pgTable(), byHand)))
	if f := diffRelease(t, cfg, dir, 2, handWritten(x, 2, pgTable(), byHand)); len(f.Ops) != 0 {
		t.Errorf("Diff wrote %s", opsText(f))
	}
	// Once a definition states it, it is the definition's.
	stated := pgTable(pgClause(func(w sqlb.Table) pg.TableClause {
		return pg.ColumnStorage(sqlb.Col[string](w, "size"), pg.StorageExternal)
	}))
	dir.Files = append(slices.Clone(dir.Files), diffRelease(t, cfg, dir, 2, handWritten(x, 3, stated, byHand)))
	last := opsText(dir.Files[2])
	if strings.Contains(last, "alter setting") {
		t.Errorf("Diff changes what the files have: %s", last)
	}
	if f := opsText(diffRelease(t, cfg, dir, 3, handWritten(x, 4, pgTable(), byHand))); !strings.Contains(f, `column "size" alter setting`) {
		t.Errorf("Diff does not take back what the definition stated: %s", f)
	}
}

// TestSettings_ByHandInFiles_MySQL: a column a hand-written migration gave ON
// UPDATE is not restated without it: Up stops before the MODIFY COLUMN that
// would drop it.
func TestSettings_ByHandInFiles_MySQL(t *testing.T) {
	x := walkMySQL()
	cfg := x.config()
	at := func(typ string) walkTables {
		return myTable(func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[*string](w, "at")).As(ddl.RawType[*string](typ))
		})
	}
	const byHand = "ALTER TABLE wlk_widgets MODIFY COLUMN `at` DATETIME ON UPDATE CURRENT_TIMESTAMP"
	db := freshAutoDB(t, x.e, walkPrefix)
	dir := migrate.Directory{Engine: migrate.Engine(x.e.name)}
	for i, cs := range [][]migrate.Contribution{x.at(1, at("DATETIME")), handWritten(x, 2, at("DATETIME"), byHand)} {
		dir.Files = append(slices.Clone(dir.Files), diffRelease(t, cfg, dir, i, cs))
		if _, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, cs...); err != nil {
			t.Fatal(err)
		}
	}
	next := handWritten(x, 3, at("DATETIME(3)"), byHand)
	f, err := migrate.Diff(t.Context(), cfg, dir, migrate.DiffOptions{Name: "release"}, next...)
	if err == nil {
		dir.Files = append(slices.Clone(dir.Files), f)
		_, err = migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, next...)
	}
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "on update") {
		t.Errorf("the change that drops ON UPDATE: %v%s", err, opsText(f))
	}
	if s := scalarOf(t, db, "SELECT extra FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'wlk_widgets' AND column_name = 'at'"); !strings.Contains(s, "on update") {
		t.Errorf("the column is now %q", s)
	}
}

// TestSettings_OfAnotherOwner_Postgres: the settings of an index an extension
// adds to another owner's table are the extension's, and those of a table that
// moves go with it: each at rest for both owners, and changed by its own.
func TestSettings_OfAnotherOwner_Postgres(t *testing.T) {
	x := walkPostgres(t)
	w := widgetsT(walkPrefix)
	extended := func(gen int, params ...pg.IndexParam) []migrate.Contribution {
		color := sqlb.Col[*string](w, "color")
		return append(x.at(1, pgTable(pgClause(func(sqlb.Table) pg.TableClause { return pg.TableStorage(pg.IntParameter("fillfactor", 80)) }))), migrate.Contribution{
			Owner: "acme/plugin", Generation: gen, After: []string{"acme/widgets"}, Extend: []migrate.TableExtension{{Table: w, Columns: []ddl.ColumnSpec{ddl.Column(color)},
				Indexes: []migrate.ExtensionIndex{pg.CreateIndex(pg.Index{Name: "wlk_color"}, w).OnColumns(color).With(params...)}}},
		})
	}
	db := takeReleases(t, x.e, walkPrefix, releasesConfig{}, extended(1), extended(2, pg.NewIndexParam("fillfactor", 70)), extended(3, pg.NewIndexParam("fillfactor", 60)), extended(4))
	if def := indexDef(t, db, "wlk_color"); strings.Contains(def, "fillfactor") {
		t.Errorf("the extension's index is %s", def)
	}

	stored := pgTable(pgClause(func(w sqlb.Table) pg.TableClause {
		return pg.ColumnStorage(sqlb.Col[string](w, "size"), pg.StorageExternal)
	}))
	held := func(owner string, gen int, tb walkTables, moves ...migrate.Move) []migrate.Contribution {
		return []migrate.Contribution{{Owner: owner, Generation: gen, Tables: []migrate.Table{tb(w)}, Moves: moves}}
	}
	moved := migrate.MovedFrom(w, "acme/plugin")
	db = takeReleases(t, x.e, walkPrefix, releasesConfig{}, held("acme/plugin", 1, stored), held("acme/core", 1, stored, moved), held("acme/core", 2, pgTable(), moved))
	if s := scalarOf(t, db, "SELECT attstorage::text FROM pg_attribute WHERE attrelid = 'wlk_widgets'::regclass AND attname = 'size'"); s != "x" {
		t.Errorf("the moved column's storage is %s, want x", s)
	}
}
