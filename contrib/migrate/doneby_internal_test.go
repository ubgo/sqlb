package migrate

import (
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
)

// Once(...).DoneBy, judged without a database: the work a numbered migration
// did, moved into a statement when its module switched, is recorded without
// running where the ledger records that migration, run where the ledger
// records none of the owner's numbered migrations, and refused where it
// records others but not that one. The statement is deliberately not
// idempotent (prices to cents), which is why running it twice is the
// failure every case guards against.

// centsOnce is the statement a module moved out of its migration
// 0006_prices_in_cents.
func centsOnce() Statement {
	return Once("prices_in_cents", Postgres(sqlText("UPDATE widgets SET price = price * 100")))
}

func TestDoneBy_DerivesAndLeavesTheReceiver(t *testing.T) {
	// Three names one at a time, so a DoneBy that appended to its receiver's
	// slice would leave spare capacity for two derivations to share.
	base := centsOnce().DoneBy("0004_widgets_deleted_at").DoneBy("0005_orders_status").DoneBy("0006_prices_in_cents")
	before := slices.Clone(base.doneBy)
	one := base.DoneBy("0007_more")
	two := base.DoneBy("0008_other")
	if !slices.Equal(base.doneBy, before) {
		t.Errorf("DoneBy wrote to its receiver: %v", base.doneBy)
	}
	if !slices.Equal(one.doneBy, append(slices.Clone(before), "0007_more")) || !slices.Equal(two.doneBy, append(slices.Clone(before), "0008_other")) {
		t.Errorf("two statements derived from one share their names: %v %v", one.doneBy, two.doneBy)
	}
	if centsOnce().doneBy != nil {
		t.Error("a Once without DoneBy names a migration")
	}
}

func TestStatementChanges_DoneBy(t *testing.T) {
	owners, err := validateContributions(Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets"}}},
		[]Contribution{{Owner: "acme/widgets", Generation: 2, Engines: []Engine{EnginePostgres}, Statements: []Statement{centsOnce().DoneBy("0005_orders_status", "0006_prices_in_cents")}}})
	if err != nil {
		t.Fatal(err)
	}
	o := owners[0]
	text := ddl.Script(sqlText("UPDATE widgets SET price = price * 100"))
	numbered := func(names ...string) map[string]AppliedMigration {
		out := map[string]AppliedMigration{}
		for _, n := range names {
			out[n] = AppliedMigration{Owner: "acme/widgets", Name: n, Kind: RowBaseline}
		}
		return out
	}
	for name, c := range map[string]struct {
		numbered map[string]AppliedMigration
		planned  []change
		// doneBy is the migration the change is done by; empty when the
		// statement runs.
		doneBy string
	}{
		"the ledger records the migration":         {numbered("0001_widgets", "0006_prices_in_cents"), nil, "0006_prices_in_cents"},
		"the plan runs the migration before it":    {numbered("0001_widgets"), []change{{kind: RowMigration, name: "0006_prices_in_cents"}}, "0006_prices_in_cents"},
		"the first name the ledger records counts": {numbered("0005_orders_status", "0006_prices_in_cents"), nil, "0005_orders_status"},
		"no numbered migration: a fresh database":  {nil, nil, ""},
	} {
		changes, changed, findings := statementChanges(o, nil, c.numbered, c.planned, nil)
		if len(changes) != 1 || len(changed)+len(findings) > 0 {
			t.Fatalf("%s: %+v %v %v", name, changes, changed, findings)
		}
		got := changes[0]
		if c.doneBy == "" {
			if got.rowDetail() != `statement "prices_in_cents": run once` || !slices.Equal(got.script, text) || got.doneBy != "" {
				t.Errorf("%s: the statement would not run: %+v", name, got)
			}
			continue
		}
		if want := `statement "prices_in_cents": done by migration "` + c.doneBy + `", recorded without running`; got.rowDetail() != want {
			t.Errorf("%s: %s, want %s", name, got.rowDetail(), want)
		}
		if len(got.script) != 0 || got.doneBy != c.doneBy || !slices.Equal(got.text, text) || !got.rows || got.kind != RowStatement || got.name != "prices_in_cents" {
			t.Errorf("%s: the change would run or would not record the statement: %+v", name, got)
		}
		if export := got.export(); len(export.Script) != 0 || len(Changes{export}.SQL()) != 0 {
			t.Errorf("%s: the plan prints SQL that does not run: %v", name, Changes{export}.SQL())
		}
	}

	// Numbered history without the names: a misspelt name, or a database
	// older than the migration. Refused, naming the statement and the names.
	changes, _, findings := statementChanges(o, nil, numbered("0001_widgets", "0002_widgets_sku"), nil, nil)
	if len(changes) != 0 || len(findings) != 1 || !findings[0].Refused || findings[0].Object != `statement "prices_in_cents"` ||
		!strings.Contains(findings[0].Message, `done by "0005_orders_status" or "0006_prices_in_cents", which the ledger does not record`) {
		t.Fatalf("a name the history lacks: %+v %+v", changes, findings)
	}

	// The statement's own row decides first: once recorded, DoneBy is not
	// asked again, whatever the history holds.
	ran := ledgerRows(AppliedMigration{Name: "statement/prices_in_cents", Kind: RowStatement, Checksum: Checksum(text)})
	if changes, changed, findings := statementChanges(o, ran, numbered("0001_widgets"), nil, nil); len(changes)+len(changed)+len(findings) > 0 {
		t.Errorf("a recorded statement was judged again: %+v %v %v", changes, changed, findings)
	}
}

func TestValidateContributions_DoneByNamesWhatTheOwnerHad(t *testing.T) {
	listed := Contribution{
		Owner: "acme/widgets", Generation: 1, Engines: []Engine{EnginePostgres},
		Migrations: []Migration{{Name: "0006_prices_in_cents", Script: ddl.Script(sqlText("UPDATE"))}},
		Statements: []Statement{centsOnce().DoneBy("0006_prices_in_cents")},
	}
	if _, err := validateContributions(pgRun, []Contribution{listed}); err != nil {
		t.Errorf("a migration the owner lists: %v", err)
	}
	legacy := Contribution{Owner: "acme/widgets", Generation: 1, Engines: []Engine{EnginePostgres}, Statements: []Statement{centsOnce().DoneBy("0006_prices_in_cents")}}
	cfg := Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets"}}}
	if _, err := validateContributions(cfg, []Contribution{legacy}); err != nil {
		t.Errorf("an owner with an old ledger: %v", err)
	}
}

func TestCanonicalEncoding_DoneByIsWhatDecidesARun(t *testing.T) {
	// ownerState encodes without validating, so DoneBy needs no old ledger
	// here.
	plain := stateWith(t, centsOnce())
	got := stateWith(t, centsOnce().DoneBy("0006_prices_in_cents", "0005_orders_status"))
	want := plain + `statement "prices_in_cents" done_by ["0005_orders_status" "0006_prices_in_cents"]` + "\n"
	if got != want {
		t.Fatalf("encoding:\n%s\nwant:\n%s", got, want)
	}
	if stateWith(t, centsOnce().DoneBy("0005_orders_status").DoneBy("0006_prices_in_cents")) != got {
		t.Error("the order DoneBy names its migrations in moved the state")
	}
	if !strings.HasSuffix(plain, `statement "prices_in_cents" once true`+"\n") {
		t.Errorf("a Once without DoneBy wrote more than its once line:\n%s", plain)
	}
	if _, err := parseState(got); err != nil {
		t.Errorf("a state with done_by does not read back: %v", err)
	}
}
