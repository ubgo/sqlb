// Command migrate is the acme example's command line: plan, apply, status,
// drift and sql over the latest release's contributions, embedded with
// cli.Main so it plans exactly as the application's start does.
package main

import (
	"context"
	"database/sql"
	"os"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/pg"

	"github.com/ubgo/sqlb/contrib/migrate/enginetest/acme/app"
)

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:], cli.Config{
		Open:          func(url string) (*sql.DB, error) { return sql.Open("pgx", url) },
		Contributions: app.Release2(pg.Dialect{}),
		Migrate:       app.Config(pg.Dialect{}),
	}))
}
