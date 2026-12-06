package migrate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
)

// Statements and steps, judged without a database: which scripts a run's
// engine renders, how a Write is written, and what a plan makes of the
// ledger's rows: a Once that ran is left alone and a changed one reported, an
// OnChange whose text changed runs again over its one row, a step runs once
// per version.

// built is a Builder whose statements are given.
type built ddl.Script

func (b built) Build() (ddl.Script, error) { return ddl.Script(b), nil }

// failingBuilder is a Builder that cannot build.
type failingBuilder struct{}

func (failingBuilder) Build() (ddl.Script, error) { return nil, errBoom }

// sqlText is a Builder of one transactional statement.
func sqlText(s string) built { return built{{SQL: s, Transactional: true}} }

// noStep is a Go step that does nothing.
func noStep(context.Context, sqlb.DBTX) error { return nil }

// The columns a backfill writes.
var (
	widgetsID    = sqlb.Col[int64](widgetsT, "id")
	widgetsTitle = sqlb.Col[string](widgetsT, "title")
)

// backfillTitles is a Write: the untitled widgets named, none on a fresh
// database.
func backfillTitles() EngineScript {
	return Write(sqlb.NewUpdate(postgres.Dialect{}).Table(widgetsT).Set(sqlb.Set(widgetsTitle, "it's untitled")).Where(sqlb.IsNull(widgetsTitle)))
}

func TestStatement_RendersTheScriptsForTheRunsEngine(t *testing.T) {
	s := Once("seed",
		Postgres(sqlText("PG ONE")),
		SQLite(sqlText("LITE ONE")),
		Portable(sqlText("EVERY")),
		Raw(EngineMySQL, "MY RAW"),
		Postgres(built{{SQL: "PG CONCURRENT"}}),
	)
	for _, c := range []struct {
		d    render.Dialect
		want []string
	}{
		{postgres.Dialect{}, []string{"PG ONE", "EVERY", "PG CONCURRENT"}},
		{sqlite.Dialect{}, []string{"LITE ONE", "EVERY"}},
		{mysql.Dialect{}, []string{"EVERY", "MY RAW"}},
	} {
		script, rows, err := s.render(c.d)
		if err != nil {
			t.Fatal(err)
		}
		if got := script.SQL(); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", render.DialectName(c.d), got, c.want)
		}
		if rows {
			t.Errorf("%s: a statement of DDL scripts reads as only writing rows", render.DialectName(c.d))
		}
	}
	// The flags a builder sets are kept, so a statement that cannot run in a
	// transaction runs alone.
	if script, _, _ := s.render(postgres.Dialect{}); script.Transactional() {
		t.Error("a non-transactional statement lost its flag")
	}
	if _, _, err := Once("bad", Postgres(failingBuilder{})).render(postgres.Dialect{}); !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "script 1") {
		t.Errorf("a failing builder: %v", err)
	}
}

func TestWrite_RendersInTheRunsDialectWithLiterals(t *testing.T) {
	for _, c := range []struct {
		d    render.Dialect
		want string
	}{
		{postgres.Dialect{}, `UPDATE "widgets" SET "title" = 'it''s untitled' WHERE ("widgets"."title" IS NULL)`},
		{mysql.Dialect{}, "UPDATE `widgets` SET `title` = 'it''s untitled' WHERE (`widgets`.`title` IS NULL)"},
	} {
		script, rows, err := Once("backfill", backfillTitles()).render(c.d)
		if err != nil {
			t.Fatal(err)
		}
		if len(script) != 1 || script[0].SQL != c.want || !script[0].Transactional {
			t.Errorf("%s: %+v, want %q", render.DialectName(c.d), script, c.want)
		}
		if !rows {
			t.Errorf("%s: a Write statement does not read as only writing rows", render.DialectName(c.d))
		}
	}
	// A value the dialect cannot write as a literal stops the render, rather
	// than being bound to a placeholder no ledger text would show.
	odd := sqlb.Col[chan int](widgetsT, "odd")
	if _, _, err := Once("odd", Write(sqlb.NewUpdate(postgres.Dialect{}).Table(widgetsT).Set(sqlb.Set(odd, make(chan int))).Where(sqlb.Eq(widgetsID, int64(1))))).render(postgres.Dialect{}); err == nil {
		t.Error("a value with no literal rendered")
	}
}

func TestEngineScript_ZeroWhereNothingIsGiven(t *testing.T) {
	var nilUpdate *sqlb.FilteredUpdate[postgres.Dialect]
	for name, s := range map[string]EngineScript{
		"Postgres(nil)": Postgres(nil), "Portable(nil)": Portable(nil), "Write(nil)": Write(nil),
		"Write(typed nil)": Write(nilUpdate), "Raw empty": Raw(EnginePostgres, ""),
	} {
		if s.build != nil || s.every {
			t.Errorf("%s made a script that runs", name)
		}
	}
}

// ledgerRows is the rows a plan reads for the owner acme/widgets.
func ledgerRows(rows ...AppliedMigration) []AppliedMigration {
	for i := range rows {
		rows[i].Owner = "acme/widgets"
	}
	return rows
}

// ownerWith is acme/widgets at generation 2 with ss, rendered for Postgres as
// validation renders them.
func ownerWith(t *testing.T, ss ...Statement) owned {
	t.Helper()
	cs, err := validateContributions(pgRun, []Contribution{{Owner: "acme/widgets", Generation: 2, Engines: []Engine{EnginePostgres}, Statements: ss}})
	if err != nil {
		t.Fatal(err)
	}
	return cs[0]
}

func TestStatementChanges_RunWhatTheLedgerDoesNotRecord(t *testing.T) {
	once := Once("backfill", Postgres(sqlText("UPDATE ONE")))
	onChange := OnChange("totals_view", Postgres(sqlText("CREATE OR REPLACE VIEW V2")))
	step := Step("index_labels", 2, noStep)
	o := ownerWith(t, once, onChange, step)
	sumOnce, sumView := Checksum(ddl.Script(sqlText("UPDATE ONE"))), Checksum(ddl.Script(sqlText("CREATE OR REPLACE VIEW V2")))

	// Nothing recorded: all three run, in the order written, after nothing.
	changes, changed, findings := statementChanges(o, nil, nil, nil, nil)
	if len(changed)+len(findings) > 0 {
		t.Fatalf("a fresh ledger reported %v %v", changed, findings)
	}
	var got []string
	for _, c := range changes {
		got = append(got, string(c.kind)+" "+c.rowDetail())
	}
	want := []string{
		`statement statement "backfill": run once`,
		`statement statement "totals_view": run on change, not run before`,
		`step step "index_labels": Go step, version 2`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("changes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if c := changes[2]; c.version != 2 || c.step == nil || !c.rows || c.generation != 2 || c.replaces {
		t.Errorf("the step's change: %+v", c)
	}

	// Each recorded as it is now: nothing runs.
	now := ledgerRows(
		AppliedMigration{Name: "statement/backfill", Kind: RowStatement, Checksum: sumOnce},
		AppliedMigration{Name: "statement/totals_view", Kind: RowStatement, Checksum: sumView},
		AppliedMigration{Name: "step/index_labels/2", Kind: RowStep, Checksum: "2"},
	)
	if changes, changed, findings := statementChanges(o, now, nil, nil, nil); len(changes)+len(changed)+len(findings) > 0 {
		t.Fatalf("an up-to-date ledger planned %v %v %v", changes, changed, findings)
	}

	// Each recorded with an older text or version: the Once is reported and
	// left, the OnChange runs again over its row, the step's new version runs.
	old := ledgerRows(
		AppliedMigration{Name: "statement/backfill", Kind: RowStatement, Checksum: "old"},
		AppliedMigration{Name: "statement/totals_view", Kind: RowStatement, Checksum: "old"},
		AppliedMigration{Name: "step/index_labels/1", Kind: RowStep, Checksum: "1"},
	)
	changes, changed, findings = statementChanges(o, old, nil, nil, nil)
	if !slices.Equal(changed, []string{"statement/backfill"}) || len(findings) != 1 || findings[0].Refused ||
		findings[0].Object != `statement "backfill"` || !strings.Contains(findings[0].Message, "give it a new name") {
		t.Errorf("the changed Once: %v %+v", changed, findings)
	}
	if len(changes) != 2 || !changes[0].replaces || changes[0].name != "totals_view" || changes[0].detail != "run on change, its text changed since it ran" ||
		changes[1].replaces || changes[1].kind != RowStep {
		t.Errorf("the changes: %+v", changes)
	}

	// A row of another kind under the same name is not the statement's.
	if changes, _, _ := statementChanges(o, ledgerRows(AppliedMigration{Name: "statement/backfill", Kind: RowBaseline, Checksum: sumOnce}), nil, nil, nil); len(changes) != 3 {
		t.Errorf("a baseline row was read as the statement's: %d changes", len(changes))
	}
}

func TestFingerprint_ARowRunAgainKeepsTheCount(t *testing.T) {
	f := fingerprint{seq: 7, count: 9}
	if got := f.after(change{}); got != (fingerprint{seq: 8, count: 10}) {
		t.Errorf("a new row: %+v", got)
	}
	if got := f.after(change{replaces: true}); got != (fingerprint{seq: 8, count: 9}) {
		t.Errorf("a row run again: %+v", got)
	}
}
