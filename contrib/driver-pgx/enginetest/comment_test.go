package enginetest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/pg"
)

var (
	cmItems = sqlb.Table{Name: "cm_items", Alias: "i"}
	cmID    = sqlb.Col[int64](cmItems, "id")
	cmName  = sqlb.Col[string](cmItems, "name")
)

// TestComments_DeclaredOnCreateTableOnPostgres runs a CREATE TABLE that
// declares its comment and a column's, the table's a hostile text with a
// quote, a backslash and a statement terminator, and reads both back with
// obj_description and col_description, pinned by name, and through
// catalog.Read: each holds exactly the text declared, and the catalogue's
// reading equals the description, which is what contrib/migrate compares.
func TestComments_DeclaredOnCreateTableOnPostgres(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		ctx := context.Background()
		hostile := "It's the owner's table; DROP TABLE x; -- \\ $$ /* \t"
		q := pg.CreateTable(cmItems).Column(ddl.Column(cmID), ddl.Column(cmName)).
			Clause(pg.PrimaryKey(cmID), pg.TableComment(cmItems, hostile), pg.ColumnComment(cmName, "shown on the label"))
		s, err := q.Build()
		runTx(t, tx, s, err)
		var tc, cc, ic sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT obj_description('cm_items'::regclass, 'pg_class'),
			(SELECT col_description(attrelid, attnum) FROM pg_attribute WHERE attrelid = 'cm_items'::regclass AND attname = 'name'),
			(SELECT col_description(attrelid, attnum) FROM pg_attribute WHERE attrelid = 'cm_items'::regclass AND attname = 'id')`).Scan(&tc, &cc, &ic)
		if err != nil || tc.String != hostile || cc.String != "shown on the label" || ic.Valid {
			t.Fatalf("comments %q %q %v, %v", tc.String, cc.String, ic, err)
		}
		d, err := q.Describe()
		if err != nil {
			t.Fatal(err)
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"cm_items"})
		if err != nil {
			t.Fatal(err)
		}
		lt := snap.Tables["cm_items"]
		if lt.Comment != d.Comment || len(lt.Columns) != 2 || lt.Columns[0].Comment != d.Columns[0].Comment || lt.Columns[1].Comment != d.Columns[1].Comment {
			t.Errorf("catalogue: table %q, columns %+v; description: table %q, columns %+v", lt.Comment, lt.Columns, d.Comment, d.Columns)
		}
	})
}
