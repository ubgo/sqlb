package enginetest

import (
	"context"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A key that states a collation of its own keeps it when its column's
// collation changes, so the change's duplicate check passes it by: checked
// under the column's new collation it would refuse a change the engine
// makes, the key's uniqueness being what it was.

// ownKeyWidgets is acme/widgets at gen on SQLite under prefix:
// prefix_widgets (id, tenant, name VARCHAR(40) NOT NULL) with name under
// coll, none for "", and a unique key on (name, tenant) whose name part
// states BINARY: a table constraint (UniqueOn) when constraint is true, a
// CREATE UNIQUE INDEX otherwise.
func ownKeyWidgets(prefix string, gen int, coll string, constraint bool) migrate.Contribution {
	w := widgetsT(prefix)
	id, tenant, name := sqlb.Col[int64](w, "id"), sqlb.Col[int64](w, "tenant"), sqlb.Col[string](w, "name")
	columns := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(tenant), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(40)"))}
	clauses := []ddl.TableClause[sqliteddl.Dialect]{sqliteddl.PrimaryKey(id)}
	if coll == "NOCASE" {
		clauses = append(clauses, sqliteddl.ColumnCollate(name, sqliteddl.NoCase))
	}
	table := sqliteddl.CreateTable(w).Columns(columns)
	if constraint {
		clauses = append(clauses, sqliteddl.UniqueOn(sqliteddl.Key(name).Collate(sqliteddl.Binary), sqliteddl.Key(tenant)).
			Named(sqliteddl.TableConstraint{Table: w, Name: prefix + "_widgets_name_tenant"}))
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table.Clause(clauses...)}}
	}
	ix := sqliteddl.CreateIndex(sqliteddl.Index{Name: prefix + "_widgets_name_tenant"}, w).Unique().
		On(sqliteddl.IndexKey(name).Collate(sqliteddl.Binary), sqliteddl.IndexKey(tenant))
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table.Clause(clauses...).Index(ix)}}
}

// TestChangeAlterCollation_SQLiteKeyWithItsOwnCollation changes name from
// BINARY to NOCASE over 'Alice' and 'alice' of one tenant, under a unique
// key whose name part states BINARY, as a table constraint and as an index:
// the change runs, where the duplicate check once refused it, the column
// then compares without case, and the key still holds the two rows apart
// and refuses a second 'alice'. The key's collation survives the rebuild,
// which writes it from the declaration.
func TestChangeAlterCollation_SQLiteKeyWithItsOwnCollation(t *testing.T) {
	for _, constraint := range []bool{true, false} {
		shape := map[bool]string{true: "constraint", false: "index"}[constraint]
		t.Run(shape, func(t *testing.T) {
			e := autoEngines()[render.DialectSQLite]
			db := sqliteDBs["memory"](t)
			cfg := autoConfig(e, "ako")
			ctx := context.Background()
			if _, err := migrate.Auto(ctx, db, cfg, ownKeyWidgets("ako", 1, "", constraint)); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `INSERT INTO ako_widgets (id, tenant, name) VALUES (1, 1, 'Alice'), (2, 1, 'alice')`)
			wantCollationChange(t, db, cfg, "ako", ownKeyWidgets("ako", 2, "NOCASE", constraint))
			if got := scalarOf(t, db, `SELECT count(*) FROM ako_widgets WHERE name = 'ALICE'`); got != "2" {
				t.Fatalf("after the change name = 'ALICE' matches %s rows, want 2 (the column compares without case)", got)
			}
			if _, err := db.Exec(`INSERT INTO ako_widgets (id, tenant, name) VALUES (3, 1, 'alice')`); err == nil {
				t.Fatal("a second 'alice' of tenant 1 was accepted: the rebuild lost the key")
			}
			mustExec(t, db, `INSERT INTO ako_widgets (id, tenant, name) VALUES (4, 1, 'ALICE')`)
		})
	}
}
