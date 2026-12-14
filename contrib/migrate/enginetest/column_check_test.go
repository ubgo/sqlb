package enginetest

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// tierWidgets is the widgets table with a nullable tier column whose CHECK
// is declared inside it (ColumnOneOf) and allows values; on MySQL the column
// is spelled typ.
func tierWidgets(e autoEngine, prefix, typ string, values ...string) migrate.Table {
	w := widgetsT(prefix)
	id, name, tier := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"), sqlb.Col[*string](w, "tier")
	vals := make([]*string, len(values))
	for i := range values {
		vals[i] = &values[i]
	}
	con := ddl.TableConstraint{Table: w, Name: prefix + "_widgets_tier_known"}
	ix := prefix + "_widgets_by_name"
	switch e.name {
	case render.DialectPostgres:
		return pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(tier)).
			Clause(pg.PrimaryKey(id), pg.ColumnOneOf(con, tier, vals...)).
			Index(pg.CreateIndex(pg.Index{Name: ix}, w).OnColumns(name))
	case render.DialectMySQL:
		return mysql.CreateTable(w).Column(ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)")), ddl.Column(tier).As(ddl.RawType[*string](typ))).
			Clause(mysql.PrimaryKey(id), mysql.ColumnOneOf(con, tier, vals...)).
			Index(mysql.CreateIndex(mysql.Index{Name: ix}, w).OnColumns(name))
	}
	return sqliteddl.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(tier)).
		Clause(sqliteddl.PrimaryKey(id), sqliteddl.ColumnOneOf(con, tier, vals...)).
		Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: ix}, w).OnColumns(name))
}

// TestAuto_ColumnCheckArrivesWithItsColumn is a library adding an enum column
// to a table that has rows, its values checked by a CHECK declared inside the
// column. Auto adds the column with its check in one change and plans no
// check of its own (the check is described as the table's, and the live
// table lacks it until the column arrives); the database refuses a value
// outside the set; the plan afterwards is empty. A later release adds a
// value: the check is replaced as the table check it is. On MySQL a release
// that widens the column restates it with MODIFY COLUMN, which leaves the
// check out because the table keeps it (a second of its name is refused,
// 3822), and the check still holds afterwards.
func TestAuto_ColumnCheckArrivesWithItsColumn(t *testing.T) {
	eachAutoEngine(t, "cq", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, "cq")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "cq", 1)); err != nil {
			t.Fatal(err)
		}
		seedWidgets(t, e, db, "cq")
		at := func(gen int, typ string, values ...string) migrate.Contribution {
			return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{tierWidgets(e, "cq", typ, values...)}}
		}
		set := func(v string) error {
			_, err := db.Exec("UPDATE " + e.d.QuoteIdent("cq_widgets") + " SET " + e.d.QuoteIdent("tier") + " = '" + v + "' WHERE id = 1")
			return err
		}
		next := at(2, "VARCHAR(16)", "free", "pro")
		res, err := migrate.Auto(ctx, db, cfg, next)
		if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeAddColumn {
			t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
		}
		if set("gold") == nil {
			t.Error("a tier outside the set was stored; the column arrived without its check")
		}
		if err := set("pro"); err != nil {
			t.Errorf("a tier inside the set: %v", err)
		}
		widgetsIntact(t, e, db, "cq")
		if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
			t.Fatalf("the plan afterwards:\n%s", text)
		}

		next = at(3, "VARCHAR(16)", "free", "pro", "team")
		res, err = migrate.Auto(ctx, db, cfg, next)
		if err != nil || !slices.ContainsFunc(res.Applied, func(c migrate.Change) bool { return c.Kind == migrate.ChangeReplaceCheck }) {
			t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
		}
		if err := set("team"); err != nil {
			t.Errorf("the value the release added: %v", err)
		}
		if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
			t.Fatalf("the plan afterwards:\n%s", text)
		}

		if e.name != render.DialectMySQL {
			return
		}
		next = at(4, "VARCHAR(32)", "free", "pro", "team")
		res, err = migrate.Auto(ctx, db, cfg, next)
		if err != nil || len(res.Applied) != 1 || !strings.Contains(res.Applied.Text(), "tier") {
			t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
		}
		if set("gold") == nil {
			t.Error("the restated column lost its check")
		}
		if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
			t.Fatalf("the plan afterwards:\n%s", text)
		}
	})
}

// tierExtension is a plugin's enum column on prefix's widgets, its values
// checked inside the column, written for e.
func tierExtension(e autoEngine, prefix string, gen int, values ...string) migrate.Contribution {
	w := widgetsT(prefix)
	tier := sqlb.Col[string](w, "tier")
	con := ddl.TableConstraint{Table: w, Name: prefix + "_widgets_tier_known"}
	col := ddl.Column(tier).Default(values[0])
	var check migrate.ExtensionCheck
	switch e.name {
	case render.DialectPostgres:
		check = pg.ColumnOneOf(con, tier, values...)
	case render.DialectMySQL:
		col = col.As(ddl.RawType[string]("VARCHAR(16)"))
		check = mysql.ColumnOneOf(con, tier, values...)
	default:
		check = sqliteddl.ColumnOneOf(con, tier, values...)
	}
	return migrate.Contribution{Owner: "acme/tiers", Generation: gen,
		Extend: []migrate.TableExtension{{Table: w, Columns: []ddl.ColumnSpec{col}, Checks: []migrate.ExtensionCheck{check}}}}
}

// TestExtend_ColumnCheckOnAnotherOwnersTable is a plugin adding an enum
// column to the core's table, which holds rows, with the column's values
// checked inside it (TableExtension.Checks). The column arrives with its
// check, the rows hold its default, a value outside the set is refused, and
// a second run is silent for both owners: the core never sees the plugin's
// check, and the plugin sees only its own. A later generation adds a value
// and the check is replaced under the plugin on Postgres and MySQL. A check
// written for another engine, or on a column the extension does not declare,
// is refused before anything runs.
func TestExtend_ColumnCheckOnAnotherOwnersTable(t *testing.T) {
	eachAutoEngine(t, "xc", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "xc")
		core := widgetsAt(e, "xc", 1)
		if _, err := migrate.Auto(ctx, db, cfg, core); err != nil {
			t.Fatal(err)
		}
		seedWidgets(t, e, db, "xc")
		plugin := tierExtension(e, "xc", 1, "free", "pro")
		res, err := migrate.Auto(ctx, db, cfg, core, plugin)
		if got := appliedOwners(res); err != nil || !slices.Equal(got, []string{`acme/tiers add column table "xc_widgets" column "tier"`}) {
			t.Fatalf("applied %q, %v", got, err)
		}
		if len(res.Findings) != 0 {
			t.Errorf("findings: %v", res.Findings)
		}
		set := func(v string) error {
			_, err := db.Exec("UPDATE " + e.d.QuoteIdent("xc_widgets") + " SET " + e.d.QuoteIdent("tier") + " = '" + v + "' WHERE id = 1")
			return err
		}
		if set("gold") == nil {
			t.Error("a tier outside the set was stored; the extension's column arrived without its check")
		}
		if err := set("pro"); err != nil {
			t.Errorf("a tier inside the set: %v", err)
		}
		widgetsIntact(t, e, db, "xc")
		res, err = migrate.Auto(ctx, db, cfg, core, plugin)
		if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
			t.Fatalf("a second run: applied %v, findings %v, %v", appliedOwners(res), res.Findings, err)
		}
		emptyPlan(t, db, cfg, core, plugin)

		if e.name != render.DialectSQLite {
			next := tierExtension(e, "xc", 2, "free", "pro", "team")
			res, err = migrate.Auto(ctx, db, cfg, core, next)
			if err != nil || !slices.ContainsFunc(res.Applied, func(c migrate.Change) bool { return c.Kind == migrate.ChangeReplaceCheck && c.Owner == "acme/tiers" }) {
				t.Fatalf("applied %q, %v", appliedOwners(res), err)
			}
			if err := set("team"); err != nil {
				t.Errorf("the value the plugin added: %v", err)
			}
			emptyPlan(t, db, cfg, core, next)
		}

		other := map[string]autoEngine{render.DialectPostgres: autoEngines()[render.DialectSQLite], render.DialectSQLite: autoEngines()[render.DialectMySQL], render.DialectMySQL: autoEngines()[render.DialectPostgres]}[e.name]
		wrong := tierExtension(e, "xc", 3, "free")
		wrong.Extend[0].Checks = tierExtension(other, "xc", 3, "free").Extend[0].Checks
		if _, err := migrate.PlanDB(ctx, db, cfg, core, wrong); err == nil || !strings.Contains(err.Error(), "not a check written for") {
			t.Errorf("a check written for another engine: %v", err)
		}
		stray := tierExtension(e, "xc", 3, "free")
		stray.Extend[0].Columns = []ddl.ColumnSpec{ddl.Column(sqlb.Col[*string](widgetsT("xc"), "note"))}
		if _, err := migrate.PlanDB(ctx, db, cfg, core, stray); err == nil || !strings.Contains(err.Error(), "does not declare") {
			t.Errorf("a check on a column the extension does not declare: %v", err)
		}
	})
}
