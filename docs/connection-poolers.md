# Connection poolers

`contrib/migrate`'s ledger works behind a connection pooler in transaction mode (PgBouncer with `pool_mode = transaction`, the usual setting of a shared host) and on a direct connection alike, from `contrib/migrate` v0.1.5 on. This page says why it did not before, what the ledger does now, and what each engine and option means behind a pooler.

## What went wrong

A pooler in transaction mode lends a client a server connection for one transaction at a time; a statement outside a transaction goes to whichever server connection is free. A `*sql.Conn` pins the client's connection to the pooler, not the pooler's connection to Postgres.

Up to v0.1.4 the ledger's Postgres lock was `pg_advisory_lock`, a session-level lock, taken on the pinned connection before the run and released with `pg_advisory_unlock` after it. Behind a transaction pooler the lock ran on one server connection and the unlock on another, where it is a no-op that returns false. The lock then stayed held by a pooled server connection that no client owned, and the next deploy (the next container of a rolling deploy, or the same app's next start) waited for it until the pooler happened to close that connection, often for ever. Nothing reported it: `Apply` simply did not return.

## What the ledger does now

`EngineLock` on Postgres returns `PostgresXactLock`, the transaction-level advisory lock `pg_advisory_xact_lock`, and the ledger takes it as the first statement of every transaction it opens:

1. one transaction creates the ledger table if it is missing, adds any column an earlier release's ledger lacks, and reads it (and refuses unknown migrations under `RefuseUnknown`);
2. then, for each migration that read found pending, one transaction takes the lock, reads the ledger again, skips the migration if another process recorded it meanwhile, and otherwise runs the migration's statements and its ledger row, and commits.

The server ends the lock when the transaction commits or rolls back, or when its connection ends, never on a statement of the client's, and the pooler gives one transaction one server connection, so the lock is taken and ended on the same one. Nothing can be left held.

The shape of the work is unchanged: each migration commits on its own with its ledger row, as before, so a failure keeps the migrations before it applied and leaves neither the failed migration's change nor its row. What changed is only where the lock lives. A second deploy no longer waits once for the whole run: it waits at each transaction, and after the first deploy's commit it reads the ledger again and finds the migration done. Two deploys of different releases therefore stay correct too, since every migration is judged on the ledger as it is under the lock.

## Each engine

| Engine | Lock | Behind a transaction pooler |
|---|---|---|
| Postgres | `PostgresXactLock` (`pg_advisory_xact_lock`) inside each transaction | safe |
| Postgres, `LockSession` | `PostgresAdvisoryLock` (`pg_advisory_lock`) held on the pinned connection for the whole run, the v0.1.4 behaviour | unsafe: direct connections and session pools only |
| MySQL | `MySQLNamedLock` (`GET_LOCK`) on the pinned connection for the whole run | unchanged; MySQL has no transaction-level lock, and its DDL commits implicitly, so there is no transaction to hold one |
| SQLite | `TableLock`, a row in a lock table, plus `BEGIN IMMEDIATE` | unchanged; SQLite has no server and no pooler |

MySQL and SQLite behave exactly as before, whatever the kind: `LockTransaction` and `LockSession` both give their engine's own lock.

## Choosing the lock

The default needs no option. `NewLock(dialect, LockConfig{...})` builds another, for `NewLedger`:

- `Kind`: `LockTransaction` (the default), `LockSession` (opt-in, direct connections only), or `LockNone` (no lock, for a caller that serializes its own way, such as a single release job).
- `Locker`: a lock of the app's own, used instead of a built-in one. A plain `Locker` is held for the whole run on the pinned connection; one that also implements `TxLocker` (`TryLockTx(ctx, sqlb.DBTX) (bool, error)` and `TxWait() time.Duration`) is taken inside each transaction, as `PostgresXactLock` is: the ledger tries it once at the start of a transaction, rolls the transaction back at once when it is held, and tries again in a new one until `TxWait` has passed. A custom lock reports a lock it could not take with an error wrapping `ErrLocked`.
- `Name`: the lock's name; two ledgers with the same name serialize. On Postgres it becomes the key through `AdvisoryKey`, the first eight bytes of its SHA-256, the same key as before, so a deploy of this release and one of the last exclude each other. `Auto`'s default name, when neither a name nor `Ledger.Schema` is given, is the ledger table's in the schema the connection is on, `current_schema()`, read once when the run starts; the pooler must give a run's transactions one `search_path`, as an unqualified ledger needs anyway (`ALTER ROLE ... SET search_path`, or a pool per tenant).
- `Wait`: how long a deploy waits for another's lock. Zero keeps each engine's default (Postgres until the context ends, MySQL until the context's deadline or `DefaultLockWait`, SQLite until the context ends or the row goes stale); a positive duration gives up after it; `LockNoWait` tries once. A lock not taken in time fails with `ErrLocked` before anything is applied.

Work that is not a migration, such as another tool's schema step every replica runs at start-up, takes the same lock with `migrate.RunLocked(ctx, db, cfg, fn)`: `fn` runs in one transaction under the lock `Auto` takes for `cfg`, the transaction lock as its first statement, so it is as safe behind a transaction pooler as the ledger is ([Running another tool's step under the lock](../contrib/migrate/README.md#running-another-tools-step-under-the-lock)).

The snippets are in [contrib/migrate's README](../contrib/migrate/README.md#choosing-the-lock), copied from `contrib/migrate/lock_example_test.go`, where `go test` runs them. `ubgo/auth` has the same names and shape for its own migrations and sweep (`auth.LockConfig`, `auth.LockKind`, `auth.Locker`, `auth.TxLocker`, `auth.LockNoWait`, `auth.ErrLocked`).

## Questions a deploy raises

**Two deploys at once.** Each takes the lock in turn, migration by migration; the one that loses a race reads the ledger again under the lock and skips what the other recorded. Exactly one of them applies each migration.

**A deploy killed mid-migration.** Its transaction ends with its connection: the pooler closes the server connection a client abandoned inside a transaction, Postgres rolls the transaction back, and the lock goes with it. A cancelled context rolls the transaction back the same way. The migration it was running is neither applied nor recorded, and the next deploy runs it.

**Long migrations and timeouts.** A migration holds its transaction, and the lock, for as long as it runs, and is active the whole time, never idle in a transaction, so `idle_in_transaction_session_timeout` on the server and PgBouncer's `idle_transaction_timeout` do not end it. `statement_timeout` applies to each statement as before. A waiting deploy never waits inside a transaction or a blocked statement: each attempt is a short transaction that tries `pg_try_advisory_xact_lock` once and rolls back at once when the lock is held, and the deploy sleeps between attempts (50 ms at first, doubling to one second) with no transaction open, until `Wait` runs out (zero: until the context ends). So the server's `lock_timeout` never ends the wait, a waiting deploy holds no server connection of a transaction pool between attempts, and PgBouncer's `query_wait_timeout`, which limits how long a client waits for a server connection, is not a lock wait either.

**Migrations that cannot run in a transaction.** A statement that is not `Transactional`, such as Postgres's `CREATE INDEX CONCURRENTLY`, cannot be covered by a transaction's lock. For a migration with one, the ledger holds `PostgresXactLock`'s session form (`pg_advisory_lock` under the same key, which excludes the transaction form) on the pinned connection for that migration alone, re-reading the ledger under it. That is correct on a direct connection and unsafe behind a transaction pooler, as every session lock is: run such migrations on a direct connection (a separate DSN for the migration step), or give the ledger a lock that works through any pooler, `TableLock`. A concurrent build waits, near its end, for every transaction whose snapshot is older than its own, and a statement blocked on a lock holds a snapshot for as long as it is blocked. Up to v0.1.5 a second deploy waited for the key that way, inside `pg_advisory_xact_lock` (or `pg_advisory_lock` for the session kind), so the build and the waiting deploy waited for each other and Postgres failed one of them with `deadlock detected` (SQLSTATE 40P01), which could leave the index invalid. Since v0.1.6 every built-in Postgres wait, the transaction lock's, the session lock's and `PostgresAdvisoryLock`'s, is a series of single tries with nothing held between them, so a deploy that starts while another runs a concurrent build waits for it and then finds the migration done. A custom `Locker` on Postgres should wait the same way.

**Prepared statements.** The ledger's statements run through `database/sql` with whatever protocol the driver uses; PgBouncer 1.21 and later track prepared statements across server connections (`max_prepared_statements`), which the tests set as a shared host does.

## The migrator's changes

Auto mode (`migrate.Auto`) applies each change it plans in a transaction of its own with its ledger row (the transaction model is in [contrib/migrate's README](../contrib/migrate/README.md#the-transaction-model)). Behind a transaction pooler that is what keeps it safe, for the same reason as above: under the default lock each change's transaction tries `pg_try_advisory_xact_lock` first, reads the ledger again, sets `lock_timeout` for that transaction only (`set_config(..., true)`, the `SET LOCAL` form), runs the change and writes its row, and the server ends the lock and the setting with the transaction. Nothing outlives it on a pooled server connection, and the pooler test reads `lock_timeout` back through PgBouncer after a change to show it.

A plan is read the same way: the ledger, the catalogue and the engine's answers for one owner's plan are read in one `REPEATABLE READ` transaction, rolled back. Behind a transaction pooler that keeps every statement of the plan on one server connection, and anywhere it gives them one snapshot. Read statement by statement, a plan could see half of another process's change: before this was fixed, `TestAuto_ThreeProcessesBehindATransactionPooler` failed now and then because one run read a table's columns before another run's `CREATE TABLE` committed and its key after, and refused to add the columns.

A change with a statement that cannot run in a transaction, `CREATE INDEX CONCURRENTLY`, needs the session form of the lock and a session-level `lock_timeout`, and both can be left behind on a pooled server connection. So it runs on `Config.Direct`, a `*sql.DB` that reaches Postgres directly (the second DSN of the migration step), and resets `lock_timeout` and releases the lock there. Without `Direct` it is refused with `migrate.ErrPoolerNeedsDirect`: a change `Auto` planned, such as an index declared `Concurrently()`, is refused in the plan before any of its owner's changes run, and a hand-written migration before it runs. The runner does not try to detect a pooler: an idle PgBouncer in transaction mode serves a single client from one server connection, so any probe of "do my statements reach one session" passes there, and a wrong guess is the hang this page began with. An application that connects directly passes its own pool as `Direct`; one whose ledger uses `LockSession`, which already declares a direct connection, runs such a change on its own connection under the lock it holds.

A change that waits longer than `Config.LockTimeout` (five seconds by default) for a lock on its table fails with `migrate.ErrLockTimeout`, which names the sessions holding the table, read from `pg_locks` and `pg_stat_activity` after the rollback. Behind a pooler a holder's `application_name` is the pooler's unless the application sets its own, so set one.

## Large tables

On a table with many rows the question is how long a change holds a lock that stops writes, and auto mode answers it per change on Postgres; each point is in [contrib/migrate's README](../contrib/migrate/README.md#what-auto-mode-changes-and-refuses):

- **No change waits behind a lock for long.** A change waits at most `Config.LockTimeout` (five seconds by default) for its table's lock and then fails with `migrate.ErrLockTimeout`, naming the sessions holding the table, rather than queueing every other query on the table behind its own wait. Nothing retries it; the next start does.
- **A foreign key or a check** arrives as two changes, `ADD CONSTRAINT … NOT VALID`, whose lock is brief, then `VALIDATE CONSTRAINT`, which reads the rows under a lock that lets writes through. `SET NOT NULL` goes through such a check, so the table is never locked while every row is read.
- **An index declared `Concurrently()`** is built, replaced and dropped `CONCURRENTLY`, alone and outside a transaction, on `Config.Direct` (above); a build that fails leaves an invalid index, which the next run drops and builds again.
- **A change that rewrites the table is flagged** in its detail, before it runs: a column whose default is volatile, an identity or a stored generated column, an integer widened to a larger one. `migrate.PlanDB`, `Config.DryRun` or the command line's `plan` shows it ahead of the deploy. A widened `varchar`, `varchar` to `text` and a literal or stable default rewrite nothing.

## The proof

`contrib/migrate/enginetest/pooler_test.go` starts Postgres 17 and PgBouncer 1.25 in Docker, with a shared host's pooler settings (transaction mode, `max_prepared_statements = 200`, its pool sizes and timeouts), and with other traffic running through the same pooler:

- three rounds of three deploys at once, each its own pool: every migration applied exactly once;
- a deploy cancelled while its migration waits on a table lock, and one killed (a child process, `SIGKILL`) at the same point;
- after each, `pg_locks` holds no advisory lock, granted or waited for, and the next deploy finishes within fifteen seconds.

With the v0.1.4 session lock put back the first round hangs until its sixty-second deadline and `pg_locks` shows the lock held by a pooled connection. `TestLocks_OnPostgres` covers the session kind on a direct connection, `LockNone`, the waits and the `CONCURRENTLY` case; `TestLedger_PostgresConcurrentIndexWithASecondReplicaWaiting` holds a concurrent build open, starts a second deploy, sees it waiting, then lets the build finish, under both lock kinds, and fails with `deadlock detected` when a wait blocks in a statement again (it needs only `SQLB_PG_DSN`, no Docker); `TestLedger_CustomLockers` a custom `Locker` and `TxLocker`; `TestMySQLNamedLock_Wait` and `TestTableLock_Wait` the other engines' waits. `TestChangeRunner_BehindATransactionPooler` runs `migrate.Auto` through the same PgBouncer: a change in a transaction applies and leaves no advisory lock and no `lock_timeout` on a pooled connection, a concurrent build without `Direct` is refused with nothing run, and on `Direct` it applies and leaves no lock. `TestAuto_ThreeProcessesBehindATransactionPooler` starts three runs through the pooler while a direct session holds the migration lock: all three wait, and between them each change is applied once. `TestRunLocked_BehindATransactionPooler` starts three replicas through the pooler that each run another tool's schema step under `migrate.RunLocked` and then `Auto`: the step writes once, the change applies once, and no advisory lock is left held. Run them with `task test:pooler` (Docker required; the tests skip without it). `TestAuto_PostgresPlansFromOneSnapshot` and `TestPlanDB_PostgresReadsOneSnapshot` (only `SQLB_PG_DSN`) stop a run between its columns query and its index query, held rather than raced, while another run creates the tables, and fail with a refused plan when the plan is read outside one `REPEATABLE READ` transaction.
