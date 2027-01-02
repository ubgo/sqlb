package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// What a run asks of the rows before its first change, beside the walk over
// the change kinds (ahead_kinds_test.go): rows read as the run's earlier
// changes will leave them, rows the run's own code mends, and what asking
// costs.

// saysNothingMade is what a refusal says that came before the first change.
const saysNothingMade = "nothing it would do from here on is made"

// TestRefused_RowsAsTheyWillBe takes releases whose check reads what an
// earlier change of the same release makes of a table: a name, a column's
// name, its type, its expression, the column itself. The refused release
// leaves the database as it was; the same release is made once the rows no
// longer break it, though as they are they would break the check read over
// what the table holds before the release, or have no such column.
func TestRefused_RowsAsTheyWillBe(t *testing.T) {
	const p = "arw"
	w, n := widgetsT(p), sqlb.Table{Name: p + "_notes"}
	name := func(column string) sqlb.Expr[string] { return sqlb.Col[string](w, column) }
	gear := func(gen int, spec func(e autoEngine) releaseSpec, rs ...migrate.Rename) func(e autoEngine) migrate.Contribution {
		return func(e autoEngine) migrate.Contribution {
			c := gearAt(e, p, gen, spec(e))
			c.Renames = rs
			return c
		}
	}
	plain := func(autoEngine) releaseSpec { return releaseSpec{} }
	key := func(cols ...string) []releaseKey {
		return []releaseKey{{name: p + "_key", kind: uniqueIndex, cols: cols}}
	}
	title := migrate.RenameColumn(name("title"), "name")
	size := func(e autoEngine) ddl.ColumnSpec { return textCol(e, p, "size", "m") }
	generated := func(x sqlb.Expr[string], keys ...releaseKey) func(e autoEngine) releaseSpec {
		return func(e autoEngine) releaseSpec {
			return releaseSpec{cols: []ddl.ColumnSpec{size(e)}, gen: []releaseGenerated{{"code", x, true}}, keys: keys}
		}
	}
	count := func(typ string, keys ...releaseKey) func(e autoEngine) releaseSpec {
		return func(e autoEngine) releaseSpec {
			typ := typ
			if e.name == render.DialectMySQL {
				typ = map[string]string{"text": "VARCHAR(20)", "integer": "INT"}[typ]
			}
			return releaseSpec{cols: []ddl.ColumnSpec{ddl.Column(sqlb.Col[*string](w, "count")).As(ddl.RawType[*string](typ))}, keys: keys}
		}
	}
	noteID := ddl.Column(sqlb.Col[int64](w, "note_id")).Default(7)
	rows := "INSERT INTO " + p + "_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut')"
	for _, c := range []struct {
		name     string
		from, to func(e autoEngine) migrate.Contribution
		fill     []string
		// mend makes the rows such that the release is made.
		mend string
		want error
		// late names the engine that refuses in the change alone, with what came
		// before it made.
		late string
	}{
		{name: "a key over a renamed column", from: gear(1, plain), to: gear(2, func(autoEngine) releaseSpec { return releaseSpec{named: "title", keys: key("title")} }, title),
			fill: []string{rows, "UPDATE arw_widgets SET name = 'nut'"}, mend: "UPDATE arw_widgets SET name = 'bolt' WHERE id = 1", want: migrate.ErrDuplicateKeys},
		{name: "a check over a renamed column", from: gear(1, plain), to: gear(2, func(autoEngine) releaseSpec {
			return releaseSpec{named: "title", checks: []releaseCheck{{p + "_known", sqlb.NotEq(name("title"), "gear")}}}
		}, title), fill: []string{rows, "UPDATE arw_widgets SET name = 'gear' WHERE id = 1"}, mend: "UPDATE arw_widgets SET name = 'bolt' WHERE id = 1", want: migrate.ErrCheckViolated},
		{name: "a renamed table", from: func(e autoEngine) migrate.Contribution {
			return migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{movedTable(e, w, "red", false)}}
		}, to: func(e autoEngine) migrate.Contribution {
			return migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{movedTable(e, n, "red", true)}, Renames: []migrate.Rename{migrate.RenameTable(n, w.Name)}}
		}, fill: []string{rows, "UPDATE arw_widgets SET name = NULL WHERE id = 1"}, mend: "UPDATE arw_widgets SET name = 'bolt' WHERE id = 1", want: migrate.ErrColumnHoldsNull},
		{name: "a key over a column added with a default", from: gear(1, plain), to: gear(2, func(e autoEngine) releaseSpec {
			return releaseSpec{cols: []ddl.ColumnSpec{size(e)}, keys: key("size")}
		}), fill: []string{rows}, mend: "DELETE FROM arw_widgets WHERE id = 1", want: migrate.ErrDuplicateKeys},
		{name: "a key over an expression changed", from: gear(1, generated(sqlb.Upper(name("name")))), to: gear(2, generated(sqlb.Upper(name("size")), key("code")...)),
			fill: []string{rows}, mend: "UPDATE arw_widgets SET size = 'xl' WHERE id = 1", want: migrate.ErrDuplicateKeys},
		{name: "a key over a column converted", from: gear(1, count("text")), to: gear(2, count("integer", key("count")...)),
			fill: []string{rows, "UPDATE arw_widgets SET count = '1' WHERE id = 1", "UPDATE arw_widgets SET count = '01' WHERE id = 2"}, mend: "UPDATE arw_widgets SET count = '2' WHERE id = 2",
			want: migrate.ErrDuplicateKeys, late: render.DialectMySQL},
		{name: "a reference from a column added with a default", from: func(e autoEngine) migrate.Contribution { return refsAt(e, p, 1, releaseSpec{}) },
			to: func(e autoEngine) migrate.Contribution {
				return refsAt(e, p, 2, releaseSpec{cols: []ddl.ColumnSpec{noteID}}, releaseRef{p + "_ref", "note_id"})
			}, fill: []string{rows}, mend: "INSERT INTO arw_notes (id) VALUES (7)", want: migrate.ErrOrphanRows},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachAutoEngine(t, p, func(t *testing.T, e autoEngine, db *sql.DB) {
				cfg := autoConfig(e, p)
				cfg.AllowTypeChange = true
				// An owner before it, so the release's first change is not its own.
				beside := func(gen int) migrate.Contribution {
					o := ordersT(p)
					var extra []ddl.ColumnSpec
					if gen > 1 {
						extra = append(extra, noteColumn(o))
					}
					return migrate.Contribution{Owner: "acme/beside", Generation: gen, Tables: []migrate.Table{movedTable(e, o, "red", false, extra...)}}
				}
				at := func(gen int, c migrate.Contribution) []migrate.Contribution {
					c.After = []string{"acme/beside"}
					return []migrate.Contribution{beside(gen), c}
				}
				if _, err := migrate.Auto(t.Context(), db, cfg, at(1, c.from(e))...); err != nil {
					t.Fatal(err)
				}
				for _, q := range c.fill {
					mustExec(t, db, q)
				}
				was := everythingOf(t, e, db, p)
				res, err := migrate.Auto(t.Context(), db, cfg, at(2, c.to(e))...)
				// SQLite refuses '01' itself, which 1 does not give back.
				if spelled := e.name == render.DialectSQLite && errors.Is(err, migrate.ErrValueDoesNotConvert); !errors.Is(err, c.want) && !spelled {
					t.Fatalf("want %v, got %v\n%s", c.want, err, res.Applied.Text())
				}
				if early := strings.Contains(err.Error(), saysNothingMade); early != (c.late != e.name) {
					t.Errorf("refused before the first change: %v, %v", early, err)
				}
				if is := everythingOf(t, e, db, p); c.late != e.name && is != was {
					t.Errorf("the refused run changed the database:\n%s", linesChanged(was, is))
				}
				mustExec(t, db, c.mend)
				if _, err := migrate.Auto(t.Context(), db, cfg, at(2, c.to(e))...); err != nil {
					t.Fatalf("with the rows mended: %v", err)
				}
				if text := planText(t, db, cfg, at(2, c.to(e))...); text != "nothing to apply\n" {
					t.Errorf("the plan afterwards:\n%s", text)
				}
			})
		})
	}
}

// codeWays are the three ways an owner's code writes rows: the statement q in
// a hand-written migration, in a Once statement and in a Go step.
func codeWays(e autoEngine, c migrate.Contribution, table sqlb.Table) map[string]migrate.Contribution {
	col := sqlb.Col[*string](table, "name")
	update := sqlb.NewUpdate(e.d).Table(table).Set(sqlb.Set(col, ptr("crate"))).Where(sqlb.IsNull(col))
	byHand, once, step := c, c, c
	byHand.Migrations = []migrate.Migration{migrationOf("name_the_rest", "UPDATE "+table.Name+" SET name = 'crate' WHERE name IS NULL")}
	once.Statements = []migrate.Statement{migrate.Once("name_the_rest", migrate.Write(update))}
	step.Statements = []migrate.Statement{migrate.Step("name_the_rest", 1, func(ctx context.Context, tx sqlb.DBTX) error {
		_, err := tx.ExecContext(ctx, "UPDATE "+table.Name+" SET name = 'crate' WHERE name IS NULL")
		return err
	})}
	return map[string]migrate.Contribution{"a hand-written migration": byHand, "a statement": once, "a step": step}
}

// TestRefused_AfterCode is a release whose owner runs code before the next
// owner's NOT NULL. Code that names the rows the release would be refused for
// lets it through, in each way an owner has to run code. Code on another table
// decides nothing, and the release is refused before it ran; only a Go step,
// which says nothing of what it writes, is waited for.
func TestRefused_AfterCode(t *testing.T) {
	const p = "aca"
	eachAutoEngine(t, p, func(t *testing.T, e autoEngine, _ *sql.DB) {
		w, o := widgetsT(p), ordersT(p)
		release := func(gen int) (code, after migrate.Contribution) {
			return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{movedTable(e, w, "red", false)}},
				migrate.Contribution{Owner: "acme/beside", Generation: gen, After: []string{"acme/widgets"}, Tables: []migrate.Table{movedTable(e, o, "red", gen > 1)}}
		}
		start := func(t *testing.T) (*sql.DB, migrate.Config) {
			db, cfg := freshAutoDB(t, e, p), autoConfig(e, p)
			code, after := release(1)
			if _, err := migrate.Auto(t.Context(), db, cfg, code, after); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, "INSERT INTO aca_widgets (id, name) VALUES (1, NULL)")
			mustExec(t, db, "INSERT INTO aca_orders (id, name) VALUES (1, NULL)")
			return db, cfg
		}
		code, after := release(2)
		for way, c := range codeWays(e, code, o) {
			t.Run(way+" that mends the rows", func(t *testing.T) {
				db, cfg := start(t)
				if res, err := migrate.Auto(t.Context(), db, cfg, c, after); err != nil {
					t.Fatalf("%v\n%s", err, res.Applied.Text())
				}
			})
		}
		for way, c := range codeWays(e, code, w) {
			t.Run(way+" on another table", func(t *testing.T) {
				db, cfg := start(t)
				was := everythingOf(t, e, db, p)
				if _, err := migrate.Auto(t.Context(), db, cfg, c, after); !errors.Is(err, migrate.ErrColumnHoldsNull) {
					t.Fatalf("want ErrColumnHoldsNull, got %v", err)
				}
				is := everythingOf(t, e, db, p)
				if waited := way == "a step"; waited != (is != was) {
					t.Errorf("waited for the code: %v, want %v:\n%s", is != was, waited, linesChanged(was, is))
				}
			})
		}
	})
}

// TestRefused_AfterAWriteOfAnotherTable: a migration that writes the other
// owner's rows without an UPDATE of them lets the release through too: it
// inserts the row a new foreign key references, or writes it through a trigger,
// a view or a function.
func TestRefused_AfterAWriteOfAnotherTable(t *testing.T) {
	const p = "acw"
	eachAutoEngine(t, p, func(t *testing.T, e autoEngine, _ *sql.DB) {
		o := ordersT(p)
		spec := releaseSpec{cols: []ddl.ColumnSpec{refCol(p, "note_id")}}
		release := func(gen int, known bool, refs []releaseRef, ms ...migrate.Migration) []migrate.Contribution {
			code := withMigrations(migrate.Contribution{Owner: "acme/beside", Generation: gen, Tables: []migrate.Table{movedTable(e, o, "red", false)}}, ms...)
			if known {
				code.Tables = append(code.Tables, movedTable(e, sqlb.Table{Name: p + "_more"}, "red", false))
			}
			after := refsAt(e, p, gen, spec, refs...)
			after.After = []string{"acme/beside"}
			return []migrate.Contribution{code, after}
		}
		ref := []releaseRef{{p + "_ref", "note_id"}}
		start := func(t *testing.T) (*sql.DB, migrate.Config) {
			db, cfg := freshAutoDB(t, e, p), autoConfig(e, p)
			drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS acw_more") }
			drop()
			t.Cleanup(drop)
			if _, err := migrate.Auto(t.Context(), db, cfg, release(1, false, nil)...); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, "INSERT INTO acw_orders (id, name) VALUES (1, 'crate')")
			mustExec(t, db, "INSERT INTO acw_widgets (id, name, note_id) VALUES (1, 'bolt', 7)")
			return db, cfg
		}
		t.Run("the row referenced", func(t *testing.T) {
			db, cfg := start(t)
			if _, err := migrate.Auto(t.Context(), db, cfg, release(2, true, ref, migrationOf("the_note", "INSERT INTO acw_notes(id) VALUES (7)"))...); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("a trigger", func(t *testing.T) {
			db, cfg := start(t)
			switch e.name {
			case render.DialectPostgres:
				mustExec(t, db, "CREATE OR REPLACE FUNCTION acw_mend() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO acw_notes (id) VALUES (7); RETURN NEW; END $$")
				t.Cleanup(func() { mustExec(t, db, "DROP FUNCTION acw_mend() CASCADE") })
				mustExec(t, db, "CREATE TRIGGER acw_mends AFTER UPDATE ON acw_orders FOR EACH ROW EXECUTE FUNCTION acw_mend()")
			case render.DialectMySQL:
				mustExec(t, db, "CREATE TRIGGER acw_mends AFTER UPDATE ON acw_orders FOR EACH ROW INSERT INTO acw_notes (id) VALUES (7)")
			default:
				mustExec(t, db, "CREATE TRIGGER acw_mends AFTER UPDATE ON acw_orders BEGIN INSERT INTO acw_notes (id) VALUES (7); END")
			}
			if _, err := migrate.Auto(t.Context(), db, cfg, release(2, true, ref, migrationOf("by_trigger", "UPDATE acw_orders SET name = 'box'"))...); err != nil {
				t.Fatal(err)
			}
		})
		if e.name == render.DialectSQLite {
			return // it writes a view through a trigger, and has no functions of its own
		}
		t.Run("a view", func(t *testing.T) {
			db, cfg := start(t)
			mustExec(t, db, "CREATE VIEW acw_seen AS SELECT id FROM acw_notes")
			t.Cleanup(func() { mustExec(t, db, "DROP VIEW acw_seen") })
			if _, err := migrate.Auto(t.Context(), db, cfg, release(2, true, ref, migrationOf("by_view", "INSERT INTO acw_seen (id) VALUES (7)"))...); err != nil {
				t.Fatal(err)
			}
		})
		if e.name != render.DialectPostgres {
			return
		}
		t.Run("a function", func(t *testing.T) {
			db, cfg := start(t)
			mustExec(t, db, "CREATE OR REPLACE FUNCTION acw_add() RETURNS text LANGUAGE sql AS $$ INSERT INTO acw_notes (id) VALUES (7) RETURNING 'box' $$")
			t.Cleanup(func() { mustExec(t, db, "DROP FUNCTION acw_add()") })
			if _, err := migrate.Auto(t.Context(), db, cfg, release(2, true, ref, migrationOf("by_function", "UPDATE acw_orders SET name = acw_add()"))...); err != nil {
				t.Fatal(err)
			}
		})
	})
}

// TestRefused_RightAfterTheCode: what code was waited for is asked as soon as
// the code ran, before the changes after it.
func TestRefused_RightAfterTheCode(t *testing.T) {
	const p = "acr"
	eachAutoEngine(t, p, func(t *testing.T, e autoEngine, db *sql.DB) {
		w, o := widgetsT(p), ordersT(p)
		release := func(gen int, extra ...ddl.ColumnSpec) (code, after migrate.Contribution) {
			return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{movedTable(e, w, "red", false, extra...)}},
				migrate.Contribution{Owner: "acme/beside", Generation: gen, After: []string{"acme/widgets"}, Tables: []migrate.Table{movedTable(e, o, "red", gen > 1)}}
		}
		cfg := autoConfig(e, p)
		code, after := release(1)
		if _, err := migrate.Auto(t.Context(), db, cfg, code, after); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO acr_orders (id, name) VALUES (1, NULL), (2, NULL)")
		code, after = release(2, noteColumn(w))
		code.Migrations = []migrate.Migration{migrationOf("name_one", "UPDATE acr_orders SET name = 'crate' WHERE id = 1")}
		was := tableText(t, e, db, "acr_widgets")
		res, err := migrate.Auto(t.Context(), db, cfg, code, after)
		if !errors.Is(err, migrate.ErrColumnHoldsNull) || !strings.Contains(err.Error(), saysNothingMade) {
			t.Fatalf("want ErrColumnHoldsNull before the change after the migration, got %v", err)
		}
		if len(res.Applied) != 1 {
			t.Errorf("applied, want the migration alone:\n%s", res.Applied.Text())
		}
		if is := tableText(t, e, db, "acr_widgets"); is != was {
			t.Errorf("the release went on after the migration:\n%s", linesChanged(was, is))
		}
	})
}

// TestRefused_AsksOnce: a check of the run's first change is asked in the
// change alone, so a release of one change reads its table once.
func TestRefused_AsksOnce(t *testing.T) {
	eachAutoEngine(t, "aco", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "aco")
		at := func(gen int) migrate.Contribution {
			return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{movedTable(e, widgetsT("aco"), "red", gen > 1)}}
		}
		if _, err := migrate.Auto(t.Context(), db, cfg, at(1)); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO aco_widgets (id, name) VALUES (1, NULL)")
		was := everythingOf(t, e, db, "aco")
		_, err := migrate.Auto(t.Context(), db, cfg, at(2))
		if !errors.Is(err, migrate.ErrColumnHoldsNull) || strings.Contains(err.Error(), saysNothingMade) {
			t.Errorf("want ErrColumnHoldsNull of the change itself, got %v", err)
		}
		if is := everythingOf(t, e, db, "aco"); is != was {
			t.Errorf("the refused run changed the database:\n%s", linesChanged(was, is))
		}
	})
}

// TestRefused_LocksNothing: a run that is refused before its first change
// waits for no transaction that writes the tables, and holds up none. SQLite
// has one writer, and no lock of a table.
func TestRefused_LocksNothing(t *testing.T) {
	eachAutoEngine(t, "acl", func(t *testing.T, e autoEngine, _ *sql.DB) {
		if e.name == render.DialectSQLite {
			t.Skip("SQLite locks no table")
		}
		cfg := autoConfig(e, "acl")
		cfg.AllowTypeChange = true
		cfg.LockTimeout = 500 * time.Millisecond
		for _, want := range []error{migrate.ErrColumnHoldsNull, migrate.ErrValueDoesNotConvert} {
			refusedBesideAWriter(t, e, cfg, want)
		}
	})
}

// refusedBesideAWriter requires a release whose change of orders is refused
// with want to be refused while another transaction holds a row of it.
func refusedBesideAWriter(t *testing.T, e autoEngine, cfg migrate.Config, want error) {
	t.Helper()
	db := freshAutoDB(t, e, "acl")
	release := func(gen int) []migrate.Contribution {
		var extra []ddl.ColumnSpec
		count := map[string]string{render.DialectPostgres: "text", render.DialectMySQL: "VARCHAR(20)"}[e.name]
		if gen > 1 {
			extra = append(extra, noteColumn(widgetsT("acl")))
			if want == migrate.ErrValueDoesNotConvert {
				count = map[string]string{render.DialectPostgres: "integer", render.DialectMySQL: "INT"}[e.name]
			}
		}
		counted := ddl.Column(sqlb.Col[*string](ordersT("acl"), "count")).As(ddl.RawType[*string](count))
		return []migrate.Contribution{
			{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{movedTable(e, widgetsT("acl"), "red", false, extra...)}},
			{Owner: "acme/beside", Generation: gen, After: []string{"acme/widgets"}, Tables: []migrate.Table{movedTable(e, ordersT("acl"), "red", gen > 1 && want == migrate.ErrColumnHoldsNull, counted)}},
		}
	}
	if _, err := migrate.Auto(t.Context(), db, cfg, release(1)...); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO acl_orders (id, name, count) VALUES (1, NULL, 'many'), (2, 'crate', '2')")
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("UPDATE acl_orders SET color = 'blue' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Auto(t.Context(), db, cfg, release(2)...); !errors.Is(err, want) || !strings.Contains(err.Error(), saysNothingMade) {
		t.Errorf("beside a transaction that writes the table: %v, want %v", err, want)
	}
}

// TestRefused_ChecksItCannotAsk: a check the database cannot answer before the
// run's own changes refuses nothing there: one that names a label the run adds
// to an enum runs in its change, and the release is made.
func TestRefused_ChecksItCannotAsk(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "acq")
	dropEnumsAfter(t, db, "acq", "")
	w := widgetsT("acq")
	state := sqlb.Col[widgetState](w, "state")
	release := func(gen int, labels ...widgetState) migrate.Contribution {
		c := enumWidgets("acq", "", gen, "new", labels)
		if gen > 1 {
			c.Tables[0] = c.Tables[0].(*ddl.CreateTableReady[pg.Dialect]).Constraint(ddl.Check(constraintOf("acq", "acq_known"), sqlb.NotEq(state, "void")))
		}
		return c
	}
	cfg := autoConfig(e, "acq")
	if _, err := migrate.Auto(t.Context(), db, cfg, release(1, "new")); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO acq_widgets (id) VALUES (1)")
	res, err := migrate.Auto(t.Context(), db, cfg, release(2, "new", "void"))
	if err != nil || !slices.Contains(appliedKinds(res), `add check table "acq_widgets" check "acq_known"`) {
		t.Fatalf("applied %q, %v", appliedKinds(res), err)
	}
}
