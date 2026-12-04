package enginetest

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

var (
	dcItems  = sqlb.Table{Name: "dc_items", Alias: "i"}
	dcID     = sqlb.Col[int64](dcItems, "id")
	dcPrice  = sqlb.Col[int64](dcItems, "price")
	dcDouble = sqlb.Col[int64](dcItems, "double_price")
	dcTriple = sqlb.Col[int64](dcItems, "triple_price")
	dcName   = sqlb.Col[string](dcItems, "name")
	dcBody   = sqlb.Col[string](dcItems, "body")
	dcNote   = sqlb.Col[string](dcItems, "note")
)

// dcTable is one table using every MySQL clause that adds to a column's or
// the table's description, a check, and two FULLTEXT indexes, one written in
// the statement and one carried by it.
func dcTable() *mysql.CreateTableReady {
	return mysql.CreateTable(dcItems).Column(
		ddl.Column(dcID), ddl.Column(dcPrice), ddl.Column(dcDouble), ddl.Column(dcTriple), ddl.Column(dcName),
		ddl.Column(dcBody).As(ddl.RawType[string]("TEXT")), ddl.Column(dcNote).As(ddl.RawType[string]("TEXT")),
	).Clause(
		mysql.AutoIncrement(dcID), mysql.PrimaryKey(dcID),
		mysql.GeneratedStored(dcDouble, sqlb.Mul(dcPrice, sqlb.Literal[int64]("2"))),
		mysql.GeneratedVirtual(dcTriple, sqlb.Mul(dcPrice, sqlb.Literal[int64]("3"))),
		mysql.ColumnCollate(dcName, "utf8mb4_bin"), mysql.ColumnComment(dcName, "shown to buyers"),
		mysql.Check(mysql.TableConstraint{Table: dcItems, Name: "dc_items_price_ok"}, sqlb.Greater(dcPrice, int64(0))),
		mysql.TableFulltext(mysql.Index{Name: "dc_items_body_fts"}, dcBody),
		mysql.TableComment("catalogue items"),
	).Index(mysql.CreateIndex(mysql.Index{Name: "dc_items_note_fts"}, dcItems).Fulltext().On(mysql.IndexKey(dcNote)))
}

// TestDescribe_CatalogueMatchesTheDescriptionOnMySQL creates dcTable and reads
// back from information_schema every field the description gained: each
// column's AUTO_INCREMENT as a BY DEFAULT identity, its generated expression
// and storage, its collation where the definition states one, its comment and
// nullability; the table's comment; its check; and the FULLTEXT indexes the
// description names in EngineIndexes. A collation the description leaves
// empty is not compared, because empty means the definition states none and
// the catalogue then reports the table's default.
//
// An expression is compared by meaning: the described text is executed again
// on a probe table, as a generated column or a check, and MySQL's reprint of
// the probe must equal its reprint of the real table.
func TestDescribe_CatalogueMatchesTheDescriptionOnMySQL(t *testing.T) {
	db := openOrSkip(t)
	ctx := context.Background()
	cleanup(t, db, "DROP TABLE IF EXISTS dc_items", "DROP TABLE IF EXISTS dc_probe")
	_, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS dc_items")
	runDDL(t, db, dcTable())
	d, err := dcTable().Describe()
	if err != nil {
		t.Fatal(err)
	}

	rows, err := db.QueryContext(ctx, `SELECT column_name, is_nullable, extra, generation_expression, coalesce(collation_name, ''), column_comment
		FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'dc_items' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	type liveColumn struct {
		col  schema.Column
		expr string
	}
	live := map[string]liveColumn{}
	for rows.Next() {
		var name, nullable, extra, expr, collation, comment string
		if err := rows.Scan(&name, &nullable, &extra, &expr, &collation, &comment); err != nil {
			t.Fatal(err)
		}
		c := schema.Column{Name: name, Nullable: nullable == "YES", Collation: collation, Comment: comment}
		extra = strings.ToUpper(extra)
		if strings.Contains(extra, "AUTO_INCREMENT") {
			c.Identity = schema.IdentityByDefault
		}
		c.Generated.Stored = strings.Contains(extra, "STORED GENERATED")
		live[name] = liveColumn{col: c, expr: expr}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if len(live) != len(d.Columns) {
		t.Fatalf("the catalogue has %d columns, the description %d", len(live), len(d.Columns))
	}
	for _, dc := range d.Columns {
		lc := live[dc.Name]
		if dc.Collation == "" {
			lc.col.Collation = ""
		}
		want := schema.Column{Name: dc.Name, Nullable: dc.Nullable, Identity: dc.Identity, Collation: dc.Collation, Comment: dc.Comment, Generated: schema.Generated{Stored: dc.Generated.Stored}}
		if !reflect.DeepEqual(lc.col, want) {
			t.Errorf("column %s: catalogue %+v, description %+v", dc.Name, lc.col, want)
		}
		if (dc.Generated.Expr == "") != (lc.expr == "") {
			t.Errorf("column %s: catalogue expression %q, described %q", dc.Name, lc.expr, dc.Generated.Expr)
			continue
		}
		if dc.Generated.Expr == "" {
			continue
		}
		kind := map[bool]string{true: "STORED", false: "VIRTUAL"}[dc.Generated.Stored]
		probe := myReprint(t, db, "ALTER TABLE dc_probe ADD COLUMN g BIGINT AS ("+dc.Generated.Expr+") "+kind,
			"SELECT generation_expression FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'dc_probe' AND column_name = 'g'")
		if probe != lc.expr {
			t.Errorf("column %s: the described expression reprints as %q, the catalogue holds %q", dc.Name, probe, lc.expr)
		}
	}

	var comment string
	if err := db.QueryRowContext(ctx, `SELECT table_comment FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'dc_items'`).Scan(&comment); err != nil {
		t.Fatal(err)
	}
	if comment != d.Comment || comment == "" {
		t.Errorf("table comment: catalogue %q, description %q", comment, d.Comment)
	}

	checks := map[string]string{}
	rows, err = db.QueryContext(ctx, `SELECT tc.constraint_name, cc.check_clause FROM information_schema.table_constraints tc
		JOIN information_schema.check_constraints cc ON cc.constraint_schema = tc.constraint_schema AND cc.constraint_name = tc.constraint_name
		WHERE tc.table_schema = DATABASE() AND tc.table_name = 'dc_items' AND tc.constraint_type = 'CHECK'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name, clause string
		if err := rows.Scan(&name, &clause); err != nil {
			t.Fatal(err)
		}
		checks[name] = clause
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if len(checks) != 1 || len(d.Checks) != 1 {
		t.Fatalf("the catalogue has checks %v, the description %+v", checks, d.Checks)
	}
	for _, ck := range d.Checks {
		probe := myReprint(t, db, "ALTER TABLE dc_probe ADD CONSTRAINT dc_probe_ck CHECK ("+ck.Expr+")",
			"SELECT check_clause FROM information_schema.check_constraints WHERE constraint_schema = DATABASE() AND constraint_name = 'dc_probe_ck'")
		if probe != checks[ck.Name] {
			t.Errorf("check %s: the described expression reprints as %q, the catalogue holds %q", ck.Name, probe, checks[ck.Name])
		}
	}

	var fulltext []string
	rows, err = db.QueryContext(ctx, `SELECT DISTINCT index_name FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND table_name = 'dc_items' AND index_type = 'FULLTEXT' ORDER BY index_name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		fulltext = append(fulltext, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	var described []string
	for _, ix := range d.EngineIndexes {
		described = append(described, ix.Name)
	}
	if !reflect.DeepEqual(fulltext, []string{"dc_items_body_fts", "dc_items_note_fts"}) || !reflect.DeepEqual(described, fulltext) || len(d.Indexes) != 0 {
		t.Errorf("catalogue FULLTEXT %v; described indexes %+v, engine indexes %v", fulltext, d.Indexes, described)
	}
	if err := d.Validate(); err != nil {
		t.Errorf("the description is invalid: %v", err)
	}
}

// myReprint runs add on a fresh probe table holding the one column the
// described expressions read, reads back MySQL's reprint with read, and drops
// the probe, so a described expression is checked by what the server makes of
// it rather than by its spelling.
func myReprint(t *testing.T, db *sql.DB, add, read string) string {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{"DROP TABLE IF EXISTS dc_probe", "CREATE TABLE dc_probe (price BIGINT NOT NULL)", add} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var out string
	if err := db.QueryRowContext(ctx, read).Scan(&out); err != nil {
		t.Fatalf("%s: %v", read, err)
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE dc_probe"); err != nil {
		t.Fatal(err)
	}
	return out
}
