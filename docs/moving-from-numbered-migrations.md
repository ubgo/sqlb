# Moving from numbered migrations

A module whose tables were made by numbered migrations, each run once through `migrate.Ledger.Apply` and recorded in a ledger, can stop writing migrations: it declares its tables once, hands them to `contrib/migrate`'s auto mode, and the ledger rows its migrations left become history. This page is that switch, step by step, with the exact calls a module makes. The example is synthetic: a module `acme/shop` that owns `widgets` and `orders` and has five migrations. A real module with sixteen is the same switch.

## Contents

- [Before](#before)
- [After](#after)
- [Step 1: declare the tables the migrations made](#step-1-declare-the-tables-the-migrations-made)
- [Step 2: prove the declaration equals the migrations](#step-2-prove-the-declaration-equals-the-migrations)
- [Step 3: deploy the bridge first](#step-3-deploy-the-bridge-first)
- [Step 4: adopt, then Auto, on every start](#step-4-adopt-then-auto-on-every-start)
- [A ledger table of the module's own](#a-ledger-table-of-the-modules-own)
- [What adoption does to the ledger](#what-adoption-does-to-the-ledger)
- [What the switch does not do yet](#what-the-switch-does-not-do-yet)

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

func start(ctx context.Context, db *sql.DB) error {
	cfg := migrate.Config{Dialect: pg.Dialect{}}
	if _, err := migrate.AdoptLedger(ctx, db, cfg, migrate.LegacyLedger{Owner: "acme/shop"}); err != nil {
		return err
	}
	_, err := migrate.Auto(ctx, db, cfg, Contribution())
	return err
}
```

On the first start `AdoptLedger` turns the five rows into baseline rows and `Auto` finds nothing to change: it records the owner's state and returns. Every later start adopts nothing and applies nothing. The next change to the schema is a change to the declaration and a raised `Generation`, and `Auto` makes it.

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

Renaming an index is not a change this release makes yet, so declare the name the database has.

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

	cfg := migrate.Config{Dialect: pg.Dialect{}}
	if _, err := migrate.AdoptLedger(t.Context(), db, cfg, migrate.LegacyLedger{Owner: "acme/shop"}); err != nil {
		t.Fatal(err)
	}
	res, err := migrate.Auto(t.Context(), db, cfg, Contribution())
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("the switch applied\n%sand found %v: %v", res.Applied.Text(), res.Findings, err)
	}
}
```

Keep the old migrations in the test file, not in the module: the test is the record of what deployed databases hold. A difference is refused with the object and both shapes named, a default here:

```text
table "widgets" column "price": adopting it, the database's differs: default: live 0, declared 1; declare it as the database has it, or change the database first
```

## Step 3: deploy the bridge first

During a rolling deploy the release that still runs `Ledger.Apply` starts beside the one that runs `Auto`, and reads rows `Auto` wrote: a state row, and later change rows. A `Ledger` from a `contrib/migrate` release before the ledger's row kinds reads every row as a migration, so with `RefuseUnknown` it refuses to start on the first state row. Release the module once on a `contrib/migrate` that has the row kinds, still calling `Ledger.Apply`, before the release that switches: that `Ledger` judges only migration rows and breaking changes, and a baseline row is neither, so it keeps starting.

Both releases must also take the same lock. `Config.Ledger.Lock.Name` defaults to the ledger table's name, which is the key `EngineLock` was given in the example; a module that locked its ledger under another key sets that key:

```go
cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: migrate.LedgerConfig{Lock: migrate.LockConfig{Name: "acme/shop"}}}
```

## Step 4: adopt, then Auto, on every start

`AdoptLedger` runs before `Auto` on every start: on the first it converts the rows, on every later one it finds nothing and returns an empty list. Without it `Auto` refuses, because the module no longer lists the migrations its rows name, and a migration in the ledger that the code does not list is how a newer release is recognised:

```text
migrate: the database has a migration this code does not know: acme/shop: the ledger records acme/shop/0001_widgets, acme/shop/0002_widgets_sku, acme/shop/0003_orders, acme/shop/0004_widgets_deleted_at, acme/shop/0005_orders_status, which Contribution.Migrations does not list, so a newer release migrated the database; nothing changed for the owner
```

A module may keep listing some of its migrations in `Contribution.Migrations` for a while: a baseline row counts as applied for a migration of the same name, so `Auto` does not run it again, and its checksum is not compared, since a baseline was verified when it was adopted.

## A ledger table of the module's own

A library that kept its own ledger table, `widgets_migrations` say, has its rows there rather than in the central ledger. `LegacyLedger.Table` names it, and the rows are copied in as baseline rows; the table is only read, so an older release that reads it finds it as it was. A table that is not there adopts nothing, which is a fresh install.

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
_, err := migrate.AdoptLedger(ctx, db, cfg, migrate.LegacyLedger{Table: "widgets_migrations", Owner: "acme/widgets", Translate: translate})
```

A row `Translate` gives another owner is not adopted under this `LegacyLedger`, so a table that holds several owners' rows is adopted with one `LegacyLedger` per owner, the same table and translator in each. An error from `Translate` stops the adoption, and nothing is recorded.

## What adoption does to the ledger

Everything happens under the ledger's lock, in one transaction, after the ledger table is brought to its current shape, so two processes starting together adopt each row once and `Auto` never sees half an adoption.

- **In place** (`Table` empty): each of the owner's migration rows gets the kind `baseline` and the detail `adopted in place`. Its name, checksum, `applied_at`, sequence and generation stay, so the ledger's order is unchanged and anything that reads the original four columns sees the same rows.
- **From a table**: each row is inserted as kind `baseline` with the next sequence number, oldest first, no generation, and the detail `adopted from <table>`. A row the central ledger already holds with the same checksum is skipped; with another checksum the adoption stops with `migrate.ErrChecksumMismatch`, naming both checksums, and nothing at all is recorded.

`AdoptLedger` returns each row it recorded as an `AdoptedRow`: owner, name, checksum, when it ran, and `From`, the table it came from, empty in place. After the first `Auto` the example's ledger reads:

| owner | name | kind | generation | detail |
|---|---|---|---|---|
| acme/shop | 0001_widgets | baseline | | adopted in place |
| acme/shop | 0002_widgets_sku | baseline | | adopted in place |
| acme/shop | 0003_orders | baseline | | adopted in place |
| acme/shop | 0004_widgets_deleted_at | baseline | | adopted in place |
| acme/shop | 0005_orders_status | baseline | | adopted in place |
| acme/shop | state/1 | state | 1 | state: 2 tables |

## What the switch does not do yet

- **Renames.** A declaration whose index or constraint names differ from the database's is refused; declare the live names.
- **Raw types are not compared.** A column declared with `ddl.RawType` (a `varchar(64)`, a `numeric(12,2)`) is not checked against the live type, so a declaration that spells it differently from the database passes. Columns with a portable type are compared strictly.
- **Only additions and index changes are made.** After the switch `Auto` creates tables and adds columns, and on Postgres adds, rebuilds and replaces indexes; every other difference is refused with what to do. The [contrib/migrate README](../contrib/migrate/README.md#auto-mode) lists what it changes and what it refuses.

The milestone this page describes is `TestAdoptLedger_TheConsumerCanSwitch` in `contrib/migrate/enginetest`, run on Postgres 17 and 18: the five migrations through `Ledger.Apply`, `Auto` refusing before adoption, adoption in place, one state row and nothing else, a second start writing nothing, and the older release's `Ledger` with `RefuseUnknown` still starting. `TestAdoptLedger_RenamedIndexesAreRefused` builds the same database with two index names changed and requires the refusal above.
