# sqlb documentation

`sqlb` is a typed SQL layer for Go libraries that own database tables and cannot depend on an ORM. The [repository README](../README.md) is the short version; these documents are the long one, in reading order.

| Document | What it answers |
|---|---|
| [cross-package.md](./cross-package.md) | The problem the library exists for: four packages that do not import each other, composed into one statement, and the three ownership shapes. |
| [declare-once.md](./declare-once.md) | Writing each table once, with a table prefix chosen at run time: the `ddl` builder, `Describe`, numbered migrations on the ledger, the live-schema check, and converting a module that has hand-written `CREATE TABLE` strings beside its typed columns. |
| [contrib/migrate](../contrib/migrate/README.md) | Auto mode, the guide: libraries hand over their tables as contributions and the application makes one `migrate.Auto` call, which brings the database to them under one central ledger; generations and rolling deploys, renames and drops, extensions, statements and steps, adoption, the command line, and what each engine makes. |
| [moving-from-numbered-migrations.md](./moving-from-numbered-migrations.md) | Switching a module whose tables were made by numbered migrations to declaring them once and `contrib/migrate`'s auto mode: the declaration, the test that proves it equals the migrations, the bridge release, `AdoptLedger` in place or from a ledger table of the module's own, the release after the switch with a column and its backfill, and what the switch does not do yet. |
| [migrate/versioned.md](./migrate/versioned.md) | Versioned mode: every change as a generated Go file reviewed before it reaches a database. `diff` folds the directory in memory and writes the next file with auto mode's own planner, `check` is the CI gate, `up` applies the files as written with the rows auto mode writes, `rebase` mends a merge; the sum, the file rows, out-of-order files, baselines and moving between the modes. |
| [migrate/moving-a-library.md](./migrate/moving-a-library.md) | Moving a library that owns tables, used by applications it does not control, onto auto mode: what it exports, owners per instance, declaring what each engine made, copying its old ledger, the lock during the switch, plugins, its start-up gate, release order and what to delete, from five libraries that made the move. |
| [migrate/after-adoption.md](./migrate/after-adoption.md) | What comes after a switch adopted an old ledger: dropping the old table once the central ledger records every row it holds (`ledger drop-source`), and writing it back from the central ledger so an older release can run again (`ledger split`), including a ledger whose rows a `Translate` rewrote. |
| [migrate/native-enums.md](./migrate/native-enums.md) | Native Postgres enums in auto mode: declaring the type once with `pg.CreateEnum` in `Contribution.Enums`, adding a label (placed in the declared order, committed before anything of the same run uses it), why removing or reordering one is refused and the rebuild to run by hand, the start-up check with `vet.CheckEnums`, and SQLite and MySQL. |
| [migrate/prune.md](./migrate/prune.md) | Dropping what an owner left behind once the application stopped using it: `migrate prune --owner X`, the drop list made from the owner's recorded states, the live catalogue and every current declaration, why a moved table or a renamed owner is never dropped, the typed confirmation, `PlanPrune` and `Prune`, and the application's extensions. |
| [migrate/lint.md](./migrate/lint.md) | `migrate lint`: the plan against sqlb's own codes before it runs, SB1xx destructive, SB2xx data-checked, SB3xx breaking for older releases, SB4xx long lock, each code with an example, `--ignore` and the exit codes. |
| [connection-poolers.md](./connection-poolers.md) | Running `contrib/migrate`'s ledger behind a connection pooler in transaction mode (PgBouncer): why a session lock was left held, the transaction-level lock that replaced it, each engine, the lock options, timeouts, two deploys at once, a deploy killed mid-migration, and how auto mode keeps its locks short on a large table. |
| [switching-databases.md](./switching-databases.md) | Moving a library or application between Postgres, MySQL and SQLite by changing one dialect value: what engines disagree on, how each difference is handled, and how the same rows everywhere is proven. |
| [core-builder.md](./core-builder.md) | What the core gives you: tables, typed columns, predicates, statements, and how a query carries its own scan targets. |
| [dialects.md](./dialects.md) | How a statement renders per engine, what a dialect decides, and how a construct fails closed under the wrong one. |
| [engines.md](./engines.md) | The `pg`, `sqlite`, `mysql` and `ch` packages, which engines are real, and the rule that decides what may live in the core. |
| [extensions.md](./extensions.md) | The extension sub-packages, and how to add a Postgres extension without editing `pg`. |
| [execution.md](./execution.md) | `DBTX`, `One`, `Each`, and why nothing is passed for the destination. |
| [conformance.md](./conformance.md) | The shared suite in `sqlbtest`, what each case proves, and how to run it against your engine. |
| [examples.md](./examples.md) | The compile-checked catalogues under `examples/`, and what each one covers. |

## One page per package

The documents above are by topic. These are by package, one for each layer, with the snippets you would actually write. Every snippet is copied from `examples/packages/`, where it is a runnable Go Example whose output `go test` checks, so nothing here is merely plausible.

| Package | What it is | Read it to learn |
|---|---|---|
| [render](./render/README.md) | placeholders, quoting, bound values | how a value becomes a parameter, and how to write a dialect |
| [dialect](./dialect/README.md) | one package per engine | what a dialect decides, and how a capability is declined rather than denied |
| [expr](./expr/README.md) | typed columns and predicates | why a column is a value, and what will not compile |
| [stmt](./stmt/README.md) | SELECT, INSERT, UPDATE, DELETE | building a statement, joining across a package boundary, adding a clause |
| [exec](./exec/README.md) | running a statement | `DBTX`, `One`, `Each`, and the errors worth knowing |
| [bind](./bind/README.md) | results through caller pointers | the shorter strategy, and the concurrency hazard it carries |
| [scan](./scan/README.md) | results as values | the strategy without that hazard, and why `Map2` is the only combinator |
| [schema](./schema/README.md) | what tables exist | declaring tables so two packages can be migrated together |
| [ddl](./ddl/README.md) | CREATE, ALTER and DROP TABLE | creating a library's tables from the columns its queries already use |
| [catalog](./catalog/README.md) | what a live database has | reading the tables you own back from the database, with their checks, identities, collations, index validity and dependents, and comparing a default, an index predicate or a collation the engine reported |
| [ddl: not built](./ddl/not-built.md) | everything the DDL does not build | the raw SQL for every missing statement on each engine, the known limits, and future work |

And one page per engine construct package, which are by far the largest:

| Package | Names | Read it to learn |
|---|---:|---|
| [pg](./pg/README.md) | 978 | starting a Postgres statement, arrays, JSONB, ranges, full-text search, locking, and the eight extension sub-packages |
| [sqlite](./sqlite/README.md) | 214 | starting a SQLite statement, JSON without a JSON type, the two upsert mechanisms, FTS5, and the connection-scoped functions |
| [mysql](./mysql/README.md) | 170 | starting a MySQL statement, the upsert with its row alias, locking reads, full-text search, and MySQL's DDL |
| [ch](./ch/README.md) | 25 | `FINAL`, `LIMIT BY`, conditional aggregates, `SETTINGS` |

Each ends with a complete reference table generated from the source, so no construct is discoverable only by reading the code.

Read them in that order and you have read the stack bottom to top.

## The three ideas

**A column is a typed value.** `sqlb.Col[string](Users, "email")` is an `Expr[string]`. Comparing it with a number does not compile, binding it to an `*int` does not compile, and joining it to a `bool` column does not compile. A library exports these values, and the application composing them gets the same checking the library had.

**A query carries its scan targets.** `Bind(col, &dst)` pairs an expression with the pointer it scans into. `Build` collects them in SELECT order, and the execution helpers scan through them. There is no second list of destinations to keep in step with the column list.

**The core holds only universal SQL.** A construct lives in the core when Postgres, MySQL 8, SQLite and ClickHouse all accept it with the same syntax and meaning. Everything else lives in an engine package and fails at `Build` under another dialect, with the construct named. Postgres, SQLite and MySQL are checked by execution: the shared conformance suite runs on each of them. ClickHouse is the quarter still checked by reading its documentation, since nothing here has run against a ClickHouse server.
