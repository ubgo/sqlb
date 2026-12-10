package migrate_test

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
)

// startUp is an application's start-up: another tool's schema step under
// the migration lock, then Auto with the same Config, so every replica of a
// deploy runs the step one at a time and never beside a migration.
func startUp(ctx context.Context, db *sql.DB, cfg migrate.Config, contributions ...migrate.Contribution) error {
	err := migrate.RunLocked(ctx, db, cfg, func(ctx context.Context, tx sqlb.DBTX) error {
		// Another tool's schema step, in the transaction that holds the lock.
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS acme_jobs (id bigint PRIMARY KEY)`)
		return err
	})
	if errors.Is(err, migrate.ErrLocked) {
		return err // another replica held the lock past cfg.Ledger.Lock.Wait
	}
	if err != nil {
		return err
	}
	_, err = migrate.Auto(ctx, db, cfg, contributions...)
	return err
}

// ExampleRunLocked runs another tool's schema step under the lock Auto takes
// for the same Config. It needs a database, so it only compiles here; the
// engine tests run it.
func ExampleRunLocked() {
	cfg := migrate.Config{Dialect: sqlb.PostgresDialect{}, Ledger: migrate.LedgerConfig{Table: "acme_migrations"}}
	_ = func(ctx context.Context, db *sql.DB) error { return startUp(ctx, db, cfg) }
}
