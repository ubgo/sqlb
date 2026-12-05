package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// Status before adoption. An application that gates its start on status
// before it migrates (a version gate: refuse to start when the database is
// newer than this release, then migrate) reads Inspect before Auto has
// adopted anything. Before Config.Legacy, the switching release's first
// start refused there: the owner's numbered migration rows read as
// migrations a newer release ran, and the only way through was a stand-in
// that knew how many migrations the old release had. With the old ledger
// named in Config.Legacy, every status call counts the rows it would adopt as
// baseline rows already and writes nothing, and Auto adopts them.

// gatedStart is such a start path: Inspect every owner, refuse when one is
// newer or would be refused, then Auto. It knows nothing about the old
// migrations; the old ledger is named once, in cfg.Legacy.
func gatedStart(ctx context.Context, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) (migrate.Result, error) {
	statuses, err := migrate.Inspect(ctx, db, cfg, cs...)
	if err != nil {
		return migrate.Result{}, err
	}
	for _, st := range statuses {
		if st.Refusal != nil {
			return migrate.Result{}, fmt.Errorf("gate: %s: %w", st.Owner, st.Refusal)
		}
		if st.Newer {
			return migrate.Result{}, fmt.Errorf("gate: %s: the database is newer than this release", st.Owner)
		}
	}
	return migrate.Auto(ctx, db, cfg, cs...)
}

// adoptedNames is the names of rows adopted or to adopt, each checked to
// come from from (empty in place).
func adoptedNames(t *testing.T, rows []migrate.AdoptedRow, from string) []string {
	t.Helper()
	var out []string
	for _, a := range rows {
		if a.From != from {
			t.Errorf("row %s comes from %q, want %q", a.Name, a.From, from)
		}
		out = append(out, a.Name)
	}
	return out
}

// TestStatusBeforeAdoption_AGatedStartSwitches is the case a real module's
// switch found, synthetic: the milestone's database, five numbered migrations with
// their rows in the central ledger, and a release that declares the tables
// and starts through a status gate. On Postgres 17 and 18.
func TestStatusBeforeAdoption_AGatedStartSwitches(t *testing.T) {
	db, old := olderShop(t, "widgets_sku_key", "widgets_live_by_name")
	ctx := t.Context()
	five := []string{"0001_widgets", "0002_widgets_sku", "0003_orders", "0004_widgets_deleted_at", "0005_orders_status"}
	before := centralRows(t, db)

	// Without the old ledger named, the gate refuses the first start: this
	// is the gap.
	bare := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	if _, err := gatedStart(ctx, db, bare, shopAt()); !errors.Is(err, migrate.ErrUnknownMigration) {
		t.Fatalf("the gate without Config.Legacy: %v, want ErrUnknownMigration", err)
	}

	cfg := bare
	cfg.Legacy = []migrate.LegacyLedger{{Owner: shopOwner}}

	// Every status call reads the five rows as adopted, and writes nothing.
	statuses, err := migrate.Inspect(ctx, db, cfg, shopAt())
	if err != nil {
		t.Fatal(err)
	}
	st := statuses[0]
	if st.Refusal != nil || st.Newer || len(st.Unknown) != 0 || len(st.Pending) != 0 || len(st.Findings) != 0 {
		t.Fatalf("Inspect before adoption: refusal %v, newer %v, unknown %v, pending\n%sfindings %v", st.Refusal, st.Newer, st.Unknown, st.Pending.Text(), st.Findings)
	}
	if got := adoptedNames(t, st.Adopting, ""); !slices.Equal(got, five) {
		t.Fatalf("Inspect would adopt %v, want %v", got, five)
	}
	if len(st.Applied) != 5 || st.Applied[0].Kind != migrate.RowMigration {
		t.Fatalf("Inspect's Applied is not the ledger as it is: %+v", st.Applied)
	}
	if plan := planText(t, db, cfg, shopAt()); plan != "nothing to apply\n" {
		t.Fatalf("PlanDB before adoption:\n%s", plan)
	}
	if err := migrate.Check(ctx, db, cfg, shopAt()); err != nil {
		t.Fatalf("Check before adoption: %v", err)
	}
	var lines report
	dry := cfg
	dry.DryRun, dry.Report = true, lines.logger()
	if res, err := migrate.Auto(ctx, db, dry, shopAt()); err != nil || len(res.Adopted) != 0 || len(res.Applied) != 0 || lines.count("migrate: would adopt") != 5 {
		t.Fatalf("a dry run: adopted %v, applied\n%sreported\n%s%v", res.Adopted, res.Applied.Text(), lines.buf.String(), err)
	}
	if got := centralRows(t, db); !slices.Equal(got, before) {
		t.Fatalf("a status call wrote to the ledger:\n%s\nwas\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
	}

	// The gated start passes and Auto adopts, then records the state.
	res, err := gatedStart(ctx, db, cfg, shopAt())
	if err != nil {
		t.Fatalf("the first gated start: %v", err)
	}
	if got := adoptedNames(t, res.Adopted, ""); !slices.Equal(got, five) || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("the first gated start adopted %v, applied\n%sfound %v", got, res.Applied.Text(), res.Findings)
	}
	want := []string{
		"acme/shop 0001_widgets baseline 0 adopted in place",
		"acme/shop 0002_widgets_sku baseline 0 adopted in place",
		"acme/shop 0003_orders baseline 0 adopted in place",
		"acme/shop 0004_widgets_deleted_at baseline 0 adopted in place",
		"acme/shop 0005_orders_status baseline 0 adopted in place",
		"acme/shop state/1 state 1 state: 2 tables",
	}
	if got := centralRows(t, db); !slices.Equal(got, want) {
		t.Fatalf("the ledger after the first start:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Every later start adopts nothing and writes nothing.
	res, err = gatedStart(ctx, db, cfg, shopAt())
	if err != nil || len(res.Adopted) != 0 || len(res.Applied) != 0 {
		t.Fatalf("the second gated start adopted %v, applied\n%s%v", res.Adopted, res.Applied.Text(), err)
	}
	if statuses, err := migrate.Inspect(ctx, db, cfg, shopAt()); err != nil || len(statuses[0].Adopting) != 0 {
		t.Fatalf("Inspect after adoption: %+v %v", statuses, err)
	}
	if got := centralRows(t, db); !slices.Equal(got, want) {
		t.Fatalf("the second start wrote to the ledger:\n%s", strings.Join(got, "\n"))
	}

	// The older release beside it during the rolling deploy still starts.
	if applied, err := old.RefuseUnknown().ApplyDB(ctx, db, shopMigrations("widgets_sku_key", "widgets_live_by_name")...); err != nil || len(applied) != 0 {
		t.Fatalf("the older release's start applied %v: %v", applied, err)
	}
}

// TestStatusBeforeAdoption_FromAnotherTable is a library that kept its own
// ledger table and still lists one of its migrations, on every engine.
// Before adoption the status counts the table's rows as applied, where
// without Config.Legacy the listed migration reads as pending and would run
// a second time; Auto adopts them. A row the table gains later (a ledger
// half adopted) is counted and adopted alone, and a row whose checksum
// disagrees with the one adopted refuses the owner in every call, with
// nothing recorded.
func TestStatusBeforeAdoption_FromAnotherTable(t *testing.T) {
	eachAutoEngine(t, "sa", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := t.Context()
		q := e.d.QuoteIdent
		source := "sa_notes_migrations"
		for _, table := range []string{source, "sa_notes"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + q(table))
			t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + q(table)) })
		}
		notes := migrate.Migration{Name: "0001_notes", Script: ddl.Script{{SQL: "CREATE TABLE " + q("sa_notes") + " (" + q("id") + " BIGINT NOT NULL PRIMARY KEY)", Transactional: true}}}
		more := migrate.Migration{Name: "0002_more", Script: ddl.Script{{SQL: "SELECT 2", Transactional: true}}}
		notesAt := func(ms ...migrate.Migration) migrate.Contribution {
			return migrate.Contribution{Owner: "acme/notes", Generation: 1, Migrations: ms}
		}
		mustExec(t, db, "CREATE TABLE "+q(source)+" ("+q("owner")+" VARCHAR(100) NOT NULL, "+q("name")+" VARCHAR(100) NOT NULL, "+q("checksum")+" VARCHAR(100) NOT NULL, "+q("applied_at")+" VARCHAR(40) NOT NULL)")
		mustExec(t, db, notes.Script[0].SQL)
		insert := "INSERT INTO " + q(source) + " VALUES (" + e.d.Placeholder(1) + ", " + e.d.Placeholder(2) + ", " + e.d.Placeholder(3) + ", " + e.d.Placeholder(4) + ")"
		mustExec(t, db, insert, "acme/notes", notes.Name, migrate.Checksum(notes.Script), "2026-11-01T10:00:00Z")

		bare := autoConfig(e, "sa")
		if plan := planText(t, db, bare, notesAt(notes)); !strings.Contains(plan, `migration "0001_notes"`) {
			t.Fatalf("without Config.Legacy the listed migration should read as pending:\n%s", plan)
		}
		cfg := bare
		cfg.Legacy = []migrate.LegacyLedger{{Table: source, Owner: "acme/notes"}}
		statuses, err := migrate.Inspect(ctx, db, cfg, notesAt(notes))
		if err != nil {
			t.Fatal(err)
		}
		if st := statuses[0]; st.Refusal != nil || len(st.Pending) != 0 || !slices.Equal(adoptedNames(t, st.Adopting, source), []string{"0001_notes"}) {
			t.Fatalf("Inspect before adoption: refusal %v, pending\n%sadopting %+v", st.Refusal, st.Pending.Text(), st.Adopting)
		}
		if err := migrate.Check(ctx, db, cfg, notesAt(notes)); err != nil {
			t.Fatalf("Check before adoption: %v", err)
		}
		if tableExists(t, e, db, "sa_ledger") {
			t.Fatal("a status call created the ledger")
		}

		res, err := migrate.Auto(ctx, db, cfg, notesAt(notes))
		if err != nil || !slices.Equal(adoptedNames(t, res.Adopted, source), []string{"0001_notes"}) || len(res.Applied) != 0 {
			t.Fatalf("Auto adopted %+v, applied\n%s%v", res.Adopted, res.Applied.Text(), err)
		}
		adopted := "acme/notes 0001_notes baseline 0 - adopted from " + source
		if got := ledgerRows(t, e, db, "sa"); len(got) != 2 || got[0] != adopted {
			t.Fatalf("the ledger after Auto:\n%s", strings.Join(got, "\n"))
		}

		// The table gains a row after the adoption.
		mustExec(t, db, insert, "acme/notes", more.Name, migrate.Checksum(more.Script), "2026-11-02T10:00:00Z")
		statuses, err = migrate.Inspect(ctx, db, cfg, notesAt(notes, more))
		if err != nil {
			t.Fatal(err)
		}
		if st := statuses[0]; st.Refusal != nil || len(st.Pending) != 0 || !slices.Equal(adoptedNames(t, st.Adopting, source), []string{"0002_more"}) {
			t.Fatalf("Inspect half adopted: refusal %v, pending\n%sadopting %+v", st.Refusal, st.Pending.Text(), st.Adopting)
		}
		res, err = migrate.Auto(ctx, db, cfg, notesAt(notes, more))
		if err != nil || !slices.Equal(adoptedNames(t, res.Adopted, source), []string{"0002_more"}) || len(res.Applied) != 0 {
			t.Fatalf("Auto half adopted: adopted %+v, applied\n%s%v", res.Adopted, res.Applied.Text(), err)
		}

		// The table now disagrees with what was adopted from it.
		mustExec(t, db, "UPDATE "+q(source)+" SET "+q("checksum")+" = "+e.d.Placeholder(1)+" WHERE "+q("name")+" = "+e.d.Placeholder(2), "edited", notes.Name)
		before := ledgerRows(t, e, db, "sa")
		tags := migrate.Contribution{Owner: "acme/tags", Generation: 1}
		statuses, err = migrate.Inspect(ctx, db, cfg, notesAt(notes, more), tags)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 2 || !errors.Is(statuses[0].Refusal, migrate.ErrChecksumMismatch) || len(statuses[0].Adopting) != 0 || statuses[1].Refusal != nil {
			t.Fatalf("Inspect on a changed checksum: %+v", statuses)
		}
		if _, err := migrate.PlanDB(ctx, db, cfg, notesAt(notes, more), tags); !errors.Is(err, migrate.ErrChecksumMismatch) {
			t.Errorf("PlanDB on a changed checksum: %v", err)
		}
		if err := migrate.Check(ctx, db, cfg, notesAt(notes, more), tags); !errors.Is(err, migrate.ErrChecksumMismatch) {
			t.Errorf("Check on a changed checksum: %v", err)
		}
		if _, err := migrate.Auto(ctx, db, cfg, notesAt(notes, more), tags); !errors.Is(err, migrate.ErrChecksumMismatch) {
			t.Errorf("Auto on a changed checksum: %v", err)
		}
		if got := ledgerRows(t, e, db, "sa"); !slices.Equal(got, before) {
			t.Errorf("a refused adoption wrote to the ledger:\n%s\nwas\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
		}
	})
}

// TestStatusBeforeAdoption_AutoAdoptsOncePerOwner gives Auto a Translate
// that names the row differently on every call, so the plan after the
// adoption still sees a row to adopt. Auto adopts once for the owner and
// goes on, rather than adopting and planning again until the context ends;
// the row the last plan saw is the next start's.
func TestStatusBeforeAdoption_AutoAdoptsOncePerOwner(t *testing.T) {
	eachAutoEngine(t, "so", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		q := e.d.QuoteIdent
		source := "so_old_migrations"
		_, _ = db.Exec("DROP TABLE IF EXISTS " + q(source))
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + q(source)) })
		mustExec(t, db, "CREATE TABLE "+q(source)+" ("+q("owner")+" VARCHAR(100) NOT NULL, "+q("name")+" VARCHAR(100) NOT NULL, "+q("checksum")+" VARCHAR(100) NOT NULL, "+q("applied_at")+" VARCHAR(40) NOT NULL)")
		mustExec(t, db, "INSERT INTO "+q(source)+" VALUES ('acme/old', '0001_old', 'abc', '2026-11-01T10:00:00Z')")
		calls := 0
		cfg := autoConfig(e, "so")
		cfg.Legacy = []migrate.LegacyLedger{{Table: source, Owner: "acme/old", Translate: func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
			calls++
			r.Name = fmt.Sprintf("%s_%d", r.Name, calls)
			return r, nil
		}}}
		res, err := migrate.Auto(ctx, db, cfg, migrate.Contribution{Owner: "acme/old", Generation: 1})
		if err != nil || len(res.Adopted) != 1 {
			t.Fatalf("Auto adopted %+v: %v", res.Adopted, err)
		}
	})
}
