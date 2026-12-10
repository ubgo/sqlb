package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// The rename changes, which phase 1 makes on Postgres alone (spec 7.4), each
// only from a hint on Contribution.Renames and each recorded as breaking: a
// table (its primary key, named after it, renamed with it), a column, an
// index and a UNIQUE constraint, a foreign key and a check. Every case runs
// on tables holding rows through Auto, reads the catalogue back with SQL of
// its own pinned by name, checks the rows are intact, requires an empty plan
// afterwards, and runs Auto again, which finds nothing to do because the old
// name is gone.

// shopNames are the names one generation of the rename cases declares, each
// after the test's prefix and an underscore.
type shopNames struct {
	// widgets is the widgets table; code its text column; byCode its index
	// on code; codeKey its UNIQUE constraint on code; qtyCheck its check on
	// qty; ordersFK the foreign key from orders to it.
	widgets, code, byCode, codeKey, qtyCheck, ordersFK string
	// codeIsNot is the value the check prefix_widgets_code_set keeps code
	// from holding.
	codeIsNot string
}

// firstNames are the names generation 1 declares.
var firstNames = shopNames{widgets: "widgets", code: "code", byCode: "widgets_by_code", codeKey: "widgets_code_key", qtyCheck: "widgets_qty_check", ordersFK: "orders_widget_fk", codeIsNot: ""}

// renameShop is acme/widgets at generation gen, under the names n and with
// the hints given: prefix_<widgets> (id, <code> text NOT NULL with the
// default codeDefault when it is not empty, qty), its UNIQUE constraint on
// code, its checks qty >= 0 and prefix_widgets_code_set, code <> codeIsNot,
// and its index on code; and acme/orders at
// generation gen, prefix_orders (id, widget_id) with the foreign key
// prefix_<ordersFK> to widgets, and the hints given for it.
func renameShop(prefix string, gen int, n shopNames, codeDefault string, widgetHints, orderHints []migrate.Rename) []migrate.Contribution {
	w, o := sqlb.Table{Name: prefix + "_" + n.widgets}, ordersT(prefix)
	id, code, qty := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, n.code), sqlb.Col[*int64](w, "qty")
	codeDef := ddl.Column(code)
	if codeDefault != "" {
		codeDef = codeDef.Default(codeDefault)
	}
	widgets := pg.CreateTable(w).Column(ddl.Column(id), codeDef, ddl.Column(qty)).
		Clause(pg.PrimaryKey(id),
			pg.Unique(ddl.TableConstraint{Table: w, Name: prefix + "_" + n.codeKey}, code),
			pg.Check(ddl.TableConstraint{Table: w, Name: prefix + "_" + n.qtyCheck}, sqlb.GreaterEq(qty, ptr(int64(0)))),
			pg.Check(ddl.TableConstraint{Table: w, Name: prefix + "_widgets_code_set"}, sqlb.NotEq(code, n.codeIsNot))).
		Index(pg.CreateIndex(pg.Index{Name: prefix + "_" + n.byCode}, w).OnColumns(code))
	oid, widget := sqlb.Col[int64](o, "id"), sqlb.Col[*int64](o, "widget_id")
	orders := pg.CreateTable(o).Column(ddl.Column(oid), ddl.Column(widget)).
		Clause(pg.PrimaryKey(oid), pg.ForeignKey(ddl.TableConstraint{Table: o, Name: prefix + "_" + n.ordersFK}, pg.RefPair(widget, sqlb.Col[*int64](w, "id"))))
	return []migrate.Contribution{
		{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{widgets}, Renames: widgetHints},
		{Owner: "acme/orders", Generation: gen, Tables: []migrate.Table{orders}, Renames: orderHints},
	}
}

// renameStart creates prefix's tables at generation 1 through Auto and gives
// them rows: three widgets and three orders, one for no widget. It drops a
// renamed widgets table too when the test ends, orders first.
func renameStart(t *testing.T, db *sql.DB, cfg migrate.Config, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		for _, table := range []string{"_orders", "_gadgets", "_widgets"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + prefix + table)
		}
	})
	if _, err := migrate.Auto(t.Context(), db, cfg, renameShop(prefix, 1, firstNames, "", nil, nil)...); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO "+prefix+"_widgets (id, code, qty) VALUES (1, 'bolt', 5), (2, 'nut', 7), (3, 'gear', NULL)")
	mustExec(t, db, "INSERT INTO "+prefix+"_orders (id, widget_id) VALUES (10, 1), (11, 2), (12, NULL)")
}

// renameIntact fails unless table, prefix's widgets under whatever name it
// has, holds the three widgets with their code column under the name code,
// and orders its three orders.
func renameIntact(t *testing.T, db *sql.DB, prefix, table, code string) {
	t.Helper()
	for q, want := range map[string]string{
		"SELECT string_agg(id || ':' || " + code + " || ':' || coalesce(qty::text, '-'), ' ' ORDER BY id) FROM " + prefix + "_" + table: "1:bolt:5 2:nut:7 3:gear:-",
		"SELECT string_agg(id || ':' || coalesce(widget_id::text, '-'), ' ' ORDER BY id) FROM " + prefix + "_orders":                    "10:1 11:2 12:-",
	} {
		if got := scalarOf(t, db, q); got != want {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
}

// relationOf is the table the relation named name in the current schema
// belongs to, read from pg_class: itself for a table, the indexed table for
// an index, or "absent".
func relationOf(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var table string
	err := db.QueryRow(`SELECT coalesce(it.relname, c.relname)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_index i ON i.indexrelid = c.oid LEFT JOIN pg_class it ON it.oid = i.indrelid
		WHERE c.relname = $1 AND n.nspname = current_schema()`, name).Scan(&table)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "absent"
	case err != nil:
		t.Fatal(err)
	}
	return table
}

// renamedOnce runs Auto with cs, which must apply exactly want, each rename
// a breaking ledger row, then requires an empty plan and a second Auto that
// applies nothing and writes no row.
func renamedOnce(t *testing.T, e autoEngine, db *sql.DB, cfg migrate.Config, prefix string, want []string, cs ...migrate.Contribution) {
	t.Helper()
	res, err := migrate.Auto(t.Context(), db, cfg, cs...)
	if err != nil {
		t.Fatal(err)
	}
	if got := appliedKinds(res); !slices.Equal(got, want) {
		t.Fatalf("applied\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	rows := ledgerRows(t, e, db, prefix)
	var renames []string
	for _, r := range rows {
		if strings.Contains(r, ": rename ") {
			renames = append(renames, r)
		}
	}
	wantRenames := 0
	for _, w := range want {
		if strings.HasPrefix(w, "rename ") {
			wantRenames++
		}
	}
	if len(renames) != wantRenames {
		t.Fatalf("the ledger holds %d rename rows, want %d:\n  %s", len(renames), wantRenames, strings.Join(rows, "\n  "))
	}
	for _, r := range renames {
		if !strings.Contains(r, " breaking ") {
			t.Errorf("a rename recorded as not breaking: %s", r)
		}
	}
	emptyPlan(t, db, cfg, cs...)
	if got := ledgerRows(t, e, db, prefix); len(got) != len(rows) {
		t.Errorf("a second run wrote rows:\n  %s", strings.Join(got[len(rows):], "\n  "))
	}
}

// TestChangeRenameTable_Postgres renames widgets, which holds rows and which
// another owner's foreign key references, to gadgets. The plan made before
// it, from one snapshot, lists the rename and refuses nothing, though the
// orders' key still references the old name there. The primary key,
// widgets_pkey, is renamed with the table; the index keeps the name it is
// declared under; the foreign key follows the table. The release before the
// rename then refuses to start, since a rename is breaking.
func TestChangeRenameTable_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "rt")
	cfg := autoConfig(e, "rt")
	renameStart(t, db, cfg, "rt")

	n := firstNames
	n.widgets = "gadgets"
	gen2 := renameShop("rt", 2, n, "", []migrate.Rename{migrate.RenameTable(sqlb.Table{Name: "rt_gadgets"}, "rt_widgets")}, nil)
	plan, err := migrate.PlanDB(t.Context(), db, cfg, gen2...)
	if err != nil || len(plan) != 1 || plan[0].Kind != migrate.ChangeRenameTable || plan[0].Effect != migrate.EffectBreaking {
		t.Fatalf("the plan before the rename:\n%s%v; want the table renamed, breaking, and nothing refused", plan.Text(), err)
	}
	renamedOnce(t, e, db, cfg, "rt", []string{`rename table table "rt_gadgets"`}, gen2...)

	for name, want := range map[string]string{"rt_gadgets": "rt_gadgets", "rt_widgets": "absent", "rt_gadgets_pkey": "rt_gadgets", "rt_widgets_pkey": "absent", "rt_widgets_by_code": "rt_gadgets"} {
		if got := relationOf(t, db, name); got != want {
			t.Errorf("%s belongs to %s, want %s", name, got, want)
		}
	}
	if got := constraintDef(t, db, "rt_gadgets_pkey"); got != "valid PRIMARY KEY (id)" {
		t.Errorf("the primary key reads %s", got)
	}
	if got := constraintDef(t, db, "rt_orders_widget_fk"); got != "valid FOREIGN KEY (widget_id) REFERENCES rt_gadgets(id)" {
		t.Errorf("the orders' key reads %s", got)
	}
	renameIntact(t, db, "rt", "gadgets", "code")
	// Postgres 18 names each NOT NULL constraint after the table; renamed
	// with it, as a fresh CREATE TABLE of rt_gadgets names them. 17 has none.
	if got := scalarOf(t, db, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'rt_gadgets'::regclass AND contype = 'n' AND conname LIKE 'rt\_widgets\_%'`); got != "0" {
		t.Errorf("%s NOT NULL constraints keep the old table's name", got)
	}
	if scalarOf(t, db, "SHOW server_version_num") >= "180000" {
		if got := scalarOf(t, db, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'rt_gadgets'::regclass AND contype = 'n' AND conname = 'rt_gadgets_id_not_null'`); got != "1" {
			t.Errorf("rt_gadgets_id_not_null: %s constraints, want 1", got)
		}
	}

	_, err = migrate.Auto(t.Context(), db, cfg, renameShop("rt", 1, firstNames, "", nil, nil)...)
	if !errors.Is(err, migrate.ErrNewerDatabase) || !strings.Contains(err.Error(), "rename table") {
		t.Errorf("the release before the rename: %v, want ErrNewerDatabase naming the rename", err)
	}
}

// TestChangeRenameColumn_Postgres renames code to sku on a table holding
// rows, and in the same generation gives it a default and changes the check
// on it: the column is renamed, then the default set, not refused as a column
// declared for the first time, and the check replaced, which only a plan made
// after the rename sees (before it, Postgres prints the live check with the
// old name). Its index and UNIQUE constraint name the new column, as Postgres
// reprints them.
func TestChangeRenameColumn_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "rc")
	cfg := autoConfig(e, "rc")
	renameStart(t, db, cfg, "rc")

	n := firstNames
	n.code, n.codeIsNot = "sku", "-"
	gen2 := renameShop("rc", 2, n, "none", []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](widgetsT("rc"), "sku"), "code")}, nil)
	renamedOnce(t, e, db, cfg, "rc", []string{
		`rename column table "rc_widgets" column "sku"`, `set default table "rc_widgets" column "sku"`,
		`replace check table "rc_widgets" check "rc_widgets_code_set"`, `validate constraint table "rc_widgets" check "rc_widgets_code_set"`,
	}, gen2...)
	if got := constraintDef(t, db, "rc_widgets_code_set"); got != "valid CHECK ((sku <> '-'::text))" {
		t.Errorf("the check reads %s", got)
	}

	if got := columnShape(t, e, db, "rc_widgets", "sku"); got != "not null 'none'::text" {
		t.Errorf("sku reads %q", got)
	}
	if got := columnShape(t, e, db, "rc_widgets", "code"); got != "" {
		t.Errorf("code reads %q, want it gone", got)
	}
	if got := indexDef(t, db, "rc_widgets_by_code"); got != "valid CREATE INDEX rc_widgets_by_code ON rc_widgets USING btree (sku)" {
		t.Errorf("the index reads %s", got)
	}
	if got := constraintDef(t, db, "rc_widgets_code_key"); got != "valid UNIQUE (sku)" {
		t.Errorf("the UNIQUE constraint reads %s", got)
	}
	renameIntact(t, db, "rc", "widgets", "sku")
}

// TestChangeRenameIndex_Postgres renames a plain index with RenameIndex and a
// UNIQUE constraint with RenameConstraint, which is renamed as its index,
// renaming the constraint with it.
func TestChangeRenameIndex_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "ri")
	cfg := autoConfig(e, "ri")
	renameStart(t, db, cfg, "ri")

	n := firstNames
	n.byCode, n.codeKey = "widgets_code_idx", "widgets_code_uniq"
	w := widgetsT("ri")
	byCode := pg.CreateIndex(pg.Index{Name: "ri_widgets_code_idx"}, w).OnColumns(sqlb.Col[string](w, "code"))
	gen2 := renameShop("ri", 2, n, "", []migrate.Rename{
		migrate.RenameIndex(byCode, "ri_widgets_by_code"),
		migrate.RenameConstraint(ddl.TableConstraint{Table: w, Name: "ri_widgets_code_uniq"}, "ri_widgets_code_key"),
	}, nil)
	renamedOnce(t, e, db, cfg, "ri", []string{`rename index table "ri_widgets" index "ri_widgets_code_idx"`, `rename index table "ri_widgets" index "ri_widgets_code_uniq"`}, gen2...)

	for name, want := range map[string]string{
		"ri_widgets_by_code":   "absent",
		"ri_widgets_code_key":  "absent",
		"ri_widgets_code_idx":  "valid CREATE INDEX ri_widgets_code_idx ON ri_widgets USING btree (code)",
		"ri_widgets_code_uniq": "valid CREATE UNIQUE INDEX ri_widgets_code_uniq ON ri_widgets USING btree (code)",
	} {
		if got := indexDef(t, db, name); got != want {
			t.Errorf("%s reads %s, want %s", name, got, want)
		}
	}
	if got := constraintDef(t, db, "ri_widgets_code_uniq"); got != "valid UNIQUE (code)" {
		t.Errorf("the UNIQUE constraint reads %s", got)
	}
	renameIntact(t, db, "ri", "widgets", "code")
}

// TestChangeRenameConstraint_Postgres renames a check on widgets and the
// foreign key on orders, each with RenameConstraint on its own owner, both
// tables holding rows; each stays validated.
func TestChangeRenameConstraint_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "rk")
	cfg := autoConfig(e, "rk")
	renameStart(t, db, cfg, "rk")

	n := firstNames
	n.qtyCheck, n.ordersFK = "widgets_qty_ok", "orders_widget_ref"
	gen2 := renameShop("rk", 2, n, "",
		[]migrate.Rename{migrate.RenameConstraint(ddl.TableConstraint{Table: widgetsT("rk"), Name: "rk_widgets_qty_ok"}, "rk_widgets_qty_check")},
		[]migrate.Rename{migrate.RenameConstraint(ddl.TableConstraint{Table: ordersT("rk"), Name: "rk_orders_widget_ref"}, "rk_orders_widget_fk")})
	renamedOnce(t, e, db, cfg, "rk", []string{`rename constraint table "rk_widgets" check "rk_widgets_qty_ok"`, `rename constraint table "rk_orders" foreign_key "rk_orders_widget_ref"`}, gen2...)

	for name, want := range map[string]string{
		"rk_widgets_qty_check": "absent",
		"rk_orders_widget_fk":  "absent",
		"rk_widgets_qty_ok":    "valid CHECK ((qty >= 0))",
		"rk_orders_widget_ref": "valid FOREIGN KEY (widget_id) REFERENCES rk_widgets(id)",
	} {
		if got := constraintDef(t, db, name); got != want {
			t.Errorf("%s reads %s, want %s", name, got, want)
		}
	}
	renameIntact(t, db, "rk", "widgets", "code")
}

// TestChangeRenameColumn_Postgres_BothNamesRefused adds sku by hand beside
// code, then declares code renamed to sku: the plan refuses, naming both, and
// nothing changes; dropping the one by hand that is not the column lets the
// rename run.
func TestChangeRenameColumn_Postgres_BothNamesRefused(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "rb")
	cfg := autoConfig(e, "rb")
	renameStart(t, db, cfg, "rb")
	mustExec(t, db, "ALTER TABLE rb_widgets ADD COLUMN sku text")
	before := ledgerRows(t, e, db, "rb")

	n := firstNames
	n.code = "sku"
	gen2 := renameShop("rb", 2, n, "", []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](widgetsT("rb"), "sku"), "code")}, nil)
	_, err := migrate.Auto(t.Context(), db, cfg, gen2...)
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), `both column "sku" and "code"`) {
		t.Fatalf("both names in the database: %v, want ErrRefused naming both", err)
	}
	if got := ledgerRows(t, e, db, "rb"); !slices.Equal(got, before) {
		t.Errorf("a refused plan wrote rows:\n  %s", strings.Join(got[len(before):], "\n  "))
	}
	if got := columnShape(t, e, db, "rb_widgets", "code"); got == "" {
		t.Error("a refused plan renamed code")
	}

	mustExec(t, db, "ALTER TABLE rb_widgets DROP COLUMN sku")
	renamedOnce(t, e, db, cfg, "rb", []string{`rename column table "rb_widgets" column "sku"`}, gen2...)
	renameIntact(t, db, "rb", "widgets", "sku")
}

// TestAuto_PostgresRenameAcrossAPlanSnapshot stops one Auto between its
// columns query and its checks query while a second Auto renames code to
// sku, which the check rs_widgets_code_set names, then lets it go on. The
// held plan read code from its snapshot, while pg_get_expr, which reads the
// system cache rather than the snapshot, prints the check with the new name
// (TestPostgres_GetExprReadsPastAPlanSnapshot); that may not make the plan
// refuse, and the held run must find the rename recorded, run nothing and
// write no row. The same hold on PlanDB plans exactly the rename its snapshot
// shows.
func TestAuto_PostgresRenameAcrossAPlanSnapshot(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	other := freshAutoDB(t, e, "rs")
	cfg := autoConfig(e, "rs")
	renameStart(t, other, cfg, "rs")

	n := firstNames
	n.code = "sku"
	gen2 := renameShop("rs", 2, n, "", []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](widgetsT("rs"), "sku"), "code")}, nil)
	const checkQuery = "WHERE con.contype = 'c'"

	holdPlan := newHeldQuery(checkQuery)
	planDB := openHeld(t, holdPlan)
	var plan migrate.Changes
	var planErr error
	planDone := running(func() { plan, planErr = migrate.PlanDB(context.Background(), planDB, cfg, gen2...) })
	reached(t, holdPlan, planDone, "PlanDB")

	holdRun := newHeldQuery(checkQuery)
	runDB := openHeld(t, holdRun)
	var res migrate.Result
	var runErr error
	runDone := running(func() { res, runErr = migrate.Auto(context.Background(), runDB, cfg, gen2...) })
	reached(t, holdRun, runDone, "the held Auto")

	if res, err := migrate.Auto(context.Background(), other, cfg, gen2...); err != nil || len(res.Applied) != 1 {
		t.Fatalf("the second process: applied\n%s%v", res.Applied.Text(), err)
	}
	rows := ledgerRows(t, e, other, "rs")

	close(holdPlan.release)
	ended(t, planDone, "PlanDB")
	if planErr != nil || len(plan) != 1 || plan[0].Kind != migrate.ChangeRenameColumn {
		t.Errorf("PlanDB across another process's rename planned\n%s%v; want the rename its snapshot shows, nothing refused", plan.Text(), planErr)
	}
	close(holdRun.release)
	ended(t, runDone, "the held Auto")
	if runErr != nil || len(res.Applied) != 0 {
		t.Errorf("Auto across another process's rename: applied\n%s%v; want nothing and no error", res.Applied.Text(), runErr)
	}
	if got := ledgerRows(t, e, other, "rs"); !slices.Equal(got, rows) {
		t.Errorf("the held run wrote rows:\n  %s", strings.Join(got[len(rows):], "\n  "))
	}
	renameIntact(t, other, "rs", "widgets", "sku")
}

// TestPostgres_GetExprReadsPastAPlanSnapshot pins the engine fact the rename
// step is built around: inside a REPEATABLE READ transaction, pg_attribute
// reads the columns as the transaction's snapshot saw them, while
// pg_get_expr prints a check with the names in the system cache, which a
// rename committed after the snapshot has already changed. A plan can
// therefore read a column under its old name and a check naming it under the
// new one; planRenames reads no expression, and Auto plans an owner again
// after its renames, so neither reading decides anything.
func TestPostgres_GetExprReadsPastAPlanSnapshot(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := e.open(t)
	ctx := t.Context()
	drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS rx_widgets") }
	drop()
	t.Cleanup(drop)
	mustExec(t, db, "CREATE TABLE rx_widgets (id bigint PRIMARY KEY, code text CHECK (code <> ''))")

	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	const columns = "SELECT string_agg(attname, ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'rx_widgets'::regclass AND attnum > 0"
	read := func(q string) string {
		t.Helper()
		var s string
		if err := tx.QueryRow(q).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	if got := read(columns); got != "id,code" {
		t.Fatalf("the snapshot reads the columns %s", got)
	}
	mustExec(t, db, "ALTER TABLE rx_widgets RENAME COLUMN code TO sku")
	if got := read(columns); got != "id,code" {
		t.Errorf("pg_attribute inside the snapshot reads %s after the rename, want the snapshot's id,code", got)
	}
	if got := read("SELECT pg_get_expr(conbin, conrelid) FROM pg_constraint WHERE conrelid = 'rx_widgets'::regclass AND contype = 'c'"); got != "(sku <> ''::text)" {
		t.Errorf("pg_get_expr inside the snapshot prints %s after the rename; the rename step assumes it prints the new name, (sku <> ''::text)", got)
	}
}

// TestChangeRenameTable_PostgresNumberedNotNull: nn_a has a column b_id and
// nn_a_b a column id, so on Postgres 18 both NOT NULL constraints derive
// nn_a_b_id_not_null and the second table's gets a number. Renamed to nn_c,
// nn_a_b's constraint takes the name a fresh nn_c gives it, number or not;
// a NOT NULL constraint named by hand keeps its name. On 17, which names no
// NOT NULL constraint, the rename runs the same plan and finds nothing.
func TestChangeRenameTable_PostgresNumberedNotNull(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := e.open(t)
	drop := func() {
		for _, n := range []string{"nn_a", "nn_a_b", "nn_c", "nn_ledger", "nn_ledger_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + n)
		}
	}
	drop()
	t.Cleanup(drop)
	cfg := autoConfig(e, "nn")
	a, ab, c := sqlb.Table{Name: "nn_a"}, sqlb.Table{Name: "nn_a_b"}, sqlb.Table{Name: "nn_c"}
	tables := func(second sqlb.Table) []migrate.Table {
		aID, bID := sqlb.Col[int64](a, "id"), sqlb.Col[int64](a, "b_id")
		id, label := sqlb.Col[int64](second, "id"), sqlb.Col[string](second, "label")
		return []migrate.Table{
			pg.CreateTable(a).Column(ddl.Column(aID), ddl.Column(bID)).Clause(pg.PrimaryKey(aID)),
			pg.CreateTable(second).Column(ddl.Column(id), ddl.Column(label)).Clause(pg.PrimaryKey(id)),
		}
	}
	if _, err := migrate.Auto(t.Context(), db, cfg, migrate.Contribution{Owner: "acme/nn", Generation: 1, Tables: tables(ab)}); err != nil {
		t.Fatal(err)
	}
	pg18 := scalarOf(t, db, "SHOW server_version_num") >= "180000"
	if pg18 {
		if got := scalarOf(t, db, `SELECT conname FROM pg_constraint WHERE conrelid = 'nn_a_b'::regclass AND contype = 'n' AND conkey = ARRAY[1]::int2[]`); got != "nn_a_b_id_not_null1" {
			t.Fatalf("nn_a_b.id's NOT NULL constraint is %q; the case needs Postgres to number it", got)
		}
		mustExec(t, db, `ALTER TABLE nn_a_b RENAME CONSTRAINT nn_a_b_label_not_null TO label_given_by_hand`)
	}
	gen2 := migrate.Contribution{Owner: "acme/nn", Generation: 2, Tables: tables(c), Renames: []migrate.Rename{migrate.RenameTable(c, "nn_a_b")}}
	if _, err := migrate.Auto(t.Context(), db, cfg, gen2); err != nil {
		t.Fatal(err)
	}
	if !pg18 {
		return
	}
	for col, want := range map[int]string{1: "nn_c_id_not_null", 2: "label_given_by_hand"} {
		if got := scalarOf(t, db, fmt.Sprintf(`SELECT conname FROM pg_constraint WHERE conrelid = 'nn_c'::regclass AND contype = 'n' AND conkey = ARRAY[%d]::int2[]`, col)); got != want {
			t.Errorf("column %d's NOT NULL constraint is %q, want %q", col, got, want)
		}
	}
}

// TestChangeRenameTable_PostgresOwnedSequences: sq_items has a bigserial key,
// an identity column and a bigserial column whose sequence was renamed by
// hand. Renamed to sq_entries, the two sequences Postgres named after the
// old table, sq_items_id_seq and sq_items_n_seq, take the names a fresh
// sq_entries gives them, the hand-named one keeps its name, the rows stay,
// and the next insert continues each count. A second run plans nothing.
func TestChangeRenameTable_PostgresOwnedSequences(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := e.open(t)
	drop := func() {
		for _, n := range []string{"sq_items", "sq_entries", "sq_ledger", "sq_ledger_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + n)
		}
	}
	drop()
	t.Cleanup(drop)
	cfg := autoConfig(e, "sq")
	tables := func(tbl sqlb.Table) []migrate.Table {
		id, n, m := sqlb.Col[int64](tbl, "id"), sqlb.Col[int64](tbl, "n"), sqlb.Col[int64](tbl, "m")
		return []migrate.Table{pg.CreateTable(tbl).
			Column(ddl.Column(id).As(pg.BigSerial[int64]()), ddl.Column(n), ddl.Column(m).As(pg.BigSerial[int64]())).
			Clause(pg.PrimaryKey(id), pg.Identity(n, pg.ByDefault))}
	}
	items, entries := sqlb.Table{Name: "sq_items"}, sqlb.Table{Name: "sq_entries"}
	if _, err := migrate.Auto(t.Context(), db, cfg, migrate.Contribution{Owner: "acme/sq", Generation: 1, Tables: tables(items)}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `ALTER SEQUENCE sq_items_m_seq RENAME TO m_given_by_hand`)
	mustExec(t, db, `INSERT INTO sq_items DEFAULT VALUES`)
	mustExec(t, db, `INSERT INTO sq_items DEFAULT VALUES`)

	gen2 := migrate.Contribution{Owner: "acme/sq", Generation: 2, Tables: tables(entries), Renames: []migrate.Rename{migrate.RenameTable(entries, "sq_items")}}
	if _, err := migrate.Auto(t.Context(), db, cfg, gen2); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"sq_entries_id_seq": "id", "sq_entries_n_seq": "n", "m_given_by_hand": "m", "sq_items_id_seq": "absent", "sq_items_n_seq": "absent"} {
		got := scalarOf(t, db, `SELECT COALESCE((SELECT a.attname FROM pg_depend d JOIN pg_class s ON s.oid = d.objid JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
			WHERE s.relkind = 'S' AND s.relname = '`+name+`' AND d.refobjid = 'sq_entries'::regclass AND d.deptype IN ('a', 'i')), 'absent')`)
		if got != want {
			t.Errorf("sequence %s is owned by %s, want %s", name, got, want)
		}
	}
	mustExec(t, db, `INSERT INTO sq_entries DEFAULT VALUES`)
	if got := scalarOf(t, db, `SELECT id || ',' || n || ',' || m FROM sq_entries ORDER BY id DESC LIMIT 1`); got != "3,3,3" {
		t.Errorf("the insert after the rename is %s, want 3,3,3: each count continued", got)
	}
	if got := scalarOf(t, db, `SELECT pg_get_expr(adbin, adrelid) FROM pg_attrdef WHERE adrelid = 'sq_entries'::regclass AND adnum = 1`); got != "nextval('sq_entries_id_seq'::regclass)" {
		t.Errorf("the key's default reads %s", got)
	}
	emptyPlan(t, db, cfg, gen2)
}
