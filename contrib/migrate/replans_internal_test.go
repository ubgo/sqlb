package migrate

import (
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/pg"
)

// TestReplans: a change that is planned again and again from one place of the
// ledger ends the run, and one whose ledger moved, or that gave way to another
// change, is counted from the start.
func TestReplans(t *testing.T) {
	r := runner{ledger: Ledger{dialect: pg.Dialect{}, table: sqlb.Table{Name: "sqlb_migrations"}}}
	c, other := change{owner: "acme", path: "table a"}, change{owner: "acme", path: "table b"}

	again := r.replans()
	for i := range 3 * maxReplans {
		if err := again.count(fingerprint{seq: int64(i), count: int64(i)}, c); err != nil {
			t.Fatalf("the ledger moved each time, attempt %d: %v", i, err)
		}
	}
	for i := range 3 * maxReplans {
		if err := again.count(fingerprint{}, []change{c, other}[i%2]); err != nil {
			t.Fatalf("another change each time, attempt %d: %v", i, err)
		}
	}

	again = r.replans()
	for i := 1; i < maxReplans; i++ {
		if err := again.count(fingerprint{seq: 2, count: 3}, c); err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	err := again.count(fingerprint{seq: 2, count: 3}, c)
	if !errors.Is(err, ErrLedgerUnsettled) {
		t.Fatalf("attempt %d: %v, want ErrLedgerUnsettled", maxReplans, err)
	}
	for _, want := range []string{"acme: table a", "sqlb_migrations", "sequence 2 with 3 rows"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
}
