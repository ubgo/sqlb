package migrate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// AdoptLedger without a database: what it refuses before a connection is
// used, and how one row of a legacy ledger becomes a baseline row or is left
// out. The adoption itself runs on every engine in enginetest.

// TestAdoptLedger_RefusesBeforeReadingAnything gives every refusal a fault
// database that fails any statement with a sentinel no case may return, so a
// refusal that reached the database fails the case.
func TestAdoptLedger_RefusesBeforeReadingAnything(t *testing.T) {
	// A deadline, so a refusal that is not made fails here rather than
	// leaving the adoption retrying the database until the binary's timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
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
		{"a ledger schema on sqlite", Config{Dialect: sqliteddl.Dialect{}, Ledger: LedgerConfig{Schema: "aux"}}, LegacyLedger{Owner: "acme/widgets"}, errLedgerSchemaSQLite, "SQLite has no schemas"},
		{"a legacy schema with no table", cfg, LegacyLedger{Schema: "shop", Owner: "acme/widgets"}, errBadLegacyLedger, `Schema "shop" names no Table`},
		{"a legacy schema on sqlite", Config{Dialect: sqliteddl.Dialect{}}, LegacyLedger{Schema: "aux", Table: "old_migrations", Owner: "acme/widgets"}, errBadLegacyLedger, `Schema "aux": SQLite has no schemas`},
		{"the ledger in its schema as its own source", Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Schema: "shop", Table: "wf_sqlb_migrations"}}, LegacyLedger{Schema: "shop", Table: "wf_sqlb_migrations", Owner: "acme/widgets"}, errBadLegacyLedger, `"shop.wf_sqlb_migrations" is the ledger itself`},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := c.cfg
			cfg.Legacy = []LegacyLedger{c.from}
			_, err := AdoptLedger(ctx, db, cfg)
			if !errors.Is(err, c.want) || errors.Is(err, errUnexpected) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("AdoptLedger: %v, want %v saying %q", err, c.want, c.says)
			}
		})
	}
	if _, err := AdoptLedger(ctx, nil, cfg); !errors.Is(err, errNoDatabase) {
		t.Errorf("AdoptLedger with no database: %v", err)
	}
	// A ledger in a schema is another table than the unqualified name of the
	// same spelling, which is how an application moving its ledger into a
	// schema names the one it leaves behind.
	inSchema := Ledger{dialect: pg.Dialect{}, table: sqlb.Table{Schema: "shop", Name: DefaultLedgerTable}}
	if err := validLegacyLedgers([]LegacyLedger{{Table: DefaultLedgerTable, Owner: "acme/widgets"}}, inSchema); err != nil {
		t.Errorf("the unqualified %s beside a ledger in schema shop: %v", DefaultLedgerTable, err)
	}
	// So is an old ledger of the same name in another schema, and the
	// unqualified central ledger beside an old one in a schema.
	if err := validLegacyLedgers([]LegacyLedger{{Schema: "old", Table: DefaultLedgerTable, Owner: "acme/widgets"}}, inSchema); err != nil {
		t.Errorf("%s in schema old beside a ledger in schema shop: %v", DefaultLedgerTable, err)
	}
	plain := Ledger{dialect: pg.Dialect{}, table: sqlb.Table{Name: DefaultLedgerTable}}
	if err := validLegacyLedgers([]LegacyLedger{{Schema: "shop", Table: DefaultLedgerTable, Owner: "acme/widgets"}}, plain); err != nil {
		t.Errorf("%s in schema shop beside the unqualified ledger: %v", DefaultLedgerTable, err)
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

// TestAdoption_JudgesWithoutReadingOrWriting pins adoption, the judgement
// planning counts rows as baseline by and adoptInTx records: in place only
// the owner's migration rows, oldest first and once however many entries
// name them; from a table each row of the owner, by when it ran, a row the
// ledger holds with the same checksum skipped and with another one refused,
// and a row two sources hold judged against the first.
func TestAdoption_JudgesWithoutReadingOrWriting(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 11, d, 10, 0, 0, 0, time.UTC) }
	rows := []AppliedMigration{
		{Owner: "acme/shop", Name: "0001_widgets", Checksum: "c1", AppliedAt: day(1), Kind: RowMigration},
		{Owner: "acme/other", Name: "0001_other", Checksum: "o1", AppliedAt: day(1), Kind: RowMigration},
		{Owner: "acme/shop", Name: "0002_orders", Checksum: "c2", AppliedAt: day(2), Kind: RowMigration},
		{Owner: "acme/shop", Name: "0000_seed", Checksum: "c0", AppliedAt: day(1), Kind: RowBaseline},
		{Owner: "acme/shop", Name: "state/1", Checksum: "s1", AppliedAt: day(3), Kind: RowState, Seq: 7},
		{Owner: "acme/notes", Name: "0001_notes", Checksum: "n1", AppliedAt: day(1), Kind: RowBaseline, Seq: 3},
	}
	inPlace := legacySource{f: LegacyLedger{Owner: "acme/shop"}}
	got, _, err := adoption(rows, []legacySource{inPlace, inPlace})
	want := []AdoptedRow{
		{Owner: "acme/shop", Name: "0001_widgets", Checksum: "c1", AppliedAt: day(1)},
		{Owner: "acme/shop", Name: "0002_orders", Checksum: "c2", AppliedAt: day(2)},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("in place, named twice: %+v %v, want %+v", got, err, want)
	}

	at := func(d int) string { return day(d).Format(time.RFC3339) }
	table := legacySource{f: LegacyLedger{Table: "notes_migrations", Owner: "acme/notes"}, rows: []LegacyRow{
		{Owner: "acme/notes", Name: "0003_c", Checksum: "n3", AppliedAt: at(3)},
		{Owner: "acme/notes", Name: "0001_notes", Checksum: "n1", AppliedAt: at(1)},
		{Owner: "acme/tags", Name: "0001_tags", Checksum: "t1", AppliedAt: at(1)},
		{Owner: "acme/notes", Name: "0002_b", Checksum: "n2", AppliedAt: at(2)},
		{Owner: "acme/notes", Name: "0002_a", Checksum: "n2a", AppliedAt: at(2)},
	}}
	second := legacySource{f: LegacyLedger{Table: "notes_archive", Owner: "acme/notes"}, rows: []LegacyRow{
		{Owner: "acme/notes", Name: "0002_b", Checksum: "n2", AppliedAt: at(2)},
	}}
	got, _, err = adoption(rows, []legacySource{table, second})
	from := func(name, sum string, d int) AdoptedRow {
		return AdoptedRow{Owner: "acme/notes", Name: name, Checksum: sum, AppliedAt: day(d), From: "notes_migrations"}
	}
	want = []AdoptedRow{from("0002_a", "n2a", 2), from("0002_b", "n2", 2), from("0003_c", "n3", 3)}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("from tables: %+v %v, want %+v", got, err, want)
	}

	changed := legacySource{f: table.f, rows: []LegacyRow{{Owner: "acme/notes", Name: "0001_notes", Checksum: "n1-edited", AppliedAt: at(1)}}}
	if got, _, err := adoption(rows, []legacySource{table, changed}); !errors.Is(err, ErrChecksumMismatch) || got != nil ||
		!strings.Contains(err.Error(), "acme/notes/0001_notes: the central ledger records checksum n1 and notes_migrations holds n1-edited") {
		t.Errorf("a changed checksum: %+v %v", got, err)
	}
	errOld := errors.New("ran as another script")
	refusing := legacySource{f: LegacyLedger{Table: "notes_migrations", Owner: "acme/notes", Translate: func(LegacyRow) (LegacyRow, error) { return LegacyRow{}, errOld }}, rows: table.rows}
	if _, _, err := adoption(rows, []legacySource{refusing}); !errors.Is(err, errOld) {
		t.Errorf("a Translate that refuses: %v", err)
	}
	if got, _, err := adoption(rows, []legacySource{{f: table.f}}); err != nil || len(got) != 0 {
		t.Errorf("a table that is not there: %+v %v", got, err)
	}
}

// TestAsAdopted_IsTheLedgerOnceAdopted pins the history a plan judges an
// owner by before Auto adopts: rows converted in place read as baseline rows
// with the detail adoption writes, copied rows follow as baseline rows, and
// the ledger's rows themselves are left as they are.
func TestAsAdopted_IsTheLedgerOnceAdopted(t *testing.T) {
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	rows := []AppliedMigration{
		{Owner: "acme/shop", Name: "0001_widgets", Checksum: "c1", AppliedAt: at, Kind: RowMigration},
		{Owner: "acme/other", Name: "0001_widgets", Checksum: "o1", AppliedAt: at, Kind: RowMigration},
	}
	got := asAdopted(rows, []AdoptedRow{
		{Owner: "acme/shop", Name: "0001_widgets", Checksum: "c1", AppliedAt: at},
		{Owner: "acme/notes", Name: "0001_notes", Checksum: "n1", AppliedAt: at, From: "notes_migrations"},
	})
	want := []AppliedMigration{
		{Owner: "acme/shop", Name: "0001_widgets", Checksum: "c1", AppliedAt: at, Kind: RowBaseline, Detail: adoptedInPlace},
		{Owner: "acme/other", Name: "0001_widgets", Checksum: "o1", AppliedAt: at, Kind: RowMigration},
		{Owner: "acme/notes", Name: "0001_notes", Checksum: "n1", AppliedAt: at, Kind: RowBaseline, Detail: "adopted from notes_migrations"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("asAdopted:\n%+v\nwant\n%+v", got, want)
	}
	if rows[0].Kind != RowMigration {
		t.Errorf("asAdopted wrote to the ledger's rows: %+v", rows[0])
	}
}
