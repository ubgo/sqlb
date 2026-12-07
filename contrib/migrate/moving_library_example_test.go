package migrate_test

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
)

// The snippets of docs/migrate/moving-a-library.md, a library moving its
// tables from numbered migrations onto auto mode: acme/jobs, a job queue
// whose table name takes the prefix the application configures, and its
// retry plugin, which adds a column to the queue's table. Each function here
// is what the library exports; the Examples show what the application does
// with it.

// jobsOwner is the queue's owner under a table prefix: the library's path,
// with "@" and the prefix when there is one, so two instances of the library
// in one database (two prefixes) are two owners.
func jobsOwner(prefix string) string {
	if prefix == "" {
		return "acme/jobs"
	}
	return "acme/jobs@" + prefix
}

// jobsTable is the queue's table under prefix.
func jobsTable(prefix string) sqlb.Table { return sqlb.Table{Name: prefix + "jobs"} }

// jobsContribution is the queue's table as the last numbered release left it
// on Postgres, declared once: the bigserial key that release wrote, and the
// UNIQUE it wrote without a name under the name Postgres gave it,
// <table>_<columns>_key.
func jobsContribution(prefix string) migrate.Contribution {
	t := jobsTable(prefix)
	id, key, state := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "dedupe_key"), sqlb.Col[string](t, "state")
	table := pg.CreateTable(t).
		Column(ddl.Column(id).As(pg.BigSerial[int64]()), ddl.Column(key), ddl.Column(state).Default("queued")).
		Clause(pg.PrimaryKey(id), pg.Unique(pg.TableConstraint{Table: t, Name: t.Name + "_dedupe_key_key"}, key))
	return migrate.Contribution{Owner: jobsOwner(prefix), Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres}, Tables: []migrate.Table{table}}
}

// Example_movingALibraryContribution is what a fresh database gets from the
// queue's contribution, under the prefix app_: the same table the numbered
// migrations made.
func Example_movingALibraryContribution() {
	script, err := migrate.Install(jobsContribution("app_"))
	if err != nil {
		panic(err)
	}
	fmt.Println(jobsOwner("app_"))
	for _, st := range script {
		fmt.Println(st.SQL)
	}
	// Output:
	// acme/jobs@app_
	// CREATE TABLE "app_jobs" ("id" bigserial NOT NULL, "dedupe_key" TEXT NOT NULL, "state" TEXT NOT NULL DEFAULT 'queued', PRIMARY KEY ("id"), CONSTRAINT "app_jobs_dedupe_key_key" UNIQUE ("dedupe_key"))
}

// retryContribution is the retry plugin, an owner of its own: it adds the
// attempts column to the queue's table, which stays the queue's.
func retryContribution(prefix string) migrate.Contribution {
	t := jobsTable(prefix)
	owner := "acme/jobs/retry"
	if prefix != "" {
		owner += "@" + prefix
	}
	return migrate.Contribution{Owner: owner, Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres},
		Extend: []migrate.TableExtension{{Table: t, Columns: []ddl.ColumnSpec{ddl.Column(sqlb.Col[int64](t, "attempts")).Default(0)}}}}
}

// Example_movingALibraryExtend is a fresh database with the queue and its
// retry plugin: the plugin's column is added after the queue's table exists,
// and recorded under the plugin.
func Example_movingALibraryExtend() {
	script, err := migrate.Install(jobsContribution(""), retryContribution(""))
	if err != nil {
		panic(err)
	}
	for _, st := range script {
		fmt.Println(st.SQL)
	}
	// Output:
	// CREATE TABLE "jobs" ("id" bigserial NOT NULL, "dedupe_key" TEXT NOT NULL, "state" TEXT NOT NULL DEFAULT 'queued', PRIMARY KEY ("id"), CONSTRAINT "jobs_dedupe_key_key" UNIQUE ("dedupe_key"))
	// ALTER TABLE "jobs" ADD COLUMN "attempts" BIGINT NOT NULL DEFAULT 0
}

// jobsHistory is the numbered migrations the last numbered release ran,
// frozen: the queue no longer runs them, and Known checks each adopted row
// against its script. A library generates this list once from its last
// numbered release and pins it byte for byte in a test.
func jobsHistory(prefix string) []migrate.Migration {
	return []migrate.Migration{
		{Owner: jobsOwner(prefix), Name: "0001_create_jobs", Script: ddl.Script{{SQL: `CREATE TABLE "` + prefix + `jobs" ("id" bigserial PRIMARY KEY, "dedupe_key" TEXT NOT NULL UNIQUE)`}}},
		{Owner: jobsOwner(prefix), Name: "0002_add_state", Script: ddl.Script{{SQL: `ALTER TABLE "` + prefix + `jobs" ADD COLUMN "state" TEXT NOT NULL DEFAULT 'queued'`}}},
	}
}

// oldChecksum is the queue's own checksum of a numbered migration, an MD5
// of its SQL, which its old ledger recorded.
func oldChecksum(s ddl.Script) string {
	sum := md5.New()
	for _, st := range s {
		sum.Write([]byte(st.SQL))
	}
	return "md5:" + hex.EncodeToString(sum.Sum(nil))
}

// rfc3339 is a time the old ledger wrote, "2006-01-02 15:04:05" in UTC, in
// the RFC 3339 form the central ledger records.
func rfc3339(old string) (string, error) {
	at, err := time.Parse("2006-01-02 15:04:05", old)
	if err != nil {
		return "", err
	}
	return at.UTC().Format(time.RFC3339), nil
}

// jobsLegacy is the queue's old ledger, jobs_migrations, as an entry of
// Config.Legacy: the rows are copied into the application's ledger under
// the queue's owner, never adopted in place, so a numbered release still
// running reads its own table complete and needs no bridge release.
// Translate turns the old owner "jobs" into the new one, verifies each
// row's old checksum against the frozen script before replacing it with
// migrate.Checksum, and rewrites applied_at into RFC 3339.
func jobsLegacy(prefix string) migrate.LegacyLedger {
	history := map[string]ddl.Script{}
	for _, m := range jobsHistory(prefix) {
		history[m.Name] = m.Script
	}
	return migrate.LegacyLedger{
		Table: prefix + "jobs_migrations",
		Owner: jobsOwner(prefix),
		Known: jobsHistory(prefix),
		Translate: func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
			script, ok := history[r.Name]
			if !ok {
				return r, nil // a newer release's migration: reported, not adopted
			}
			if r.Checksum != oldChecksum(script) {
				return r, fmt.Errorf("jobs_migrations %s: checksum %s, the script ran had %s", r.Name, r.Checksum, oldChecksum(script))
			}
			at, err := rfc3339(r.AppliedAt)
			if err != nil {
				return r, err
			}
			return migrate.LegacyRow{Owner: jobsOwner(prefix), Name: r.Name, Checksum: migrate.Checksum(script), AppliedAt: at}, nil
		},
	}
}

// Example_movingALibraryLegacy is one row of the old ledger as Translate
// hands it to the application's ledger.
func Example_movingALibraryLegacy() {
	legacy := jobsLegacy("")
	script := jobsHistory("")[0].Script
	row, err := legacy.Translate(migrate.LegacyRow{Owner: "jobs", Name: "0001_create_jobs", Checksum: oldChecksum(script), AppliedAt: "2026-03-02 09:30:00"})
	if err != nil {
		panic(err)
	}
	fmt.Println(row.Owner, row.Name, row.Checksum == migrate.Checksum(script), row.AppliedAt)
	// Output:
	// acme/jobs 0001_create_jobs true 2026-03-02T09:30:00Z
}

// jobsMigrateConfig is what the queue hands the application for its one
// Auto call beside the contributions: the ledger and its lock, under the
// names the numbered releases used, and the old ledger to adopt. A
// Contribution carries no Config.Legacy entry of its own, so the
// application appends this one to its Config.
func jobsMigrateConfig(prefix string) migrate.Config {
	return migrate.Config{
		Ledger: migrate.LedgerConfig{Table: prefix + "sqlb_migrations", Schema: "app", Lock: migrate.LockConfig{Name: prefix + "jobs_migrate"}},
		Legacy: []migrate.LegacyLedger{jobsLegacy(prefix)},
	}
}

// Example_movingALibraryConfig is the application's one Auto call with the
// queue, its plugin and a table of its own: the ledger and the old ledger
// come from the queue, the dialect and the policies from the application.
func Example_movingALibraryConfig() {
	jobs := jobsMigrateConfig("")
	cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: jobs.Ledger, Legacy: jobs.Legacy}
	contributions := []migrate.Contribution{jobsContribution(""), retryContribution("")}
	// The application's start is then:
	//
	//	if _, err := migrate.Auto(ctx, db, cfg, contributions...); err != nil { ... }
	fmt.Println(cfg.Ledger.Schema+"."+cfg.Ledger.Table, cfg.Ledger.Lock.Name, cfg.Legacy[0].Table, len(contributions))

	// Output:
	// app.sqlb_migrations jobs_migrate jobs_migrations 2
}

// jobsLegacyLocked is the queue's old ledger for an application whose
// ledger is the shared sqlb_migrations under its default lock, while the
// numbered releases locked jobs_migrate: Lock names that old lock, and every
// run takes it after the ledger's, so a numbered release starting during the
// switch and the first auto-mode release exclude each other.
func jobsLegacyLocked(prefix string) migrate.LegacyLedger {
	legacy := jobsLegacy(prefix)
	legacy.Lock = migrate.LockConfig{Name: prefix + "jobs_migrate"}
	return legacy
}

// Example_movingALibraryLegacyLock is that application's Config: the
// central ledger and its lock are the defaults, and the old lock is the
// legacy entry's.
func Example_movingALibraryLegacyLock() {
	cfg := migrate.Config{Dialect: pg.Dialect{}, Legacy: []migrate.LegacyLedger{jobsLegacyLocked("")}}
	fmt.Printf("ledger %q, old ledger %s, old lock %s\n", cfg.Ledger.Table, cfg.Legacy[0].Table, cfg.Legacy[0].Lock.Name)
	// Output:
	// ledger "", old ledger jobs_migrations, old lock jobs_migrate
}

// oldTime is a time as the old ledger wrote it, "2006-01-02 15:04:05" in
// UTC: rfc3339's inverse.
func oldTime(at time.Time) string { return at.UTC().Format("2006-01-02 15:04:05") }

// jobsLegacyComplete is the queue's old ledger kept complete for the
// numbered releases: on a database Auto made, jobs_migrations records
// nothing, and a numbered release started there afterwards would run
// 0002_add_state over the table Auto made and fail on the column already
// there. Complete makes Auto write each Known migration into that table as
// the numbered releases did: Row is Translate's inverse (the old owner, the
// old checksum, the old time layout) and Create the table as they made it.
func jobsLegacyComplete(prefix string) migrate.LegacyLedger {
	legacy := jobsLegacy(prefix)
	legacy.Complete = &migrate.LegacyCompletion{
		Row: func(m migrate.Migration, at time.Time) (migrate.LegacyRow, error) {
			return migrate.LegacyRow{Owner: "jobs", Name: m.Name, Checksum: oldChecksum(m.Script), AppliedAt: oldTime(at)}, nil
		},
		Create: []string{`CREATE TABLE "` + prefix + `jobs_migrations" ("owner" TEXT NOT NULL, "name" TEXT NOT NULL, "checksum" TEXT NOT NULL, "applied_at" TEXT NOT NULL, PRIMARY KEY ("owner", "name"))`},
	}
	return legacy
}

// Example_movingALibraryComplete is the row Auto writes into jobs_migrations
// for the queue's second migration, and Translate reading it back as the
// row the application's ledger records.
func Example_movingALibraryComplete() {
	legacy := jobsLegacyComplete("")
	m := jobsHistory("")[1]
	row, err := legacy.Complete.Row(m, time.Date(2026, 12, 7, 9, 30, 0, 0, time.UTC))
	if err != nil {
		panic(err)
	}
	back, err := legacy.Translate(row)
	if err != nil {
		panic(err)
	}
	fmt.Println(row.Owner, row.Name, row.AppliedAt)
	fmt.Println(back.Owner, back.Checksum == migrate.Checksum(m.Script), back.AppliedAt)
	// Output:
	// jobs 0002_add_state 2026-12-07 09:30:00
	// acme/jobs true 2026-12-07T09:30:00Z
}

// namesTable is a MySQL table a library relies on comparing byte for byte:
// the table's character set and default collation, and the name column's
// collation, each declared, so auto mode compares them with the live table.
func namesTable() migrate.Table {
	t := sqlb.Table{Name: "job_names"}
	id, name := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "name")
	return mysql.CreateTable(t).
		Column(ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))).
		Clause(mysql.PrimaryKey(id), mysql.ColumnCollate(name, "utf8mb4_bin"), mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_bin"))
}

// Example_movingALibraryCollation is that table on a fresh database.
func Example_movingALibraryCollation() {
	script, err := migrate.Install(migrate.Contribution{Owner: "acme/jobs", Generation: 1, Engines: []migrate.Engine{migrate.EngineMySQL}, Tables: []migrate.Table{namesTable()}})
	if err != nil {
		panic(err)
	}
	for _, st := range script {
		fmt.Println(st.SQL)
	}
	// Output:
	// CREATE TABLE `job_names` (`id` BIGINT NOT NULL, `name` VARCHAR(100) COLLATE `utf8mb4_bin` NOT NULL, PRIMARY KEY (`id`)) DEFAULT CHARSET = `utf8mb4` COLLATE = `utf8mb4_bin`
}

// jobsStatements is the queue's data work that its numbered migration
// 0003_backfill_state did, moved out of it: IsMigration records it as done
// on a database that ran 0003, and runs it on one older than 0003.
func jobsStatements(prefix string) []migrate.Statement {
	t := jobsTable(prefix)
	state := sqlb.Col[string](t, "state")
	return []migrate.Statement{
		migrate.Once("backfill_state", migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(t).Set(sqlb.Set(state, "done")).Where(sqlb.Eq(state, "finished")))).
			IsMigration("0003_backfill_state"),
	}
}

// Example_movingALibraryStatements adds the backfill to the queue's
// contribution, beside the table.
func Example_movingALibraryStatements() {
	c := jobsContribution("")
	c.Statements = jobsStatements("")
	fmt.Println(c.Owner, len(c.Statements))
	// Output:
	// acme/jobs 1
}

// jobsGate is the start-up gate a library's own Start runs before the
// application's first Auto: Check refuses a database Auto would change, so a
// worker of the new release never serves on tables it has not migrated.
func jobsGate(ctx context.Context, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) error {
	err := migrate.Check(ctx, db, cfg, cs...)
	if errors.Is(err, migrate.ErrPending) {
		return fmt.Errorf("acme/jobs: run the application's migrate.Auto first: %w", err)
	}
	return err
}

var _ = jobsGate
