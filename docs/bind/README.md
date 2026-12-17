# `bind` — results through caller pointers

```go
import "github.com/ubgo/sqlb/bind"
```

One of two result strategies, and the shorter one to write. `Bind(col, &dst)` pairs a column with a destination; the column list and the scan targets come from the same slice, in the same order, so nothing has to be kept in step by hand.

That property is the reason the library exists in this shape. The other strategy is [`scan`](../scan/README.md), which returns values instead. Neither is deprecated.

## Contents

- [Setup](#setup)
- [Binding a column](#binding-a-column)
- [Composing across packages](#composing-across-packages)
- [A column that stores a document](#a-column-that-stores-a-document)
- [Not safe for concurrent use](#not-safe-for-concurrent-use)
- [Why Binding is an interface](#why-binding-is-an-interface)

## Binding a column

```go
var email string
var age int

q, err := stmt.NewSelect(postgres.Dialect{}).
	Columns(bind.Bind(UserEmail, &email), bind.Bind(UserAge, &age)).
	From(Users).
	Where(expr.Eq(UserID, "u1")).
	Build()
```

```
SELECT "u"."email", "u"."age" FROM "app_user" AS "u" WHERE ("u"."id" = $1)
2 targets, in select-list order
```

The compiler rejects a destination whose type is not `*T`: `bind.Bind(UserEmail, &age)` does not compile, because the column is an `Expr[string]` and `age` is an `int`.

Then nothing is passed for the destination at execution time:

```go
err = exec.One(ctx, db, q)
```

Inserting a column in the middle cannot silently shift a scan, because there is no second list to keep in step.

## Setup

Every snippet on this page uses these declarations.

```go
import (
	"context"
	"database/sql"

	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/expr"
)

// A library declares its table and its typed columns, and exports them.
var (
	Users     = expr.Table{Name: "app_user", Alias: "u"}
	UserID    = expr.Col[string](Users, "id")
	UserEmail = expr.Col[string](Users, "email")
	UserAge   = expr.Col[int](Users, "age")
	// A document column: json or jsonb on Postgres, JSON on MySQL, TEXT on
	// SQLite. The pointer makes it nullable.
	UserProfile = expr.Col[*Profile](Users, "profile")
)

// Profile is the document UserProfile stores.
type Profile struct {
	Name   string            `json:"name"`
	Tags   []string          `json:"tags"`
	Labels map[string]string `json:"labels"`
}

// The application declares its own, and never imports the library's schema.
var (
	Invoices  = expr.Table{Name: "invoice", Alias: "i"}
	InvUserID = expr.Col[string](Invoices, "user_id")
	InvTotal  = expr.Col[int](Invoices, "total")
)

// Supplied by the caller in the snippets below.
var (
	ctx = context.Background()
	db  *sql.DB              // any *sql.DB, *sql.Tx, or other exec.DBTX
	d   = postgres.Dialect{} // the engine being rendered for
)

// The destinations the snippets bind into.
var (
	libEmail   string
	appTotal   int
	libProfile *Profile
)
```

## Composing across packages

This is the case the library exists for. Two packages that do not import each other each contribute a group, and one query scans into both:

```go
fromTheLibrary := []stmt.Binding{bind.Bind(UserEmail, &libEmail)}
fromTheApp     := []stmt.Binding{bind.Bind(InvTotal, &appTotal)}

stmt.NewSelect(postgres.Dialect{}).
	Columns(bind.Bindings(fromTheLibrary, fromTheApp)...).
	From(Users).
	Join(/* ... */).
	Build()
```

```
SELECT "u"."email", "i"."total" FROM "app_user" AS "u" INNER JOIN "invoice" AS "i" ON ("u"."id" = "i"."user_id")
```

A library exports a function returning its own `[]stmt.Binding` for a struct it owns; the application concatenates that with its own and never learns the library's column layout.

## A column that stores a document

`bind.JSON` is `Bind` for a column holding JSON: the column's JSON text is decoded into the destination on every row. Write the column with `stmt.SetJSON`, which binds a Go value as its JSON text.

```go
stmt.NewInsert(d).Into(Users).Row(
	stmt.Set(UserID, "u1"),
	stmt.SetJSON(UserProfile, &Profile{Name: "alice", Tags: []string{"admin"}}),
).Build()

q, err := stmt.NewSelect(d).
	Columns(bind.JSON(UserProfile, &libProfile)).
	From(Users).
	Where(expr.Eq(UserID, "u1")).
	Build()
```

```
INSERT INTO "app_user" AS "u" ("id", "profile") VALUES ($1, $2)
[u1 {"name":"alice","tags":["admin"],"labels":null}]
SELECT "u"."profile" FROM "app_user" AS "u" WHERE ("u"."id" = $1)
```

What each half does, and why:

- **Reading.** The target accepts what each engine's driver returns for a JSON column: `[]byte` for Postgres `json` and `jsonb` and for MySQL `JSON`, a string for SQLite, whose JSON is `TEXT`. The rule is the same one `scan.JSON` reads by, so the two strategies accept exactly the same values. Any other value fails the scan naming its type.
- **SQL NULL is the zero value**, here a nil `*Profile`, not an error: that is what a nullable column and a `LEFT JOIN` miss both mean.
- **Each row starts from zero.** The destination is zeroed before the text is decoded, so a row never keeps a field or a map key from the row before it, which `json.Unmarshal` alone would do when `Each` scans every row through the same pointer.
- **Writing.** The value is encoded with `encoding/json` when `SetJSON` (or `expr.JSONParam`) is called and bound as a string parameter. Every engine takes JSON text where a JSON column's value goes, with no cast: Postgres reads it as `json` or `jsonb` by the column's type, MySQL parses it into its JSON type, SQLite stores the text. A string rather than `[]byte`, because MySQL refuses a JSON value from a binary string.
- **A nil pointer writes SQL NULL; a nil map or slice writes the JSON text `null`**, exactly as `json.Marshal` writes it. A pointer is how a nullable column is spelled in this module, so give the column a pointer type when absent should mean NULL. The two stay apart on every engine: only the SQL NULL row matches `IS NULL`.
- A value `encoding/json` cannot encode, a channel, a function, a NaN, fails `Build` with `expr.ErrJSONValue`.

The conformance case `json_document` runs all of this on SQLite, Postgres 17 and 18 (both `jsonb` and `json`) and MySQL 8.4. Comparing a JSON column for equality is not universal (Postgres has no `=` for `json`), so this is for writing and reading a document, not for filtering by one; an engine's JSON operators are in its own package.

## Not safe for concurrent use

The pointer is captured, not the value, and it lives as long as the query does. **A query built this way is NOT SAFE FOR CONCURRENT USE.** Two goroutines executing it write through the same pointers at once, which is a DATA RACE that reads like inert data: no panic, no error, just wrong values.

`One` and `Each` refuse an overlapping execution with `ErrQueryInUse`, but that is detection, not prevention — a struct-literal `Query` has no guard. Build the query where its destination lives, per call. Reusing one sequentially is fine.

Two more consequences worth knowing before they bite:

- `Each` writes **every** row through the same pointer, so a callback keeping a row must copy it.
- A query held in a struct field, cached, or shared between goroutines is the case this strategy cannot serve. Use [`scan`](../scan/README.md).

## Why Binding is an interface

`Binding` is defined by [`stmt`](../stmt/README.md), not here:

```go
type Binding interface {
	SQL(a *Args) string
	Target() any
	ColumnName() string
}
```

The statement layer has to put *something* in `Query.Targets`, but it must not know that the something is a pointer into a caller's variable. The moment it does, the hazard belongs to that layer, and a second result strategy has to fight a statement that already took an opinion.

So `stmt` sees an opaque `Target() any` it cannot dereference, retain, or reason about. That the target is a pointer is this package's decision, made one layer up, which is also why the concurrency warning lives here: this is the layer that captured the memory.
