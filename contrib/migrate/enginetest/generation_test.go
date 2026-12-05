package enginetest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Generations on real databases: the state row an owner reaches is written
// after its last change, at the next seq, with its generation, its encoding
// and the encoding's d1 checksum; and the rows each engine reads back, hand
// written as a newer release would leave them, are judged as the rule says.

// gnWidgets is the owner's table as its definition declares it at
// generation 2: widgets with the note column the setup's change adds.
func gnWidgets(d render.Dialect, gen int) migrate.Contribution {
	t := sqlb.Table{Name: "gn_widgets"}
	create := ddl.NewCreateTable(d, t).Column(ddl.Column(sqlb.Col[*int64](t, "id")), ddl.Column(sqlb.Col[*string](t, "note")))
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{create}}
}

// TestGenerations_StateRowIsWrittenLastAndJudged applies an owner's change
// and then its state, reads the state row back with SQL of its own, then
// records what a newer release would, an additive change and then a
// breaking one, and judges the owner at each generation under each policy
// from the rows the engine returns.
func TestGenerations_StateRowIsWrittenLastAndJudged(t *testing.T) {
	eachRunnerEngine(t, func(t *testing.T, d render.Dialect, db *sql.DB) {
		ctx := context.Background()
		s := newRunnerSetup(t, d, db, "gn", nil)
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		c := gnWidgets(d, 2)

		// The owner's change, then its state after it.
		if ok, err := s.ledger.ApplyTestChange(ctx, conn, migrate.Config{}, s.addColumn("note", 0, 1)); !ok || err != nil {
			t.Fatalf("the change: applied %v, %v", ok, err)
		}
		if ok, err := s.ledger.ApplyTestState(ctx, conn, migrate.Config{}, c, 0, 1); ok || err != nil {
			t.Fatalf("a state planned before the change: applied %v, %v; want a replan", ok, err)
		}
		if ok, err := s.ledger.ApplyTestState(ctx, conn, migrate.Config{}, c, 1, 2); !ok || err != nil {
			t.Fatalf("the state: applied %v, %v", ok, err)
		}
		if seq, count := s.at(t); seq != 2 || count != 3 {
			t.Fatalf("the ledger stands at (%d, %d), want (2, 3)", seq, count)
		}

		var name, kind, sum, state, detail string
		var seq, gen int64
		var effect sql.NullString
		q := "SELECT name, seq, kind, generation, checksum, state, effect, detail FROM " + s.ledgerTable() + " WHERE kind = 'state'"
		if err := db.QueryRow(q).Scan(&name, &seq, &kind, &gen, &sum, &state, &effect, &detail); err != nil {
			t.Fatal(err)
		}
		want, err := c.StateChecksum(d)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(state))
		if name != "state/2" || seq != 2 || gen != 2 || sum != want || sum != "d1:"+hex.EncodeToString(digest[:]) || effect.Valid || detail != "state: 1 tables" {
			t.Fatalf("the state row is %s %d %s gen %d %s effect %v detail %q; want state/2 2 state gen 2 %s, no effect", name, seq, kind, gen, sum, effect, detail, want)
		}
		head := fmt.Sprintf("sqlb-def 1\nengine %q\ntable \"gn_widgets\" column \"id\"", render.DialectName(d))
		if !strings.HasPrefix(state, head) || !strings.Contains(state, `column "note"`) {
			t.Fatalf("the state column holds\n%s\nwant the encoding of gn_widgets on %s", state, render.DialectName(d))
		}

		judge := func(gen int, p migrate.NewerPolicy) (migrate.OwnerBehind, bool, error) {
			t.Helper()
			return s.ledger.JudgeTestOwner(ctx, conn, gnWidgets(d, gen), p)
		}
		for _, g := range []int{2, 3} {
			if b, older, err := judge(g, migrate.NewerRefuse); older || err != nil || b.Owner != "" {
				t.Fatalf("generation %d against 2: older %v, %+v, %v", g, older, b, err)
			}
		}
		// Only additive rows after generation 1: the default starts behind,
		// NewerRefuse does not.
		if b, older, err := judge(1, migrate.NewerRefuseBreaking); !older || err != nil || b.Recorded != 2 || len(b.Breaking) != 0 {
			t.Fatalf("generation 1 after an additive change: older %v, %+v, %v", older, b, err)
		}
		if _, older, err := judge(1, migrate.NewerRefuse); !older || !errors.Is(err, migrate.ErrNewerDatabase) {
			t.Fatalf("generation 1 under NewerRefuse: older %v, %v", older, err)
		}

		// A newer release renames a column at generation 3 and stops before
		// its state row: its change's row alone records the generation.
		rename := `table "gn_widgets" column "note": rename to title`
		cols := []string{"owner", "name", "checksum", "applied_at", "seq", "kind", "generation", "effect", "detail"}
		quoted := make([]string, len(cols))
		for i, col := range cols {
			quoted[i] = d.QuoteIdent(col)
		}
		insert := fmt.Sprintf("INSERT INTO %s (%s) VALUES ('acme/widgets', 'change/3', 'x', '2026-12-04T00:00:00Z', 3, 'change', 3, 'breaking', '%s')",
			s.ledgerTable(), strings.Join(quoted, ", "), strings.ReplaceAll(rename, "'", "''"))
		if _, err := db.Exec(insert); err != nil {
			t.Fatal(err)
		}
		applied, err := s.ledger.AppliedDB(ctx, db)
		if err != nil || len(applied) != 4 || applied[3].Detail != rename || applied[1].Detail != `table "gn_widgets" column "note": add column` || applied[0].Detail != "" {
			t.Fatalf("the ledger's own reader: %+v, %v", applied, err)
		}
		if _, older, err := judge(3, migrate.NewerRefuseBreaking); older || err != nil {
			t.Fatalf("generation 3, the database's: older %v, %v", older, err)
		}
		_, older, err := judge(2, migrate.NewerRefuseBreaking)
		if !older || !errors.Is(err, migrate.ErrNewerDatabase) || !strings.Contains(err.Error(), "change/3 "+rename+" (breaking)") || !strings.Contains(err.Error(), "the database has generation 3") {
			t.Fatalf("generation 2 after a breaking change: older %v, %v", older, err)
		}
		b, older, err := judge(2, migrate.NewerAllow)
		if !older || err != nil || b.Generation != 2 || b.Recorded != 3 || len(b.Breaking) != 1 || b.Breaking[0].Detail != rename || b.Breaking[0].Seq != 3 {
			t.Fatalf("generation 2 under NewerAllow: older %v, %+v, %v", older, b, err)
		}
	})
}
