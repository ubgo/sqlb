package migrate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// AdoptLedger without a database: what it refuses before a connection is
// used, and how one row of a legacy ledger becomes a baseline row or is left
// out. The adoption itself runs on every engine in enginetest.

// TestAdoptLedger_RefusesBeforeReadingAnything gives every refusal a fault
// database that fails any statement with a sentinel no case may return, so a
// refusal that reached the database fails the case.
func TestAdoptLedger_RefusesBeforeReadingAnything(t *testing.T) {
	ctx := context.Background()
	db := (&faultDB{}).open()
	cfg := Config{Dialect: pg.Dialect{}}
	translate := func(r LegacyRow) (LegacyRow, error) { return r, nil }
	for _, c := range []struct {
		name string
		cfg  Config
		from LegacyLedger
		want error
		says string
	}{
		{"no owner", cfg, LegacyLedger{Table: "old_migrations"}, errBadLegacyLedger, `table "old_migrations" names no Owner`},
		{"a translator in place", cfg, LegacyLedger{Owner: "acme/widgets", Translate: translate}, errBadLegacyLedger, "Translate is for rows copied from another table"},
		{"the ledger as its own source", cfg, LegacyLedger{Table: DefaultLedgerTable, Owner: "acme/widgets"}, errBadLegacyLedger, "leave Table empty"},
		{"a ledger of its own as the source", Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Table: "acme_ledger"}}, LegacyLedger{Table: "acme_ledger", Owner: "acme/widgets"}, errBadLegacyLedger, `"acme_ledger" is the ledger itself`},
		{"an engine with no ledger", Config{Dialect: render.Dialect(nil)}, LegacyLedger{Owner: "acme/widgets"}, ErrNoLedgerDialect, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := AdoptLedger(ctx, db, c.cfg, c.from)
			if !errors.Is(err, c.want) || errors.Is(err, errUnexpected) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("AdoptLedger: %v, want %v saying %q", err, c.want, c.says)
			}
		})
	}
	if _, err := AdoptLedger(ctx, nil, cfg); !errors.Is(err, errNoDatabase) {
		t.Errorf("AdoptLedger with no database: %v", err)
	}
}

// TestLegacyLedger_Adoptable pins how a source row becomes a baseline row:
// as it is or through Translate, kept only for the LegacyLedger's owner, and
// refused when the central ledger could not hold it.
func TestLegacyLedger_Adoptable(t *testing.T) {
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	row := LegacyRow{Owner: "acme/widgets", Name: "0001_widgets", Checksum: "abc", AppliedAt: at.Format(time.RFC3339Nano)}
	plain := LegacyLedger{Table: "widgets_migrations", Owner: "acme/widgets"}

	got, ok, err := plain.adoptable(row)
	if err != nil || !ok || got != (AdoptedRow{Owner: "acme/widgets", Name: "0001_widgets", Checksum: "abc", AppliedAt: at, From: "widgets_migrations"}) {
		t.Errorf("a row taken as it is: %+v %v %v", got, ok, err)
	}
	other := row
	other.Owner = "acme/orders"
	if _, ok, err := plain.adoptable(other); ok || err != nil {
		t.Errorf("a row of another owner: adopted %v, %v", ok, err)
	}

	moved := plain
	moved.Translate = func(r LegacyRow) (LegacyRow, error) {
		when, err := time.Parse(time.DateTime, r.AppliedAt)
		return LegacyRow{Owner: "acme/widgets", Name: r.Name, Checksum: "d:" + r.Checksum, AppliedAt: when.Format(time.RFC3339)}, err
	}
	foreign := LegacyRow{Owner: "core", Name: "0001_widgets", Checksum: "old", AppliedAt: "2026-11-01 10:00:00"}
	if got, ok, err := moved.adoptable(foreign); err != nil || !ok || got.Owner != "acme/widgets" || got.Checksum != "d:old" || !got.AppliedAt.Equal(at) {
		t.Errorf("a translated row: %+v %v %v", got, ok, err)
	}

	errOld := errors.New("ran as another script")
	otherLayout := foreign
	otherLayout.Owner = "acme/widgets"
	refusing := plain
	refusing.Translate = func(LegacyRow) (LegacyRow, error) { return LegacyRow{}, errOld }
	for _, c := range []struct {
		name string
		f    LegacyLedger
		row  LegacyRow
		want error
		says string
	}{
		{"Translate refuses", refusing, row, errOld, "translating acme/widgets/0001_widgets"},
		{"another layout without Translate", plain, otherLayout, nil, `applied_at "2026-11-01 10:00:00" is not RFC 3339; a ledger that writes another layout needs a Translate`},
		{"no name", plain, LegacyRow{Owner: "acme/widgets", Checksum: "abc", AppliedAt: row.AppliedAt}, ErrBadMigration, `name ""`},
		{"no checksum", plain, LegacyRow{Owner: "acme/widgets", Name: "0001_widgets", AppliedAt: row.AppliedAt}, ErrBadMigration, `checksum ""`},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, ok, err := c.f.adoptable(c.row)
			if ok || err == nil || (c.want != nil && !errors.Is(err, c.want)) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("adoptable: %v %v, want %v saying %q", ok, err, c.want, c.says)
			}
		})
	}
}
