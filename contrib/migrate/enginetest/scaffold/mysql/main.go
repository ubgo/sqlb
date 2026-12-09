// Command migrate is this application's migration command line, run as
// go run ./cmd/migrate <command>: plan, sql, status, drift, apply, ledger
// split and ledger drop-source (help lists them). It is embedded with
// cli.Main, so it plans exactly as the application's start runs when both
// are given the same contributions and the same migrate.Config. Written by
// sqlb migrate init.
package main

import (
	"context"
	"database/sql"
	"os"

	_ "github.com/go-sql-driver/mysql"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/mysql"
)

// contributions is every contribution the application's start passes to
// migrate.Auto. Return the start's own list rather than a copy of it.
func contributions() []migrate.Contribution {
	return nil
}

// config is the migrate.Config the start passes to migrate.Auto with them:
// the same Dialect, Ledger, Legacy and Extensions.
func config() migrate.Config {
	return migrate.Config{Dialect: mysql.Dialect{}}
}

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:], cli.Config{
		Open:          func(url string) (*sql.DB, error) { return sql.Open("mysql", url) },
		Contributions: contributions(),
		Migrate:       config(),
	}))
}
