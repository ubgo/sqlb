# `contrib/migrate` — ordering and running DDL

```go
import "github.com/ubgo/sqlb/contrib/migrate"
```

Brings a live database to the tables every library declares, in one call an application makes before it serves ([Auto mode](#auto-mode)), recording each change in one central ledger. Beneath that it orders several packages' tables so foreign keys resolve, from either the [`ddl`](../../docs/ddl/README.md) statements a library already writes or a [`schema`](../../docs/schema/README.md) declaration, and runs a `ddl.Script` the way its flags say.

It exists as much to prove that `schema` carries its weight as to be used. A schema is only worth describing if something can act on the description without knowing who wrote it, and this package acts on a `Set` assembled from packages that never imported each other.

## Contents

- [Example](#example)
- [Auto mode](#auto-mode)
- [Versioned mode](#versioned-mode)
- [Moving from numbered migrations](#moving-from-numbered-migrations)
- [Start-up gate](#start-up-gate)
- [The command line](#the-command-line)
- [Installing from DDL](#installing-from-ddl)
- [Running a script](#running-a-script)
- [A ledger and a lock](#a-ledger-and-a-lock)
- [The transaction model](#the-transaction-model)
- [Use](#use)
- [Types](#types)
- [Indexes](#indexes)
- [Engines](#engines)
- [Checksums](#checksums)
- [Generations](#generations)
- [Contributions](#contributions)
- [Statements and steps](#statements-and-steps)
- [What auto mode changes and refuses](#what-auto-mode-changes-and-refuses)
- [Retiring and dropping](#retiring-and-dropping)
- [Pruning an owner's leftovers](#pruning-an-owners-leftovers)
- [Lint](#lint)
- [Extending another owner's table](#extending-another-owners-table)
- [Moving a table to another owner](#moving-a-table-to-another-owner)
- [Extensions](#extensions)
- [Native enums](#native-enums)
- [Why this is a separate module](#why-this-is-a-separate-module)

## Example

[`enginetest/acme`](enginetest/acme/doc.go) is a whole application written with what this module ships, and `go test` runs it. Each module declares its tables once, as the `pg.CreateTable` and `sqlite.CreateTable` builders it already writes, with their indexes and comments, and returns them as a `Contribution`:

- `widgets`, a module in two releases: the second adds a nullable column and raises the module's generation;
- `orders`, a module switching from two numbered migrations, with a `Once` backfill of a new column;
- `search`, a Postgres-only plugin whose trigram index needs `pg_trgm`;
- `app`, the one list of contributions and the one `Config`: `Legacy` names the rows orders' numbered migrations left, `Extensions` declares `pg_trgm` for the plugin;
- `cmd/migrate`, the [command line](#the-command-line) embedded with `cli.Main` in ten lines.

The `acme` package's `Example` is the whole flow on Postgres, and prints what each start applied. It starts from the database the last numbered release left, with three orders. The release that switches adopts the two migration rows, creates `pg_trgm`, adds orders' status column, its check and a comment, creates widgets and the plugin's table after it, and runs the backfill once over the two paid orders. The next release adds the column, and a later start applies nothing. With `SQLB_PG_DSN` set it runs in a database of its own, created and dropped by the test; without it, it prints a `SKIPPED` line. The `app` package's `Example` is the first start on SQLite, and always runs.

The snippets on this page each show one piece; the example is where they meet.

## Auto mode

Each library hands the application its tables as a `Contribution` ([Contributions](#contributions)), and the application makes one call before it serves:

```go
cfg := migrate.Config{Dialect: pg.Dialect{}, Direct: directDB, Report: slog.Default()}
res, err := migrate.Auto(ctx, db, cfg, widgets.Contribution(), orders.Contribution())
```

`Auto` compares every owner's definitions with the live database and applies the safe changes, recording each in one central ledger ([the example](#example) is this call in a whole application). It validates every contribution before it uses a connection, brings the ledger table to its current shape, creates the extensions the application declares and the database lacks ([Extensions](#extensions)), and then takes each owner in foreign-key order:

1. It judges this release's generation against the ledger's ([Generations](#generations)). For an older release it changes nothing for the owner, reports what differs, and starts or refuses under `Config.Newer`.
2. It runs the owner's hand-written migrations that the ledger has not recorded, each as one change, then plans the owner again, so the definitions are compared with what the migrations made.
3. It reads the owner's tables, and its native enums, from the catalogue and diffs them with its definitions; the enums' changes, a type created or a label added, run before the table changes, since a column may use them ([Native enums](#native-enums)) ([What auto mode changes and refuses](#what-auto-mode-changes-and-refuses)). An object a `Rename` hint names is renamed first, by changes of their own, and the owner planned again ([Renames](#what-auto-mode-changes-and-refuses)). On Postgres the ledger, the catalogue and the engine's answers for one plan are read in one `REPEATABLE READ` transaction that is rolled back, so the plan is the database at one moment ([Planning from one snapshot](#the-transaction-model)).
4. It applies each change through the change runner ([The transaction model](#the-transaction-model)): one transaction per change with its ledger row, the ledger read again under the lock first. When another process recorded a row since the plan, nothing runs and the owner is planned again, finding less or nothing to do.
5. It runs the owner's statements and Go steps the ledger does not record as run, after the definitions' changes, in the order written, each as one change ([Statements and steps](#statements-and-steps)).
6. It writes the owner's state row last, and only when the owner's definitions or generation moved, so a second run with nothing to do applies nothing and writes no row.

Under `Config.AllowDrop`, once every owner is done, it drops what the owners retired and the database still has ([Retiring and dropping](#retiring-and-dropping)).

Two processes that start together take turns change by change, and the second finds the work done. `Auto` stops at the first owner it cannot bring to its definitions, with what it applied before in its `Result`:

- `ErrRefused` names the owner and every refusal, and none of that owner's changes ran; for a refused drop it names every refused drop, and no drop ran.
- `ErrNewerDatabase` or `ErrUnknownMigration` means a newer release migrated the database, under `Config.Newer`.
- `ErrExtensionPrivilege` means the role may not create an extension `Config.Extensions` declares; the error names the statement a superuser runs, and no owner ran. An extension the database has in another schema or below its version is `ErrRefused` under the owner `app`, before any owner.
- Otherwise it is the error of the change that failed, whose transaction rolled back: `ErrLockTimeout`, `ErrValueDoesNotConvert` for a type change under `AllowTypeChange` over a value that does not convert, `ErrDuplicateKeys` for a unique index over a key held twice, `ErrColumnHoldsNull` for a column made `NOT NULL` over a row holding `NULL`, `ErrOrphanRows` or `ErrCheckViolated` for a foreign key or check over rows it would refuse, `ErrColumnDrifted` for a change that restates a column (MySQL `MODIFY COLUMN`, Postgres `SET DATA TYPE`) whose collation or unmodelled attributes changed after it was planned, or the database's own error.

Every change before the stop is applied and recorded, and the next run continues from there. Nothing is retried.

**`Config`.** One `Config` serves `Auto`, `PlanDB`, `Check`, `Inspect` and `AdoptLedger`, so a plan is made exactly as the run would make it. Its zero value is the default, apart from `Dialect`.

| Field | What it is | Zero value |
|---|---|---|
| `Dialect` | the database's dialect: Postgres, SQLite or MySQL | required |
| `Ledger` | `LedgerConfig{Table, Schema, Lock}`: the ledger table, the schema it lives in (Postgres and MySQL) and the lock that serialises runs on it | `DefaultLedgerTable` where an unqualified name resolves, under the engine's default lock named after the table (on MySQL, the connection's database's own) |
| `Legacy` | the application's old ledgers, `[]LegacyLedger`, whose rows every call counts as baseline rows and `Auto` adopts ([Moving from numbered migrations](#moving-from-numbered-migrations)) | none |
| `Extensions` | every extension the database needs, `[]Extension{Name, Schema, AtLeast}`, declared once for every library that requires one; Postgres only ([Extensions](#extensions)) | none: a contribution that requires one is refused |
| `Direct` | a pool that reaches Postgres without a transaction pooler, for a change that cannot run in a transaction | none: such a change is refused with `ErrPoolerNeedsDirect` |
| `LockTimeout` | how long a Postgres change waits for a lock on a table it changes | `DefaultLockTimeout`, five seconds |
| `AllowTypeChange` | change a Postgres column's type in a way that is not a widening, after checking every value converts | off: such a change is refused |
| `AllowDrop` | drop, on Postgres, the objects a contribution retired that the database still has, at the end of the run ([Retiring and dropping](#retiring-and-dropping)) | off: a retired object is reported and left in place |
| `Newer` | what to do at an owner for which the database is newer than this release | `NewerRefuseBreaking` |
| `DryRun` | plan and report, change nothing | off |
| `Report` | a `*slog.Logger` that gets one line per change, legacy row adopted, finding and older owner, and one at the end | nothing reported |
| `Clock` | the time a ledger row records as `applied_at` | `time.Now` |

The lock's name defaults to the table's (decision A11), `<schema>.<table>` when `Ledger.Schema` is set. Two runs on one ledger therefore exclude each other, and runs on different ledgers do not, a ledger of the same name in another schema included. On MySQL, whose `GET_LOCK` names belong to the server and not to a database, a ledger with no `Schema` is in the connection's database, so its default lock is that database's own (`MySQLNamedLock{PerDatabase: true}`): the name is the table's first 47 characters, `@` and 16 hex digits of a hash of the table and `DATABASE()`, and two applications on one server, each in a database of its own, never wait on each other's runs. In SQL, the name a run in the current database holds is `CONCAT(LEFT('sqlb_migrations', 47), '@', LEFT(SHA2(CONCAT('sqlb_migrations', CHAR(0), DATABASE()), 256), 16))`, which `IS_USED_LOCK` takes. A `Lock.Name` the application sets is used as it is, server-wide. Up to v0.1.14 the MySQL default was the plain table name, shared by every database on the server; a release before and one after this change take different names and do not exclude each other, so an application that ran `Auto` on MySQL with the default lock lets the instances of the older release finish starting before the first instance of the newer one migrates, or keeps the old name with `Lock.Name: "sqlb_migrations"`. `TestAuto_MySQLDefaultLockIsPerDatabase` (8.4) holds a run part-way in one database and runs a second database with `LockNoWait`, which applies, and the first database again, which is `ErrLocked`. An application moving from its own `Ledger` sets `Ledger.Lock.Name` to the key that ledger was locked by. The release that still calls `Ledger.Apply` and the one that calls `Auto` then exclude each other during the switch.

**The ledger in a schema.** `Ledger.Schema` puts the ledger beside tables that live in a schema of their own, so the role that runs `Auto` needs `CREATE` on that schema only, not on the schema its search path names; that is all a library's own start-up needed before it moved to auto mode. On Postgres it is a schema, on MySQL a database (the run may then connect with no default database at all). The schema must exist: a run creates the ledger table in it, never the schema. `Table` stays a bare name, so a prefixed ledger is `LedgerConfig{Schema: "app", Table: "wf_sqlb_migrations", Lock: LockConfig{Name: "app.wf_migrate"}}`, keeping the lock key every earlier release took. SQLite has no schemas (an attached database belongs to one connection, and a run opens connections of its own), so a `Schema` there is refused with `ErrInvalid` before anything is read. MySQL takes a lock name of at most 64 characters and refuses a longer one when the lock is taken (error 4163); a long schema and table name then need a shorter `Lock.Name`. A ledger moved into a schema starts empty: name the old one in `Config.Legacy` (with its own `Schema` when it is in one) and the first run adopts its rows. `TestLedgerSchema_Postgres` (17 and 18) runs as a role with `CREATE` on its schema alone, which fails without `Schema` and runs, plans, checks, inspects and adopts with it; `TestLedgerSchema_MySQL` (8.4) does the same as a user with rights on one database, connected with none.

**What a run returns.** `Result.Applied` is every change applied, in order, as `Changes`. `Result.Adopted` is every row adopted from `Config.Legacy`. `Result.Completed` is every migration recorded in a legacy ledger that lacked it (`LegacyLedger.Complete`). `Result.Findings` is everything left in place and reported:

- objects no definition declares;
- retired objects the database still has, when `AllowDrop` is off;
- hand-written migrations whose script changed after they ran, and `Once` statements whose text did;
- what differs at an owner this release is older for;
- the refusal the run stopped on, when it stopped on one.

`Result.Older` is every owner this release is older than the database for, as an `OwnerBehind`. Each `Change` carries:

- its `Owner` (`app` for an extension the application declares);
- its `Kind` (the zero `ChangeKind` for a hand-written migration, a statement or a step);
- its `Object` path (`migration "<name>"`, `statement "<name>"` or `step "<name>"` for those);
- its `Effect`, `Generation` and `Detail`;
- whether it `Rewrites` the table;
- its `Script`.

`Changes.SQL()` is every statement in order. `Changes.Text()` is the plan as a person reads it:

```text
acme/widgets generation 2
  table "widgets" column "color": add column, nullable
    ALTER TABLE "widgets" ADD COLUMN "color" text NULL
```

**Planning without applying.** None of these three takes a lock, creates the ledger or writes a row. They run beside a live application, on a database that was never migrated, and with a read-only role.

- `PlanDB(ctx, db, cfg, cs...)` returns the `Changes` `Auto` would apply, and the error it would stop with. It plans the definitions against the database as it is before any pending hand-written migration runs, while `Auto` plans them again after the migration. `Auto`'s plan can therefore be shorter.
- `Check` is the gate for a server that does not migrate. It fails with `ErrPending`, listing the changes, when the database is behind this release, and with `PlanDB`'s error when `Auto` would refuse. A database that a newer release migrated additively passes. So does one that needs only ledger rows written: the state row, the rows `Config.Legacy` would adopt or record in a legacy ledger (`Complete`) and the statements `Auto` would record without running leave the schema and the data as they are, so they are not in `PlanDB` and `Check` does not fail on them.
- `Inspect` returns an `OwnerStatus` per owner. Each one holds:
  - this release's generation and the one recorded;
  - whether the database is newer, with its breaking changes and the hand-written migrations this release does not list;
  - the owner's ledger rows, and the changed migrations and `Once` statements (`statement/<name>`);
  - `Adopting`, the rows `Config.Legacy` would adopt, which the status already counts as baseline rows;
  - `Completing`, the `Known` migrations `Auto` would record in a legacy ledger that lacks them (`LegacyLedger.Complete`); not in `Pending`;
  - `Recording`, the `Once` statements `Auto` would record without running, because the migration that did their work is recorded or about to be adopted (`DoneBy`, `IsMigration`); they are not in `Pending`;
  - the pending changes and the findings;
  - the `Refusal` `Auto` would stop with.

  `StatusOf` folds them into the one `Status` a start-up version gate reads ([Start-up gate](#start-up-gate)).

  Unlike `PlanDB`, `Inspect` goes on past a refused owner. When `Config.Extensions` declares any, the first status is the owner `app`: its extension rows, the extensions `Auto` would create and the refusal it would stop with before any owner.

`Config.DryRun` makes `Auto` itself plan and report without changing anything, under the same rules.

A typical deploy runs `Auto` in a release job and starts its servers with `Check`, so a server never runs against a schema older than its own definitions.

**Hand-written migrations.** `Contribution.Migrations` run before the owner's definitions, in their order, each in a change of its own. Each is recorded as a `migration` row under its name, the same row `Ledger.Apply` writes, so a library can move from `Ledger.Apply` to a contribution and keep its history. If a migration's script changed after it ran, the run reports it as a finding and leaves it as it ran; it does not refuse. If the ledger records a migration the contribution does not list, a newer release wrote it. The owner is then treated as older, and the run refuses with `ErrUnknownMigration` unless `Config.Newer` is `NewerAllow`. A baseline row, which `AdoptLedger` makes ([Moving from numbered migrations](#moving-from-numbered-migrations)), is never judged unknown, and counts as applied for a listed migration of the same name without its checksum being compared.

**What it makes on each engine.** On Postgres auto mode makes every kind of change in its closed set: tables, columns, indexes, defaults, nullability, types, foreign keys and checks, comments, renames from hints, drops of what an owner retired, and the extensions the application declares. On SQLite it makes every kind, most by rebuilding the table from its declaration ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)). On MySQL it makes every kind too, each by a plain statement, a column's changes by one `MODIFY COLUMN` restating it from its declaration ([MySQL's changes](#on-sqlite-and-mysql-phase-2); [what it changes and refuses](#what-auto-mode-changes-and-refuses)). On every engine a primary key, an identity or a generated expression that differs, and a foreign key changed after the owner declared it, are refused rather than changed in place; a column's collation is changed when its definition's changed, and a collation no definition declared is refused ([what it changes and refuses](#what-auto-mode-changes-and-refuses)).

The ledger's own API (`Ledger.Apply`, `Adopt`, `Script`, `Applied`) stays for an application that runs its migrations itself. Per ADR-0003 there is no migration directory, no file loader and no down migration; the command line is a package the application embeds in its own binary ([The command line](#the-command-line)), not a tool of its own.

**Tests.** `enginetest` drives `Auto`, `PlanDB`, `Check` and `Inspect` only through the exported API. It runs on Postgres 17 and 18, SQLite and MySQL 8.4. `TestAuto_AdoptsInlineUniqueKeys` makes two tables with `token_hash ... NOT NULL UNIQUE` inline, as an older release wrote them, and two keys sharing a first column on one, checks the names each engine gave the keys' indexes, and adopts them with no change and one state row (keys named on SQLite and Postgres, unnamed on MySQL, declared in the other order than made), then a second run writes nothing; the same declaration on an empty database creates the tables and its second run is silent. `TestNamesUnique_AreTheEngines` measures the index-name namespace each engine keeps. Removing the per-table scope on MySQL, the MySQL match by columns and the SQLite autoindex match each fails it on its engine.

- Two owners on an empty database apply one table each, then a state row each. The test reads the rows back with SQL of its own: name, seq, generation, effect, detail, checksum, `applied_by` and the fixed clock's `applied_at`. A second run applies nothing and writes no row, and `PlanDB`, `Check` and `Inspect` agree with it.
- A dry run creates no table, not even the ledger.
- Hand-written migrations run first. One whose second statement fails leaves no row and, where DDL is transactional, nothing of its first. An edited migration is a finding. An unknown one refuses with `ErrUnknownMigration`, or is listed in `OwnerBehind.Unknown` under `NewerAllow`. A migration that adds a declared column leaves only its own row and the state row.
- A run started while another session holds the migration lock is seen trying for it. It waits, and once the lock is released it applies its change.
- On Postgres, another process adds the run's column and records it between the plan and the change. The run finds the ledger moved under the lock, applies nothing of its stale plan, plans again and writes only its state row.
- Two releases share one database. The older one changes nothing, writes no row, passes `Check` and reports the column it does not declare. A breaking row written by hand as a newer release would write it makes the older release refuse, and `Inspect` shows the refusal.
- On SQLite, two processes start on one fresh WAL file.
- Behind PgBouncer 1.25 in transaction mode, three processes start while a direct session holds the lock. All three wait, and between them each table is created once and each state is recorded once.
- Every kind of change has an engine case, `TestChange<Kind>_<Engine>`, on each engine that makes it, as the ratchet asks ([What auto mode changes and refuses](#what-auto-mode-changes-and-refuses)).

The generation rule, the fingerprint check, the unknown-migration rule, the state row written only when the state moved, and the replan after hand-written migrations were each broken with the package still compiling, and each failed a named test.

## Versioned mode

Versioned mode is auto mode's plan written down: `migrate.Diff` plans the contributions against the state a directory of generated Go files reaches, folded in memory with no database, and writes the next file, each operation with its SQL rendered now; `migrate.CheckFiles` is the CI gate; `migrate.Up` applies the pending files as written, each operation in its own transaction with the ledger row `Auto` writes for it, and a row of kind `file` counting its progress; `migrate.Rebase` writes a merged branch's file again after the target's. There is one planner, and `Up` writes the rows `Auto` writes, so switching between the modes needs nothing but a different call; the engine tests require the two to leave the same tables and ledger after every generation on every engine. The guide is [Versioned mode](../../docs/migrate/versioned.md).

## Moving from numbered migrations

A library used by applications it does not control has more to do than a module of one application: owners per instance, the `Legacy` entries and ledger it hands the application, the lock during the switch, plugins and its own start-up gate. [Moving a library onto auto mode](../../docs/migrate/moving-a-library.md) is that move, written from five libraries that made it; this section and [Moving from numbered migrations](../../docs/moving-from-numbered-migrations.md) are the mechanics both share.

A module whose tables were made by numbered migrations has their rows in a ledger: in the central `sqlb_migrations`, written by `Ledger.Apply` under its owner, or in a ledger table of its own. Once it declares its tables and stops listing the migrations, `Auto` judges those rows migrations a newer release ran and refuses (`ErrUnknownMigration`). Adopting turns them into baseline rows, which record that the migration ran and are never judged unknown. The application names its old ledgers once, in `Config.Legacy`, and every call reads them there:

```go
cfg := migrate.Config{Dialect: pg.Dialect{}, Legacy: []migrate.LegacyLedger{{Owner: "acme/shop"}}}
res, err := migrate.Auto(ctx, db, cfg, shop.Contribution())
```

- **`Auto`** adopts, owner by owner: before it changes anything else for an owner, it records the rows that owner's entries would adopt, under the ledger's lock in one transaction, and plans the owner again from the adopted ledger. `Result.Adopted` lists them. A start with nothing left to adopt takes no lock and writes nothing for it. It adopts once per owner per run; a row a legacy ledger gains meanwhile is the next start's.
- **`Inspect`, `PlanDB`, `Check`, `StatusOf`, a dry run and the command line's `status`** count the rows the entries would adopt as baseline rows already, through the same judgement `Auto` makes after adopting, and write nothing, so an application that gates its start on status before it migrates passes on the database its numbered migrations made. `OwnerStatus.Adopting` is the adoption's dry run. An adoption is not a change to the schema, so it is not in `Changes` and `Check` does not fail on it. Nor does a data step that moved into a `Once` statement with `DoneBy` or `IsMigration`: where the old ledger records the migration it came from, `Auto` records the statement without running it, and every read-only call lists it in `OwnerStatus.Recording`, not in `Pending` ([Statements and steps](#statements-and-steps)).
- **`AdoptLedger(ctx, db, cfg)`** is the adoption alone, every entry at once in one transaction, for a release job that adopts as a step of its own.

Each entry must name the owner of a contribution; a misspelt owner is refused before the database is read.

A `LegacyLedger` names one source and the owner its rows are recorded under:

| Field | What it is |
|---|---|
| `Table` | the ledger table to copy from, read through its four original columns (`owner`, `name`, `checksum`, `applied_at`) and never written; a table missing any of them is refused, naming them (SQLite would otherwise read a double-quoted name that is no column as a string, and adopt rows owned by the text `owner`); empty means the central ledger itself, whose rows of `Owner` are converted in place; a table that is not there adopts nothing |
| `Schema` | the schema `Table` is in (Postgres, MySQL: a database); empty is where an unqualified name resolves. Only with a `Table`, and refused on SQLite. The same schema and table as the central ledger is refused as the ledger itself; an unqualified `Table` beside a ledger in a schema is taken as another table, so keep the search path off the ledger's schema while one is adopted |
| `Owner` | the owner the rows are recorded under, the contribution's owner; required |
| `Known` | optional, `[]Migration`: the numbered migrations this release knows the old ledger may hold, with their scripts as they ran (the list the module deleted). Given, only rows it names are adopted, each checked against `Checksum(m.Script)` once, when it is adopted; any other migration row of the owner is reported as a migration a newer release ran (`OwnerStatus.Unknown`, `ErrUnknownMigration`) instead of being adopted silently. It also lets validation check `DoneBy` and `IsMigration` names. Empty adopts every row of `Owner`, as before |
| `Translate` | `func(LegacyRow) (LegacyRow, error)`, for a table whose rows are not what `Ledger.Apply` writes: it returns each row with the contribution's owner, `Checksum` of the migration's script and `applied_at` in RFC 3339, and verifies the old checksum while the old scripts exist; a row it gives another owner is left for that owner's `LegacyLedger`, and an error stops the adoption; nil takes the rows of `Owner` as they are; refused in place; it runs on every plan while there are rows to adopt, so it must give the same row each time |
| `Lock` | optional, a `LockConfig`: the lock the releases that wrote this ledger took, when it is not the central ledger's. Every run that takes the ledger's lock (`Auto`, `AdoptLedger`) takes it too, after the ledger's and in the order of `Config.Legacy`, for the whole time it holds the ledger's, so a numbered release starting beside the first auto-mode release waits for it, or it for them. Built as the ledger's: on Postgres `Name`'s advisory key, on MySQL `GET_LOCK`'s `Name`, on SQLite the table `Name_lock`; a `Locker` of the application's own for a name no `Name` spells (a MySQL name derived from `DATABASE()`). A zero `Wait` takes the ledger lock's. The zero `LockConfig` and `LockNone` take none; one that builds the same lock as the ledger's or an earlier entry's is taken once (on Postgres one advisory key whatever its kind; on MySQL a `Name` equal to the ledger table's is the server-wide lock releases before v0.1.15 took, not the ledger's per-database one, and is taken). Keep it while a release that takes it may still start; a lock that is not a `TxLocker` beside the default Postgres lock makes the run hold both for the whole run, as `LockSession` does. Measured on MySQL 8.4 without it: a numbered release and `Auto` started together on a fresh database fail every round (error 1050, the table the other just made); `TestAuto_LegacyLockSerialisesANumberedReleaseOnMySQL` races them ten times with it, and `TestAuto_LegacyLockExcludesTheNumberedRelease` holds the old lock on every engine |
| `Complete` | optional, `*LegacyCompletion`: keep this ledger complete for the numbered releases that still read it (below). Needs `Known`. `Row func(m Migration, at time.Time) (LegacyRow, error)` is the row those releases wrote for `m` in `Table` (their owner, their checksum, their time layout), which validation requires `Translate` to turn back into the central ledger's row for every `Known` migration; nil writes `Ledger.Apply`'s row and is refused beside a `Translate`. `Create []string` is the table's `CREATE` as those releases ran it, used when the table is not there; empty creates it as `Ledger.Apply` creates its ledger. `Made func(Migration) bool` (since v0.1.19) leaves out a `Known` migration the contribution, as configured, does not make (one only a plugin option's releases ran); nil makes them all. In place, `Row` and `Create` stay empty |

Everything runs under the ledger's lock, in one transaction after the ledger table is brought to its current shape:

- **In place**, each of the owner's migration rows becomes kind `baseline` with the detail `adopted in place`; its name, checksum, `applied_at`, sequence and generation stay, so readers of the original four columns, and the bridge `Ledger`, which judges only migration rows, see nothing they would refuse.
- **From a table**, each row is inserted as kind `baseline` at the next sequence number, oldest first, with no generation and the detail `adopted from <table>`. A row already in the ledger with the same checksum is skipped; another checksum is `ErrChecksumMismatch`, naming both, and nothing is recorded.

**Known.** Without `Known`, adoption cannot tell a numbered migration of the release the module switched in from one a newer numbered release ran, so it turns every migration row of the owner into history. No release after the switch writes numbered rows, so this only matters when the switch is rolled back past a numbered release, but nothing would say so. With `Known`, a row it names is adopted only when its checksum is the one `Checksum` gives the script `Known` holds, and a mismatch is `ErrChecksumMismatch` with nothing of the owner adopted. A row it does not name is left alone: in place it stays a migration row, judged as any migration row the release does not list (unless `Contribution.Migrations` lists it, when it is judged as that migration); from a table it is reported in `OwnerStatus.Unknown` with the detail `in <table>, not adopted: LegacyLedger.Known does not list it`, and one `Contribution.Migrations` lists is refused, since the central ledger does not record it and `Auto` would run it again. Either way the owner is newer: `Inspect` says so, and `Auto` changes nothing for it and refuses with `ErrUnknownMigration` (`NewerAllow` lets it start, changing nothing). A row the central ledger already holds was adopted before and is not checked again, so a later edit of `Known` cannot stop a database already switched. Every entry of one owner gives `Known` or none does, a name two entries list has one script, and each `Migration` has a name, a script and no other owner; each is refused before the database is read.

**After adoption.** The old table stays as the way back until `DropLedgerSource` drops it, refusing while it holds a row the central ledger does not record; `SplitLedger` writes a dropped table back from the central ledger, so an older release can run again. Both are in [After adoption: the way back and its end](../../docs/migrate/after-adoption.md).

**Complete.** Adoption only reads an old ledger, so on a database the numbered releases made it stays complete, and a numbered release started afterwards (a rollback, a replica still on it) finds its migrations done. On a database `Auto` made fresh it records nothing, and on one `Auto` brought forward from an earlier numbered release, not the later migrations: a numbered release started there runs them over the tables `Auto` made, and a plain `ADD COLUMN` among them fails on the column already there. With `Complete`, every run of `Auto` that leaves the owner as its definitions declare records, after the owner's changes and before its state row, each `Known` migration the ledger does not hold for `Owner`: in `Table`, created first when it is not there, in the form `Row` gives, plus a baseline row in the central ledger, detail `made by the definitions; recorded for the numbered releases`, when that holds none of the name, so the next adoption finds the row recorded and changes nothing; in place, only that baseline row, which the bridge `Ledger` counts as applied and never judges. It writes only rows a released `Ledger` already reads, migration rows in the old table and baseline rows in the central one, and runs under the ledger's lock and every `LegacyLedger.Lock` the run holds, so a numbered release taking that lock reads the table before or after it, never half. It is bookkeeping, not a change: `OwnerStatus.Completing` lists it, `Result.Completed` says what was written (a `CompletedRow`: owner, name, `Into` the table, empty in place), a dry run and the command line's `status` report it, and `Check`, `PlanDB` and `status --strict` pass without it. A database an earlier auto-mode release made fresh is completed by the first start of the release that adds it, with no state row. `AdoptLedger` does not complete, since only `Auto` knows the tables are as declared. A migration only some configurations ran (a plugin option's) is left out with `Made` while the configuration does not make it, so the old ledger holds what a numbered release with that configuration would have recorded. A baseline row completing wrote records that the definitions made the migration, not that it ran, so it never counts for a statement's `DoneBy` or `IsMigration`: completing changes nothing a statement does, and an option's `IsMigration` statement still runs when the option is turned on later. While it is set, an old ledger table dropped by hand is created again on the next start; drop `Complete` in the release after no numbered release may start. Opt in only when the contribution makes everything `Known` did, its definitions as the last numbered release left the tables (or later) and its data work as `IsMigration` statements, since every `Known` migration is then recorded as done.

A changed checksum or a `Translate` error refuses the owner in every call: `Inspect` sets its `Refusal` and goes on, `PlanDB` and `Check` return it, `Auto` stops at that owner with nothing of it adopted. Each adopted row is an `AdoptedRow` (owner, name, checksum, `AppliedAt`, and `From`, the source table, empty in place); `AdoptLedger` returns an empty list when there was nothing left to adopt. A `LegacyLedger` with no owner, a `Translate` in place, or the central ledger named as `Table` is refused before a connection is used.

Two helpers in `migratetest` let a module prove the switch before it ships. `migratetest.Postgres(t, open, dsn)` is a pool on a schema of its own, created for the test and dropped after it; it adds `options=-csearch_path=<schema>` to the DSN, so the schema holds on every connection the pool opens, checks that it does, and skips the test, saying so, when the DSN is empty. `migratetest.FromScript(t, db, ledger, migrations...)` builds the database an older release left by running its numbered migrations through the `Ledger` it ran them with. The test then runs `Auto` with the old ledger in `Config.Legacy`, which must adopt the rows and apply nothing. The guide is [Moving from numbered migrations](../../docs/moving-from-numbered-migrations.md).

**Tests.** `TestAdoptLedger_TheConsumerCanSwitch` is phase 1's milestone, run on Postgres 17 and 18 in a `migratetest.Postgres` schema: five numbered migrations through `Ledger.Apply` build widgets and orders with a unique index, a partial index, a foreign key, a check and two defaults; `Auto` with the same tables declared through `pg.CreateTable` refuses before adoption; after adoption in place it applies nothing and writes one state row; a second `Auto` writes nothing, `Check` passes and a second adoption adopts nothing; and the older release's `Ledger` with `RefuseUnknown` still starts and reports its migrations current. `TestAdoptLedger_RenamedIndexesAreRefused` builds the same database with two indexes named otherwise and requires the refusal naming both live indexes. `TestAdoptLedger_FromAnotherTable`, on all three engines, copies a table holding two owners' rows in a foreign checksum and time layout through a translator, one owner at a time, leaves the source unchanged, adopts nothing the second time or from a missing table, and refuses a changed checksum with nothing recorded. `TestAdoptLedger_InPlaceOnEveryEngine` converts one owner's rows and leaves another's. `TestStatusBeforeAdoption_AGatedStartSwitches`, on Postgres 17 and 18, is an application that gates its start on `Inspect` before `Auto`, on the milestone's database: it refuses without `Config.Legacy`; with it `Inspect` lists the five rows in `Adopting` and nothing unknown or pending, `PlanDB` is empty, `Check` and a dry run pass and nothing is written; the gated start adopts and records one state row; the next writes nothing; the older release still starts. `TestStatusBeforeAdoption_FromAnotherTable`, on every engine, counts a library's own table as applied while the library still lists its migration (without the entry it reads as pending), adopts a row the table gains later alone, and refuses a changed checksum in `Inspect`, `PlanDB`, `Check` and `Auto` with nothing recorded. `TestStatusBeforeAdoption_AutoAdoptsOncePerOwner` gives `Auto` a `Translate` that names its row anew on every call and requires one adoption. The pure judgement, `adoption`, and the adopted view, `asAdopted`, have unit tests of their own. Judging a baseline row unknown, not counting it as applied, verifying its checksum, skipping a checksum mismatch, converting another owner's rows, reading a missing source table and keeping a row `Translate` gave another owner were each broken with the package still compiling, and each failed a named test; so were planning without the adopted view, `Auto` not adopting, adopting more than once per owner, an entry for an owner no contribution has, ignoring a changed checksum in the judgement, counting an in-place row twice, a refused adoption not refusing the owner, and the adopted view leaving out copied rows. `TestKnown_*` runs `Known` on Postgres 17 and 18: it adopts the five rows it names and a second start writes nothing; a script that is not the one the ledger recorded refuses the owner with the ledger unchanged; a seventh numbered migration it does not name, in place and in a ledger table of the module's own, is reported in `OwnerStatus.Unknown` and `Auto` refuses with nothing adopted, while the same database without `Known` adopts all six; a release still listing that migration is refused; and a misspelt `DoneBy` name is refused at validation with the ledger untouched. Skipping the unnamed rows in place, the checksum checks in place and from a table, reporting the table's unnamed rows, joining them to `Unknown`, refusing a listed one, and the three `Known` validation rules were each broken with the package still compiling, and each failed a named test. `TestStatusBeforeFirstStart_*`, on SQLite, Postgres 17 and MySQL 8.4, from the central ledger in place and from a ledger table of the module's own read through a `Translate` with `Known`, is a database the last numbered release migrated with a data step, `0002_prices_in_cents`, moved into an `IsMigration` statement and a second statement `DoneBy` it: before the first `Auto`, `Inspect` (nothing pending, both statements in `Recording`), `StatusOf`, `PlanDB`, `Check`, a dry run and `migrate status --strict` all say it needs nothing and nothing is written; `Auto` adopts both rows and records both statements without running them, the prices unchanged; afterwards the same answers, and a second start writes nothing. On a database older than the data step the `IsMigration` statement is pending in each of them, `status --strict` exits 1, and `Auto` runs it once. Counting a statement recorded without running as pending, planning without the adopted view, judging the statements by the ledger without the rows adoption will make, `status --strict` failing on rows to adopt or on statements to record, `status` printing no `recording:` lines, `Inspect` leaving `Recording` empty and a dry run reporting only the pending changes were each broken with the package still compiling, and each failed a named test. `TestComplete_*`, on SQLite, Postgres 17 and MySQL 8.4, from a ledger table of the module's own (`Ledger.Apply`'s rows under its old owner, a `Translate` and its inverse `Row`) and from the central ledger in place: without `Complete`, the last numbered release started after `Auto` made the database fresh fails on the column `Auto` made; with it, `Inspect` and a dry run list both migrations and write nothing, `Auto` records them before the owner's state row, the numbered release, with and without the bridge's `RefuseUnknown`, applies nothing, a second start writes nothing and `Check` passes. In the other start order the numbered release makes the database and `Auto` adopts both rows with nothing to complete. A database the first numbered release made, brought forward by `Auto`, gets only the later migration recorded. A table a module's own runner created, with its own checksum and time layout, is created by `Create` and written in the runner's form, which then runs nothing. A database an earlier auto-mode release made is completed with nothing pending, `Check` passing before the start, and no state row. An option's migration is left out with `Made` while the option is off, and with or without `Made` its `IsMigration` statement runs when the option is turned on. Completion ignoring what the ledger holds, `Auto` not completing, completing after the state row, writing no row in the old table, writing no central baseline, not checking `Row` against `Translate`, ignoring `Create`, ignoring `Row`, `Inspect` leaving `Completing` empty, a dry run not reporting it, `status` printing no `completing:` lines, counting it as pending in `Check` or `status --strict`, ignoring `Made`, and counting a completed baseline for `IsMigration` were each broken with the package still compiling, and each failed a named test.

## Start-up gate

An application that gates its start on its version needs one answer from the migrator before it serves: is this database newer than this release, what is pending, and did anything that ran change. `Ledger.Status` gives it for numbered migrations ([Comparing without applying](#comparing-without-applying)). In auto mode `Inspect` answers per owner, and `StatusOf` folds its `[]OwnerStatus` into that same `Status`, so one gate reads every ledger the application has, numbered or auto, the same way.

```go
sts, err := migrate.Inspect(ctx, db, cfg, contributions...)
if err != nil {
	return err // the database cannot be read, or a contribution is invalid
}
st, err := migrate.StatusOf(sts)
if err != nil {
	return err // Auto would refuse for another reason than a newer database
}
switch {
case st.Newer():
	// a newer release migrated the database: st.UnknownNames() says what it recorded
case len(st.Pending) > 0:
	// this release has changes to apply: run Auto, or refuse to serve until the release job has
}
```

What each field holds, owner by owner in `Inspect`'s order:

- `Unknown` is what a newer release recorded: every hand-written migration the contribution does not list, and every row recorded under a higher generation than this release's, each row once, oldest first. A newer release that added a column is ahead the same way one that added a numbered migration is, so an additive change counts here; `Ledger.Status` judges only breaking rows, because a release without generations cannot tell. A state row of a higher generation is counted only when nothing else of the owner is, so a database whose newer release wrote only its state row is still newer, and one change is not named twice. `Newer()` is true exactly when an `OwnerStatus.Newer` is.
- `Applied` is every other row of the owner as `owner/name`, and every row `Config.Legacy` would copy from another table, which `Inspect` already counts as a baseline row. A row converted in place is there once, as the ledger holds it.
- `Pending` is what `Auto` would apply, as `owner: object` (`acme/widgets: table "widgets" column "color"`): `OwnerStatus.Pending`, so neither a row to adopt nor a statement `Auto` would record without running is pending, and the gate passes before the first `Auto` on the database the last numbered release migrated.
- `Changed` is every hand-written migration and `Once` statement that ran with another script than it has now, as `owner/name` (`owner/statement/<name>` for a statement).

Every slice is non-nil, as `Ledger.Status`'s are. A newer database is never an error: `ErrNewerDatabase` and `ErrUnknownMigration` in an `OwnerStatus.Refusal` are what `Unknown` reports, under every `Config.Newer` policy. Any other refusal (`ErrRefused`, an adoption's `ErrChecksumMismatch`) is `StatusOf`'s error, the first in owner order, as `Auto` would stop on it; it is returned as `Inspect` holds it, and it already names its owner.

**Tests.** `TestStatusOf_Folds` holds each rule above to a case: fresh, current at every row kind, newer by an additive change, newer by a state row alone, an unknown migration of a later generation reported once, an unknown migration with no generation kept out of `Applied`, a refusal about a newer database, adoption in place and from a table, changed names, and the application's extension rows. `TestStatusOf_StopsOnAnotherRefusal` requires `ErrRefused` and `ErrChecksumMismatch` to be the error at an owner that is newer as well. `TestStatusOf_AGateThroughAModulesLife`, on Postgres 17, SQLite and MySQL 8.4, takes one database through a module's life with `Inspect` and `StatusOf` at each step: fresh, numbered migrations about to be adopted and adopted, a release adding a column, the release before it under `NewerRefuseBreaking` and `NewerRefuse`, a build with a hand-written migration the build before does not list, and the first release, which names the change and the migration once each. Counting a later state row always, never counting one, counting an unknown migration again as a later row, not comparing generations, judging a refusal by `Newer` instead of its error, ignoring refusals, naming a changed migration without its owner, leaving out copied adoption rows and dropping an unknown migration `Applied` does not hold were each broken with the package still compiling, and each failed a named test.

## The command line

The definitions `Auto` compares the database with are the application's Go code, every library's contribution, so a tool that cannot import them cannot plan. The command line is therefore a package the application embeds in a binary of its own, `cli`, and the binary plans, applies and reports exactly as the application's start would. It names no driver (this module has no third-party dependency); the application passes its own opener.

```go
import "github.com/ubgo/sqlb/contrib/migrate/cli"
```

### Setup

`sqlb migrate init --engine postgres` (or `mysql`, `sqlite`) writes this file for you, with the engine's driver and dialect, from the `sqlb` command (`go run github.com/ubgo/sqlb/contrib/vet/cmd/sqlb migrate init --engine postgres`); see [sqlb migrate init](../vet/README.md#sqlb-migrate-init). It is the one tool there is to install: every other command needs the application's definitions, so it runs in this binary.

An application's `cmd/migrate/main.go`, after its `package main` line and its driver's import (`_ "github.com/jackc/pgx/v5/stdlib"`). `contributions` and `config` are what its start already passes to `Auto`:

```go
import (
	"context"
	"database/sql"
	"os"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/pg"
)

// The application's own, shared with its start.
var (
	contributions []migrate.Contribution
	config        = migrate.Config{Dialect: pg.Dialect{}, Legacy: []migrate.LegacyLedger{{Owner: "acme/shop"}}}
)

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:], cli.Config{
		Open:          func(url string) (*sql.DB, error) { return sql.Open("pgx", url) },
		Contributions: contributions,
		Migrate:       config,
	}))
}
```

`cli.Config` is `Open`, the driver's opener, required; `Contributions`, every library's contribution; `Migrate`, the `migrate.Config` the start passes to `Auto`, so the ledger, the legacy ledgers and the extensions are named once for both; `Stdout` and `Stderr`, `os.Stdout` and `os.Stderr` when nil; and `Stdin`, where `prune` reads the confirmation, `os.Stdin` when nil. `cli.Main(ctx, args, cfg)` runs the command `args` names (`os.Args[1:]`), never calls `os.Exit`, and returns the exit code.

### Commands

| Command | What it prints | Call |
|---|---|---|
| `plan` | the changes `apply` would make, as `Changes.Text` prints them; nothing is applied | `PlanDB` |
| `sql` | the same plan as plain SQL: each change under a comment naming its owner, object and detail, each statement ended by `;`, and a comment before a statement the runner treats specially (one that cannot run in a transaction, a `SkipIf` guard, a check that must return no rows); a Go step is named, with no SQL | `PlanDB` |
| `status` | per owner: its generation and the ledger's, its rows, the legacy rows it would adopt (`adopting:`) and record in a legacy ledger (`completing:`), unknown and breaking rows, changed migrations, the statements it would record without running (`recording:`), pending changes, findings, and where `apply` would stop | `Inspect` |
| `drift` | what the database has that no definition declares, or has otherwise: the changes the definitions would make (not the migrations, statements and steps still to run, which are the ledger's) and every finding | `Inspect` |
| `apply` | the rows it adopted, the changes it applied, what it left in place, and the owners this release is older for | `Auto` |
| `ledger split` | each row it wrote back into a legacy ledger table, and which; with `--dry-run`, what it would write | `SplitLedger` |
| `ledger drop-source` | the legacy ledger table it dropped and how many rows it held, every one recorded in the ledger; with `--dry-run`, what it would drop | `DropLedgerSource` |
| `lint` | the plan's safety findings, one line each under sqlb's codes (SB1xx destructive, SB2xx data-checked, SB3xx breaking for older releases, SB4xx long lock); exit 1 on any code not passed to `--ignore` ([Lint](#lint)) | `Lint` |
| `prune` | what one owner left behind and what is kept and why, then, once the operator types the owner's name, the tables it dropped ([Pruning](#pruning-an-owners-leftovers)) | `PlanPrune`, `Prune` |
| `diff NAME` | writes the next versioned file, `index.go` and `migrations.sum` (needs `cli.Config.Migrations`); no database | `Diff` |
| `check` | the versioned CI gate; no database | `CheckFiles` |
| `up` | applies the pending versioned files, naming each one applied or recorded | `Up` |
| `rebase VERSION` | writes that versioned file again after every other file, under a new version; no database | `Rebase` |

There is no `ledger merge` command: the old ledgers are named in `Config.Legacy`, `status` lists the rows they would adopt (`OwnerStatus.Adopting`, the adoption's dry run) and `apply` adopts them ([Moving from numbered migrations](#moving-from-numbered-migrations)). `ledger split` and `ledger drop-source` are the way back from that adoption and its end, in [After adoption: the way back and its end](../../docs/migrate/after-adoption.md):

```text
$ go run ./cmd/migrate ledger drop-source --from old_migrations --dry-run
would drop old_migrations: 2 rows, every one recorded in the ledger
$ go run ./cmd/migrate ledger drop-source --from old_migrations --confirm old_migrations
dropped old_migrations: 2 rows, every one recorded in the ledger
$ go run ./cmd/migrate ledger split
wrote acme/widgets 0001_widgets into old_migrations
wrote acme/widgets 0002_widgets_color into old_migrations
```

Each command plans with every contribution. `--owner` only filters what is printed, because a run over fewer owners would judge the ledger's rows differently; on `prune` it names the one owner to prune.

### Flags

| Flag | Commands | What it does |
|---|---|---|
| `--url URL` | all | the database, opened with `Open`; `$DATABASE_URL` when not given |
| `--direct-url URL` | all | `Config.Direct`, a connection without a transaction pooler, for `CREATE INDEX CONCURRENTLY` |
| `--ledger-table NAME` | all | `Config.Ledger.Table` (the lock follows it unless the application named the lock) |
| `--ledger-schema NAME` | all | `Config.Ledger.Schema`, Postgres and MySQL (the lock follows it unless the application named the lock) |
| `--allow-drop` | all | turns on `Config.AllowDrop` |
| `--allow-type-change` | all | turns on `Config.AllowTypeChange` |
| `--owner OWNER` | `plan`, `sql`, `status`, `drift`, `lint` | only this owner's output, repeatable; an owner no contribution has is refused; refused on `apply`, which always runs every owner |
| `--owner OWNER` | `prune` | the one owner to prune, required, whether or not a contribution has it; `app` for the application's extensions |
| `--drop-extensions` | `prune` | with `--owner app`: drop the extensions a run created that nothing declares or requires (`Pruning.DropExtensions`) |
| `--ignore CODE` | `lint` | a code not to fail on, repeatable; it is still printed, marked `(ignored)`; a code that does not exist is refused |
| `--files` | `lint` | lints the versioned directory's newest file (`LintFiles`) instead of the plan; no database |
| `--file VERSION` | `lint` | lints that versioned file, repeatable; implies `--files` |
| `--stale-hints` | `lint` | adds SB501 for each rename hint the database (or, with `--files`, the folded state) no longer needs (`StaleHints`, `StaleHintsFiles`) |
| `--format text\|json` | `plan`, `status`, `drift`, `apply`, `lint`, `ledger split`, `ledger drop-source` | the output's form; `sql` prints SQL only |
| `--lock-wait DURATION` | `apply`, `prune`, `ledger split`, `ledger drop-source` | `Config.Ledger.Lock.Wait`; negative tries the lock once |
| `--lock-timeout DURATION` | `apply`, `prune` | `Config.LockTimeout` |
| `--from TABLE` | `ledger split`, `ledger drop-source` | a legacy ledger table an entry of `Config.Legacy` names, spelt as `AdoptedRow.From` spells it (`schema.table` when the entry names a schema); repeatable for `ledger split`, which writes every one without it; exactly one for `ledger drop-source` |
| `--dry-run` | `ledger split`, `ledger drop-source` | `Config.DryRun`: print what would be written or dropped; nothing is, and no lock is taken |
| `--confirm TABLE` | `ledger drop-source` | the table to drop, typed again; without it, or with another name, nothing is dropped and the exit is 2 (not needed with `--dry-run`) |
| `--dir DIR` | `diff`, `check`, `rebase` | the versioned directory on disk; `cli.Config.MigrationsDir`, or `migrations` |
| `--baseline` | `diff` | writes the first file as a baseline for databases `apply` already brought to these definitions |
| `--baseline VERSION` | `up` | `UpOptions.Baseline`: records every file up to `VERSION` without running it, on a database that records no file |
| `--allow-out-of-order` | `up` | `UpOptions.AllowOutOfOrder` |
| `--strict` | `status` | exit 1 when an owner has changes pending or the database is newer, 2 when `apply` would refuse; legacy rows to adopt and statements to record without running are printed and do not fail it, since `apply` writes only their ledger rows, so it answers as `Check` does |

A flag changes a copy of `Config.Migrate` for one command; a flag not given leaves the application's value. A flag a command does not read is a usage error, not silently nothing. `help` prints every command and flag.

The JSON forms mirror the `migrate` types with snake_case names, kinds as names, errors as text, and every list present (`[]`, never `null`). `lint --format json` is `{"diagnostics": [...]}`, each a `Diagnostic` (`code`, `owner`, `object`, `kind`, `message`) with `Ignored` (`ignored`) true when `--ignore` names its code.

### Exit codes

| Code | Constant | When |
|---|---|---|
| 0 | `cli.ExitOK` | done, or nothing to do; `plan`, `sql` and `status` read the database |
| 1 | `cli.ExitDifference` | `drift` found a difference, `lint` a code not ignored, or `status --strict` changes pending or an owner ahead, or `check` definitions no file holds (`ErrPending`) or a newest file that renders differently (`ErrRendersDifferently`), or `up` the database other than the definitions once every file ran |
| 2 | `cli.ExitRefused` | refused, nothing of that owner changed: the command line (`ledger drop-source` without its `--confirm` included), a contribution or `Config` (`ErrInvalid`, `ErrBadMigration`, `ErrBadLock`, `ErrOwnerCycle`, `ErrNoLedgerDialect`), a plan (`ErrRefused`, `ErrNotInPhase1`, `ErrPoolerNeedsDirect`), a newer database (`ErrNewerDatabase`, `ErrUnknownMigration`), a legacy ledger (`ErrChecksumMismatch`, and `ErrLedgerSourceNotRecorded` for a table `ledger drop-source` will not drop), an extension (`ErrExtensionPrivilege`), a prune the operator did not confirm or whose list moved (`ErrPruneChanged`), or the rows (`ErrColumnHoldsNull`, `ErrDuplicateKeys`, `ErrValueDoesNotConvert`, `ErrCheckFailed`), or a versioned directory (`ErrOutOfOrder`, `ErrNotClean`, `ErrBadDirectory`, a compiled directory that does not match `migrations.sum`) |
| 3 | `cli.ExitLocked` | another process holds the migration lock past `--lock-wait` (`ErrLocked`), or a change waited past `--lock-timeout` for a table (`ErrLockTimeout`) |
| 4 | `cli.ExitDatabase` | any other error: the database could not be opened, reached or read, or a change failed there |

`ErrInvalid` is what every refusal made for what a call was given, before it reads the database, is besides its own sentinel: a contribution validation refuses, a `Config.Legacy` or `Config.Extensions` entry that cannot be used, a `NewerPolicy` outside the three, a nil `*sql.DB`. It lets a caller tell "fix the code" from "fix the database" with one check. A refusal written from a builder's error (a table whose `Describe` or `Build` fails, a statement that does not render) also wraps that error, so `errors.Is(err, ddl.ErrForeignColumn)` holds from `Auto` as it does from `Install`.

**Tests.** `TestCLI_EveryCommandOnEveryEngine` runs an application's life on the command line on SQLite, Postgres 17 and MySQL 8.4, with each engine's transcript (every command, its exit code and its output) golden in `enginetest/testdata/cli/`: a fresh database's `status`, `status --strict` (1), `plan` in text and JSON, `sql --owner`, `drift` (1) and `apply`; then `status --strict --format json` (0), `drift` (0), `plan --owner` and a second `apply` that applies nothing; the next release's column through `status --strict --owner` (1), `sql` and `apply --format json`; a column added by hand found by `drift` (1) in text and JSON; and a release adding a NOT NULL column with no default refused by `plan`, `status --strict`, `drift` and `apply` (2). `TestCLI_LockedIsExitLocked` holds the lock on Postgres and requires exit 3 with nothing applied, then 0. The unit tests refuse fourteen command lines before any database is opened (2), run every command against a database that cannot be reached (4), refuse an invalid contribution with no connection tried (2), and map every sentinel to its code. `TestLedgerCommands_OnEveryEngine` runs `ledger drop-source` (refused without `--confirm`, its dry run, the drop, the drop again) and `ledger split` (dry run, JSON, again) on SQLite, Postgres 17 and 18 and MySQL 8.4, and the numbered release then applies nothing.

## Installing from DDL

A library already writes its `CREATE TABLE` with the `ddl` builders, over the same `Col[T]` values its queries use. `Install` takes those statements from every package, orders them by the foreign keys each one's own `Describe` reports, and returns one `ddl.Script`:

```go
script, err := migrate.Install(
	migrate.Contribution{Owner: "ubgo/auth", Tables: []migrate.Table{authUsersTable}},
	migrate.Contribution{Owner: "the application", Tables: []migrate.Table{ordersTable}},
)
```

A `migrate.Table` is anything with `Build` and `Describe`, which `pg.CreateTable(...)`, `sqlite.CreateTable(...)` and `mysql.CreateTable(...)` all are once they have a column. Each `Contribution` names its owner. The order is `schema.Set.Sorted` over the descriptions, so it is deterministic and cycle-checked. A table two contributors both create is refused with `schema.ErrDuplicateTable`, naming both owners. A foreign key to a table no contribution creates is refused with `schema.ErrMissingTable`, because `Install` is for a whole database installed together. A nil entry in `Tables` is `migrate.ErrNilTable` naming its owner, not a panic, and a statement whose `Build` fails cannot be described, so it fails `Install` with `Build`'s error. A foreign key to a table in a schema, `auth.users`, resolves to exactly that table. The same contributions in any order give the same script. `Install` reads each contribution's `Owner`, `Tables`, `Enums` and `Extend`: the enums' `CREATE TYPE` come first, in the order given, since a column may be of one; after every table, each extension's columns are added with the engine's `ADD COLUMN` and its indexes created ([Extending another owner's table](#extending-another-owners-table)), and an extension of a table no contribution creates is `schema.ErrMissingTable`. The other fields ([Contributions](#contributions)) describe a database that already exists and its history, which a fresh install has none of, so they are ignored rather than refused.

This is the converged form: the table is declared once, as DDL, and the description that orders it is derived from that DDL rather than written beside it. `Plan`, below, is the older form that starts from a hand-written `schema.Set`. [Declare a table once](../../docs/declare-once.md) walks a whole library through it, with a run-time table prefix, numbered migrations on the ledger and adopting databases that hand-written `CREATE TABLE IF NOT EXISTS` strings created.

## Running a script

`Execute` runs a `ddl.Script` on one `*sql.Conn`, honouring the three flags a `ddl.Statement` carries:

- an `OutsideTransaction` statement runs before any transaction opens, because SQLite's `PRAGMA foreign_keys` is a silent no-op inside one;
- a statement that is not `Transactional`, such as Postgres's `CREATE INDEX CONCURRENTLY` or SQLite's `VACUUM`, runs alone;
- a statement with a `SkipIf` query is skipped when that query returns a row, which is how MySQL writes `CREATE INDEX IF NOT EXISTS`;
- consecutive transactional statements share one transaction, which rolls back on any failure. That undoes the whole transaction on Postgres and SQLite, but not on MySQL: MySQL commits every DDL statement implicitly, so a failure there leaves the statements before it applied. Recover by running the script again, which works only when each statement can run twice, as a `CREATE TABLE` with `IfNotExists` can and a MySQL `CREATE INDEX` cannot;
- a `MustReturnNoRows` statement is queried, and a row fails the run with `ErrCheckFailed`. SQLite's `PRAGMA foreign_key_check` reports a broken reference by returning one.

It takes a connection rather than a pool by design. A setting like `PRAGMA foreign_keys` applies to one connection, and a pool may run the next statement on another. `ExecuteDB` pins a connection from a `*sql.DB` for the whole script. The tests run a SQLite table rebuild through `ExecuteDB` on a pool of four and show it succeeds, and that a rebuild leaving a dangling reference fails with `ErrCheckFailed`. `TestExecute_PinningIsWhatMakesAConnectionSettingHold` reproduces the failure an unpinned runner hits, deterministically: with one of two connections held busy, as a pool under load has, `PRAGMA foreign_keys = OFF` runs on one connection and the next insert on the other, which still enforces the key and refuses the row. The same script through `ExecuteDB` writes it.

## A ledger and a lock

A `Migration` is an `Owner`, a `Name` and a `ddl.Script`. `NewLedger(dialect, table, lock)` keeps a record of each applied migration in a table of its own, `DefaultLedgerTable` unless told another, and `Apply(ctx, conn, migrations...)` runs every one the ledger has not recorded, in the order given, and returns the names it applied. `ApplyDB` pins a connection from a pool.

```go
l, err := migrate.NewLedger(sqlb.PostgresDialect{}, "", migrate.EngineLock(sqlb.PostgresDialect{}, "auth_migrations"))
applied, err := l.ApplyDB(ctx, db,
	migrate.Migration{Owner: "ubgo/auth", Name: "001_users", Script: usersScript},
	migrate.Migration{Owner: "ubgo/auth", Name: "002_sessions", Script: sessionsScript},
)
```

- **Once each:** a migration the ledger has is skipped. Its identity is `Owner` and `Name`, so renaming one makes it new.
- **Edited after it ran:** each record holds `Checksum(script)`, SHA-256 over every statement and its flags, and a migration whose script no longer matches fails with `ErrChecksumMismatch`, and nothing after it runs. The database holds what the old script did, and pretending otherwise is how schemas drift.
- **Atomic where the engine allows:** the ledger row is the last statement of the migration's own script, so on Postgres and SQLite it commits in the same transaction as the change, and a failure leaves neither. MySQL commits DDL implicitly, so a failure there can leave the change without its row, and the next `Apply` runs it again: a MySQL migration should be safe to repeat.
- **One deploy at a time:** `Apply` is serialized by its `Locker`, so a second process waits and then finds the work done. `EngineLock(dialect, key)` is, on Postgres, `PostgresXactLock` (`pg_advisory_xact_lock`), taken as the first statement of every transaction the ledger opens (one to create and read the ledger, then one per pending migration, which reads the ledger again and skips what another process recorded meanwhile) and ended by the server with that transaction, so it works directly and behind a connection pooler in transaction mode alike ([connection poolers](../../docs/connection-poolers.md)); each migration still commits on its own with its row. A waiting deploy waits between single tries (`pg_try_advisory_xact_lock` in a transaction that is rolled back at once when the lock is held, and nothing open between tries), never inside a blocked statement, so a deploy that starts while another runs `CREATE INDEX CONCURRENTLY` waits for it instead of deadlocking with it. On MySQL it is `MySQLNamedLock` (`GET_LOCK`, waiting until the context's deadline or `DefaultLockWait`), or on SQLite, which has neither, `TableLock`: a row in a lock table, taken over after `StaleAfter` (`DefaultStaleAfter`) from a holder that crashed, and naming its process in `Holder`. While another connection holds SQLite's write lock the row's insert is refused as busy, and that is treated as the lock being held. A lock not got in time is `ErrLocked`. MySQL's and SQLite's locks are held for the whole run, as before. See [Choosing the lock](#choosing-the-lock) for another kind, a wait, or a lock of your own.
- **Two deploys on one SQLite file:** they wait for each other rather than one failing with `SQLITE_BUSY`, so a caller needs no retry loop. Two refusals used to escape, both measured with two handles on one file under WAL and a busy timeout. A deferred transaction whose first statement reads, a `SkipIf` guard say, holds a read lock, and SQLite refuses its upgrade to the write lock at once, without consulting `busy_timeout`, while another connection writes; so the ledger begins its SQLite transactions `BEGIN IMMEDIATE`, taking the write lock up front where the busy timeout applies. And on a file not yet in WAL mode the connection `ApplyDB` opens runs `PRAGMA journal_mode=WAL`, which fails as busy whatever the timeout while another connection is in the file; `ApplyDB` and `AppliedDB` retry that open. `BEGIN` and `COMMIT` are retried on busy too, so a handle with no busy timeout still waits; all three retries end at the context's deadline, or `DefaultLockWait` without one, with `ErrLocked`. Busy is recognised without importing a driver: a `Code() int` method on the error, as modernc.org/sqlite has, or SQLite's own message, "database is locked".
- **Refusals:** a migration with no owner, name or script, or a name used twice, is `ErrBadMigration`; a dialect other than the three is `ErrNoLedgerDialect`.

### Choosing the lock

The default needs no option: `EngineLock(dialect, name)`. `NewLock(dialect, LockConfig{...})` builds another lock for `NewLedger`; every field has a default, and the zero `LockConfig` with a `Name` is `EngineLock`.

| Field | Meaning | Default |
|---|---|---|
| `Kind` | `LockTransaction`, `LockSession` or `LockNone` | `LockTransaction` |
| `Locker` | a lock of the app's own, used instead of a built-in one | none |
| `Name` | the lock's name: on Postgres the key through `AdvisoryKey`, on MySQL `GET_LOCK`'s name, which is the server's (`MySQLNamedLock.PerDatabase` makes it one database's, as `Auto`'s default is), on SQLite the table `Name_lock` | required, except for `LockNone` or a `Locker` |
| `Wait` | how long to wait for another deploy's lock; `LockNoWait` tries once | each engine's own: Postgres until the context ends, MySQL until its deadline or `DefaultLockWait`, SQLite until it ends or the row goes stale |

Which lock each kind gives:

| Kind | Postgres | MySQL | SQLite |
|---|---|---|---|
| `LockTransaction` | `PostgresXactLock`, inside each transaction | `MySQLNamedLock` | `TableLock` |
| `LockSession` | `PostgresAdvisoryLock`, held for the whole run; direct connections only | `MySQLNamedLock` | `TableLock` |
| `LockNone` | no lock | no lock | no lock |

```go
pg := sqlb.PostgresDialect{}

// Wait at most two minutes for another deploy, then fail with ErrLocked.
patient, err := migrate.NewLock(pg, migrate.LockConfig{Name: "widgets_migrations", Wait: 2 * time.Minute})
if err != nil {
	panic(err)
}
// Never wait: a second deploy fails at once while the first migrates.
impatient, _ := migrate.NewLock(pg, migrate.LockConfig{Name: "widgets_migrations", Wait: migrate.LockNoWait})
// The session-level lock, held for the whole run: direct connections only.
session, _ := migrate.NewLock(pg, migrate.LockConfig{Kind: migrate.LockSession, Name: "widgets_migrations"})
// No lock: one release job migrates, nothing else does.
none, _ := migrate.NewLock(pg, migrate.LockConfig{Kind: migrate.LockNone})

ledger, err := migrate.NewLedger(pg, "", patient)
```

A lock of the app's own, such as a lease in a coordination service, is any `Locker`; a plain one is locked once before the run and unlocked after it, on the pinned connection. One that also implements `TxLocker`, `TryLockTx(ctx, sqlb.DBTX) (bool, error)` and `TxWait() time.Duration`, is taken inside every transaction the ledger opens instead: the ledger tries it once as the transaction's first statement, rolls the transaction back at once when it is held, and tries again in a new transaction until `TxWait` has passed (zero: until the context ends; `LockNoWait`: once), so nothing is held while it waits. Its `Lock` and `Unlock` are used only around a migration with a statement that must run outside a transaction. Either reports a lock it could not take with an error wrapping `ErrLocked`. On Postgres, never wait inside one blocked statement in `Lock`: a statement blocked on a lock holds a snapshot, and a `CREATE INDEX CONCURRENTLY` running under the lock waits for that snapshot, which is a deadlock; the built-in locks wait between single tries for that reason.

```go
lock, err := migrate.NewLock(pg, migrate.LockConfig{Locker: leaseLock{name: "widgets"}})
if err != nil {
	panic(err)
}
ledger, err := migrate.NewLedger(pg, "", lock)
```

Both snippets are `ExampleNewLock` and `ExampleLockConfig_locker` in `lock_example_test.go`, run by `go test`. A bad `LockConfig` (no name, an unknown kind) is `ErrBadLock`. `AdvisoryKey(name)` is the key a name gives, the first eight bytes of its SHA-256, unchanged from earlier releases, so deploys of this release and of the last take the same lock; ubgo/auth derives its keys the same way and has the same `LockConfig` for its own migrations and sweep.

What happens behind a pooler with each choice, with long migrations, timeouts, two deploys at once, a deploy killed mid-migration, and migrations that cannot run in a transaction, is on [connection poolers](../../docs/connection-poolers.md).

### Running another tool's step under the lock

An application whose schema is not only contrib/migrate's, say another tool's schema step that writes its own `CREATE` and `ALTER` at start-up, has to keep that step from running beside a replica's `Auto` run and keep two replicas' steps apart. `RunLocked(ctx, db, cfg, fn)` runs `fn` in one transaction while the migration lock `Auto` takes for `cfg` is held, so the application writes no lock or retry loop of its own:

```go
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
```

- **The same lock as `Auto`:** `RunLocked` builds the ledger `Auto` builds for `cfg` and takes its lock: `Config.Ledger.Lock`, whose default name is the ledger table's (on MySQL qualified by the connection's database), followed by the lock of every `Config.Legacy` entry. Passing the `Config` given to `Auto`, rather than a name, is what keeps the two from taking different keys. It reads only `Dialect`, `Ledger`, `Legacy` and `Clock`, and neither creates nor reads the ledger table. `Ledger.RunLocked(ctx, db, fn)` is the same for an application that runs `Ledger.Apply`, under that ledger's lock.
- **Taken the way the ledger takes it:** a `TxLocker` (`PostgresXactLock`, the Postgres default) is the first statement of the transaction `fn` runs in and ends with it, so it works behind a connection pooler in transaction mode; while another process holds it, each attempt is a transaction of its own rolled back at once and the wait between attempts holds no transaction. A plain `Locker` (`LockSession`, `MySQLNamedLock`, `TableLock`, a lock of the app's own) is locked on a pinned connection before the transaction begins and unlocked after it ends, whatever `fn` returned.
- **The wait is the lock's:** `LockConfig.Wait` as above: zero waits until the context ends (MySQL: its deadline or `DefaultLockWait`), a positive duration gives up after it, `LockNoWait` tries once. A lock not taken in time is `ErrLocked`, and `fn` has not run.
- **One transaction:** `fn`'s error, a failed commit or a panic rolls back, and `fn`'s error is returned. `tx` is the transaction's `ExecContext` and `QueryContext`. On SQLite it begins `IMMEDIATE`, so a step that reads the catalogue before it writes waits for another writer instead of failing with `SQLITE_BUSY`. MySQL commits DDL implicitly, so there the transaction does not make the step atomic; the lock still serializes it.
- **Refusals:** a nil `db` or `fn` is `ErrInvalid`, a zero `Ledger` `ErrNoLedgerDialect`, a `Config` the ledger cannot be built from the error `Auto` returns for it; none touches the database.

The snippet is `startUp` in `run_locked_example_test.go`, compiled by `go test`. The proofs are `TestRunLocked_*` in `enginetest` on Postgres 17 and 18, MySQL 8.4 and SQLite: a held migration lock makes it wait, a second replica waits for the first and finds its row written, `Auto` waits for it and then finds the table the step created, `Wait` and `LockNoWait` give `ErrLocked`, on Postgres the waiting connection holds no transaction under either lock kind, and three replicas behind PgBouncer each run the step and `Auto` with one write and one change between them and no advisory lock left held.

### The ledger's table

[Auto mode](#auto-mode) records its own rows in the same table as the migrations `Apply` writes: one per change it applies, the state each owner's definitions reached, the statements and steps it runs, and the extensions it creates. Those rows need more columns than the original four, and a released `Ledger` must not mistake them for migrations it does not know, so the table's shape is fixed now, before anything writes them:

| column | type | holds |
|---|---|---|
| `owner`, `name` | text, the primary key | the row's owner and name |
| `checksum` | text | the migration's `Checksum`, or the object's checksum for a row of another kind |
| `applied_at` | text | when it was recorded, RFC 3339 in UTC; for people, never for order |
| `seq` | bigint, NULL | the row's place in the ledger's order, the last `seq` plus one, taken under the lock |
| `kind` | text, NULL | what the row records, a `RowKind`; NULL is a migration |
| `generation` | bigint, NULL | the owner's generation the row was written under |
| `effect` | text, NULL | a change row's `Effect`: `additive` or `breaking` |
| `detail` | text, NULL; `MEDIUMTEXT` on MySQL | the change in one line, starting with the object's path |
| `applied_by` | text, NULL | the program that wrote the row: its module path and version |
| `state` | text, NULL; `MEDIUMTEXT` on MySQL | a state row's encoding of the owner's definitions |

MySQL's text spelling is `VARCHAR(255)`, which cannot hold an owner's encoded state, so `state` and `detail` are `MEDIUMTEXT` there (16 MB).

- **Every start brings the table to this shape.** `Apply` and `Adopt` run `CREATE TABLE IF NOT EXISTS` with every column, then one guarded `ADD COLUMN` per column added since the first release, each with a catalogue query as its `SkipIf`, so it runs only when its column is missing (Postgres's statement also says `IF NOT EXISTS`; SQLite and MySQL have none for a column). A start on a ledger already at its shape therefore runs no `ALTER TABLE`: on Postgres, `ADD COLUMN` takes the table's `ACCESS EXCLUSIVE` lock even when `IF NOT EXISTS` then finds the column, so altering on every start would queue each start behind any transaction still reading the ledger, a plan's snapshot or a report, and every later query on the ledger behind it. So a ledger an earlier release created is upgraded in place, as often as starts run, one column per statement because MySQL commits each `ALTER TABLE` on its own and a start that fails part-way leaves the rest for the next. `Apply` and `Adopt` still write only the four original columns; the others stay NULL in their rows.
- **An earlier release keeps reading it.** Its reader selects the four original columns by name, and every new column is nullable, so a release still running beside this one during a rolling deploy reads the upgraded table as before. The engine tests run v0.1.6's own `SELECT`, pinned as text, against the upgraded table.
- **Reads never alter it.** `Applied` and `Status` take no lock and create nothing, so they select a new column only where the catalogue shows the table has it, and read a ledger no release has upgraded yet.
- **Kinds of row.** `RowKind` is a closed set: `RowMigration` (a hand-written migration; every row `Apply` and `Adopt` write, read from a NULL `kind`), `RowBaseline` (a migration adopted from another ledger, which counts as applied and is never judged unknown), `RowState` (named `state/<seq>`), `RowChange` (`change/<seq>`), `RowExtension` (`extension/<name>`), `RowStatement` (`statement/<name>`) and `RowStep` (`step/<name>/<version>`). A change and a state are named by the sequence, never by a checksum: a definition that returns to an earlier state would otherwise name a second row like the first, which the primary key refuses. A kind this release does not name is read as written and never judged unknown, so a kind added later cannot stop this release from starting.
- **What a release judges: the bridge.** `RefuseUnknown` and `Status` judge, among the rows under an owner they were given, only migrations and change rows whose `Effect` is `EffectBreaking`. A state, an `EffectAdditive` change, a baseline, a statement, a step and an extension leave a schema the given code can run on, so they are not judged. This release is the one to deploy before an application switches to auto mode: during that rolling deploy, and after a rollback, the older release keeps starting on a database the migrator has written to, and refuses one where a change would break it, naming that change as `owner/change/<seq>`.

### Reading the ledger

`Applied(ctx, conn)` returns every recorded row as an `AppliedMigration`, its `Owner`, `Name`, `Checksum` and `AppliedAt` in UTC, and its `Kind`, `Seq`, `Generation`, `Effect` and `Detail`, oldest first: the rows written without a sequence first (every row `Apply` and `Adopt` write, a `RowMigration` with a zero `Seq`), by `AppliedAt`, with rows recorded at the same instant in owner then name order; then the rows the migrator writes, by `Seq`, whatever their times say. `AppliedDB` pins a connection from a pool. A database with no ledger table yet returns an empty list, not an error: the table's existence is read from the engine's catalogue (`to_regclass` on Postgres, `information_schema.tables` in the current database on MySQL, `sqlite_master` on SQLite), so any other failure is still returned rather than read as "nothing applied". It takes no lock, since a ledger row commits with its migration. A caller uses it to report a schema's version, or to refuse a database newer than its code without reading the ledger table's columns itself.

```go
rows, err := l.AppliedDB(ctx, db)
for _, r := range rows {
	fmt.Println(r.Owner, r.Name, r.AppliedAt)
}
```

`l.RefuseUnknown()` returns a copy of the ledger whose `Apply` does that refusal itself: when the ledger records a migration it was not given, under an owner it was given, `Apply` fails with `ErrUnknownMigration`, naming each such migration as `owner/name`, before running anything. After a rollback the ledger may hold `003_x` while the code knows only `001` and `002`; plain `Apply` skips what it recognises and says nothing, and the old code starts against a schema it was never written for. Owners not given are not judged, because one ledger table can serve several packages that each know only their own migrations, and of the rows the migrator writes only a breaking change is judged ([the bridge](#the-ledgers-table)). The default is unchanged: a ledger from `NewLedger` ignores rows it was not given.

```go
strict := l.RefuseUnknown()
_, err := strict.ApplyDB(ctx, db, myMigrations...)
if errors.Is(err, migrate.ErrUnknownMigration) {
	// the database was migrated by a newer release of this package
}
```

### Comparing without applying

`Status(ctx, conn, migrations...)` (and `StatusDB`, which pins a connection from a pool) compares the ledger with the migrations a program knows and changes nothing: it takes no lock and creates no table. It returns a `Status` with every name as `owner/name`: `Applied` (recorded with the same checksum), `Pending` (not recorded: what `Apply` would run), `Changed` (recorded with another checksum: `Apply` would fail with `ErrChecksumMismatch`) and `Unknown` (rows under an owner that was given whose name was not, as `AppliedMigration`, oldest first; other owners are not judged, nor are the migrator's rows other than a breaking change, the rule `RefuseUnknown` uses). `Newer()` says whether anything is unknown, `Current()` whether `Apply` would run and refuse nothing.

The use: a program rolled back onto a database a newer release of itself migrated must decide whether it can live with that database before it applies anything. `RefuseUnknown` only says no; `Status` gives the whole picture, so the program can start on a newer database whose changes only add (nothing of its own pending or changed), report what it found, and still refuse one it cannot read.

```go
st, err := l.StatusDB(ctx, db, myMigrations...)
switch {
case st.Newer() && len(st.Pending) == 0 && len(st.Changed) == 0:
	// a newer release added st.UnknownNames(); apply nothing, report them
case st.Newer():
	// the newer release and this one disagree on what ran: refuse
default:
	_, err = l.RefuseUnknown().ApplyDB(ctx, db, myMigrations...)
}
```

In auto mode the same `Status` comes from `Inspect` through `StatusOf` ([Start-up gate](#start-up-gate)).

A decision taken on a `Status` can race a deploy running at the same moment; `Apply` from a `RefuseUnknown` ledger repeats the unknown check under the lock.

### Adopting a history that already ran

A library that kept its own ledger table, or a database a person migrated by hand, already holds the schema the first migrations create. `Apply` would run them again, and an `ALTER TABLE ... ADD COLUMN` cannot be written to repeat safely on SQLite or MySQL, so it fails. `Adopt(ctx, conn, ran, migrations...)` records migrations as applied without running them, and `AdoptDB` pins a connection from a pool. The flow is: read the old ledger, adopt what it lists, then `Apply` the rest.

```go
// old maps owner/name to when the old ledger says the migration ran.
ran := func(m migrate.Migration) (time.Time, bool) {
	at, ok := old[m.Owner+"/"+m.Name]
	return at, ok
}
adopted, err := l.AdoptDB(ctx, db, ran, all...) // records what ran, runs nothing
applied, err := l.ApplyDB(ctx, db, all...)      // runs only what is new
```

- **Pass every migration the code knows,** not only the ones that ran. `ran` is a `migrate.Ran`: it says which of them ran and when. A zero time records the migration at the ledger's clock, and a nil `ran` adopts them all. With the times kept, `Applied` lists the adopted history in its original order.
- **Same rows as `Apply`:** each row holds `Checksum(m.Script)`, so a later `Apply` recognises the migration and skips it. If the old ledger had its own checksums, check them against the old scripts before adopting; `Adopt` records the checksum of the script it is given.
- **Refuses what `Apply` refuses, before writing anything:** a bad migration is `ErrBadMigration`; a migration already recorded with another checksum is `ErrChecksumMismatch`, whether `ran` selects it or not; from a `RefuseUnknown` ledger, a recorded migration under a given owner that the list lacks is `ErrUnknownMigration`. A migration already recorded with the same checksum is left alone, so adopting twice records nothing the second time.
- **One transaction, under the ledger's lock:** the rows are plain `INSERT`s, so they commit together or not at all on every engine, MySQL included. `Adopt` takes the same lock as `Apply`, so two processes adopting at once, or one adopting while another applies, serialize, and the second records or runs only what is still missing. Under the transaction lock (the default on Postgres) the ledger is created and read in one locked transaction, and the rows are judged again and written in a second.

#### Reading the old ledger under the lock

`ran` takes no connection and returns no error, so a caller that must read its old ledger table to answer it would read before `Adopt`, on a connection of its own, outside the lock. On SQLite that read is not safe at start-up: when two processes open a fresh file with `journal_mode(WAL)` in the DSN, the one converting the file to WAL makes the other's first statement fail with `database is locked`, whatever the busy timeout says. The ledger waits that out for the connection it pins; a read on any other connection gets no such wait (measured: 44 of 200 rounds with two processes failed). `AdoptPrepared` and `AdoptPreparedDB` take a `migrate.PrepareRan` instead, `func(ctx, conn) (migrate.Ran, error)`, which is called once with the ledger's own connection, after the ledger is created and read under the lock, and before any migration is judged (under the transaction lock it runs between the two locked transactions, and the rows it answers for are judged again under the lock before any is recorded):

```go
prepare := func(ctx context.Context, conn *sql.Conn) (migrate.Ran, error) {
	old, err := readOldLedger(ctx, conn) // the library's own read, on conn
	if err != nil {
		return nil, err // nothing is recorded; the caller gets this error back, wrapped
	}
	return func(m migrate.Migration) (time.Time, bool) {
		at, ok := old[m.Owner+"/"+m.Name]
		return at, ok
	}, nil
}
adopted, err := l.AdoptPreparedDB(ctx, db, prepare, all...)
```

- **Read through `conn`, not the pool.** On SQLite it is the connection whose open the ledger waited out, holding the lock row; on MySQL, and on Postgres under `LockSession`, the lock is a session lock on it. `prepare` runs outside any transaction and should only read.
- **An error stops the adoption** before anything is recorded, the lock is released, and the error comes back wrapped, so `errors.Is` and `errors.As` find the caller's own error: a checksum mismatch the caller found in its old ledger, say.
- **It runs on every call,** even when everything is already recorded, so the caller's own checks of its old ledger run on every start. A nil `prepare`, or a nil `Ran` from it, adopts every migration, as a nil `ran` does. Everything else is `Adopt`'s behaviour; `Adopt(ctx, conn, ran, ...)` is `AdoptPrepared` with a `prepare` that returns `ran`.

### An offline script

Some teams apply schema changes by hand or with their own tooling. `l.Script(migrations...)` returns what `Apply` would run on a database with an empty ledger, as a `ddl.Script` and not run: `l.TableScript()`, the ledger's `CREATE TABLE IF NOT EXISTS` with every column, then each migration's statements followed by `l.RecordStatement(m)`, the `INSERT` of its ledger row with every value a literal. They are built by the same code `Apply` uses, so after the script has run, `Apply` with the same migrations applies nothing and reports no mismatch. `TableScript` and `RecordStatement` are there for a caller that assembles its own script, a record-only script for adoption say.

```go
clocked := l.WithClock(func() time.Time { return releaseTime })
script, err := clocked.Script(pending...)
for _, st := range script {
	fmt.Fprintln(w, st.SQL+";")
}
```

`TableScript` does not upgrade a ledger an earlier release created: the rows a script records need only the four original columns, and the next `Apply` or `Adopt` adds the rest with its guarded statements, whose `SkipIf` a script run as plain text would lose. `Script` reads no database: pass only the migrations the target lacks. It takes no lock and `RefuseUnknown` does not apply to it, so whoever runs the script keeps it from running beside a deploy. Each statement keeps its flags. As plain text they are lost: a statement that must run outside a transaction or is a check needs a runner that honours it, as `Execute` does, and a MySQL `CREATE INDEX` guarded by its `SkipIf` query runs unguarded.

### The clock

`l.WithClock(now)` returns a copy of the ledger that reads `applied_at` from `now` instead of `time.Now`, for tests that check the recorded time and for a script whose text must be the same on every run. `WithClock(nil)` restores `time.Now`. A `Ledger` can still be compared with `==`.

### Tests

On all three engines the tests apply a history, apply it again to no effect, refuse an edited migration, and hold the lock on one connection while a second deploy starts: it waits, and once released finds the migration applied by the holder and applies nothing. They also show that on SQLite a failed migration leaves no ledger row, read `Applied` back before and after with every field, and that `RefuseUnknown` refuses the one unknown row by name, ignores an owner it was not given, and leaves plain `Apply` as it was. The SQLite concurrency tests hold SQLite's write lock on one connection while `ApplyDB` starts on another handle, with and without a busy timeout and on a file whose first open must convert it to WAL, and require it to wait and then succeed; a third runs two handles on ten fresh files at once and requires every migration recorded exactly once. Before the fix each of the deterministic ones failed with `database is locked`, and the fresh-file run failed about one round in five. The lock test is deterministic because a test where two deploys race only fails when their timing lines up, and the first version of this one passed with the lock removed. On Postgres, `TestLedger_PostgresConcurrentIndexWithASecondReplicaWaiting` holds a `CREATE INDEX CONCURRENTLY` open behind a row lock, starts a second deploy and sees it waiting for the key, then lets the build finish, under both lock kinds: both deploys succeed, the index is valid and recorded once; with a wait that blocks in a statement put back, the waiting deploy fails with `deadlock detected`.

The ledger's table is tested on Postgres 17 and 18, SQLite and MySQL 8.4. A unit golden pins the start's statements on each engine byte for byte. `TestLedger_UpgradesAnEarlierLedgerInPlace` builds a ledger exactly as v0.1.6 left it, with rows, reads it with `Applied` and `Status` and requires the table unchanged, starts twice, and requires the rows untouched, v0.1.6's `SELECT` (pinned as text) still reading them, and a 70 KB state stored; `TestLedger_CreatesAFreshLedgerWithEveryColumn` starts twice on a database with no ledger. On Postgres 17 and 18, `TestAuto_PostgresStartOnALedgerAtItsShapeTakesNoLock` upgrades a four-column ledger through `Auto`, then holds a transaction open that has read the ledger while a second `Auto` starts, and requires that start to end, with nothing applied, before the reader does, with no lock request on the ledger waiting at any moment. `TestLedger_IgnoresAutoRowsButRefusesBreaking` writes state, additive change and statement rows by hand with times older than the migrations', requires `Applied` to order them by sequence after the migrations, `RefuseUnknown` and `Status` to ignore them, and then a breaking change to be refused and reported by name. Each guard was verified by breaking it: judging every kind, ignoring the effect, an unguarded `ADD COLUMN` on Postgres (caught waiting for `AccessExclusiveLock` behind the reader) and on SQLite and MySQL, a guard that always skips (the four-column ledger is not upgraded), selecting a column the table lacks, ordering by time before sequence, and `TEXT` for MySQL's `state` each fail a named test.

The adoption suite, written for all three engines, starts from a database an earlier ledger migrated (a table and two `ADD COLUMN`s, one from a second owner), shows `Apply` alone failing, then adopts what the old ledger lists with its times, applies only the new migration, adopts twice to no effect, and refuses an edited migration and an unknown row with nothing recorded. It holds the lock on one connection while a second process adopts, and again while a second process applies, so each race is deterministic; it also runs two adopters at once on one database, and two processes on ten fresh SQLite files, and requires every row recorded exactly once. The prepared-adoption suite, on all three engines, reads the old ledger through the ledger's connection, returns a caller's error and a refused read with nothing recorded and the caller's error findable with `errors.Is`, then adopts with the old times and applies only the new migration. On SQLite, two processes start together on 200 fresh files opened with `journal_mode(WAL)` in the DSN, each reading its old ledger inside `AdoptPreparedDB` and then applying, and every call must succeed; the same read on the caller's own handle before `Adopt` failed in 44 of 200 rounds. The script suite runs `Script`'s statements one `Exec` at a time, as a person would, and requires `Apply` afterwards to apply nothing and to read back the injected time.

## The transaction model

[Auto mode](#auto-mode) applies the changes it plans one at a time, each with its ledger row, through the change runner. The runner's rules are fixed here because every release ever deployed against a database has to agree on them.

**One change, one transaction.** Each change runs in a transaction of its own with its ledger row, never the whole plan in one: SQLite ignores `PRAGMA foreign_keys` inside a transaction, so a table rebuild in one cascaded a delete, and a Postgres `NOT VALID` constraint validated in the same transaction keeps the table locked throughout. A failure undoes only that change and its row; every change before it stays applied and recorded, and the next start continues from there. On Postgres, under the default lock, a change is:

1. a transaction that tries the migration lock once (`pg_try_advisory_xact_lock`) and is rolled back at once when another process holds it, retried with nothing held between tries, as `Apply` does;
2. the ledger read again under the lock, `(max(seq), count(*))`, and compared with where it stood when the change was planned. When it moved, another process recorded something, so the change is rolled back unapplied and the owner is planned again. The count is what notices a row written without a `seq`, which every `Apply` of an earlier release writes;
3. `lock_timeout` set for this transaction only, after the lock, so it bounds the change's own waits and never the wait for the migration lock;
4. the change's data check, which refuses it by returning an error (duplicates under a new unique index, values a narrower type cannot hold), then its statements;
5. its row: named `change/<seq>` at the last `seq` plus one, kind `change`, with the generation it was applied under, its `Effect`, a one-line `detail` starting with the object's path, the checksum of its statements, and `applied_by`, the running program's module path and version from its build information; then `COMMIT`, which also ends the lock.

**Planning from one snapshot.** A plan is many statements: the ledger's rows, the owner's last state, the catalogue's columns, then its indexes, keys and checks, then the engine's answers on predicates and defaults. Read one statement at a time, each sees the database as it is when that statement starts, so a change another process commits between two of them is half seen: columns read before another process's `CREATE TABLE` committed and indexes read after it give a table with a key and no columns, and the plan refused to add `NOT NULL` columns to it with `ErrRefused`. Behind a transaction pooler the statements may also reach different server connections. On Postgres every plan is therefore read in one `REPEATABLE READ` transaction on the run's connection and rolled back: one snapshot for every read, one server connection behind a pooler, and nothing left behind, the temporary probes included (they run under a savepoint inside it). `Auto` opens one per plan, so when the ledger has moved by the time a change runs, step 2 above rolls the change back and the owner is planned again from a new snapshot; `PlanDB`, `Check`, `Inspect` and a dry run plan every owner from one. The snapshot holds an `ACCESS SHARE` lock on the ledger table until it ends; another process's start alters that table only when a column is missing, a ledger an earlier release made, and only then waits the few milliseconds a plan takes. On SQLite and MySQL the default lock is held for the whole run, so `Auto` plans with no other run changing the catalogue, and the reads are as before; MySQL commits each DDL statement on its own, which no read transaction could make atomic.

**A change that runs alone.** A statement that cannot run in a transaction (Postgres's `CREATE INDEX CONCURRENTLY`, SQLite's `PRAGMA foreign_keys`) cannot be covered by a transaction or its lock. Such a change takes the session form of the lock (`pg_try_advisory_lock`, tried the same way), reads the ledger, sets `lock_timeout` for the session, runs its check and statements, writes its row right after in a transaction of its own, resets `lock_timeout` and releases the lock. A session lock behind a transaction pooler can be left held on a server connection nobody owns, so on Postgres this change runs on a connection of `Config.Direct`, a pool that reaches Postgres directly. Without `Direct` it is refused with `ErrPoolerNeedsDirect`: a change `Auto` planned is refused in the plan, before any of its owner's changes run, and a hand-written migration before it runs; unless the ledger's lock is a plain `Locker` already held on the run's own connection (`LockSession`), which a caller chooses only for a direct connection. A pooler cannot be told from a direct connection by asking (an idle PgBouncer serves one client from one server connection, so every probe passes), which is why the runner does not guess: an application that connects directly passes its own pool as `Direct`.

```go
cfg := migrate.Config{Direct: directDB, LockTimeout: 2 * time.Second}
```

**SQLite and MySQL.** On SQLite the lock row (`TableLock`) is held for the whole run and each change runs in a transaction begun `BEGIN IMMEDIATE` on the run's connection, so a second process waits at `BEGIN` where the busy timeout applies. On MySQL the named lock (`GET_LOCK`) is held on the run's connection for the whole run, and every change runs alone with its row after it, because MySQL commits each DDL statement implicitly: a change that fails part-way leaves its earlier statements applied and no row, and the next start runs it again, so a MySQL change must be safe to repeat. The ledger is read again before each change on both, as on Postgres. `lock_timeout` is Postgres's alone.

**`lock_timeout`.** `Config.LockTimeout` is how long a Postgres change may wait for a lock on a table it changes; zero is `DefaultLockTimeout`, five seconds. A change that waits longer fails at once rather than queueing every other query on the table behind its own wait, rolled back, with `ErrLockTimeout` naming the owner, the change and the sessions that held the table, read best effort from `pg_locks` and `pg_stat_activity` after the rollback:

```text
migrate: a change waited too long for a table's lock: acme/widgets: table "widgets" column "note": gave up after 200ms;
"widgets" is held by pid 108 (AccessExclusiveLock, application "widgets-admin", idle in transaction): ...
```

Nothing retries it: a sleeping retry hides time, and the caller (an orchestrator, a restart) runs again once the blocking transaction has ended. A concurrent index build waits for every older transaction that writes to its table, and that wait is bounded by the same setting: measured on Postgres 17, a build behind a transaction holding an uncommitted insert fails with `lock_timeout` and leaves the index in the catalogue with `indisvalid = false`, where Postgres keeps it until it is dropped.

**`Config`.** The runner reads `Config.Direct` and `Config.LockTimeout`; the other fields are in [Auto mode](#auto-mode).

**Tests.** A fault driver fails every statement the runner sends in turn and checks what ran after it, in order: each failure in a transaction rolls back the change with its row and commits nothing, each failure alone resets `lock_timeout` once set and releases the session lock once taken, and none leaves a transaction open. On Postgres 17 and 18, SQLite and MySQL 8.4 the engine tests run the runner through `Auto` ([Auto mode](#auto-mode)): they read its rows back with SQL of their own, see a failing change leave no row, and hold the migration lock while a run starts, which waits. On Postgres a hand-written `CREATE INDEX CONCURRENTLY` is held in its first phase while a second run is started and seen waiting, under both lock kinds, and both finish with no `deadlock detected` and a valid index; a table held in `ACCESS EXCLUSIVE` mode makes a change in a transaction and one alone give up after their 200 ms with `ErrLockTimeout` naming the holder; a runner waits for the migration lock five times longer than its `lock_timeout` and still applies; and `lock_timeout` is read back unchanged on every connection a change ran on. Behind PgBouncer in transaction mode a change in a transaction applies and leaves no advisory lock and no `lock_timeout` on a pooled connection, a concurrent build without `Direct` is refused with nothing run, and on `Direct` it applies; three processes started while the lock is held each wait and between them apply every change once. Three source gates parse the package: `TestMigrate_NoBlockingLockCall` fails on a blocking advisory lock call in its SQL, `TestMigrate_CorePathStartsNoGoroutine` on a `go` statement, `TestMigrate_NoInit` on an `init`. Each guard was verified by breaking it, with the package still compiling: no ledger read under the lock, a blocking session or transaction lock, `lock_timeout` set for the session or not at all, no reset, no refusal without `Direct`, no rollback, no blockers named, the wrong `seq`, a goroutine and an `init` each fail a named test. Moving `lock_timeout` before the lock fails none and is not a guard: every lock attempt is a try that never waits, so there is nothing for it to cancel there.

## Use

`Plan` is the whole API for ordinary use: a `Set` in, ordered statements out.

```go
// One package's tables, under the name it is known by.
set, err := schema.New("ubgo/auth", auth.Tables()...)
if err != nil {
	return err
}

// Another's, which reference them. The two never imported each other.
if err := set.Add("the application", billing.Tables()...); err != nil {
	return err
}

stmts, err := migrate.Plan(postgres.Dialect{}, *set)
if err != nil {
	return err
}
for _, s := range stmts {
	if _, err := db.ExecContext(ctx, s); err != nil {
		return err
	}
}
```

Both `New` and `Add` take an owner name, and it is used only in errors. That is worth a parameter: when two modules both declare `users`, the question is always which two, and a `Set` that did not record it could only report the name. `Plan` takes the `Set` by value, so a plan cannot be changed by a later `Add`.

The order is topological over foreign keys and **deterministic**: two runs over the same `Set` produce the same slice, so the output can be committed to a repository and diffed. A cycle is an error naming the tables in it; a self-reference is not a cycle, which is the case that catches a naive implementation.

`CreateTable` renders one table if you want to assemble the plan yourself.

## Types

`SQLType` maps a `schema.Type` to one engine's spelling:

```go
migrate.SQLType(postgres.Dialect{}, col)  // "TEXT", "BIGINT", "TIMESTAMPTZ", ...
```

An engine that has no spelling for a type returns `ErrNoTypeMapping` rather than guessing:

```go
if _, err := migrate.SQLType(d, col); errors.Is(err, migrate.ErrNoTypeMapping) {
	// this engine cannot store that type; say so rather than emitting something plausible
}
```

That is the same fail-closed rule the engine packages follow. A DDL generator that silently substitutes a nearby type produces a table that accepts your writes and loses precision, which is the failure you find in production rather than at the gate.

## Indexes

`CreateIndexes` returns the `CREATE INDEX` statements for one table, separately from its `CREATE TABLE`:

```go
stmts := migrate.CreateIndexes(postgres.Dialect{}, t)
```

They are separate because they run separately in practice — an index on a large table is often built concurrently and long after the table exists — and because `Plan` needs every table to exist before any index that might reference one. It returns no error: an index declaration that cannot be rendered is a schema problem caught when the table is.

## Engines

```go
migrate.Engines()  // the engine names this package can render DDL for
```

Worth calling rather than assuming. This package renders DDL for fewer engines than `sqlb` renders queries for, and the list is the honest answer to which.

The table behind both `SQLType` and `Engines` is `schema`'s — `schema.EngineType` and `schema.EngineNames` — not this package's. It moved there so that `contrib/vet`, which checks a `Col[T]` declaration against a live catalogue, reads the same spelling this renderer writes; two copies of what a `bigint` is would have drifted.

## Checksums

[Auto mode](#auto-mode) records each module's table definitions in the ledger as a checksum, so a later start can tell a definition that changed from a database that only prints it differently. That checksum is written into every database, so its input can never change: a sqlb upgrade that moved one byte would make every install look changed. It is therefore taken over a **canonical encoding**, never over rendered SQL and never over a struct's JSON, and the encoding is versioned. `Auto` writes it in each owner's state row and `Contribution.StateChecksum` returns it; this section says what it is so the format is reviewable.

A checksum is `d1:` and the hex SHA-256 of the version 1 encoding. The encoding is text, one line per field:

```text
sqlb-def 1
engine "postgres"
table "widgets" primary_key ["id"]
table "widgets" column "id" type "bigint"
table "widgets" column "parent_id" type "bigint"
table "widgets" column "parent_id" nullable true
schema "app" table "orders" index #1 columns ["widget_id"]
schema "app" table "orders" index "orders_recent" columns ["created_at" "id"]
schema "app" table "orders" index "orders_recent" orders [{direction "DESC" nulls "NULLS LAST"} {}]
```

- The first line is the format version; a later format raises it and its checksums get a new prefix, so an older checksum is recognised rather than mistaken for a change.
- The second line names the engine. Expressions (a default, a partial index's predicate) are encoded as the text `Describe` gives, which is in the definition's own dialect, so each engine's definitions have their own encoding.
- Every other line is `<path> <field> <value>`. Names and strings are quoted with Go's `strconv.QuoteToASCII`, which escapes every non-ASCII character by its value, so no Go release changes the bytes.
- A field at its zero value writes no line, so a field `schema` gains later leaves every existing checksum as it was until a definition uses it.
- Tables are sorted by schema then name, and columns, indexes, foreign keys, checks and engine indexes by name, so declaration order does not matter. List values (key columns, referenced columns) keep their order, because there it is meaning.
- An unnamed index or foreign key is written as `index #1`, `#2` after sorting the unnamed ones by their own lines, so two of them never read as one. Two tables, columns, or named indexes or foreign keys of one name are refused. The one unnamed index a run accepts is a UNIQUE key on MySQL ([Contributions](#contributions)); its lines start with its columns, so its number follows them, and a plan knows it by its columns (`table "widgets" key ["token_hash"]`), since its number moves when another key is declared before it.
- A table's `Alias` is not encoded: it names the table in queries and is not part of what the database holds.
- An owner's rename and retirement hints ([Contributions](#contributions)) are lines at the path of the object they are about: `renamed_from ["name"]` after the object's own fields, listing every old name sorted, and `retired true` alone at the path of an object no longer declared, sorted among the declared objects of its kind (a retired constraint, whose kind is gone with it, under `constraint` after the checks). An owner with no hints writes none, which is why adding them moved no existing checksum; `v1-hints.txt` pins them.
- An owner's statements and steps ([Statements and steps](#statements-and-steps)) follow its tables, sorted by name, one line each saying what decides whether it runs: `statement "<name>" once true`, `statement "<name>" on_change "<checksum of its text>"`, `step "<name>" version "<n>"`. An owner with none writes none, so adding them moved no existing encoding.
- A column's `Identity` and `Collation` are a line each, and its `Generated` is one line with a braced value, `generated {expr "(\"n\" * 2)" stored true}`, so a column's generation is added or removed as a whole. A check is `check "<name>" expr "<predicate>"`; an engine index, which `schema` describes by name alone, is `engine_index "<name>" declared true`, so it still leaves a line.

The tests pin the format byte for byte against fixtures in `testdata/canonical`: `v1-frozen.txt` may never change, `v1-full.txt` only gains lines as `schema` gains fields, and `v1-minimal.txt` covers zero values, `v1-hints.txt` a hint of every kind, and `v1-statements.txt` a statement of every kind. A test reflects over `schema.Table`, `Column`, `Index`, `KeyOrder`, `ForeignKey`, `Generated`, `Check` and `EngineIndexRef` and fails on any field that is neither encoded nor listed as skipped with a reason.

## Generations

During a rolling deploy, a rollback, or when one pod of the previous release restarts, two releases share one database. If each simply brought the tables to its own definitions, the older release would undo what the newer one applied. So every owner states the generation of its definitions, `Contribution.Generation`, 1 or more, raised whenever its tables or statements change, and every ledger row records the generation it was written under. Before an owner is planned, its generation is compared with the highest generation over **all** of the owner's rows:

- **higher**: a new release, planned and applied;
- **the same**: planned and applied as usual, since drift and a configuration change need no new release;
- **lower**: an older release. It changes nothing for the owner, and `NewerPolicy` says whether it starts.

| `NewerPolicy` | an older release starts when |
|---|---|
| `NewerRefuseBreaking` (the zero value, the default) | every change recorded after its generation is additive; a breaking one (a rename, a drop, a narrowing) refuses with `ErrNewerDatabase`, naming each, because the release's queries would fail on the newer schema |
| `NewerRefuse` | never: any newer generation refuses with `ErrNewerDatabase` |
| `NewerAllow` | always; the breaking changes it starts beside are listed in its `OwnerBehind` |

An older release that starts is reported in `Result.Older` as an `OwnerBehind`: the owner, its `Generation`, the database's `Recorded` generation and, under `NewerAllow`, the `Breaking` change rows recorded after it and the `Unknown` hand-written migrations. What its definitions differ by is in `Result.Findings`, left as the newer release made it. A refusal reads:

```text
migrate: the database is newer than this release: acme/widgets: this release has generation 2, the database has generation 3;
a breaking change was recorded after this release's generation (NewerRefuseBreaking); recorded under generation 3: change/57 table "widgets" column "name": rename to title (breaking)
```

Only what was recorded after the release's own generation counts: a breaking change made under generation 2 is one the release of generation 2 knows. A definition that goes back to an earlier shape (A to B to A) is a new generation and applies; the release of A's first generation is still older, and refuses when a breaking change was recorded after it, because the rule reads the record and not the shapes. Under `Auto` a hand-written migration the ledger records and the contribution does not list also makes the owner older: it refuses with `ErrUnknownMigration` unless `Config.Newer` is `NewerAllow`, which lists it in `OwnerBehind.Unknown`. `Ledger.Apply` keeps its own rule, `RefuseUnknown`.

**The state row is written last.** When an owner reaches a new state, the run records it in a `state/<seq>` row: the owner's canonical encoding ([Checksums](#checksums)) in the `state` column, its `d1:` checksum, the generation, and a detail such as `state: 3 tables` (`state: 2 tables, 2 statements` for an owner with statements). It is written like any change, under the lock at the next `seq`, but after the owner's last change, or alone when only the state changed, never before the first. A run that stops part-way therefore leaves the previous state recorded, and the next run still sees every difference against it, a changed expression default included. That is also why the highest generation is read over every row and not only the state rows: a run that applied a change and stopped before its state row has still recorded the newer generation, on the change's row.

`Contribution.StateChecksum(d)` is the checksum that row records, for the contribution's tables in dialect `d`: the same in any table order and on any sqlb release that renders the same definition, and different per engine, since the engine is in the encoding.

### Forgetting to raise a generation is a test failure

The rule rests on one habit, raising the generation with every change, so it is a test instead of a habit. `migratetest.Generations` records each owner's generation and state checksum in a file the library commits, and fails when a state changed under the same generation:

```go
import "github.com/ubgo/sqlb/contrib/migrate/migratetest"

func TestGenerations(t *testing.T) {
	migratetest.Generations(t, "testdata/generations.txt", pg.Dialect{}, widgets.Contribution(), orders.Contribution())
}
```

```text
# Each owner's generation and state checksum, per engine, written by migratetest.Generations.
# A state that changes needs a higher generation; rewrite this file with SQLB_UPDATE_GENERATIONS=1.
"acme/orders" postgres 1 d1:6f0c...
"acme/widgets" postgres 2 d1:91ab...
```

- A state that changed under the recorded generation fails (`raise its Generation`), and so does a generation lower than the recorded one. Neither is ever written to the file: the fix is the generation.
- A record that is missing or out of date (a new owner, a raised generation, an owner no longer contributed, no file yet) fails and lists the lines it expected and the lines the file holds. The helper never writes the file on its own, so a test that passes in CI passes against the record that was committed. Run the tests with `SQLB_UPDATE_GENERATIONS=1` to write it, then review and commit it. It is an environment variable rather than a test flag because a flag in a helper package registers itself in every test binary that imports it.
- Lines are keyed by owner and engine, so one file serves a library tested on several engines; a call rewrites only its own engine's lines, and must pass every contribution the file records for that engine.

**Tests.** `judgeOwner`, the rule, is a pure function, tested in fifteen cases under each of the three policies: no rows, rows without a generation, the same generation, a higher one, a lower one after additive rows, after a breaking row, with a breaking row only at its own generation, a run that stopped before its state row, another owner's newer rows, and four releases around an A to B to A history. A policy outside the three is refused. On Postgres 17 and 18, SQLite and MySQL 8.4 the engine tests run two releases of one owner through `Auto`: the newer adds a column, and its state row is read back with SQL of their own (name, seq, generation 2, checksum equal to `StateChecksum`, the encoding naming the engine and the column). The older release then changes nothing, writes no row, reports the column, passes `Check` and refuses under `NewerRefuse`; a breaking change row written by hand as a release of generation 3 would write it makes the newer one refuse by default, naming it, `Inspect` show the refusal, and `NewerAllow` start with the change listed. `migratetest`'s own tests write a record, refuse a changed state and a lowered generation with the variable set, keep each engine's lines apart, drop an owner no longer contributed, and refuse malformed input. Each guard was verified by breaking it with the packages still compiling: `<` made `<=` in either comparison, the effect ignored, the highest generation read from state rows only, the state row named or checksummed as a change, and the helper writing without the variable or recording a changed state each fail a named test.

## Contributions

A library hands the application one `Contribution`; the application passes every contribution to one run, so two runs never judge one owner against different sets. Beside `Owner`, `Tables` and `Generation` it carries what the definitions alone cannot say:

```go
func Contribution() migrate.Contribution {
	return migrate.Contribution{
		Owner:      "acme/widgets",
		Generation: 3,
		Tables:     []migrate.Table{widgetsTable},
		Engines:    []migrate.Engine{migrate.EnginePostgres, migrate.EngineSQLite},
		Requires:   []string{"pg_trgm"},
		Migrations: []migrate.Migration{{Name: "0001_seed", Script: seed}},
		Statements: []migrate.Statement{migrate.Once("backfill_titles", migrate.Write(backfillTitles))},
		Renames: []migrate.Rename{
			migrate.RenameColumn(Title, "name"),
			migrate.RenameIndex(widgetsByTitle, "widgets_by_name"),
		},
		Retired: []migrate.Retirement{migrate.RetireTable(sqlb.Table{Name: "widget_tags"})},
	}
}
```

- `Engines` lists the engines the tables are written for, from the closed set `EnginePostgres`, `EngineSQLite` and `EngineMySQL`; empty means every engine.
- `Requires` names the extensions the tables need. The application declares each one once, with its schema and version, in `Config.Extensions`, and validation refuses a required name it does not declare, so two libraries never ask for one extension in two schemas and a library never creates one itself ([Extensions](#extensions)). It is only checked, so it is not part of the owner's state.
- `After` names owners this one runs after, beyond those its foreign keys reference and the tables it extends, which already come first: an owner whose statement reads or writes another owner's table, a data step that copies its rows into a library's table, names that owner, since a statement's tables are not read from its text and the run otherwise orders such owners by name (see **Order** under [Auto mode](#auto-mode)). Each name is another contribution's owner in the same run. It is only checked and followed, so it is not part of the owner's state.
- `Migrations` are the owner's hand-written migrations, run by `Auto` before its definitions and recorded in the same ledger as `Ledger.Apply` records them ([Auto mode](#auto-mode)). A migration's `Owner` is empty, meaning the contribution's, or equal to it.
- `Statements` are the owner's statements and Go steps, run after its definitions in the order written ([Statements and steps](#statements-and-steps)): the home of a backfill, which needs the tables to exist.
- `Renames` say which declared object had another name, since a plan never guesses one: `RenameTable(to, from)`, `RenameColumn(to, from)`, `RenameIndex(to, from)` and `RenameConstraint(to, from)`. Each takes the declared object itself, the `sqlb.Table`, the `Col[T]` the queries use, the index builder the table carries (any `NamedIndex`: a value with `IndexName` and `ClauseTable`, as every engine's `CREATE INDEX` builder is, and on MySQL a named key declared inside `CREATE TABLE`, `mysql.TableIndex`, `mysql.TableFulltext` or `mysql.Unique`, for a library that declares its indexes in the one statement since MySQL has no `CREATE INDEX IF NOT EXISTS`) or the `ddl.TableConstraint`, so the new name cannot be misspelt; the old name is a string because nothing declares it any more.
- `Enums` are the owner's native Postgres enum types, each the `pg.CreateEnum` statement that creates it, so its labels are written once; a run creates a missing type and adds missing labels in the declared order before the owner's table changes, and refuses a label removed or moved ([Native enums](#native-enums)). Postgres only.
- `Extend` adds the owner's columns and indexes to a table another contribution declares, a plugin's column on its library's table, recorded and compared as this owner's ([Extending another owner's table](#extending-another-owners-table)).
- `Retired` names objects the owner declared once and no longer declares: `RetireTable(t)`, `RetireColumn(t, name)`, `RetireIndex(t, name)` (with `.Concurrently()` for an index dropped `CONCURRENTLY`) and `RetireConstraint(c)`. A retired object is dropped only when the application sets `Config.AllowDrop`; one that is simply missing from the definitions is never dropped ([Retiring and dropping](#retiring-and-dropping)).
- `Moves` say which declared tables another owner held before, a plugin's table the core now declares: `MovedFrom(t, "acme/plugin")`. The table keeps its rows; until the owner's state names it, a run plans it with what the previous owner recorded, so the release that moves it may also change it ([Moving a table to another owner](#moving-a-table-to-another-owner)).

Renames, retirements, enums, extensions and statements are part of the owner's state ([Checksums](#checksums)), so adding one is a change of definitions and needs a new generation, which `migratetest.Generations` enforces. Moves are not: declaring the moved table already changed the definitions, and a move that ran is removed with no new generation.

**Validation.** Before a run uses a connection it checks every contribution against the run's `Config.Dialect` and reports every refusal at once, each naming the owner and the object (`migrate: refused acme/widgets: table "widgets" column "Note": the name "Note" must be lower case`). It refuses:

- a dialect other than Postgres, SQLite and MySQL, a table that is nil or does not describe itself, and a statement that does not render for the run's engine;
- an empty owner, the owner `app` (reserved for the rows the run writes for the application's own extensions), and an owner two contributions share;
- a generation below 1;
- an engine outside the closed set, and a run on an engine a contribution's `Engines` leaves out;
- a table written for another engine than the run's, or one that cannot say which engine it is written for (every `CREATE TABLE` builder says, through `Dialect()`), since its defaults and predicates are text in its own dialect;
- a name with an upper-case letter, unless the owner's `Engines` lists `postgres` alone: Postgres keeps a quoted name's case and this module quotes every name, so `pg.CreateTable(sqlb.Table{Name: "Leases"})` is one table spelled one way, while SQLite matches every name regardless of case (`"Leases"` and `"leases"` are one table, and `sqlite_master` keeps the spelling written, so a catalogue read by the other spelling misses it) and MySQL every column and index name, measured on SQLite 3.50 and MySQL 8.4 (`TestNames_SQLiteAndMySQLMatchRegardlessOfCase`). Even then two names of one owner that differ only in case are refused, since a reader cannot tell them apart. `TestMixedCase_Postgres` adopts mixed-case tables an older start-up made by hand, then adds, renames (table, column, index; the primary key follows the table) and drops (check, index, column), each read back by its exact name;
- a name longer than the engine keeps, Postgres 63 bytes, MySQL 64 characters, SQLite no limit, because Postgres truncates a longer name with only a notice and the run would then plan it again every time. Only the declared names count: the temporary name a changed index is built under is `<name>_sqlb_new` while that fits, and otherwise the name cut to fit, `_`, eight hex digits of SHA-256 of the whole name, and `_sqlb_new` (a 63-byte `<45 bytes of the name>_1a2b3c4d_sqlb_new` on Postgres), so an index named up to the limit, which an earlier release may have made, is adopted and can still change;
- an index whose temporary name is another index's name, or another index's temporary name, in the same namespace (a schema on Postgres, a table on MySQL): a replace would build over that index, and the next run take it for a leftover and drop it. Short of a 32-bit hash collision, only an index declared under another's temporary name, `x` beside `x_sqlb_new`, meets this;
- an unnamed index or foreign key, because a plan matches them by name. The exception is an unnamed UNIQUE key on MySQL (`mysql.UnnamedUnique(col)`, what an inline `token_hash VARCHAR(100) NOT NULL UNIQUE` made): MySQL names it after its first column, then `<column>_2`, `_3` when the name is taken, so the name depends on the order an install's statements ran, and the key is known by its columns instead; the same columns declared twice are refused. On SQLite an unnamed key is refused with the advice to name it (`sqlite.Unique(col).Named(...)`): SQLite builds `sqlite_autoindex_<table>_<n>` for it, and a plan matches a named key to that index by its columns, so any name adopts the table as it is. On Postgres it is refused with the name Postgres gives it, `<table>_<columns>_key`, the table and the columns cut as Postgres cuts them until the whole fits 63 bytes, the longer first (a taken name is numbered, `_key1`; the catalogue has the final word), which every later change addresses it by; measured on Postgres 17 and MySQL 8.4;
- a table or index name another table or index has where the engine keeps them in one namespace, in any contribution, naming both: on Postgres and SQLite tables and indexes share one namespace per schema; on MySQL an index name is unique per table only and apart from table names, so two tables may each have an index `token_hash` (two inline UNIQUE columns of that name make exactly that) and an index may share a table's name. Validation sees only the run's contributions; a name an owner of another `Auto` call, or an object no owner declares, already holds is refused by the plan (`ErrNameTaken`, [What auto mode changes and refuses](#what-auto-mode-changes-and-refuses));
- a retirement of an object still declared, or on a table the owner does not declare, one marked `Concurrently` that is not an index's, and a foreign key of any owner to a retired table;
- a rename whose new name the owner does not declare, whose old name it still declares, or that renames an object to its own name;
- a move (`Moves`) with no table or owner, from the owner itself or from `app`, of a table the owner does not declare in `Tables` (one it only extends included), or two moves of one table; a previous owner of the run that still declares the table is refused by the name and rename rules above;
- an extension (`Extend`) of a table no contribution of the run declares, of a table the owner declares itself, or of one table twice by one owner; an extension column or index on another table, an index written for another engine, and an index naming a column neither the extension nor the extended table declares; a column or index name two owners say something about on one table (one declares it and another declares, renames from or retires it), naming both; a rename of a table the owner only extends, and a rename or retirement of a constraint on it;
- a migration whose `Owner` is another owner;
- a table that builds an index `CONCURRENTLY` with `IF NOT EXISTS`, which would skip the invalid index a failed concurrent build leaves, on every later run. It reads the statements the table builds, so it holds for any `Table`;
- a statement not made by `Once`, `OnChange` or `Step`; one with no name, a name holding `/`, or a name another statement of the owner has, since its ledger row is named by it; a statement with no script or a script made from a nil builder or empty `Raw` text; a step with a version below 1 or no function;
- a `Raw` script for an engine outside the closed set, and a `Once` or `OnChange` statement with no script for an engine the owner runs on: each engine `Engines` lists, or all three when it lists none, checked whatever engine the run is on, so "not on this engine" is said once, in `Engines`;
- an extension in `Requires` that `Config.Extensions` does not declare;
- an `After` name that is empty, the owner itself, or an owner no contribution of the run has, since a misspelt name would leave the run ordering by name;
- `Enums` on SQLite or MySQL (`ErrNotInPhase1`), a nil enum or one whose `Describe` fails, an enum's name in upper case (unless the owner runs on Postgres alone) or longer than 63 bytes, a label longer than 63 bytes or declared twice, and an enum another owner declares or a table of the run shares the name of, since a Postgres type shares its schema's namespace with the tables' row types.

`Auto`, `PlanDB`, `Check` and `Inspect` each validate before they use the connection, and also refuse a hand-written migration with no name or no script or a name used twice (`ErrBadMigration`). Its tests hold one refusal case or more per rule, each naming the owner and the object, and a detector walks the list of rules and fails on a rule with no case.

## Statements and steps

A release sometimes has to change data, not only tables: fill a column it just added from the rows already there, convert a value, keep a view or a function equal to its definition. A hand-written migration cannot hold that work, because it runs before the definitions: on a fresh database the column a backfill fills does not exist yet. `Contribution.Statements` is its home. Each statement runs after the owner's tables, in the order written, as one change with its ledger row, so a database a hundred releases old and a fresh one reach the same place the same way. On a fresh database the tables are created empty, so the backfill finds no row to fill and is recorded as done; on an old one it fills the rows that need it.

```go
var (
	W    = sqlb.Table{Name: "widgets"}
	SKU  = sqlb.Col[string](W, "sku")
	Slug = sqlb.Col[string](W, "slug") // declared ddl.Column(Slug).Nullable() in this release
)

// Every widget an older release made gets its slug; on a fresh database
// there is none, and nothing is written.
var backfillSlugs = migrate.Once("backfill_widget_slugs",
	migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(W).Set(sqlb.SetExpr(Slug, SKU)).Where(sqlb.IsNull(Slug))))

// A view kept equal to its definition, run again whenever its text changes.
// SQLite has no CREATE OR REPLACE VIEW, so its scripts drop it first.
var liveWidgets = migrate.OnChange("live_widgets",
	migrate.Postgres(pg.CreateView(pg.View{Name: "live_widgets"}).OrReplace().As(pg.Select(SKU, Slug).From(W))),
	migrate.SQLite(sqlite.DropView(sqlite.View{Name: "live_widgets"}).IfExists()),
	migrate.SQLite(sqlite.CreateView(sqlite.View{Name: "live_widgets"}).As(sqlite.Select(SKU, Slug).From(W))),
)

// Work SQL does not say, in Go, in the change's transaction.
var normalise = migrate.Step("normalise_skus", 1, func(ctx context.Context, tx sqlb.DBTX) error {
	return normaliseSKUs(ctx, tx)
})

func Contribution() migrate.Contribution {
	return migrate.Contribution{
		Owner: "acme/widgets", Generation: 4, Tables: []migrate.Table{widgetsTable},
		Engines:    []migrate.Engine{migrate.EnginePostgres, migrate.EngineSQLite},
		Statements: []migrate.Statement{backfillSlugs, liveWidgets, normalise},
	}
}
```

**How each one runs.**

| Kind | Runs | Its ledger row | When its text or version changes |
|---|---|---|---|
| `Once(name, scripts...)` | once per name, ever; on MySQL, a statement with any script but `Write` must be marked `.Idempotent()` (see **`Once` on MySQL** below) | `statement/<name>`, the checksum of the text it ran | reported as a finding ("changed after it ran; give it a new name to run it again"), never run again, never an error: a sqlb release that renders a builder differently must not stop every application |
| `OnChange(name, scripts...)` | again whenever its rendered text differs from the recorded one; for idempotent definitions such as `CREATE OR REPLACE VIEW` | `statement/<name>`, updated in place on every run again: its checksum, seq, generation and `applied_at` move, and no second row is added | runs again |
| `Step(name, version, fn)` | once per name and version; raise the version to run it again | `step/<name>/<version>`, the version as its checksum | a new version runs |

**The same work under another text: `Formerly`.** A `Once` statement's text can change while its work stays the same: a table it names is renamed in the same release by a `RenameTable` hint, so a database that ran it recorded the checksum of the old name's text. Without help that is the finding above on every start, and `Inspect` lists the statement as `Changed`, which a start gated on `CheckSchema`-style checks reads as a database that does not match. `Once(name, scripts...).Formerly(oldScripts...)` names the scripts it ran as before: a row recorded with their checksum, rendered for the run's engine, counts as this statement having run, so it is not run again, is no finding and is not `Changed`. The old scripts are never run; a fresh database runs the new text. Each call adds an alternative. Validation refuses `Formerly` on an `OnChange` statement (which runs again when its text changes, as it is meant to) or a step, and a call with no script. `TestStatements_AOnceThatRanAsItsFormerTextIsDone` on Postgres 17 and 18; without the check its finding returns.

**Work a numbered migration already did: `DoneBy`.** A module that switches from numbered migrations deletes them, and data work one of them did (an `UPDATE` converting prices to cents, say) moves into a `Once` statement, because a database at an older migration still needs it. Run on a database that ran the migration, a statement that is not idempotent would do the work twice. `Once(name, scripts...).DoneBy("0006_prices_in_cents")` says which migration did it:

```go
var pricesInCents = migrate.Once("prices_in_cents",
	migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(W).Set(sqlb.SetExpr(Price, sqlb.Mul(Price, sqlb.Param[int64](100)))).All())).
	DoneBy("0006_prices_in_cents")
```

| The owner's ledger | What the statement does |
|---|---|
| records a migration or baseline row named by `DoneBy` (rows `Config.Legacy` adopts in the same run count, and so does a migration the plan runs before the statements) | not run; its row `statement/<name>` is recorded with the checksum of the text it would have run and the detail `done by migration "<m>", recorded without running`, so status and the state agree and no later start runs it |
| records none of the owner's migration or baseline rows: a fresh database, or one auto mode made | runs, as a `Once` does |
| records some of them, but none named by `DoneBy` | refused (`ErrRefused`), naming the statement and the name: a misspelt name, or a database older than that migration, which `DoneBy` alone does not support; nothing of the owner runs |

**A database older than the migration: `IsMigration`.** With `DoneBy` alone, a database at the fifth migration must first reach the sixth with the last numbered release before it can switch, because running the statement there could be a misspelt name doing the work twice. When the statement *is* the sixth migration's work, say so instead, and the database switches directly:

```go
var pricesInCents = migrate.Once("prices_in_cents", ...).IsMigration("0006_prices_in_cents")
```

`IsMigration(m)` is a fact about the statement, not a switch on the run: it counts the statement done where the ledger records `m`, exactly as `DoneBy(m)`, and runs it where the owner has numbered history without `m` and the database is provably older than `m`, since the work was never done there. Provably older means: when the owner's `Config.Legacy` entries give `LegacyLedger.Known`, `m` is in `Known` and the ledger does not record it (every row `Known` does not list is reported as newer, so nothing unknown can hide); without `Known`, every numbered migration the ledger records for the owner sorts before `m`, compared as bytes, so numbered names must sort in the order they ran (zero-padded, `0009` before `0010`). A missing `m` with a later name recorded is refused, naming the later names: a misspelt name, or names that do not sort. The change it runs has the detail `run once: the work of migration "<m>", which this database is older than`; a fresh database runs it as any `Once`. A statement is the work of one migration; `DoneBy` may still name others whose rows also count it done. `DoneBy` alone stays the default for a statement that is not one migration's work.

Validation refuses `DoneBy` and `IsMigration` on an `OnChange` statement or a step (they run again by design), an empty or repeated name, `IsMigration` called twice, and a name the owner cannot have had: when the owner's `Config.Legacy` entries give `LegacyLedger.Known`, one neither `Known` nor `Contribution.Migrations` lists, so a misspelt name stops the start before any read; without `Known`, one its `Contribution.Migrations` does not list when `Config.Legacy` names no old ledger of the owner's. Without `Known` a name in an old ledger is checked against the ledger when the owner is planned, by the third row above. A statement recorded without running writes only its ledger row, so it is bookkeeping like the state row and an adoption, not something the database lacks: it is in `OwnerStatus.Recording` with that detail and no script, never in `Pending`, `PlanDB`, `StatusOf`'s `Pending` or `Check`'s list, and `status --strict` does not fail on it. So a start-up gate run before the first `Auto` passes on the database the last numbered release migrated, data steps included, where `Auto` adopts the old ledger and records the statement. `Auto` still lists it in `Result.Applied` with no script, since it wrote the row, and a dry run reports it as `Auto` does. On a database older than the migration, the `IsMigration` statement is work the database never got: it is pending everywhere until it ran.

**An application with no numbered history: `Config.NoHistory`.** A library that moved to auto mode marks its data steps `IsMigration` for the databases its numbered releases made, and hands the application `Legacy` entries for its old ledger. An application whose every install was made by auto mode has no such database and drops those entries; `Config.NoHistory` says so, and a `DoneBy` or `IsMigration` name is then not held to an old ledger, so the library's contribution is accepted as it is and each such statement runs once like any other (no ledger can record its migration). Validation refuses `NoHistory` beside a `Legacy` entry. `TestNoHistory_ALibrarysMarkedStepsRunOnce` (Postgres 17): refused without either, refused with both, the step run once with `NoHistory`, a second run writing nothing.

A statement that the ledger records with its current text is skipped, so a second start runs nothing. A `StepFunc` gets the change's transaction, holding the migration lock: what it writes commits with its row or not at all. It may read and write rows, never change the schema, and it runs on every engine the owner runs on.

**Scripts.** A statement is text rendered from a builder, never a string the caller formats, so what runs is what the ledger checksums, `Changes.SQL` prints and a reviewer reads. Each `EngineScript` says which engines it is for, and a run renders the scripts that apply to its engine, in order:

- `Postgres(b)`, `SQLite(b)` and `MySQL(b)` take an engine builder (any `Builder`, a value with `Build() (ddl.Script, error)`: `pg.CreateView`, `pg.CreateFunction`) and run on that engine only. The builder's flags are kept, so a statement that cannot run in a transaction runs alone.
- `Portable(b)` takes a core `ddl` builder the contribution made in the run's dialect, and runs on every engine.
- `Write(w)` takes a core `INSERT`, `UPDATE` or `DELETE` ready to build (a `WriteStatement`: `sqlb.InsertReady`, `sqlb.FilteredUpdate`, `sqlb.FilteredDelete`) and runs on every engine. It is rendered in the run's dialect with every value written as a literal, as DDL is, so the statement is whole text with its values in it; a value the dialect cannot write as a literal, or a Postgres-only clause in a SQLite run, stops validation instead of being guessed.
- `Raw(engine, sql)` is the escape hatch for what no builder renders yet, run as written inside the change's transaction, except on MySQL, where the change runs alone with its row written after it, since text can hold DDL. `RawSQL` is a named string type, not an alias, so a string assembled at run time needs an explicit `migrate.RawSQL(s)` at the call site, where a reviewer sees it; a constant converts by itself.

The type is `EngineScript`, not `Script`, because in this package `Migration.Script` and `Change.Script` are a `ddl.Script`, statements already rendered, while an `EngineScript` is a builder rendered only for the engine a run is on.

**Engines.** "Not on this engine" is said once, in `Contribution.Engines`. Validation refuses a `Once` or `OnChange` statement with no script for an engine the owner runs on (every engine when `Engines` is empty), checked for every listed engine whatever engine the run is on, so a library tested on Postgres finds out there that its SQLite script is missing. On MySQL, which commits DDL implicitly, a change runs alone with its row written after it; a step and a statement of `Write` scripts only write rows, which MySQL rolls back, so they run in one transaction with their row as on the other engines.

**`Once` on MySQL: `Idempotent`.** MySQL commits DDL implicitly, so a `Once` statement with any script but `Write` (an engine or `Portable` builder, or `Raw` text, which may hold DDL) runs outside the change's transaction there, and its ledger row is written after it in a transaction of its own. A process that dies between the two leaves the work done and no row, and the next start runs the statement again: a `CREATE INDEX` then fails on the index it already made, and an `INSERT` adds its rows twice. Validation therefore refuses such a statement for an owner that runs on MySQL unless its author marks it repeatable:

```go
// An owner on MySQL only. IF NOT EXISTS (MySQL 8.0.29 and later) finds the
// trigger on a second run and does nothing, so the statement is repeatable.
var auditOrders = migrate.Once("orders_audit_trigger",
	migrate.Raw(migrate.EngineMySQL, "CREATE TRIGGER IF NOT EXISTS orders_audit AFTER INSERT ON orders FOR EACH ROW INSERT INTO orders_audit (order_id) VALUES (NEW.id)"),
).Idempotent()
```

`Idempotent()` states a fact about the statement: each part either finds its work done or does it again to the same end (`IF NOT EXISTS`, an `IfNotExists` builder, `CREATE OR REPLACE`, `DROP ... IF EXISTS` before a `CREATE`, an `UPDATE` whose `WHERE` finds only the rows still to change). The library takes the author's word for it rather than reading the SQL, because the guard is in SQL text, and a `Portable` script shows it only in a MySQL rendering that a run on another engine never makes. Reading only which scripts apply to MySQL keeps the answer the same on every engine, so a library tested on Postgres or SQLite is refused there too, as for a missing script. A statement of `Write` scripts needs no mark: MySQL rolls rows back, so it commits with its row. An owner whose `Engines` leaves MySQL out needs none either, and on Postgres and SQLite, where DDL commits with its row, the mark changes nothing. It is not part of the owner's state and does not change the statement's text. Validation refuses `Idempotent` on an `OnChange` statement, which runs again whenever its text changes and so must be idempotent already, and on a step, which runs in one transaction with its row on every engine (a step must not change the schema; on MySQL a schema change would also commit that transaction before the row).

**Generations.** Statements are part of the owner's state: a `Once` by its name, an `OnChange` by the checksum of its text, a step by its version, after the tables' lines (`statement "backfill_widget_slugs" once true`, `step "normalise_skus" version "1"`). Adding a statement, changing an `OnChange` statement's text or raising a step's version is therefore a change of the owner's definitions and needs a new `Generation`, which `migratetest.Generations` enforces; otherwise an older release of the same generation would run the old `OnChange` text again, and the two would undo each other on every start. A changed `Once` text moves nothing, since its text no longer decides anything. A `Once` with `DoneBy` adds one line naming its migrations, sorted (`statement "prices_in_cents" done_by ["0006_prices_in_cents"]`), since they decide whether it runs, and one with `IsMigration` a line naming its migration (`statement "prices_in_cents" is_migration ["0006_prices_in_cents"]`), since it decides whether it runs on an older database; one without either writes neither. An owner with no statements writes none of these lines.

**Planning.** `PlanDB` lists the statements still to run after the definitions' changes, and `Check` fails with `ErrPending` while one has not run; a `Once` recorded without running (`DoneBy`, `IsMigration`) is not one of them, and is in `OwnerStatus.Recording` instead. `Inspect` names each changed `Once` in `OwnerStatus.Changed` as `statement/<name>`, beside the changed migrations. An owner this release is older for runs none of its statements.

**Tests.** The unit tests render each wrapper on each engine, write a `Write` with its values as literals and refuse one with a value that has none, plan every kind against ledger rows recorded as they are now, with an older text or version, and under another kind's row, pin the encoding of every kind byte for byte (`testdata/canonical/v1-statements.txt`), hold each validation rule to its refusal cases, and drive the runner with the fault driver: an `OnChange` row updated in the change's transaction and a missing row refused, a step in the transaction and its failure rolled back with no row, a MySQL change of rows in one transaction with its row. On Postgres 17 and 18, `enginetest` runs the release after a module's switch from numbered migrations: widgets the older release wrote get their new slug column filled by a `Write` backfill and their names changed by a Go step, after the column is added, with `PlanDB` and `Check` listing both first; a second start writes nothing and a widget written since is left alone. The same release on an empty database creates the tables, records the backfill and the step as run with nothing filled, and leaves a later widget alone. An `OnChange` view changed twice over three starts keeps one row whose checksum, seq and generation move each time, the view showing each version's rows, and a fourth start does nothing. A changed `Once` is a finding: not run again, its row and the data it wrote as they were, nothing pending, named in `Inspect`. `DoneBy` runs with a statement that multiplies every price by 100, so running it twice shows: on a database whose sixth migration did it, adopted in the same run, adopted by an earlier release, or adopted from a ledger table of the module's own that only the run's adoption copies, it is recorded without running, the prices stay, and a second start writes nothing; on a fresh database and one auto mode made it runs; a misspelt name, and a database older than the migration, are refused with nothing run or recorded. Leaving out the plan's refusal, running the statement anyway, judging it by the ledger without the rows adoption will make, checksumming its row over no text, leaving `done_by` out of the state, accepting `DoneBy` on other kinds or a name the owner never had, and appending to the receiver's names were each broken with the package still compiling, and each failed its test. `IsMigration` runs with the same statement: on a database at the fifth migration it runs once, the prices becoming 500 and 700, both with every recorded name sorting before it and with `Known` listing it, while `DoneBy` alone refuses that database; on one the sixth migration ran it is recorded without running; a misspelt name with the real one recorded after it is refused with nothing run or recorded (`TestIsMigration_*`). Treating every database as older, ignoring `Known`'s answer, not running where older, accepting a second `IsMigration`, and leaving `is_migration` out of the state were each broken with the package still compiling, and each failed a named test. Inserting a second row for an `OnChange` run again, running a changed `Once` again, running statements before the tables, skipping the engine check, counting a row run again as a new one, leaving the `OnChange` checksum or the statements out of the state, running a MySQL change of rows alone, committing an update that found no row, binding a `Write`'s values, ignoring a statement that does not render, ignoring a step's error and keeping statements in written order in the state were each broken with the package still compiling, and each failed its test. `TestValidateContributions_AOnceMySQLRunsAloneMustBeIdempotent` holds the `Idempotent` rule to the same answer on Postgres, SQLite and MySQL runs: `Write` scripts and an owner off MySQL pass unmarked, a marked statement passes, and `Portable` DDL, a MySQL `Raw` insert after a `Write` (named as script 2) and a MySQL builder's `SkipIf`-guarded index are refused unmarked. On MySQL 8.4, `TestStatements_MySQLOnceInterruptedBeforeItsRow` injects the crash with a trigger on the ledger that fails the statement's row insert after the statement committed: a guarded index is found built with no row, the next start runs it again and records it once, and a third writes nothing; a `Write` is rolled back with its row; a plain `CREATE INDEX` wrongly marked `Idempotent` fails the next start with a duplicate key name, which is what the mark is for; and an unmarked one is refused as `ErrInvalid` with nothing run or recorded. Dropping the rule, counting a `Write`, judging every owner as on MySQL, ignoring the mark, and accepting it on other kinds were each broken with the package still compiling, and each failed a named test.

## What auto mode changes and refuses

[Auto mode](#auto-mode) compares each owner's definitions with the live database and turns every difference into a change it makes, a refusal that stops the run, or a finding it reports and leaves alone. What it does, on each engine:

| Difference | Postgres | SQLite | MySQL 8 |
|---|---|---|---|
| a declared table the database lacks | created, with the indexes the table carries | created | created |
| a declared column the table lacks, nullable or with a default | added | added, by `ADD COLUMN` when SQLite's takes it and otherwise by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)) | added |
| a declared index the table lacks: plain, partial, unique, or an engine index | added, `CONCURRENTLY` when it says `Concurrently()`; a unique one after a check for duplicate keys | added: the table's carried `CREATE INDEX`, in the change's transaction; a unique one after a check for duplicate keys; a `UNIQUE` constraint inside `CREATE TABLE` by the table's rebuild | added: the carried `CREATE INDEX` with its `IF NOT EXISTS` guard, alone with its row after it, so it is safe to repeat; a unique one after a check for duplicate keys; a key written inside `CREATE TABLE` (`mysql.Unique`, `UnnamedUnique`, `TableIndex`) by `ALTER TABLE … ADD` of the table's own declaration of it, a unique one after the same check |
| a declared index the database holds invalid, left by a failed `CREATE INDEX CONCURRENTLY` | dropped `CONCURRENTLY` and built again | n/a | n/a |
| a declared index whose columns, order, uniqueness or predicate changed since the owner last declared it | replaced: built under a temporary name, the old one dropped, the new one renamed; into or from a `UNIQUE` constraint refused before anything runs, since Postgres neither drops a constraint's index by itself nor builds one under another name: retire it and declare the key under a new name | replaced: `DROP INDEX` and the declared `CREATE INDEX` in one change; into or from a `UNIQUE` constraint by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)) | replaced: the declared index built under a temporary name, then one `ALTER TABLE` dropping the old and renaming the new; a key written inside `CREATE TABLE` refused |
| a column's type widened: a longer `varchar`, `varchar` to `text`, a wider integer, a `numeric` of greater precision and the same scale | changed; a wider integer flagged as rewriting the table | changed by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)) when the type keeps its affinity (`integer` to `bigint`, `varchar(20)` to `text`) | changed by the column's `MODIFY COLUMN` ([MySQL's changes](#on-sqlite-and-mysql-phase-2)), against MySQL's own closed table: a wider integer, a longer `VARCHAR`, a `VARCHAR` to a `TEXT` type that holds it, a larger `TEXT` or `BLOB` type, a `DECIMAL` of greater precision, `FLOAT` to `DOUBLE` |
| any other change of a column's type: a narrowing or a conversion | changed under `AllowTypeChange`, once every value is checked to convert; refused without it | changed by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)) under `AllowTypeChange`, once every value is checked to survive the new affinity; refused without it | changed by the column's `MODIFY COLUMN` under `AllowTypeChange`, once every value is copied into a temporary column of the declared type without an error or a warning; refused without it |
| a column's collation the definition changed since the owner's recorded state, a declared one removed included | changed by `ALTER COLUMN … SET DATA TYPE` with the column's own type and the new `COLLATE`, or none for the database's default: the rows are not rewritten, every index on the column is built again; refused on a column a view uses; on a column a foreign key joins, together with every column the keys join to it when each is declared with the new collation, in one transaction that drops the keys and adds them again, and alone otherwise | changed by the table's rebuild, which writes the new `COLLATE`, or none for `BINARY` | changed by the column's `MODIFY COLUMN`, none for the table's default, which copies the table; a collation of another character set after a check that every value converts; on a column a foreign key joins, together with every column the keys join to it, in one change under `LOCK TABLES` with `foreign_key_checks` off (MySQL refuses either side alone, 3780), refused when one of them is not declared with the new collation |
| a declared table or column comment the database lacks or has otherwise | set with `COMMENT ON`, also on a table adopted for the first time; a created table or an added column carries it | not compared: SQLite has no comments | carried inline by `CREATE TABLE` and `ADD COLUMN`; a changed table comment set with `ALTER TABLE … COMMENT`, a changed column comment by the column's `MODIFY COLUMN` |
| a column's default: a literal changed, added or dropped, or an expression the definition changed since the owner's recorded state | set with `SET DEFAULT` or dropped with `DROP DEFAULT`; an expression the catalogue only prints otherwise is left alone | set or dropped by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)) | `ALTER COLUMN … SET DEFAULT` with the declared text, or `DROP DEFAULT`; on a JSON, `TEXT`, `BLOB` or spatial column, which MySQL refuses that on, and whenever the column changes otherwise too, in the column's `MODIFY COLUMN` |
| a column's nullability | `DROP NOT NULL`; `SET NOT NULL` as three changes, through a check added `NOT VALID` and validated, after a check that no row holds `NULL` | set or dropped by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)), `NOT NULL` after a check that no row holds `NULL` | set or dropped by the column's `MODIFY COLUMN`, `NOT NULL` after a check that no row holds `NULL` |
| a declared foreign key or check the table lacks | added `NOT VALID` by one change and validated by the next, each after a check of the rows it would refuse; one declared `NOT ENFORCED` added plainly, with nothing to validate | added by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)), after a check of the rows it would refuse | added by `ALTER TABLE … ADD CONSTRAINT`, after a check of the rows it would refuse; MySQL holds nothing `NOT VALID` |
| a named check whose predicate changed since the owner last declared it; a foreign key or check the database holds `NOT VALID` | the check dropped and added `NOT VALID` in one change, then validated; a constraint held `NOT VALID` validated, never added again | the check replaced by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)); nothing is ever held `NOT VALID` | the check dropped and added in one `ALTER TABLE`, after a check of the rows; MySQL reprints a predicate, so a check counts as changed when its definition changed since the owner's recorded state |
| a declared table, column, index, foreign key or check the database has under the name a `Rename` hint says it had | renamed before anything else, each a breaking change; a table's `<table>_pkey` renamed with it, the sequences its serial and identity columns own (`<table>_<column>_seq`), and on Postgres 18 its `<table>_<column>_not_null` constraints; refused when the database has both names | a table or column renamed by `ALTER TABLE ... RENAME`, an index by `DROP INDEX` and the declared build, a check, a foreign key or a `UNIQUE` constraint by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)); each breaking; refused when the database has both names | a table by `RENAME TABLE`, a column by `RENAME COLUMN`, an index by `RENAME INDEX`, a foreign key or check by dropping and adding it in one `ALTER TABLE` (a foreign key's own index follows its name); each breaking; refused when the database has both names |
| an object the owner retired (`Contribution.Retired`) that the database still has | reported, left in place; under `AllowDrop` dropped at the end of the run, never `CASCADE`, refused while something it does not drop depends on it | reported, left in place; under `AllowDrop` dropped at the end of the run: a table, an index, a column nothing uses by its own `DROP`, a constraint or a column a key, index, foreign key or check uses by the table's rebuild ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)); a table another table references, or whose drop leaves a view broken, refused | reported, left in place; under `AllowDrop` dropped at the end of the run by its own statement, a foreign key with the index MySQL made for it, never `CASCADE`; refused while something it does not drop depends on it, a view on the table refusing the drop of any column of it |
| an extension `Config.Extensions` declares: missing, in another schema, or below `AtLeast` | created before any owner, `CREATE EXTENSION IF NOT EXISTS`, under the owner `app`; in another schema or below `AtLeast`, refused, never moved or updated ([Extensions](#extensions)) | n/a: declaring one is refused, `ErrNotInPhase1` | n/a: declaring one is refused, `ErrNotInPhase1` |
| a primary key, an identity or a generated expression that differs, a foreign key the owner declared before and changed, or a column collation no definition declared (the definition did not change it, or did and the column no longer has the recorded one) | refused, naming why: a plan never changes one in place (a changed foreign key is declared under a new name), and never undoes a collation someone gave a column by hand; declaring the collation the column has adopts it | refused the same, where SQLite's catalogue reads it (a collation, read from the `CREATE TABLE` text, and a primary key; not an identity or a generated expression) | refused the same |
| a table's default charset or collation (`mysql.DefaultCharset`, `mysql.TableCollate`) that differs from the declared one | n/a: Postgres has no table default | n/a | refused, naming both: a plan never changes one (`CONVERT TO` rewrites every column) |
| a column collation the definition does not state, other than the one a column that states none has, when the owner's recorded state stated none either | reported, left in place (the database's default, `pg_catalog.default`, is not reported) | reported, left in place (`BINARY`, the default, is not reported); a rebuild of the table, which would drop it, is refused naming it | reported, left in place (the table's default collation is not reported) |
| a native enum (`Contribution.Enums`) the database lacks, or a declared label its type lacks | created, or each label added `AFTER` the declared label before it (`BEFORE` the first label the type has, for the first), each its own change before the owner's table changes ([Native enums](#native-enums)); a label the type has and the definition lacks, labels in another order, or another kind of type under the name, refused | refused: no native enum | refused: no native enum |
| an object no definition declares, a comment included | reported, left in place | reported, left in place | reported, left in place |

A table is created by its own `Build`, so the statement is exactly the one the author wrote. A column is added through the engine's `AddColumn` (`pg.AddColumn`, `sqlite.AddColumn`, `mysql.AddColumn`) with the column clauses its `CREATE TABLE` gave it, so an identity, a collation or a generated expression comes with it.

**Comments.** A table's and its columns' comments are declared on the `CREATE TABLE` (`pg.TableComment` and `pg.ColumnComment`, `mysql.TableComment` and `mysql.ColumnComment`; see [A table's comments](../../docs/ddl/README.md#a-tables-comments)), so a created table has them. On Postgres a column added later gets its `COMMENT ON COLUMN` in the same change, and a comment that differs is set with `COMMENT ON` as a change of its own, even the first time a definition declares the table: a comment holds no data and changes no behaviour, so the rule that refuses adopting an object of another shape has nothing to protect. A comment the database has and no definition declares is reported and never removed. MySQL writes comments inline, so its `ADD COLUMN` carries the column's, but changing one is a `MODIFY COLUMN` restating the whole column, refused in phase 1. SQLite has none, and nothing is compared there.

**Changes that rewrite the table are flagged.** Adding a column is cheap until the engine has to write every row. Postgres stores a default once when it is a constant or stable (a literal, `now()`, `CURRENT_TIMESTAMP`) and computes it for every row when it is volatile (`random()`, `clock_timestamp()`, `gen_random_uuid()`); an identity and a stored generated column always number or compute every row. Auto mode asks the server rather than guessing: before the diff, in one transaction on the run's connection that it always rolls back, it adds each such column to a temporary one-row table and reads whether Postgres stored the default once. A default it could not measure is flagged too. On MySQL a default written as an expression in parentheses makes the engine copy the table; a literal or `CURRENT_TIMESTAMP` does not. A flagged change still runs; the flag is in its detail, `add column, rewrites the table: the default is volatile, so Postgres computes it for every row`.

**Indexes (Postgres).** Every index statement is rendered from the index's own declaration: the `pg.CreateIndex` the table's `pg.CreateTable` carries, built exactly as written (the planner never adds `IF NOT EXISTS`, so it never pairs it with `CONCURRENTLY`, which would skip the invalid index a failed build leaves; validation refuses a declaration that does), or a `pg.Unique` constraint, added with `ALTER TABLE ... ADD CONSTRAINT`. A changed index is built beside the old one under `<name>_sqlb_new` (`pg.CreateIndexReady.Named`), the old one dropped and the new one renamed into place, so the table always has an index; a plain one does all three in one transaction. A changed `UNIQUE` constraint is refused, since it has no temporary form; declare it under a new name. An index is changed when its columns, its uniqueness, whether a unique one is `NULLS NOT DISTINCT`, its key orders, its keys' own collations or its predicate differ from the database's. An engine index (one with an expression key, which `Describe` lists in `schema.Table.EngineIndexes`) is matched by name and validity only, so another definition under the same name is not seen; rename it to rebuild it.

- **Concurrently.** An index declared `Concurrently()` makes its whole change concurrent (`CREATE INDEX CONCURRENTLY`, `DROP INDEX CONCURRENTLY`), so the change runs alone, outside a transaction, on `Config.Direct` ([the transaction model](#the-transaction-model)). Without `Direct`, under the default transaction lock, the plan refuses it with `ErrPoolerNeedsDirect` before any of the owner's changes run, including the ones before it.
- **Unique.** Before a unique index or constraint is built, the rows are checked for a key held twice (rows with a `NULL` in the key are not duplicates, except under a Postgres key declared `NULLS NOT DISTINCT`, `pg.CreateIndexReady.NullsNotDistinct` or `pg.UniqueClause.NullsNotDistinct`, where two keys equal with `NULL` in the same places are, as the index counts them, and the refusal writes the value `NULL`; a partial index counts only its rows, and a key that states a collation of its own, `pg.IndexKey(c).Collate` or SQLite's `IndexKey(c).Collate` and `Key(c).Collate`, is compared under it, as the index will compare it, so `'Widgets'` and `'widgets'` are one key under a case-insensitive key collation on a column that tells case apart, and two under a byte-exact one on a column that does not). The change is refused with `ErrDuplicateKeys`, naming one key, before any statement runs: `index "widgets_color_key" on "widgets": 2 rows hold (color) = ("red"); remove or change the duplicates, then run again`. A unique index is recorded as `EffectBreaking`, since an older release's writes may violate it; an engine index's uniqueness is not described, so it is neither checked nor recorded so, and the server refuses its duplicates.
- **A build that stopped part-way.** A concurrent change cannot be rolled back. A failed `CREATE INDEX CONCURRENTLY` leaves the index invalid, which the next run drops concurrently and builds again; a replace that stopped leaves the new index under its temporary name (`<name>_sqlb_new`, cut with a hash for a name near the limit, above), which the next change of that index drops first. That leftover is never reported as undeclared, nor refused as a copy of the declared index.
- **Not the builder.** A table that is not `pg.CreateTable`'s builder can be created with its indexes, but an index cannot be added to it later, and the refusal says so.

**Type changes.** A column's type is compared by what it means, whether the definition gives a portable type or a `RawType`: on Postgres both the declared spelling and the catalogue's `format_type` are parsed against `catalog`'s closed table of built-in types, so `int4` is `integer` and `VARCHAR(20)` is `character varying(20)`, while a `RawType("integer")` declared over a live `bigint` differs, and is refused when the owner adopts the column rather than adopted as if it matched. A type outside the table (an enum, a domain, an extension's type) is compared as Postgres reads its name: a quoted part as written and an unquoted one folded, so the `"order_state"` a `pg.Enum` column declares is the `order_state` `format_type` prints, a declared schema must be the type's own (`catalog.Column.TypeSchema`), and a name declared without one must be one the search path finds; modifiers and an array marker are compared as text. Once the owner's recorded state declares the column, Postgres changes it with `ALTER COLUMN ... SET DATA TYPE` in the spelling the column's own definition writes, keeping its declared collation. A widening (`catalog.Widening`) runs on its own and is additive: a longer `varchar`, `varchar` to `text`, and a `numeric` of greater precision change only the catalogue, measured by the table's file node on 17 and 18; a wider integer rewrites every row and is flagged. Any other change needs `Config.AllowTypeChange`. Under it the change locks the table, reads one value whose text `pg_input_is_valid` (Postgres 16 and later) says the declared type does not take, and refuses with `ErrValueDoesNotConvert` naming it; otherwise it converts with `USING CAST(CAST(col AS text) AS type)`, the conversion the check asked about. Without the check a narrowing would cut a long value silently (`varchar(40)` to `varchar(5)` turned `LONG-22` into `LONG-`, measured), which is why the check runs under the lock. Such a change rewrites the table and is breaking, so an older release refuses to start on it. On MySQL a `RawType` is compared with `column_type` as MySQL prints it, and one in another spelling (`INTEGER` for `int`) is reported on every run as not compared, since there is no MySQL spelling table yet; on SQLite it is compared with the declared text SQLite keeps.

**Collation changes.** A column's collation is changed when the definition's changed since the owner's recorded state: `pg.ColumnCollate`, `mysql.ColumnCollate` or `sqlite.ColumnCollate` added, changed, or removed, which goes back to the collation a column that states none takes (the database's default on Postgres, the table's on MySQL, `BINARY` on SQLite), as Laravel's `->collation()->change()`, Rails' `change_column ... collation:`, Django's `db_collation` and Atlas's declared `collate` do. The change is `ChangeAlterCollation`, breaking, since every comparison, sort, `LIKE` and key on the column changes meaning (lint `SB207`). Postgres makes it with `ALTER COLUMN ... SET DATA TYPE` of the column's own type and the new `COLLATE`, which rewrites no row but builds every index on the column again under the table's `ACCESS EXCLUSIVE` lock (measured on 17 and 18 by the file nodes: the table's and an unrelated index's kept, the column's index's moved), folded into a type change of the same column; MySQL with the column's one `MODIFY COLUMN`, which copies the table (8.4 refuses `ALGORITHM=INSTANT`), and, for a collation of another character set, after copying every value into a temporary column of it (`CheckConvertsMySQL`); SQLite with the table's rebuild. Before the statement, in the change's own transaction, `CheckCollationChange` reads the column: it must still have the recorded collation, and `CheckCollationDuplicates` refuses the change with `ErrDuplicateKeys` while two rows the primary key or a unique index on the column holds apart become one key under the new collation (`'Alice'` and `'alice'` under a case-insensitive one), the key's other parts compared under the collations they state of their own, naming both values, where every engine would refuse it itself only after the work began, naming one key (Postgres while it builds the unique index again, MySQL with 1062, SQLite while it copies the rows). A collation no definition declared is never changed: the definition unchanged and the column holding another collation, or the definition changed and the column no longer holding the recorded one, is refused, naming the three; declaring the collation the column has adopts it with nothing to change. A versioned file, written without reading the database, carries the same checks: a column changed by hand to the collation the definition then declared has its change recorded and nothing run, and one changed to any other collation fails `ErrColumnDrifted`. Postgres refuses the statement on a column a view uses, which the plan refuses first, and on one a generated column or a partition key uses, which rolls the change back. A key part that states its own collation, SQLite's `sqlite.Key(name).Collate(...)` in a primary key or a unique constraint and `sqlite.IndexKey(name).Collate(...)` in a unique index, keeps the key's uniqueness whatever the column's collation becomes, so `CheckCollationDuplicates` passes that key by, as it does a Postgres key stating one (`pg.IndexKey(name).Collate(...)` or `.Collation(...)`); MySQL takes none (a functional key part is an expression, which a description does not carry). Under a key declared `NULLS NOT DISTINCT` the check counts a `NULL` as a value, as the key does. A collation in a schema of its own (`pg.ColumnCollation(col, pg.Collation{Schema: "app", Name: "ci"})`) is written as two identifiers, `COLLATE "app"."ci"`, by the change's statement, a type change restating the column and every check, even when the name holds a dot of its own (`"app"."en_US.utf8"`); written as one, `"app.ci"`, it is a collation Postgres does not have.

**A column a foreign key joins.** A collation change of a column that a foreign key joins, on either side, changes every column the keys join to it with it where the engine needs that, the way Django changes a referenced column and the referencing ones together; each of those columns must be declared, by any owner of the run, with the new collation too, and differ from its declaration in nothing else. The new collation is compared as an identifier, not as text: a column declared `pg.ColumnCollation(email, pg.Collation{Schema: "public", Name: "ci"})` and a partner declared `pg.ColumnCollate(userEmail, "ci")` name one collation when `public` is the default schema, and a bare `C` is `pg_catalog.C` (`catalog.SameDeclaredCollation`); a collation named in another case, or bare while the search path finds it only in a later schema, is another one. Every engine checks first, with `CheckCollationOrphans`, that no referencing row would be left without a parent under the new collation (`'ALICE'` referencing `'alice'` matches under a case-insensitive collation and not under a byte-exact one), and refuses with `ErrOrphanRows` naming the key and the value, because no engine looks again at the rows a key already holds when a collation changes (measured). MySQL refuses either side changed alone (3780), and accepts each with `foreign_key_checks` off but enforces the key loosely while the two differ and never validates the rows afterwards (measured on 8.4), so the change is one series on the run's connection: `LOCK TABLES` over every joined table, `foreign_key_checks` off, the checks under that lock, a `MODIFY COLUMN` of each column, then `foreign_key_checks` on and `UNLOCK TABLES`, which run however the change ends; the key must be named. Postgres 17 accepts either side alone and looks a referencing row up under the referenced column's collation; Postgres 18 refuses a statement that leaves the sides different where one is nondeterministic (42P21), even in one transaction. So when every joined column is declared with the new collation, the change is one transaction that drops each key, changes every column and adds the keys again, which validates them; otherwise the column changes alone after the orphan check, as Postgres 17 takes it and 18 refuses it where a side is nondeterministic. SQLite looks a referencing row up under the parent column's collation and the rebuild's `PRAGMA foreign_key_check` already refuses an orphan it makes, so the column changes alone, after the orphan check that names the value. A table the same run creates, whose foreign key references the changing column and which declares its own column with the new collation, is not part of that series: it is empty, so it has no rows to check and no column to change, and on Postgres and MySQL the plan creates it after the change instead of before, since created first its key would join two columns of different collations, which MySQL refuses (3780) and Postgres 18 refuses where one is nondeterministic (42P21); `LOCK TABLES` names only the tables the database has. `TestChangeAlterCollation_PartnerCreatedInTheSameRun` runs it on every engine, in one owner and in two.

**Key collations.** An index key, or a SQLite primary key's part, that states a collation of its own (`pg.IndexKey(c).Collate`, `sqlite.IndexKey(c).Collate`, `sqlite.Key(c).Collate`) is compared with the one the database's key has, through `catalog.KeyCollationDifference`, a key stating none comparing as its column does, and the owner's state records it (an index's `collations` line, a table's `primary_key_collations`, written only when a key states one, so a state written before reads the same). A declared index whose key collations changed since the owner's recorded state is replaced, as a changed order is; one whose declaration did not change while the database's index did was changed outside the definitions, and is refused rather than built back, since the collation a unique key compares under is what it enforces; a primary key's is refused like any other primary-key difference. A Postgres column of a domain created with a `COLLATE` that states none of its own has the domain's collation, which is not reported: `catalog` reads the collation the column's type brings (`TypeCollation`).

**Defaults and nullability (Postgres).** Once the owner's recorded state declares a column, its default and nullability follow the definition; the first time, a difference is refused as adopting another shape. A default is compared by meaning (`catalog.CompareDefault`): a literal changed, added or dropped is set with `ALTER COLUMN ... SET DEFAULT`, the text the column's own `CREATE TABLE` writes, or dropped with `DROP DEFAULT`. Postgres prints an expression in a form of its own (`now() + interval '1 day'` reads back as `(now() + '1 day'::interval)`), so a live expression that may differ from the declared one is never changed for that alone: it is set only when the declared text differs from the one the owner's state row recorded, that is when the definition changed (decision A5). Adopting a column whose expression may differ is reported once and asks for a look. `DROP NOT NULL` is one change. `SET NOT NULL` is three changes, each its own transaction, so the table is never locked while every row is read. The first reads the rows for a `NULL` and, finding one, is refused with `ErrColumnHoldsNull` naming the row by its primary key (`"widgets" column "sku" is NULL in the row (id) = ("2"); fill it, or keep the column nullable, then run again`) before it adds anything; otherwise it adds `CONSTRAINT <table>_<column>_sqlb_nn CHECK (col IS NOT NULL) NOT VALID`, which takes its strong lock briefly and refuses a `NULL` from then on, and is recorded as `EffectBreaking`. The second runs `VALIDATE CONSTRAINT`, which reads every row under a lock that lets writes through. The third runs `SET NOT NULL`, which Postgres proves from the validated check without reading the rows (its debug message says so, checked on 17 and 18), then `DROP CONSTRAINT`, as two statements. A run that stops between them leaves the check; the next run starts at the step it shows (a resumed validation reads the rows for a `NULL` first, so a row written in between is named rather than failing `VALIDATE`), never reports the check as undeclared, and drops it when the definition now declares the column nullable, since it would go on refusing `NULL`. A name over 63 bytes becomes `sqlb_nn_` and a hash of the column. An identity column reads `NOT NULL` and a generated one nullable whatever their Go types say, as their descriptions do, so neither is a nullability change.

**Foreign keys and checks (Postgres).** Adding a constraint checks every row, and in one statement Postgres holds the table's strong lock for the whole scan. So a declared foreign key or check the database lacks arrives as two changes, each in its own transaction with its own ledger row: `ALTER TABLE ... ADD CONSTRAINT ... NOT VALID`, which checks only the rows written from then on, so its lock is brief, then `ALTER TABLE ... VALIDATE CONSTRAINT`, which checks the rows already there under a lock that lets writes through. In one transaction the first lock would be held until the second commits (measured on Postgres 17), so they are never merged. The constraint is the table's own declaration: a `pg.ForeignKey` or `pg.Check` among the `CREATE TABLE`'s clauses, or a check declared for every engine with `ddl.Check` or `ddl.OneOf`, which `pg.CheckOf` restates as Postgres's (see [The ALTER forms a migration needs](../../docs/ddl/README.md)). A replaced check is breaking, since it refuses writes of a release that does not know it, except one that only widens: when the recorded and the declared predicates are each one column `IN` a list of literals, the same column, and every recorded literal is in the declared list (adding a value to a choice), the change is additive on every engine, and on SQLite the rebuild is its only cost; its rows check still runs. Any other shape, `NOT IN`, an `OR`, a literal spelled differently, stays breaking (`TestChangeReplaceCheck_WideningIsAdditive`, `TestCheckWidens_OnlyAnInListThatGrows`).

**A check inside its column.** A check declared inside a column, `pg.ColumnCheck`, `sqlite.ColumnCheck` or `mysql.ColumnCheck` and their `ColumnOneOf`, is described as the table's check, as every engine stores it, and compared like one, with three differences. When its column is missing from the live table, the column's own `ADD COLUMN` (or SQLite's rebuild) writes the check inside it, so no change of its own is planned; this is how a library's column added to a table that has rows arrives checked on SQLite, which cannot add a constraint afterwards. A check whose predicate changed is replaced as the table check it is, through `pg.CheckOf` or `mysql.CheckOf` (`ddl.ColumnChecker`), or by SQLite's rebuild. And a MySQL `MODIFY COLUMN` that restates the column leaves it out, since the table keeps it and a second check of the name is refused (3822). `TestAuto_ColumnCheckArrivesWithItsColumn` runs all three on every engine against a table holding rows.

- **Rows checked first.** Each add and each validate first reads the rows the constraint would refuse and is refused before any statement runs, naming one: `ErrOrphanRows` for a row whose key has no `NULL` and matches no referenced row, `foreign key "orders_widget_fk" on "orders": a row holds (widget_id) = ("99"), which widgets(id) does not have`; `ErrCheckViolated` for a row the predicate is false for, named by its primary key (or its `ctid` when the table has none) so the message prints no data, `check "widgets_qty_positive" on "widgets": the row with (id) = (2) breaks "qty" > 0`. A row the check passes by `NULL` passes, as the server lets it. The add checks so a refused constraint changes nothing; the validate checks again because it also runs alone, and a row written between the add's check and its `ADD` would otherwise fail `VALIDATE` with no row named. A key declared `MATCH FULL` also refuses a key that is partly `NULL`, which is left to the server's `VALIDATE`.
- **A run stopped between the two.** The add stays committed and the constraint `NOT VALID`, which already holds every write from then on. The next run reads that from the catalogue (`catalog.Table.NotValid`) and validates it; it never adds it again.
- **A changed check.** Once the owner's recorded state declares a named check, a predicate the engine judges different is a change: the old check dropped and the new one added `NOT VALID` in one statement, then validated. Adopting a check whose predicate differs is refused, like every adopted object of another shape. A changed foreign key is refused; declare the new one under a new name.
- **Not enforced.** A constraint declared `NotEnforced()` (Postgres 18) refuses no row and cannot be validated (`cannot validate NOT ENFORCED constraint`, measured on 18.7), so it is added by one plain `ADD CONSTRAINT` with no check of the rows, and the catalogue never reports it as waiting.
- **Effect and order.** An enforced add or replace is `EffectBreaking`, since an older release's writes may break it; a validate and a not-enforced add are additive. Constraint changes run after the owner's other changes, so a foreign key finds a column or unique key another of its tables gains in the same run.
- **Not the builder.** A table that is not `pg.CreateTable`'s builder can be created with its constraints, but a constraint cannot be added to it later, and the refusal says so; validating one it holds `NOT VALID` needs only the names, so that runs.

`enginetest` adds a foreign key, two checks (a `pg.Check` and a `ddl.OneOf`) and, on 18, a `NOT ENFORCED` check to tables holding rows on Postgres 17 and 18, each refused first with its row named and nothing changed; replaces a check; and interrupts a run between the add and the validate by taking a `SHARE` lock when the add is reported, which only `VALIDATE` waits for, then requires the next plan to validate without adding. Each reads the constraint back with SQL of its own, pinned by name, checks the rows and requires an empty plan. The orphans check, the rows check, the split into two transactions, validating rather than adding again, the adoption refusal, the plain add of a `NOT ENFORCED` constraint and the catalogue's reading of one were each broken with the package still compiling, and each failed a named test.

**Renames (Postgres).** A plan never guesses a rename (spec 12.2). Without a hint, a column the database has and no definition declares, beside a declared column the table lacks, is an undeclared column left in place and a column added; when the two have the same type the report says so and names the hint: `table "widgets" column "name": the database has this column and no definition declares it; left in place; if it is the declared column "title" under its old name, say so with RenameColumn(<the column>, "name"), or the column is added empty beside it`. With a hint on `Contribution.Renames` ([Contributions](#contributions)) the live object is renamed instead:

- **One step before the diff.** Between reading the catalogue and asking the engine its questions, the owner's renames are planned from the snapshot alone: every declared table, column, index, engine index, foreign key and check the database holds under a name its hint gives it, and not under its declared name. The diff then compares the definitions with the snapshot as it will read once they ran, so a plan lists the renames and then what else the definitions need, and a renamed object is compared as the declared one. A table's foreign keys to a table or column any owner renames read the new name too, so a plan made from one snapshot (`PlanDB`, `Check`, `Inspect`) does not see another owner's reference as changed.
- **First and alone in `Auto`.** An owner's renames run after its hand-written migrations and before anything else, each in its own transaction with its ledger row, and the owner is then planned again from the catalogue they made: Postgres reprints a check or a partial index's predicate with a renamed column's new name only once it is renamed. SQLite keeps the text and writes the new name into it, which a plan made before the rename does too (`TestAuto_RetiredCheckOnARenamedColumn`). The state the owner last recorded is read through the hints, so a column renamed and given a new default in the same generation is renamed, then its default set, not refused as a column declared for the first time.
- **The statements.** `ALTER TABLE ... RENAME TO`, `ALTER TABLE ... RENAME COLUMN`, `ALTER INDEX ... RENAME TO` and `ALTER TABLE ... RENAME CONSTRAINT`. A table keeps its indexes' and constraints' names when it is renamed (measured on 17 and 18); its primary key is renamed with it, in the same change, when it has the name Postgres derives, `<table>_pkey` (cut to 63 bytes), because a fresh database's `CREATE TABLE` names the key after the declared table; a key with a name of its own keeps it. On Postgres 18, which catalogues each NOT NULL as a constraint named `<table>_<column>_not_null` (with a number when another constraint in the schema already has that name), those named after the old table, numbered or not, are renamed in the same change for the same reason; each is found by its column in the catalogue, so one named by hand keeps its name, and on 17, which has no such constraint, the step finds nothing. The sequence a serial, bigserial or identity column owns, named `<table>_<column>_seq` (cut to 63 bytes, with a number when another relation of the schema had the name), is renamed in the same change to the name a fresh `CREATE TABLE` gives it; the column's default follows the sequence by its oid, so only the name changes, and the count goes on. It is found by its ownership (`pg_depend`), so a sequence named by hand, or one the column does not own, keeps its name, and so does one whose new name another relation already holds. Any other index or constraint named after the old table keeps its name unless the declaration renames it with its own hint; an index declared under a new name with no hint is refused as a second copy of the one the table has (decision A12), before anything runs. A `UNIQUE` constraint, described as an index, is renamed with `ALTER INDEX`, which renames the constraint with it, whether its hint is `RenameIndex` or `RenameConstraint`.
- **Breaking.** Every rename is recorded as `EffectBreaking`, so a release from before it, which still uses the old name, refuses to start on the database by default instead of failing on its first query or making the old column again ([Generations](#generations)). Once renamed, the old name is gone and the next start finds nothing to do; the hint may stay.
- **Both names.** The database holding an object under both its declared name and the name its hint gives it, or under two of its old names, is refused, naming both: a rename cannot leave both, and either may hold the data. Drop or rename by hand the one that is not the declared object, or remove the hint.
- **A plan read across a rename.** Inside the plan's `REPEATABLE READ` snapshot, `pg_attribute` reads a column as the snapshot saw it, while `pg_get_expr` prints a check or a predicate with the names in the system cache, which a rename committed after the snapshot began has already changed (measured on 17 and 18). The rename step reads no expression, and `Auto` plans again after the renames and again when another process recorded a row since its plan, so neither reading decides anything.

`enginetest` renames, on Postgres 17 and 18 and through `Auto` on tables holding rows, a table another owner's foreign key references (its primary key with it, the plan made before it refusing nothing), a column given a default in the same generation (its index, `UNIQUE` constraint and check following it), a plain index and a `UNIQUE` constraint, and a check and a foreign key, each read back from `pg_class`, `pg_index`, `pg_constraint` or `information_schema` by name, with every rename row breaking, the rows intact, an empty plan after and a second run writing nothing; the release before the table rename then refuses to start. A column the database has under both names is refused with nothing written, and renamed once the stray one is dropped. One `Auto` and one `PlanDB` are held between their columns and checks queries while another process renames the column: `PlanDB` plans the rename its snapshot shows and refuses nothing, and the held `Auto` applies nothing and writes no row. `TestPostgres_GetExprReadsPastAPlanSnapshot` pins the engine fact above. The hint check, the both-names refusal, the breaking effect, the primary key's rename, the recorded state read through the hints, the references read through other owners' hints and the replan after renames were each broken with the package still compiling, and each failed a named test.

**What it refuses, naming the owner and the object:**

- a `NOT NULL` column with no default (nor an identity or a generated expression), because a table that has rows cannot take it; give it a default or make it nullable;
- adopting an object whose live shape differs: the first time a definition declares a column, index, foreign key or check the database already has, and it has another type, nullability, default, key order or predicate, the plan does not convert something no definition owned (a comment is not part of that shape, and is set); declare it as the database has it, or change the database first. Once the owner's recorded state declares the object, a difference is a change to make ;
- a declared index the database has under another name: when an index no definition declares has the same columns, uniqueness, order and predicate, building the declared one would make a second copy, so the plan names both and suggests `RenameIndex` (decision A12);
- an object the database has under both its declared name and the name a `Rename` hint says it had, or under two of its old names, naming both;
- on Postgres and SQLite, a table to create, an index to add (one a new table's `CREATE TABLE` carries included) or a table or index to rename to a name another object already holds, `ErrNameTaken`, naming that object: Postgres keeps the tables, indexes, sequences and views of a schema in one namespace, SQLite the tables, indexes and views of a database (without case), so an index another table's index already named would be skipped by its `CREATE INDEX IF NOT EXISTS` without an error, recorded as made, and planned again on every later run while the table never had it (`table "gadgets" index "by_label": add index (the database does not have it): the name "by_label" is taken by index "by_label" on table "public.widgets"; Postgres keeps the tables, indexes, sequences and views of a schema in one namespace, so CREATE INDEX would fail, or with IF NOT EXISTS be skipped and leave this table without the index. Rename one of the two`). Validation refuses the same clash among the contributions of one run; this catches an owner planned by another `Auto` call and an object no owner declares, from one catalogue read per owner (`catalog.Relations`), judged against the owner's tables as its renames leave them, so a name a rename frees can be given to another index in the same release. On SQLite only an index the `CREATE TABLE` carries is judged, since SQLite names a UNIQUE constraint's index itself. MySQL keeps index names per table and needs none of it (`TestIndexNameTaken_*`, on Postgres 17 and 18, SQLite and MySQL 8.4);
- a column for a table that is not the engine's own `CREATE TABLE` builder (`pg.CreateTable`, `sqlite.CreateTable`, `mysql.CreateTable`): any `Table` can be created, by its `Build`, but an `ADD COLUMN` needs the column definitions and clauses only the builder hands back;
- a primary key that differs, which a plan never changes, and a change of identity or generated expression, which needs the column dropped and added;
- a column collation no definition declared: one other than the declared collation while the owner's recorded state declared that one too (a declaration that only spells the same Postgres collation another way, bare or qualified by its schema, changes nothing, in Auto and in versioned mode), or, when the definition changed it, one other than the recorded collation; declaring the collation the column has adopts it with nothing to change; and a collation change of a column a view uses on Postgres, or, on MySQL, of a column a foreign key joins to a column that is not declared with the new collation or differs from its declaration in anything else, or by a key with no name;
- on MySQL, a table whose default charset or collation differs from the one the definition states (`mysql.DefaultCharset`, `mysql.TableCollate`, which describe the table's `Charset` and `Collation`): a table adopted, or drifted, with another default would give every column added later another collation than the definition means, so it is refused rather than adopted in silence. `utf8` is MySQL 8.4's `utf8mb3`, and both spellings compare equal;
- on Postgres, a type change that is not a widening without `AllowTypeChange`; one that would drop the column's collation, a non-default collation the definition does not declare, since `SET DATA TYPE` without `COLLATE` gives the column its new type's default (measured: a `"C"` column became `default`), and which the change checks again before it runs (`CheckCollation`, `ErrColumnDrifted`), the check a versioned file has instead of the plan's read; and one on a column a view uses, which Postgres refuses, naming the view;

A column whose live collation the definition does not state, and the owner's recorded state did not state either, is reported on every run and never changed, unless it is the collation a column stating none has (the table's default on MySQL, the database's on Postgres, `BINARY` on SQLite): a library that relies on a byte-exact collation (`utf8mb4_bin`, `COLLATE "C"`) states it, and a column that lost or gained one by hand is seen.

Any refusal means none of the owner's changes run. A predicate or default the engine could not compare is not acted on; when an object holding one is adopted, a finding says so and asks for a look.

**Matching.** Tables, columns, indexes, foreign keys and checks match by name (spec 7.3), never by shape, so nothing is renamed by guesswork: a rename is a `Rename` hint, and a retired object a `Retirement`. Two engine habits are matched past: SQLite reports a unique constraint as the index `sqlite_autoindex_<table>_<n>`, matched by the name its `CREATE TABLE` gives it and, when none has the declared name, by its columns; MySQL names an unnamed key after its first column, numbered `_2`, `_3` when taken, and an unnamed key is matched by its columns to an index with such a name only (a unique index of its shape under another name is refused as a second copy and named, to be declared by its name), and a SQLite foreign key the table does not have by name matches by columns and referenced table; MySQL makes an index for every foreign key, named after the constraint or the column, which is not reported as undeclared. A Postgres identity column reads `NOT NULL`; a Postgres `serial` or `bigserial` column, declared `As(pg.BigSerial[int64]())`, matches a live column whose default draws from a sequence the column owns, whatever the sequence is called (`TestAuto_AdoptsSerialKeys` adopts such tables on 17 and 18 in a schema off the search_path, after a table rename and with names cut to 63 bytes, and adds a `bigserial` column to a table with rows); collations compare through `catalog.SameCollation`, and what the catalogue does not read on an engine (checks, comments, identity and generated columns on SQLite) is not compared there.

**Change kinds.** Every change is one of a closed set, `ChangeKind`: `ChangeCreateTable`, `ChangeAddColumn`, `ChangeAddIndex`, `ChangeRebuildIndex`, `ChangeReplaceIndex`, `ChangeSetDefault`, `ChangeDropDefault`, `ChangeSetNotNull`, `ChangeDropNotNull`, `ChangeAlterType`, `ChangeAlterCollation`, `ChangeAddForeignKey`, `ChangeAddCheck`, `ChangeReplaceCheck`, `ChangeValidateConstraint`, `ChangeRenameTable`, `ChangeRenameColumn`, `ChangeRenameIndex`, `ChangeRenameConstraint`, `ChangeDropTable`, `ChangeDropColumn`, `ChangeDropIndex`, `ChangeDropConstraint`, `ChangeComment`, `ChangeCreateExtension`, `ChangeCreateEnum`, `ChangeAddEnumValue`, `ChangeDropExtension` and `ChangeMoveTable`. Each has a class (safe, checked against the data, a type change, a rename or a drop) and a line saying what happens to it on each engine: made, or skipped because the engine has no such object (a comment on SQLite, an extension outside Postgres, an invalid index or a `NOT VALID` constraint outside Postgres); phase 1 refused most kinds on SQLite and MySQL with `ErrNotInPhase1` (decision A21), and phase 2 makes them all ([SQLite and MySQL](#on-sqlite-and-mysql-phase-2)). `ChangeKind.String` is the kind's name in a message.

**Findings.** Each refusal and report is a `Finding`: the `Owner`, the `Object` it is about in the canonical path form (`table "widgets" column "sku"`), whether it is `Refused`, the `Message`, and an `Err` to test with `errors.Is` (`ErrNotInPhase1`). `Finding.String` is the line a run prints, `refused acme/widgets: table "widgets" column "qty": a NOT NULL column with no default cannot be added to a table that may have rows; give it a default, or make it nullable`.

**Order.** Owners are planned after every owner their foreign keys reference, every owner whose table they extend and every owner their `After` names, ties by owner name, so the order does not depend on the order the application lists them; two owners that must each come first (tables that reference each other, or an `After` that closes a loop) are refused with `ErrOwnerCycle`, naming both. An owner whose statement writes another owner's table, an application's data step that copies its own rows into a library's table, names that owner in `After`: the run cannot see a statement's tables, and by name `acme/app` would run before `ubgo/auth` and find its table missing on a fresh database. Within an owner, its renames come first, by table name, each table's own before its columns', indexes' and constraints'; then tables to create in foreign-key order, then the changes to existing tables by table name, then the foreign key and check changes in the same table order.

**Tests.** The diff is pure: a golden file, `testdata/diff/plans.golden`, holds the plan of 80 definition pairs on every engine each applies to, the changes with their SQL and every finding, regenerated with `go test -run TestDiff_GoldenPlans -update-diff` and read before committing; the same plans are made a hundred times and compared byte for byte. `TestChangeKinds_MapToThemselves` holds every kind to one unique name, a class and a line per engine. `TestChangeKinds_HaveEngineCases` is a ratchet: a kind runs only once `enginetest` has a case `TestChange<Kind>_<Engine>` for it on each engine that makes it, a kind is on its list of kinds still to come until then, and a kind with a case must come off the list. Phase 1 emptied the list: every kind has its case on Postgres, and create table, add column and add index on SQLite and MySQL too. `ChangeCreateTable` and `ChangeAddColumn` are off it: `enginetest` runs each through `Auto` on Postgres, SQLite and MySQL and reads the table back. On Postgres 17 and 18, `enginetest` plans a table holding a row through `PlanDB` and `Inspect`: the reprinted partial-index predicate is judged the same by the server, only the `random()` default is flagged, and the table, the probe table and the connection's transaction are left as they were, with no ledger created. The `NOT NULL` refusal, the duplicate-index refusal, the predicate question, the rewrite answer, the probe's rollback and the ratchet were each broken with the package still compiling, and each failed its test. `ChangeAddIndex`, `ChangeRebuildIndex` and `ChangeReplaceIndex` are off it too: on Postgres 17 and 18 `enginetest` adds a plain, a partial, a unique and an engine index to a table holding rows, rebuilds a unique index a real failed `CREATE UNIQUE INDEX CONCURRENTLY` left invalid, and replaces an index, plainly, concurrently and after two interrupted replaces, each read back from `pg_index` by name, with the rows intact and an empty plan after; through PgBouncer a column and a concurrent index are refused together without `Direct` and applied with it. The refusal without `Direct`, the rule against `CONCURRENTLY` with `IF NOT EXISTS`, the duplicates check, the leftover rule and the breaking effect of a unique index were each broken and each failed its test. `ChangeAlterType` is off it on Postgres, the one engine that makes it: `TestChangeAlterType_Postgres` takes a table holding rows through five generations (widenings in place with the file node unmoved and the collation kept; a refusal while a view uses the column, then a widening that rewrites, the file node moved; a conversion refused without `AllowTypeChange`, refused under it naming a value that is not a number, then made; a narrowing refused while a value is longer), reading each type back by `attname`, checking the rows and requiring an empty plan; `TestAuto_PostgresRawTypeAdoptedIsCompared` refuses an `integer` declared over a live `bigint` and adopts `int8`. The value check, the `varchar` widening, the rewrite flag, the raw comparison and the kept collation were each broken with the package still compiling, and each failed its test. `ChangeComment` is off it as well: on Postgres 17 and 18 `enginetest` creates a table with a comment holding a quote and a backslash, changes it, adds a column with one and leaves a comment set by hand, reporting it, each read back from `obj_description` and `col_description` by name, with the rows intact and an empty plan after; on MySQL it creates and adds commented columns and refuses a changed comment with `ErrNotInPhase1`. Removing the report of an undeclared comment, the comment of an added Postgres column, the inline MySQL comment of an added column, and the Postgres change itself each failed its test, and so did refusing a comment on adoption or judging comments on SQLite. `ChangeAddIndex` runs on SQLite and MySQL too: `TestChangeAddIndex_SQLite` and `TestChangeAddIndex_MySQL` add a plain index to a table holding rows, refuse a unique one over duplicates naming the key, add it once the duplicate is gone, read each back from the engine's catalogue and require an empty plan; on MySQL the planned script carries its `SkipIf` guard and runs twice without failing; and the `Extend` cases add a plugin's index on a fresh database and on a table holding rows. Building the MySQL index without its guard, casting the duplicate key `AS text` on MySQL, dropping the duplicates check, refusing the add on SQLite and losing the advice for a `UNIQUE` constraint each failed a named test. `ChangeRenameTable`, `ChangeRenameColumn`, `ChangeRenameIndex` and `ChangeRenameConstraint` are off it on Postgres, through the cases the renames paragraph above lists; on SQLite `TestChangeRenameTable_SQLite`, `TestChangeRenameColumn_SQLite`, `TestChangeRenameIndex_SQLite` and `TestChangeRenameConstraint_SQLite` take them off it; on MySQL a rename is refused with `ErrNotInPhase1`. Phase 2's SQLite cases (`changekinds_sqlite_test.go`) take every other SQLite kind off it the same way, each through `Auto` on tables holding rows, read back from `sqlite_master` and the pragmas, with the rows intact, an empty plan and a second run applying nothing; with them `TestRebuild_SQLiteKeepsWhatTheDeclarationDoesNotHold`, `TestRebuild_SQLiteRefusesToLoseAnUndeclaredColumn`, `TestRebuild_SQLiteNeverDropsAColumnTheCatalogueDoesNotList` and `TestPlanDB_SQLiteReadsOneSnapshot` (a plan held mid-read while another process adds a column). Nineteen guards, the null, orphan, check, value and duplicate checks, the loss refusals, foreign-key enforcement off and on again, the new-violations rule, the saved views and triggers, the drop checks and the snapshot, were each broken with the packages compiling, and each failed a named test. Phase 2's MySQL cases (`changekinds_mysql_test.go`, `TestChangeComment_MySQL`) take every MySQL kind off it the same way on MySQL 8.4, read back from `information_schema`, with the rows intact, an empty plan and a second run applying nothing; with them `TestChanges_MySQLAreSafeToRepeatAfterACrash`, `TestModify_MySQLRefusesAnAttributeNoDefinitionModels` and `TestPlanDB_MySQLReadsOneSnapshot`. Eighteen guards, the snapshot, the unmodelled-attribute refusal, the kept collation, the null, value and row checks, the folded default, the leftover of a replace, the view and foreign-key index rules of the drops, the recorded check, MySQL's widening table and raw type comparison, the catalogue's unmodelled attributes and dependents, `SetDefaultFrom`'s text and `Named`, were each broken with the packages compiling, and each failed a named test.

### On SQLite and MySQL (phase 2)

Phase 1 made three kinds of change on SQLite and MySQL, a created table, an added column (with its comment, on MySQL) and an added index, and refused every other with `ErrNotInPhase1`. Phase 2 makes every kind on both, each with its engine case through `Auto` on a table holding rows (`changekinds_sqlite_test.go`, `changekinds_mysql_test.go`). The table is `changeEngines` in `changekind.go`, one line per kind and engine; a kind runs on an engine only with an engine case there, which the ratchet requires.

| Kinds | SQLite | MySQL 8 |
|---|---|---|
| set or drop a default, set or drop `NOT NULL`, change a type | **made**, by a table rebuild (below); a NULL refuses `NOT NULL` naming its row; a type of the same affinity widens, any other needs `AllowTypeChange` and every value checked | **made**: `NOT NULL`, a type and a column's comment by one `MODIFY COLUMN` per column (below); a default alone by `ALTER COLUMN … SET DEFAULT`, or on a JSON, `TEXT`, `BLOB` or spatial column by `MODIFY COLUMN` in the expression form `('x')` those types take; a default dropped by `DROP DEFAULT` on a `NOT NULL` column and by `SET DEFAULT NULL` (on those types `MODIFY COLUMN`) on a nullable one, which is what a new install has; a NULL refuses `NOT NULL` naming its row; a type of MySQL's widening table widens, any other needs `AllowTypeChange` and every value checked |
| add a foreign key or a check, replace a check, drop or rename a constraint | **made**, by a table rebuild; orphans and rows breaking a check refuse it, naming one | **made**: `ADD CONSTRAINT`, `DROP CHECK` and `ADD` in one `ALTER TABLE`, a rename as a drop and an add in one `ALTER TABLE`; orphans and rows breaking a check refuse it, naming one |
| replace, drop or rename an index | **made**: `DROP INDEX` and the declared `CREATE INDEX` in one transaction | **made**: built under a temporary name, then one `ALTER TABLE` dropping the old and renaming the new; `DROP INDEX`; `RENAME INDEX` |
| add a `UNIQUE` constraint written inside `CREATE TABLE` to a table that exists (a carried unique `CREATE INDEX` is added on both) | **made**, by a table rebuild | **made**: `ALTER TABLE … ADD` of the table's own declaration of the key, after a check for duplicate keys that names the table, the columns and one duplicated value; a named key gets its declared name, an unnamed one (`mysql.UnnamedUnique`, an inline `UNIQUE` column) the name MySQL gives it on that table, its first column, or with `_2`, `_3` when that is taken, as every older install got it, matched by its columns |
| rename or drop a table or a column | **made**: `ALTER TABLE … RENAME`, `DROP TABLE`, `DROP COLUMN` for a column no key, index, foreign key or check uses and a rebuild otherwise | **made**: `RENAME TABLE`, `RENAME COLUMN`, `DROP TABLE`, `DROP COLUMN`, refused while a view is on the table or an index, key or check nobody retired uses the column |
| change a column's collation | **made**, by a table rebuild writing the new `COLLATE`, after a check of the keys on the column | **made**, by the column's `MODIFY COLUMN`, after a check of the keys on the column; on a column a foreign key joins, with every column joined to it, under `LOCK TABLES`, after a check of the rows referencing it |
| change a comment | never: SQLite has no comments | **made**: a column's in its `MODIFY COLUMN`, a table's by `ALTER TABLE … COMMENT` |
| rebuild an index, validate a constraint | never arises: no invalid index, no `NOT VALID` | never arises |
| create an extension | declaring one is refused | declaring one is refused |

**SQLite's table rebuild.** Every SQLite change `ALTER TABLE` cannot make is one rebuild of the table into its declaration (`sqlite.Rebuild(...).IntoDeclared`), and a plan makes at most one per table: the first difference names the change's kind, its detail lists every difference, and a column added, an index added or replaced on the same table in the same plan is made by it too. It runs as one change on the run's connection: `PRAGMA foreign_keys = OFF` before `BEGIN IMMEDIATE` (inside a transaction it does nothing, and `DROP TABLE` on a parent would delete its children's rows), the data checks, then every view and trigger and every index the declaration does not carry saved from `sqlite_master`, the views and triggers dropped (a view naming the table makes the final `RENAME` fail), the declared table created under `<table>_sqlb_new`, the rows copied, the old table dropped, the new one renamed, its declared indexes built, everything saved created again, and the ledger row, then `COMMIT`; enforcement is turned on again however the change ends. It fails, rolled back, with `ErrRebuildLoses` when the table would end with a column fewer than it had (one the catalogue does not list, a generated column, included), or with `ErrForeignKeyViolation` when `PRAGMA foreign_key_check` reports a row it did not report before; an orphan an old database already held does not refuse it. What the declaration rightly lacks is carried as the database has it: a column, check or `UNIQUE` constraint an owner retired, with every check and every `UNIQUE` constraint on a retired column (its collations, its order and its `ON CONFLICT` with it), a check another owner's extension declares, and an extension's column under the name its owner is about to rename it from. So a release may retire something and change the table otherwise, without `AllowDrop` the retired check still refuses what it refused, and under it each retired object is dropped by its own change, the rebuild carrying the ones still to come (`TestAuto_RetiredKeptThroughARebuild`, `TestExtend_ChecksThroughARebuild`). A table holding a column, a check, a foreign key or a `UNIQUE` constraint no owner declares or retires is refused before anything runs, naming it, since the rebuild would drop it (`TestAuto_RebuildRefusesTheUndeclared`); a retired foreign key, a retired column of the primary key and one with a collation of the application's own cannot be restated from the catalogue and are refused the same way. So is a column whose collation (`COLLATE NOCASE` given by hand or by an older release) its definition does not state, since the rebuild writes each column from its declaration and the column would silently compare with case again: declare it with `sqlite.ColumnCollate`. The catalogue reads a column's collation from the `CREATE TABLE` text, the only place SQLite keeps it. The rebuild reads every column it restates again before it runs (`CheckCollation`) and fails with `ErrColumnDrifted` when one has a collation its declaration does not state, which is what stops a versioned file, written without reading the database, from dropping a collation given after the file was made. To make such a column what the files say instead, rebuild it by hand from the text the database keeps: [Repairing a drifted SQLite collation](../../docs/migrate/versioned.md#repairing-a-drifted-sqlite-collation). A check is read from the `CREATE TABLE` text, so SQLite's checks are compared, added, replaced, renamed and dropped like Postgres's; the check of the rows before one is added, and those before a foreign key or a unique key, read a column the same rebuild adds with the value the rebuild gives it, its default or `NULL`, by adding the column to the old table first, in the same transaction (`TestAuto_CheckOverANewColumn`). The same text gives the names of its `UNIQUE` constraints and foreign keys, which no pragma reports: one is renamed, replaced and dropped by its name, and only one the text gives no such name is matched by its columns (`TestKeys_*`). Drops under `AllowDrop`: a table is refused while another table's foreign key references it, and a table or column drop is rolled back when a view no longer prepares.

**MySQL's changes.** MySQL commits each DDL statement on its own, so every change but a data-only one runs alone with its ledger row written right after it (decision A); a change is therefore one statement wherever MySQL has one, and an `ALTER TABLE` is atomic on 8.4, so a run that stops between a change and its row leaves the change made or not made, and the next start plans from the catalogue, finds it made, and goes on (`TestChanges_MySQLAreSafeToRepeatAfterACrash` fails every change row's insert and needs exactly one start per change). A column's nullability, type and comment change only by `MODIFY COLUMN`, which restates the whole column; it is rendered from the column's declaration, the text `CREATE TABLE` writes, never from the catalogue, which prints an expression default as `_utf8mb4\'x\'` that does not restate. A plan makes one per column, folding every difference of the column into it, its default's included; the restatement carries the live collation when the declaration names none and the column has another than the table's default (without `COLLATE` the column takes the table's default, so one that has it is restated with none, as a versioned file restates it), and is refused, naming it, while the catalogue shows an attribute no definition models, `ON UPDATE CURRENT_TIMESTAMP`, `INVISIBLE` or an SRID (`catalog.Column.Unmodelled`), which it would drop. The change reads the column again before it runs (`CheckCollation`, `CheckUnmodelled`) and fails with `ErrColumnDrifted` when it is no longer what the plan read; a versioned file, which reads no database, relies on that check. A default alone is `ALTER COLUMN … SET DEFAULT` with the declared text (`mysql.SetDefaultFrom`: a parenthesised literal such as `(-5)` would become an expression default). MySQL refuses `SET DEFAULT` in any form on a JSON, `TEXT`, `BLOB` or spatial column (1101), so there a default is set by the column's `MODIFY COLUMN`, whose declaration writes a literal default in the expression form `('x')` those types take since 8.0.13 (`render.ExpressionDefaults`; the plain `DEFAULT 'x'` is 1101 in `CREATE TABLE` too). A default is removed by `DROP DEFAULT` only on a `NOT NULL` column: on a nullable one `DROP DEFAULT` leaves the column with no default at all, so an `INSERT` leaving it out fails under a strict `sql_mode` (1364), where the same declaration on a new install is `DEFAULT NULL`, and the catalogue reads the two alike; so a nullable column's default is set to `NULL` instead, by `SET DEFAULT NULL`, or on those types by `MODIFY COLUMN` (all measured on 8.4). A key written inside `CREATE TABLE`, `mysql.Unique`, `mysql.UnnamedUnique` (an inline `UNIQUE` column) or `mysql.TableIndex`, is added to a table that exists by `ALTER TABLE … ADD` of the table's own declaration of it, after the duplicate check a unique `CREATE INDEX` has (MySQL's own refusal would be 1062, `Duplicate entry 'x' for key 't.k'`); an unnamed key is left for MySQL to name, after its first column or with `_2`, `_3` when that is taken on the table, and the plan matches it by its columns, so a run stopped before its row finds it and plans nothing. A type change that is not a widening copies every value into a temporary column of the declared type first and is refused with `ErrValueDoesNotConvert` and MySQL's own words on an error or a warning. MySQL reprints a check's predicate, so a declared check counts as changed when its definition changed since the owner's recorded state, as an expression default does. A replaced index is built under `<name>_sqlb_new` and swapped in by one `ALTER TABLE`, a leftover under that name dropped first. Drops read the table's dependents from what MySQL has instead of `pg_depend` (views from `view_table_usage`, the foreign keys referencing it, its own indexes, keys and checks): MySQL drops a column from an index on it and a check on it without a word and leaves a view broken, so each of those refuses the drop, a view on the table refusing the drop of any column of it, since MySQL does not say which columns a view uses.

**One snapshot per plan.** On SQLite a plan reads in one deferred read transaction on the run's connection, rolled back: its first read takes the snapshot (in WAL mode every later read sees the file as it was then while another connection commits; in a rollback journal its read lock keeps a writer from committing until it ends), so a plan beside a running `Auto` never reads a table half rebuilt. On MySQL it reads in one read-only `REPEATABLE READ` transaction, rolled back: its first read takes the snapshot, and `information_schema`, a view of the InnoDB data dictionary, is read from it too, so a column added or an index built by a running `Auto` after the first read stays unseen (`TestPlanDB_MySQLReadsOneSnapshot` holds a plan between its ledger and column reads while another `Auto` adds a column). A `Once` statement on MySQL runs outside its change's transaction unless it is a `Write`, so it must be marked `.Idempotent()` ([Statements and steps](#statements-and-steps)); that rule stays.

## Retiring and dropping

A release that stops using an object does not drop it by leaving it out of its definitions: an undeclared object is reported and left alone, because a plan never guesses that a missing column was meant to go rather than declared elsewhere. The owner says so with a retirement, and the application says drops may run:

```go
func Contribution() migrate.Contribution {
	return migrate.Contribution{
		Owner:      "acme/widgets",
		Generation: 4,
		Tables:     []migrate.Table{widgetsTable},
		Retired: []migrate.Retirement{
			migrate.RetireIndex(widgets, "widgets_by_sku"),
			migrate.RetireColumn(widgets, "legacy_code"),
			migrate.RetireTable(sqlb.Table{Name: "widget_tags"}),
		},
	}
}

res, err := migrate.Auto(ctx, db, migrate.Config{Dialect: pg.Dialect{}, AllowDrop: true}, widgets.Contribution())
```

The case it exists for: a database still at an older release keeps a unique index a later release stopped declaring, and that index refuses writes the new release makes. Retiring it and setting `AllowDrop` drops it on the next start.

- **Without `AllowDrop`** a retired object the database still has is a finding, reported on every start and left in place. A retired object the database does not have is nothing to do and no finding. A retired column kept this way that is NOT NULL with no default would refuse every insert of the release that retired it, which no longer names it, so the run makes it nullable, keeping it and its values: one additive `ChangeDropNotNull`, `ALTER COLUMN ... DROP NOT NULL` on Postgres, `MODIFY COLUMN` restating the column as the catalogue reads it on MySQL (reported and left as it is when the column holds something `MODIFY` would drop), and on SQLite the table's rebuild, which carries it as a nullable column ([SQLite's table rebuild](#on-sqlite-and-mysql-phase-2)) with every named check that names it, which goes with the column when `AllowDrop` drops it. A retired column with a default, or of another owner, is carried as it is. A column with an identity, a generated expression or a default is left alone. A release from before the retirement still writes the column; it reads a NULL only in a row the newer release wrote. `TestRetiredColumn_KeptNullableSoInsertsSucceed` runs it on every engine, in auto and versioned mode.
- **At the end of the run.** The drops run after every owner's other changes, statements included, planned from one snapshot of the catalogue: constraints first, then indexes, then columns, then tables, and a table only after every retired table whose foreign key references it (reverse foreign-key order). Each drop is a change of its own with its ledger row, recorded as `EffectBreaking`, so an older release whose queries would fail on the schema does not start on it under `NewerRefuseBreaking`. An owner this release is older than the database for drops nothing.
- **Never `CASCADE`.** A drop is refused while an object it does not drop itself depends on what it drops, read from `pg_depend` (`catalog.Table.Dependents`) and named in the refusal: for a table, a view on it or a foreign key from another table; for a column, a view, an index, a check or a foreign key using it, which Postgres would otherwise drop with the column without a word (an index on `(a, b)` goes when `b` does); for a unique index or `UNIQUE` constraint, a foreign key referencing its columns. A dependent that an earlier drop of the same run removes does not refuse, so retiring an index together with the column it is on drops the index, then the column. Any refused drop means no drop runs, with `ErrRefused` naming each; the owners' other changes before it are applied.
- **Indexes.** `RetireIndex` drops with a plain `DROP INDEX` inside the change's transaction: the table's strongest lock, held only for the moment the drop takes, under the change's `lock_timeout`. Whether an index is large or its table busy cannot be decided from the catalogue, so the planner does not guess; an index declared `Concurrently()` is retired with `RetireIndex(t, name).Concurrently()`, which makes it `DROP INDEX CONCURRENTLY`, run alone, outside a transaction, on `Config.Direct`, and refused in the plan with `ErrPoolerNeedsDirect` without it, as a concurrent build is.
- **Constraints.** `RetireConstraint` drops a foreign key, a check or a `UNIQUE` constraint with `ALTER TABLE ... DROP CONSTRAINT`. An index built by `CREATE UNIQUE INDEX` is retired with `RetireIndex`; Postgres refuses the other way round, naming the right statement.
- **Estimated rows.** The plan's line for a dropped table or column gives the table's estimated rows (`pg_class.reltuples`), or says the table was never analysed; it is for whoever reads the plan and decides nothing.
- **SQLite and MySQL.** On SQLite a retired table, index or unused column is dropped by its own statement and a retired constraint, or a column something uses, by the table's rebuild; a table another table's foreign key references is refused with `ErrDropReferenced`, and a drop that leaves a view broken is rolled back with `ErrBrokenView` (SQLite's catalogue reads no dependents). On MySQL each drop is its own statement, `DROP CHECK` for a check and `DROP FOREIGN KEY` with the index MySQL made for the key, and is refused as on Postgres while something depends on it, read from `view_table_usage`, the foreign keys referencing the table and its own indexes, keys and checks; a view on the table refuses the drop of any of its columns, since MySQL does not say which columns a view uses ([MySQL's changes](#on-sqlite-and-mysql-phase-2)).

The safe way to ship a drop is two releases: the first stops using the object, the second retires it. `PlanDB`, `Check`, `Inspect` and a dry run include the drops under `AllowDrop`.

**Tests.** The planner is pure and tested without a database: every kind's order and statement (no `CASCADE`), a refusal per kind of dependent, dependents an earlier drop removes, retired objects the database does not have, a concurrent drop and the refusal on SQLite. `enginetest` runs each kind through `Auto` on Postgres 17 and 18 on tables holding rows, reading the result back with SQL of its own: a retired unique index left in place and refusing a write without `AllowDrop`, then dropped, after which the write goes in; a concurrent drop refused without `Direct` and run on it; a retired column refused by a view and by an index nobody retired, nothing dropped, then dropped with its index once the view is gone and the index retired; a foreign key and a check dropped; two retired tables refused while a table made by hand references the parent, left alone by an older release, then dropped child first. The `AllowDrop` guard, the dependents check and its readings, the excusal of earlier drops, stopping every drop on a refusal, the reverse foreign-key order, an older release dropping nothing, the concurrent drop's refusal without `Direct`, `Concurrently` only on an index, the report without `AllowDrop` and the absence of `CASCADE` were each broken with the packages compiling, and each failed a named test.

## Pruning an owner's leftovers

When the application stops using a library, its tables stay: `Auto` never drops what no definition declares. `migrate prune --owner acme/search` drops them once an operator has read the list and typed the owner's name; `migrate.PlanPrune` and `migrate.Prune` are the same from Go:

```go
p := migrate.Pruning{Owner: "acme/search"}
plan, err := migrate.PlanPrune(ctx, db, cfg, p, contributions...)
// plan is a migrate.PrunePlan. plan.Drops: each table with its estimated rows; plan.Kept: what is kept and why
dropped, err := migrate.Prune(ctx, db, cfg, p, plan.Drops, contributions...)
```

The list is the tables the owner's recorded states name, that the database still has, minus every table any current contribution declares, extends, retires or renamed from, and minus every table another owner's last state names: never from ledger rows alone, so a table that moved to another owner, or every table of a renamed owner, is kept, and a table made by hand is never a candidate. Whole tables are dropped in reverse foreign-key order, never `CASCADE`, each a breaking change with its ledger row, and refused while something outside the prune depends on one. `Prune` plans again under the lock and stops with `ErrPruneChanged` when the list is not the one confirmed. `--owner app --drop-extensions` (`Pruning{Owner: "app", DropExtensions: true}`) drops the extensions a run created that nothing declares or requires any more (`ChangeDropExtension`). The guide, with every trap it is tested against: [Pruning what an owner left behind](../../docs/migrate/prune.md).

## Lint

`migrate lint` (`migrate.Lint`, one `Diagnostic` per code and object, its `Code` a `LintCode`) reads the plan `apply` would run and reports, under sqlb's own codes, what a reviewer should know first: `SB1xx` a change that removes something, `SB2xx` one a row can refuse at start-up, `SB3xx` one that stops an older release from starting (read from the ledger's `effect` and `generation`) or an enum label it does not know, `SB4xx` one that holds a table's lock for long (a rewrite, or a plain index on a Postgres table of `LongLockRows` estimated rows). It exits 1 on any code not passed to `--ignore`. Every code, with an example: [Lint](../../docs/migrate/lint.md).

## Extending another owner's table

A library's plugin is an owner of its own, with its own generation and ledger rows, and it sometimes needs a column on the library's table: a two-factor plugin adds `two_factor_enabled` to its library's users table. The table stays the library's; the plugin declares only what it adds, with `Contribution.Extend`:

```go
// in the plugin: its own owner, extending the library's users table
users := sqlb.Table{Name: "users"}
enabled := sqlb.Col[bool](users, "two_factor_enabled")

func Contribution() migrate.Contribution {
	return migrate.Contribution{
		Owner:      "acme/auth/plugin/twofactor",
		Generation: 1,
		Tables:     []migrate.Table{twoFactorSecretsTable},
		Extend: []migrate.TableExtension{{
			Table:   users,
			Columns: []ddl.ColumnSpec{ddl.Column(enabled).Default(false)},
			Indexes: []migrate.ExtensionIndex{pg.CreateIndex(pg.Index{Name: "users_by_two_factor"}, users).OnColumns(enabled)},
		}},
	}
}

// in the application: the library and the plugin in the one call
res, err := migrate.Auto(ctx, db, cfg, auth.Contribution(), twofactor.Contribution())
```

`Columns` are the same specs `CreateTable.Column` takes, over the other owner's table; `Indexes` are the values `CreateTable.Index` takes (any `ExtensionIndex`: every engine's `CREATE INDEX` builder is one), written for the run's engine, and may name the table's own columns besides the extension's. `Checks` are CHECKs declared inside the extension's own columns, each engine's `ColumnCheck` or `ColumnOneOf` (any `ExtensionCheck`), written for the run's engine: an enum column a plugin adds keeps its values in the database, on SQLite too, which cannot add a constraint to a table afterwards. Each arrives with its column's `ADD COLUMN` and is replaced under the extending owner when its predicate changes (`TestExtend_ColumnCheckOnAnotherOwnersTable`).

- **One owner per column.** Every column, index and check of the table belongs to exactly one owner: the table's owner for what its definition declares, the extending owner for what its extension declares. The table's owner compares the table without the extensions' columns, indexes and checks, so it never reports one as undeclared, and the extending owner compares only its own, so it never reports the table's.
- **After the table.** An owner that extends a table runs after the table's owner, whatever their names and the order they are passed in, so on a new database the table is created by its owner and the column added by the plugin, each recorded under its own owner. `PlanDB` on a database that does not have the table yet lists the plugin's additions after the table's creation.
- **The extender's changes, the extender's rows.** Every change to an extension runs under the extending owner, as for a table it owns and through the same change kinds: a column added, its default or nullability changed, its type changed, renamed (`RenameColumn(sqlb.Col[T](users, "new"), "old")`), its index added, rebuilt or replaced, and retired and dropped (`RetireColumn(users, "old")`, `RetireIndex(users, "old")` under `AllowDrop`). A column declared for the first time whose live shape differs is refused as adopting it, as for an owned column.
- **Generations.** The extension is part of the extending owner's state (a `table "users" extends true` line and its columns and indexes), so changing it needs a new generation of the plugin and never of the table's owner; an owner with no `Extend` encodes as before.
- **A table its owner renames.** The extending owner keeps extending the table under its declared name, its new one; the rename is the table's owner's hint, never the extension's. A plan made from one snapshot (`PlanDB`, `Check`, `Inspect`, a status) reads the extended table under its old name while the owner's rename has not run, so the extension's columns and indexes are compared there and not listed as missing; `Auto` plans the extension after the owner's rename ran. `TestExtend_RenamedTable*` on every engine.
- **Removing a plugin's column.** Keep the extension with no columns (`TableExtension{Table: users}`) and retire the column and its index; under `AllowDrop` they are dropped by the plugin, breaking, at the end of the run. A plugin taken out of the list altogether drops nothing: its columns stay, and the table's owner reports them as undeclared, left in place, as a removed contribution leaves its tables.
- **Refused, naming both owners:** a column, index or check the table's owner and an extension both declare (or one declares and the other renames from or retires), and one two extensions declare. Also refused: an extension of a table no contribution of the run declares, a table that a hand-written migration or another application made included, since there is no declaration to tell the extension's columns from (declare the table in its owner's `Tables` first, which adopts it); an extension of the owner's own table; one table extended twice by one owner; a column or index on another table; an index naming a column neither the extension nor the table declares; a check not written for the run's engine or on a column the extension does not declare; and a rename of the extended table, or a rename or retirement of a constraint on it, by the extending owner. An extension has no key or foreign key of its own, and no check but those inside its columns.
- **Engines.** Postgres makes every change kind. SQLite and MySQL add the extension's columns and its indexes, as for an owned table, on a fresh database and on a table that already exists; on SQLite a retired extension column nothing else uses is dropped by `DROP COLUMN` (`TestExtend_RemovedSQLite`). A SQLite change that rebuilds a table another owner extends, the core's or the plugin's, a default, a `NOT NULL`, a type, a retired check, is made from every owner's declaration of the table: the table owner's `CREATE TABLE` with every extension's columns after its own and the rebuilding owner's checks and indexes, the other owners' checks carried as the database has them, so neither owner's rebuild drops the other's columns, values, checks or indexes (before, a rebuild from one owner's view created the table without the other's columns and failed every start with `ErrRebuildLoses`, or was refused). Another owner's column the database does not have yet is left for that owner; one whose default or `NOT NULL` that owner changes in the same release is brought to its declaration by the same rebuild, with the `NOT NULL` check naming a row that holds NULL, listed in the change's detail under that owner's column, and the owner, planned after, finds nothing left to change; a type change of another owner's column in the same release is refused, since only that owner's own rebuild makes it under `AllowTypeChange` and its value checks (`TestExtend_RebuildSQLite`, `TestExtend_RebuildSQLiteDrop`). On MySQL an extension's column changes as an owned table's does, by its own statements.
- **Install** adds every extension after the tables, each column with the engine's `ADD COLUMN` and each index with its `CREATE INDEX`.

**Tests.** Unit tests, without a database: validation's refusal per rule (one case or more each), the run order, each owner's view of the shared table, a fresh table and a table the plugin is added to later, a default the plugin changes and the same difference refused when adopting, a retired extension column reported and handed to the drop phase under the plugin, the state encoding (only the extending owner's moves), the refusals when an extension does not describe, `Install`, and SQLite adding the column and refusing the index. `enginetest` runs through `Auto` on Postgres 17 and 18, SQLite and MySQL 8.4: the plugin listed first on a new database (table by the core, column and index by the plugin, the second start silent, the core alone reporting the column left in place), a plugin added to a table holding rows, a plugin's column and index retired and dropped under `AllowDrop` with the core's rows intact (refused with `ErrNotInPhase1` on SQLite), and a plugin renaming its column and changing its default under its own rows. The split of the live table, the run order, the diff's handling of an extension, the encoding line, every validation refusal and `Install` were each broken with the package compiling, and each failed a named test.

## Moving a table to another owner

A table sometimes changes hands inside one application: a plugin's table the core takes over, a module split in two. The rows stay; only the contribution that declares the table changes. The owner that now declares it says where it came from, with `Contribution.Moves`:

```go
widgets := sqlb.Table{Name: "widgets"}
core := migrate.Contribution{
	Owner:      "acme/core",
	Generation: 4,
	Tables:     []migrate.Table{widgetsTable}, // the table as the core now wants it
	Moves:      []migrate.Move{migrate.MovedFrom(widgets, "acme/plugin")},
}
// acme/plugin no longer declares widgets; it may be gone from the application altogether.
```

Without the hint the core adopts the table only when it declares it exactly as the database has it: its own state never declared the table's objects, so any difference, a default it changed in the same release, is refused as adopting an object of another shape. With it a run does three things, each its own change and ledger row:

- **Inherits the record.** Until the core's own state names the table, what the newest state of `acme/plugin` that declared it recorded for it counts as the core's, so a difference on an object the plugin declared is planned and applied as a change of the core's.
- **Records the move.** One `ChangeMoveTable` change of the core that runs no statement, its row `moved from owner "acme/plugin"`. It is record-only: `Auto` lists it in `Result.Applied`, `Inspect` under `OwnerStatus.Recording`, and `PlanDB` and `Check` do not count it as pending. A run that stopped after it does not write it again.
- **Ends the plugin's claim, when the plugin is gone.** When `acme/plugin` is no longer a contribution of the run and its last state still declares the table, the run writes it a state without the table, one generation above its highest. A release that still has the plugin (a rolling deploy, a rollback) is then older than the database for it and changes nothing there, where it would otherwise have set the core's changed default back, or, after a move with a rename, created the old table again, empty. A plugin still in the application writes its own state, as every owner does.

A move with a rename is the two hints together, `MovedFrom(gadgets, "acme/plugin")` and `RenameTable(gadgets, "widgets")`; the rename runs first and the move's row says `which held it as "widgets"`. A plugin that keeps a column on the table it gave away declares it with `Extend` ([Extending another owner's table](#extending-another-owners-table)). On a database the plugin never held, a fresh install, the hint does nothing and the table is created as any other.

- **Refused:** a table the plugin's state recorded that the database no longer has, under any of its names (`ErrRefused`: its rows are gone, so creating it empty would hide that; restore it, or remove the hint). The validation refusals are listed under [Contributions](#contributions).
- **Engines.** The move runs no SQL: both rows are ledger rows, on Postgres (17 and 18), SQLite and MySQL alike; on MySQL, which runs every DDL change alone, it runs in one transaction with its row.
- **Versioned mode.** A move is two operations in the file, the `move table` change and, for a plugin that is gone, its state; the folded state then holds the table once, as the core's (`TestVersioned_MoveIsAuto`).
- **Lint.** `migrate lint --stale-hints` reports SB501 for a move that ran: the core's state declares the table and the plugin's does not. The hint is not part of the state, so removing it needs no new generation.
- **Not covered:** renaming a whole owner. Moving each table works, but the old owner's hand-written migrations and statements are recorded under its name, and the new owner listing them would run them again.

**Tests.** `TestChangeMoveTable_Postgres`, `_SQLite` and `_MySQL` move a table that holds a row with a changed default and an added column, refused without the hint, and run the release that still has the plugin afterwards; `TestMove_WithARename`, `TestMove_ThePluginKeepsAColumn`, `TestMove_OnAFreshDatabase`, `TestMove_ATableGoneIsRefused` and `TestMove_StopsAndResumes` cover the rest on every engine. Each was checked by removing the part it pins (the inheritance, the generation, the plugin's state, the duplicate check, the refusal, the stale lint) and watching it fail.

## Extensions

An extension belongs to the database, not to a library: it has one schema and one version there, so two libraries asking for it in two schemas could never both be right. The application therefore declares each extension once, and a library only names the ones its tables need:

```go
// in the library
migrate.Contribution{Owner: "acme/search", Generation: 1, Requires: []string{"vector"}, Tables: []migrate.Table{searchTable}}

// in the application, once
cfg := migrate.Config{
	Dialect:    pg.Dialect{},
	Extensions: []migrate.Extension{{Name: "vector", Schema: "extensions", AtLeast: "0.7"}},
}
```

- **Declared, or refused.** Validation refuses a `Requires` name that `Config.Extensions` does not declare, naming the owner and the extension, before the run uses a connection. It refuses a `Config.Extensions` entry with no name, a name declared twice, and an `AtLeast` that is not dotted numbers (`0.7`, `1.6.2`; compared number by number, so `1.10` is above `1.9`).
- **Before any owner.** The run reads `pg_extension` (`catalog.Snapshot.Extensions`) right after bringing the ledger to its shape, so an owner's table can use the extension's types. A missing extension is created with `CREATE EXTENSION IF NOT EXISTS`, in `Schema` when one is declared, as a change of its own under the ledger owner `app`: its row is `extension/<name>`, kind `extension`, its checksum the version the database installed, with no generation. A missing extension the server installs below `AtLeast` is rolled back with its change, and the run stops saying to install a newer package. One dropped by hand after a run created it is created again and its row updated.
- **Never moved, never updated.** An extension the database has in another schema than a declared `Schema`, or below `AtLeast`, refuses the run (`ErrRefused`, owner `app`) before any owner, naming the statement to run (`ALTER EXTENSION ... SET SCHEMA`, `ALTER EXTENSION ... UPDATE`): either may need a superuser and changes objects other code uses. An empty `Schema` accepts the extension wherever it is, and an extension already present gets no row.
- **A role that may not create it stops the run.** Postgres's `insufficient_privilege` stops the run before any owner with `ErrExtensionPrivilege`: `migrate: extension "vector": the role this run connects as may not create it (...). Ask a superuser, or for a trusted extension the database's owner, to run CREATE EXTENSION IF NOT EXISTS "vector" SCHEMA "extensions" and start again`. Starting without it would fail later, at the first table that uses it (decision 9).
- **Never dropped by a run.** No run of `Auto` drops an extension, whatever a contribution says. An extension a run created and that nothing declares or requires any more is dropped only by a prune of the application's extensions, `migrate prune --owner app --drop-extensions`, once an operator confirmed it ([Pruning](#pruning-an-owners-leftovers)); one created by hand never is.
- **Postgres only.** SQLite and MySQL have no extensions; a run there that declares one is refused with `ErrNotInPhase1`.

`PlanDB`, `Check` and a dry run list the extensions to create first, under `app`, and `Inspect` puts the owner `app` first. `Requires` is only checked, so it is not part of the owner's state and changing it needs no new generation.

**Tests.** Unit tests pin the declaration's checks, the version comparison, the pure planner (created in declared order and in its schema, a recorded row updated, refusals for another schema, below `AtLeast` and a version that cannot be compared, an extension elsewhere accepted when no schema is declared) and the privilege error's sentence. `enginetest` runs through `Auto` on Postgres 17 and 18, reading `pg_extension` with SQL of its own: `TestChangeCreateExtension_Postgres` (an extension created before the table that uses its type, one an operator created left alone with no row, one dropped by hand created again with its one row moved, `Check` pending meanwhile, `Inspect` with `app` first); `_WrongSchema` (refused naming both schemas, nothing created; accepted declared in its schema or with none; a missing one created in its declared schema); `_BelowAtLeast` (an installed one refused; a created one rolled back, leaving neither the extension nor a row); and `_RoleMayNotCreate` (a role that is not a superuser, made and dropped by the test, stopped by `dblink` with the sentence, no table and no row; started once a superuser created it). Nineteen guards, the undeclared-requirement rule and the schema check among them, were broken with the package still compiling, and each failed a named test.

## Native enums

A column whose values are a closed set is a `CHECK` on every engine (`ddl.OneOf`), and that stays the portable answer. On Postgres an owner may declare a native enum instead: a type, `CREATE TYPE ... AS ENUM`, whose values sort in the declared order and take four bytes. The type is declared once, as the statement that creates it, in `Contribution.Enums`, and the column uses it as before:

```go
type orderState string

var stateType = pg.Enum[orderState]{Name: "order_state"}

migrate.Contribution{
	Owner: "acme/orders", Generation: 2, Engines: []migrate.Engine{migrate.EnginePostgres},
	Enums: []migrate.Enum{pg.CreateEnum(stateType, "draft", "new", "paid", "void")},
	Tables: []migrate.Table{pg.CreateTable(orders).
		Column(ddl.Column(id), ddl.Column(state).As(stateType).Default("draft")).
		Clause(pg.PrimaryKey(id))},
}
```

A `migrate.Enum` is anything with `Build` and `Describe() (schema.Enum, error)`, which `pg.CreateEnum(...)` is; its description is the type's schema, name and labels in order, read from the statement, so the labels are written once. Every run, before the owner's table changes:

- **A missing type is created** by its own `Build`, a change of its own (`ChangeCreateEnum`), so the table that uses it can be created next.
- **A missing label is added** with `ALTER TYPE ... ADD VALUE`, one change per label in declared order (`ChangeAddEnumValue`): `AFTER` the declared label before it, or `BEFORE` the first label the type has when it is the first, so the type ends in the declared order, which comparing two values follows. Each is committed before the next change: Postgres refuses a label in the transaction that added it (`unsafe use of new value`, SQLSTATE 55P04, measured on 17 and 18), so a default, a column, a table or a statement of the same run that uses a new label runs after it, in its own transaction. Both changes are additive, so an older release still starts beside them.
- **A label removed or moved is refused.** Postgres cannot drop or reorder a label, so a run cannot make such a declaration true; the refusal names the labels and the order on both sides and what to do by hand, in one transaction: create a new type with the declared labels; on each column of the old type drop the default, `ALTER COLUMN ... TYPE new USING col::text::new` and set the default again (a default of the old type cannot be cast); drop the old type; rename the new one to the old name. `TestEnum_PostgresRebuildByHandThenAdopted` runs exactly that on a table holding rows, and the next run has nothing to do. A release older than the database, which does not know a label a newer one added, only reports it. Another kind of type under the name, a domain say, is refused too.
- **A type no definition declares is never read**, and no run drops a type.
- **Order between owners.** An owner whose column is typed with another owner's enum (or an array of it) is planned after that owner.
- **Postgres only.** SQLite and MySQL have no named enum type: `pg.Enum` fails `Build` under their dialects with `sqlb.ErrUnsupportedDialect`, and a run there refuses a contribution with `Enums` (`ErrNotInPhase1`); declare the values as a `CHECK` there.

The enums are part of the owner's state, after its tables, so adding a type or a label needs a new generation. `contrib/vet`'s `CheckEnums` compares a database's types with the same descriptions at start-up, and the root package `catalog` does the reading (`catalog.Enums`) and the comparison (`catalog.CompareEnumLabels`) for both.

**Tests.** Unit tests pin the plan (a missing type, labels first, in the middle and last, a type with no labels, a label removed, the last one included, two swapped, a domain under the name), the refusal on SQLite and MySQL, the state lines, the owner order and `Install`. On Postgres 17 and 18, `TestChangeCreateEnum_Postgres` creates a type before the table using it, in the default schema and in one of its own, sorts rows by it and finds the plan empty after, and adopts a type made by hand; `TestChangeAddEnumValue_Postgres` adds four labels to a type whose table holds rows and in the same run sets a default to one, adds a column defaulting to another and inserts a third from a statement, then refuses a release that drops the last label and one that swaps two with nothing changed, and lets an older release start, reporting what it does not know; `TestEnum_PostgresRefusesANewLabelInTheTransactionThatAddedIt` pins the server rule. Breaking the order (enum changes after the table changes), the `BEFORE` neighbour, the refusal of a removed label and the identifier comparison of the column's type each fails them.

## Why this is a separate module

`contrib` is for what does not belong in the core, and a third-party dependency is only the most common reason. This package has none: it is here because it targets specific engines and emits DDL, and the core stays free of both — free of DDL for the same reason it stays free of drivers.

`schema` describes and never does. This is the "does", and keeping it outside is what makes that claim checkable rather than a matter of taste.
