package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/render"
)

// TestChangeRunner_BehindATransactionPooler runs Auto through PgBouncer in
// transaction mode, as a shared host's application does. Changes in a
// transaction succeed there and leave neither an advisory lock nor a
// lock_timeout behind on a pooled server connection. A change that cannot run
// in a transaction, here a hand-written CREATE INDEX CONCURRENTLY, is refused
// with ErrPoolerNeedsDirect when there is no Config.Direct, running nothing,
// and succeeds on Direct, a connection to Postgres itself, again leaving no
// lock held.
func TestChangeRunner_BehindATransactionPooler(t *testing.T) {
	p := startPooler(t)
	ctx := context.Background()
	e := autoEngines()[render.DialectPostgres]
	direct, pooled := openPG(t, p.direct), openPG(t, p.pooled)
	cfg := autoConfig(e, "rp")

	if res, err := migrate.Auto(ctx, pooled, cfg, widgetsAt(e, "rp", 1), ordersAt(e, "rp")); err != nil || len(res.Applied) != 2 {
		t.Fatalf("changes in a transaction through the pooler: applied\n%s%v", res.Applied.Text(), err)
	}
	noAdvisoryLocks(t, direct, "after changes in a transaction")
	// Each SHOW may reach another server connection; none may carry a
	// change's lock_timeout.
	for range 10 {
		var v string
		if err := pooled.QueryRow("SHOW lock_timeout").Scan(&v); err != nil || v != "0" {
			t.Fatalf("a pooled connection's lock_timeout is %q (%v), want the server's 0", v, err)
		}
	}
	rows := ledgerRows(t, e, direct, "rp")

	c := widgetsAt(e, "rp", 1)
	c.Migrations = []migrate.Migration{concurrentIndex("rp")}
	if res, err := migrate.Auto(ctx, pooled, cfg, c, ordersAt(e, "rp")); !errors.Is(err, migrate.ErrPoolerNeedsDirect) || len(res.Applied) != 0 {
		t.Fatalf("a concurrent build through the pooler without Direct: applied\n%s%v; want ErrPoolerNeedsDirect", res.Applied.Text(), err)
	}
	var n int
	if err := direct.QueryRow("SELECT count(*) FROM pg_class WHERE relname = 'rp_widgets_id'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the refused build left %d indexes (%v)", n, err)
	}
	if got := ledgerRows(t, e, direct, "rp"); !slices.Equal(got, rows) {
		t.Fatalf("the refused build wrote rows:\n  %s", strings.Join(got, "\n  "))
	}
	noAdvisoryLocks(t, direct, "after a refused build")

	cfg.Direct = direct
	if res, err := migrate.Auto(ctx, pooled, cfg, c, ordersAt(e, "rp")); err != nil || len(res.Applied) != 1 {
		t.Fatalf("a concurrent build on Direct: applied\n%s%v", res.Applied.Text(), err)
	}
	var valid bool
	if err := direct.QueryRow("SELECT indisvalid FROM pg_index WHERE indexrelid = 'rp_widgets_id'::regclass").Scan(&valid); err != nil || !valid {
		t.Fatalf("the index is valid = %v (%v)", valid, err)
	}
	if got := ledgerRows(t, e, direct, "rp"); len(got) != len(rows)+1 {
		t.Fatalf("the ledger holds\n  %s\nwant one row more", strings.Join(got, "\n  "))
	}
	noAdvisoryLocks(t, direct, "after a build on Direct")
}

// TestAuto_ThreeProcessesBehindATransactionPooler starts three runs, each
// with a pool of its own as three replicas of a release have, through
// PgBouncer in transaction mode, while a direct session holds the migration
// lock: all three wait, and none returns. Once the lock is released they
// take turns change by change, and between them create each table once and
// record each owner's state once, with no error and no lock left held.
func TestAuto_ThreeProcessesBehindATransactionPooler(t *testing.T) {
	p := startPooler(t)
	ctx := context.Background()
	e := autoEngines()[render.DialectPostgres]
	direct := openPG(t, p.direct)
	cfg := autoConfig(e, "r3")
	cs := []migrate.Contribution{widgetsAt(e, "r3", 1), ordersAt(e, "r3")}

	holder := pinned(t, direct)
	release := holdMigrationLock(t, e, holder, "r3_ledger")
	since := serverClock(t, e, direct)
	results := make([]autoResult, 3)
	var wg sync.WaitGroup
	var mu sync.Mutex
	finished := 0
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := sql.Open("pgx", p.pooled)
			if err != nil {
				results[i].err = err
				return
			}
			defer func() { _ = db.Close() }()
			runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			results[i].res, results[i].err = migrate.Auto(runCtx, db, cfg, cs...)
			mu.Lock()
			finished++
			mu.Unlock()
		}()
	}
	early := func() {
		mu.Lock()
		defer mu.Unlock()
		if finished > 0 {
			t.Fatalf("%d runs returned while the lock was held", finished)
		}
	}
	seenTrying(t, e, direct, since, early)
	held := time.Now()
	for time.Since(held) < stillWaitingAfter {
		early()
		time.Sleep(10 * time.Millisecond)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	var applied []string
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("run %d: %v", i+1, r.err)
		}
		for _, c := range r.res.Applied {
			applied = append(applied, c.Object)
		}
	}
	slices.Sort(applied)
	if want := []string{`table "r3_orders"`, `table "r3_widgets"`}; !slices.Equal(applied, want) {
		t.Fatalf("the three runs applied %v between them, want each table once: %v", applied, want)
	}
	want := []string{
		`acme/widgets change/1 change 1 additive table "r3_widgets": create table, 2 columns, 1 indexes`,
		`acme/widgets state/2 state 1 - state: 1 tables`,
		`acme/orders change/3 change 1 additive table "r3_orders": create table, 2 columns`,
		`acme/orders state/4 state 1 - state: 1 tables`,
	}
	if got := ledgerRows(t, e, direct, "r3"); !slices.Equal(got, want) {
		t.Fatalf("the ledger holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	noAdvisoryLocks(t, direct, "after three runs at once")
}
