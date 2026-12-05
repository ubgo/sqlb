package cli_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// Example is an application's cmd/migrate, run as `migrate apply --owner
// acme/widgets`: the application passes its driver's opener, its
// contributions and the migrate.Config its start passes to migrate.Auto. An
// apply always runs every owner, so the command line is refused, with exit
// code 2, before any database is opened. In a real main the call is
// os.Exit(cli.Main(ctx, os.Args[1:], cfg)), with the driver imported for
// its side effect.
func Example() {
	widgets := sqlb.Table{Name: "widgets"}
	id := sqlb.Col[int64](widgets, "id")
	code := cli.Main(context.Background(), []string{"apply", "--owner", "acme/widgets", "--url", "postgres://localhost/shop"}, cli.Config{
		Open: func(url string) (*sql.DB, error) { return sql.Open("pgx", url) },
		Contributions: []migrate.Contribution{{
			Owner: "acme/widgets", Generation: 1,
			Tables: []migrate.Table{pg.CreateTable(widgets).Column(ddl.Column(id)).Clause(pg.PrimaryKey(id))},
		}},
		Migrate: migrate.Config{Dialect: pg.Dialect{}},
		Stderr:  os.Stdout,
	})
	fmt.Println("exit", code, code == cli.ExitRefused)
	// Output:
	// migrate apply: --owner is refused on apply: an apply always runs every owner, because the ledger is judged as a whole
	// help prints every command and flag
	// exit 2 true
}
