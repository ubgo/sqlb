package enginetest

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	mysqlddl "github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

// TestDDL_MySQLColumnCheckOnAnAddedColumn is a library adding an enum column
// to another library's table, which already has rows, on MySQL: the column
// carries its own CHECK in ADD COLUMN and in CREATE TABLE. The rows already
// there hold NULL, which passes; a value outside the set is refused and one
// inside stored; the catalogue holds the check by its name. A NOT NULL column
// whose default fails its check is refused on the table with rows and taken
// on an empty one. And MySQL refuses a column's check that names another
// column (3813), the rule ColumnCheck's documentation states.
func TestDDL_MySQLColumnCheckOnAnAddedColumn(t *testing.T) {
	db := openOrSkip(t)
	ctx := context.Background()
	cleanup(t, db, "DROP TABLE IF EXISTS d_cc_accounts", "DROP TABLE IF EXISTS d_cc_created")
	accounts := sqlb.Table{Name: "d_cc_accounts", Alias: "a"}
	id := sqlb.Col[int64](accounts, "id")
	runDDL(t, db, mysqlddl.CreateTable(accounts).Column(ddl.Column(id)).Clause(mysqlddl.PrimaryKey(id)))
	if _, err := db.ExecContext(ctx, `INSERT INTO d_cc_accounts (id) VALUES (1), (2)`); err != nil {
		t.Fatal(err)
	}
	tier := sqlb.Col[*string](accounts, "tier")
	free, pro := "free", "pro"
	known := mysqlddl.TableConstraint{Table: accounts, Name: "d_cc_accounts_tier_known"}
	runDDL(t, db, mysqlddl.AlterTable(accounts).Clause(mysqlddl.AddColumn(ddl.Column(tier).As(ddl.RawType[*string]("VARCHAR(16)")), mysqlddl.ColumnOneOf(known, tier, &free, &pro))))
	if !fails(db, `UPDATE d_cc_accounts SET tier = 'gold' WHERE id = 1`) {
		t.Error("a tier outside the set was stored; the added column's CHECK is missing")
	}
	if fails(db, `UPDATE d_cc_accounts SET tier = 'pro' WHERE id = 1`) {
		t.Error("a tier inside the set was refused")
	}
	snap, err := catalog.Read(ctx, db, mysqlddl.Dialect{}, []string{"d_cc_accounts"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(snap.Tables["d_cc_accounts"].Checks, func(c schema.Check) bool { return c.Name == known.Name }) {
		t.Errorf("the catalogue reads %v", snap.Tables["d_cc_accounts"].Checks)
	}

	plan := sqlb.Col[string](accounts, "plan")
	s, err := mysqlddl.AlterTable(accounts).Clause(mysqlddl.AddColumn(ddl.Column(plan).As(ddl.RawType[string]("VARCHAR(16)")).Default("basic"),
		mysqlddl.ColumnOneOf(mysqlddl.TableConstraint{Table: accounts, Name: "d_cc_accounts_plan_known"}, plan, "free", "pro"))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if !fails(db, s[0].SQL) {
		t.Error("a column whose default fails its check was added to a table with rows")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM d_cc_accounts`); err != nil {
		t.Fatal(err)
	}
	if fails(db, s[0].SQL) {
		t.Error("the same column was refused on an empty table")
	}

	created := sqlb.Table{Name: "d_cc_created", Alias: "c"}
	cid, kind := sqlb.Col[int64](created, "id"), sqlb.Col[string](created, "kind")
	runDDL(t, db, mysqlddl.CreateTable(created).Column(ddl.Column(cid), ddl.Column(kind).As(ddl.RawType[string]("VARCHAR(16)"))).
		Clause(mysqlddl.PrimaryKey(cid), mysqlddl.ColumnOneOf(mysqlddl.TableConstraint{Table: created, Name: "d_cc_created_kind_known"}, kind, "a", "b")))
	if !fails(db, `INSERT INTO d_cc_created (id, kind) VALUES (1, 'c')`) {
		t.Error("CREATE TABLE dropped the column's check")
	}
	other := mysqlddl.ColumnCheck(mysqlddl.TableConstraint{Table: created, Name: "d_cc_created_note_other"}, sqlb.Col[*string](created, "note"),
		sqlb.NotEqExpr(sqlb.Col[string](created, "note"), kind))
	s, err = mysqlddl.AlterTable(created).Clause(mysqlddl.AddColumn(ddl.Column(sqlb.Col[*string](created, "note")).As(ddl.RawType[*string]("VARCHAR(16)")), other)).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, s[0].SQL); err == nil || !strings.Contains(err.Error(), "3813") {
		t.Errorf("a column's check naming another column: %v, want MySQL error 3813", err)
	}
}
