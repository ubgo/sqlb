package enginetest

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

// TestDDL_PostgresExclusionOverAnExpression is a booking system that must
// refuse overlapping bookings of one resource, with each booking stored as
// two timestamp columns rather than a range: the exclusion's range is the
// expression tstzrange(starts_at, ends_at, '[)') beside an equality on the
// resource, limited to bookings that are not cancelled. Postgres refuses an
// overlap of one resource and takes another resource's, a back-to-back pair
// (the range is half open), and a cancelled overlap; adding the constraint
// twice under Guarded is a no-op, and the catalogue holds one exclusion
// constraint of the name.
func TestDDL_PostgresExclusionOverAnExpression(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		ctx := context.Background()
		runB(t, tx, pg.CreateExtension(pg.Extension{Name: "btree_gist"}).IfNotExists())
		bookings := sqlb.Table{Name: "ddl_x_bookings", Alias: "b"}
		resource := sqlb.Col[int64](bookings, "resource_id")
		starts, ends := sqlb.Col[time.Time](bookings, "starts_at"), sqlb.Col[time.Time](bookings, "ends_at")
		status := sqlb.Col[string](bookings, "status")
		ex := pg.Exclude(pg.TableConstraint{Table: bookings, Name: "ddl_x_bookings_no_overlap"}, pg.GiST,
			pg.ExcludeOn(resource, pg.OpEquals), pg.ExcludeExpr(pg.TstzRangeExpr(starts, ends, pg.BoundsIncExc), pg.OpOverlaps)).
			Where(sqlb.NotEq(status, "cancelled"))
		runB(t, tx, pg.CreateTable(bookings).
			Column(ddl.Column(resource), ddl.Column(starts), ddl.Column(ends), ddl.Column(status).Default("live")).Clause(ex))
		for range 2 {
			runB(t, tx, pg.Guarded(pg.AddConstraintStatement(ex)))
		}
		book := func(r int64, from, to, st string) string {
			return fmt.Sprintf(`INSERT INTO ddl_x_bookings (resource_id, starts_at, ends_at, status) VALUES (%d, '%s', '%s', '%s')`, r, from, to, st)
		}
		if failsAt(t, tx, book(1, "2026-01-01 10:00Z", "2026-01-01 11:00Z", "live")) {
			t.Fatal("the first booking was refused")
		}
		if !failsAt(t, tx, book(1, "2026-01-01 10:30Z", "2026-01-01 11:30Z", "live")) {
			t.Error("an overlapping booking of the same resource was accepted")
		}
		if failsAt(t, tx, book(1, "2026-01-01 11:00Z", "2026-01-01 12:00Z", "live")) {
			t.Error("a back-to-back booking was refused; the range is not half open")
		}
		if failsAt(t, tx, book(2, "2026-01-01 10:30Z", "2026-01-01 11:30Z", "live")) {
			t.Error("another resource's booking was refused; the equality element is missing")
		}
		if failsAt(t, tx, book(1, "2026-01-01 10:30Z", "2026-01-01 11:30Z", "cancelled")) {
			t.Error("a cancelled overlapping booking was refused; the WHERE did not reach the constraint")
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'ddl_x_bookings'::regclass AND contype = 'x' AND conname = 'ddl_x_bookings_no_overlap'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("%d exclusion constraints of the name, %v", n, err)
		}
	})
}

// TestDDL_PostgresColumnCheckOnAnAddedColumn is a library adding an enum
// column to another library's table, which already has rows: the column
// carries its own CHECK in ADD COLUMN. The rows already there hold NULL,
// which passes; a value outside the set is refused and one inside stored;
// the catalogue holds the check by its name, as Describe names it. A NOT
// NULL column whose default fails its check is refused on the table with
// rows and taken on an empty one, and AddColumnIfNotExists carries a check
// too.
func TestDDL_PostgresColumnCheckOnAnAddedColumn(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		ctx := context.Background()
		accounts := sqlb.Table{Name: "ddl_cc_accounts", Alias: "a"}
		id := sqlb.Col[int64](accounts, "id")
		runB(t, tx, pg.CreateTable(accounts).Column(ddl.Column(id)).Clause(pg.PrimaryKey(id)))
		if _, err := tx.ExecContext(ctx, `INSERT INTO ddl_cc_accounts (id) VALUES (1), (2)`); err != nil {
			t.Fatal(err)
		}
		tier := sqlb.Col[*string](accounts, "tier")
		free, pro := "free", "pro"
		known := pg.TableConstraint{Table: accounts, Name: "ddl_cc_accounts_tier_known"}
		runB(t, tx, pg.AlterTable(accounts).Clause(pg.AddColumn(ddl.Column(tier), pg.ColumnOneOf(known, tier, &free, &pro))))
		if !failsAt(t, tx, `UPDATE ddl_cc_accounts SET tier = 'gold' WHERE id = 1`) {
			t.Error("a tier outside the set was stored; the added column's CHECK is missing")
		}
		if failsAt(t, tx, `UPDATE ddl_cc_accounts SET tier = 'pro' WHERE id = 1`) {
			t.Error("a tier inside the set was refused")
		}
		desc, err := pg.CreateTable(accounts).Column(ddl.Column(id), ddl.Column(tier)).Clause(pg.ColumnOneOf(known, tier, &free, &pro)).Describe()
		if err != nil {
			t.Fatal(err)
		}
		snap, err := catalog.Read(ctx, tx, postgres.Dialect{}, []string{"ddl_cc_accounts"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(snap.Tables["ddl_cc_accounts"].Checks, func(c schema.Check) bool { return c.Name == desc.Checks[0].Name }) {
			t.Errorf("the catalogue reads %v, the description names %q", snap.Tables["ddl_cc_accounts"].Checks, desc.Checks[0].Name)
		}

		plan := sqlb.Col[string](accounts, "plan")
		add := pg.AlterTable(accounts).Clause(pg.AddColumn(ddl.Column(plan).Default("basic"),
			pg.ColumnOneOf(pg.TableConstraint{Table: accounts, Name: "ddl_cc_accounts_plan_known"}, plan, "free", "pro")))
		s, err := add.Build()
		if err != nil {
			t.Fatal(err)
		}
		if !failsAt(t, tx, s[0].SQL) {
			t.Error("a column whose default fails its check was added to a table with rows")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM ddl_cc_accounts`); err != nil {
			t.Fatal(err)
		}
		if failsAt(t, tx, s[0].SQL) {
			t.Error("the same column was refused on an empty table")
		}

		note := sqlb.Col[*string](accounts, "note")
		runB(t, tx, pg.AlterTable(accounts).Clause(pg.AddColumnIfNotExists(ddl.Column(note),
			pg.ColumnCheck(pg.TableConstraint{Table: accounts, Name: "ddl_cc_accounts_note_short"}, note, sqlb.Less(pg.Length(sqlb.Col[string](accounts, "note")), 10)))))
		if !failsAt(t, tx, `INSERT INTO ddl_cc_accounts (id, plan, note) VALUES (3, 'pro', 'far too long a note')`) {
			t.Error("AddColumnIfNotExists dropped the column's check")
		}
	})
}
