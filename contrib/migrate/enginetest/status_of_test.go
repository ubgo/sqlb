package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
)

// A start-up version gate through Inspect and StatusOf: one database taken
// through a module's life, from nothing to numbered migrations, adopted into
// auto mode, a release that adds a column, and two releases older than the
// database, one by a generation and one by a hand-written migration. At each
// step the gate reads one Status and decides as it would on Ledger.Status.

// gateStatus is the gate's one read: Inspect, folded.
func gateStatus(t *testing.T, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) migrate.Status {
	t.Helper()
	sts, err := migrate.Inspect(context.Background(), db, cfg, cs...)
	if err != nil {
		t.Fatal(err)
	}
	st, err := migrate.StatusOf(sts)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// wantStatus fails the test unless st holds exactly these names.
func wantStatus(t *testing.T, step string, st migrate.Status, applied, pending, unknown []string) {
	t.Helper()
	for _, f := range []struct {
		what      string
		got, want []string
	}{{"applied", st.Applied, applied}, {"pending", st.Pending, pending}, {"unknown", st.UnknownNames(), unknown}, {"changed", st.Changed, nil}} {
		if !slices.Equal(f.got, f.want) && len(f.got)+len(f.want) > 0 {
			t.Errorf("%s: %s %q, want %q", step, f.what, f.got, f.want)
		}
	}
}

// TestStatusOf_AGateThroughAModulesLife is that database on every engine
// (Postgres and MySQL skip without their DSN).
func TestStatusOf_AGateThroughAModulesLife(t *testing.T) {
	eachAutoEngine(t, "sg", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		cfg := autoConfig(e, "sg")
		cfg.Legacy = []migrate.LegacyLedger{{Owner: "acme/widgets"}}
		gen1, gen2 := widgetsAt(e, "sg", 1), widgetsAt(e, "sg", 2, colorColumn("sg"))

		// Fresh: everything this release declares is pending.
		st := gateStatus(t, db, cfg, gen1)
		wantStatus(t, "fresh", st, nil, []string{`acme/widgets: table "sg_widgets"`}, nil)
		if st.Newer() || st.Current() {
			t.Fatalf("fresh: newer %v, current %v", st.Newer(), st.Current())
		}

		// Numbered migrations made the table; the switching release names
		// the old ledger and reads its row as adopted, before adopting it.
		l, err := migrate.NewLedger(e.d, "sg_ledger", migrate.EngineLock(e.d, "sg_ledger"))
		if err != nil {
			t.Fatal(err)
		}
		created, err := e.widgets("sg").Build()
		if err != nil {
			t.Fatal(err)
		}
		migratetest.FromScript(t, db, l.WithClock(fixedClock), migrate.Migration{Owner: "acme/widgets", Name: "0001_widgets", Script: created})
		st = gateStatus(t, db, cfg, gen1)
		wantStatus(t, "adopting", st, []string{"acme/widgets/0001_widgets"}, nil, nil)
		if !st.Current() {
			t.Fatal("adopting: not current")
		}
		if _, err := migrate.Auto(ctx, db, cfg, gen1); err != nil {
			t.Fatal(err)
		}
		st = gateStatus(t, db, cfg, gen1)
		wantStatus(t, "adopted", st, []string{"acme/widgets/0001_widgets", "acme/widgets/state/1"}, nil, nil)

		// The releases after the switch no longer name the old ledger: an
		// in-place entry would adopt every later migration row of the owner
		// as well.
		cfg.Legacy = nil

		// The next release adds a column: pending, nothing newer.
		st = gateStatus(t, db, cfg, gen2)
		wantStatus(t, "pending", st, []string{"acme/widgets/0001_widgets", "acme/widgets/state/1"}, []string{`acme/widgets: table "sg_widgets" column "color"`}, nil)
		if st.Newer() {
			t.Fatal("pending: newer")
		}
		if _, err := migrate.Auto(ctx, db, cfg, gen2); err != nil {
			t.Fatal(err)
		}

		// The release before it, rolled back onto that database: newer by
		// a generation, the additive change named once and its state row
		// not, under the default policy and under NewerRefuse alike.
		for _, policy := range []migrate.NewerPolicy{migrate.NewerRefuseBreaking, migrate.NewerRefuse} {
			older := cfg
			older.Newer = policy
			st = gateStatus(t, db, older, gen1)
			wantStatus(t, "newer by a generation", st, []string{"acme/widgets/0001_widgets", "acme/widgets/state/1"}, nil, []string{"acme/widgets/change/2"})
			if !st.Newer() {
				t.Fatalf("newer by a generation under %v: not newer", policy)
			}
		}

		// A later build of generation 2 adds a hand-written migration, and
		// the build before it starts: newer by an unknown migration. The
		// first release sees both, each once.
		withMigration := gen2
		withMigration.Migrations = []migrate.Migration{{Name: "0002_touch", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}}}
		if _, err := migrate.Auto(ctx, db, cfg, withMigration); err != nil {
			t.Fatal(err)
		}
		sts, err := migrate.Inspect(ctx, db, cfg, gen2)
		if err != nil || len(sts) != 1 || !errors.Is(sts[0].Refusal, migrate.ErrUnknownMigration) {
			t.Fatalf("Inspect of the build before: %+v %v", sts, err)
		}
		st = gateStatus(t, db, cfg, gen2)
		wantStatus(t, "newer by a migration", st, []string{"acme/widgets/0001_widgets", "acme/widgets/state/1", "acme/widgets/change/2", "acme/widgets/state/3"}, nil, []string{"acme/widgets/0002_touch"})
		st = gateStatus(t, db, cfg, gen1)
		wantStatus(t, "newer by both", st, []string{"acme/widgets/0001_widgets", "acme/widgets/state/1"}, nil, []string{"acme/widgets/change/2", "acme/widgets/0002_touch"})
		if !st.Newer() {
			t.Fatal("newer by both: not newer")
		}
	})
}
