package enginetest

import (
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// The default and nullability changes, which phase 1 makes on Postgres alone
// (spec 7.4). A literal default is set or dropped whenever it differs; an
// expression default only when the definition changed since the owner's
// recorded state, because Postgres prints one in a form of its own. SET NOT
// NULL is three changes, so the table is never locked while every row is
// read, and is refused with an example row while a NULL is there. Each case
// reads the result back with its own catalogue SQL, pinned by attname and
// conname, checks the rows, and requires an empty plan afterwards.

// defaultWidgets is <prefix>_widgets at generation gen of acme/widgets: status
// text NOT NULL with the literal default status, none when it is empty, and
// expires_at with the expression default now() + interval '<span>'.
func defaultWidgets(prefix string, gen int, status, span string) migrate.Contribution {
	w := widgetsT(prefix)
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	st := ddl.Column(sqlb.Col[string](w, "status"))
	if status != "" {
		st = st.Default(status)
	}
	expires := ddl.Column(sqlb.Col[time.Time](w, "expires_at")).DefaultExpr(sqlb.Literal[time.Time]("now() + interval '" + span + "'"))
	table := pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), st, expires).Clause(pg.PrimaryKey(id))
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
}

// liveDefault is the default the catalogue holds for column of table, read
// from pg_attrdef by attname; empty for none.
func liveDefault(t *testing.T, db *sql.DB, table, column string) string {
	t.Helper()
	return scalarOf(t, db, `SELECT (SELECT pg_get_expr(d.adbin, d.adrelid) FROM pg_attrdef d JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
		WHERE d.adrelid = '`+table+`'::regclass AND a.attname = '`+column+`')`)
}

// TestChangeSetDefault_Postgres changes a literal and an expression default
// of a table holding rows. The expression Postgres prints otherwise than its
// definition is not changed while the definition stays as recorded, and is
// changed once the definition moves; the rows keep their values and a new row
// takes the new defaults.
func TestChangeSetDefault_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "ks")
	ctx := t.Context()
	cfg := autoConfig(e, "ks")

	gen1 := defaultWidgets("ks", 1, "new", "30 days")
	if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
		t.Fatal(err)
	}
	if got := liveDefault(t, db, "ks_widgets", "expires_at"); got != "(now() + '30 days'::interval)" {
		t.Fatalf("expires_at's default reads %q; the case needs Postgres to print it otherwise than declared", got)
	}
	wantEmptyPlan(t, db, cfg, gen1)
	mustExec(t, db, `INSERT INTO ks_widgets (id, name, status, expires_at) VALUES (1, 'bolt', 'sold', '2026-01-01 00:00:00+00'), (2, 'nut', 'new', '2026-02-01 00:00:00+00')`)

	gen2 := defaultWidgets("ks", 2, "active", "7 days")
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil || len(res.Applied) != 2 {
		t.Fatalf("generation 2 applied\n%s%v; want two set defaults", res.Applied.Text(), err)
	}
	for _, c := range res.Applied {
		if c.Kind != migrate.ChangeSetDefault || c.Effect != migrate.EffectAdditive {
			t.Errorf("%s: %s, %s; want an additive set default", c.Object, c.Kind, c.Effect)
		}
	}
	if got := liveDefault(t, db, "ks_widgets", "status"); got != "'active'::text" {
		t.Errorf("status's default is %q, want 'active'::text", got)
	}
	if got := liveDefault(t, db, "ks_widgets", "expires_at"); got != "(now() + '7 days'::interval)" {
		t.Errorf("expires_at's default is %q, want (now() + '7 days'::interval)", got)
	}
	if got := scalarOf(t, db, `SELECT string_agg(id || ':' || status || ':' || CAST(expires_at AT TIME ZONE 'UTC' AS date), ',' ORDER BY id) FROM ks_widgets`); got != "1:sold:2026-01-01,2:new:2026-02-01" {
		t.Errorf("the rows are %q after the change", got)
	}
	mustExec(t, db, `INSERT INTO ks_widgets (id, name) VALUES (3, 'cog')`)
	if got := scalarOf(t, db, `SELECT status || ':' || (expires_at BETWEEN now() + interval '6 days' AND now() + interval '8 days') FROM ks_widgets WHERE id = 3`); got != "active:true" {
		t.Errorf("a new row took %q, want the new defaults", got)
	}
	wantEmptyPlan(t, db, cfg, gen2)
}

// TestChangeDropDefault_Postgres drops a literal default the definition no
// longer has, from a table holding rows.
func TestChangeDropDefault_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kx")
	ctx := t.Context()
	cfg := autoConfig(e, "kx")
	if _, err := migrate.Auto(ctx, db, cfg, defaultWidgets("kx", 1, "new", "30 days")); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO kx_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut')`)

	gen2 := defaultWidgets("kx", 2, "", "30 days")
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeDropDefault || res.Applied[0].Effect != migrate.EffectAdditive {
		t.Fatalf("generation 2 applied\n%s%v; want one additive drop default", res.Applied.Text(), err)
	}
	if got := liveDefault(t, db, "kx_widgets", "status"); got != "" {
		t.Errorf("status still has the default %q", got)
	}
	if got := scalarOf(t, db, `SELECT string_agg(id || ':' || status, ',' ORDER BY id) FROM kx_widgets`); got != "1:new,2:new" {
		t.Errorf("the rows are %q after the change", got)
	}
	wantEmptyPlan(t, db, cfg, gen2)
}

// nullWidgets is <prefix>_widgets at generation gen of acme/widgets: sku and
// code nullable, or NOT NULL as the flags say, beside an identity column and
// a stored generated column, which Postgres reads NOT NULL and nullable
// whatever their Go types say, so an empty plan after each step shows
// neither is judged a nullability change.
func nullWidgets(prefix string, gen int, skuNotNull, codeNotNull bool) migrate.Contribution {
	w := widgetsT(prefix)
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	sku, code := ddl.Column(sqlb.Col[*string](w, "sku")), ddl.Column(sqlb.Col[*string](w, "code"))
	if skuNotNull {
		sku = sku.NotNull()
	}
	if codeNotNull {
		code = code.NotNull()
	}
	seq, total := sqlb.Col[int64](w, "seq"), sqlb.Col[int64](w, "total")
	table := pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), sku, code, ddl.Column(seq), ddl.Column(total)).
		Clause(pg.PrimaryKey(id), pg.Identity(seq, pg.ByDefault), pg.GeneratedStored(total, sqlb.Literal[int64]("id * 2")))
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
}

// notNullOf is whether column of table is NOT NULL, from pg_attribute by
// attname.
func notNullOf(t *testing.T, db *sql.DB, table, column string) string {
	t.Helper()
	return scalarOf(t, db, `SELECT attnotnull FROM pg_attribute WHERE attrelid = '`+table+`'::regclass AND attname = '`+column+`'`)
}

// checksOn is the names of table's CHECK constraints, contype 'c', with
// their state: "<name> valid" or "<name> not valid", sorted; Postgres 18's
// NOT NULL constraints, contype 'n', are not checks.
func checksOn(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	return scalarOf(t, db, `SELECT coalesce(string_agg(conname || CASE WHEN convalidated THEN ' valid' ELSE ' not valid' END, ',' ORDER BY conname), '')
		FROM pg_constraint WHERE conrelid = '`+table+`'::regclass AND contype = 'c'`)
}

// openWithNotices opens SQLB_PG_DSN with client_min_messages at debug1 and
// keeps every notice the server sends, which is where Postgres says SET NOT
// NULL proved the column from a check instead of reading the rows.
func openWithNotices(t *testing.T) (*sql.DB, func() []string) {
	t.Helper()
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run on Postgres")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var notices []string
	cfg.RuntimeParams["client_min_messages"] = "debug1"
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		mu.Lock()
		defer mu.Unlock()
		notices = append(notices, n.Message)
	}
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	t.Cleanup(func() { _ = db.Close() })
	return db, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), notices...)
	}
}

// TestChangeSetNotNull_Postgres makes two columns of a table holding rows NOT
// NULL.
//
//  1. sku, while a row holds NULL in it: refused with ErrColumnHoldsNull
//     naming the row by its key, before the temporary check is added, so
//     NULL writes go on as before.
//  2. sku, the row filled: three changes, the first breaking, and Postgres
//     says SET NOT NULL proved the column from the validated check rather
//     than reading the rows; no check is left.
//  3. code, with the temporary check an interrupted run left NOT VALID: the
//     plan starts at the validation and never reports the check as an
//     undeclared one; the validation's own check of the rows names the NULL
//     the NOT VALID check let stay, rather than failing in VALIDATE; then,
//     the row filled, two changes finish it.
func TestChangeSetNotNull_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kv")
	ctx := t.Context()
	cfg := autoConfig(e, "kv")

	gen1 := nullWidgets("kv", 1, false, false)
	if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
		t.Fatal(err)
	}
	wantEmptyPlan(t, db, cfg, gen1)
	mustExec(t, db, `INSERT INTO kv_widgets (id, name, sku, code) VALUES (1, 'bolt', 'A-1', 'c1'), (2, 'nut', NULL, NULL), (3, 'cog', 'C-3', 'c3')`)
	rows := func() string {
		return scalarOf(t, db, `SELECT string_agg(id || ':' || coalesce(sku, '-') || ':' || coalesce(code, '-') || ':' || seq || ':' || total, ',' ORDER BY id) FROM kv_widgets`)
	}

	gen2 := nullWidgets("kv", 2, true, false)
	_, err := migrate.Auto(ctx, db, cfg, gen2)
	if !errors.Is(err, migrate.ErrColumnHoldsNull) || !strings.Contains(err.Error(), `(id) = ("2")`) {
		t.Fatalf("sku NOT NULL over a NULL: %v, want ErrColumnHoldsNull naming the row (id) = (\"2\")", err)
	}
	if got, checks := notNullOf(t, db, "kv_widgets", "sku"), checksOn(t, db, "kv_widgets"); got != "false" || checks != "" {
		t.Errorf("refused, sku is NOT NULL %s and the table has the checks %q; want it untouched", got, checks)
	}
	// NULL writes go on: nothing was added to refuse them.
	mustExec(t, db, `INSERT INTO kv_widgets (id, name) VALUES (4, 'pin')`)
	mustExec(t, db, `DELETE FROM kv_widgets WHERE id = 4`)

	mustExec(t, db, `UPDATE kv_widgets SET sku = 'B-2' WHERE id = 2`)
	ndb, notices := openWithNotices(t)
	res, err := migrate.Auto(ctx, ndb, cfg, gen2)
	if err != nil || len(res.Applied) != 3 {
		t.Fatalf("generation 2 applied\n%s%v; want the three changes of set not null", res.Applied.Text(), err)
	}
	for i, want := range []migrate.Effect{migrate.EffectBreaking, migrate.EffectAdditive, migrate.EffectAdditive} {
		if c := res.Applied[i]; c.Kind != migrate.ChangeSetNotNull || c.Effect != want || c.Object != `table "kv_widgets" column "sku"` {
			t.Errorf("change %d: %s %s, %s; want set not null on sku, %s", i+1, c.Kind, c.Object, c.Effect, want)
		}
	}
	proved := `existing constraints on column "kv_widgets.sku" are sufficient to prove that it does not contain nulls`
	if !slices.Contains(notices(), proved) {
		t.Errorf("Postgres did not say SET NOT NULL used the check; its notices:\n%s", strings.Join(notices(), "\n"))
	}
	if got, checks := notNullOf(t, db, "kv_widgets", "sku"), checksOn(t, db, "kv_widgets"); got != "true" || checks != "" {
		t.Errorf("sku is NOT NULL %s and the table has the checks %q; want NOT NULL and no check left", got, checks)
	}
	if got := rows(); got != "1:A-1:c1:1:2,2:B-2:-:2:4,3:C-3:c3:3:6" {
		t.Errorf("the rows are %q after the change", got)
	}
	wantEmptyPlan(t, db, cfg, gen2)

	mustExec(t, db, `ALTER TABLE kv_widgets ADD CONSTRAINT kv_widgets_code_sqlb_nn CHECK (code IS NOT NULL) NOT VALID`)
	gen3 := nullWidgets("kv", 3, true, true)
	if text := planText(t, db, cfg, gen3); strings.Contains(text, "step 1 of 3") || !strings.Contains(text, "step 2 of 3") {
		t.Errorf("the plan after an interrupted set not null:\n%s\nwant it to start at step 2", text)
	}
	_, err = migrate.Auto(ctx, db, cfg, gen3)
	if !errors.Is(err, migrate.ErrColumnHoldsNull) || !strings.Contains(err.Error(), `(id) = ("2")`) {
		t.Fatalf("code NOT NULL resumed over a NULL: %v, want ErrColumnHoldsNull naming the row (id) = (\"2\")", err)
	}
	mustExec(t, db, `UPDATE kv_widgets SET code = 'c2' WHERE id = 2`)
	res, err = migrate.Auto(ctx, db, cfg, gen3)
	if err != nil || len(res.Applied) != 2 || res.Applied[0].Kind != migrate.ChangeSetNotNull || res.Applied[1].Kind != migrate.ChangeSetNotNull {
		t.Fatalf("generation 3 applied\n%s%v; want the last two changes of set not null", res.Applied.Text(), err)
	}
	for _, f := range res.Findings {
		if strings.Contains(f.String(), "kv_widgets_code_sqlb_nn") {
			t.Errorf("the temporary check was reported: %s", f)
		}
	}
	if got, checks := notNullOf(t, db, "kv_widgets", "code"), checksOn(t, db, "kv_widgets"); got != "true" || checks != "" {
		t.Errorf("code is NOT NULL %s and the table has the checks %q; want NOT NULL and no check left", got, checks)
	}
	if got := rows(); got != "1:A-1:c1:1:2,2:B-2:c2:2:4,3:C-3:c3:3:6" {
		t.Errorf("the rows are %q after the change", got)
	}
	wantEmptyPlan(t, db, cfg, gen3)
}

// TestChangeDropNotNull_Postgres makes a NOT NULL column of a table holding
// rows nullable, then drops the temporary check an interrupted SET NOT NULL
// left on a column the definition declares nullable, which would otherwise
// go on refusing NULL.
func TestChangeDropNotNull_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kw")
	ctx := t.Context()
	cfg := autoConfig(e, "kw")
	if _, err := migrate.Auto(ctx, db, cfg, nullWidgets("kw", 1, true, false)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO kw_widgets (id, name, sku, code) VALUES (1, 'bolt', 'A-1', NULL), (2, 'nut', 'B-2', 'c2')`)

	gen2 := nullWidgets("kw", 2, false, false)
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeDropNotNull || res.Applied[0].Effect != migrate.EffectAdditive {
		t.Fatalf("generation 2 applied\n%s%v; want one additive drop not null", res.Applied.Text(), err)
	}
	if got := notNullOf(t, db, "kw_widgets", "sku"); got != "false" {
		t.Errorf("sku is NOT NULL %s after the change", got)
	}
	mustExec(t, db, `INSERT INTO kw_widgets (id, name, sku) VALUES (3, 'cog', NULL)`)
	if got := scalarOf(t, db, `SELECT string_agg(id || ':' || coalesce(sku, '-') || ':' || coalesce(code, '-'), ',' ORDER BY id) FROM kw_widgets`); got != "1:A-1:-,2:B-2:c2,3:-:-" {
		t.Errorf("the rows are %q after the change", got)
	}
	wantEmptyPlan(t, db, cfg, gen2)

	mustExec(t, db, `ALTER TABLE kw_widgets ADD CONSTRAINT kw_widgets_code_sqlb_nn CHECK (code IS NOT NULL) NOT VALID`)
	res, err = migrate.Auto(ctx, db, cfg, gen2)
	if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeDropNotNull || !strings.Contains(res.Applied[0].Detail, "kw_widgets_code_sqlb_nn") {
		t.Fatalf("a temporary check left on a nullable column: applied\n%s%v; want one drop not null dropping it", res.Applied.Text(), err)
	}
	if checks := checksOn(t, db, "kw_widgets"); checks != "" {
		t.Errorf("the table still has the checks %q", checks)
	}
	mustExec(t, db, `INSERT INTO kw_widgets (id, name, sku, code) VALUES (4, 'pin', NULL, NULL)`)
	wantEmptyPlan(t, db, cfg, gen2)
}
