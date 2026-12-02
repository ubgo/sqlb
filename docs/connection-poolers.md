# Connection poolers

`contrib/migrate`'s ledger works behind a connection pooler in transaction mode (PgBouncer with `pool_mode = transaction`, the usual setting of a shared host) and on a direct connection alike, from `contrib/migrate` v0.1.5 on. This page says why it did not before, what the ledger does now, and what each engine and option means behind a pooler.

## What went wrong

A pooler in transaction mode lends a client a server connection for one transaction at a time; a statement outside a transaction goes to whichever server connection is free. A `*sql.Conn` pins the client's connection to the pooler, not the pooler's connection to Postgres.

Up to v0.1.4 the ledger's Postgres lock was `pg_advisory_lock`, a session-level lock, taken on the pinned connection before the run and released with `pg_advisory_unlock` after it. Behind a transaction pooler the lock ran on one server connection and the unlock on another, where it is a no-op that returns false. The lock then stayed held by a pooled server connection that no client owned, and the next deploy (the next container of a rolling deploy, or the same app's next start) waited for it until the pooler happened to close that connection, often for ever. Nothing reported it: `Apply` simply did not return.

## What the ledger does now

`EngineLock` on Postgres returns `PostgresXactLock`, the transaction-level advisory lock `pg_advisory_xact_lock`, and the ledger takes it as the first statement of every transaction it opens:

1. one transaction creates the ledger table if it is missing and reads it (and refuses unknown migrations under `RefuseUnknown`);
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
- `Locker`: a lock of the app's own, used instead of a built-in one. A plain `Locker` is held for the whole run on the pinned connection; one that also implements `TxLocker` (`LockTx(ctx, sqlb.DBTX)`) is taken inside each transaction, as `PostgresXactLock` is. A custom lock reports a lock it could not take with an error wrapping `ErrLocked`.
- `Name`: the lock's name; two ledgers with the same name serialize. On Postgres it becomes the key through `AdvisoryKey`, the first eight bytes of its SHA-256, the same key as before, so a deploy of this release and one of the last exclude each other.
- `Wait`: how long a deploy waits for another's lock. Zero keeps each engine's default (Postgres until the context ends, MySQL until the context's deadline or `DefaultLockWait`, SQLite until the context ends or the row goes stale); a positive duration gives up after it; `LockNoWait` tries once. A lock not taken in time fails with `ErrLocked` before anything is applied.

The snippets are in [contrib/migrate's README](../contrib/migrate/README.md#choosing-the-lock), copied from `contrib/migrate/lock_example_test.go`, where `go test` runs them. `ubgo/auth` has the same names and shape for its own migrations and sweep (`auth.LockConfig`, `auth.LockKind`, `auth.Locker`, `auth.TxLocker`, `auth.LockNoWait`, `auth.ErrLocked`).

## Questions a deploy raises

**Two deploys at once.** Each takes the lock in turn, migration by migration; the one that loses a race reads the ledger again under the lock and skips what the other recorded. Exactly one of them applies each migration.

**A deploy killed mid-migration.** Its transaction ends with its connection: the pooler closes the server connection a client abandoned inside a transaction, Postgres rolls the transaction back, and the lock goes with it. A cancelled context rolls the transaction back the same way. The migration it was running is neither applied nor recorded, and the next deploy runs it.

**Long migrations and timeouts.** A migration holds its transaction, and the lock, for as long as it runs, and is active the whole time, never idle in a transaction, so `idle_in_transaction_session_timeout` on the server and PgBouncer's `idle_transaction_timeout` do not end it. `statement_timeout` applies to each statement as before. A waiting deploy waits inside its own transaction in `pg_advisory_xact_lock`, which the server's `lock_timeout` ends, if one is set, with an error; set `Wait` to choose the wait yourself (it tries `pg_try_advisory_xact_lock` until the wait runs out, which leaves `lock_timeout` to the migration's own statements). A waiting deploy holds one server connection of the pool while it waits; PgBouncer's `query_wait_timeout` limits how long a client waits for a server connection, not for a lock.

**Migrations that cannot run in a transaction.** A statement that is not `Transactional`, such as Postgres's `CREATE INDEX CONCURRENTLY`, cannot be covered by a transaction's lock. For a migration with one, the ledger holds `PostgresXactLock`'s session form (`pg_advisory_lock` under the same key, which excludes the transaction form) on the pinned connection for that migration alone, re-reading the ledger under it. That is correct on a direct connection and unsafe behind a transaction pooler, as every session lock is: run such migrations on a direct connection (a separate DSN for the migration step), or give the ledger a lock that works through any pooler, `TableLock`. Expect one more thing on any connection: `CREATE INDEX CONCURRENTLY` waits for every transaction older than itself, a second deploy's lock wait among them, while that deploy waits for the lock, and Postgres ends the deadlock by failing the waiting deploy (SQLSTATE 40P01); a restart finds the migration done. The session lock of v0.1.4 behaved the same. No migration in this repository, its examples or the known callers of the ledger has such a statement.

**Prepared statements.** The ledger's statements run through `database/sql` with whatever protocol the driver uses; PgBouncer 1.21 and later track prepared statements across server connections (`max_prepared_statements`), which the tests set as a shared host does.

## The proof

`contrib/migrate/enginetest/pooler_test.go` starts Postgres 17 and PgBouncer 1.25 in Docker, with a shared host's pooler settings (transaction mode, `max_prepared_statements = 200`, its pool sizes and timeouts), and with other traffic running through the same pooler:

- three rounds of three deploys at once, each its own pool: every migration applied exactly once;
- a deploy cancelled while its migration waits on a table lock, and one killed (a child process, `SIGKILL`) at the same point;
- after each, `pg_locks` holds no advisory lock, granted or waited for, and the next deploy finishes within fifteen seconds.

With the v0.1.4 session lock put back the first round hangs until its sixty-second deadline and `pg_locks` shows the lock held by a pooled connection. `TestLocks_OnPostgres` covers the session kind on a direct connection, `LockNone`, the waits and the `CONCURRENTLY` case; `TestLedger_CustomLockers` a custom `Locker` and `TxLocker`; `TestMySQLNamedLock_Wait` and `TestTableLock_Wait` the other engines' waits. Run them with `task test:pooler` (Docker required; the tests skip without it).
