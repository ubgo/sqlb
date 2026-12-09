# Lint: what a plan will do before it runs

`migrate lint` reads the plan `apply` would run and reports what a reviewer should know first: a change that removes something, a change a row can refuse at start-up, a change that stops an older release from starting, and a change that holds a table's lock for long. It changes nothing and takes no lock, so it runs in CI against a copy of production, or against production itself beside the running application.

The codes are sqlb's own, `SB` and three digits, each a fixed number that never changes meaning. They are not Atlas's: Atlas's `BC102` is a column rename, and its `PG3xx` family is not in its open-source repository.

| Family | Meaning |
|---|---|
| `SB1xx` | destructive: the change removes something |
| `SB2xx` | data-checked: a row can refuse the change, which stops the owner's run at start-up |
| `SB3xx` | breaking for older releases, read from the ledger's `effect` and `generation` columns, and an enum label older releases do not know |
| `SB4xx` | long lock: writes to the table wait while the change runs |

## Contents

- [Running it](#running-it)
- [From Go](#from-go)
- [The codes](#the-codes)
- [What lint does not judge](#what-lint-does-not-judge)

## Running it

```text
$ go run ./cmd/migrate lint --allow-drop
SB101 acme/orders: table "orders": drops the table and every row it holds (drop table, retired; about 120000 rows, estimated)
SB301 acme/orders: table "orders": breaking: once it runs, a release of acme/orders below generation 3 refuses to start (every generation may start); ship the new shape in one release and its removal in the next
$ echo $?
1
$ go run ./cmd/migrate lint --allow-drop --ignore SB101 --ignore SB301
SB101 acme/orders: table "orders": drops the table and every row it holds (drop table, retired; about 120000 rows, estimated) (ignored)
SB301 acme/orders: table "orders": breaking: once it runs, a release of acme/orders below generation 3 refuses to start (every generation may start); ship the new shape in one release and its removal in the next (ignored)
$ echo $?
0
```

Lint plans with the same `migrate.Config` as `apply`, so a drop is linted only under `--allow-drop` and a narrowing only under `--allow-type-change`, exactly as they would run. It exits 1 when it reports any code not passed to `--ignore` (repeatable; a code that does not exist is refused), 0 otherwise, and 2 when the plan itself is refused. A dropped table or a rename is usually meant: the release that ships it acknowledges it by code, and the gate keeps failing for anything else. An ignored code is still printed, marked `(ignored)`, so the log says what was accepted. `--owner` prints one owner's findings; `--format json` prints `{"diagnostics": [...]}`, each with `code`, `owner`, `object`, `kind`, `message` and `ignored`.

## From Go

```go
diagnostics, err := migrate.Lint(ctx, db, cfg, contributions...)
if err != nil {
	return err // the plan was refused, as PlanDB would say
}
for _, d := range diagnostics {
	fmt.Println(d.String()) // SB101 acme/orders: table "orders": drops the table ...
}
```

`migrate.Lint` returns one `migrate.Diagnostic` per code and object, in plan order: `Code`, `Owner`, `Object` (the change's object path), `Kind` and `Message`. `migrate.LintCodes()` lists every code.

## The codes

### SB101

**Drop table** (`migrate.LintDropTable`). A retired table under `AllowDrop`, or a table a prune drops: every row goes with it. The message carries the plan's row estimate.

```text
SB101 acme/orders: table "orders": drops the table and every row it holds (drop table, retired; about 120000 rows, estimated)
```

### SB102

**Drop column** (`migrate.LintDropColumn`). A retired column under `AllowDrop`: every value goes with it.

```text
SB102 acme/widgets: table "widgets" column "legacy_code": drops the column and every value it holds (drop column, retired; the table holds about 5000 rows, estimated)
```

### SB103

**Drop index** (`migrate.LintDropIndex`). No data is lost; the queries it served slow down.

```text
SB103 acme/widgets: table "widgets" index "widgets_by_sku": drops the index; no data is lost, the queries it served slow down
```

### SB104

**Drop constraint** (`migrate.LintDropConstraint`). A foreign key, check or `UNIQUE` constraint: the rule it held no longer holds, and rows that break it can be written.

```text
SB104 acme/orders: table "orders" constraint "orders_total_ck": drops the constraint; the rule it held no longer holds
```

### SB105

**Drop extension** (`migrate.LintDropExtension`). Only a prune of the application's extensions drops one ([Pruning](prune.md#extensions)); Postgres refuses while an object uses it.

```text
SB105 app: extension "cube": drops the extension (drop extension, pruned; version 1.5); Postgres refuses while an object uses it
```

### SB201

**Set NOT NULL** (`migrate.LintSetNotNull`). A NULL in the column refuses the change, and the owner's run stops at start-up with `ErrColumnHoldsNull` naming a row.

```text
SB201 acme/widgets: table "widgets" column "sku": makes the column NOT NULL; a NULL in it refuses the change and stops the owner's run
```

### SB202

**Add foreign key** (`migrate.LintAddForeignKey`). A row with no parent refuses it (`ErrCheckFailed`).

```text
SB202 acme/orders: table "orders" foreign_key "orders_widget_fk": adds a foreign key; a row with no parent refuses the change and stops the owner's run
```

### SB203

**Add or change a check** (`migrate.LintCheck`). A row the check fails refuses it.

```text
SB203 acme/orders: table "orders" check "orders_total_ck": adds or changes a check; a row it fails refuses the change and stops the owner's run
```

### SB204

**Validate a constraint** (`migrate.LintValidateConstraint`). A foreign key or check the database holds `NOT VALID` is validated; a row it fails refuses it. Postgres only: the other engines never hold a constraint `NOT VALID`.

```text
SB204 acme/orders: table "orders" foreign_key "orders_widget_fk": validates a constraint held NOT VALID; a row it fails refuses the change and stops the owner's run
```

### SB205

**Type change that is not a widening** (`migrate.LintTypeChange`). Allowed by `AllowTypeChange`; a value that does not convert refuses it with `ErrValueDoesNotConvert`. A widening raises no `SB205`.

```text
SB205 acme/widgets: table "widgets" column "code": changes the type in a way that is not a widening; a value that does not convert refuses the change
```

### SB206

**Unique index** (`migrate.LintUniqueIndex`). Duplicate keys refuse it with `ErrDuplicateKeys`, naming one.

```text
SB206 acme/widgets: table "widgets" index "widgets_sku_key": builds a unique index; duplicate keys refuse the change and stop the owner's run
```

### SB301

**Breaking change** (`migrate.LintOlderRefused`). A rename, a drop or a narrowing is recorded `breaking`; once it runs, a release of the owner below the change's generation refuses to start under the default `NewerRefuseBreaking`, instead of failing on its first query. The message says which generations could start before (from the highest generation of a breaking row the ledger already holds) and after. Ship the new shape in one release and the removal in the next.

```text
SB301 acme/widgets: table "widgets" column "title": breaking: once it runs, a release of acme/widgets below generation 4 refuses to start (a release below generation 2 already refuses); ship the new shape in one release and its removal in the next
```

### SB302

**Breaking change without a new generation** (`migrate.LintGenerationNotRaised`). The change's generation is the one the ledger's last state row already records, so a release at that generation from before the change is not judged older: it starts, finds the old name missing and the new one undeclared, and plans against the new shape. Raise the owner's `Generation`; `migratetest.Generations` fails the build for the same mistake.

```text
SB302 acme/orders: table "orders": breaking under generation 1, which the ledger's last state already records: a release at that generation from before this change starts and plans against the new shape; raise acme/orders's Generation
```

### SB303

**Breaking change under NewerAllow** (`migrate.LintOlderBreaks`). With `Config.Newer` set to `NewerAllow` an older release starts on any database, and its queries fail on the new shape.

```text
SB303 acme/orders: table "orders": breaking under NewerAllow: an older release starts anyway, and its queries fail on the new shape
```

### SB304

**Enum label added** (`migrate.LintEnumLabel`). A label added to a native Postgres enum (`Contribution.Enums`, `ChangeAddEnumValue`) is additive for the schema, so no release refuses to start on it; but a release from before it that is still running during a rolling deploy reads rows the new release writes with a label its code does not know. And it is one-way: Postgres cannot drop a label, so no run takes it back, and removing it means rebuilding the type by hand. It is also a change committed on its own, before any change that uses it, since Postgres refuses a label in the transaction that added it: a script from `migrate sql` run in one transaction fails there. Creating a whole enum (`ChangeCreateEnum`) raises nothing: it locks no table and no older release meets the type.

```text
SB304 acme/orders: enum "order_status" label "refunded": adds an enum label (add enum value, after "paid"): a release from before it that is still running reads rows with a label its code does not know, and no run can remove the label again (Postgres cannot drop one); it commits on its own, so a script run by hand in one transaction fails here
```

### SB401

**Table rewrite** (`migrate.LintRewrite`). The engine makes the change by writing every row again under the table's strongest lock: a column added with a volatile default on Postgres, a type change that widens the storage, a column change through MySQL's `MODIFY COLUMN`, a SQLite table rebuild. The plan's `Change.Rewrites` flag, whatever the kind.

```text
SB401 acme/widgets: table "widgets" column "created": the engine rewrites the whole table under its strongest lock (rewrites the table: the default is volatile, so Postgres computes it for every row)
```

### SB402

**Plain index on a large table** (`migrate.LintPlainIndex`). An index built without `CONCURRENTLY` on a Postgres table of `migrate.LongLockRows` (1,000,000) estimated rows or more: writes wait for the whole build. Declare the index `Concurrently()` (and pass `Config.Direct` behind a pooler). The estimate is the catalogue's (`reltuples`); a table never analysed has none and raises nothing. MySQL builds an InnoDB index online and SQLite has no other way, so neither raises it. The planner never picks `CONCURRENTLY` from a row count, so staging and production run the same statements; lint is where the count is read.

```text
SB402 acme/notes: table "notes" index "notes_body": builds the index without CONCURRENTLY on a table of about 1000000 rows, estimated; writes wait for the whole build. Declare it Concurrently()
```

## What lint does not judge

- **Hand-written migrations, statements and steps.** Their effect is their author's; the plan cannot read it from the text. They raise nothing.
- **Versioned files.** Lint reads the plan auto mode would run. Linting the files of versioned mode follows with versioned mode.
- **Other databases.** The SB3xx codes read this database's ledger. Another database at another generation may be judged otherwise.

**Tests.** `TestLint_EveryKindMapsToItsCodes` is the detector: every change kind has a line in the lint table, raises only its own codes and the codes any change may raise, can raise each of its own, and every code is numbered in its family and has a section on this page. `TestLint_RaisesOnlyWhatTheChangeSays` pins each condition. `TestLint_EnumLabel_Postgres` raises SB304 for a label added to a native enum on Postgres 17 and 18. `TestLint_Engines` lints a retired table on SQLite, Postgres 17 and 18 and MySQL 8.4 (SB101, SB301, SB302 with the generation not raised, SB303 under `NewerAllow`), runs the command line's exit codes with and without `--ignore`, and on Postgres builds a million-row table to raise SB402 for a plain index and not for the same index declared `Concurrently()`. Each condition, the detector and the exit code were broken with the package still compiling, and each failed a named test.
