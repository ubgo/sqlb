# `catalog` — what a live database has

```go
import "github.com/ubgo/sqlb/catalog"
```

Reads the tables a caller names from a live database: their columns with type, nullability, default, identity, generated expression, collation and comment; their primary key, their indexes with key order, predicate and validity, their foreign keys and checks with whether they are validated; the objects that depend on them; their comment and estimated rows; and the extensions the database has. Beside the readers are the comparers that judge a declared default, partial-index predicate or collation against what a catalogue reported, because no two engines print one alike.

It exists so the tools that compare declared tables with a database read that database one way. `contrib/vet` checks a library's tables at boot and `contrib/migrate` will plan the changes that bring a database to its definitions; a contrib module never depends on a sibling, so the readers live here, in the root, and both import them. They moved here from `contrib/vet`, which now reads through this package and keeps no SQL of its own.

## Contents

- [Setup](#setup)
- [Reading the tables you own](#reading-the-tables-you-own)
- [What a snapshot holds](#what-a-snapshot-holds)
- [What each engine reads](#what-each-engine-reads)
- [Reading a whole database](#reading-a-whole-database)
- [Comparing a default](#comparing-a-default)
- [Comparing a partial index's predicate](#comparing-a-partial-indexs-predicate)
- [Comparing a collation](#comparing-a-collation)
- [Comparing types, key orders and references](#comparing-types-key-orders-and-references)
- [Native enums](#native-enums)
- [Who holds a name](#who-holds-a-name)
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

The `catalog.Snapshot` it returns holds `DefaultSchema`, the connection's (`current_schema()` on Postgres, `DATABASE()` on MySQL, `main` on SQLite), `Tables`, one entry per name the database has, keyed by that name, and `Extensions`. A name the database does not have is absent, never an empty table. Two names for one table, `orders` and `public.orders`, are both answered from one read.

Each `catalog.Table` holds `Schema` and `Name` as found, so a bare name reads back qualified, then `Comment`, `EstimatedRows`, `Columns`, `PrimaryKey`, `PrimaryKeyName`, `Indexes`, `EngineIndexes`, `InvalidIndexes`, `UniqueConstraints`, `ForeignKeys`, `Checks`, `NotValid` and `Dependents`. Each `catalog.Column` holds `Name`, `Type`, `ColumnType`, `Nullable`, `Default`, `Comment`, `Identity`, `Generated`, `Collation`, `CollationVisible` and `Unmodelled`.

On a `*sql.Tx` the read sees what that transaction sees, which is what a migration needs when it reads, decides and changes a table in one transaction.

## What a snapshot holds

- **Columns** in the table's own order. `Type` is the engine's spelling, lower-cased: `information_schema.columns.data_type` on Postgres and MySQL, the declared type on SQLite. `ColumnType` is the type with its length, precision and array marker: Postgres's `format_type`, `character varying(20)` or `integer[]` where `Type` is `character varying` or `array`, and MySQL's `column_type`, `varchar(255)` where `Type` is `varchar`; it is empty on SQLite, whose `Type` is the declaration and already carries it.
- **Defaults** as SQL text, `nil` for none. Postgres and SQLite report SQL already; MySQL reports a literal's value unquoted, so it is quoted here (`it's` reads as `'it''s'`), and an expression default (`DEFAULT_GENERATED`) is kept as MySQL prints it. Compare them by meaning, with [`CompareDefault`](#comparing-a-default), never as strings.
- **Nullability**, the engine's. SQLite lets a primary-key column hold NULL unless it is declared NOT NULL, the table is `STRICT` or `WITHOUT ROWID`, or the key is the rowid itself, so a `TEXT PRIMARY KEY` and an `INTEGER PRIMARY KEY DESC` read as nullable. Postgres and MySQL make every key column NOT NULL.
- **The primary key** as its columns in key order, `nil` for none, and on Postgres its constraint's name in `PrimaryKeyName` (`widgets_pkey`), which a table rename keeps and a migrator renames with the table. It is empty on MySQL, whose key is always `PRIMARY`, on SQLite, which names none, and for a table without a key.
- **Indexes** on plain columns, as `schema.Index` values, without the primary key's own. Each carries `Orders` (direction for every key, and the NULLS placement on Postgres, which records one for every key) and a partial index's predicate in `Where` exactly as the engine prints it (SQLite keeps the text it was created with). On Postgres each also carries its access method in `Method` (`btree`), its `INCLUDE` columns in `Include`, which are not key columns and never in `Columns`, and the operator class of every key in `OpClasses`, each a `schema.OpClass` with its `Name` and whether it is the `Default` for the key's type, the one a key that names none has; on MySQL and SQLite the three are empty. A unique index declared `NULLS NOT DISTINCT` (Postgres 15) has `NullsNotDistinct`, read from `pg_index.indnullsnotdistinct` through `to_jsonb`, so an older server reads false rather than failing. A key that compares under a collation of its own, not its column's, has it in `Collations`, one entry per key, empty for a key that compares as its column does, and the whole slice nil when no key has one: Postgres records the collation of every key (`pg_index.indcollation`) and SQLite reports it (`pragma_index_xinfo`'s `coll`), so a key reads as stating one exactly when it differs from its column's, and a key stating its own column's collation reads as stating none, which means the same. `PrimaryKeyCollations` is the primary key's, read from SQLite's key index (`PRIMARY KEY (code COLLATE NOCASE)`); Postgres's `PRIMARY KEY` takes no `COLLATE` and MySQL's key parts none at all (a functional key part's `COLLATE` makes an expression index). A Postgres key collation is `schema.name`, and `VisibleCollations` holds each one the `search_path` finds by its bare name. Compare a declared key with [`KeyCollationDifference`](#comparing-a-collation). An index with an expression key is not among them, because `schema.Index` has no place for one; it is named in `EngineIndexes`, and its keys and the rest of it are in `Settings`. MySQL's index for each foreign key is read like any other.
- **Foreign keys** as `schema.ForeignKey` values with `RefTable` always `schema.table`. On SQLite a key written `REFERENCES t` with no column list names `t`'s primary key, and SQLite reports the referenced column as NULL, so `t`'s key is read to fill `RefColumns`, even when `t` was not named. No pragma of SQLite's reports a foreign key's name, so it is read from the `CREATE TABLE` text in `sqlite_master`, as its checks are; it is empty for a key given none.
- **UNIQUE constraints**, on Postgres and SQLite, as `catalog.UniqueConstraint` values: which of `Indexes` are a constraint's and not a `CREATE UNIQUE INDEX`'s, since the two are dropped, renamed and replaced by different statements. `Name` is the constraint's and `Index` its index's, one name on Postgres. SQLite calls the index `sqlite_autoindex_<table>_<n>` and reports the constraint's name nowhere, so it is read from the `CREATE TABLE` text, with its `ON CONFLICT` action in `Conflict`; it makes one index for several constraints on the same columns, and none for one on the primary key's, whose `Index` is empty. Nil on MySQL, where a `UNIQUE` key and a unique index are one thing.
- **Identity and generated columns.** `Identity` is a `schema.IdentityKind`: a Postgres identity's `ALWAYS` or `BY DEFAULT`, and `BY DEFAULT` for a MySQL `AUTO_INCREMENT`. `Generated` is a `schema.Generated` with the expression as the engine prints it (`(price * 2)` on Postgres, ``(`price` * 2)`` on MySQL, `price * 2` as written on SQLite, which reports it nowhere but in the `CREATE TABLE` text) and whether it is stored. A Postgres identity column reads `NOT NULL` whether or not its definition said so, which is what `schema` describes for one; a generated column has no `Default`.
- **Collations.** `Collation` is the collation the column has, empty for a type that takes none: on Postgres always `schema.name`, a column on the database default included as `pg_catalog.default`; on MySQL the collation's name, which has no schema; on SQLite the name the column's `COLLATE` gives, unquoted, with the built-in `BINARY`, `NOCASE` and `RTRIM` upper-cased, or `catalog.SQLiteDefaultCollation`, `BINARY`, for a column that states none. SQLite keeps a column's collation only in the `CREATE TABLE` text in `sqlite_master` (no pragma reports it), which `ALTER TABLE ... ADD COLUMN` and `RENAME COLUMN` keep current, so it is read from there: the `COLLATE` of each column definition, the last when there are two, as SQLite applies it, never one inside a `CHECK`, a default or a key's column list. `CollationVisible` is whether Postgres finds that collation by its bare name through the connection's `search_path`. `TypeCollation` is, on Postgres, the collation the column's type brings, its `typcollation`: `pg_catalog.default` for `text` and the other built-in collatable types, a domain's own for a domain created with a `COLLATE`, empty for a type that takes none and on MySQL and SQLite. A column of `CREATE DOMAIN widget_code AS text COLLATE "C"` that states no collation has `pg_catalog.C` as both, so it states none. Compare a declared one with [`SameCollation`](#comparing-a-collation).
- **A table's default charset and collation**, on MySQL: `Charset` and `Collation`, from `information_schema.tables.table_collation` and the character set that collation belongs to, what a column that states no collation takes. Empty on Postgres, which has no table-level default. SQLite has none either, but every column that states no collation has `BINARY`, so a SQLite table's `Collation` is `BINARY` and its `Charset` empty; `HasStatedCollation` compares a column's with it on both engines.
- **A type's schema.** `TypeSchema` is, on Postgres, the schema of the column's type when it is not built in (an enum's, a domain's, an extension's), and empty for a `pg_catalog` type and on MySQL and SQLite, whose types have no schema. `ColumnType` prints such a type bare when the search path finds it and qualified otherwise, so the two together say which type it is, and [`CompareType`](#comparing-types-key-orders-and-references) reads both.
- **Unmodelled attributes.** `Unmodelled` is what the catalogue reads of a column that no `schema.Column` field holds, as the engine prints it, empty for none: on MySQL an `ON UPDATE CURRENT_TIMESTAMP`, `INVISIBLE`, a spatial column's SRID, and anything else `EXTRA` says beyond `AUTO_INCREMENT`, an expression default and a generated column, kept rather than listed so an attribute a later server adds is never read as nothing; always empty on Postgres and SQLite. A statement that restates the whole column from its declaration, MySQL's `MODIFY COLUMN`, would drop it, so `contrib/migrate` refuses to write one while the column has any the declaration does not state; `Settings`, below, has each by name.
- **Settings.** `Settings` is everything else the database has of the table and its objects, as [`schema.Setting`](../schema/README.md#settings) values under the names a definition's statement has them under: storage parameters, operator class parameters, what an index over an expression is, how a foreign key is deferred and matched, `NOT ENFORCED`, `NO INHERIT`, a column's storage and compression, exclusion constraints, `UNLOGGED`, partitioning, MySQL's table options, `INVISIBLE`, index comments, prefixes and parsers, SQLite's `STRICT`, `WITHOUT ROWID`, `AUTOINCREMENT`, `ON CONFLICT` and deferred keys. Postgres's are read from its catalogue, a `toast.` parameter under that name; SQLite's from the text in `sqlite_schema`; MySQL's from `SHOW CREATE TABLE`, which needs `SELECT` on the table: without it `Settings` is nil and `SettingsUnread` holds the server's reason, and nothing else of the read is lost. One with `Default` set is what an object that states none has.
- **Comments** on the table and each column, empty for none, and **`EstimatedRows`**, the engine's estimate (`reltuples`, MySQL's `table_rows`), for a message about how long a change may take and never for a decision. It is `-1` where there is none: on SQLite, for a Postgres table never vacuumed or analysed, and for a MySQL view.
- **Engine indexes and invalid indexes.** An index with an expression key is named in `EngineIndexes`, as `schema.EngineIndexRef` values, which is how a declaration's engine index finds it. `InvalidIndexes` names every index Postgres has not finished building, each a `catalog.InvalidIndex` with `Ready` true when writes still maintain it: a failed `CREATE INDEX CONCURRENTLY` leaves one behind under its name, and an index created `ON ONLY` a partitioned table is one until its partitions' indexes are attached. An invalid index is still listed where its shape puts it, because its name is taken.
- **Checks and validation.** `Checks` are `schema.Check` values with the predicate as the engine prints it (`(weight > 0)`). `NotValid` names, in order, every check and foreign key waiting for its validation: one added `NOT VALID` whose `VALIDATE` has not run, so a migration validates it rather than adding it again. A constraint declared `NOT ENFORCED` (Postgres 18) is never in it: Postgres stores one as not validated but refuses to validate it (`cannot validate NOT ENFORCED constraint`, measured on 18.7), so it waits for nothing. `conenforced` exists only from 18, so it is read through the row's JSON, absent and counted as enforced on 17, in one query for both.
- **Dependents**, the objects that use the table or one of its columns, each a `catalog.Dependent` with the `Column` it uses (empty for the table as a whole), its `Kind` (a `catalog.DependentKind`), the `Table` it belongs to as `schema.table` and its `Name`. The kinds are `catalog.DependentView`, `catalog.DependentIndex` (including the index behind a primary key, unique or exclusion constraint), `catalog.DependentCheck` and `catalog.DependentForeignKey`, which is how a foreign key from a table nobody named is seen. Postgres drops an index or check on a dropped column silently and refuses the drop while a view or another table's foreign key uses it, so a migration reads these before it drops anything. A generated column is not listed: Postgres refuses to drop a column one uses, naming it. MySQL has no `pg_depend`, so its dependents are put together: each view over the table from `view_table_usage`, as a dependent of the table as a whole since MySQL names no column a view uses; each foreign key referencing a column of the table; and the table's own indexes (the primary key's under `PRIMARY`, an expression index as the table as a whole), foreign keys, and checks by every column their predicate names between backticks, since MySQL drops a dropped column from an index and a check on it without a word.
- **Extensions**, on Postgres, every installed extension by name as a `catalog.Extension` with its `Schema` and `Version`, whatever tables were named.

Every catalogue read names the rows it means. Postgres 18 keeps each NOT NULL as a `pg_constraint` row of `contype 'n'`, so the foreign-key read says `contype = 'f'`, the check read `contype = 'c'`, and the dependents read lists the constraint kinds it means.

```go
live := snap.Tables["orders"]
for _, ix := range live.InvalidIndexes {
	_ = ix.Name // drop it and build it again; ix.Ready says how far the failed build got
}
for _, dep := range live.Dependents {
	_ = dep.Kind == catalog.DependentView // a view on dep.Column blocks dropping it
}
citext, installed := snap.Extensions["citext"]
_, _ = citext.Schema, installed
```

## What each engine reads

| Read | Postgres | MySQL | SQLite |
|---|---|---|---|
| columns, keys, indexes, foreign keys | yes | yes | yes |
| expression indexes by name | yes | yes | yes |
| identity | yes | yes | phase 2 |
| generated | yes | yes | yes |
| collation | yes | yes | yes, parsed from the `CREATE TABLE` text |
| comments | yes | yes | none to read |
| estimated rows | yes | yes | none to read |
| checks | yes | yes | yes, parsed from the `CREATE TABLE` text |
| index validity, `NOT VALID` | yes | none to read | none to read |
| dependents | yes | phase 2 | phase 2 |
| extensions | yes | none to read | none to read |

The phase 2 reads are not cheap. On SQLite an identity (`AUTOINCREMENT`) exists only in the `CREATE TABLE` text in `sqlite_master`, which would have to be parsed for it. The checks, the collations and the generated expressions are read from that text: every `CHECK` of the element list, named by its `CONSTRAINT` or unnamed, its predicate as written, and every column definition's `COLLATE` and `AS (…)`, quotes, comments and nested parentheses skipped. On MySQL a table's dependents are views (`information_schema.view_table_usage`) and the foreign keys other tables point at it; the first phase of `contrib/migrate` refuses every drop on MySQL, the one change that needs them. A field an engine does not read is its zero value there.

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

- **Postgres** reprints a predicate with parentheses and casts (`x = 'a'` comes back as `(x = 'a'::text)`), so `catalog.PredicatesOn` asks it. In a savepoint of the transaction it is given, it creates a temporary view over the table for each predicate, compares the two definitions `pg_get_viewdef` prints, compares again with the declared one's own printing read a second time when they differ (`col IN ('a', 'b')` on a `varchar` prints one way from the declaration and another from the text the database reports), and rolls back to the savepoint, which also recovers the transaction when Postgres refused a view. So a migration compares on the transaction its change runs in, behind a connection pooler and in a dry run, and the transaction carries on as it was. It must be a transaction: given a pool, the savepoint is refused and the answer is not compared, saying so.
- **SQLite** keeps the text it was created with, so unequal normal forms are different.
- **Anything else**, and `catalog.PredicatesByText` with no database at all, answers not compared, never the same.

Two spellings of one condition the normal form does not join, `a = 1` against `1 = a`, are different definitions on both engines, even if equivalent.

## Comparing a collation

```go
same := catalog.SameCollation(declared.Collation, live) // declared is a schema.Column, live a catalog.Column
```

A declaration and the catalogue spell one collation differently. `pg.ColumnCollate("widgets_ci")` describes `widgets_ci`, the name found through `search_path`, and `pg.ColumnCollation` describes `schema.name`; Postgres always reports `schema.name`. `catalog.SameCollation` compares both in the qualified form: a declared name is live's collation when it equals live's qualified name, or when it equals live's bare name and live's collation is visible, the one Postgres would find by that bare name. So the same name in two schemas is told apart by which one the path finds, and a bare name holding a dot, a libc collation's `en_US.utf8`, is never split. MySQL's and SQLite's collation names have no schema and are compared without case, with MySQL's old `utf8` spelling read as 8.4 reports it: a column declared `COLLATE utf8_bin` reads back `utf8mb3_bin`, measured, and is the same collation. An empty declared collation is always the same: a definition that states none takes the table's or the database's default and is not judged.

```go
has := catalog.CollationIs(declared.Collation, live, table) // live a catalog.Column of table, a catalog.Table
```

```go
same := catalog.SameDeclaredCollation(render.DialectPostgres, "public", a, b) // a and b are schema.Column declarations
```

`SameDeclaredCollation` compares two declarations, where neither side was read: the question a migration asks of two columns a foreign key joins before it changes them together. On Postgres a collation is an identifier, its name case-sensitive and its schema the one `schema.Column.CollationSchema` names, the text never split at a dot; a bare name is resolved as Postgres resolves it, to `pg_catalog`, which the search path searches first, or else the default schema given (the connection's `current_schema()`), so a bare `widgets_ci` is `public.widgets_ci` and a bare `C` is `pg_catalog.C`. A collation the search path finds only in a later schema of it reads as a different one from its qualified spelling, the safe reading, and so does `public.C` beside a bare `C`, which finds `pg_catalog.C`. MySQL's and SQLite's names are compared without case, `utf8` read as `utf8mb3`. Empty equals only empty: on MySQL resolve it to the table's collation first.

`CollationIs` is the question a check of a live database asks of every column, and it does judge an empty declaration: a declared collation is compared by `SameCollation`, and an empty one means the collation a column that states none takes, so the column has it unless `HasStatedCollation` says its collation is one only a definition or a hand change gives. A column made `COLLATE "C"` by hand while its definition states none is not the column the definition describes, though `SameCollation` calls it the same. `contrib/migrate`'s planner and data checks and `contrib/vet`'s `CheckTables` both ask it, so a plan and a vet run read a collation alike.

Three more comparers judge what a declaration leaves unstated or states at the table:

```go
stated := catalog.HasStatedCollation(live, table)           // live a catalog.Column of table, a catalog.Table
declaredKeys, liveKeys := catalog.KeyCollationDifference(ix.Columns, declared.Indexes[0].Collations, ix.Collations, table) // ix a schema.Index of table
sameCharset := catalog.SameCharset(declared.Charset, table)  // declared is a schema.Table
sameDefault := catalog.SameTableCollation(declared.Collation, table)
```

`HasStatedCollation` says whether a column's collation is one only a definition, or a change by hand, gives it: not the one its type brings on Postgres (`TypeCollation`, the database's default for a built-in type and a domain's own `COLLATE` for a column of that domain), not the table's default on MySQL, and never for a column with none. `KeyCollationDifference` compares the collations the keys of a declared index or primary key state with the live ones, by meaning: a key stating none compares as its column does, so a key declared with its column's own collation is the same as a live one stating none, and a bare Postgres name matches the qualified one the search path finds; it returns each differing key as declared and as live (`label COLLATE C` against `label`). `TestCatalog_PostgresReadsDomainAndKeyCollations` (17 and 18) and `TestCatalog_SQLiteReadsKeyCollations` run it on indexes the builders made. `SameCharset` and `SameTableCollation` compare a MySQL table's declared default (`mysql.DefaultCharset`, `mysql.TableCollate`) with the live one without case, and read the old `utf8` as MySQL 8.4 reports it, `utf8mb3` (`utf8_bin` as `utf8mb3_bin`); an empty declared value is always the same. `TestCatalog_MySQLReadsTableCharsetAndCollation` (8.4) and `TestCatalog_PostgresComparesCollationsInOneForm` (17) run them on real tables.

## Comparing types, key orders and references

```go
switch catalog.CompareType(engine, declared, live) { // engine is render.DialectName(d); declared a schema.Column, live a catalog.Column
case catalog.TypeDiffers:
	// the column is not the type its DDL creates
case catalog.TypeSame, catalog.TypeNotCompared:
}
switch catalog.Widening(engine, declared, live) {
case catalog.WidensInPlace: // a longer varchar: only the catalogue changes
case catalog.WidensWithRewrite: // integer to bigint: every row is rewritten
case catalog.NotWidening: // a narrowing or a conversion; values may not fit
}
wantKeys, haveKeys := catalog.OrderDifference(declaredIndex, liveIndex) // nil, nil when nothing differs
sameTable := catalog.SameReference(fk.RefTable, liveFK.RefTable, snap.DefaultSchema)
sameAction := catalog.NormalAction(fk.OnDelete) == liveFK.OnDelete
```

The parts of a declared table that are names and spellings rather than expressions are compared here, so `contrib/vet`, which reports a difference, and `contrib/migrate`, which must tell an object it may adopt from one whose shape differs, give the same answer.

- `CompareType` returns a `TypeVerdict` for a declared type, portable or a raw spelling. It is strict, because the question is whether the column is the type the DDL created: a `timestamp` is not a `timestamptz`, a `json` is not a `jsonb`, a `varchar(20)` is not a `varchar(40)` and an unconstrained `numeric` is not a `numeric(10,2)`. On Postgres the declared spelling and the catalogue's `format_type` (in `Column.ColumnType`, which carries the length, precision and array marker `data_type` leaves out) are parsed against one closed table of built-in types and their aliases, so `int4` is `integer`, `VARCHAR(20)` is `character varying(20)`, `numeric(10)` is `numeric(10,0)` and `int[]` is `integer[]`; a type outside the table, an enum, a domain or an extension's type, is compared as Postgres reads its name: a quoted part as written and an unquoted one folded to lower case, so the `"order_state"` a `pg.Enum` column declares is the `order_state` `format_type` prints; a declared schema must be the type's own, `Column.TypeSchema`, and a name declared without one must be one the search path finds, which is when `format_type` prints it bare; modifiers and an array marker are compared as text. A raw spelling is compared like a portable one, so an `integer` declared over a live `bigint` differs. MySQL compares with `column_type` (where `BOOLEAN` is `tinyint(1)`), and SQLite with the declared type it keeps; on MySQL a raw spelling of one of its built-in types is parsed and compared by meaning (`INTEGER` is `int`, `NUMERIC` is `decimal`, an integer's display width counts only for `tinyint(1)`). `TypeSame` and `TypeDiffers` are the answers; `TypeNotCompared` is a declaration with no type, an engine with no spelling table, or a MySQL raw spelling of a type outside the built-ins (an `ENUM`) that is not the one `column_type` prints, its spaces and the case of anything but a label aside, or one that leaves out modifiers `column_type` fills in (`DECIMAL` for `decimal(10,0)`), and is never a difference.
- `Widening` says whether changing a column from its live type to the declared one keeps every value, as a `TypeWidening`, from a closed table per engine. On SQLite a value is stored by its column's type affinity, which `SQLiteAffinity` gives by SQLite's five rules, so a change between two spellings of one affinity (`integer` to `bigint`, `varchar(20)` to `text`) is `WidensWithRewrite` (SQLite changes a type only by rebuilding the table) and any other is `NotWidening`. On MySQL, against `column_type`: a wider integer of the same signedness or an unsigned one made a wider signed one, a `VARCHAR` or `TEXT` type to a larger type that holds its length at four bytes a character, a larger `BLOB` type, a `DECIMAL` of greater precision and the same scale and `FLOAT` to `DOUBLE` are `WidensWithRewrite`; a longer `VARCHAR` or `VARBINARY` whose length bytes stay the same (both lengths at most 255 bytes at four a character, or both at least 256 characters) is `WidensInPlace`. On Postgres: `WidensInPlace` for a longer `varchar`, `varchar` to `text`, or a `numeric` of greater precision and the same scale or unconstrained, which change only the catalogue; `WidensWithRewrite` for a wider integer (`smallint` or `integer` to a wider one), which rewrites every row; `NotWidening` for anything else, a narrowing, a conversion, an array, a type outside the table or the same type. Each widening is executed on Postgres 17 and 18 and its cost read from the table's file node, which a rewrite moves.
- `OrderDifference` compares an index's key orders when the declaration states them, an unstated direction being ascending and an unstated `NULLS` placement Postgres's default for the direction; the placement is judged only where the catalogue reports one. It returns each differing key as declared and as the database has it (`name DESC NULLS LAST`).
- `SameReference` tells whether a declared foreign key's referenced table, bare or qualified, is the one the catalogue reports as `schema.table`, a bare name meaning the connection's default schema.
- `NormalAction` spells a referential action as the catalogues do, upper case, with an unstated one as `NO ACTION`, so actions compare by equality.

## Native enums

A native Postgres enum is a type, not a table, so it is read by its own call. `Enums` reads the named types, and only those, each `"type"` (the type the search path finds, as an unqualified type in a `CREATE TABLE` is found) or `"schema.type"`, [`Key`](#reading-the-tables-you-own) building one. Each is resolved by `to_regtype` on its quoted spelling and returned as a `catalog.Enum`: its `Schema`, its `Kind` (`catalog.KindEnum`, or the kind of type the name holds instead, `"domain"`, `"composite"`, `"base"`, `"range"`, `"multirange"` or `"pseudo"`) and an enum's `Labels` in the type's own order, `enumsortorder`, which a label added `BEFORE` another takes a fractional place in. A name the database lacks is absent from the result. Any dialect but Postgres's fails with `render.ErrUnsupportedDialect`.

```go
live, err := catalog.Enums(ctx, tx, pg.Dialect{}, []string{"order_state", "billing.invoice_state"})
cmp := catalog.CompareEnumLabels([]string{"draft", "new", "paid"}, live["order_state"].Labels)
for _, a := range cmp.Added {
	_ = a // ALTER TYPE ... ADD VALUE a.Label, AFTER a.After or BEFORE a.Before, or at the end when both are empty
}
_, _ = cmp.Undeclared, cmp.Reordered // what adding labels cannot fix: Postgres neither drops nor moves one
```

`CompareEnumLabels(declared, live)` compares a declaration's labels with a type's, as written, case included, and returns an `EnumComparison`: `Added`, each declared label the type lacks, in declared order, as an `EnumLabel` placed after the declared label before it, or, for the first declared label, before the first label the type has, so adding them in order gives the declared order; `Undeclared`, each label the type has and the declaration lacks; and `Reordered`, true when labels both have are in another order. `contrib/migrate` plans its `ALTER TYPE ... ADD VALUE` from `Added` and refuses the other two, and `contrib/vet`'s `CheckEnums` reports all three, so the two tools cannot disagree. Executed on Postgres 17 and 18 in `contrib/driver-pgx` (`TestCatalog_PostgresReadsEnumsAndTheirColumns`), which also reads `TypeSchema` for a column of an enum in the default schema and in a schema of its own.

## Who holds a name

On Postgres an index's name is not its table's own: the tables, indexes, sequences, views, materialized views, foreign tables and composite types of a schema share one namespace, and on SQLite the tables, indexes and views of a database do, compared without case. `CREATE INDEX IF NOT EXISTS` of a name another table's index holds is then skipped without an error, so a reader of its own tables alone believes it built an index it never did. `Relations` reads who holds each of the names given, in one query on Postgres:

```go
held, err := catalog.Relations(ctx, tx, pg.Dialect{}, []string{"widgets_by_name", "billing.invoices"})
// held["widgets_by_name"] == catalog.Relation{Schema: "public", Name: "widgets_by_name", Kind: catalog.RelationIndex, Table: "orders"}
```

Each name is `"name"`, in the connection's default schema, or `"schema.name"`, as for `Read`. A `catalog.Relation` is the holder's `Schema`, its `Name` as the catalogue has it (on SQLite possibly in another case than asked), its `Kind`, a `RelationKind` (`RelationTable`, a partitioned one included, `RelationIndex`, `RelationView`, `RelationMaterializedView`, `RelationSequence`, `RelationForeignTable`, `RelationCompositeType`, `RelationTOASTTable`) and, for an index, the `Table` it is on. A name nothing holds is absent; a SQLite trigger is not read, since SQLite keeps trigger names apart. MySQL keeps index names per table, so no other table's object can hold one, and `Relations` fails there with `render.ErrUnsupportedDialect`. `contrib/migrate` reads it once per owner's plan and refuses a table, index or rename onto a name another object holds. Executed on Postgres 17 and 18 (`TestCatalog_PostgresRelationsHoldTheSchemasNames`) and SQLite (`TestCatalog_SQLiteRelationsHoldTheDatabasesNames`), each of which also pins the skipped `CREATE INDEX IF NOT EXISTS`.

## Errors

- A dialect with no reader fails `Read`, `Tables` and `Relations` with `render.ErrUnsupportedDialect`, naming the engine; `Relations` refuses MySQL too, whose index names are per table, and `Enums` every engine but Postgres.
- A Postgres relation whose `relkind` this package has no name for fails `Relations`, rather than being read as another kind.
- A Postgres foreign key with a referential action letter this package has no name for fails with `catalog.ErrUnknownAction`, rather than being read as another action.
- A column whose identity or generated kind this package has no name for fails with `catalog.ErrUnknownColumnKind`, rather than being read as an ordinary column.
- Every database error is returned, wrapped: a refused query, a row that fails mid-read, and a `Close` that fails. Nothing reads as an empty table because a query failed.

## Where it sits

`catalog` imports the standard library, `render` (the dialect's name and placeholders), `schema` (the index, key and foreign-key shapes a description already uses) and `exec` (for `DBTX`, which `sqlb.DBTX` aliases). It never imports the root, and never a driver. Its queries are each engine's own catalogue SQL, chosen by the dialect's name; it builds no statement for a caller, so the rule that the core holds only universal SQL, which is about the constructs a caller writes, is not what decides where it lives. The rule that does is that no contrib module depends on a sibling. It stays out of the root facade, as `scan`, `schema` and `ddl` do: its `Table`, `Column`, `Read` and `Key` would collide with, or read as, the query builder's `sqlb.Table` and `sqlb.Col`.

Every field a `Snapshot` holds is placed, per engine, against the engine case that reads it on a real server or the reason none can, by `TestSnapshot_EveryFieldIsRead`, so a new field fails the build until its read is proved.
