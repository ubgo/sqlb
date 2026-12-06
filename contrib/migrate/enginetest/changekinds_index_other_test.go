package enginetest

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// ChangeAddIndex on SQLite and MySQL, the one index change phase 1 makes
// there: the index's own CREATE INDEX, carried by the table's CREATE TABLE
// builder. On a table holding three rows (two share a colour) a plain index
// is added, a unique one the rows would break is refused naming a duplicated
// key and added once the duplicate is gone, each read back from the engine's
// catalogue with SQL of the test's own, with the rows intact and an empty
// plan after. On MySQL, where the change runs alone with its row after it,
// the planned script carries a SkipIf guard and runs twice without failing.

// indexedOn is acme/widgets at generation gen on e: prefix_widgets with an
// id, a name and a nullable colour, carrying the indexes named by names,
// each on the column after its last underscore, unique when the name starts
// with "u".
func indexedOn(e autoEngine, prefix string, gen int, names ...string) migrate.Contribution {
	w := widgetsT(prefix)
	id, name, color := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"), sqlb.Col[*string](w, "color")
	col := func(n string) ddl.ColumnRef {
		if strings.HasSuffix(n, "_color") {
			return color
		}
		return name
	}
	switch e.name {
	case render.DialectSQLite:
		ct := sqliteddl.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(color)).Clause(sqliteddl.PrimaryKey(id))
		for _, n := range names {
			q := sqliteddl.CreateIndex(sqliteddl.Index{Name: prefix + "_" + n}, w)
			if strings.HasPrefix(n, "u") {
				q = q.Unique()
			}
			ct = ct.Index(q.OnColumns(col(n)))
		}
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{ct}}
	default:
		v := ddl.RawType[string]("VARCHAR(100)")
		ct := mysql.CreateTable(w).Column(ddl.Column(id), ddl.Column(name).As(v), ddl.Column(color).As(ddl.RawType[*string]("VARCHAR(100)"))).Clause(mysql.PrimaryKey(id))
		for _, n := range names {
			q := mysql.CreateIndex(mysql.Index{Name: prefix + "_" + n}, w)
			if strings.HasPrefix(n, "u") {
				q = q.Unique()
			}
			ct = ct.Index(q.OnColumns(col(n)))
		}
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{ct}}
	}
}

// liveIndex is the index named name on table as the engine lists it (on
// Postgres, in the current schema), read with SQL of the test's own: "unique " when it is, then its columns in key
// order, or "absent".
func liveIndex(t *testing.T, e autoEngine, db *sql.DB, table, name string) string {
	t.Helper()
	var unique bool
	var q string
	switch e.name {
	case render.DialectSQLite:
		if err := db.QueryRow(`SELECT "unique" FROM pragma_index_list(?) WHERE name = ?`, table, name).Scan(&unique); errors.Is(err, sql.ErrNoRows) {
			return "absent"
		} else if err != nil {
			t.Fatal(err)
		}
		q = `SELECT name FROM pragma_index_info(?) ORDER BY seqno`
	case render.DialectMySQL:
		var nonUnique int
		if err := db.QueryRow(`SELECT MIN(non_unique) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ? HAVING COUNT(*) > 0`, table, name).Scan(&nonUnique); errors.Is(err, sql.ErrNoRows) {
			return "absent"
		} else if err != nil {
			t.Fatal(err)
		}
		unique = nonUnique == 0
		q = `SELECT column_name FROM information_schema.statistics WHERE table_schema = DATABASE() AND index_name = ? AND table_name = '` + table + `' ORDER BY seq_in_index`
	default:
		err := db.QueryRow(`SELECT i.indisunique FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE c.relname = $1 AND c.relnamespace = current_schema()::regnamespace`, name).Scan(&unique)
		if errors.Is(err, sql.ErrNoRows) {
			return "absent"
		} else if err != nil {
			t.Fatal(err)
		}
		q = `SELECT a.attname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY k(attnum, ord)
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
			WHERE c.relname = $1 AND c.relnamespace = current_schema()::regnamespace ORDER BY k.ord`
	}
	rows, err := db.Query(q, name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(cols, ", ")
	if unique {
		out = "unique " + out
	}
	return out
}

// TestChangeAddIndex_SQLite adds indexes on SQLite.
func TestChangeAddIndex_SQLite(t *testing.T) {
	changeAddIndexElsewhere(t, autoEngines()[render.DialectSQLite])
}

// TestChangeAddIndex_MySQL adds indexes on MySQL.
func TestChangeAddIndex_MySQL(t *testing.T) {
	changeAddIndexElsewhere(t, autoEngines()[render.DialectMySQL])
}

// changeAddIndexElsewhere is the case on SQLite or MySQL.
func changeAddIndexElsewhere(t *testing.T, e autoEngine) {
	ctx := t.Context()
	db := freshAutoDB(t, e, "xi")
	cfg := autoConfig(e, "xi")
	if _, err := migrate.Auto(ctx, db, cfg, indexedOn(e, "xi", 1)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO xi_widgets (id, name, color) VALUES (1, 'bolt', 'red'), (2, 'nut', 'red'), (3, 'gear', NULL)")
	const rows = "bolt red, nut red, gear -"

	gen2 := indexedOn(e, "xi", 2, "by_name")
	plan, err := migrate.PlanDB(ctx, db, cfg, gen2)
	if err != nil || len(plan) != 1 || plan[0].Kind != migrate.ChangeAddIndex {
		t.Fatalf("the plan for an added index: %v\n%s", err, plan.Text())
	}
	if guarded := plan[0].Script[0].SkipIf != ""; guarded != (e.name == render.DialectMySQL) {
		t.Errorf("%s: the index's statement has a SkipIf guard: %t", e.name, guarded)
	}
	if e.name == render.DialectMySQL {
		// It runs alone, with its row after: run twice, as a run stopped
		// between the two would, the second skips the built index.
		for i := range 2 {
			if err := migrate.ExecuteDB(ctx, db, plan[0].Script); err != nil {
				t.Fatalf("running the planned script, time %d: %v", i+1, err)
			}
		}
		mustExec(t, db, "DROP INDEX xi_by_name ON xi_widgets")
	}
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeAddIndex || res.Applied[0].Object != `table "xi_widgets" index "xi_by_name"` {
		t.Fatalf("generation 2: applied\n%s%v", res.Applied.Text(), err)
	}
	if got := liveIndex(t, e, db, "xi_widgets", "xi_by_name"); got != "name" {
		t.Errorf("xi_by_name is %q, want on name", got)
	}

	gen3 := indexedOn(e, "xi", 3, "by_name", "u_color")
	_, err = migrate.Auto(ctx, db, cfg, gen3)
	if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), `"red"`) || !strings.Contains(err.Error(), "2 rows") {
		t.Fatalf("a unique index over duplicates: %v, want ErrDuplicateKeys naming red and 2 rows", err)
	}
	if got := liveIndex(t, e, db, "xi_widgets", "xi_u_color"); got != "absent" {
		t.Errorf("the refused unique index is %q", got)
	}
	indexedIntact(t, db, "xi", rows)
	mustExec(t, db, "UPDATE xi_widgets SET color = 'blue' WHERE id = 2")
	if _, err := migrate.Auto(ctx, db, cfg, gen3); err != nil {
		t.Fatal(err)
	}
	if got := liveIndex(t, e, db, "xi_widgets", "xi_u_color"); got != "unique color" {
		t.Errorf("xi_u_color is %q, want unique on color", got)
	}
	indexedIntact(t, db, "xi", "bolt red, nut blue, gear -")
	if text := planText(t, db, cfg, gen3); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
}
