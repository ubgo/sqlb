package enginetest

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// An application's owner whose data step writes a library's table, with no
// foreign key between them: acme/app copies the first owners it recorded
// into zeta/lib's table. By name acme/app runs first.
var (
	appOwners  = sqlb.Table{Name: "app_first_owners"}
	appAddress = sqlb.Col[string](appOwners, "address")
	libOwners  = sqlb.Table{Name: "lib_first_owners"}
	libAddress = sqlb.Col[string](libOwners, "address")
)

// libContribution is the library's owner: its table only.
func libContribution() migrate.Contribution {
	return migrate.Contribution{Owner: "zeta/lib", Generation: 1, Tables: []migrate.Table{
		pg.CreateTable(libOwners).Column(ddl.Column(libAddress)).Clause(pg.PrimaryKey(libAddress)),
	}}
}

// appContribution is the application's owner: its table and the step that
// carries its rows into the library's, after the owners in after.
func appContribution(after ...string) migrate.Contribution {
	carry := pg.Insert(libOwners).Columns(libAddress).
		Select(pg.Select().Exprs(appAddress).From(appOwners)).
		Clause(pg.OnConflict(libAddress).DoNothing())
	return migrate.Contribution{Owner: "acme/app", Generation: 1, After: after,
		Tables:     []migrate.Table{pg.CreateTable(appOwners).Column(ddl.Column(appAddress)).Clause(pg.PrimaryKey(appAddress))},
		Statements: []migrate.Statement{migrate.Once("carry_first_owners", migrate.Write(carry))}}
}

// TestStatements_AfterAnotherOwnersTable: on a fresh database the
// application's step runs before the library's table exists without After,
// and the run fails with nothing of acme/app's statement recorded; with
// After it runs after the library's owner, and a second run writes nothing.
func TestStatements_AfterAnotherOwnersTable(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	ctx := t.Context()
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	_, err := migrate.Auto(ctx, db, cfg, appContribution(), libContribution())
	if err == nil || !strings.Contains(err.Error(), `"lib_first_owners" does not exist`) {
		t.Fatalf("without After: %v, want the library's table missing", err)
	}
	if slices.ContainsFunc(centralRows(t, db), func(r string) bool { return strings.Contains(r, "carry_first_owners") }) {
		t.Fatalf("the failed step was recorded:\n%s", strings.Join(centralRows(t, db), "\n"))
	}
	mustExec(t, db, `INSERT INTO app_first_owners (address) VALUES ('alice@example.com')`)
	res, err := migrate.Auto(ctx, db, cfg, appContribution("zeta/lib"), libContribution())
	if err != nil {
		t.Fatal(err)
	}
	if got := objects(res.Applied); !slices.Equal(got, []string{`table "lib_first_owners"`, `statement "carry_first_owners"`}) {
		t.Fatalf("with After applied\n%s", res.Applied.Text())
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM lib_first_owners WHERE address = 'alice@example.com'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the carried owner: %d %v", n, err)
	}
	before := len(centralRows(t, db))
	res, err = migrate.Auto(ctx, db, cfg, appContribution("zeta/lib"), libContribution())
	if err != nil || len(res.Applied) != 0 || len(centralRows(t, db)) != before {
		t.Fatalf("a second run applied\n%s: %v", res.Applied.Text(), err)
	}
	if _, err := migrate.Auto(ctx, db, cfg, appContribution("zeta/libs"), libContribution()); !errors.Is(err, migrate.ErrInvalid) {
		t.Fatalf("a misspelt After: %v, want ErrInvalid", err)
	}
}
