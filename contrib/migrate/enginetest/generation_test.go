package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
)

// Generations on real databases, two releases on one database as a rolling
// deploy or a rollback has them: the newer release adds a column, and the
// older one starts beside it without moving the schema back.

// TestAuto_AnOlderReleaseChangesNothing runs generation 2 of widgets, which
// adds color, and reads its state row back with SQL of its own. Then
// generation 1, the release before, starts: it changes nothing, writes no
// row, is reported as older with the column it does not declare, and under
// NewerRefuse it refuses. A newer release's breaking change, written by hand
// as its row would be, then makes the older release refuse by default,
// naming the change, and start under NewerAllow with the change reported.
func TestAuto_AnOlderReleaseChangesNothing(t *testing.T) {
	eachAutoEngine(t, "gn", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, "gn")
		if _, err := migrate.Auto(ctx, db, cfg, widgetsAt(e, "gn", 1)); err != nil {
			t.Fatal(err)
		}
		newer := widgetsAt(e, "gn", 2, colorColumn("gn"))
		if res, err := migrate.Auto(ctx, db, cfg, newer); err != nil || len(res.Applied) != 1 {
			t.Fatalf("generation 2: applied\n%s%v", res.Applied.Text(), err)
		}
		name, gen, sum, state := stateRow(t, e, db, "gn", "acme/widgets")
		want, err := newer.StateChecksum(e.d)
		if err != nil {
			t.Fatal(err)
		}
		if name != "state/4" || gen != 2 || sum != want || !strings.HasPrefix(state, fmt.Sprintf("sqlb-def 1\nengine %q\n", e.name)) || !strings.Contains(state, `column "color"`) {
			t.Fatalf("the state row is %s generation %d checksum %s, want state/4 generation 2 %s holding color:\n%s", name, gen, sum, want, state)
		}
		rows := ledgerRows(t, e, db, "gn")

		older := widgetsAt(e, "gn", 1)
		res, err := migrate.Auto(ctx, db, cfg, older)
		if err != nil || len(res.Applied) != 0 {
			t.Fatalf("generation 1 after generation 2: applied\n%s%v", res.Applied.Text(), err)
		}
		if len(res.Older) != 1 || res.Older[0].Owner != "acme/widgets" || res.Older[0].Generation != 1 || res.Older[0].Recorded != 2 || len(res.Older[0].Breaking) != 0 {
			t.Fatalf("older: %+v", res.Older)
		}
		if len(res.Findings) != 1 || res.Findings[0].Object != `table "gn_widgets" column "color"` || res.Findings[0].Refused ||
			!strings.Contains(res.Findings[0].Message, "this release has generation 1 and the database 2") {
			t.Fatalf("findings: %v", res.Findings)
		}
		if got := ledgerRows(t, e, db, "gn"); !slices.Equal(got, rows) {
			t.Fatalf("the older release wrote rows:\n  %s", strings.Join(got, "\n  "))
		}
		if columnShape(t, e, db, "gn_widgets", "color") != "nullable none" {
			t.Fatal("the older release changed the column")
		}
		if err := migrate.Check(ctx, db, cfg, older); err != nil {
			t.Errorf("Check of the older release: %v", err)
		}
		refuse := cfg
		refuse.Newer = migrate.NewerRefuse
		if _, err := migrate.Auto(ctx, db, refuse, older); !errors.Is(err, migrate.ErrNewerDatabase) {
			t.Fatalf("generation 1 under NewerRefuse: %v", err)
		}

		// A newer release renamed a column at generation 3 and stopped
		// before its state row: its change's row alone records it.
		rename := `table "gn_widgets" column "note": rename to title`
		q := func(c string) string { return e.d.QuoteIdent(c) }
		insert := fmt.Sprintf("INSERT INTO %s (%s, %s, %s, %s, %s, %s, %s, %s, %s) VALUES ('acme/widgets', 'change/5', 'x', '2026-12-05T09:00:00Z', 5, 'change', 3, 'breaking', '%s')",
			q("gn_ledger"), q("owner"), q("name"), q("checksum"), q("applied_at"), q("seq"), q("kind"), q("generation"), q("effect"), q("detail"), rename)
		if _, err := db.Exec(insert); err != nil {
			t.Fatal(err)
		}
		_, err = migrate.Auto(ctx, db, cfg, newer)
		if !errors.Is(err, migrate.ErrNewerDatabase) || !strings.Contains(err.Error(), "change/5 "+rename+" (breaking)") || !strings.Contains(err.Error(), "the database has generation 3") {
			t.Fatalf("generation 2 after a breaking change: %v", err)
		}
		st, err := migrate.Inspect(ctx, db, cfg, newer)
		if err != nil || !st[0].Newer || st[0].Recorded != 3 || len(st[0].Breaking) != 1 || !errors.Is(st[0].Refusal, migrate.ErrNewerDatabase) {
			t.Fatalf("Inspect after a breaking change: %+v, %v", st, err)
		}
		allow := cfg
		allow.Newer = migrate.NewerAllow
		res, err = migrate.Auto(ctx, db, allow, newer)
		if err != nil || len(res.Applied) != 0 || len(res.Older) != 1 || len(res.Older[0].Breaking) != 1 || res.Older[0].Breaking[0].Detail != rename {
			t.Fatalf("generation 2 under NewerAllow: %+v, %v", res, err)
		}
		if got := ledgerRows(t, e, db, "gn"); len(got) != len(rows)+1 {
			t.Fatalf("an older release under NewerAllow wrote rows:\n  %s", strings.Join(got, "\n  "))
		}
	})
}
