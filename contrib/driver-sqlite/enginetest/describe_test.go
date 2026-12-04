package enginetest

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	driversqlite "github.com/ubgo/sqlb/contrib/driver-sqlite"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
	"github.com/ubgo/sqlb/sqlite"
)

var (
	dcItems  = sqlb.Table{Name: "dc_items", Alias: "i"}
	dcID     = sqlb.Col[int64](dcItems, "id")
	dcPrice  = sqlb.Col[int64](dcItems, "price")
	dcDouble = sqlb.Col[int64](dcItems, "double_price")
	dcTriple = sqlb.Col[int64](dcItems, "triple_price")
	dcName   = sqlb.Col[string](dcItems, "name")
)

// dcTable is one table using every SQLite clause that adds to a column's
// description, a check, and an index schema.Index cannot describe.
func dcTable() *sqlite.CreateTableReady {
	return sqlite.CreateTable(dcItems).Column(
		ddl.Column(dcID), ddl.Column(dcPrice), ddl.Column(dcDouble), ddl.Column(dcTriple), ddl.Column(dcName),
	).Constraint(
		ddl.Check(ddl.TableConstraint{Table: dcItems, Name: "dc_items_price_ok"}, sqlb.Greater(dcPrice, int64(0))),
	).Clause(
		sqlite.AutoincrementKey(dcID),
		sqlite.GeneratedStored(dcDouble, sqlb.Mul(dcPrice, sqlb.Literal[int64]("2"))),
		sqlite.GeneratedVirtual(dcTriple, sqlb.Mul(dcPrice, sqlb.Literal[int64]("3"))),
		sqlite.ColumnCollate(dcName, sqlite.NoCase),
	).Index(sqlite.CreateIndex(sqlite.Index{Name: "dc_items_name_lower"}, dcItems).On(sqlite.IndexExpr(sqlb.Lower(dcName))))
}

// TestDescribe_CatalogueMatchesTheDescriptionOnSQLite creates dcTable and
// checks every field the description gained against what SQLite keeps. SQLite
// has a catalogue for some of it and not the rest, so each is read where it
// lives: nullability and whether a column is generated, and stored, from
// PRAGMA table_xinfo; a generated expression from the CREATE TABLE text SQLite
// stores verbatim; the collation by behaviour, a NOCASE column matching
// another case; the check by behaviour, SQLite refusing a row and naming the
// described check; and the index the description names in EngineIndexes from
// PRAGMA index_list. The AUTOINCREMENT key is the primary key and no identity,
// since SQLite has none.
func TestDescribe_CatalogueMatchesTheDescriptionOnSQLite(t *testing.T) {
	db, err := driversqlite.Memory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	s, err := dcTable().Build()
	run(t, db, s, err)
	d, err := dcTable().Describe()
	if err != nil {
		t.Fatal(err)
	}

	rows, err := db.QueryContext(ctx, `SELECT name, "notnull", hidden FROM pragma_table_xinfo('dc_items') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	live := map[string]schema.Column{}
	for rows.Next() {
		var name string
		var notNull, hidden int
		if err := rows.Scan(&name, &notNull, &hidden); err != nil {
			t.Fatal(err)
		}
		// hidden is 2 for a virtual generated column and 3 for a stored one.
		live[name] = schema.Column{Name: name, Nullable: notNull == 0, Generated: schema.Generated{Stored: hidden == 3, Expr: map[bool]string{true: "generated"}[hidden >= 2]}}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	var table string
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type = 'table' AND name = 'dc_items'`).Scan(&table); err != nil {
		t.Fatal(err)
	}
	if len(live) != len(d.Columns) {
		t.Fatalf("the catalogue has %d columns, the description %d", len(live), len(d.Columns))
	}
	for _, dc := range d.Columns {
		lc := live[dc.Name]
		if dc.Identity != schema.IdentityNone {
			t.Errorf("column %s is described as an identity, which SQLite has none of", dc.Name)
		}
		want := schema.Column{Name: dc.Name, Nullable: dc.Nullable, Generated: schema.Generated{Stored: dc.Generated.Stored}}
		if dc.Generated.Expr != "" {
			want.Generated.Expr = "generated"
			if !strings.Contains(table, "GENERATED ALWAYS AS ("+dc.Generated.Expr+")") {
				t.Errorf("column %s: SQLite's stored text does not hold the described expression %q:\n%s", dc.Name, dc.Generated.Expr, table)
			}
		}
		if !reflect.DeepEqual(lc, want) {
			t.Errorf("column %s: catalogue %+v, description %+v", dc.Name, lc, want)
		}
	}
	if !reflect.DeepEqual(d.PrimaryKey, []string{"id"}) {
		t.Errorf("primary key %v", d.PrimaryKey)
	}

	if c, _ := d.Column("name"); c.Collation != "NOCASE" {
		t.Errorf("name is described with collation %q", c.Collation)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO dc_items (price, name) VALUES (5, 'Ada')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM dc_items WHERE name = 'ada'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the NOCASE column did not match another case: %d %v", n, err)
	}

	if len(d.Checks) != 1 {
		t.Fatalf("checks %+v", d.Checks)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO dc_items (price, name) VALUES (-1, 'Bob')`)
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed: "+d.Checks[0].Name) {
		t.Errorf("SQLite did not refuse the row under the described check %s: %v", d.Checks[0].Name, err)
	}

	var indexes []string
	rows, err = db.QueryContext(ctx, `SELECT name FROM pragma_index_list('dc_items') WHERE origin = 'c' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if !reflect.DeepEqual(indexes, []string{"dc_items_name_lower"}) || !reflect.DeepEqual(d.EngineIndexes, []schema.EngineIndexRef{{Name: "dc_items_name_lower"}}) || len(d.Indexes) != 0 {
		t.Errorf("catalogue indexes %v; described indexes %+v, engine indexes %+v", indexes, d.Indexes, d.EngineIndexes)
	}
	if err := d.Validate(); err != nil {
		t.Errorf("the description is invalid: %v", err)
	}
}
