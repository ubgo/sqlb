# Pruning what an owner left behind

An application that stops using a library (removes a plugin, drops a module) stops passing its contribution to `migrate.Auto`. Its tables stay: `Auto` never drops what no definition declares, it only reports it, because a table missing from the definitions may be another owner's, made by hand, or declared by a release not deployed yet. `migrate prune --owner X` is the explicit step that drops them, once an operator has read the list and typed the owner's name.

## Contents

- [Running it](#running-it)
- [What is dropped, and what never is](#what-is-dropped-and-what-never-is)
- [From Go](#from-go)
- [Extensions](#extensions)
- [What prune does not do](#what-prune-does-not-do)

## Running it

```text
$ go run ./cmd/migrate prune --owner acme/search
will drop:
acme/search generation 2
  table "search_docs": drop table, pruned; about 48000 rows, estimated
    DROP TABLE "search_docs"
  table "search_terms": drop table, pruned; about 900 rows, estimated
    DROP TABLE "search_terms"
Type acme/search to drop the above; anything else drops nothing: acme/search
dropped acme/search: table "search_docs": drop table, pruned; about 48000 rows, estimated
dropped acme/search: table "search_terms": drop table, pruned; about 900 rows, estimated
```

The command prints what it keeps and why (`left in place: table "orders": kept: acme/sales declares it`), then each drop with the table's estimated rows (Postgres `reltuples`, MySQL `table_rows`; SQLite keeps none), then reads one line. Only the owner's name drops anything; any other answer prints `nothing dropped` and exits 2. A script confirms by piping the name in (`echo acme/search | migrate prune --owner acme/search`). Nothing to drop prints `nothing to prune for acme/search` and exits 0 without asking.

`--owner` is required and names exactly one owner, usually one no contribution has any more. It is not checked against the contributions, since the point is an owner the application dropped. Every contribution is still passed, because what they declare is what is kept. `--lock-wait` and `--lock-timeout` work as on `apply`.

## What is dropped, and what never is

The catalogue does not know owners and the ledger does not know what exists now, so the list is made from both and from the contributions:

1. every table the owner's **state rows** name as its own, every state it ever recorded, so a table it stopped declaring two releases ago is found too;
2. that the **live catalogue** still has;
3. minus every table any **current contribution** declares, extends, retires or renamed from;
4. minus every table **another owner's last state** names as its own;
5. minus every table the owner only **extended** (another owner's table it added columns to).

So a table that **moved to another owner** is kept: the new owner declares it, and once it has run, its state names it; with a `MovedFrom` hint ([Moving a table to another owner](../../contrib/migrate/README.md#moving-a-table-to-another-owner)) the old owner's state stops naming it too, so it is no longer even a candidate. An **owner that was renamed** (`acme/orders` to `acme/sales`) is the same case: every table of the old name is declared, then recorded, by the new one. A table **made by hand**, another application's table, or one a numbered release made before any state was recorded is never a candidate, since no state of the owner names it. An owner whose ledger holds **no state row** at all (only numbered migrations) is refused with that reason rather than guessed.

Each table is dropped whole, with its indexes and constraints, by the same machinery as a retired table under `AllowDrop` ([Retiring and dropping](../../contrib/migrate/README.md#retiring-and-dropping)): in reverse foreign-key order, never `CASCADE`, and refused, with every drop, while something outside the prune depends on a table: a view, or a foreign key from a table that is kept, each named. On SQLite, whose catalogue reads no dependents, the drop's own checks refuse a table another table references and roll back a drop that leaves a view broken. Each drop is a change with its ledger row, `breaking`, under the owner's highest recorded generation, so an older release that still has the owner refuses to start instead of failing on the missing table.

What the operator confirmed is what is dropped: the drop runs under the ledger's lock, plans again there, and stops with `ErrPruneChanged` when the list is not the one printed (another run, another prune or a hand-written change moved things in between). Plan and confirm again.

## From Go

```go
p := migrate.Pruning{Owner: "acme/search"}
plan, err := migrate.PlanPrune(ctx, db, cfg, p, contributions...)
if err != nil {
	return err // ErrRefused: a dependent, or no state to attribute a table by
}
fmt.Print(plan.Drops.Text()) // what will be dropped; plan.Kept says what is kept and why
// ... the operator confirms ...
dropped, err := migrate.Prune(ctx, db, cfg, p, plan.Drops, contributions...)
```

`migrate.PlanPrune` is read-only: no lock, no ledger upgrade, no row. `migrate.Prune` takes the `Drops` the operator confirmed and returns what it dropped; with `ErrPruneChanged` it dropped nothing more. Both validate every contribution as `Auto` does. `Config.DryRun` does not apply to `Prune`: `PlanPrune` is the dry run.

## Extensions

Extensions are the application's, recorded under the ledger owner `app`. `migrate prune --owner app --drop-extensions` (`migrate.Pruning{Owner: "app", DropExtensions: true}`) drops each extension a run created that the database still has and that neither `Config.Extensions` declares nor any contribution `Requires`. One an operator created by hand has no ledger row and is never a candidate. `DROP EXTENSION` never cascades: while a column uses one of its types, Postgres refuses, the change rolls back and nothing is dropped. `--drop-extensions` with any other owner, or `--owner app` without it, is refused, and so is `--drop-extensions` on SQLite and MySQL, which have no extensions. Declared again later, an extension is created again by the next `Auto`.

## What prune does not do

- **Columns and indexes.** A column or index an owner stopped declaring is retired with `RetireColumn` or `RetireIndex` and dropped by `Auto` under `AllowDrop`: a state cannot tell a column its owner dropped from one another owner's `Extend` added.
- **Rewrite the ledger.** The old owner's rows stay as history; a renamed owner's new name starts its own rows. `MovedFrom` moves a table, not an owner's rows: a hint that carries a renamed owner's migration and statement rows to the new name is designed separately.

**Tests.** The candidate list, what is kept and why, and the comparison with the confirmed list are unit-tested without a database. `enginetest` runs on SQLite, Postgres 17 and 18 and MySQL 8.4: an owner removed from the application, its table holding a row, listed with its estimate and dropped once confirmed, recorded as a breaking change, with a table made by hand left alone, a list other than the plan refused, a second prune finding nothing and an owner with no state refused (`TestPrune_DropsWhatAnOwnerLeft`); the renamed-owner trap, kept while declared and kept once recorded (`TestPrune_NeverDropsARenamedOwnersTables`); the moved-table trap (`TestPrune_NeverDropsAMovedTable`); a view on the table refusing the drop (`TestPrune_RefusesWhileAViewUsesTheTable`); and the command line declining and confirming (`TestPrune_CommandLineAsksForTheOwner`). On Postgres, `TestChangeDropExtension_Postgres` prunes an extension a run created and leaves one made by hand, and `TestChangeDropExtension_Postgres_InUse` is refused by Postgres while a column uses it. Every guard (each subtraction from the list, the refusal of an owner with no state, the comparison with the confirmed list, the dependents check, the extension rules and the typed confirmation) was broken with the package still compiling, and each failed a named test.
