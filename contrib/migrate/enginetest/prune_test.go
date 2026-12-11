package enginetest

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// The engine cases of prune: what an owner left behind is dropped once the
// operator confirms the list, and nothing else ever is. Each reads the
// catalogue and the ledger back with SQL of its own. The traps are named
// cases: a table another owner now declares (moved), every table of an
// owner that was renamed, a table made by hand, an owner with no recorded
// state, and an object that depends on a pruned table.

// pruneOf is the drops' objects.
func pruneOf(cs migrate.Changes) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Kind.String()+" "+c.Object)
	}
	return out
}

// keptOf is each kept table's object and reason.
func keptOf(fs []migrate.Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Object+" "+f.Message)
	}
	return out
}

// TestPrune_DropsWhatAnOwnerLeft removes acme/orders from the application:
// its table, holding a row, is listed with its estimated rows and dropped
// once confirmed, recorded as a breaking change of acme/orders; a list other
// than the one planned drops nothing; a table made by hand that no state
// names is never listed; a prune afterwards finds nothing; an owner that
// still declares its table keeps it; an owner with no state is refused.
func TestPrune_DropsWhatAnOwnerLeft(t *testing.T) {
	eachAutoEngine(t, "pa", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "pa")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "pa", 1), ordersAt(e, "pa")); err != nil {
			t.Fatal(err)
		}
		seedWidgets(t, e, db, "pa")
		mustExec(t, db, "INSERT INTO pa_orders (id, widget_id) VALUES (1, 1)")
		mustExec(t, db, "CREATE TABLE pa_notes (id integer)")
		widgets := widgetsAt(e, "pa", 1)

		plan, err := migrate.PlanPrune(ctx, db, cfg, migrate.Pruning{Owner: "acme/orders"}, widgets)
		if err != nil || !slices.Equal(pruneOf(plan.Drops), []string{`drop table table "pa_orders"`}) || len(plan.Kept) != 0 {
			t.Fatalf("plan %v kept %v: %v", pruneOf(plan.Drops), keptOf(plan.Kept), err)
		}
		d := plan.Drops[0]
		if d.Owner != "acme/orders" || d.Effect != migrate.EffectBreaking || !strings.HasPrefix(d.Detail, "drop table, pruned") {
			t.Errorf("the drop: %+v", d)
		}
		if e.name != render.DialectSQLite && !strings.Contains(d.Detail, "rows, estimated") && !strings.Contains(d.Detail, "never analysed") {
			t.Errorf("no row estimate in %q", d.Detail)
		}

		wrong := migrate.Changes{{Owner: "acme/orders", Kind: migrate.ChangeDropTable, Object: `table "pa_notes"`}}
		if dropped, err := migrate.Prune(ctx, db, cfg, migrate.Pruning{Owner: "acme/orders"}, wrong, widgets); !errors.Is(err, migrate.ErrPruneChanged) || len(dropped) != 0 {
			t.Fatalf("a list other than the plan: %v, %v", dropped, err)
		}
		if !tableExists(t, e, db, "pa_orders") {
			t.Fatal("a refused prune dropped pa_orders")
		}

		dropped, err := migrate.Prune(ctx, db, cfg, migrate.Pruning{Owner: "acme/orders"}, plan.Drops, widgets)
		if err != nil || !slices.Equal(pruneOf(dropped), pruneOf(plan.Drops)) {
			t.Fatalf("dropped %v: %v", pruneOf(dropped), err)
		}
		if tableExists(t, e, db, "pa_orders") || !tableExists(t, e, db, "pa_notes") {
			t.Errorf("after the prune: orders %v, notes %v", tableExists(t, e, db, "pa_orders"), tableExists(t, e, db, "pa_notes"))
		}
		widgetsIntact(t, e, db, "pa")
		rows := ledgerRows(t, e, db, "pa")
		if last := rows[len(rows)-1]; !strings.HasPrefix(last, "acme/orders change/") || !strings.Contains(last, ` change 1 breaking table "pa_orders": drop table, pruned`) {
			t.Errorf("the ledger's last row: %s", last)
		}

		if plan, err = migrate.PlanPrune(ctx, db, cfg, migrate.Pruning{Owner: "acme/orders"}, widgets); err != nil || len(plan.Drops) != 0 {
			t.Errorf("a second prune: %v %v", pruneOf(plan.Drops), err)
		}
		plan, err = migrate.PlanPrune(ctx, db, cfg, migrate.Pruning{Owner: "acme/widgets"}, widgets)
		if err != nil || len(plan.Drops) != 0 || !slices.Equal(keptOf(plan.Kept), []string{`table "pa_widgets" kept: acme/widgets declares it`}) {
			t.Errorf("an owner that declares its table: %v kept %v, %v", pruneOf(plan.Drops), keptOf(plan.Kept), err)
		}
		if _, err := migrate.PlanPrune(ctx, db, cfg, migrate.Pruning{Owner: "acme/nobody"}, widgets); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "records no state") {
			t.Errorf("an owner with no state: %v", err)
		}
		if _, err := migrate.Prune(ctx, db, cfg, migrate.Pruning{Owner: "acme/orders", DropExtensions: true}, nil, widgets); !errors.Is(err, migrate.ErrInvalid) {
			t.Errorf("extensions of a library owner: %v", err)
		}
	})
}

// TestPrune_NeverDropsARenamedOwnersTables renames acme/orders to acme/sales:
// while acme/sales declares the table, a prune of acme/orders keeps it; once
// acme/sales has run, its state names the table, so the table is kept even
// by a release in which no contribution declares it any more.
func TestPrune_NeverDropsARenamedOwnersTables(t *testing.T) {
	eachAutoEngine(t, "pb", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "pb")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "pb", 1), ordersAt(e, "pb")); err != nil {
			t.Fatal(err)
		}
		sales := ordersAt(e, "pb")
		sales.Owner = "acme/sales"
		plan, err := migrate.PlanPrune(ctx, db, cfg, migrate.Pruning{Owner: "acme/orders"}, widgetsAt(e, "pb", 1), sales)
		if err != nil || len(plan.Drops) != 0 || !slices.Equal(keptOf(plan.Kept), []string{`table "pb_orders" kept: acme/sales declares it`}) {
			t.Fatalf("declared by the renamed owner: %v kept %v, %v", pruneOf(plan.Drops), keptOf(plan.Kept), err)
		}
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "pb", 1), sales); err != nil {
			t.Fatal(err)
		}
		plan, err = migrate.PlanPrune(ctx, db, cfg, migrate.Pruning{Owner: "acme/orders"}, widgetsAt(e, "pb", 1))
		if err != nil || len(plan.Drops) != 0 || !slices.Equal(keptOf(plan.Kept), []string{`table "pb_orders" kept: the last state of acme/sales names it as its own`}) {
			t.Fatalf("recorded by the renamed owner: %v kept %v, %v", pruneOf(plan.Drops), keptOf(plan.Kept), err)
		}
		if !tableExists(t, e, db, "pb_orders") {
			t.Error("pb_orders is gone")
		}
	})
}

// TestPrune_NeverDropsAMovedTable moves pc_widgets from acme/widgets to
// acme/orders, which now declares both tables: a prune of acme/widgets, an
// owner the application no longer has, keeps it.
func TestPrune_NeverDropsAMovedTable(t *testing.T) {
	eachAutoEngine(t, "pc", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "pc")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "pc", 1), ordersAt(e, "pc")); err != nil {
			t.Fatal(err)
		}
		seedWidgets(t, e, db, "pc")
		both := migrate.Contribution{Owner: "acme/orders", Generation: 2, Tables: []migrate.Table{e.widgets("pc"), e.orders("pc")}}
		plan, err := migrate.PlanPrune(ctx, db, cfg, migrate.Pruning{Owner: "acme/widgets"}, both)
		if err != nil || len(plan.Drops) != 0 || !slices.Equal(keptOf(plan.Kept), []string{`table "pc_widgets" kept: acme/orders declares it`}) {
			t.Fatalf("a moved table: %v kept %v, %v", pruneOf(plan.Drops), keptOf(plan.Kept), err)
		}
		if dropped, err := migrate.Prune(ctx, db, cfg, migrate.Pruning{Owner: "acme/widgets"}, plan.Drops, both); err != nil || len(dropped) != 0 {
			t.Errorf("prune of an empty list: %v, %v", dropped, err)
		}
		widgetsIntact(t, e, db, "pc")
	})
}

// TestPrune_RefusesWhileAViewUsesTheTable puts a view made by hand on the
// table acme/orders left: the prune is refused naming the view where the
// catalogue reads dependents (Postgres, MySQL), and on SQLite the drop's own
// check that every view still prepares rolls it back; either way the table
// stays and the ledger records nothing.
func TestPrune_RefusesWhileAViewUsesTheTable(t *testing.T) {
	eachAutoEngine(t, "pd", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "pd")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "pd", 1), ordersAt(e, "pd")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec("DROP VIEW IF EXISTS pd_orders_view") })
		mustExec(t, db, "CREATE VIEW pd_orders_view AS SELECT id FROM pd_orders")
		before := len(ledgerRows(t, e, db, "pd"))
		p := migrate.Pruning{Owner: "acme/orders"}
		plan, err := migrate.PlanPrune(ctx, db, cfg, p, widgetsAt(e, "pd", 1))
		switch e.name {
		case render.DialectSQLite:
			if err != nil || len(plan.Drops) != 1 {
				t.Fatalf("SQLite plans the drop: %v %v", pruneOf(plan.Drops), err)
			}
			_, err = migrate.Prune(ctx, db, cfg, p, plan.Drops, widgetsAt(e, "pd", 1))
			if err == nil || !strings.Contains(err.Error(), "pd_orders_view") {
				t.Errorf("SQLite drop under a view: %v", err)
			}
		default:
			if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "pd_orders_view") || !strings.Contains(err.Error(), "prune its owner") {
				t.Errorf("a view on the table: %v", err)
			}
		}
		if !tableExists(t, e, db, "pd_orders") || len(ledgerRows(t, e, db, "pd")) != before {
			t.Error("a refused prune dropped or recorded something")
		}
	})
}

// lo is the extension the drop-extension cases create and drop: its domain
// lo is a type a column can use, and no other case and no other package's
// engine tests create it. These cases used cube, which driver-pgx's extension
// catalogue installs with earthdistance, which depends on it, and leaves
// installed: on a database those tests had used, cube could not be dropped
// and the run found it already there.
const lo = "lo"

// TestChangeDropExtension_Postgres declares lo, which a run creates and
// records, and isn, which an operator created by hand; a release that
// declares neither prunes lo alone (isn has no row), recording the drop
// under "app"; while a contribution requires an extension it is kept.
func TestChangeDropExtension_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "px")
	dropExtensions(t, db, lo, "isn")
	mustExec(t, db, "CREATE EXTENSION isn")
	ctx := t.Context()
	cfg := withExtensions("px", migrate.Extension{Name: lo}, migrate.Extension{Name: "isn"})
	if _, err := migrate.Auto(ctx, db, cfg, requiring("px", []string{lo})); err != nil {
		t.Fatal(err)
	}
	if _, ok := extensionRow(t, db, "px", lo); !ok {
		t.Fatal("lo was not recorded")
	}
	app := migrate.Pruning{Owner: "app", DropExtensions: true}
	plan, err := migrate.PlanPrune(ctx, db, withExtensions("px", migrate.Extension{Name: lo}), app, requiring("px", []string{lo}))
	if err != nil || len(plan.Drops) != 0 {
		t.Errorf("a declared, required extension: %v %v", pruneOf(plan.Drops), err)
	}
	bare := withExtensions("px")
	widgets := widgetsAt(e, "px", 1)
	plan, err = migrate.PlanPrune(ctx, db, bare, app, widgets)
	if err != nil || !slices.Equal(pruneOf(plan.Drops), []string{`drop extension extension "lo"`}) {
		t.Fatalf("the plan: %v %v", pruneOf(plan.Drops), err)
	}
	if d := plan.Drops[0]; d.Owner != "app" || !strings.HasPrefix(d.Detail, "drop extension, pruned; version ") || len(d.Script) != 1 || d.Script[0].SQL != `DROP EXTENSION "lo"` {
		t.Errorf("the drop: %+v", d)
	}
	if _, err := migrate.Prune(ctx, db, bare, app, plan.Drops, widgets); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := installed(t, db, lo); ok {
		t.Error("lo is still installed")
	}
	if _, _, ok := installed(t, db, "isn"); !ok {
		t.Error("isn, made by hand, was dropped")
	}
	rows := ledgerRows(t, e, db, "px")
	if last := rows[len(rows)-1]; !strings.HasPrefix(last, "app change/") || !strings.Contains(last, `breaking extension "lo": drop extension, pruned`) {
		t.Errorf("the ledger's last row: %s", last)
	}
	// Declared again, the extension is created again and its row moved.
	if _, err := migrate.Auto(ctx, db, cfg, requiring("px", []string{lo})); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := installed(t, db, lo); !ok {
		t.Error("lo was not created again")
	}
}

// TestChangeDropExtension_Postgres_InUse prunes lo while a table made by
// hand has a column of its type: DROP EXTENSION never cascades, so Postgres
// refuses it, the change rolls back, the extension stays and the ledger
// records nothing.
func TestChangeDropExtension_Postgres_InUse(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "py")
	dropExtensions(t, db, lo)
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS py_points") })
	ctx := t.Context()
	if _, err := migrate.Auto(ctx, db, withExtensions("py", migrate.Extension{Name: lo}), widgetsAt(e, "py", 1)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TABLE py_points (p lo)")
	before := len(ledgerRows(t, e, db, "py"))
	bare, app := withExtensions("py"), migrate.Pruning{Owner: "app", DropExtensions: true}
	plan, err := migrate.PlanPrune(ctx, db, bare, app, widgetsAt(e, "py", 1))
	if err != nil || len(plan.Drops) != 1 {
		t.Fatalf("the plan: %v %v", pruneOf(plan.Drops), err)
	}
	if _, err := migrate.Prune(ctx, db, bare, app, plan.Drops, widgetsAt(e, "py", 1)); err == nil || !strings.Contains(err.Error(), "depend") {
		t.Errorf("an extension in use: %v", err)
	}
	if _, _, ok := installed(t, db, lo); !ok || len(ledgerRows(t, e, db, "py")) != before {
		t.Error("a refused extension drop dropped or recorded something")
	}
}

// TestPrune_CommandLineAsksForTheOwner runs migrate prune as an operator:
// any answer but the owner's name drops nothing and exits 2; the name drops
// the list printed and exits 0; with nothing left it exits 0 without asking.
func TestPrune_CommandLineAsksForTheOwner(t *testing.T) {
	eachAutoEngine(t, "pe", func(t *testing.T, e autoEngine, db *sql.DB) {
		driver, url := cliDatabase(t, e)
		if e.name == render.DialectSQLite {
			var err error
			if db, err = sql.Open(driver, url); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
		}
		cfg := autoConfig(e, "pe")
		if _, err := migrate.Auto(t.Context(), db, cfg, widgetsAt(e, "pe", 1), ordersAt(e, "pe")); err != nil {
			t.Fatal(err)
		}
		run := func(answer string, args ...string) (int, string) {
			var stdout, stderr bytes.Buffer
			code := cli.Main(context.Background(), append(args, "--url", url), cli.Config{
				Open:          func(u string) (*sql.DB, error) { return sql.Open(driver, u) },
				Contributions: []migrate.Contribution{widgetsAt(e, "pe", 1)},
				Migrate:       cfg,
				Stdout:        &stdout, Stderr: &stderr, Stdin: strings.NewReader(answer),
			})
			return code, stdout.String() + stderr.String()
		}
		code, out := run("yes\n", "prune", "--owner", "acme/orders")
		if code != cli.ExitRefused || !strings.Contains(out, "will drop:\nacme/orders generation 1\n  table \"pe_orders\": drop table, pruned") || !strings.Contains(out, "Type acme/orders to drop") || !strings.Contains(out, "nothing dropped") {
			t.Errorf("declined: exit %d\n%s", code, out)
		}
		if !tableExists(t, e, db, "pe_orders") {
			t.Fatal("a declined prune dropped pe_orders")
		}
		if code, out = run("acme/orders\n", "prune", "--owner", "acme/orders"); code != cli.ExitOK || !strings.Contains(out, `dropped acme/orders: table "pe_orders": drop table, pruned`) {
			t.Errorf("confirmed: exit %d\n%s", code, out)
		}
		if tableExists(t, e, db, "pe_orders") {
			t.Error("a confirmed prune left pe_orders")
		}
		if code, out = run("", "prune", "--owner", "acme/orders"); code != cli.ExitOK || out != "nothing to prune for acme/orders\n" {
			t.Errorf("nothing left: exit %d\n%s", code, out)
		}
	})
}

// TestLint_Engines lints a release that retires acme/orders' table under
// AllowDrop: a destructive and breaking drop (SB101, SB301), not raised above
// the recorded generation (SB302), and under NewerAllow (SB303); the command
// line exits 1 on it and 0 once every code is ignored. On Postgres a plain
// index on a table of a million estimated rows is SB402, and the same index
// declared Concurrently() is not.
func TestLint_Engines(t *testing.T) {
	eachAutoEngine(t, "pl", func(t *testing.T, e autoEngine, db *sql.DB) {
		driver, url := cliDatabase(t, e)
		if e.name == render.DialectSQLite {
			var err error
			if db, err = sql.Open(driver, url); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
		}
		ctx := t.Context()
		cfg := autoConfig(e, "pl")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "pl", 1), ordersAt(e, "pl")); err != nil {
			t.Fatal(err)
		}
		retired := func(gen int) migrate.Contribution {
			return migrate.Contribution{Owner: "acme/orders", Generation: gen, Retired: []migrate.Retirement{migrate.RetireTable(ordersT("pl"))}}
		}
		codes := func(cfg migrate.Config, gen int) []string {
			t.Helper()
			ds, err := migrate.Lint(ctx, db, cfg, widgetsAt(e, "pl", 1), retired(gen))
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, d := range ds {
				out = append(out, string(d.Code)+" "+d.Object)
			}
			return out
		}
		if got := codes(cfg, 1); len(got) != 0 {
			t.Errorf("without AllowDrop the drop is not in the plan: %v", got)
		}
		drop := cfg
		drop.AllowDrop = true
		want := []string{`SB101 table "pl_orders"`, `SB301 table "pl_orders"`, `SB302 table "pl_orders"`}
		if got := codes(drop, 1); !slices.Equal(got, want) {
			t.Errorf("generation not raised: %v, want %v", got, want)
		}
		if got := codes(drop, 2); !slices.Equal(got, want[:2]) {
			t.Errorf("generation raised: %v", got)
		}
		allow := drop
		allow.Newer = migrate.NewerAllow
		if got := codes(allow, 2); !slices.Equal(got, append(want[:2:2], `SB303 table "pl_orders"`)) {
			t.Errorf("under NewerAllow: %v", got)
		}
		lint := func(args ...string) (int, string) {
			var stdout, stderr bytes.Buffer
			code := cli.Main(context.Background(), append(args, "--url", url), cli.Config{
				Open:          func(u string) (*sql.DB, error) { return sql.Open(driver, u) },
				Contributions: []migrate.Contribution{widgetsAt(e, "pl", 1), retired(1)},
				Migrate:       cfg,
				Stdout:        &stdout, Stderr: &stderr,
			})
			return code, stdout.String() + stderr.String()
		}
		if code, out := lint("lint", "--allow-drop"); code != cli.ExitDifference || !strings.Contains(out, `SB101 acme/orders: table "pl_orders": drops the table`) {
			t.Errorf("lint: exit %d\n%s", code, out)
		}
		if code, out := lint("lint", "--allow-drop", "--ignore", "SB101", "--ignore", "SB301", "--ignore", "SB302"); code != cli.ExitOK || strings.Count(out, "(ignored)") != 3 {
			t.Errorf("lint, every code ignored: exit %d\n%s", code, out)
		}
		if code, out := lint("lint", "--format", "json"); code != cli.ExitOK || out != "{\n  \"diagnostics\": []\n}\n" {
			t.Errorf("lint without AllowDrop: exit %d\n%s", code, out)
		}
		if e.name == render.DialectPostgres {
			lintPlainIndex(t, e, db)
		}
	})
}

// TestLint_EnumLabel_Postgres lints a release that adds a label to a native
// enum acme/widgets declared: SB304 on the label, and nothing for the enum a
// fresh database creates.
func TestLint_EnumLabel_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "le")
	dropEnumsAfter(t, db, "le", "")
	cfg := autoConfig(e, "le")
	first := enumWidgets("le", "", 1, "new", []widgetState{"new", "paid"})
	if ds, err := migrate.Lint(t.Context(), db, cfg, first); err != nil || len(ds) != 0 {
		t.Errorf("a fresh database: %v %v", ds, err)
	}
	if _, err := migrate.Auto(t.Context(), db, cfg, first); err != nil {
		t.Fatal(err)
	}
	ds, err := migrate.Lint(t.Context(), db, cfg, enumWidgets("le", "", 2, "new", []widgetState{"new", "paid", "void"}))
	if err != nil || len(ds) != 1 || ds[0].Code != migrate.LintEnumLabel || ds[0].Object != `enum "le_state" label "void"` {
		t.Errorf("an added label: %v %v", ds, err)
	}
}

// lintPlainIndex is TestLint_Engines' Postgres half: a million rows in
// pl_notes, analysed, then an index on it, plain and concurrent.
func lintPlainIndex(t *testing.T, e autoEngine, db *sql.DB) {
	ctx := t.Context()
	cfg := autoConfig(e, "pl")
	cfg.Direct = db
	notes := sqlb.Table{Name: "pl_notes"}
	id, body := sqlb.Col[int64](notes, "id"), sqlb.Col[string](notes, "body")
	table := func(index *pg.CreateIndexReady) migrate.Contribution {
		ct := pg.CreateTable(notes).Column(ddl.Column(id), ddl.Column(body)).Clause(pg.PrimaryKey(id))
		if index != nil {
			ct = ct.Index(index)
		}
		return migrate.Contribution{Owner: "acme/notes", Generation: 1, Tables: []migrate.Table{ct}}
	}
	if _, err := migrate.Auto(ctx, db, cfg, table(nil)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO pl_notes (id, body) SELECT g, 'n' || g FROM generate_series(1, 1000000) g")
	mustExec(t, db, "ANALYZE pl_notes")
	plain := pg.CreateIndex(pg.Index{Name: "pl_notes_body"}, notes).OnColumns(body)
	ds, err := migrate.Lint(ctx, db, cfg, table(plain))
	if err != nil || len(ds) != 1 || ds[0].Code != migrate.LintPlainIndex || !strings.Contains(ds[0].Message, "about 1000000 rows") {
		t.Errorf("a plain index on a million rows: %v %v", ds, err)
	}
	if ds, err = migrate.Lint(ctx, db, cfg, table(plain.Concurrently())); err != nil || len(ds) != 0 {
		t.Errorf("the same index, concurrently: %v %v", ds, err)
	}
}
