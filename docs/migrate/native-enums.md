# Native Postgres enums in auto mode

A column whose values are a closed set has two forms. A `CHECK (state IN (...))`, `ddl.OneOf`, works on every engine and changes in one step. A native Postgres enum, `CREATE TYPE ... AS ENUM`, works only on Postgres; its values take four bytes, sort in the order declared rather than alphabetically, and the type says what the column holds in every tool that reads the schema. `contrib/migrate`'s auto mode keeps either in step with its declaration. This page is the native one: how to declare it, what a run does when a label is added, and what it refuses.

## Contents

- [Declare the type once](#declare-the-type-once)
- [Adding a label](#adding-a-label)
- [Removing or reordering a label](#removing-or-reordering-a-label)
- [Checking at start-up](#checking-at-start-up)
- [Other engines](#other-engines)

## Declare the type once

The type is a `pg.Enum[T]` over a Go string type, so a label is a `T` and a typo is a compile error. The owner hands the run the statement that creates it, `pg.CreateEnum`, in `Contribution.Enums`; a column uses the type with `As`, exactly as in a hand-written `CREATE TABLE`:

```go
type orderState string

const (
	stateDraft orderState = "draft"
	stateNew   orderState = "new"
	statePaid  orderState = "paid"
)

var (
	orders    = sqlb.Table{Name: "orders"}
	orderID   = sqlb.Col[int64](orders, "id")
	state     = sqlb.Col[orderState](orders, "state")
	stateType = pg.Enum[orderState]{Name: "order_state"}
)

func Contribution() migrate.Contribution {
	return migrate.Contribution{
		Owner: "acme/orders", Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres},
		Enums: []migrate.Enum{pg.CreateEnum(stateType, stateDraft, stateNew, statePaid)},
		Tables: []migrate.Table{pg.CreateTable(orders).
			Column(ddl.Column(orderID), ddl.Column(state).As(stateType).Default(stateDraft)).
			Clause(pg.PrimaryKey(orderID))},
	}
}
```

The labels are written once, in the statement a fresh database runs; every comparison reads them back from it (`pg.CreateEnumStatement.Describe`, a `schema.Enum`). On a fresh database the run creates the type, then the table. A type that already exists with the declared labels, made by a numbered migration or by hand, is adopted as it is. A type in a schema of its own is `pg.Enum[orderState]{Schema: "billing", Name: "order_state"}`; the schema must exist, as for a table.

## Adding a label

Add the constant, add it to `CreateEnum` where it belongs in the order, and raise the generation:

```go
Generation: 2,
Enums: []migrate.Enum{pg.CreateEnum(stateType, stateDraft, stateNew, stateHeld, statePaid, stateVoid)},
```

The next run adds each missing label with `ALTER TYPE ... ADD VALUE`, after the declared label before it (`BEFORE` the first label the type already has, for a new first label), so the type ends in the declared order. Each label is its own change, committed before the owner's table changes and statements run. That order matters: Postgres refuses a label in the transaction that added it (`unsafe use of new value`, SQLSTATE 55P04), so a release that adds `void` and sets a column's default to `void`, adds a column defaulting to it, or backfills rows with it in a `migrate.Once` statement, works in one start. Adding a label is additive: an older release still starts on the database, and reports the label it does not know.

## Removing or reordering a label

Postgres can neither drop a label nor move one, so a declaration that removes a label (the last one included) or orders two differently is refused, before anything of the owner runs, with both lists in the message. Either declare the labels as the database has them, or rebuild the type by hand, in one transaction:

```sql
BEGIN;
CREATE TYPE order_state_new AS ENUM ('draft', 'new', 'paid');
ALTER TABLE orders ALTER COLUMN state DROP DEFAULT;
ALTER TABLE orders ALTER COLUMN state TYPE order_state_new USING state::text::order_state_new;
ALTER TABLE orders ALTER COLUMN state SET DEFAULT 'draft';
DROP TYPE order_state;
ALTER TYPE order_state_new RENAME TO order_state;
COMMIT;
```

Do it for every column of the type; the default is dropped and set again because a default of the old type cannot be cast. A row holding the removed label fails the conversion, so update those rows first. The next start finds the type as declared and has nothing to do. The run never drops a type, and never reads one no definition declares.

## Checking at start-up

A service that migrates in a release job and only checks at start-up compares its types with `contrib/vet`'s `CheckEnums`, which reads them through the same `catalog.Enums`:

```go
desc, err := pg.CreateEnum(stateType, stateDraft, stateNew, statePaid).Describe()
if err != nil {
	return err
}
findings, err := vet.CheckEnums(ctx, db, "postgres", []schema.Enum{desc})
```

A missing type, another kind of type under the name, a missing label and another order are errors; a label only the database has is a warning, since a newer release may have added it. `migrate.Check` covers the same ground for a whole contribution.

## Other engines

SQLite and MySQL have no named enum type. `pg.Enum` refuses to spell itself under their dialects, so a `sqlite.CreateTable` or `mysql.CreateTable` with such a column fails at `Build` with `sqlb.ErrUnsupportedDialect`, and a run there refuses a contribution with `Enums` (`migrate.ErrNotInPhase1`). A library that runs on several engines hands each its own contribution: the native enum on Postgres, the same values as a `ddl.OneOf` check elsewhere.

The reference, with every rule and test, is [Native enums in the contrib/migrate guide](../../contrib/migrate/README.md#native-enums).
