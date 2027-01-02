# Versioned mode: every change reviewed as a file

Auto mode (`migrate.Auto`) reads the live database at start-up and applies what the definitions need. Versioned mode writes the same plan down first: a generated Go file per change set, reviewed in a pull request like any other code, checked in CI, and applied by a release job exactly as written. Use it when every change must be reviewed before production, when the production database is not reachable from the build, or when a DBA applies changes. It is the application's choice; a library never ships migration files, only its contribution.

- [How it works](#how-it-works)
- [Setup](#setup)
- [The workflow](#the-workflow)
- [The file](#the-file)
- [What Up writes in the ledger](#what-up-writes-in-the-ledger)
- [Two branches, one directory](#two-branches-one-directory)
- [Moving between the modes](#moving-between-the-modes)
- [A library's hand-written migrations](#a-librarys-hand-written-migrations)
- [The Go API](#the-go-api)
- [Reference](#reference)
- [What versioned mode does not know](#what-versioned-mode-does-not-know)
- [Repairing a drifted SQLite collation](#repairing-a-drifted-sqlite-collation)

## How it works

There is one planner. `migrate.Diff` folds the directory, in memory and with no database, to the state its files reach, and plans every contribution against it with the same code `Auto` plans against a live catalogue. The result is the next file: each change, hand-written migration, statement, Go step and extension `Auto` would apply to a database at that state, in the order `Auto` runs them, each with its SQL rendered now for the application's engine.

Each owner's last operation in a file is its **state**: the canonical encoding of its definitions that `Auto` writes into its state row. Folding reads those state operations back into tables, so the fold is exactly what the planner said the changes lead to. `migrate.Up` then writes exactly the rows `Auto` writes, which is why switching modes needs nothing but a different call.

A directory is for one engine and one application: `migrations/<UTC yyyymmddhhmmss>_<name>.go`, a generated `index.go` listing every file in version order, and `migrations.sum`.

## Setup

The definitions are the application's Go code, so the command line is the application's own binary (see [the command line](../../contrib/migrate/README.md#the-command-line)). Versioned mode adds one field: the compiled directory, the `Directory` variable the generated `index.go` declares. On the first `diff` the directory does not exist yet; start with an empty `migrate.Directory` and switch to the generated one once it is there.

```go
import (
	"context"
	"database/sql"
	"os"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/pg"
)

var (
	contributions []migrate.Contribution
	config        = migrate.Config{Dialect: pg.Dialect{}}
	// directory is migrations.Directory once the first diff wrote it.
	directory = migrate.Directory{}
)

func main() {
	os.Exit(cli.Main(context.Background(), os.Args[1:], cli.Config{
		Open:          func(url string) (*sql.DB, error) { return sql.Open("pgx", url) },
		Contributions: contributions,
		Migrate:       config,
		Migrations:    &directory,
		MigrationsDir: "migrations",
	}))
}
```

## The workflow

```text
$ go run ./cmd/migrate diff widgets_color
wrote migrations/20261209143010_widgets_color.go (2 operations); build the binary again before the next command
acme/widgets generation 2
  table "widgets" column "color": add column, nullable
    ALTER TABLE "widgets" ADD COLUMN "color" text
```

1. **Change a definition** and raise the owner's generation, as in auto mode.
2. **`migrate diff <name>`** writes the next file, `index.go` and `migrations.sum`. A file with nothing to write is not written. The binary must be built again before the next command, because the directory is compiled into it; `diff`, `check` and `rebase` refuse a binary whose directory does not match `migrations.sum` on disk.
3. **Review** the file in the pull request: it holds the SQL that will run.
4. **`migrate check`** in CI, with no database. It fails when `migrations.sum` does not match the compiled files (a stale build, an edited file, a merge that kept both sides), when the directory is out of order or for another engine, when an operation names a Go step no contribution registers, when the definitions need something no file holds (exit 1: run `diff`), and when the newest file is not what `diff` writes now from the same definitions (exit 1: a sqlb upgrade renders it differently, or it was edited). Only the newest file is rendered again: every older one passed this gate when it was the newest, and SQL every database already ran must not fail CI for ever. Beside it, **`migrate lint --files`** lints the newest file against sqlb's safety codes, with no database either ([Lint](lint.md#versioned-files)).
5. **`migrate up`** in the release job applies the pending files in version order, each operation in its own transaction with its ledger row, under the migration lock. With the contributions given (the command line always gives them) it then plans them against the database as `Auto` would, and fails with exit 1 when that plan is not empty.

| Command | What | Exit codes |
|---|---|---|
| `diff NAME [--baseline] [--dir DIR]` | write the next file, `index.go` and `migrations.sum` | 0 written or nothing to write, 2 refused |
| `check [--dir DIR]` | the CI gate, no database | 0 ok, 1 pending or renders differently, 2 the directory or sum is wrong |
| `up [--baseline VERSION] [--allow-out-of-order]` | apply the pending files | 0 done, 1 the database is not what the definitions declare once every file ran, 2 refused, 3 locked, 4 a database error |
| `rebase VERSION [--dir DIR]` | write that file again after every other file, under a new version | 0 written, 2 refused |
| `lint --files [--file VERSION] [--stale-hints]` | the newest file (or each named) against the safety codes, and rename hints no longer needed | 0 nothing not ignored, 1 a code not ignored |

## The file

```go
// Code generated by sqlb migrate diff; DO NOT EDIT.

package migrations

import (
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
)

// m20261209143010 is the migration file 20261209143010_widgets_color.
var m20261209143010 = migrate.File{
	Version: "20261209143010",
	Name:    "widgets_color",
	Engine:  migrate.EnginePostgres,
	Ops: []migrate.Op{
		{
			Owner:      "acme/widgets",
			Row:        migrate.RowChange,
			Kind:       migrate.ChangeAddColumn,
			Object:     `table "widgets" column "color"`,
			Table:      `"widgets"`,
			Effect:     migrate.EffectAdditive,
			Generation: 2,
			Detail:     "add column, nullable",
			SQL: ddl.Script{
				{
					SQL:           `ALTER TABLE "widgets" ADD COLUMN "color" text`,
					Transactional: true,
				},
			},
		},
		{
			Owner:      "acme/widgets",
			Row:        migrate.RowState,
			Generation: 2,
			State:      "sqlb-def 1\n...",
		},
	},
}
```

An `Op` is one ledger row a run would write, with everything `Up` needs to apply it: the statements with the flags the runner honours (`Transactional`, `OutsideTransaction`, `SkipIf`, `MustReturnNoRows`), the data checks that run first (`[]migrate.DataCheck`: duplicate keys before a unique index, orphan rows before a foreign key, rows a check refuses, NULLs before `SET NOT NULL`, values that do not convert before a type change, what references a SQLite table before it is dropped, a column changed outside the files before a statement restates it), and for a SQLite table rebuild the rebuild's own data (`migrate.Rebuild`). A Go step is stored as its owner, name and version; `Up` runs the function the contribution registers under them. Nothing is rendered at apply time, so a sqlb upgrade between review and deploy cannot change what runs.

`migrations.sum` is a total line, then each file's name and hash, `h1:` and SHA-256 over every field of the compiled `File` (`File.Hash`, `Directory.Sum`):

```text
h1:0b1c...
20261209110000_initial.go h1:9e3f...
20261209143010_widgets_color.go h1:51aa...
```

## What Up writes in the ledger

Every operation writes the row `Auto` writes for the same change: `change/<seq>`, `state/<seq>`, the migration's own name, `statement/<name>`, `step/<name>/<version>`, `extension/<name>`. Each file also has one row of kind `file` under the owner `app`, named `file/<version>`, its checksum the file's hash, its detail `file "<version>_<name>": <k> of <n> operations`. It is written in the transaction of the file's first operation and updated in each later one's, so a run stopped in the middle of a file (a data check refusing, a lock timeout, a crash) resumes after the last operation it counts. Before the first operation it runs, `Up` asks what may refuse every operation of every pending file, its data checks, a missing `Config.Direct`, a row recorded with another checksum, a step no contribution registers, and one that refuses ends it with nothing applied and no file row written. A check over what an earlier pending operation makes, renames, converts or rebuilds, or of rows a migration, a statement or a step before it may write, is asked in its turn ([Asked before the first change](../../contrib/migrate/README.md#the-transaction-model)). A file row is neither a migration row nor a breaking change row, so a release from before versioned mode never judges it.

**A file `Auto` finished.** When an operation fails and a start by `Auto`, not a second `up`, does what is left of the release, the ledger holds the rows of the file's last operations before the file's row counts them. The next `up` counts such an operation and runs nothing: a hand-written migration, a statement or a step whose row is there with the same checksum (with another it is `ErrChecksumMismatch`), a state newer than the file's row, and every change that led to that state. An operation `Auto` did not record runs as written.

`Up` refuses:

- **`ErrChecksumMismatch`**: a recorded file whose hash differs from the compiled one. A file is never edited once applied.
- **`ErrNewerDatabase`**: the ledger records a file the directory does not have.
- **`ErrOutOfOrder`**: a pending file older than the newest applied one, unless `--allow-out-of-order` (`UpOptions.AllowOutOfOrder`). Rebase it instead.
- **`ErrNotClean`**: a first `up` (no file recorded) on a database that already holds a table the files create, unless the first file is a baseline the database already reached (below). `--baseline VERSION` (`UpOptions.Baseline`) records every file up to that version, every row written and no SQL run, on a database made by hand or by another tool whose tables are already what those files make.

On MySQL a DDL statement commits on its own, before its row, as in auto mode; a crash between the two runs that operation again on resume, which fails loudly (a duplicate column) rather than doing something else.

## Two branches, one directory

Two branches that each add a file change the total line of `migrations.sum`, so git stops their merge there. After the merge, resolve `index.go` to list both files, build, and run `migrate rebase <version>` on the branch's file: it removes it, folds every other file (the target branch's), plans the definitions again and writes the result under a new version after every file, with the same name, rewriting `index.go` and the sum. When the other files already hold everything it made, the file is removed. Rebase a file only while no database has applied it; a database that did sees a file it does not have (`ErrNewerDatabase`).

When the two branches changed different owners, the merged directory already folds to both, `check` passes without a rebase, and a database that applied one branch's file applies the other with `--allow-out-of-order`.

## Moving between the modes

**Auto to versioned.** Run `migrate diff initial --baseline` on an empty directory. It writes the whole current state as one file marked `Baseline`. `up` records that file without running it on every database whose ledger already holds the states it reaches (each one `Auto` brought to this release), runs it on a database without its tables (a new environment), and refuses any other database with `ErrNotClean`. Adopt old ledgers with `Auto` or `migrate.AdoptLedger` before the switch: versioned mode refuses `Config.Legacy`.

**Versioned to auto.** Call `migrate.Auto` instead of `migrate.Up`. The file rows stay as history; every other row is what `Auto` reads.

## A library's hand-written migrations

A library moving off numbered migrations may still list `Contribution.Migrations`. `diff` copies every one the folded rows lack into the application's next file, with its owner, name and checksum, so its row matches the one `Auto` writes. What such a migration makes cannot be known without running it, so `diff` takes it to make the owner's definitions, which is the premise of a library's move. `up` checks it once every file has run: if the migration made other tables than the definitions declare, `up` fails with exit 1 and names the difference. Run `migrate apply` once to make it, then `diff`.

A migration that makes none of the definitions' tables says so with `Migration.OnlyDrops`, and `diff` then plans the rest of the owner's release beside it: a column added in the release that drops a foreign key by hand, or the tables of a first release whose migration makes a schema or a type. It names the constraints the script drops, or none when it touches no table of theirs:

```go
c.Migrations = []migrate.Migration{
	migrate.Migration{Name: "0004_drop_boss_fk", Script: dropBossFK}.OnlyDrops(ddl.TableConstraint{Table: members, Name: "members_boss_id_fkey"}),
}
```

When an owner has several migrations the files lack, each must say it. The file keeps the word in the operation's `LeavesTables` and `Drops`. `Auto` reads the database once the migration ran, so for it the word changes nothing. Tests: `TestReleases_AMigrationThatOnlyDrops`, `TestReleases_AMigrationThatTouchesNoTable`.

## The Go API

```go
func Diff(ctx context.Context, cfg Config, dir Directory, opt DiffOptions, cs ...Contribution) (File, error)
func CheckFiles(ctx context.Context, cfg Config, dir Directory, sum []byte, cs ...Contribution) error
func Up(ctx context.Context, db *sql.DB, cfg Config, dir Directory, opt UpOptions, cs ...Contribution) (UpResult, error)
func Rebase(ctx context.Context, cfg Config, dir Directory, version string, opt DiffOptions, cs ...Contribution) (File, error)
func Fold(dir Directory) (State, error)

func GenerateFile(f File, pkg string) ([]byte, error)
func GenerateIndex(dir Directory, pkg string) ([]byte, error)
func (f File) Hash() string
func (dir Directory) Sum() []byte
```

`migrate.Diff` reads no database; a file with no operations means the directory holds every change. `migrate.DiffOptions` takes the file's `Name`, its time `Now` (moved to one second after the newest file when it is not later) and `Baseline`. `migrate.Up` takes `migrate.UpOptions` and returns `migrate.UpResult`: the files `Applied` and `Recorded`, the `Changes` it applied, and, under `Config.DryRun`, the files `Pending`.

The engine tests climb six generations (a column added, an index and a check added, a column renamed, an index and a column dropped, a statement and a Go step) on SQLite, Postgres 17, Postgres 18 and MySQL 8.4, once with `Auto` and once with a file per generation and `Up`, and require the same columns, the same ledger rows (file rows aside) and nothing left for `Auto` after every step (`TestVersioned_UpIsAuto`); out-of-order and an edited file (`TestVersioned_OutOfOrder`), two branches merged and rebased (`TestVersioned_TwoBranchesMerge`), the baseline, `ErrNotClean` and `--baseline` (`TestVersioned_BaselineAndNotClean`), an interrupted file resumed (`TestVersioned_ResumesAfterAFailedOperation`), a library's migration copied (`TestVersioned_CopiesALibrarysMigrations`) and the command line (`TestCLI_UpOnEveryEngine`). `enginetest/versioneddir` is a generated directory the module compiles, held byte for byte to what `diff` writes.

## Reference

**`migrate.File`**: `Version`, `Name`, `Engine`, `Baseline`, `Ops`. **`migrate.Directory`**: `Engine` and `Files`, in version order. A `migrate.Op` mirrors the change it records: `Owner`, `Row` (`RowChange`, `RowMigration`, `RowStatement`, `RowStep`, `RowExtension`, `RowState`), `Kind` (a `ChangeKind`), `Object`, `Table`, `Effect`, `Generation`, `Detail`, `Rewrites`, `Name`, `LeavesTables` and `Drops` (a hand-written migration that said `OnlyDrops`, and the constraints it drops, by path), `Version`, `Replaces` (a row updated rather than inserted: an `OnChange` statement run again, an extension created again), `DoneBy` and `Text` (a `Once` statement a hand-written migration already did, recorded over its text without running), `Rows` (the operation only writes rows, so MySQL runs it in one transaction with its row), `CheckViews` (a SQLite drop after which every view must still prepare), `SQL`, `Checks`, `Rebuild` and `State`. `migrate.RowFile` is the kind of a file's own ledger row.

**`migrate.Rebuild`**: a SQLite rebuild's `Table`, the `DeclaredIndexes` it builds from the declaration (every other index of the table is saved and created again), the columns it `Loses` on purpose, the retired foreign keys it `Drops` beside the operation's own object, by path, and the `[]migrate.RebuildColumn` it `Adds` (`Name`, `Definition`, `Default`), which the data checks need in place before they read the rows.

**`migrate.DataCheck`** is one check a change runs before its statements, as data, of a closed `migrate.CheckKind`:

| Kind | Refuses while | Fields read | Error |
|---|---|---|---|
| `CheckDuplicates` | two rows hold one key of a unique index, each key compared under the collation it states of its own (`Collations`), else its column's; rows with a `NULL` in the key are left out unless `NullsNotDistinct`, a Postgres key declared `NULLS NOT DISTINCT` | `Table`, `Name`, `Columns`, `Collations`, `Where`, `NullsNotDistinct` | `ErrDuplicateKeys` |
| `CheckOrphans` | a row references nothing | `Table`, `Name`, `Columns`, `RefTable`, `RefColumns` | `ErrOrphanRows` |
| `CheckViolations` | a row breaks a check | `Table`, `Name`, `Expr`, `Key` | `ErrCheckViolated` |
| `CheckNulls` | the column holds a NULL, before `SET NOT NULL` | `Table`, `Column`, `Key` | `ErrColumnHoldsNull` |
| `CheckConvertsPostgres` | a value is not valid input for the new type (`pg_input_is_valid`) | `Table`, `Column`, `Spelling` | `ErrValueDoesNotConvert` |
| `CheckConvertsMySQL` | a value does not fit the new type, copied into a temporary column | `Table`, `Column`, `Spelling` | `ErrValueDoesNotConvert` |
| `CheckConvertsSQLite` | a value does not survive a round trip through the new `Affinity` | `Table`, `Column`, `Affinity`, `Spelling` | `ErrValueDoesNotConvert` |
| `CheckNotReferenced` | another table's foreign key references a table being dropped | `Table` | `ErrDropReferenced` |
| `CheckCollation` | the column's collation is not the one the statement that restates it gives it (MySQL `MODIFY COLUMN`, Postgres `SET DATA TYPE`): `Collation`, or when that is empty the one a column stating none takes | `Table` (as `catalog.Read` names it), `Column`, `Collation` | `ErrColumnDrifted` |
| `CheckUnmodelled` | the MySQL column has a setting (`ON UPDATE CURRENT_TIMESTAMP`, `INVISIBLE`, an SRID) the statement does not state and `MODIFY COLUMN` would drop; `Settings` names the ones the statement states or takes away on purpose | `Table`, `Column`, `Settings` | `ErrColumnDrifted` |
| `CheckCollationChange` | a collation change's column has neither the collation it changes from (`From`) nor the one it changes to (`Collation`), either empty for the one a column stating none takes; having `Collation` already makes a change of kind `ChangeAlterCollation` record its row and run nothing | `Table`, `Column`, `From`, `Collation` | `ErrColumnDrifted` |
| `CheckCollationDuplicates` | two rows hold keys of the primary key (`Key` set) or a unique index (`Name`) that the new `Collation` makes one: `'Alice'` and `'alice'` under a case-insensitive collation; a key whose part for the column states a collation of its own keeps its uniqueness and is not checked, and the key's other parts are compared under the collations they state (`Collations`); a `NULL` counts as a value under `NullsNotDistinct` | `Table`, `Name`, `Columns`, `Collations`, `Where`, `Key`, `Column`, `Collation`, `NullsNotDistinct` | `ErrDuplicateKeys`, naming both values |
| `CheckCollationOrphans` | a row of a foreign key's table (`Table`, the key `Name`, its `Columns`) would reference nothing in `RefTable` (`RefColumns`) once the referenced columns in `Key` compare under the new `Collation`: `'ALICE'` referencing `'alice'` when the collation becomes byte-exact; no engine checks a key's rows again when a collation changes | `Table`, `Name`, `Columns`, `RefTable`, `RefColumns`, `Key`, `Collation` | `ErrOrphanRows`, naming the row |

A check of no kind refuses its change with `ErrUnknownDataCheck` rather than letting it run unchecked.

**`migrate.State`** is what `Fold` reads: `Files`, the number folded, and `Owners`, each a `migrate.FoldedOwner` with its `Owner`, `Generation`, the `Tables` it declares, the tables it `Extends` (only its columns and indexes) and its state's `Encoding`.

The fold holds each table once with every object of it, whoever declares it. A column, index or constraint another owner takes over, renames, retires or drops is that one object, so the owner of a table may retire a column an extension no longer in the run had added, and give one of its own to an extension, by files as by `Auto`. An object its owner stopped declaring without retiring it counts as there when a contribution of the run says anything about it.

**Errors**: `ErrOutOfOrder`, `ErrNotClean` and `ErrChecksumMismatch` from `Up`; `ErrColumnDrifted` from a change whose column was changed outside the files; `ErrBadDirectory` for a directory that is not as `Diff` writes one (a version or name of the wrong shape, files out of order or of another engine, a file with no operations, a state operation that does not read back, a sum that does not match); `ErrRendersDifferently` from `CheckFiles`; `ErrPending` from `CheckFiles` and from `Up`'s final check.

## What versioned mode does not know

`diff` reads no database, so four things `Auto` measures are not measured:

- **Whether a Postgres column's default rewrites the table.** `Auto` probes it; `diff` marks every column added with a default as rewriting the table, "not measured". A plan says more than it must, never less.
- **A table's row estimate**, which a drop's detail names in auto mode; a file's says it was planned without the database.
- **What a hand-written migration makes**, taken to be the owner's definitions and checked by `up` afterwards, unless the migration says `OnlyDrops`.
- **A column changed outside the files.** A MySQL `MODIFY COLUMN` and a Postgres `SET DATA TYPE` restate a column and give it the collation they state, or the default one (the table's on MySQL, the database's on Postgres) when they state none, and `MODIFY COLUMN` drops what the statement leaves out. `Auto` reads the column first: it keeps a collation the definition does not state by stating it, and refuses a declared collation that differs or an attribute it would drop. A file cannot state what it never read, so the change carries `CheckCollation` (and on MySQL `CheckUnmodelled`), which reads the column through `catalog` in the change's own transaction and refuses it with `ErrColumnDrifted`, naming what the column has, before anything runs: a collation set by hand is never reset in silence. Make the column what the files made it by hand, then run `up` again; on SQLite, which has no statement that changes a collation, that is the rebuild in [Repairing a drifted SQLite collation](#repairing-a-drifted-sqlite-collation). `Auto` carries the same checks, so both modes write one statement for one column; it states a collation only when it is not the default one. A collation the definition changes is a change of its own, `ChangeAlterCollation`, whose `CheckCollationChange` accepts the collation the files last declared, which it changes, and the declared one, which it finds already there when someone made the column so by hand and the definition then declared it: the change's row is recorded and nothing runs. Any other collation fails it with `ErrColumnDrifted`. A definition that only spells the same Postgres collation another way, `ci` declared as `public.ci` or `C` as `pg_catalog.C`, is no change in either mode: the state records the schema a collation is declared in, so `diff` compares the two declarations as identifiers, as `Auto` compares the declaration with the column it reads, and writes a state op alone.

## Repairing a drifted SQLite collation

A collation is changed the normal way by declaring it: `sqlite.ColumnCollate` added, changed or removed in the definition, `diff`, and `up`, which rebuilds the table with the new `COLLATE` after checking the keys on the column ([Collation changes](../../contrib/migrate/README.md#what-auto-mode-changes-and-refuses)). If someone gave a column a collation by hand first, declaring that collation and running `diff` writes the same change, and `up` finds it already made, records it and runs nothing. What follows is the fallback for a database that is already stuck.

`Up` stops with `ErrColumnDrifted` when a file rebuilds a SQLite table one of whose columns has a collation the files never gave it: `COLLATE NOCASE` added by hand for a case-insensitive lookup, or left by an older release. The rebuild writes every column from its declaration, so running it would silently make the column compare with case again; the check refuses it instead, and nothing has run.

No new file can repair this. The database is stuck before the file that failed, which was written before anyone declared the collation, and a file `diff` writes now comes after it. The files are what every database is brought to, so the repair makes this one column what the files made it, by hand. A Postgres or MySQL column is changed with one `ALTER TABLE`; SQLite changes a collation no other way than by rebuilding the table, the procedure SQLite's documentation gives for any change `ALTER TABLE` cannot make. Start the rebuild from the `CREATE TABLE` text the database keeps, not from your declaration, so nothing but the collation changes, whichever release the database last ran.

Run it on one connection (the `sqlite3` shell is one; `PRAGMA foreign_keys` is per connection), with the application stopped:

```sql
-- 1. What the database keeps for the table, and every index, trigger and view that names it.
SELECT type, name, sql FROM sqlite_schema WHERE tbl_name = 'notes' OR (type = 'view' AND sql LIKE '%notes%');
--    CREATE TABLE "notes" ("id" INTEGER NOT NULL, "title" TEXT COLLATE NOCASE, PRIMARY KEY ("id"))
--    CREATE INDEX "notes_by_title" ON "notes" ("title")
--    CREATE VIEW note_titles AS SELECT title FROM notes

-- 2. Outside any transaction: inside one this does nothing, and DROP TABLE would then
--    fail on, or delete, the rows of every table that references this one.
PRAGMA foreign_keys = OFF;
BEGIN IMMEDIATE;

-- 3. A view that names the table makes the RENAME below fail.
DROP VIEW "note_titles";

-- 4. The text from step 1 under another name, with only the COLLATE the files never stated taken out.
CREATE TABLE "notes_repair" ("id" INTEGER NOT NULL, "title" TEXT, PRIMARY KEY ("id"));
INSERT INTO "notes_repair" ("id", "title") SELECT "id", "title" FROM "notes";
DROP TABLE "notes";
ALTER TABLE "notes_repair" RENAME TO "notes";

-- 5. Everything step 1 listed besides the table, as it was: DROP TABLE removed the indexes and triggers.
CREATE INDEX "notes_by_title" ON "notes" ("title");
CREATE VIEW note_titles AS SELECT title FROM notes;

-- 6. Must return no rows; if it returns any, ROLLBACK instead.
PRAGMA foreign_key_check;
COMMIT;
PRAGMA foreign_keys = ON;
```

Then run `up` again: the file that failed now finds the column as the files left it and applies. Indexes on the column are built again under its restored collation.

This is executed by `TestRawRecipes_SQLiteRepairADriftedCollation` in `contrib/migrate/enginetest`, on a file and in memory, with a table that references the one rebuilt; taking out step 2, step 3 or the index in step 5 each fails it.

If the application relies on the collation and every database should have it, declare it with `sqlite.ColumnCollate` and run `diff`: the file changes the collation after the stuck file, so `up` repairs as above, applies the stuck file, then gives the column the declared collation again by the declared change (the same test runs both). `Auto` keeps such a column once its definition states it.
