# After adoption: the way back and its end

When a module moves from numbered migrations to `contrib/migrate`'s auto mode, the switching release adopts its old ledger: it copies the rows into the central ledger as baseline rows and leaves the old table as it is ([Moving from numbered migrations](../moving-from-numbered-migrations.md), [Moving a library onto auto mode](./moving-a-library.md)). While that table is there, it is the way back by itself: an older numbered release that reads it finds every migration it ran, and applies nothing.

Two tools deal with what comes after, both in the application's own command line and both as Go calls:

- **`ledger drop-source`** (`migrate.DropLedgerSource`) drops the old table once the rollback window is over, and refuses while the table holds a row the central ledger does not record.
- **`ledger split`** (`migrate.SplitLedger`) writes the old table back from the central ledger, for a database whose old table is gone (dropped by `drop-source`, or by hand) and that must run an older release again.

Both read the application's `Config.Legacy`, the same entries the start passes to `Auto`: which table, which owner, its `Translate`, its `Known` and its `Complete`. That is why they live in the binary `sqlb migrate init` writes and not in a tool of their own.

## Contents

- [Dropping the old table](#dropping-the-old-table)
- [Writing it back](#writing-it-back)
- [A ledger whose rows a Translate rewrote](#a-ledger-whose-rows-a-translate-rewrote)
- [The round trip](#the-round-trip)
- [What it does not do](#what-it-does-not-do)
- [Tests](#tests)

## Dropping the old table

```text
$ go run ./cmd/migrate ledger drop-source --from old_migrations --dry-run
would drop old_migrations: 2 rows, every one recorded in the ledger
$ go run ./cmd/migrate ledger drop-source --from old_migrations --confirm old_migrations
dropped old_migrations: 2 rows, every one recorded in the ledger
```

`--from` names the table as `AdoptedRow.From` spells it, `schema.table` when its entry names a schema. Dropping cannot be undone, so the table is typed again with `--confirm`; without it, or with another name, nothing is dropped and the exit is 2. `--dry-run` prints the judgement and takes no lock. In Go, naming the table is the confirmation:

```go
found, err := migrate.DropLedgerSource(ctx, db, cfg, "old_migrations")
// found: migrate.SourceLedger{Table: "old_migrations", There: true, Rows: 2}
```

It drops the table only when every row in it is recorded: an entry of `Config.Legacy` naming the table adopts the row, through its `Translate`, as a central row of the same owner, name and checksum. Any other row stops it with `migrate.ErrLedgerSourceNotRecorded` (exit 2), listing each:

- rows still to adopt: run `apply` (or `AdoptLedger`) first;
- a migration a newer numbered release ran that the entry's `Known` does not list;
- a row a `Translate` gives an owner no entry names, such as a configuration the application no longer has, or another owner's row in a shared table: name that owner in `Config.Legacy` and adopt it, or keep the table.

There is no flag that drops such rows: they are recorded nowhere else. Someone who decides they are worthless drops the table by hand.

It also refuses, before touching the database (`ErrInvalid`, exit 2):

- a table no entry of `Config.Legacy` names, since nothing says how to judge its rows;
- a table an entry keeps complete (`LegacyLedger.Complete`): the next `Auto` would create it again for the numbered releases that still read it. Remove `Complete` in a release first, and the entry's legacy `Lock` with it once no numbered release can start.

A table that is not there has nothing to drop, which is not an error (`There: false`), so a release job can run it twice. The judgement and the `DROP TABLE` run in one transaction under the ledger's lock and every legacy lock, so a numbered release that takes its old lock is not reading the table as it goes. On SQLite the table of the old ledger's lock (`<table>_lock`) is left, since the entry's `Lock` may still take it; drop it by hand with the entry.

## Writing it back

```text
$ go run ./cmd/migrate ledger split --dry-run
would write acme/widgets 0001_widgets into old_migrations
would write acme/widgets 0002_widgets_color into old_migrations
$ go run ./cmd/migrate ledger split
wrote acme/widgets 0001_widgets into old_migrations
wrote acme/widgets 0002_widgets_color into old_migrations
```

```go
rows, err := migrate.SplitLedger(ctx, db, cfg)                   // every entry with a Table
rows, err = migrate.SplitLedger(ctx, db, cfg, "old_migrations") // only this table
// rows: []migrate.CompletedRow{{Owner: "acme/widgets", Name: "0001_widgets", Into: "old_migrations"}, ...}
```

Into each entry's table it writes:

1. every central row of the entry's `Owner` adopted from that table (a baseline row whose detail is `adopted from <table>`);
2. when the entry gives `Known`, every other migration or baseline row of the `Owner` whose name `Known` lists: a migration a later release ran from `Contribution.Migrations`, one adopted from somewhere else, one `Complete` recorded as made by the definitions.

Without `Known` only the first group goes back, because only those rows are known to belong to that table; writing a row an older release does not list would make a release with `RefuseUnknown` refuse a database it could run. Each row keeps the `applied_at` the central ledger records. A row the table already holds is skipped, so splitting twice writes nothing, and while the old table is still complete a split writes nothing at all. A row the table holds with another checksum stops the split with `ErrChecksumMismatch`, writing nothing. A table that is not there is created first: with `LegacyCompletion.Create` when the entry's `Complete` gives it, else as `Ledger.Apply` creates its ledger. An entry in place (no `Table`) has nothing to split: its rows are the central ledger's own, which every release reads.

The central ledger is only read: the split writes no row there, so adopting again afterwards records nothing. Everything runs in one transaction under the ledger's lock and every legacy lock; on MySQL the `CREATE TABLE` commits as it runs, and a split stopped after it is finished by the next. `--dry-run` (`Config.DryRun`) prints what it would write, writes nothing and takes no lock.

## A ledger whose rows a Translate rewrote

A `Translate` renamed the old owner, or converted another checksum algorithm or time layout, as the rows were adopted. Writing them back needs its inverse, which is `LegacyCompletion.Row`: the row a numbered release wrote for a migration of `Known` at a given time, which validation already checks is `Translate`'s inverse for every migration of `Known`. An entry with a `Translate` and no `Complete.Row` is refused for a split (`ErrInvalid`, naming the entry); pass `--from` with the other tables to split those.

```go
migrate.LegacyLedger{
	Table: "old_migrations", Owner: "acme/widgets", Known: history,
	Translate: func(r migrate.LegacyRow) (migrate.LegacyRow, error) {
		if r.Owner == "widgets" {
			r.Owner = "acme/widgets"
		}
		return r, nil
	},
	Complete: &migrate.LegacyCompletion{Row: func(m migrate.Migration, at time.Time) (migrate.LegacyRow, error) {
		// rfc3339 is at in the old releases' layout, here RFC 3339 in UTC.
		return migrate.LegacyRow{Owner: "widgets", Name: m.Name, Checksum: migrate.Checksum(m.Script), AppliedAt: rfc3339(at)}, nil
	}},
}
```

Every row written is adopted back through `Translate` before it is written and must give the central row's owner, name and checksum; a `Row` that does not is refused. An entry with `Complete` keeps its table complete on every `Auto` anyway; the split is for the moment between a table dropped by hand and the next start, when an older release must run first.

## The round trip

On a database the last numbered release made, with the old table `old_migrations` written by `Ledger.Apply`:

1. the switching release's `Auto` adopts both rows (`adopted from old_migrations`);
2. `ledger drop-source --from old_migrations --confirm old_migrations` drops the table: 2 rows, both recorded;
3. the numbered release started now finds no ledger, runs its first migration over the table already there, and fails;
4. `ledger split` writes both rows back, as `Ledger.Apply` wrote them;
5. the numbered release applies nothing, with or without `RefuseUnknown`;
6. `AdoptLedger` adopts nothing, the next `Auto` applies nothing, and the central ledger is unchanged.

## What it does not do

- It never writes the central ledger, and never drops anything but the one table named.
- It cannot split a `Translate` without its inverse: the old owner, checksum and layout are the library's knowledge.
- It does not tell when the rollback window is over: that is the operator's call, which `--confirm` records.

## Tests

`contrib/migrate/enginetest/ledger_split_test.go`, on SQLite, Postgres 17 and 18 and MySQL 8.4: `TestSplit_TheRoundTrip` (the six steps above, with both dry runs, a drop of a table already gone, and a second split writing nothing), `TestSplit_WithoutItTheNumberedReleaseFails` (the failure the split prevents, then a split into the table the failed start left), `TestSplit_ATranslatedLedgerKeptComplete` (a database brought forward, one adopted and one completed row, `drop-source` refused for `Complete`, the table dropped by hand and both rows written back through `Complete.Row`), `TestDropSource_RefusesRowsTheLedgerDoesNotRecord` (rows still to adopt, then another owner's row, then the drop once it is adopted) and `TestLedgerCommands_OnEveryEngine` (the commands through `cli.Main`). `TestLedgerSchema_PostgresPrefixedWithLegacy` and `TestLedgerSchema_MySQL` drop and split a table in a schema of its own, as a role with rights on that schema alone. The unit tests in `ledger_split_internal_test.go` pin which rows go back and the refusals. Every guard was broken once with the package still compiling, and a named test failed each time: the checksum check, the `Known` rule, the inverse check, `Translate` without `Row`, the `Complete` refusal, the unrecorded-rows refusal, both dry runs, `--confirm`, and `ErrLedgerSourceNotRecorded`'s exit code.
