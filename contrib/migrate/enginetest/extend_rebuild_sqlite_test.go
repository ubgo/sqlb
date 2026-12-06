package enginetest

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A SQLite change that rebuilds a table another owner extends: the rebuild
// is made from every owner's declaration of the table, so neither the core's
// rebuild nor the plugin's drops the other's columns, values or indexes. Each
// owner's view of the table holds only its own objects, and before this a
// rebuild from one view created the table without the other's columns, which
// the runner refused on every start (ErrRebuildLoses).

// xrCore is the core owning prefix_widgets on SQLite at generation gen, with
// a color column whose default is color.
func xrCore(e autoEngine, prefix string, gen int, color string) migrate.Contribution {
	return widgetsAt(e, prefix, gen, ddl.Column(sqlb.Col[string](widgetsT(prefix), "color")).Default(color))
}

// xrPlugin is the plugin at generation gen: the rating column with its
// default, of type ratingType when it is set, a nullable note column, NOT
// NULL with an empty default when noteNotNull is set, and the plugin's index
// from generation 2 on.
func xrPlugin(e autoEngine, prefix string, gen int, rating int64, ratingType string, noteNotNull bool) migrate.Contribution {
	w := widgetsT(prefix)
	r := ddl.Column(ratingCol(prefix)).Default(rating)
	if ratingType != "" {
		r = r.As(ddl.RawType[int64](ratingType))
	}
	note := ddl.Column(sqlb.Col[*string](w, "note"))
	if noteNotNull {
		note = note.NotNull().Default(ptr(""))
	}
	x := migrate.TableExtension{Table: w, Columns: []ddl.ColumnSpec{r, note}}
	if gen > 1 {
		x.Indexes = []migrate.ExtensionIndex{ratingIndex(e, prefix)}
	}
	return migrate.Contribution{Owner: reviewsOwner, Generation: gen, Extend: []migrate.TableExtension{x}}
}

// xrShape is the widgets table as the test reads it back: every row as
// id|name|color|rating|note, then each column's shape and the indexes.
func xrShape(t *testing.T, e autoEngine, db *sql.DB, prefix string) string {
	t.Helper()
	table := prefix + "_widgets"
	var rows string
	if err := db.QueryRow("SELECT group_concat(id || '|' || name || '|' || color || '|' || rating || '|' || coalesce(note, '-'), ';') FROM (SELECT * FROM " + table + " ORDER BY id)").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	shapes := []string{rows}
	for _, c := range []string{"color", "rating", "note"} {
		shapes = append(shapes, c+" "+columnShape(t, e, db, table, c))
	}
	shapes = append(shapes, "by_name "+liveIndex(t, e, db, table, prefix+"_widgets_by_name"), "by_rating "+liveIndex(t, e, db, table, prefix+"_widgets_by_rating"))
	return strings.Join(shapes, "\n")
}

// TestExtend_RebuildSQLite takes a core table and a plugin's columns on it
// through rebuilds on SQLite, on a table holding rows:
//
//   - The plugin changes its own column's default and adds its index: one
//     rebuild runs under the plugin, from the core's declaration with the
//     plugin's columns and index, and keeps the core's columns, rows and
//     index.
//   - The core changes its own column's default: the rebuild runs under the
//     core and carries the plugin's columns, their values and its index.
//   - Both in one release: the core's rebuild carries the plugin's new
//     default, folded into it under the plugin's column path, and the
//     plugin, planned after, finds nothing to change.
//   - The plugin's NOT NULL in the same release as the core's change, while a
//     row holds NULL: the core's rebuild is refused with ErrColumnHoldsNull
//     naming the row, the check the plugin's own change has, and runs once
//     the row is filled.
//   - The plugin's type change in the same release as the core's change: the
//     core's rebuild is refused, naming the plugin's column, since a type
//     change is made only by its owner's own rebuild with its own checks.
//
// Every step leaves an empty plan and a second start that applies nothing.
func TestExtend_RebuildSQLite(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "xr")
	cfg := autoConfig(e, "xr")
	ctx := t.Context()
	start := func(cs ...migrate.Contribution) migrate.Result {
		t.Helper()
		res, err := migrate.Auto(ctx, db, cfg, cs...)
		if err != nil {
			t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
		}
		emptyPlan(t, db, cfg, cs...)
		again, err := migrate.Auto(ctx, db, cfg, cs...)
		if err != nil || slices.ContainsFunc(again.Applied, func(c migrate.Change) bool { return c.Kind != 0 }) {
			t.Errorf("a second start applied\n%s%v", again.Applied.Text(), err)
		}
		return res
	}
	changes := func(res migrate.Result) []string {
		var out []string
		for _, c := range res.Applied {
			if c.Kind != 0 {
				out = append(out, c.Owner+" "+c.Kind.String()+" "+c.Object)
			}
		}
		return out
	}
	start(xrCore(e, "xr", 1, "red"), xrPlugin(e, "xr", 1, 0, "", false))
	mustExec(t, db, "INSERT INTO xr_widgets (id, name, rating, note) VALUES (1, 'bolt', 4, 'ok'), (2, 'nut', 2, NULL)")
	shape := func(rows, color, rating, note string) string {
		return strings.Join([]string{rows, "color " + color, "rating " + rating, "note " + note, "by_name name", "by_rating rating, name"}, "\n")
	}

	res := start(xrCore(e, "xr", 1, "red"), xrPlugin(e, "xr", 2, 5, "", false))
	if got, want := changes(res), []string{`acme/reviews set default table "xr_widgets"`}; !slices.Equal(got, want) {
		t.Errorf("the plugin's default and index: applied %q, want %q", got, want)
	}
	if !strings.Contains(res.Applied[0].Detail, `index "xr_widgets_by_rating"`) {
		t.Errorf("the plugin's rebuild does not add its index: %s", res.Applied[0].Detail)
	}
	if got, want := xrShape(t, e, db, "xr"), shape("1|bolt|red|4|ok;2|nut|red|2|-", "not null 'red'", "not null 5", "nullable none"); got != want {
		t.Errorf("after the plugin's rebuild:\n%s\nwant\n%s", got, want)
	}

	res = start(xrCore(e, "xr", 2, "blue"), xrPlugin(e, "xr", 2, 5, "", false))
	if got, want := changes(res), []string{`acme/widgets set default table "xr_widgets" column "color"`}; !slices.Equal(got, want) {
		t.Errorf("the core's default: applied %q, want %q", got, want)
	}
	if got, want := xrShape(t, e, db, "xr"), shape("1|bolt|red|4|ok;2|nut|red|2|-", "not null 'blue'", "not null 5", "nullable none"); got != want {
		t.Errorf("after the core's rebuild:\n%s\nwant\n%s", got, want)
	}

	res = start(xrCore(e, "xr", 3, "green"), xrPlugin(e, "xr", 3, 7, "", false))
	if got, want := changes(res), []string{`acme/widgets set default table "xr_widgets"`}; !slices.Equal(got, want) {
		t.Errorf("both defaults: applied %q, want %q", got, want)
	}
	if !strings.Contains(res.Applied[0].Detail, `column "rating"`) || !strings.Contains(res.Applied[0].Detail, "acme/reviews's column, carried") {
		t.Errorf("the core's rebuild does not name the plugin's default it carries: %s", res.Applied[0].Detail)
	}
	if got, want := xrShape(t, e, db, "xr"), shape("1|bolt|red|4|ok;2|nut|red|2|-", "not null 'green'", "not null 7", "nullable none"); got != want {
		t.Errorf("after both:\n%s\nwant\n%s", got, want)
	}

	next := []migrate.Contribution{xrCore(e, "xr", 4, "black"), xrPlugin(e, "xr", 4, 7, "", true)}
	_, err := migrate.Auto(ctx, db, cfg, next...)
	if !errors.Is(err, migrate.ErrColumnHoldsNull) || !strings.Contains(err.Error(), "note") || !strings.Contains(err.Error(), `"2"`) {
		t.Fatalf("the plugin's NOT NULL over a NULL: %v, want ErrColumnHoldsNull naming note and row 2", err)
	}
	mustExec(t, db, "UPDATE xr_widgets SET note = 'filled' WHERE id = 2")
	res = start(next...)
	if got, want := changes(res), []string{`acme/widgets set default table "xr_widgets"`}; !slices.Equal(got, want) {
		t.Errorf("the plugin's NOT NULL with the core's default: applied %q, want %q", got, want)
	}
	if got, want := xrShape(t, e, db, "xr"), shape("1|bolt|red|4|ok;2|nut|red|2|filled", "not null 'black'", "not null 7", "not null ''"); got != want {
		t.Errorf("after the NOT NULL:\n%s\nwant\n%s", got, want)
	}
	if res.Applied[0].Effect != migrate.EffectBreaking {
		t.Errorf("a rebuild carrying a NOT NULL is %v, want breaking", res.Applied[0].Effect)
	}

	_, err = migrate.Auto(ctx, db, cfg, xrCore(e, "xr", 5, "white"), xrPlugin(e, "xr", 5, 7, "BIGINT", true))
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), `acme/reviews's column "rating" changes its type`) {
		t.Errorf("the plugin's type change with the core's change: %v, want a refusal naming the plugin's column", err)
	}
	res = start(xrCore(e, "xr", 4, "black"), xrPlugin(e, "xr", 4, 7, "", true))
	if got := changes(res); len(got) != 0 {
		t.Errorf("the refused start changed something: %q", got)
	}
}

// TestExtend_RebuildSQLiteDrop retires a check of the core's table, which
// SQLite drops only by rebuilding the table, while a plugin's column and
// index are on it: the drop's rebuild is made from every owner's declaration,
// so it keeps the plugin's column, its values and its index, and drops the
// check under the core.
func TestExtend_RebuildSQLiteDrop(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "xd")
	cfg := autoConfig(e, "xd")
	ctx := t.Context()
	w := widgetsT("xd")
	check := ddl.TableConstraint{Table: w, Name: "xd_widgets_name_set"}
	core := func(gen int, withCheck bool) migrate.Contribution {
		c := xrCore(e, "xd", gen, "red")
		if withCheck {
			c.Tables[0] = c.Tables[0].(*sqliteddl.CreateTableReady).Constraint(ddl.Check(check, sqlb.NotEq(nameCol("xd"), "")))
		} else {
			c.Retired = []migrate.Retirement{migrate.RetireConstraint(check)}
		}
		return c
	}
	plugin := xrPlugin(e, "xd", 2, 0, "", false)
	if _, err := migrate.Auto(ctx, db, cfg, core(1, true), plugin); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO xd_widgets (id, name, rating, note) VALUES (1, 'bolt', 4, 'ok')")
	res, err := migrate.Auto(ctx, db, allowDrop(cfg), core(2, false), plugin)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeDropConstraint || res.Applied[0].Owner != "acme/widgets" {
		t.Fatalf("the core's drop by rebuild: applied\n%s%v", res.Applied.Text(), err)
	}
	if got, want := xrShape(t, e, db, "xd"), strings.Join([]string{"1|bolt|red|4|ok", "color not null 'red'", "rating not null 0", "note nullable none", "by_name name", "by_rating rating, name"}, "\n"); got != want {
		t.Errorf("after the drop:\n%s\nwant\n%s", got, want)
	}
	var sqlText string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE name = 'xd_widgets'").Scan(&sqlText); err != nil || strings.Contains(sqlText, "CHECK") {
		t.Errorf("the check is still there: %s %v", sqlText, err)
	}
	again, err := migrate.Auto(ctx, db, allowDrop(cfg), core(2, false), plugin)
	if err != nil || len(again.Applied) != 0 {
		t.Errorf("a second start applied\n%s%v", again.Applied.Text(), err)
	}
}
