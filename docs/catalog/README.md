# `catalog` — what a live database has

```go
import "github.com/ubgo/sqlb/catalog"
```

Reads the tables a caller names from a live database: their columns with type, nullability and default, their primary key, their indexes with key order and predicate, and their foreign keys. Beside the readers are the two comparers that judge a declared default or partial-index predicate against the text a catalogue reprinted, because no two engines print one alike.

It exists so the tools that compare declared tables with a database read that database one way. `contrib/vet` checks a library's tables at boot and `contrib/migrate` will plan the changes that bring a database to its definitions; a contrib module never depends on a sibling, so the readers live here, in the root, and both import them. They moved here from `contrib/vet`, which now reads through this package and keeps no SQL of its own.

## Contents

- [Setup](#setup)
- [Reading the tables you own](#reading-the-tables-you-own)
- [What a snapshot holds](#what-a-snapshot-holds)
- [Reading a whole database](#reading-a-whole-database)
- [Comparing a default](#comparing-a-default)
- [Comparing a partial index's predicate](#comparing-a-partial-indexs-predicate)
- [Errors](#errors)
- [Where it sits](#where-it-sits)

## Setup

Every snippet on this page uses these declarations.

```go
import (
	"context"
	"database/sql"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/postgres"
)

// Supplied by the caller in the snippets below.
var (
	ctx = context.Background()
	db  *sql.DB              // a pool; a *sql.Conn or *sql.Tx works the same
	d   = postgres.Dialect{} // which catalogue to ask
)

// Anything with QueryContext reads: the pool, a pinned connection, or the
// transaction a migration applies its change in.
var q catalog.Querier = db
```

## Reading the tables you own

```go
snap, err := catalog.Read(ctx, q, d, []string{"orders", catalog.Key("shop", "widgets")})
orders, ok := snap.Tables["orders"]          // ok is false when the database lacks it
widgets := snap.Tables["shop.widgets"]        // the key is the name exactly as given
```

`catalog.Read` reads only the names it is given, so a check or a migration that reads its own tables never inspects anybody else's. Each name is `table`, meaning the connection's default schema, or `schema.table`, the first dot separating the two; `catalog.Key(schema, name)` builds one. The engine is chosen by the dialect's name: Postgres, SQLite and MySQL are read, and any other dialect is an error.

The `catalog.Snapshot` it returns holds `DefaultSchema`, the connection's (`current_schema()` on Postgres, `DATABASE()` on MySQL, `main` on SQLite), and `Tables`, one entry per name the database has, keyed by that name. A name the database does not have is absent, never an empty table. Two names for one table, `orders` and `public.orders`, are both answered from one read.

Each `catalog.Table` holds `Schema` and `Name` as found, so a bare name reads back qualified, then `Columns`, `PrimaryKey`, `Indexes` and `ForeignKeys`. Each `catalog.Column` holds `Name`, `Type`, `ColumnType`, `Nullable` and `Default`.

On a `*sql.Tx` the read sees what that transaction sees, which is what a migration needs when it reads, decides and changes a table in one transaction.

## What a snapshot holds

- **Columns** in the table's own order. `Type` is the engine's spelling, lower-cased: `information_schema.columns.data_type` on Postgres and MySQL, the declared type on SQLite. `ColumnType` is MySQL's `column_type`, `varchar(255)` where `Type` is `varchar`, and empty elsewhere.
- **Defaults** as SQL text, `nil` for none. Postgres and SQLite report SQL already; MySQL reports a literal's value unquoted, so it is quoted here (`it's` reads as `'it''s'`), and an expression default (`DEFAULT_GENERATED`) is kept as MySQL prints it. Compare them by meaning, with [`CompareDefault`](#comparing-a-default), never as strings.
- **Nullability**, the engine's. SQLite lets a primary-key column hold NULL unless it is declared NOT NULL, the table is `STRICT` or `WITHOUT ROWID`, or the key is the rowid itself, so a `TEXT PRIMARY KEY` and an `INTEGER PRIMARY KEY DESC` read as nullable. Postgres and MySQL make every key column NOT NULL.
- **The primary key** as its columns in key order, `nil` for none.
- **Indexes** on plain columns, as `schema.Index` values, without the primary key's own. Each carries `Orders` (direction for every key, and the NULLS placement on Postgres, which records one for every key) and a partial index's predicate in `Where` exactly as the engine prints it (SQLite keeps the text it was created with). An `INCLUDE` column is not a key column and is not listed. An index with an expression key is left out, because `schema.Index` has no place for one. MySQL's index for each foreign key is read like any other.
- **Foreign keys** as `schema.ForeignKey` values with `RefTable` always `schema.table`. On SQLite a key written `REFERENCES t` with no column list names `t`'s primary key, and SQLite reports the referenced column as NULL, so `t`'s key is read to fill `RefColumns`, even when `t` was not named. SQLite reports no foreign-key names.

Every catalogue read names the rows it means. Postgres 18 keeps each NOT NULL as a `pg_constraint` row of `contype 'n'`, so the foreign-key read says `contype = 'f'`.

## Reading a whole database

```go
names, err := catalog.Tables(ctx, q, d) // every user table, each as "schema.table"
all, err := catalog.Read(ctx, q, d, names)
```

`catalog.Tables` lists every user table in every user schema. On Postgres and MySQL it is what `information_schema.columns` lists, so it includes views and leaves out a table the connecting role has no privilege on; on SQLite it is every table in `main`. It is for a check that reads a whole database, `contrib/vet`'s catalogue; a migration names its own tables and never calls it.

## Comparing a default

```go
switch catalog.CompareDefault(declared, live.Default) { // declared is a schema.Column
case catalog.DefaultsEqual:
case catalog.DefaultsDiffer:    // a default on one side only, or two literals that differ
case catalog.DefaultsMayDiffer: // an expression the engine reprinted; for a person to look at
}
```

`catalog.CompareDefault` compares a described column's default with the catalogue's by meaning, because each engine prints the same default its own way, all measured: Postgres prints `-5` as `'-5'::integer` and `'active'` as `'active'::text`; MySQL prints `TRUE` as `1` and `2.5` on a `DECIMAL(10,2)` as `2.50`; SQLite returns the text as written. A literal is reduced to its value and compared as one: numbers numerically, booleans as 1 and 0, strings exactly, and two times as instants. A column that stores JSON (the portable JSON type, or a raw `json` or `jsonb`) compares two strings as JSON values, because Postgres reprints a `jsonb` default normalised. An expression is reduced to a normalised spelling, and two that still differ are `catalog.DefaultsMayDiffer`, never `catalog.DefaultsDiffer`, since an engine's reprinting is not a documented format. The result is a `catalog.DefaultVerdict`.

`catalog.HasDefault(text)` says whether a default's text sets a value: the empty text and NULL however wrapped or cast (`NULL::text`) do not.

## Comparing a partial index's predicate

```go
cmp := catalog.PredicatesOn(ctx, tx, d) // tx is a *sql.Tx, or anything that is a sqlb.DBTX
match, why := cmp(table, declared.Where, live.Where)
```

A `catalog.PredicateComparer` takes the table the index is on (a `schema.Table`, of which only `Schema` and `Name` are read), the declared predicate and the live one, and returns a `catalog.PredicateMatch`: `catalog.PredicateSame`, `catalog.PredicateDifferent`, or `catalog.PredicateNotCompared` with the reason.

Both texts are first put in a normal form that only removes what the engines ignore: runs of white space, case outside quotes, quotes an identifier does not need, and parentheses around the whole. Equal normal forms are the same on every engine. When they differ:

- **Postgres** reprints a predicate with parentheses and casts (`x = 'a'` comes back as `(x = 'a'::text)`), so `catalog.PredicatesOn` asks it. In a savepoint of the transaction it is given, it creates a temporary view over the table for each predicate, compares the two definitions `pg_get_viewdef` prints, and rolls back to the savepoint, which also recovers the transaction when Postgres refused a view. So a migration compares on the transaction its change runs in, behind a connection pooler and in a dry run, and the transaction carries on as it was. It must be a transaction: given a pool, the savepoint is refused and the answer is not compared, saying so.
- **SQLite** keeps the text it was created with, so unequal normal forms are different.
- **Anything else**, and `catalog.PredicatesByText` with no database at all, answers not compared, never the same.

Two spellings of one condition the normal form does not join, `a = 1` against `1 = a`, are different definitions on both engines, even if equivalent.

## Errors

- A dialect with no reader fails `Read` and `Tables` with `render.ErrUnsupportedDialect`, naming the engine.
- A Postgres foreign key with a referential action letter this package has no name for fails with `catalog.ErrUnknownAction`, rather than being read as another action.
- Every database error is returned, wrapped: a refused query, a row that fails mid-read, and a `Close` that fails. Nothing reads as an empty table because a query failed.

## Where it sits

`catalog` imports the standard library, `render` (the dialect's name and placeholders), `schema` (the index, key and foreign-key shapes a description already uses) and `exec` (for `DBTX`, which `sqlb.DBTX` aliases). It never imports the root, and never a driver. Its queries are each engine's own catalogue SQL, chosen by the dialect's name; it builds no statement for a caller, so the rule that the core holds only universal SQL, which is about the constructs a caller writes, is not what decides where it lives. The rule that does is that no contrib module depends on a sibling. It stays out of the root facade, as `scan`, `schema` and `ddl` do: its `Table`, `Column`, `Read` and `Key` would collide with, or read as, the query builder's `sqlb.Table` and `sqlb.Col`.

It reads what `contrib/vet` read before it moved, nothing more. Checks, identity, generated columns, collation, index validity and comments come later; the reader that adds collations also owns one known normalisation: `pg.ColumnCollate` with a collation found through `search_path` is described unqualified, and Postgres reports it as `schema.name`.
