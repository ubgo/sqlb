package enginetest

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// The engine cases of native Postgres enums (Contribution.Enums): the type
// created before the table that uses it, each label added after it at the
// declared place, every label usable by the changes and statements of the
// same run, and what a run cannot make, a label removed or moved, refused.
// Every label is read back with SQL of the test's own, from pg_enum in
// enumsortorder, pinned by the type's name.

type widgetState string

// enumType is the fixture's enum under prefix, in schema sch when not empty.
func enumType(prefix, sch string) pg.Enum[widgetState] {
	return pg.Enum[widgetState]{Schema: sch, Name: prefix + "_state"}
}

// enumWidgets is acme/widgets at generation gen: the enum with labels, and
// prefix_widgets with an id and a state of the enum defaulting to dflt, with
// the extra columns given.
func enumWidgets(prefix, sch string, gen int, dflt widgetState, labels []widgetState, extra ...ddl.ColumnSpec) migrate.Contribution {
	w := widgetsT(prefix)
	id, state := sqlb.Col[int64](w, "id"), sqlb.Col[widgetState](w, "state")
	e := enumType(prefix, sch)
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Engines: []migrate.Engine{migrate.EnginePostgres},
		Enums: []migrate.Enum{pg.CreateEnum(e, labels[0], labels[1:]...)},
		Tables: []migrate.Table{pg.CreateTable(w).
			Columns(append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(state).As(e).Default(dflt)}, extra...)).
			Clause(pg.PrimaryKey(id))},
	}
}

// liveLabels is the labels Postgres holds for the type spelled name (quoted
// as a type in SQL is), in the type's order.
func liveLabels(t *testing.T, db *sql.DB, name string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT enumlabel FROM pg_enum WHERE enumtypid = to_regtype($1) ORDER BY enumsortorder`, name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// dropEnumsAfter drops the fixture's table before the types, at the end of
// the test and now, and the schema when one is given.
func dropEnumsAfter(t *testing.T, db *sql.DB, prefix, sch string) {
	drop := func() {
		_, _ = db.Exec(`DROP TABLE IF EXISTS "` + prefix + `_widgets"`)
		_, _ = db.Exec(`DROP TYPE IF EXISTS "` + prefix + `_state"`)
		if sch != "" {
			_, _ = db.Exec(`DROP SCHEMA IF EXISTS "` + sch + `" CASCADE`)
		}
	}
	drop()
	t.Cleanup(drop)
}

// TestChangeCreateEnum_Postgres creates a declared enum before the table
// whose column and default use it, in the default schema and in a schema of
// its own; the labels read back in declared order, rows sort by it, and the
// plan afterwards is empty, which is the enum column's type compared as an
// identifier ("ce_state" declared, ce_state printed). A type made by hand
// with the declared labels, and its table, are adopted as they are.
func TestChangeCreateEnum_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	labels := []widgetState{"paid", "new", "void"}
	for _, c := range []struct{ prefix, sch string }{{"ce", ""}, {"cs", "cs_types"}} {
		t.Run(c.prefix, func(t *testing.T) {
			db := freshAutoDB(t, e, c.prefix)
			dropEnumsAfter(t, db, c.prefix, c.sch)
			if c.sch != "" {
				if _, err := db.Exec(`CREATE SCHEMA "` + c.sch + `"`); err != nil {
					t.Fatal(err)
				}
			}
			cfg := autoConfig(e, c.prefix)
			owner := enumWidgets(c.prefix, c.sch, 1, "new", labels)
			res, err := migrate.Auto(t.Context(), db, cfg, owner)
			want := []string{`create enum ` + enumPathOf(c.prefix, c.sch), `create table table "` + c.prefix + `_widgets"`}
			if err != nil || !slices.Equal(appliedKinds(res), want) {
				t.Fatalf("applied %v, %v; want %v", appliedKinds(res), err, want)
			}
			spelled := pg.Dialect{}.QuoteIdent(c.prefix + "_state")
			if c.sch != "" {
				spelled = `"` + c.sch + `".` + spelled
			}
			if got := liveLabels(t, db, spelled); !slices.Equal(got, []string{"paid", "new", "void"}) {
				t.Errorf("labels %v", got)
			}
			if _, err := db.Exec(`INSERT INTO "` + c.prefix + `_widgets" (id, state) VALUES (1, 'void'), (2, 'paid'), (3, DEFAULT)`); err != nil {
				t.Fatal(err)
			}
			var order string
			if err := db.QueryRow(`SELECT string_agg(id::text, ',' ORDER BY state) FROM "` + c.prefix + `_widgets"`).Scan(&order); err != nil || order != "2,3,1" {
				t.Errorf("rows sorted by state: %q, %v; want the declared order 2,3,1", order, err)
			}
			emptyPlan(t, db, cfg, owner)
		})
	}
	t.Run("adopted", func(t *testing.T) {
		db := freshAutoDB(t, e, "ca")
		dropEnumsAfter(t, db, "ca", "")
		if _, err := db.Exec(`CREATE TYPE ca_state AS ENUM ('paid', 'new', 'void'); CREATE TABLE ca_widgets (id bigint PRIMARY KEY, state ca_state NOT NULL DEFAULT 'new')`); err != nil {
			t.Fatal(err)
		}
		cfg := autoConfig(e, "ca")
		owner := enumWidgets("ca", "", 1, "new", labels)
		res, err := migrate.Auto(t.Context(), db, cfg, owner)
		if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
			t.Fatalf("adopting the hand-made type and table applied %v, found %v, %v", appliedKinds(res), res.Findings, err)
		}
		emptyPlan(t, db, cfg, owner)
	})
}

// enumPathOf is the fixture enum's path in a change.
func enumPathOf(prefix, sch string) string {
	if sch == "" {
		return `enum "` + prefix + `_state"`
	}
	return `schema "` + sch + `" enum "` + prefix + `_state"`
}

// TestChangeAddEnumValue_Postgres adds a first, a middle and two last labels
// to an enum whose table holds rows, and in the same run sets the column's
// default to one of them, adds a column defaulting to another and runs a
// statement inserting a row with a third: each label is committed before
// any change uses it (Postgres refuses a label in the transaction that
// added it), and the type ends in the declared order. Then a release that
// drops the last label and one that swaps two are refused with the labels
// named and nothing changed, and an older release only reports the labels
// it does not know.
func TestChangeAddEnumValue_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "av")
	dropEnumsAfter(t, db, "av", "")
	cfg := autoConfig(e, "av")
	w := widgetsT("av")
	prev := sqlb.Col[widgetState](w, "prev_state")

	first := enumWidgets("av", "", 1, "new", []widgetState{"new", "paid"})
	if _, err := migrate.Auto(t.Context(), db, cfg, first); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO av_widgets (id, state) VALUES (1, 'paid'), (2, 'new')`); err != nil {
		t.Fatal(err)
	}

	declared := []widgetState{"draft", "new", "held", "paid", "void", "refunded"}
	second := enumWidgets("av", "", 2, "draft", declared, ddl.Column(prev).As(enumType("av", "")).Default("void"))
	second.Statements = []migrate.Statement{migrate.Once("held_row", migrate.Raw(migrate.EnginePostgres, `INSERT INTO av_widgets (id, state, prev_state) VALUES (3, 'held', 'refunded')`))}
	res, err := migrate.Auto(t.Context(), db, cfg, second)
	if err != nil {
		t.Fatalf("the run using its new labels failed: %v", err)
	}
	wantApplied := []string{
		`add enum value enum "av_state" label "draft"`,
		`add enum value enum "av_state" label "held"`,
		`add enum value enum "av_state" label "void"`,
		`add enum value enum "av_state" label "refunded"`,
		`set default table "av_widgets" column "state"`,
		`add column table "av_widgets" column "prev_state"`,
		`statement "held_row"`,
	}
	got := appliedKinds(res)
	for i, c := range res.Applied {
		if c.Kind == 0 {
			got[i] = c.Object // a statement's row, which no change kind names
		}
	}
	if !slices.Equal(got, wantApplied) {
		t.Fatalf("applied\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantApplied, "\n"))
	}
	if got := liveLabels(t, db, `"av_state"`); !slices.Equal(got, []string{"draft", "new", "held", "paid", "void", "refunded"}) {
		t.Fatalf("labels %v, want the declared order", got)
	}
	var order, prevs string
	if err := db.QueryRow(`SELECT string_agg(id::text, ',' ORDER BY state), string_agg(prev_state::text, ',' ORDER BY id) FROM av_widgets`).Scan(&order, &prevs); err != nil || order != "2,3,1" || prevs != "void,void,refunded" {
		t.Errorf("rows: by state %q, prev_state %q, %v; want 2,3,1 and void,void,refunded", order, prevs, err)
	}
	emptyPlan(t, db, cfg, second)

	ledgerRows := func() int {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM av_ledger`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	rows := ledgerRows()
	for name, labels := range map[string][]widgetState{
		"the last label dropped": {"draft", "new", "held", "paid", "void"},
		"two labels swapped":     {"draft", "new", "paid", "held", "void", "refunded"},
	} {
		third := enumWidgets("av", "", 3, "draft", labels, ddl.Column(prev).As(enumType("av", "")).Default("void"))
		third.Statements = second.Statements
		_, err := migrate.Auto(t.Context(), db, cfg, third)
		want := `"refunded"], which the definition does not declare`
		if name == "two labels swapped" {
			want = `orders its labels ["draft" "new" "held" "paid" "void" "refunded"] and the definition ["draft" "new" "paid" "held" "void" "refunded"]`
		}
		if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want ErrRefused naming %s", name, err, want)
		}
		if got := liveLabels(t, db, `"av_state"`); len(got) != 6 || ledgerRows() != rows {
			t.Errorf("%s: the refused run changed the database: labels %v, ledger %d rows (was %d)", name, got, ledgerRows(), rows)
		}
	}

	res, err = migrate.Auto(t.Context(), db, cfg, first)
	if err != nil || len(res.Applied) != 0 || len(res.Older) != 1 {
		t.Fatalf("the older release: applied %v, older %v, %v", appliedKinds(res), res.Older, err)
	}
	reported := false
	for _, f := range res.Findings {
		reported = reported || (!f.Refused && strings.Contains(f.Message, `["draft" "held" "void" "refunded"], which the definition does not declare`))
	}
	if !reported {
		t.Errorf("the older release did not report the labels it does not know: %v", res.Findings)
	}
}

// TestEnum_PostgresRefusesANewLabelInTheTransactionThatAddedIt pins the
// server rule the enum phase is ordered by: a label added in a transaction
// cannot be used in it (SQLSTATE 55P04, unsafe_new_enum_value_usage), while
// the same use after the ADD VALUE committed succeeds, so the refusal is
// about the transaction and nothing else in the statement.
func TestEnum_PostgresRefusesANewLabelInTheTransactionThatAddedIt(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "ut")
	dropEnumsAfter(t, db, "ut", "")
	if _, err := db.Exec(`CREATE TYPE ut_state AS ENUM ('new'); CREATE TABLE ut_widgets (id bigint, state ut_state)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`ALTER TYPE ut_state ADD VALUE 'paid'`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(`INSERT INTO ut_widgets VALUES (1, 'paid')`)
	var coded interface{ SQLState() string }
	if !errors.As(err, &coded) || coded.SQLState() != "55P04" {
		t.Fatalf("using the label in its own transaction: %v, want SQLSTATE 55P04", err)
	}
	_ = tx.Rollback()
	if _, err := db.Exec(`ALTER TYPE ut_state ADD VALUE 'paid'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ut_widgets VALUES (1, 'paid')`); err != nil {
		t.Fatalf("using the label once committed: %v", err)
	}
}

// TestEnum_PostgresRebuildByHandThenAdopted runs what the refusal of a
// removed label tells the operator to do, on a table holding rows, first
// with a row still holding the removed label, which the conversion refuses
// and rolls back, then once that row is updated: create
// the new type, convert the column through text, drop the old type and
// rename the new one into place. The next run with the declaration that
// dropped the label then has nothing to do, so the advice is executed, not
// only written.
func TestEnum_PostgresRebuildByHandThenAdopted(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "rb")
	dropEnumsAfter(t, db, "rb", "")
	t.Cleanup(func() { _, _ = db.Exec(`DROP TYPE IF EXISTS rb_state_new`) })
	cfg := autoConfig(e, "rb")
	if _, err := migrate.Auto(t.Context(), db, cfg, enumWidgets("rb", "", 1, "new", []widgetState{"new", "paid", "void"})); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rb_widgets (id, state) VALUES (1, 'paid'), (2, 'new')`); err != nil {
		t.Fatal(err)
	}
	second := enumWidgets("rb", "", 2, "new", []widgetState{"new", "paid"})
	if _, err := migrate.Auto(t.Context(), db, cfg, second); !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "rebuild the type by hand") {
		t.Fatalf("dropping a label: %v, want the refusal with the rebuild", err)
	}
	rebuild := func() error {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`CREATE TYPE rb_state_new AS ENUM ('new', 'paid');
			ALTER TABLE rb_widgets ALTER COLUMN state DROP DEFAULT;
			ALTER TABLE rb_widgets ALTER COLUMN state TYPE rb_state_new USING state::text::rb_state_new;
			ALTER TABLE rb_widgets ALTER COLUMN state SET DEFAULT 'new';
			DROP TYPE rb_state;
			ALTER TYPE rb_state_new RENAME TO rb_state`); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := db.Exec(`INSERT INTO rb_widgets (id, state) VALUES (3, 'void')`); err != nil {
		t.Fatal(err)
	}
	if err := rebuild(); err == nil || !strings.Contains(err.Error(), `invalid input value for enum rb_state_new: "void"`) {
		t.Fatalf("the rebuild with a row holding the removed label: %v, want the conversion refused", err)
	}
	if _, err := db.Exec(`UPDATE rb_widgets SET state = 'new' WHERE state = 'void'`); err != nil {
		t.Fatal(err)
	}
	if err := rebuild(); err != nil {
		t.Fatal(err)
	}
	res, err := migrate.Auto(t.Context(), db, cfg, second)
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("after the rebuild: applied %v, found %v, %v", appliedKinds(res), res.Findings, err)
	}
	if got := liveLabels(t, db, `"rb_state"`); !slices.Equal(got, []string{"new", "paid"}) {
		t.Fatalf("labels %v", got)
	}
	emptyPlan(t, db, cfg, second)
}
