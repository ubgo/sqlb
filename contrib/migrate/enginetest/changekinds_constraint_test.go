package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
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

// The foreign key and check changes, which phase 1 makes on Postgres alone
// (spec 7.4): a declared constraint the database lacks is added NOT VALID by
// one change and validated by the next, each in its own transaction, after a
// read of the rows it would refuse; a named check whose predicate changed is
// dropped and added NOT VALID, then validated; a constraint an interrupted
// run left NOT VALID is validated, never added again. Every case runs on
// tables holding rows, reads each constraint back with SQL of its own pinned
// by name, checks the rows are intact and requires an empty plan afterwards.

// shop is acme/shop at generation gen on Postgres: prefix_widgets (id, name,
// qty, sku) and prefix_orders (id, widget_id), with the given clauses on
// widgets, the given portable constraints on widgets, and, when withFK, the
// foreign key prefix_orders_widget_fk from orders to widgets.
func shop(prefix string, gen int, withFK bool, widgetClauses []ddl.TableClause[pg.Dialect], widgetConstraints ...ddl.Constraint) migrate.Contribution {
	w, o := widgetsT(prefix), ordersT(prefix)
	id, name, qty, sku := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"), sqlb.Col[*int64](w, "qty"), sqlb.Col[*string](w, "sku")
	widgets := pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(qty), ddl.Column(sku)).
		Clause(append([]ddl.TableClause[pg.Dialect]{pg.PrimaryKey(id)}, widgetClauses...)...).Constraint(widgetConstraints...)
	oid, widget := sqlb.Col[int64](o, "id"), sqlb.Col[*int64](o, "widget_id")
	orderClauses := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(oid)}
	if withFK {
		orderClauses = append(orderClauses, pg.ForeignKey(ddl.TableConstraint{Table: o, Name: prefix + "_orders_widget_fk"}, pg.RefPair(widget, sqlb.Col[*int64](w, "id"))))
	}
	orders := pg.CreateTable(o).Column(ddl.Column(oid), ddl.Column(widget)).Clause(orderClauses...)
	return migrate.Contribution{Owner: "acme/shop", Generation: gen, Tables: []migrate.Table{widgets, orders}}
}

// qtyCheck is the check prefix_widgets_qty_<suffix> on qty, as pg declares it.
func qtyCheck(prefix, suffix string, p func(sqlb.Expr[*int64]) sqlb.Predicate) pg.CheckClause {
	w := widgetsT(prefix)
	return pg.Check(ddl.TableConstraint{Table: w, Name: prefix + "_widgets_qty_" + suffix}, p(sqlb.Col[*int64](w, "qty")))
}

// skuKnown is the portable check prefix_widgets_sku_known: sku is A-1 or B-2.
func skuKnown(prefix string) ddl.Constraint {
	w := widgetsT(prefix)
	return ddl.OneOf(ddl.TableConstraint{Table: w, Name: prefix + "_widgets_sku_known"}, sqlb.Col[*string](w, "sku"), ptr("A-1"), ptr("B-2"))
}

// ptr is a pointer to v.
func ptr[T any](v T) *T { return &v }

// shopStart creates prefix's tables at generation 1 through Auto, with the
// given checks on widgets and no foreign key, and gives them rows: three
// widgets, and three orders, one of them for no widget (NULL).
func shopStart(t *testing.T, db *sql.DB, cfg migrate.Config, prefix string, clauses []ddl.TableClause[pg.Dialect]) {
	t.Helper()
	if _, err := migrate.Auto(t.Context(), db, cfg, shop(prefix, 1, false, clauses)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO "+prefix+"_widgets (id, name, qty, sku) VALUES (1, 'bolt', 5, 'A-1'), (2, 'nut', 7, 'B-2'), (3, 'gear', NULL, NULL)")
	mustExec(t, db, "INSERT INTO "+prefix+"_orders (id, widget_id) VALUES (10, 1), (11, 2), (12, NULL)")
}

// shopIntact fails unless prefix's tables hold the rows given, widgets as
// "id:qty:sku" and orders as "id:widget", NULL written as -.
func shopIntact(t *testing.T, db *sql.DB, prefix, widgets, orders string) {
	t.Helper()
	for table, want := range map[string]string{
		"SELECT id || ':' || coalesce(qty::text, '-') || ':' || coalesce(sku, '-') FROM " + prefix + "_widgets ORDER BY id": widgets,
		"SELECT id || ':' || coalesce(widget_id::text, '-') FROM " + prefix + "_orders ORDER BY id":                         orders,
	} {
		rows, err := db.Query(table)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		if g := strings.Join(got, " "); g != want {
			t.Errorf("%s: %q, want %q", table, g, want)
		}
	}
}

// constraintDef is the constraint named name in the current schema as
// pg_constraint holds it, read with SQL of the test's own and pinned by the
// name: "valid " or "waiting " (convalidated false) then
// pg_get_constraintdef, which itself ends in NOT VALID for a constraint
// added so, or "absent".
func constraintDef(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var valid bool
	var def string
	err := db.QueryRow(`SELECT con.convalidated, pg_get_constraintdef(con.oid)
		FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE con.conname = $1 AND n.nspname = current_schema()`, name).Scan(&valid, &def)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "absent"
	case err != nil:
		t.Fatal(err)
	}
	if !valid {
		return "waiting " + def
	}
	return "valid " + def
}

// emptyPlan fails unless PlanDB finds nothing to do for cs.
func emptyPlan(t *testing.T, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) {
	t.Helper()
	if got := planText(t, db, cfg, cs...); got != "nothing to apply\n" {
		t.Errorf("the plan afterwards is not empty:\n%s", got)
	}
	res, err := migrate.Auto(t.Context(), db, cfg, cs...)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 0 {
		t.Errorf("a second run applied %v", appliedKinds(res))
	}
}

// TestChangeAddForeignKey_Postgres declares a foreign key on orders, which
// holds rows: refused while an order references a widget that does not
// exist, with that order's key named and nothing changed; added NOT VALID
// and validated, as two changes with two ledger rows, once the order is
// fixed. An order with no widget (NULL) references nothing and is no orphan.
func TestChangeAddForeignKey_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kf")
	cfg := autoConfig(e, "kf")
	ctx := t.Context()
	shopStart(t, db, cfg, "kf", nil)
	mustExec(t, db, "UPDATE kf_orders SET widget_id = 99 WHERE id = 11")

	gen2 := shop("kf", 2, true, nil)
	if got := planText(t, db, cfg, gen2); !strings.Contains(got, "add foreign key") || !strings.Contains(got, "validate constraint") {
		t.Errorf("the plan does not add and then validate the key:\n%s", got)
	}
	_, err := migrate.Auto(ctx, db, cfg, gen2)
	if !errors.Is(err, migrate.ErrOrphanRows) || !strings.Contains(err.Error(), `(widget_id) = ("99")`) {
		t.Fatalf("orders holding an orphan: %v, want ErrOrphanRows naming widget_id 99", err)
	}
	if got := constraintDef(t, db, "kf_orders_widget_fk"); got != "absent" {
		t.Errorf("a refused key was left behind: %s", got)
	}

	mustExec(t, db, "UPDATE kf_orders SET widget_id = 2 WHERE id = 11")
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`add foreign key table "kf_orders" foreign_key "kf_orders_widget_fk"`, `validate constraint table "kf_orders" foreign_key "kf_orders_widget_fk"`}
	if got := appliedKinds(res); !slices.Equal(got, want) {
		t.Errorf("applied %v, want %v", got, want)
	}
	if got := constraintDef(t, db, "kf_orders_widget_fk"); got != "valid FOREIGN KEY (widget_id) REFERENCES kf_widgets(id)" {
		t.Errorf("the key reads %s", got)
	}
	rows := ledgerRows(t, e, db, "kf")
	var changes []string
	for _, r := range rows {
		if strings.Contains(r, "foreign_key") {
			changes = append(changes, r)
		}
	}
	if len(changes) != 2 || !strings.Contains(changes[0], "breaking") || !strings.Contains(changes[1], "additive") {
		t.Errorf("want two ledger rows, the add breaking and the validate additive: %v", changes)
	}
	shopIntact(t, db, "kf", "1:5:A-1 2:7:B-2 3:-:-", "10:1 11:2 12:-")
	emptyPlan(t, db, cfg, gen2)
}

// TestChangeAddCheck_Postgres declares two checks on widgets, which holds
// rows: one of pg's own and the portable ddl.OneOf, which pg.CheckOf restates.
// Refused while a widget breaks the first, named by its key, with nothing
// changed; each added NOT VALID and validated once the row is fixed. A row
// whose qty or sku is NULL passes, as the server lets it. On Postgres 18 a
// third check, declared NOT ENFORCED, is added by one plain change with
// nothing to validate, though a row breaks it, and the next plan is empty
// (before the catalogue read it as waiting, it would plan a VALIDATE the
// server refuses).
func TestChangeAddCheck_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kc")
	cfg := autoConfig(e, "kc")
	ctx := t.Context()
	shopStart(t, db, cfg, "kc", nil)
	mustExec(t, db, "UPDATE kc_widgets SET qty = -1 WHERE id = 2")

	clauses := []ddl.TableClause[pg.Dialect]{qtyCheck("kc", "positive", func(q sqlb.Expr[*int64]) sqlb.Predicate { return sqlb.Greater(q, ptr(int64(0))) })}
	pg18 := scalarOf(t, db, "SHOW server_version_num") >= "180000"
	if pg18 {
		clauses = append(clauses, qtyCheck("kc", "small", func(q sqlb.Expr[*int64]) sqlb.Predicate { return sqlb.Less(q, ptr(int64(6))) }).NotEnforced())
	} else {
		t.Log("SKIPPED, NOT PASSED: the NOT ENFORCED check needs Postgres 18; the rest runs")
	}
	gen2 := shop("kc", 2, false, clauses, skuKnown("kc"))
	_, err := migrate.Auto(ctx, db, cfg, gen2)
	if !errors.Is(err, migrate.ErrCheckViolated) || !strings.Contains(err.Error(), "the row with (id) = (2)") {
		t.Fatalf("a widget breaking the check: %v, want ErrCheckViolated naming id 2", err)
	}
	for _, name := range []string{"kc_widgets_qty_positive", "kc_widgets_qty_small", "kc_widgets_sku_known"} {
		if got := constraintDef(t, db, name); got != "absent" {
			t.Errorf("a refused plan left %s behind: %s", name, got)
		}
	}

	mustExec(t, db, "UPDATE kc_widgets SET qty = 7 WHERE id = 2")
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`add check table "kc_widgets" check "kc_widgets_qty_positive"`, `validate constraint table "kc_widgets" check "kc_widgets_qty_positive"`,
		`add check table "kc_widgets" check "kc_widgets_sku_known"`, `validate constraint table "kc_widgets" check "kc_widgets_sku_known"`,
	}
	if pg18 {
		want = slices.Insert(want, 2, `add check table "kc_widgets" check "kc_widgets_qty_small"`)
	}
	if got := appliedKinds(res); !slices.Equal(got, want) {
		t.Errorf("applied %v, want %v", got, want)
	}
	defs := map[string]string{
		"kc_widgets_qty_positive": "valid CHECK ((qty > 0))",
		"kc_widgets_sku_known":    "valid CHECK ((sku = ANY (ARRAY['A-1'::text, 'B-2'::text])))",
	}
	if pg18 {
		defs["kc_widgets_qty_small"] = "waiting CHECK ((qty < 6)) NOT ENFORCED"
	}
	for name, want := range defs {
		if got := constraintDef(t, db, name); got != want {
			t.Errorf("%s reads %s, want %s", name, got, want)
		}
	}
	shopIntact(t, db, "kc", "1:5:A-1 2:7:B-2 3:-:-", "10:1 11:2 12:-")
	emptyPlan(t, db, cfg, gen2)
}

// TestChangeReplaceCheck_Postgres changes the predicate of a check the owner
// declared before, on a table holding rows: refused while a row breaks the
// new one, the old check left as it was; then dropped and added NOT VALID in
// one change and validated by the next, recorded as breaking.
func TestChangeReplaceCheck_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kr")
	cfg := autoConfig(e, "kr")
	ctx := t.Context()
	positive := func(q sqlb.Expr[*int64]) sqlb.Predicate { return sqlb.Greater(q, ptr(int64(0))) }
	aboveSix := func(q sqlb.Expr[*int64]) sqlb.Predicate { return sqlb.Greater(q, ptr(int64(6))) }
	shopStart(t, db, cfg, "kr", []ddl.TableClause[pg.Dialect]{qtyCheck("kr", "floor", positive)})

	gen2 := shop("kr", 2, false, []ddl.TableClause[pg.Dialect]{qtyCheck("kr", "floor", aboveSix)})
	_, err := migrate.Auto(ctx, db, cfg, gen2)
	if !errors.Is(err, migrate.ErrCheckViolated) || !strings.Contains(err.Error(), "the row with (id) = (1)") {
		t.Fatalf("a widget breaking the new predicate: %v, want ErrCheckViolated naming id 1", err)
	}
	if got := constraintDef(t, db, "kr_widgets_qty_floor"); got != "valid CHECK ((qty > 0))" {
		t.Errorf("a refused replace changed the check: %s", got)
	}

	mustExec(t, db, "UPDATE kr_widgets SET qty = 8 WHERE id = 1")
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`replace check table "kr_widgets" check "kr_widgets_qty_floor"`, `validate constraint table "kr_widgets" check "kr_widgets_qty_floor"`}
	if got := appliedKinds(res); !slices.Equal(got, want) {
		t.Errorf("applied %v, want %v", got, want)
	}
	if res.Applied[0].Effect != migrate.EffectBreaking {
		t.Errorf("the replace is %s, want breaking", res.Applied[0].Effect)
	}
	if got := constraintDef(t, db, "kr_widgets_qty_floor"); got != "valid CHECK ((qty > 6))" {
		t.Errorf("the check reads %s", got)
	}
	shopIntact(t, db, "kr", "1:8:A-1 2:7:B-2 3:-:-", "10:1 11:2 12:-")
	emptyPlan(t, db, cfg, gen2)
}

// onApplied is a slog.Handler that calls fn when Auto reports a change
// applied whose detail starts with prefix: the moment between two changes,
// when the first has committed and the second has not begun.
type onApplied struct {
	slog.Handler
	prefix string
	fn     func()
}

// Handle calls fn for a matching record, then discards it.
func (h onApplied) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "migrate: applied" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "detail" && strings.HasPrefix(a.Value.String(), h.prefix) {
				h.fn()
			}
			return true
		})
	}
	return h.Handler.Handle(ctx, r)
}

// TestChangeValidateConstraint_Postgres interrupts a run between the add and
// the validate, for a foreign key and for a check: when the add is reported
// applied, another session takes a SHARE lock on the table, which an ADD has
// no need to wait for any more but VALIDATE's SHARE UPDATE EXCLUSIVE does, so
// the validate hits lock_timeout. The add stays committed, the constraint NOT
// VALID; the next plan validates it and adds nothing, and the run after the
// lock is gone validates it. Had the two changes been one transaction, the
// hook would only fire after both and the run would not fail, so the case
// also proves the split.
func TestChangeValidateConstraint_Postgres(t *testing.T) {
	positive := func(q sqlb.Expr[*int64]) sqlb.Predicate { return sqlb.Greater(q, ptr(int64(0))) }
	for _, c := range []struct {
		name, prefix, constraint, locked, kind, def string
		gen2                                        func() migrate.Contribution
	}{
		{"foreign key", "kv", "kv_orders_widget_fk", "kv_orders", "add foreign key", "FOREIGN KEY (widget_id) REFERENCES kv_widgets(id)",
			func() migrate.Contribution { return shop("kv", 2, true, nil) }},
		{"check", "kw", "kw_widgets_qty_positive", "kw_widgets", "add check", "CHECK ((qty > 0))",
			func() migrate.Contribution {
				return shop("kw", 2, false, []ddl.TableClause[pg.Dialect]{qtyCheck("kw", "positive", positive)})
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := autoEngines()[render.DialectPostgres]
			db := freshAutoDB(t, e, c.prefix)
			cfg := autoConfig(e, c.prefix)
			ctx := t.Context()
			shopStart(t, db, cfg, c.prefix, nil)

			var blocker *sql.Tx
			t.Cleanup(func() {
				if blocker != nil {
					_ = blocker.Rollback()
				}
			})
			interrupted := cfg
			interrupted.LockTimeout = 300 * time.Millisecond
			interrupted.Report = slog.New(onApplied{Handler: slog.NewTextHandler(io.Discard, nil), prefix: c.kind, fn: func() {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Error(err)
					return
				}
				blocker = tx
				if _, err := tx.Exec("LOCK TABLE " + c.locked + " IN SHARE MODE"); err != nil {
					t.Error(err)
				}
			}})
			gen2 := c.gen2()
			_, err := migrate.Auto(ctx, db, interrupted, gen2)
			if !errors.Is(err, migrate.ErrLockTimeout) {
				t.Fatalf("the validate behind a SHARE lock: %v, want ErrLockTimeout", err)
			}
			if got := constraintDef(t, db, c.constraint); got != "waiting "+c.def+" NOT VALID" {
				t.Errorf("after the interrupted run the constraint reads %s, want it added NOT VALID", got)
			}
			got := planText(t, db, cfg, gen2)
			if strings.Contains(got, c.kind) || !strings.Contains(got, "validate constraint") {
				t.Errorf("the plan after an interrupted run must validate, never add again:\n%s", got)
			}
			if err := blocker.Rollback(); err != nil {
				t.Fatal(err)
			}
			blocker = nil

			res, err := migrate.Auto(ctx, db, cfg, gen2)
			if err != nil {
				t.Fatal(err)
			}
			if got := appliedKinds(res); len(got) != 1 || !strings.HasPrefix(got[0], "validate constraint") {
				t.Errorf("applied %v, want the validate alone", got)
			}
			if got := constraintDef(t, db, c.constraint); got != "valid "+c.def {
				t.Errorf("the constraint reads %s", got)
			}
			shopIntact(t, db, c.prefix, "1:5:A-1 2:7:B-2 3:-:-", "10:1 11:2 12:-")
			emptyPlan(t, db, cfg, gen2)
		})
	}
}
