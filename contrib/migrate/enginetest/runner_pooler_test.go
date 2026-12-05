package enginetest

import (
	"context"
	"errors"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
)

// TestChangeRunner_BehindATransactionPooler runs changes through PgBouncer in
// transaction mode, as a shared host's application does. A change in a
// transaction succeeds there and leaves neither an advisory lock nor a
// lock_timeout behind on a pooled server connection. A change that cannot run
// in a transaction is refused with ErrPoolerNeedsDirect when there is no
// Config.Direct, running nothing, and succeeds on Direct, a connection to
// Postgres itself, again leaving no lock held.
func TestChangeRunner_BehindATransactionPooler(t *testing.T) {
	p := startPooler(t)
	ctx := context.Background()
	d := sqlb.PostgresDialect{}
	direct := openPG(t, p.direct)
	s := newRunnerSetup(t, d, openPG(t, p.pooled), "rp", nil)

	if ok, err := s.apply(ctx, t, migrate.Config{}, s.addColumn("note", 0, 1)); !ok || err != nil {
		t.Fatalf("a change in a transaction through the pooler: applied %v, %v", ok, err)
	}
	noAdvisoryLocks(t, direct, "after a change in a transaction")
	// Each SHOW may reach another server connection; none may carry the
	// change's lock_timeout.
	for range 10 {
		var v string
		if err := s.db.QueryRow("SHOW lock_timeout").Scan(&v); err != nil || v != "0" {
			t.Fatalf("a pooled connection's lock_timeout is %q (%v), want the server's 0", v, err)
		}
	}

	build := s.addColumn("ignored", 1, 2)
	build.Path = `table "rp_widgets" index "rp_widgets_id"`
	build.Script = ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY rp_widgets_id ON " + s.widgets() + " (id)"}}
	if ok, err := s.apply(ctx, t, migrate.Config{}, build); ok || !errors.Is(err, migrate.ErrPoolerNeedsDirect) {
		t.Fatalf("a concurrent build through the pooler without Direct: applied %v, %v; want ErrPoolerNeedsDirect", ok, err)
	}
	var n int
	if err := direct.QueryRow("SELECT count(*) FROM pg_class WHERE relname = 'rp_widgets_id'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the refused build left %d indexes (%v)", n, err)
	}
	if seq, count := s.at(t); seq != 1 || count != 2 {
		t.Fatalf("the refused build moved the ledger to (%d, %d)", seq, count)
	}
	noAdvisoryLocks(t, direct, "after a refused build")

	if ok, err := s.apply(ctx, t, migrate.Config{Direct: direct}, build); !ok || err != nil {
		t.Fatalf("a concurrent build on Direct: applied %v, %v", ok, err)
	}
	var valid bool
	if err := direct.QueryRow("SELECT indisvalid FROM pg_index WHERE indexrelid = 'rp_widgets_id'::regclass").Scan(&valid); err != nil || !valid {
		t.Fatalf("the index is valid = %v (%v)", valid, err)
	}
	if seq, count := s.at(t); seq != 2 || count != 3 {
		t.Fatalf("the ledger stands at (%d, %d), want (2, 3)", seq, count)
	}
	noAdvisoryLocks(t, direct, "after a build on Direct")
}
