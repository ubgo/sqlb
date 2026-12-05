package enginetest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// The plan on a real Postgres, run on 17 and 18 through SQLB_PG_DSN: what the
// diff cannot judge from text is asked of the server, in a transaction that
// is rolled back, and the answers are right.

// planWidgets is pl_widgets as one release declares it: a key, a name, and a
// partial index on names that are not empty, with the columns extra adds.
func planWidgets(extra ...ddl.ColumnSpec) migrate.Contribution {
	t := sqlb.Table{Name: "pl_widgets"}
	id, name := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "name")
	cols := append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name)}, extra...)
	w := pg.CreateTable(t).Columns(cols).Clause(pg.PrimaryKey(id)).
		Index(pg.CreateIndex(pg.Index{Name: "pl_widgets_named"}, t).OnColumns(name).Where(sqlb.NotEq(name, "")))
	return migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{w}}
}

// TestPlan_PostgresAsksTheEngine creates pl_widgets as its first release
// declares it, with one row, then plans a release that adds three columns
// with defaults. Postgres reprints the index predicate the declaration
// writes,
//
//	"name" <> ''      as      (name <> ''::text)
//
// which no text comparison equates. No state is recorded, so the index is
// adopted, and a predicate adopted unasked would be reported; the plan must
// take the server's word that the two are the same and report nothing. Of
// the defaults, a literal and now() are stored once and random() is computed
// for every row, so only the random() column is flagged as a rewrite.
// Afterwards the table still has its two columns, no ledger was created, the
// probe table is gone and the connection is out of any transaction.
func TestPlan_PostgresAsksTheEngine(t *testing.T) {
	db := openEnv(t, "pgx", "SQLB_PG_DSN")
	ctx := context.Background()
	drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS pl_widgets, pl_ledger") }
	drop()
	t.Cleanup(drop)
	first := planWidgets()
	script, err := first.Tables[0].Build()
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range script {
		if _, err := db.ExecContext(ctx, st.SQL); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO pl_widgets (id, name) VALUES (1, 'a')"); err != nil {
		t.Fatal(err)
	}

	tbl := sqlb.Table{Name: "pl_widgets"}
	next := planWidgets(
		ddl.Column(sqlb.Col[string](tbl, "sku")).Default(""),
		ddl.Column(sqlb.Col[time.Time](tbl, "made_at")).DefaultExpr(pg.Now()),
		ddl.Column(sqlb.Col[float64](tbl, "weight")).DefaultExpr(pg.Random()),
	)
	// One connection, so the reads afterwards run on the one PlanDB used.
	db.SetMaxOpenConns(1)
	cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: migrate.LedgerConfig{Table: "pl_ledger"}}
	st, err := migrate.Inspect(ctx, db, cfg, next)
	if err != nil {
		t.Fatal(err)
	}
	if len(st[0].Findings) != 0 {
		t.Errorf("findings, want none (the reprinted predicate is the same): %v", st[0].Findings)
	}
	changes, err := migrate.PlanDB(ctx, db, cfg, next)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{`"sku"`: false, `"made_at"`: false, `"weight"`: true}
	if len(changes) != len(want) {
		t.Fatalf("%d changes, want %d:\n%s", len(changes), len(want), changes.Text())
	}
	for _, c := range changes {
		for col, rewrites := range want {
			if !strings.HasSuffix(c.Object, "column "+col) {
				continue
			}
			if c.Rewrites != rewrites || strings.Contains(c.Detail, "rewrites the table") != rewrites {
				t.Errorf("%s: %s, flagged as a rewrite %v, want %v", c.Object, c.Detail, c.Rewrites, rewrites)
			}
		}
		if c.Kind != migrate.ChangeAddColumn {
			t.Errorf("not an add column: %s %s", c.Object, c.Detail)
		}
	}
	conn := pinned(t, db)

	var columns int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'pl_widgets'").Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if columns != 2 {
		t.Errorf("pl_widgets has %d columns after planning, want 2", columns)
	}
	var ledger *string
	if err := conn.QueryRowContext(ctx, "SELECT to_regclass('pl_ledger')::text").Scan(&ledger); err != nil || ledger != nil {
		t.Errorf("planning created the ledger %v (%v)", ledger, err)
	}
	var probe *string
	if err := conn.QueryRowContext(ctx, "SELECT to_regclass('pg_temp.sqlb_migrate_probe')::text").Scan(&probe); err != nil {
		t.Fatal(err)
	}
	if probe != nil {
		t.Errorf("the probe table %s outlived the plan", *probe)
	}
	if _, err := conn.ExecContext(ctx, "SAVEPOINT pl_outside"); err == nil {
		t.Error("the connection is still inside a transaction after planning")
	}
}
