# Moving a library onto auto mode

A library that owns tables, and is used by applications it does not control, moves onto `contrib/migrate`'s auto mode differently from a module inside one application. It no longer runs its own migrations: it returns its tables as a `migrate.Contribution`, and the application makes the one `migrate.Auto` call for every library it uses. This page is what that move took, written from five libraries that made it: an authentication library with plugins, a workflow engine's store, a lease lock, a cache and a file store. They had three kinds of history between them: numbered migrations in a ledger table of their own, numbered migrations through `migrate.Ledger.Apply`, and no ledger at all, only `CREATE TABLE IF NOT EXISTS`.

The mechanics of one module's switch, a module inside one application, are on [Moving from numbered migrations](../moving-from-numbered-migrations.md): declaring the tables, proving the declaration with `migratetest`, adopting in place, the status gate, moving a data step, what adoption writes. This page does not repeat them; it is what a library adds on top, and every snippet is a runnable Example in [`contrib/migrate/moving_library_example_test.go`](../../contrib/migrate/moving_library_example_test.go), the library `acme/jobs`, a job queue whose table takes a prefix, with a retry plugin.

## Contents

- [What the library exports](#what-the-library-exports)
- [Owners](#owners)
- [Declare what each engine made](#declare-what-each-engine-made)
- [Collations](#collations)
- [The old ledger: copy it, do not adopt it in place](#the-old-ledger-copy-it-do-not-adopt-it-in-place)
- [What the application passes to Auto](#what-the-application-passes-to-auto)
- [The lock during the switch](#the-lock-during-the-switch)
- [A numbered release started after a fresh install](#a-numbered-release-started-after-a-fresh-install)
- [Data work from the numbered migrations](#data-work-from-the-numbered-migrations)
- [Plugins: Extend](#plugins-extend)
- [The library's own start-up gate](#the-librarys-own-start-up-gate)
- [Release order](#release-order)
- [What to delete, and what to keep](#what-to-delete-and-what-to-keep)
- [Tests the moves ran](#tests-the-moves-ran)
- [Traps](#traps)

## What the library exports

Each of the five kept its public entry points and changed what is behind them:

- `Contribution(...)` (or `Contributions()` for a library with several owners) returns the tables, and the statements that do data work. It is the only thing a library must export.
- When the library had a ledger, a function returning the `Config.Legacy` entries for it, and one returning the ledger and lock the application should use (below). A `Contribution` carries no `LegacyLedger` of its own, so the application appends them to its `Config`.
- The old `Migrate(ctx, db)` entry point, with the same signature, is now one `migrate.Auto` over the library's own contributions, for an application that runs only this library; an install-script function is `migrate.Install`. There is never a second runner.

## Owners

An owner is a unit that migrates on its own: the library's core, each plugin, each store. Name it after the library's path, and when a configuration lets two instances of the library share one database, a table prefix, a schema or a table name, add `@` and that value, so the two instances are two owners whose generations and rows never mix. The old owner names, if the old ledger had any, appear only inside `Translate` ([below](#the-old-ledger-copy-it-do-not-adopt-it-in-place)). Every owner starts at `Generation: 1`.

```go
func jobsOwner(prefix string) string {
	if prefix == "" {
		return "acme/jobs"
	}
	return "acme/jobs@" + prefix
}
```

## Declare what each engine made

Declare every table as the last numbered release left it on each engine, not as you would write it today, and measure before anything else: a database the last release made must be adopted with no change at all, on every engine the library supports. Every move found its engine-shape traps with that one test, before the rest was built.

```go
func jobsContribution(prefix string) migrate.Contribution {
	t := jobsTable(prefix)
	id, key, state := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "dedupe_key"), sqlb.Col[string](t, "state")
	table := pg.CreateTable(t).
		Column(ddl.Column(id).As(pg.BigSerial[int64]()), ddl.Column(key), ddl.Column(state).Default("queued")).
		Clause(pg.PrimaryKey(id), pg.Unique(pg.TableConstraint{Table: t, Name: t.Name + "_dedupe_key_key"}, key))
	return migrate.Contribution{Owner: jobsOwner(prefix), Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres}, Tables: []migrate.Table{table}}
}
```

What the five had to declare by the name or shape the engine gave it:

| What the old DDL wrote | What to declare |
|---|---|
| `id BIGSERIAL` on Postgres | `pg.BigSerial` (or `pg.Serial`): a `RawType("BIGSERIAL")` creates a table but is refused at adoption, the live column having a `nextval` default |
| an unnamed `UNIQUE` on Postgres | the name Postgres gave it, `<table>_<columns>_key`, the table and the columns cut until the whole fits 63 bytes, the longer first (validation's refusal of the unnamed key names it); an unnamed `CHECK` likewise, `<table>_<column>_check` |
| an unnamed `UNIQUE` on SQLite | a named unique index of the same columns; the plan matches it to `sqlite_autoindex_<table>_<n>` by its columns, since the `CREATE TABLE` gives it no name |
| an inline `UNIQUE` column on MySQL | `mysql.UnnamedUnique`, matched by its columns: MySQL names it after its first column, with `_2`, `_3` in the order an install's statements ran, which differs between installs |
| MySQL table options, column collations | what the library relies on, declared ([Collations](#collations)) |
| a `TEXT` or `BLOB` column with a default on MySQL | the default as usual: `ddl` writes it as `('x')`, the only form MySQL takes on those types, and a later change to it goes by `MODIFY COLUMN` |
| a nullable column with no default | nothing: a new install is `DEFAULT NULL`, and a default the library later drops leaves the column `DEFAULT NULL` too (on MySQL `SET DEFAULT NULL`, since `DROP DEFAULT` would leave it with no default) |

A library supporting several engines declares the table per engine, each with that engine's `CreateTable` builder, usually through one small builder of its own; a key written inside a MySQL `CREATE TABLE` (`mysql.Unique`, `mysql.UnnamedUnique`, `mysql.TableIndex`) is added to a table that exists by `ALTER TABLE … ADD` when a later release declares it. Running these tests on every engine also found DDL that had never worked: a cache whose Postgres table was declared `BLOB` and could not have been created by any release, and an endpoints table over MySQL's row-size limit. A move is the time to find such tables, since the switch now creates them.

## Collations

Two of the five relied on comparing text byte for byte: the file store's records on MySQL's `utf8mb4_bin`, its blob adapter's keys on Postgres's `COLLATE "C"`. A collation the declaration does not state is not changed by auto mode, so declare every one the library relies on, the table's default included on MySQL:

```go
func namesTable() migrate.Table {
	t := sqlb.Table{Name: "job_names"}
	id, name := sqlb.Col[int64](t, "id"), sqlb.Col[string](t, "name")
	return mysql.CreateTable(t).
		Column(ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))).
		Clause(mysql.PrimaryKey(id), mysql.ColumnCollate(name, "utf8mb4_bin"), mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_bin"))
}
```

What auto mode does with them, since `contrib/migrate` v0.1.16:

- **A MySQL table's default.** `mysql.DefaultCharset` and `mysql.TableCollate` describe the table's character set and collation, and a live table with another one is refused, naming both, as is one with a default the release before stated and this one does not (the server's own, `utf8mb4_0900_ai_ci`, aside): an installation adopted with, or drifted to, another default would otherwise pass every run while each column added later takes the wrong collation. No plan changes it, since `CONVERT TO` rewrites every column; the operator does, by hand. `utf8` is read as MySQL 8.4's `utf8mb3`.
- **A column's collation.** A live column collation the definition does not state, other than the one a column stating none gets (the table's default on MySQL, the database's on Postgres), is reported on every run and left in place: someone changed it by hand, and the library learns of it. A declared one is compared, and since `contrib/migrate` v0.1.33 a collation the library's definition changes, or stops declaring, is changed by the run (`ChangeAlterCollation`, breaking, after a check that no two rows of a unique key on the column become equal), while a difference no definition declared is still refused.

Before this the file store checked its fresh tables' collations in tests of its own, because an adoption test could not see a drifted collation; with the declaration that check is the library's declaration, compared on every start.

## The old ledger: copy it, do not adopt it in place

A library with numbered migrations freezes them as history: the list the last numbered release ran, generated once from it and pinned byte for byte by a test, which becomes `LegacyLedger.Known`. Every one of the five then copied its old ledger into a ledger table of the application's, named with `LegacyLedger.Table`, rather than adopting the rows in place. The old table is only read, so a numbered release still running keeps reading its own ledger complete on every database a numbered release made (for one auto mode made, see [below](#a-numbered-release-started-after-a-fresh-install)), and **no bridge release is needed**: the bridge (`contrib/migrate` v0.1.7 or later in every running release) is for in-place adoption, where an old release reads the rows the new one writes, which [Moving from numbered migrations](../moving-from-numbered-migrations.md#step-3-deploy-the-bridge-first) covers.

`Translate` turns each old row into the central ledger's. It renames the old owner, verifies the old checksum against the frozen script while it can (after adoption a baseline row is never verified again), replaces it with `migrate.Checksum`, and rewrites `applied_at` into RFC 3339:

```go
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
```

`jobsHistory`, `oldChecksum` and `rfc3339` are in the Example file: the frozen list, the library's old checksum, and the old time layout read into RFC 3339.

What differed between the moves:

- **Several old owners in one table.** One `LegacyLedger` per new owner, each `Translate` giving its own rows the owner and every other row another owner, which that entry does not adopt. The authentication library moved its identity rows from plugins onto the core this way, and gave the rows of a configuration the application no longer has an owner no entry names, so they are left in the old table rather than judged.
- **Old rows Ledger.Apply wrote.** Only the owner changes; the checksum and the time are already the central ledger's.
- **Several time layouts.** The file store's old ledger had rows in five layouts over its history; its `Translate` parses each.
- **No ledger at all.** The lock and the cache created their tables with `CREATE TABLE IF NOT EXISTS` and recorded nothing. They have no `Legacy`: the first `Auto` finds the table equal to its declaration and adopts it with no change and one state row.

## What the application passes to Auto

An application whose databases were all made by auto mode (no install ever ran a library's numbered release) passes no `Legacy` entry at all and sets `Config.NoHistory` (since `contrib/migrate` v0.1.21), so the library's `IsMigration` steps are accepted without an old ledger and run once on a fresh database. Everything below is for an application that has such databases.

The library hands the application what its one `Auto` needs beside the contributions: the ledger table and lock under the names the numbered releases used, and the `Legacy` entries.

```go
func jobsMigrateConfig(prefix string) migrate.Config {
	return migrate.Config{
		Ledger: migrate.LedgerConfig{Table: prefix + "sqlb_migrations", Schema: "app", Lock: migrate.LockConfig{Name: prefix + "jobs_migrate"}},
		Legacy: []migrate.LegacyLedger{jobsLegacy(prefix)},
	}
}
```

```go
jobs := jobsMigrateConfig("")
cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: jobs.Ledger, Legacy: jobs.Legacy}
contributions := []migrate.Contribution{jobsContribution(""), retryContribution("")}
```

A library whose tables live in a schema of their own puts the ledger beside them with `LedgerConfig.Schema`, and reads its old ledger there with `LegacyLedger.Schema`, so the role the application migrates with needs `CREATE` in that schema only. A library with a table prefix keeps a ledger per prefix; a library with one table can share the application's central `sqlb_migrations`. An application using several libraries that each name a ledger chooses one; the `Legacy` entries of all of them go into its one `Config`.

## The lock during the switch

A numbered release and the first release on auto mode may start at the same moment during a rolling deploy, and they must exclude each other. When the numbered releases took a lock, the simplest way is to keep its name as the new ledger's lock, as `jobsMigrateConfig` does with `jobs_migrate`; the authentication library and the workflow store did that. When the new ledger must lock under another name (it is shared with other libraries, or the library always used the default), name the old lock on the old ledger's entry, `LegacyLedger.Lock` (since `contrib/migrate` v0.1.16), a `LockConfig` built for the engine as the ledger's is, on Postgres `Name`'s advisory key, on MySQL `GET_LOCK`'s name, on SQLite the table `Name_lock`, or a `Locker` of the application's own for a name no `Name` spells. Every run that takes the ledger's lock (`Auto`, `AdoptLedger`) also takes it, after the ledger's and in the order of `Config.Legacy`, for as long:

```go
func jobsLegacyLocked(prefix string) migrate.LegacyLedger {
	legacy := jobsLegacy(prefix)
	legacy.Lock = migrate.LockConfig{Name: prefix + "jobs_migrate"}
	return legacy
}
```

Measured on a fresh MySQL 8.4 database, a numbered release of the file store and its first auto-mode release, started together without it, failed every round, one of the two finding the table the other had just made (error 1050). Keep the entry's `Lock` while a release that takes the old lock may still start.

A library that only ran `CREATE TABLE IF NOT EXISTS` had no lock: its old release and the new one racing on a fresh database was measured harmless on Postgres and SQLite, 0 failures in 40 rounds, since the statement does nothing when the table is there. On MySQL the default lock is per database since `contrib/migrate` v0.1.15; a release before it took the plain table name, so set `Lock.Name` to that name when such a release may still start.

## A numbered release started after a fresh install

A database auto mode made fresh has an old ledger that records nothing, since adoption only reads it. A numbered release started there afterwards, a rollback or a replica not yet replaced, runs every numbered migration over the tables auto mode made, and the first plain `ADD COLUMN` fails on the column already there. The file store hit it on SQLite (its Postgres and MySQL statements happened to be guarded); the authentication library's numbered migrations add columns unguarded on every engine. The same holds on a database a numbered release made before its last migration, which auto mode then brought forward: the old ledger lacks the later migrations.

`LegacyLedger.Complete` (since `contrib/migrate` v0.1.18) keeps the old ledger complete: every run of `Auto` that leaves the owner as its definitions declare records, before the owner's state row, each `Known` migration the old table does not hold, in the form the numbered releases wrote, creating the table first when it is not there, and a baseline row in the central ledger beside it so the next adoption changes nothing. `Row` is `Translate`'s inverse, the row those releases wrote for a migration, which validation checks against `Translate` for every `Known` migration before a connection is used; `Create` is the table as they made it:

```go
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
```

`oldTime` is `rfc3339`'s inverse, in the Example file with it.

- **A table `Ledger.Apply` wrote.** With no `Translate`, `LegacyCompletion{}` writes `Ledger.Apply`'s rows and creates the table as it does. With a `Translate` that only renames the old owner, as the workflow store and the file store's later ledger have, `Row` gives the old owner back and keeps `migrate.Checksum` and RFC 3339.
- **A table of the library's own runner.** `Row` writes its checksum and time layout, and `Create` its `CREATE TABLE`, which that runner otherwise runs itself.
- **Several old owners in one table, or several tables.** Each `LegacyLedger` completes its own owner's rows; one table is created once.
- **In place.** `LegacyCompletion{}` writes only the central baseline rows, which the bridge `Ledger` counts as applied.
- **A migration only an option ran.** The file store's access-control plugin has a numbered migration only its per-level option added. `Made` (since `contrib/migrate` v0.1.19) leaves it out while the option is off, so a numbered release with the option off, which does not list it, is not told of it. A row completing wrote never counts for `IsMigration`, so the option's statement still runs when an application turns the option on later.

Opt in only when the contribution makes everything `Known` did: the tables as the last numbered release left them (or later), and its data work as `IsMigration` statements. The rows are written under the ledger's lock and every `LegacyLedger.Lock`, so keep the old lock named while a numbered release may start. While `Complete` is set the old table exists on every database, and one dropped by hand comes back on the next start; drop `Complete` with the old lock, once no numbered release may start. It is ledger bookkeeping: `OwnerStatus.Completing` lists what a start would write, `Result.Completed` what it wrote, and `Check` passes without it, so the release that adds it completes every database an earlier auto-mode release made fresh on its first start, writing no state row. Whether the numbered release can then serve on what later auto-mode releases changed is the rollback question of [Release order](#release-order).

## Data work from the numbered migrations

A numbered migration that changed rows becomes a statement of the contribution, recorded as done on a database that ran the migration and run on one older than it:

```go
func jobsStatements(prefix string) []migrate.Statement {
	t := jobsTable(prefix)
	state := sqlb.Col[string](t, "state")
	return []migrate.Statement{
		migrate.Once("backfill_state", migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(t).Set(sqlb.Set(state, "done")).Where(sqlb.Eq(state, "finished")))).
			IsMigration("0003_backfill_state"),
	}
}
```

DDL that is not a table's declaration, a configuration-dependent index drop the file store had, is a `Once` too, marked `.Idempotent()` for MySQL, where DDL commits as it runs. A statement that writes another owner's table, an application's step that copies its own rows into the library's table, makes the application's contribution name the library's owner in `After` (since `contrib/migrate` v0.1.20), or a fresh database runs it before that table exists whenever the application's owner sorts first by name. Go work is a `Step`, which cannot be marked `IsMigration`: on the workflow store a Go backfill runs once on every database that switches, so write such a step to be harmless on rows already done. None of the five needed a bare `DoneBy`.

## Plugins: Extend

A plugin that adds a column or an index to its library's table is an owner of its own and declares them with `Extend`; the table stays the library's, and the plugin's columns are created after it and recorded under the plugin:

```go
func retryContribution(prefix string) migrate.Contribution {
	t := jobsTable(prefix)
	owner := "acme/jobs/retry"
	if prefix != "" {
		owner += "@" + prefix
	}
	return migrate.Contribution{Owner: owner, Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres},
		Extend: []migrate.TableExtension{{Table: t, Columns: []ddl.ColumnSpec{ddl.Column(sqlb.Col[int64](t, "attempts")).Default(0)}}}}
}
```

The authentication library used `Extend` for its plugins' columns, and declared the columns and indexes its own configuration derives (identity uniqueness, the application's extra user columns) under the core owner instead, so a fresh install creates them with the table. On SQLite a change that rebuilds the table, the core's or a plugin's, is made from every owner's declaration of it, so neither drops the other's columns; a plugin's default or `NOT NULL` changed in the same release is made by the same rebuild, and a plugin's type change in the same release as the core's change is refused until one of them is out.

A library with plugins of its own keeps working for third-party plugins: the authentication library added a declaring interface beside its old migration interface, and a plugin that still returns numbered migrations has them in `Contribution.Migrations`; the file store, whose plugins all live in its repository, replaced the old interface.

## The library's own start-up gate

A library whose workers start on their own, apart from the application's start, checks the database before serving: `migrate.Check` refuses one `Auto` would change, so a worker of the new release never serves on tables nobody migrated yet.

```go
func jobsGate(ctx context.Context, db *sql.DB, cfg migrate.Config, cs ...migrate.Contribution) error {
	err := migrate.Check(ctx, db, cfg, cs...)
	if errors.Is(err, migrate.ErrPending) {
		return fmt.Errorf("acme/jobs: run the application's migrate.Auto first: %w", err)
	}
	return err
}
```

Before the first `Auto` a statement marked `IsMigration` that the old ledger shows done is only recorded, which `OwnerStatus.Recording` lists and `Check` passes (since `contrib/migrate` v0.1.14); on an earlier version the gate reports it as pending on the database the last numbered release left. A library that pins an earlier version and asks applications to gate with `Check` raises its pin.

## Release order

1. Every `sqlb` gap a move finds is fixed in `sqlb` first, the root released before `contrib/migrate`, and the library requires the released versions; the five moves raised their requirement several times in one pull request rather than keep a stand-in.
2. The library's switch release: contributions, the frozen history, the `Legacy` entries, the gate, and the old `Migrate` as one `Auto`. Its release note tells applications the one thing they must do, append the library's `Legacy` entries and use its ledger, and that the release runs on databases any earlier release made.
3. Releases before the switch need nothing when the old ledger is copied: they read their own table. A numbered release started after the switch, a rollback, finds its own ledger complete for the same reason and runs nothing, on a database auto mode made too when the `Legacy` entries set [`Complete`](#a-numbered-release-started-after-a-fresh-install); whether it can serve on what the switch release changed is the question every rollback asks, so keep the switch release to the tables as the last numbered release left them and change them in the release after. Rolling back between two auto-mode releases is refused when the newer one recorded a breaking change (`NewerRefuseBreaking`, the default).

## What to delete, and what to keep

Delete the library's own migration runner, its ledger code, its lock code and every hand-written `CREATE TABLE`. Keep the frozen history (it is `Known`), the old checksum function while old rows use it (`Translate` verifies with it), and the public entry points with their signatures. Stand-ins for a `sqlb` gap, kept while the fix was built, go when the release lands. The old ledger table itself stays in each database as the way back; an application drops it after its rollback window with `ledger drop-source`, and `ledger split` writes it back if an older release must run again, which for a `Translate` needs `Complete.Row` ([After adoption](./after-adoption.md)).

## Tests the moves ran

On every engine the library supports:

- a database the last numbered release made, with rows: adopted with no change, one state row per owner, a second start writing nothing;
- a fresh install, and the same with a prefix, a schema or a custom table name;
- the last numbered release started after a fresh install and after the switch adopted its database: it applies nothing (with `Complete`), each order run one after the other, never raced;
- the application's one `Auto` with the library's contributions beside an application owner;
- `PlanDB` or `Check` empty before and after the first start;
- `migratetest`'s generations golden per owner;
- each adoption guard broken with the package still compiling, and a named test failing: the `Known` list, the checksum verification, the owner rename, the time conversion, the `Legacy` entry, the instance suffix. Two moves found a guard nothing failed for and wrote the stronger test.

## Traps

- A test harness that resets a shared database by table-name prefix missed a plugin's tables; reset every owner's tables.
- Validation of names in the library's own code (a 31-character pattern) refused names earlier releases had created; allow what the engines allow, 63 bytes on Postgres.
- A table adopted with a nullability other than its declaration is refused; a test that loosens a table after creating it must declare it loosened.
- On Postgres a library relying on byte order (`COLLATE "C"`) or on MySQL `utf8mb4_bin` gets a report, not a change, for a column whose collation drifted; the declaration is what a new install gets.
- Upper-case table names are refused unless the contribution's `Engines` is Postgres alone, where every name is quoted.
