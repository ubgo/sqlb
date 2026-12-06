package migrate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/pg"
)

// LegacyLedger.Known and Statement.IsMigration, judged without a database.
// Known is the numbered migrations a switched release knows its old ledger
// may hold: adoption turns only those into baseline rows, after checking
// each one's checksum, and leaves any other row to be reported as a
// migration a newer release ran. IsMigration is the author stating that a
// Once statement is one migration's work, so it runs on a database provably
// older than that migration instead of being refused there.

// knownScript is a numbered migration's script in these tests.
func knownScript(sql string) ddl.Script { return ddl.Script{{SQL: sql, Transactional: true}} }

// shopKnown is the shop's numbered migrations as a switched release lists
// them in Known.
var shopKnown = []Migration{
	{Name: "0001_widgets", Script: knownScript("CREATE TABLE widgets (id bigint)")},
	{Name: "0002_orders", Script: knownScript("CREATE TABLE orders (id bigint)")},
}

func TestLegacyLedger_KnownIsValidatedBeforeAnyRead(t *testing.T) {
	ctx := context.Background()
	db := (&faultDB{}).open()
	one := []Migration{{Name: "0001_widgets", Script: knownScript("A")}}
	for _, c := range []struct {
		name   string
		legacy []LegacyLedger
		says   string
	}{
		{"a migration with no name", []LegacyLedger{{Owner: "acme/shop", Known: []Migration{{Script: knownScript("A")}}}}, "with no name or no script"},
		{"a migration with no script", []LegacyLedger{{Owner: "acme/shop", Known: []Migration{{Name: "0001_widgets"}}}}, "with no name or no script"},
		{"another owner's migration", []LegacyLedger{{Owner: "acme/shop", Known: []Migration{{Owner: "acme/other", Name: "0001_widgets", Script: knownScript("A")}}}}, "a migration of another owner"},
		{"a name listed twice", []LegacyLedger{{Owner: "acme/shop", Known: append(slices.Clone(one), one...)}}, `Known lists migration "0001_widgets" twice`},
		{"one entry gives Known and another not", []LegacyLedger{{Owner: "acme/shop", Known: one}, {Owner: "acme/shop", Table: "shop_migrations"}}, "one entry of Config.Legacy gives Known and another does not"},
		{"one name with two scripts", []LegacyLedger{{Owner: "acme/shop", Known: one}, {Owner: "acme/shop", Table: "shop_migrations", Known: []Migration{{Name: "0001_widgets", Script: knownScript("B")}}}}, "with different scripts"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := AdoptLedger(ctx, db, Config{Dialect: pg.Dialect{}, Legacy: c.legacy})
			if !errors.Is(err, errBadLegacyLedger) || errors.Is(err, errUnexpected) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("AdoptLedger: %v, want errBadLegacyLedger saying %q", err, c.says)
			}
			_, err = PlanDB(ctx, db, Config{Dialect: pg.Dialect{}, Legacy: c.legacy}, Contribution{Owner: "acme/shop", Generation: 1})
			if !errors.Is(err, errBadLegacyLedger) || errors.Is(err, errUnexpected) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("PlanDB: %v, want errBadLegacyLedger saying %q", err, c.says)
			}
		})
	}
	// The same Known on two entries of one owner, and a Migration naming its
	// owner, are accepted.
	same := []LegacyLedger{{Owner: "acme/shop", Known: one}, {Owner: "acme/shop", Table: "shop_migrations", Known: []Migration{{Owner: "acme/shop", Name: "0001_widgets", Script: knownScript("A")}}}}
	if err := validLegacyLedgers(same, Ledger{dialect: pg.Dialect{}, table: sqlb.Table{Name: DefaultLedgerTable}}); err != nil {
		t.Errorf("one Known on two entries: %v", err)
	}
}

func TestAdoption_KnownAdoptsOnlyWhatItNames(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 11, d, 10, 0, 0, 0, time.UTC) }
	sum := func(i int) string { return Checksum(shopKnown[i].Script) }
	rows := []AppliedMigration{
		{Owner: "acme/shop", Name: "0001_widgets", Checksum: sum(0), AppliedAt: day(1), Kind: RowMigration},
		{Owner: "acme/shop", Name: "0002_orders", Checksum: sum(1), AppliedAt: day(2), Kind: RowMigration},
		{Owner: "acme/shop", Name: "0003_newer", Checksum: "n3", AppliedAt: day(3), Kind: RowMigration},
	}
	inPlace := legacySource{f: LegacyLedger{Owner: "acme/shop", Known: shopKnown}}

	t.Run("in place", func(t *testing.T) {
		got, newer, err := adoption(rows, []legacySource{inPlace})
		want := []AdoptedRow{
			{Owner: "acme/shop", Name: "0001_widgets", Checksum: sum(0), AppliedAt: day(1)},
			{Owner: "acme/shop", Name: "0002_orders", Checksum: sum(1), AppliedAt: day(2)},
		}
		// The row Known does not name stays a migration row of the ledger,
		// which the plan judges; it is not reported a second time here.
		if err != nil || !slices.Equal(got, want) || len(newer) != 0 {
			t.Errorf("in place: %+v %+v %v, want %+v", got, newer, err, want)
		}
		if got := asAdopted(rows, got); got[2].Kind != RowMigration {
			t.Errorf("the unknown row was adopted: %+v", got[2])
		}
		edited := slices.Clone(rows)
		edited[1].Checksum = "edited"
		got, _, err = adoption(edited, []legacySource{inPlace})
		if !errors.Is(err, ErrChecksumMismatch) || got != nil ||
			!strings.Contains(err.Error(), "acme/shop/0002_orders: the central ledger records checksum edited and LegacyLedger.Known's script has "+sum(1)) {
			t.Errorf("a changed checksum in place: %+v %v", got, err)
		}
		// Once adopted, a baseline row is not judged again, whatever Known
		// says now.
		adopted := slices.Clone(edited)
		adopted[1].Kind = RowBaseline
		if got, _, err := adoption(adopted, []legacySource{inPlace}); err != nil || len(got) != 1 || got[0].Name != "0001_widgets" {
			t.Errorf("an adopted row was judged again: %+v %v", got, err)
		}
	})

	t.Run("from a table", func(t *testing.T) {
		at := func(d int) string { return day(d).Format(time.RFC3339) }
		table := legacySource{f: LegacyLedger{Table: "shop_migrations", Owner: "acme/shop", Known: shopKnown}, rows: []LegacyRow{
			{Owner: "acme/shop", Name: "0003_newer", Checksum: "n3", AppliedAt: at(3)},
			{Owner: "acme/shop", Name: "0002_orders", Checksum: sum(1), AppliedAt: at(2)},
			{Owner: "acme/shop", Name: "0001_widgets", Checksum: sum(0), AppliedAt: at(1)},
		}}
		got, newer, err := adoption(nil, []legacySource{table, table})
		from := func(name, s string, d int) AdoptedRow {
			return AdoptedRow{Owner: "acme/shop", Name: name, Checksum: s, AppliedAt: day(d), From: "shop_migrations"}
		}
		want := []AdoptedRow{from("0001_widgets", sum(0), 1), from("0002_orders", sum(1), 2)}
		wantNewer := []AppliedMigration{{Owner: "acme/shop", Name: "0003_newer", Checksum: "n3", AppliedAt: day(3), Kind: RowMigration,
			Detail: "in shop_migrations, not adopted: LegacyLedger.Known does not list it"}}
		if err != nil || !slices.Equal(got, want) || !slices.Equal(newer, wantNewer) {
			t.Errorf("from a table, named twice:\n%+v\n%+v\n%v", got, newer, err)
		}
		edited := legacySource{f: table.f, rows: []LegacyRow{{Owner: "acme/shop", Name: "0001_widgets", Checksum: "edited", AppliedAt: at(1)}}}
		if got, _, err := adoption(nil, []legacySource{edited}); !errors.Is(err, ErrChecksumMismatch) || got != nil ||
			!strings.Contains(err.Error(), "shop_migrations records checksum edited") {
			t.Errorf("a changed checksum in a table: %+v %v", got, err)
		}
		// A row the central ledger holds was adopted before: neither
		// reported nor checked against Known again.
		held := []AppliedMigration{
			{Owner: "acme/shop", Name: "0003_newer", Checksum: "n3", AppliedAt: day(3), Kind: RowBaseline},
			{Owner: "acme/shop", Name: "0001_widgets", Checksum: "edited", AppliedAt: day(1), Kind: RowBaseline},
		}
		rest := legacySource{f: table.f, rows: append(slices.Clone(edited.rows), table.rows[:2]...)}
		if got, newer, err := adoption(held, []legacySource{rest}); err != nil || len(newer) != 0 || len(got) != 1 || got[0].Name != "0002_orders" {
			t.Errorf("rows adopted before: %+v %+v %v", got, newer, err)
		}
	})

	t.Run("without Known", func(t *testing.T) {
		got, newer, err := adoption(rows, []legacySource{{f: LegacyLedger{Owner: "acme/shop"}}})
		if err != nil || len(got) != 3 || len(newer) != 0 {
			t.Errorf("without Known every row is adopted, as before: %+v %+v %v", got, newer, err)
		}
	})
}

func TestIsMigration_DerivesAndLeavesTheReceiver(t *testing.T) {
	base := centsOnce().DoneBy("0005_orders_status")
	one := base.IsMigration("0006_prices_in_cents")
	two := base.IsMigration("0007_other")
	if base.migration != nil || !slices.Equal(one.migration, []string{"0006_prices_in_cents"}) || !slices.Equal(two.migration, []string{"0007_other"}) {
		t.Errorf("IsMigration wrote to its receiver or shared a slice: %v %v %v", base.migration, one.migration, two.migration)
	}
	if !slices.Equal(one.doneNames(), []string{"0005_orders_status", "0006_prices_in_cents"}) {
		t.Errorf("doneNames: %v", one.doneNames())
	}
	if got := centsOnce().DoneBy("0006_prices_in_cents").IsMigration("0006_prices_in_cents").doneNames(); !slices.Equal(got, []string{"0006_prices_in_cents"}) {
		t.Errorf("a name both name is counted twice: %v", got)
	}
}

func TestStatementChanges_IsMigration(t *testing.T) {
	text := ddl.Script(sqlText("UPDATE widgets SET price = price * 100"))
	numbered := func(names ...string) map[string]AppliedMigration {
		out := map[string]AppliedMigration{}
		for _, n := range names {
			out[n] = AppliedMigration{Owner: "acme/widgets", Name: n, Kind: RowBaseline}
		}
		return out
	}
	known := map[string]string{"0001_widgets": "c1", "0006_prices_in_cents": "c6", "0007_later": "c7"}
	const runs = `statement "prices_in_cents": run once: the work of migration "0006_prices_in_cents", which this database is older than`
	const done = `statement "prices_in_cents": done by migration "0006_prices_in_cents", recorded without running`
	for name, c := range map[string]struct {
		numbered map[string]AppliedMigration
		known    map[string]string
		detail   string
	}{
		"older, every recorded name sorts before it": {numbered("0001_widgets", "0005_orders_status"), nil, runs},
		"older, Known lists it":                      {numbered("0001_widgets", "0007_later"), known, runs},
		"the ledger records it":                      {numbered("0001_widgets", "0006_prices_in_cents", "0007_later"), nil, done},
		"a fresh database":                           {nil, nil, `statement "prices_in_cents": run once`},
	} {
		owners, err := validateContributions(Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets"}}},
			[]Contribution{{Owner: "acme/widgets", Generation: 2, Engines: []Engine{EnginePostgres}, Statements: []Statement{centsOnce().IsMigration("0006_prices_in_cents")}}})
		if err != nil {
			t.Fatal(err)
		}
		changes, changed, findings := statementChanges(owners[0], nil, c.numbered, nil, c.known)
		if len(changes) != 1 || len(changed)+len(findings) > 0 {
			t.Fatalf("%s: %+v %v %v", name, changes, changed, findings)
		}
		got := changes[0]
		if got.rowDetail() != c.detail {
			t.Errorf("%s: %s, want %s", name, got.rowDetail(), c.detail)
		}
		if runsIt := c.detail != done; runsIt != slices.Equal(got.script, text) || runsIt == (got.doneBy != "") {
			t.Errorf("%s: runs %v, but the change is %+v", name, runsIt, got)
		}
	}

	// A later name recorded without the migration, and no Known: a misspelt
	// name or names that do not sort. Refused, naming the later names.
	owners, err := validateContributions(Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets"}}},
		[]Contribution{{Owner: "acme/widgets", Generation: 2, Engines: []Engine{EnginePostgres}, Statements: []Statement{centsOnce().IsMigration("0006_price_in_cents")}}})
	if err != nil {
		t.Fatal(err)
	}
	changes, _, findings := statementChanges(owners[0], nil, numbered("0001_widgets", "0006_prices_in_cents", "0007_later"), nil, nil)
	if len(changes) != 0 || len(findings) != 1 || !findings[0].Refused ||
		!strings.Contains(findings[0].Message, `is the work of migration "0006_price_in_cents", which the ledger does not record for the owner, though it records "0006_prices_in_cents", "0007_later", which sorts after it`) {
		t.Fatalf("a later name recorded: %+v %+v", changes, findings)
	}
	// DoneBy alone still refuses an older database, and its refusal points
	// at IsMigration.
	plain, err := validateContributions(Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets"}}},
		[]Contribution{{Owner: "acme/widgets", Generation: 2, Engines: []Engine{EnginePostgres}, Statements: []Statement{centsOnce().DoneBy("0006_prices_in_cents")}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, findings := statementChanges(plain[0], nil, numbered("0001_widgets"), nil, nil); len(findings) != 1 || !findings[0].Refused || !strings.Contains(findings[0].Message, "mark the statement IsMigration") {
		t.Errorf("DoneBy alone on an older database: %+v", findings)
	}
}

func TestValidateContributions_NamesAgainstKnown(t *testing.T) {
	withKnown := Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets", Known: []Migration{
		{Name: "0006_prices_in_cents", Script: knownScript("UPDATE widgets SET price = price * 100")},
	}}}}
	contribution := func(ss ...Statement) []Contribution {
		return []Contribution{{Owner: "acme/widgets", Generation: 1, Engines: []Engine{EnginePostgres},
			Migrations: []Migration{{Name: "0007_listed", Script: knownScript("SELECT 1")}}, Statements: ss}}
	}
	for name, c := range map[string]struct {
		cfg  Config
		s    Statement
		says string
	}{
		"DoneBy, a name Known lists":               {withKnown, centsOnce().DoneBy("0006_prices_in_cents"), ""},
		"DoneBy, a name the owner lists":           {withKnown, centsOnce().DoneBy("0007_listed"), ""},
		"DoneBy, a name neither lists":             {withKnown, centsOnce().DoneBy("0006_price_in_cents"), `DoneBy names migration "0006_price_in_cents", which neither Contribution.Migrations nor the owner's LegacyLedger.Known lists`},
		"IsMigration, a name Known lists":          {withKnown, centsOnce().IsMigration("0006_prices_in_cents"), ""},
		"IsMigration, a name neither lists":        {withKnown, centsOnce().IsMigration("0006_price_in_cents"), `IsMigration names migration "0006_price_in_cents", which neither`},
		"IsMigration without Known, an old ledger": {Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets"}}}, centsOnce().IsMigration("0006_anything"), ""},
		"IsMigration with no old ledger":           {pgRun, centsOnce().IsMigration("0006_prices_in_cents"), `IsMigration names migration "0006_prices_in_cents", which the owner never had`},
		"IsMigration twice":                        {withKnown, centsOnce().IsMigration("0006_prices_in_cents").IsMigration("0007_listed"), `IsMigration names "0006_prices_in_cents" and "0007_listed": a statement is the work of one migration`},
		"IsMigration with no name":                 {withKnown, centsOnce().IsMigration(""), "IsMigration names a migration with no name"},
		"IsMigration on an OnChange":               {withKnown, OnChange("orders_fn", Postgres(sqlText("CREATE OR REPLACE VIEW v AS SELECT 1"))).IsMigration("0006_prices_in_cents"), "IsMigration is for a Once statement"},
		"IsMigration on a step":                    {withKnown, Step("fill", 1, func(context.Context, sqlb.DBTX) error { return nil }).IsMigration("0006_prices_in_cents"), "IsMigration is for a Once statement"},
	} {
		_, err := validateContributions(c.cfg, contribution(c.s))
		switch {
		case c.says == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.says != "" && (!errors.Is(err, errInvalidContribution) || !strings.Contains(err.Error(), c.says)):
			t.Errorf("%s: %v, want a refusal saying %q", name, err, c.says)
		}
	}
}

func TestCanonicalEncoding_IsMigrationIsWhatDecidesARun(t *testing.T) {
	plain := stateWith(t, centsOnce().DoneBy("0006_prices_in_cents"))
	got := stateWith(t, centsOnce().DoneBy("0006_prices_in_cents").IsMigration("0006_prices_in_cents"))
	if want := plain + `statement "prices_in_cents" is_migration ["0006_prices_in_cents"]` + "\n"; got != want {
		t.Fatalf("encoding:\n%s\nwant:\n%s", got, want)
	}
	if _, err := parseState(got); err != nil {
		t.Errorf("a state with is_migration does not read back: %v", err)
	}
}
