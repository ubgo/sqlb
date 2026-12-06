package migrate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
)

// A Once statement MySQL runs alone, its ledger row written after it, runs
// again when a process dies between the two, so validation requires its
// author to mark it Idempotent. The rule reads which scripts apply to MySQL,
// never their text, so each case below gives the same answer on all three
// engines: a library tested on Postgres or SQLite finds out there.

// everyRun is a run on each engine.
var everyRun = []render.Dialect{postgres.Dialect{}, sqlite.Dialect{}, mysql.Dialect{}}

// guardedIndex is a MySQL CREATE INDEX with the SkipIf guard its IfNotExists
// writes: repeatable, and still refused unmarked, since nothing but MySQL's
// rendering shows the guard.
var guardedIndex = built{{SQL: "CREATE INDEX `orders_by_day` ON `orders` (`id`)", Transactional: true, SkipIf: "SELECT 1 FROM information_schema.statistics WHERE index_name = 'orders_by_day'"}}

func TestValidateContributions_AOnceMySQLRunsAloneMustBeIdempotent(t *testing.T) {
	every := []Engine{EnginePostgres, EngineSQLite, EngineMySQL}
	for _, c := range []struct {
		name    string
		engines []Engine
		s       Statement
		// refused is the script number the refusal names; zero for accepted.
		refused int
	}{
		{name: "a Write changes rows, which MySQL commits with its row", s: Once("fill", backfillTitles())},
		{name: "two Writes", s: Once("fill", backfillTitles(), backfillTitles())},
		{name: "marked idempotent", s: Once("seed", Portable(sqlText("CREATE TABLE IF NOT EXISTS"))).Idempotent()},
		{name: "marked idempotent before DoneBy", engines: every, s: Once("seed", Portable(sqlText("UPDATE"))).Idempotent().DoneBy("0001_seed")},
		{name: "marked idempotent after DoneBy", engines: every, s: Once("seed", Portable(sqlText("UPDATE"))).DoneBy("0001_seed").Idempotent()},
		{name: "DDL with no script for MySQL, on an owner off MySQL", engines: []Engine{EnginePostgres, EngineSQLite}, s: Once("seed", Portable(sqlText("CREATE INDEX")))},
		{name: "a Raw script for another engine only", engines: every, s: Once("seed", Raw(EnginePostgres, "CREATE INDEX"), Raw(EngineSQLite, "CREATE INDEX"), backfillTitles())},
		{name: "Portable DDL", s: Once("seed", Portable(sqlText("CREATE INDEX"))), refused: 1},
		{name: "Portable DDL, the owner listing MySQL", engines: every, s: Once("seed", Portable(sqlText("CREATE INDEX"))), refused: 1},
		{name: "a MySQL Raw insert after a Write", s: Once("seed", backfillTitles(), Raw(EngineMySQL, "INSERT INTO orders VALUES (1)")), refused: 2},
		{name: "a MySQL builder's guarded index", s: Once("seed", Postgres(sqlText("CREATE INDEX IF NOT EXISTS")), SQLite(sqlText("CREATE INDEX IF NOT EXISTS")), MySQL(guardedIndex)), refused: 3},
	} {
		for _, d := range everyRun {
			engine := render.DialectName(d)
			if len(c.engines) > 0 && !onEngine(c.engines, engine) {
				continue
			}
			t.Run(c.name+"/"+engine, func(t *testing.T) {
				owner := Contribution{Owner: "acme/orders", Generation: 1, Engines: c.engines, Migrations: []Migration{{Name: "0001_seed"}}, Statements: []Statement{c.s}}
				_, err := validateContributions(Config{Dialect: d}, []Contribution{owner})
				got := refusals(err)
				if c.refused == 0 {
					if err != nil {
						t.Fatalf("refused: %v", err)
					}
					return
				}
				if len(got) != 1 || got[0].rule != "idempotent" || got[0].object != `statement "seed"` {
					t.Fatalf("refusals %v, want one by the idempotent rule naming the statement", got)
				}
				for _, want := range []string{fmt.Sprintf("script %d runs", c.refused) + " outside the change's transaction", "mark it Idempotent()", "Write"} {
					if !strings.Contains(got[0].reason, want) {
						t.Errorf("the reason %q does not say %q", got[0].reason, want)
					}
				}
			})
		}
	}
}

// onEngine reports whether es lists engine.
func onEngine(es []Engine, engine string) bool {
	for _, e := range es {
		if string(e) == engine {
			return true
		}
	}
	return false
}

func TestIdempotent_DerivesAndLeavesTheStateAlone(t *testing.T) {
	base := Once("seed", Portable(sqlText("CREATE INDEX")))
	marked := base.Idempotent()
	if base.idempotent || !marked.idempotent {
		t.Fatalf("Idempotent wrote to its receiver, or did not mark the result: base %v, marked %v", base.idempotent, marked.idempotent)
	}
	if stateWith(t, marked) != stateWith(t, base) {
		t.Error("Idempotent moved the owner's state; it decides nothing about whether the statement runs")
	}
	plan := func(s Statement) []change {
		st, rows, err := s.render(mysql.Dialect{})
		if err != nil {
			t.Fatal(err)
		}
		cs, _, _ := statementChanges(owned{c: Contribution{Owner: "acme/orders"}, statements: []ownedStatement{{s: s, script: st, rows: rows}}}, nil, nil, nil, nil)
		return cs
	}
	a, b := plan(base), plan(marked)
	if len(a) != 1 || len(b) != 1 || a[0].rows || b[0].rows || Checksum(a[0].script) != Checksum(b[0].script) {
		t.Errorf("Idempotent changed how the statement runs on MySQL: %+v and %+v", a, b)
	}
}
