// Package acme is contrib/migrate's example application, written with what
// phase 1 ships: each module declares its tables once, as the CREATE TABLE
// builders it already writes (with their indexes and comments), returns them
// as a migrate.Contribution, and the application passes every contribution
// to one migrate.Auto call before it serves.
//
//	acme/
//	  widgets/      a module: one table, two releases (the second adds a column)
//	  orders/       a module switching from numbered migrations, with a backfill
//	  search/       a Postgres-only plugin that requires the pg_trgm extension
//	  app/          the one list of contributions and the one migrate.Config
//	  cmd/migrate/  the command line, cli.Main embedded in ten lines
//
// The package's Example runs the whole flow on Postgres: the database the
// last numbered release of orders left, the release that switches (its old
// ledger rows adopted, pg_trgm created, the tables created and changed, the
// backfill run once), then the next release, which adds a column and raises
// its module's generation. It needs a server: with SQLB_PG_DSN set, the
// package's tests create a database of their own on it and drop it after,
// and without it they print a SKIPPED line and run nothing. The app
// package's Example runs the first start on SQLite and always runs.
//
// It is in the enginetest module, which is never released, so the drivers it
// opens databases with stay out of contrib/migrate.
package acme
