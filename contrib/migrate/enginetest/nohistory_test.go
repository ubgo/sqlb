package enginetest

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// A library whose data step is a numbered migration's work, as every library
// that moved to auto mode marks it, used by an application whose databases
// never ran a numbered release.
var (
	nhItems = sqlb.Table{Name: "nh_items"}
	nhID    = sqlb.Col[int64](nhItems, "id")
	nhState = sqlb.Col[string](nhItems, "state")
)

func nhLibrary() migrate.Contribution {
	backfill := migrate.Once("backfill_state",
		migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(nhItems).Set(sqlb.Set(nhState, "done")).Where(sqlb.Eq(nhState, "finished")))).
		IsMigration("0003_backfill_state")
	return migrate.Contribution{Owner: "acme/lib", Generation: 1,
		Tables:     []migrate.Table{pg.CreateTable(nhItems).Column(ddl.Column(nhID), ddl.Column(nhState).Default("")).Clause(pg.PrimaryKey(nhID))},
		Statements: []migrate.Statement{backfill}}
}

// TestNoHistory_ALibrarysMarkedStepsRunOnce: without an old ledger such a
// contribution is refused (the name could be misspelt); with
// Config.NoHistory it is accepted, the step runs once on the fresh database
// like any other, a second run writes nothing, and NoHistory beside a Legacy
// entry is refused.
func TestNoHistory_ALibrarysMarkedStepsRunOnce(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	ctx := t.Context()
	plain := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	if _, err := migrate.Auto(ctx, db, plain, nhLibrary()); !errors.Is(err, migrate.ErrInvalid) {
		t.Fatalf("without an old ledger: %v, want ErrInvalid", err)
	}
	both := plain
	both.NoHistory, both.Legacy = true, []migrate.LegacyLedger{{Table: "lib_migrations", Owner: "acme/lib"}}
	if _, err := migrate.Auto(ctx, db, both, nhLibrary()); !errors.Is(err, migrate.ErrInvalid) {
		t.Fatalf("NoHistory beside Legacy: %v, want ErrInvalid", err)
	}
	cfg := plain
	cfg.NoHistory = true
	res, err := migrate.Auto(ctx, db, cfg, nhLibrary())
	if err != nil {
		t.Fatal(err)
	}
	if got := objects(res.Applied); !slices.Equal(got, []string{`table "nh_items"`, `statement "backfill_state"`}) {
		t.Fatalf("a fresh database applied\n%s", res.Applied.Text())
	}
	for _, c := range res.Applied {
		if c.Object == `statement "backfill_state"` && len(c.Script) == 0 {
			t.Fatal("the step was recorded without running")
		}
	}
	before := len(centralRows(t, db))
	res, err = migrate.Auto(ctx, db, cfg, nhLibrary())
	if err != nil || len(res.Applied) != 0 || len(centralRows(t, db)) != before {
		t.Fatalf("a second run applied\n%s: %v", res.Applied.Text(), err)
	}
	if err := migrate.Check(ctx, db, cfg, nhLibrary()); err != nil {
		t.Fatal(err)
	}
}
