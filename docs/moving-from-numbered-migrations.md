# Moving from numbered migrations

A module whose tables were made by numbered migrations, each run once through `migrate.Ledger.Apply` and recorded in a ledger, can stop writing migrations: it declares its tables once, hands them to `contrib/migrate`'s auto mode, and the ledger rows its migrations left become history. This page is that switch, step by step, with the exact calls a module makes. The example is synthetic: a module `acme/shop` that owns `widgets` and `orders` and has five migrations. A real module with sixteen is the same switch.

A library used by applications it does not control, rather than a module of one application, has more to decide; [Moving a library onto auto mode](./migrate/moving-a-library.md) is that move, from five libraries that made it.

The switch inside a whole application, runnable, is the [acme example](../contrib/migrate/enginetest/acme/doc.go): its `orders` module stops listing two numbered migrations, the application names their rows in `Config.Legacy`, and one `migrate.Auto` call adopts them, adds a column with a `Once` backfill beside the other modules' tables, and the next release adds a column of its own. `go test` runs it on Postgres when `SQLB_PG_DSN` is set.

## Contents

- [Before](#before)
- [After](#after)
- [Step 1: declare the tables the migrations made](#step-1-declare-the-tables-the-migrations-made)
- [Step 2: prove the declaration equals the migrations](#step-2-prove-the-declaration-equals-the-migrations)
- [Step 3: deploy the bridge first](#step-3-deploy-the-bridge-first)
- [Step 4: name the old ledger once, in Config.Legacy](#step-4-name-the-old-ledger-once-in-configlegacy)
- [Step 5: a status gate before migrating](#step-5-a-status-gate-before-migrating)
- [Step 6: move a data step out of a numbered migration](#step-6-move-a-data-step-out-of-a-numbered-migration)
- [A ledger table of the module's own](#a-ledger-table-of-the-modules-own)
- [What adoption does to the ledger](#what-adoption-does-to-the-ledger)
- [Rolling deploys, half-adopted ledgers and changed checksums](#rolling-deploys-half-adopted-ledgers-and-changed-checksums)
- [The release after the switch: a column and its backfill](#the-release-after-the-switch-a-column-and-its-backfill)
- [What the switch leaves to you](#what-the-switch-leaves-to-you)
- [Tests](#tests)

## Before

Every change to the schema was written twice: the numbered migration that makes it, and, for the queries, the columns it adds. The start path runs the list through a ledger:

```go
func migrations() []migrate.Migration {
	return []migrate.Migration{
		{Owner: "acme/shop", Name: "0001_widgets", Script: sqlScript(`CREATE TABLE widgets (id bigint NOT NULL PRIMARY KEY, sku text NOT NULL, name text NOT NULL, price bigint NOT NULL DEFAULT 0, CONSTRAINT widgets_price_nonnegative CHECK (price >= 0))`)},
		{Owner: "acme/shop", Name: "0002_widgets_sku", Script: sqlScript(`CREATE UNIQUE INDEX widgets_sku_key ON widgets (sku)`)},
		{Owner: "acme/shop", Name: "0003_orders", Script: sqlScript(`CREATE TABLE orders (id bigint NOT NULL PRIMARY KEY, widget_id bigint NOT NULL, quantity bigint NOT NULL, CONSTRAINT orders_widget_fk FOREIGN KEY (widget_id) REFERENCES widgets (id))`, `CREATE INDEX orders_by_widget ON orders (widget_id)`)},
		{Owner: "acme/shop", Name: "0004_widgets_deleted_at", Script: sqlScript(`ALTER TABLE widgets ADD COLUMN deleted_at timestamptz`, `CREATE INDEX widgets_live_by_name ON widgets (name) WHERE deleted_at IS NULL`)},
		{Owner: "acme/shop", Name: "0005_orders_status", Script: sqlScript(`ALTER TABLE orders ADD COLUMN status text NOT NULL DEFAULT 'new'`)},
	}
}

func start(ctx context.Context, db *sql.DB) error {
	l, err := migrate.NewLedger(pg.Dialect{}, migrate.DefaultLedgerTable, migrate.EngineLock(pg.Dialect{}, migrate.DefaultLedgerTable))
	if err != nil {
		return err
	}
	_, err = l.RefuseUnknown().ApplyDB(ctx, db, migrations()...)
	return err
}
```

The ledger, `sqlb_migrations`, holds one row per migration under the owner `acme/shop`.

## After

The module declares each table once, with its indexes, and returns them as a contribution. The list of migrations is deleted:

```go
func Contribution() migrate.Contribution {
	return migrate.Contribution{Owner: "acme/shop", Generation: 1, Tables: []migrate.Table{widgets, orders}}
}

// config names the old ledger once; every call reads it from here.
var config = migrate.Config{Dialect: pg.Dialect{}, Legacy: []migrate.LegacyLedger{{Owner: "acme/shop"}}}

func start(ctx context.Context, db *sql.DB) error {
	_, err := migrate.Auto(ctx, db, config, Contribution())
	return err
}
```

On the first start `Auto` turns the five rows into baseline rows, finds nothing to change, records the owner's state and returns. Every later start adopts nothing and applies nothing. The next change to the schema is a change to the declaration and a raised `Generation`, and `Auto` makes it.

## Step 1: declare the tables the migrations made

Write each table as the migrations left it, not as the first migration created it: every column added later, every index, every check and default, under the names the database has. `migrate.Table` is a `CREATE TABLE` builder with `Build` and `Describe`; `pg.CreateTable` carries the table's indexes, so their descriptions reach the comparison.

```go
var (
	Widgets = sqlb.Table{Name: "widgets"}
	Orders  = sqlb.Table{Name: "orders"}

	WidgetID        = sqlb.Col[int64](Widgets, "id")
	WidgetSKU       = sqlb.Col[string](Widgets, "sku")
	WidgetName      = sqlb.Col[string](Widgets, "name")
	WidgetPrice     = sqlb.Col[int64](Widgets, "price")
	WidgetDeletedAt = sqlb.Col[*time.Time](Widgets, "deleted_at")

	OrderID       = sqlb.Col[int64](Orders, "id")
	OrderWidgetID = sqlb.Col[int64](Orders, "widget_id")
	OrderQuantity = sqlb.Col[int64](Orders, "quantity")
	OrderStatus   = sqlb.Col[string](Orders, "status")
)

var widgets = pg.CreateTable(Widgets).
	Column(ddl.Column(WidgetID), ddl.Column(WidgetSKU), ddl.Column(WidgetName), ddl.Column(WidgetPrice).Default(0), ddl.Column(WidgetDeletedAt)).
	Clause(pg.PrimaryKey(WidgetID), pg.Check(ddl.TableConstraint{Table: Widgets, Name: "widgets_price_nonnegative"}, sqlb.GreaterEq(WidgetPrice, 0))).
	Index(
		pg.CreateIndex(pg.Index{Name: "widgets_sku_key"}, Widgets).OnColumns(WidgetSKU).Unique(),
		pg.CreateIndex(pg.Index{Name: "widgets_live_by_name"}, Widgets).OnColumns(WidgetName).Where(sqlb.IsNull(WidgetDeletedAt)),
	)

var orders = pg.CreateTable(Orders).
	Column(ddl.Column(OrderID), ddl.Column(OrderWidgetID), ddl.Column(OrderQuantity), ddl.Column(OrderStatus).Default("new")).
	Clause(pg.PrimaryKey(OrderID), pg.ForeignKey(ddl.TableConstraint{Table: Orders, Name: "orders_widget_fk"}, pg.RefPair(OrderWidgetID, WidgetID))).
	Index(pg.CreateIndex(pg.Index{Name: "orders_by_widget"}, Orders).OnColumns(OrderWidgetID))
```

Indexes and constraints are matched by name. An index the migrations built as `widgets_sku_uq` and the declaration names `widgets_sku_key` is the same index to a test that compares keys by their columns and a different one to the plan, which refuses rather than build a second copy:

```text
migrate: refused, nothing changed for acme/shop:
  index "widgets_sku_key": the database has index "widgets_sku_uq" with the same shape and no definition declares it; building "widgets_sku_key" would make a second copy. If it is the same index under its old name, say so with RenameIndex(<the index>, "widgets_sku_uq")
```

Declare the name the database has. The hint the refusal suggests is how an index gets a new name, and on Postgres `Auto` renames it; but a rename is a breaking change, which the release before the switch refuses to start beside (step 3), so it belongs in a release after the switch, once no older release runs ([What the switch leaves to you](#what-the-switch-leaves-to-you)).

## Step 2: prove the declaration equals the migrations

Before the switch ships, a test builds the database the current release leaves, adopts it and runs `Auto` with the declaration, which must change nothing. `migratetest.Postgres` gives the test a schema of its own on a server (it adds `options=-csearch_path=<schema>` to the DSN, so every connection of the pool uses it, and drops the schema when the test ends), and `migratetest.FromScript` runs the migrations as the current release does:

```go
func TestShop_SwitchChangesNothing(t *testing.T) {
	db := migratetest.Postgres(t, func(dsn string) (*sql.DB, error) { return sql.Open("pgx", dsn) }, os.Getenv("SHOP_PG_DSN"))
	old, err := migrate.NewLedger(pg.Dialect{}, migrate.DefaultLedgerTable, migrate.EngineLock(pg.Dialect{}, migrate.DefaultLedgerTable))
	if err != nil {
		t.Fatal(err)
	}
	migratetest.FromScript(t, db, old, migrations()...)

	res, err := migrate.Auto(t.Context(), db, config, Contribution())
	if err != nil || len(res.Adopted) != 5 || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("the switch adopted %v, applied\n%sand found %v: %v", res.Adopted, res.Applied.Text(), res.Findings, err)
	}
}
```

Keep the old migrations in the test file, not in the module: the test is the record of what deployed databases hold. A difference is refused with the object and both shapes named, a default here:

```text
table "widgets" column "price": adopting it, the database's differs: default: live 0, declared 1; declare it as the database has it, or change the database first
```

## Step 3: deploy the bridge first

During a rolling deploy the release that still runs `Ledger.Apply` starts beside the one that runs `Auto`, and reads rows `Auto` wrote: a state row, and later change rows. A `Ledger` from a `contrib/migrate` release before the ledger's row kinds reads every row as a migration, so with `RefuseUnknown` it refuses to start on the first state row. Release the module once on a `contrib/migrate` that has the row kinds, still calling `Ledger.Apply`, before the release that switches: that `Ledger` judges only migration rows and breaking changes, and a baseline row is neither, so it keeps starting.

Both releases must also take the same lock. On SQLite `Config.Ledger.Lock.Name` defaults to the ledger table's name, which is the key `EngineLock` was given in the example, and on Postgres the default lock, which is the connection's schema's own, also takes that key, shared, so it excludes a `Ledger` that takes it and that `Ledger` excludes it; a module that locked its ledger under another key sets that key. On MySQL the default is the connection's database's own name (`MySQLNamedLock.PerDatabase`), never the plain key a `Ledger` took, so a MySQL module always sets the key its `Ledger` was locked by:

```go
cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: migrate.LedgerConfig{Lock: migrate.LockConfig{Name: "acme/shop"}}}
```

A module whose numbered releases kept a ledger table of their own usually locked it under a name of its own too, and moves onto the central ledger's lock. Name the old lock on the old ledger's entry instead (`LegacyLedger.Lock`, step 4): every run takes it beside the central ledger's, so a numbered release starting during the switch waits for the first auto-mode release, or it for that release.

```go
migrate.LegacyLedger{Table: "shop_migrations", Owner: "acme/shop", Lock: migrate.LockConfig{Name: "shop_migrate"}}
```

## Step 4: name the old ledger once, in Config.Legacy

`Config.Legacy` lists the ledgers the module's numbered migrations were recorded in; `migrate.LegacyLedger{Owner: "acme/shop"}`, with no `Table`, is the owner's own rows in the central ledger. Every call reads it there: `Auto`, `PlanDB`, `Check`, `Inspect` and `AdoptLedger`. Without it `Auto` refuses, because the module no longer lists the migrations its rows name, and a migration in the ledger that the code does not list is how a newer release is recognised:

```text
migrate: the database has a migration this code does not know: acme/shop: the ledger records acme/shop/0001_widgets, acme/shop/0002_widgets_sku, acme/shop/0003_orders, acme/shop/0004_widgets_deleted_at, acme/shop/0005_orders_status, which Contribution.Migrations does not list, so a newer release migrated the database; nothing changed for the owner
```

With it, `Auto` adopts the rows first: for each owner with an entry, before it changes anything else for that owner, it turns the rows the entry would adopt into baseline rows, under the ledger's lock in one transaction, and plans the owner again from the adopted ledger. `Result.Adopted` lists each row it adopted, and `Config.Report` gets one `migrate: adopted` line per row. A start that finds nothing to adopt takes no lock and writes nothing for it, so the entry can stay as long as any database may still hold rows it has not adopted; once every database is adopted it costs one read per plan. Each entry must name the owner of a contribution, so a misspelt owner is refused before the database is read rather than adopting nothing.

A module may keep listing some of its migrations in `Contribution.Migrations` for a while: a baseline row counts as applied for a migration of the same name, so `Auto` does not run it again, and its checksum is not compared, since a baseline was verified when it was adopted.

Give the entry `Known`, the migrations the module deleted, with their scripts as they ran, and adoption takes only those:

```go
Legacy: []migrate.LegacyLedger{{Owner: "acme/shop", Known: shop.NumberedMigrations()}}
```

Without `Known`, every migration row of the owner becomes history, so a numbered migration from a release newer than the switch (a rollback of the switch past a numbered release) would be adopted silently instead of being reported. With it, a row `Known` names is adopted once its checksum matches the script's (`ErrChecksumMismatch` otherwise, with nothing of the owner adopted), and any other row is reported as a migration a newer release ran: `Inspect` puts it in `OwnerStatus.Unknown`, and `Auto` changes nothing for the owner and refuses with `ErrUnknownMigration`. `Known` also lets validation check every `DoneBy` and `IsMigration` name before the database is read (step 6). Keep `Known` frozen: the scripts as the old release ran them, not rebuilt with a newer sqlb, though a row already adopted is never checked again.

`migrate.AdoptLedger(ctx, db, config)` is the same adoption alone, for every entry at once in one transaction: for a release job that adopts as a step of its own. A start path that calls `Auto` does not need it.

## Step 5: a status gate before migrating

An application that gates its start on status before it migrates (refuse to start when the database is newer than this release, then migrate) reads `Inspect` before anything has been adopted. Every status call counts the rows `Config.Legacy` would adopt as baseline rows already, and writes nothing: `Inspect`, `PlanDB`, `Check` and `Auto` under `DryRun` judge the owner as `Auto` will once it has adopted, so the gate passes on the database the numbered migrations made, with no count of the old migrations anywhere in the code:

```go
func start(ctx context.Context, db *sql.DB) error {
	statuses, err := migrate.Inspect(ctx, db, config, Contribution())
	if err != nil {
		return err
	}
	for _, st := range statuses {
		if st.Refusal != nil {
			return st.Refusal
		}
		if st.Newer {
			return fmt.Errorf("%s: the database is newer than this release", st.Owner)
		}
	}
	_, err = migrate.Auto(ctx, db, config, Contribution())
	return err
}
```

`OwnerStatus.Adopting` is the adoption's dry run: every row `Auto` would adopt for the owner, with where it comes from (`From`, empty in place). The rows are not in `Pending` or in `PlanDB`'s `Changes`, which hold changes to the schema: an adoption changes only the ledger, so `Check`, the gate for servers that do not migrate, passes on a database whose tables are already what the release declares, adopted or not. The same holds for a data step moved into a statement (step 6): where the old ledger records the migration it came from, `Auto` records the statement without running it, so every status call lists it in `OwnerStatus.Recording`, never in `Pending`, and a gate run before the first start, `StatusOf` and `migrate status --strict` included, passes on the database the last numbered release migrated. `OwnerStatus.Applied` is the ledger as it is, so before adoption it still shows the five rows as migrations. A dry run reports one `migrate: would adopt` line per row. From the embedded command line ([`contrib/migrate/cli`](../contrib/migrate/README.md#the-command-line)), `migrate status` prints the same rows as `adopting:` lines, and `migrate apply` adopts them.

## Step 6: move a data step out of a numbered migration

Deleting the migrations also deletes the data work some of them did. Say the shop had a sixth migration, `0006_prices_in_cents`, which ran `UPDATE widgets SET price = price * 100`. A database still at the fifth migration needs that work after the switch, so it becomes a `Once` statement, which runs after the owner's tables. But every database that already ran the sixth migration has no row for the statement, and a `Once` runs where its row is missing: the prices would be multiplied by 100 a second time. `DoneBy` names the migration that did the work:

```go
var (
	W     = sqlb.Table{Name: "widgets"}
	Price = sqlb.Col[int64](W, "price")
)

func Contribution() migrate.Contribution {
	return migrate.Contribution{
		Owner: "acme/shop", Generation: 2, Tables: []migrate.Table{widgets, orders},
		Statements: []migrate.Statement{
			migrate.Once("prices_in_cents",
				migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(W).Set(sqlb.SetExpr(Price, sqlb.Mul(Price, sqlb.Param[int64](100)))).All())).
				DoneBy("0006_prices_in_cents"),
		},
	}
}
```

On a database whose ledger records `0006_prices_in_cents`, as a migration row or as the baseline row adoption makes of it, in the same start or an earlier one, the statement is not run: its row is recorded with the detail `done by migration "0006_prices_in_cents", recorded without running`, and the prices stay as the migration left them. On a fresh database the ledger records none of the owner's numbered migrations, so the statement runs, on tables created empty. A ledger that records the owner's numbered migrations but not the one named is refused, naming the statement and the name: either the name is misspelt, or the database is older than that migration, which `DoneBy` alone does not support (bring such a database to that migration with the old release first, or use `IsMigration` below). So the switch test of step 2 catches a misspelt name: `Auto` returns `migrate.ErrRefused` instead of running the statement. With `DoneBy` the test expects one applied change, the statement recorded without running:

```go
res, err := migrate.Auto(t.Context(), db, config, Contribution())
if err != nil || len(res.Applied) != 1 || res.Applied[0].Detail != `done by migration "0006_prices_in_cents", recorded without running` {
	t.Fatalf("the switch applied\n%s: %v", res.Applied.Text(), err)
}
```

Before that first start, the status already says so: `Inspect` lists the statement in `OwnerStatus.Recording` with that detail and no script, and not in `Pending`; `PlanDB` is empty and `Check` passes, because recording it writes only a ledger row. The start-up gate of step 5 therefore passes on every database that ran the sixth migration, adopted yet or not.

`DoneBy` may name several migrations, any one of which counts. Validation refuses a name the owner cannot have had: with `Known`, one neither `Known` nor `Contribution.Migrations` lists, so a misspelt name stops the start before any read; without it, one its `Contribution.Migrations` does not list, when `Config.Legacy` names no old ledger of the owner's. `TestDoneBy_*` in `contrib/migrate/enginetest` are this step on Postgres 17 and 18.

**A database older than the migration.** When the statement is that migration's work, as the prices statement is the sixth migration's, say so with `IsMigration` in place of `DoneBy`, and a database still at the fifth migration switches directly:

```go
migrate.Once("prices_in_cents", ...).IsMigration("0006_prices_in_cents")
```

Where the ledger records the sixth migration the statement is recorded without running, as with `DoneBy`. Where it does not, and the database is provably older than it, the statement runs, because the work was never done there; the change's detail is `run once: the work of migration "0006_prices_in_cents", which this database is older than`, and it is pending in every status call (`Inspect`, `PlanDB`, `Check`, `StatusOf`, `migrate status --strict`) until a start ran it, because that database lacks the work. Provably older: with `Known`, the sixth migration is in `Known` and the ledger lacks it; without `Known`, every numbered migration the ledger records sorts before `0006_prices_in_cents` as bytes, so numbered names must sort in the order they ran (zero-padded). A ledger that lacks the name but records a later one is refused, naming the later ones: a misspelt name, or names that do not sort. `TestIsMigration_*` are this on Postgres 17 and 18.

## A ledger table of the module's own

A library that kept its own ledger table, `widgets_migrations` say, has its rows there rather than in the central ledger. `LegacyLedger.Table` names it, and the rows are copied in as baseline rows; the table is only read, so an older release that reads it finds it as it was. A table that is not there adopts nothing, which is a fresh install. Once no older release can start, `ledger drop-source` drops the table, and `ledger split` writes it back from the central ledger if one must run again after all ([After adoption](./migrate/after-adoption.md)).

If the library recorded its rows differently from `Ledger.Apply` (its own owner names, its own checksum algorithm, `applied_at` in another layout), `Translate` turns each row into the one the central ledger records: the contribution's owner, `migrate.Checksum` of the migration's script, and `applied_at` in RFC 3339. It is also where the old checksum is verified against the old script, once, while the old scripts still exist:

```go
translate := func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
	m, ok := oldMigrations[r.Name] // the library's own list, still in its code
	if !ok || oldChecksum(m) != r.Checksum {
		return migrate.LegacyRow{}, fmt.Errorf("%s/%s does not match the script that ran", r.Owner, r.Name)
	}
	at, err := time.Parse(time.DateTime, r.AppliedAt)
	if err != nil {
		return migrate.LegacyRow{}, err
	}
	return migrate.LegacyRow{Owner: "acme/widgets", Name: r.Name, Checksum: migrate.Checksum(m.Script), AppliedAt: at.Format(time.RFC3339)}, nil
}
config := migrate.Config{Dialect: pg.Dialect{}, Legacy: []migrate.LegacyLedger{{Table: "widgets_migrations", Owner: "acme/widgets", Translate: translate}}}
```

A row `Translate` gives another owner is not adopted under this `LegacyLedger`, so a table that holds several owners' rows is adopted with one `LegacyLedger` per owner, the same table and translator in each. An error from `Translate` is a refusal of the owner, as a changed checksum is (below). `Translate` runs on every plan while an entry has rows to adopt, so it must give the same row each time it is handed one.

A library whose tables, and old ledger, live in a schema of their own (a store with a table prefix under a schema, say) names the schema twice: `LegacyLedger.Schema` for the old ledger it copies from, and `LedgerConfig.Schema` for the central ledger, so the role needs `CREATE` on that schema alone and the lock keeps the key every earlier release took:

```go
config := migrate.Config{
	Dialect: pg.Dialect{},
	Ledger:  migrate.LedgerConfig{Schema: "app", Table: "wf_sqlb_migrations", Lock: migrate.LockConfig{Name: "app.wf_migrate"}},
	Legacy:  []migrate.LegacyLedger{{Schema: "app", Table: "wf_migrations", Owner: "acme/wf", Known: wf.NumberedMigrations()}},
}
```

Each baseline row then records `adopted from app.wf_migrations`. `Schema` works on Postgres (a schema) and MySQL (a database) and is refused on SQLite.

The table's rows count as applied in every status call too: a migration the module still lists, and that the table records, is not pending before the adoption, where without the entry it would read as pending and `Auto` would run it a second time.

On a database `Auto` made fresh the table records nothing, and an older release starting there afterwards would run every numbered migration again over the tables `Auto` made. `LegacyLedger.Complete` makes `Auto` write each `Known` migration into the table, as the numbered releases wrote it (`LegacyCompletion.Row`, the inverse of `Translate`, and `Create`, the table as they made it), before the owner's state row, so that release finds them done; in place it writes baseline rows the bridge counts as applied. [Moving a library onto auto mode](migrate/moving-a-library.md#a-numbered-release-started-after-a-fresh-install) shows it.

## What adoption does to the ledger

Everything happens under the ledger's lock, in one transaction, after the ledger table is brought to its current shape, so two processes starting together adopt each row once and a plan never sees half an adoption. `Auto` adopts one owner's entries per transaction, just before it plans that owner's changes; `AdoptLedger` adopts every entry in one.

- **In place** (`Table` empty): each of the owner's migration rows gets the kind `baseline` and the detail `adopted in place`. Its name, checksum, `applied_at`, sequence and generation stay, so the ledger's order is unchanged and anything that reads the original four columns sees the same rows.
- **From a table**: each row is inserted as kind `baseline` with the next sequence number, oldest first, no generation, and the detail `adopted from <table>`. A row the central ledger already holds with the same checksum is skipped; with another checksum the adoption stops with `migrate.ErrChecksumMismatch`, naming both checksums, and nothing at all is recorded.

`Result.Adopted`, `AdoptLedger` and `OwnerStatus.Adopting` give each row as an `AdoptedRow`: owner, name, checksum, when it ran, and `From`, the table it came from, empty in place. After the first `Auto` the example's ledger reads:

| owner | name | kind | generation | detail |
|---|---|---|---|---|
| acme/shop | 0001_widgets | baseline | | adopted in place |
| acme/shop | 0002_widgets_sku | baseline | | adopted in place |
| acme/shop | 0003_orders | baseline | | adopted in place |
| acme/shop | 0004_widgets_deleted_at | baseline | | adopted in place |
| acme/shop | 0005_orders_status | baseline | | adopted in place |
| acme/shop | state/1 | state | 1 | state: 2 tables |

## Rolling deploys, half-adopted ledgers and changed checksums

- **Two releases during a rolling deploy.** The release that still runs `Ledger.Apply` (on the bridge, step 3) counts a baseline row as applied, so it keeps starting whether or not the new release has adopted yet. Two processes of the new release starting together take the ledger's lock in turn: the first adopts, the second judges again under the lock, finds every row there and adopts nothing.
- **A half-adopted ledger.** Rows a legacy ledger gains after an adoption (an old release that recorded one more row in its own table) are counted as baseline by every status call and adopted by the next start, alone; rows already adopted are skipped. `Auto` adopts once per owner per run, so a row that appears while it runs is the next start's.
- **A changed checksum.** A row of a legacy table whose checksum differs from the row the central ledger holds under the same name means the history disagrees with itself. It refuses the owner in every call, with `migrate.ErrChecksumMismatch` naming both checksums: `Inspect` sets that owner's `Refusal` and goes on to the next owner, `PlanDB` and `Check` return it, and `Auto` stops at that owner, every owner before it applied, nothing of that owner adopted or changed. A `Translate` error is the same.

## The release after the switch: a column and its backfill

The first release after the switch often adds a column that existing rows must fill: a slug from the sku, a status from a timestamp. Before the switch that was a numbered migration: `ALTER TABLE` then `UPDATE`. After it, the column is a line in the declaration, and the `UPDATE` cannot be a hand-written migration, because `Contribution.Migrations` run before the definitions: on a fresh database the table, let alone the column, does not exist yet when the migration runs. The backfill is a statement instead, which runs after the owner's tables:

```go
var (
	W    = sqlb.Table{Name: "widgets"}
	SKU  = sqlb.Col[string](W, "sku")
	Slug = sqlb.Col[string](W, "slug") // added to the declaration: ddl.Column(Slug).Nullable()
)

func Contribution() migrate.Contribution {
	return migrate.Contribution{
		Owner: "acme/shop", Generation: 2, Tables: []migrate.Table{widgets, orders},
		Statements: []migrate.Statement{
			migrate.Once("backfill_widget_slugs",
				migrate.Write(sqlb.NewUpdate(pg.Dialect{}).Table(W).Set(sqlb.SetExpr(Slug, SKU)).Where(sqlb.IsNull(Slug)))),
		},
	}
}
```

On the database the five migrations built, the next start adds the column, then runs the `UPDATE`, which fills every widget the older release wrote, and records `statement/backfill_widget_slugs` with the checksum of the text it ran. On a fresh database the start creates the tables, already with the column, then runs the same `UPDATE`, which finds no row and is recorded as done. Every later start finds the row and runs nothing, so a widget written since keeps the slug its writer gave it. The `Generation` is raised because the definitions and the statements changed; `migratetest.Generations` fails the test that forgets it.

The `WHERE` is what makes the statement do work only where rows need it, the same on both databases, so it needs no condition such as "run after this column was added". Work SQL does not say is a `migrate.Step(name, version, fn)`, a Go function run in the change's transaction, once per version. A statement whose text must stay equal to the code, a view or a function, is `migrate.OnChange`, which runs again when its text changes. The [contrib/migrate README](../contrib/migrate/README.md#statements-and-steps) has all three.

`TestStatements_ABackfillAfterTheSwitch` and `TestStatements_AFreshDatabase` in `contrib/migrate/enginetest` are this section on Postgres 17 and 18: the backfill and a Go step after the column on the migrated database, nothing filled on the empty one, and a second start writing nothing on both.

## What the switch leaves to you

What auto mode does not do for a module that switches, each with what to do instead:

- **SQLite and MySQL make every change too.** After the switch `Auto` makes every kind of change on Postgres, on SQLite (most by rebuilding the table) and on MySQL (each by its own statement, a column's by one `MODIFY COLUMN`); the [contrib/migrate README](../contrib/migrate/README.md#on-sqlite-and-mysql-phase-2) says how each engine makes each kind, and what it refuses: on MySQL a column with an attribute no definition models, such as `ON UPDATE CURRENT_TIMESTAMP`, is not restated, and such a change stays a hand-written migration in `Contribution.Migrations`.
- **Renames and drops wait for a release after the switch.** A `Rename` hint and a drop under `Config.AllowDrop` record breaking changes, and the release before the switch, which judges breaking rows (step 3), refuses to start on a database that has one. Where older replicas must keep starting during the deploy, make the switch with the names the database has and nothing dropped, and rename or drop in a later release, once no release from before the switch can start.
- **`DoneBy` needs the migration it names.** A module whose `Once` statement says `DoneBy` switches only from databases whose ledger records that migration, or records none of the owner's (a fresh database); one older than the migration is refused (step 6). Bring every database to the last numbered release first, or, when the statement is that migration's work, mark it `IsMigration` instead, which runs it on an older database.
- **One lock key.** `Config.Ledger.Lock` names one key. Modules that each locked their own ledger under a key of their own cannot all keep their old releases excluded from the new one during the switch: an old release locking another key can apply a migration while `Auto` runs. That is harmless while no old release has a migration the switching release lacks, which holds when the switch comes from the last numbered release; name the key of the module whose old release still migrates.
- **On MySQL a `Once` statement that is not a `Write` must be marked `.Idempotent()`.** MySQL commits DDL implicitly, so such a statement runs outside its change's transaction with its ledger row written after it, and a crash between the two runs it again; validation refuses it unmarked.
- **Raw types on MySQL** are compared only as the catalogue prints them (`int`, `varchar(64)`); a raw spelling the catalogue prints otherwise is reported on every run, not compared, so declare it as the database prints it. On Postgres a raw type is parsed and compared by meaning.
- **Index names near the limit.** An index named up to the engine's limit (63 bytes on Postgres, 64 characters on MySQL), which a module under a long table prefix makes, is adopted and changed like any other: the temporary name a changed index is built under is cut to fit with a hash of the whole name. Before contrib/migrate 0.1.17 validation counted `<name>_sqlb_new` against the limit and refused such a table.

## Tests

`TestStatusBeforeAdoption_AGatedStartSwitches` is step 5 on the same database, on Postgres 17 and 18: the gate refuses without `Config.Legacy`; with it `Inspect` lists the five rows in `Adopting` and nothing unknown or pending, `PlanDB` is empty, `Check` and a dry run pass, and none of them writes to the ledger; the gated start adopts the five rows and writes the table above; the second start writes nothing; and the older release still starts. `TestStatusBeforeAdoption_FromAnotherTable`, on every engine, counts a library's own table as applied while the library still lists its migration, adopts a row the table gains later on its own, and refuses a changed checksum in every call with nothing recorded. `TestStatusBeforeFirstStart_*` are steps 5 and 6 together on SQLite, Postgres 17 and MySQL 8.4, from the central ledger in place and from a ledger table of the module's own read through a `Translate`: on the database the last numbered release migrated, data step included, `Inspect`, `StatusOf`, `PlanDB`, `Check`, a dry run and `migrate status --strict` all say it needs nothing and list the `IsMigration` and `DoneBy` statements as recording, the first start records both without running them, and the answers stay the same after it; on a database older than the data step the statement is pending in each of them, `status --strict` fails, and the first start runs it once.

The milestone this page describes is `TestAdoptLedger_TheConsumerCanSwitch` in `contrib/migrate/enginetest`, run on Postgres 17 and 18: the five migrations through `Ledger.Apply`, `Auto` refusing before adoption, adoption in place, one state row and nothing else, a second start writing nothing, and the older release's `Ledger` with `RefuseUnknown` still starting. `TestAdoptLedger_RenamedIndexesAreRefused` builds the same database with two index names changed and requires the refusal above.
