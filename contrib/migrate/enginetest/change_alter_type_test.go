package enginetest

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The type changes, which phase 1 makes on Postgres alone (spec 7.4): a
// widening runs on its own, flagged when the server rewrites the table for
// it; any other change runs only under Config.AllowTypeChange and only when
// every value converts. A raw type is compared like a portable one, so an
// integer declared over a live bigint is refused when the owner adopts the
// column (milestone M1, gap 2).

// typedWidgets is kt_widgets with qty, sku, price and code of the given types,
// sku under the "C" collation, for the generation gen of acme/widgets.
func typedWidgets(gen int, qty ddl.SQLType[int64], sku, price, code ddl.SQLType[string]) migrate.Contribution {
	w := widgetsT("kt")
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	q, s, p, c := sqlb.Col[int64](w, "qty"), sqlb.Col[string](w, "sku"), sqlb.Col[string](w, "price"), sqlb.Col[string](w, "code")
	table := pg.CreateTable(w).
		Column(ddl.Column(id), ddl.Column(name), ddl.Column(q).As(qty), ddl.Column(s).As(sku), ddl.Column(p).As(price), ddl.Column(c).As(code)).
		Clause(pg.PrimaryKey(id), pg.ColumnCollate(s, "C"))
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
}

// The column types the generations below declare.
var (
	rawInteger   = ddl.RawType[int64]("integer")
	bigint       = ddl.Portable[int64](schema.TypeBigInt)
	varchar20    = ddl.RawType[string]("varchar(20)")
	varchar40    = ddl.RawType[string]("VARCHAR(40)")
	varchar5     = ddl.RawType[string]("varchar(5)")
	numeric10    = ddl.RawType[string]("numeric(10,2)")
	numeric12    = ddl.RawType[string]("decimal(12, 2)")
	textType     = ddl.RawType[string]("text")
	integerOfStr = ddl.RawType[string]("int4")
)

// TestChangeAlterType_Postgres runs acme/widgets through five generations on a
// table holding rows. Each step reads the column's type and collation back
// with its own SQL, pinned by attname, checks the rows, and requires an empty
// plan afterwards.
//
//  1. A longer varchar and a wider numeric: widened in place, the table's
//     file node does not move, and sku keeps its "C" collation.
//  2. qty integer to bigint: refused while a view uses the column, then,
//     the view dropped, widened with the table rewritten, its file node
//     moved.
//  3. code text to integer: refused without AllowTypeChange; under it,
//     refused with ErrValueDoesNotConvert naming the value that is not a
//     number, the column left as it was; converted once the value is fixed.
//  4. sku varchar(40) to varchar(5): refused under AllowTypeChange while a
//     value is longer, which the conversion alone would have cut silently.
func TestChangeAlterType_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kt")
	t.Cleanup(func() { _, _ = db.Exec(`DROP VIEW IF EXISTS kt_totals`) })
	ctx := t.Context()
	cfg := autoConfig(e, "kt")
	allow := cfg
	allow.AllowTypeChange = true

	gen1 := typedWidgets(1, rawInteger, varchar20, numeric10, textType)
	if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO kt_widgets (id, name, qty, sku, price, code) VALUES (1, 'bolt', 5, 'A-1', 1.50, '42'), (2, 'nut', 7, 'LONG-22', 2.25, 'x9')`)

	gen2 := typedWidgets(2, rawInteger, varchar40, numeric12, textType)
	node := fileNode(t, db, "kt_widgets")
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil || len(res.Applied) != 2 {
		t.Fatalf("generation 2 applied\n%s%v", res.Applied.Text(), err)
	}
	for _, c := range res.Applied {
		if c.Kind != migrate.ChangeAlterType || c.Rewrites || c.Effect != migrate.EffectAdditive {
			t.Errorf("%s: %s, rewrites %v, %s; want an additive alter type in place", c.Object, c.Kind, c.Rewrites, c.Effect)
		}
	}
	if got := fileNode(t, db, "kt_widgets"); got != node {
		t.Errorf("widening in place moved the file node from %s to %s", node, got)
	}
	wantTypes(t, db, map[string]string{"sku": "character varying(40)", "price": "numeric(12,2)", "qty": "integer"})
	if got := scalarOf(t, db, `SELECT collname FROM pg_attribute a JOIN pg_collation c ON c.oid = a.attcollation WHERE attrelid = 'kt_widgets'::regclass AND attname = 'sku'`); got != "C" {
		t.Errorf("sku's collation is %q after the change, want C", got)
	}
	typedRowsIntact(t, db, "42,x9")
	wantEmptyPlan(t, db, cfg, gen2)

	gen3 := typedWidgets(3, bigint, varchar40, numeric12, textType)
	mustExec(t, db, `CREATE VIEW kt_totals AS SELECT sum(qty) AS total FROM kt_widgets`)
	_, err = migrate.Auto(ctx, db, cfg, gen3)
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "a view uses") {
		t.Fatalf("a type change on a column a view uses: %v, want refused naming the view", err)
	}
	mustExec(t, db, `DROP VIEW kt_totals`)
	node = fileNode(t, db, "kt_widgets")
	res, err = migrate.Auto(ctx, db, cfg, gen3)
	if err != nil || len(res.Applied) != 1 || !res.Applied[0].Rewrites || res.Applied[0].Effect != migrate.EffectAdditive {
		t.Fatalf("generation 3 applied\n%s%v; want qty widened with a rewrite", res.Applied.Text(), err)
	}
	if got := fileNode(t, db, "kt_widgets"); got == node {
		t.Errorf("integer to bigint is flagged as a rewrite and the file node stayed %s", node)
	}
	wantTypes(t, db, map[string]string{"qty": "bigint"})
	typedRowsIntact(t, db, "42,x9")
	wantEmptyPlan(t, db, cfg, gen3)

	gen4 := typedWidgets(4, bigint, varchar40, numeric12, integerOfStr)
	if _, err := migrate.Auto(ctx, db, cfg, gen4); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "AllowTypeChange") {
		t.Fatalf("text to integer without AllowTypeChange: %v, want refused naming AllowTypeChange", err)
	}
	if _, err := migrate.Auto(ctx, db, allow, gen4); !errors.Is(err, migrate.ErrValueDoesNotConvert) || !strings.Contains(err.Error(), `"x9"`) {
		t.Fatalf("text to integer over a value that is not a number: %v, want ErrValueDoesNotConvert naming x9", err)
	}
	wantTypes(t, db, map[string]string{"code": "text"})
	typedRowsIntact(t, db, "42,x9")
	mustExec(t, db, `UPDATE kt_widgets SET code = '9' WHERE id = 2`)
	res, err = migrate.Auto(ctx, db, allow, gen4)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Effect != migrate.EffectBreaking || !res.Applied[0].Rewrites {
		t.Fatalf("generation 4 applied\n%s%v; want code converted, breaking, rewriting", res.Applied.Text(), err)
	}
	wantTypes(t, db, map[string]string{"code": "integer"})
	typedRowsIntact(t, db, "42,9")
	wantEmptyPlan(t, db, cfg, gen4)

	gen5 := typedWidgets(5, bigint, varchar5, numeric12, integerOfStr)
	if _, err := migrate.Auto(ctx, db, allow, gen5); !errors.Is(err, migrate.ErrValueDoesNotConvert) || !strings.Contains(err.Error(), `"LONG-22"`) {
		t.Fatalf("varchar(40) to varchar(5) over a longer value: %v, want ErrValueDoesNotConvert naming LONG-22", err)
	}
	wantTypes(t, db, map[string]string{"sku": "character varying(40)"})
	typedRowsIntact(t, db, "42,9")
}

// TestAuto_PostgresRawTypeAdoptedIsCompared is milestone M1's gap 2: a table
// made by a hand-written migration with a bigint column, declared for the
// first time with RawType("integer"), is refused naming both types, rather
// than adopted as if it matched; declared as the database has it, in another
// spelling of the same type, it is adopted with nothing to apply.
func TestAuto_PostgresRawTypeAdoptedIsCompared(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "ku")
	ctx := t.Context()
	cfg := autoConfig(e, "ku")
	mustExec(t, db, `CREATE TABLE ku_widgets (id bigint PRIMARY KEY, name text NOT NULL, qty bigint NOT NULL, sku character varying(20) NOT NULL)`)
	declare := func(qty string) migrate.Contribution {
		w := widgetsT("ku")
		table := pg.CreateTable(w).
			Column(ddl.Column(sqlb.Col[int64](w, "id")), ddl.Column(sqlb.Col[string](w, "name")),
				ddl.Column(sqlb.Col[int64](w, "qty")).As(ddl.RawType[int64](qty)), ddl.Column(sqlb.Col[string](w, "sku")).As(ddl.RawType[string]("VARCHAR(20)"))).
			Clause(pg.PrimaryKey(sqlb.Col[int64](w, "id")))
		return migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{table}}
	}
	_, err := migrate.Auto(ctx, db, cfg, declare("integer"))
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "type: live bigint, declared integer") {
		t.Fatalf("an integer declared over a live bigint: %v, want refused naming both", err)
	}
	wantTypes2(t, db, "ku_widgets", map[string]string{"qty": "bigint"})
	res, err := migrate.Auto(ctx, db, cfg, declare("int8"))
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("declared as the database has it\n%s%v", res.Applied.Text(), err)
	}
	wantEmptyPlan(t, db, cfg, declare("int8"))
}

// scalarOf is one value q reads, as text.
func scalarOf(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(q).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s.String
}

// fileNode is the table's file node, which moves when Postgres rewrites it.
func fileNode(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	return scalarOf(t, db, `SELECT pg_relation_filenode('`+table+`')`)
}

// wantTypes fails unless each kt_widgets column has the type format_type
// prints for it.
func wantTypes(t *testing.T, db *sql.DB, want map[string]string) {
	t.Helper()
	wantTypes2(t, db, "kt_widgets", want)
}

// wantTypes2 fails unless each of table's columns has the type format_type
// prints for it, read from pg_attribute by attname.
func wantTypes2(t *testing.T, db *sql.DB, table string, want map[string]string) {
	t.Helper()
	for col, typ := range want {
		var got string
		if err := db.QueryRow(`SELECT format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = to_regclass($1) AND attname = $2`, table, col).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != typ {
			t.Errorf("%s.%s is %s, want %s", table, col, got, typ)
		}
	}
}

// typedRowsIntact fails unless kt_widgets still holds its two rows, every
// value as written, code as codes says, in id order.
func typedRowsIntact(t *testing.T, db *sql.DB, codes string) {
	t.Helper()
	got := scalarOf(t, db, `SELECT string_agg(concat_ws('|', id, name, qty, sku, price), ',' ORDER BY id) || ' ' || string_agg(code::text, ',' ORDER BY id) FROM kt_widgets`)
	if want := "1|bolt|5|A-1|1.50,2|nut|7|LONG-22|2.25 " + codes; got != want {
		t.Errorf("kt_widgets holds %q, want %q", got, want)
	}
}

// wantEmptyPlan fails unless a plan of cs on db applies nothing.
func wantEmptyPlan(t *testing.T, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) {
	t.Helper()
	if text := planText(t, db, cfg, cs...); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
}
