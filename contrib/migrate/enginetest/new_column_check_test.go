package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// withNewColumns is prefix's widgets table on e with more columns and
// constraints than its first release had.
func withNewColumns(e autoEngine, prefix string, columns []ddl.ColumnSpec, constraints ...ddl.Constraint) migrate.Table {
	switch ct := e.widgets(prefix, columns...).(type) {
	case *ddl.CreateTableReady[pg.Dialect]:
		return ct.Constraint(constraints...)
	case *ddl.CreateTableReady[mysql.Dialect]:
		return ct.Constraint(constraints...)
	case *ddl.CreateTableReady[sqliteddl.Dialect]:
		return ct.Constraint(constraints...)
	}
	return nil
}

// TestAuto_CheckOverANewColumn is a release that adds a column and a table
// check over it to a table that has rows. The rows are judged by the values
// the release gives them, the new column's default or NULL, on every engine:
// a default the check takes and a NULL let the change run, whether the check
// reads one new column, two, or a new and an old one, and a second start
// changes nothing. A row that does break the check, by the default itself or
// by its old column, is refused naming the check and the row; a table with
// no rows takes any default. SQLite read the check before the column existed,
// where a quoted name that is no column is a string, and refused them all.
func TestAuto_CheckOverANewColumn(t *testing.T) {
	const prefix = "nc"
	w := widgetsT(prefix)
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	stage, tier := sqlb.Col[string](w, "stage"), sqlb.Col[*string](w, "tier")
	level := sqlb.Col[int64](w, "level")
	staged := func(def string) ddl.ColumnSpec { return ddl.Column(stage).Default(def) }
	leveled := ddl.Column(level).Default(int64(2))
	nullable := ddl.Column(tier)
	check := func(p sqlb.Predicate) ddl.Constraint {
		return ddl.Check(ddl.TableConstraint{Table: w, Name: prefix + "_widgets_known"}, p)
	}
	inStages := sqlb.In(stage, "draft", "shown")
	for _, c := range []struct {
		name    string
		columns []ddl.ColumnSpec
		check   sqlb.Predicate
		empty   bool
		// breaks is the id of the row the check refuses, 0 for none.
		breaks int
		// bad is an UPDATE's SET clause the added check must refuse.
		bad string
	}{
		{name: "constant default", columns: []ddl.ColumnSpec{staged("draft")}, check: inStages, bad: "stage = 'gone'"},
		{name: "numeric default", columns: []ddl.ColumnSpec{leveled}, check: sqlb.Less(level, 3), bad: "level = 3"},
		{name: "nullable without a default", columns: []ddl.ColumnSpec{nullable}, check: sqlb.In(tier, ptr("free"), ptr("pro")), bad: "tier = 'gold'"},
		{name: "old and new column", columns: []ddl.ColumnSpec{staged("draft")}, check: sqlb.And(inStages, sqlb.Greater(name, "")), bad: "name = ''"},
		{name: "two new columns", columns: []ddl.ColumnSpec{staged("draft"), leveled}, check: sqlb.And(inStages, sqlb.Less(level, 3)), bad: "level = 3"},
		{name: "default outside the check", columns: []ddl.ColumnSpec{staged("gone")}, check: inStages, breaks: 1},
		{name: "old column breaks it", columns: []ddl.ColumnSpec{staged("draft")}, check: sqlb.And(inStages, sqlb.Less(id, 2)), breaks: 2},
		{name: "one of two new columns breaks it", columns: []ddl.ColumnSpec{staged("draft"), leveled}, check: sqlb.And(inStages, sqlb.Less(level, 2)), breaks: 1},
		{name: "no rows", columns: []ddl.ColumnSpec{staged("gone")}, check: inStages, empty: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachAutoEngine(t, prefix, func(t *testing.T, e autoEngine, db *sql.DB) {
				ctx := context.Background()
				cfg := autoConfig(e, prefix)
				if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, prefix, 1)); err != nil {
					t.Fatal(err)
				}
				if !c.empty {
					seedWidgets(t, e, db, prefix)
				}
				next := migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{withNewColumns(e, prefix, c.columns, check(c.check))}}
				res, err := migrate.Auto(ctx, db, cfg, next)
				if c.breaks != 0 {
					row := "= (" + strconv.Itoa(c.breaks) + ")"
					if !errors.Is(err, migrate.ErrCheckViolated) || !strings.Contains(err.Error(), `"nc_widgets_known"`) || !strings.Contains(err.Error(), row) {
						t.Fatalf("want ErrCheckViolated naming the check and the row %s, got %v\n%s", row, err, res.Applied.Text())
					}
					widgetsIntact(t, e, db, prefix)
					if e.name == render.DialectSQLite {
						if made := liteSQL(t, db, prefix+"_widgets"); strings.Contains(made, "stage") {
							t.Errorf("a refused rebuild left the new column: %s", made)
						}
					}
					return
				}
				if err != nil {
					t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
				}
				if !c.empty {
					widgetsIntact(t, e, db, prefix)
					if _, err := db.Exec("UPDATE " + e.d.QuoteIdent(prefix+"_widgets") + " SET " + c.bad + " WHERE id = 1"); err == nil {
						t.Errorf("SET %s was stored; the check did not arrive", c.bad)
					}
				}
				if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
					t.Errorf("the plan afterwards:\n%s", text)
				}
				again, err := migrate.Auto(ctx, db, cfg, next)
				if err != nil || len(again.Applied) != 0 {
					t.Errorf("a second start applied\n%s%v", again.Applied.Text(), err)
				}
			})
		})
	}
}

// TestRebuild_SQLiteChecksReadTheNewColumns runs every data check of rows a
// rebuild has over columns the same rebuild adds, which the table holds only
// for the checks: a default computed for each row, a collation of the
// column's own, a generated column, a UNIQUE constraint and a foreign key,
// each let through when the rows keep it and refused naming what breaks it.
// The rows end with the values the declaration gives them, and a trigger on
// the table neither fires nor is lost.
func TestRebuild_SQLiteChecksReadTheNewColumns(t *testing.T) {
	const prefix = "sn"
	w := widgetsT(prefix)
	name := sqlb.Col[string](w, "name")
	stage, label := sqlb.Col[string](w, "stage"), sqlb.Col[string](w, "label")
	parent := sqlb.Col[*int64](w, "parent_id")
	lower := func(s string) sqlb.Expr[string] { return sqlb.Lower(sqlb.Literal[string]("'" + s + "'")) }
	con := func(suffix string) ddl.TableConstraint {
		return ddl.TableConstraint{Table: w, Name: prefix + "_widgets_" + suffix}
	}
	inStages := ddl.Check(con("known"), sqlb.In(stage, "draft", "shown"))
	token := ddl.Column(sqlb.Col[string](w, "token")).DefaultExpr(sqlb.Literal[string]("hex(randomblob(16))"))
	shape := func(build func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady) migrate.Contribution {
		next := liteShop{}.at(prefix, 2)
		next.Tables[0] = build(next.Tables[0].(*sqliteddl.CreateTableReady))
		return next
	}
	for _, c := range []struct {
		name string
		next migrate.Contribution
		kind migrate.ChangeKind
		// want is the refusal, nil for none, and names what it says.
		want  error
		names string
		// holds is a condition both rows meet afterwards.
		holds string
	}{
		{name: "expression default", kind: migrate.ChangeAddColumn, holds: "stage = 'draft'",
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(stage).DefaultExpr(lower("DRAFT"))).Constraint(inStages)
			})},
		{name: "expression default outside the check", want: migrate.ErrCheckViolated, names: `(id) = (1)`,
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(stage).DefaultExpr(lower("GONE"))).Constraint(inStages)
			})},
		{name: "collation of the column", kind: migrate.ChangeAddCheck, holds: "stage = 'draft'",
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(stage).Default("DRAFT")).Clause(sqliteddl.ColumnCollate(stage, sqliteddl.NoCase)).Constraint(inStages)
			})},
		{name: "generated column", kind: migrate.ChangeAddCheck, holds: "label = upper(name)",
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(label)).Clause(sqliteddl.GeneratedVirtual(label, sqlb.Upper(name))).Constraint(ddl.Check(con("label"), sqlb.In(label, "BOLT", "NUT")))
			})},
		{name: "generated column outside the check", want: migrate.ErrCheckViolated, names: `(id) = (2)`,
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(label)).Clause(sqliteddl.GeneratedVirtual(label, sqlb.Upper(name))).Constraint(ddl.Check(con("label"), sqlb.In(label, "BOLT")))
			})},
		{name: "unique, nullable", kind: migrate.ChangeAddIndex, holds: "parent_id IS NULL",
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(parent)).Clause(sqliteddl.Unique(parent).Named(con("key")))
			})},
		{name: "unique, a default of each row's own", kind: migrate.ChangeAddColumn, holds: "length(token) = 32",
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(token).Clause(sqliteddl.Unique(sqlb.Col[string](w, "token")).Named(con("key")))
			})},
		{name: "unique, one default for every row", want: migrate.ErrDuplicateKeys, names: "2 rows hold",
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(stage).Default("draft")).Clause(sqliteddl.Unique(stage).Named(con("key")))
			})},
		{name: "foreign key, nullable", kind: migrate.ChangeAddForeignKey, holds: "parent_id IS NULL",
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(parent)).Clause(sqliteddl.ForeignKey(con("parent_fk"), sqliteddl.RefPair(parent, sqlb.Col[*int64](w, "id"))))
			})},
		{name: "foreign key, a default no row has", want: migrate.ErrOrphanRows, names: `("9")`,
			next: shape(func(ct *sqliteddl.CreateTableReady) *sqliteddl.CreateTableReady {
				return ct.Column(ddl.Column(parent).Default(ptr(int64(9)))).Clause(sqliteddl.ForeignKey(con("parent_fk"), sqliteddl.RefPair(parent, sqlb.Col[*int64](w, "id"))))
			})},
	} {
		t.Run(c.name, func(t *testing.T) {
			db, cfg := liteStart(t, prefix, liteShop{})
			liteExec(t, db, `CREATE TABLE "sn_log" (widget_id INTEGER)`,
				`CREATE TRIGGER "sn_logged" AFTER UPDATE ON "sn_widgets" BEGIN INSERT INTO "sn_log" VALUES (new.id); END`)
			if c.want != nil {
				liteRefused(t, db, cfg, prefix, c.next, c.want, c.names)
			} else {
				liteApply(t, db, cfg, prefix, "", c.next, c.kind)
				var n int
				if err := db.QueryRow(`SELECT count(*) FROM "sn_widgets" WHERE ` + c.holds).Scan(&n); err != nil || n != 2 {
					t.Errorf("%d rows hold %s (%v), want 2", n, c.holds, err)
				}
			}
			if liteSQL(t, db, "sn_logged") == "" {
				t.Error("the trigger is gone")
			}
			var fired int
			if err := db.QueryRow(`SELECT count(*) FROM "sn_log"`).Scan(&fired); err != nil || fired != 0 {
				t.Errorf("the run fired the trigger %d times (%v)", fired, err)
			}
		})
	}
}

// TestVersioned_CheckOverANewColumn_SQLite is the same release as a versioned
// file: Up judges the rows by the new column's default as Auto does, and
// refuses a default outside the check.
func TestVersioned_CheckOverANewColumn_SQLite(t *testing.T) {
	const prefix = "vn"
	e := autoEngines()[render.DialectSQLite]
	ctx := context.Background()
	cfg := autoConfig(e, prefix)
	w := widgetsT(prefix)
	stage := sqlb.Col[string](w, "stage")
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for def, want := range map[string]error{"draft": nil, "gone": migrate.ErrCheckViolated} {
		t.Run(def, func(t *testing.T) {
			db := freshAutoDB(t, e, prefix)
			next := migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{withNewColumns(e, prefix,
				[]ddl.ColumnSpec{ddl.Column(stage).Default(def)}, ddl.Check(ddl.TableConstraint{Table: w, Name: "vn_widgets_known"}, sqlb.In(stage, "draft", "shown")))}}
			dir := migrate.Directory{Engine: migrate.EngineSQLite}
			for i, c := range []migrate.Contribution{widgetsAt(e, prefix, 1), next} {
				f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "release", Now: at.Add(time.Duration(i) * time.Hour)}, c)
				if err != nil {
					t.Fatal(err)
				}
				dir.Files = append(dir.Files, f)
				if err := migrate.CheckFiles(ctx, cfg, dir, dir.Sum(), c); err != nil {
					t.Fatal(err)
				}
				_, err = migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, c)
				if i == 0 {
					if err != nil {
						t.Fatal(err)
					}
					seedWidgets(t, e, db, prefix)
					continue
				}
				if !errors.Is(err, want) {
					t.Fatalf("Up: %v, want %v", err, want)
				}
			}
			widgetsIntact(t, e, db, prefix)
		})
	}
}
