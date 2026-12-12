package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A collation change of a column a foreign key joins: prefix_users.email,
// unique, referenced by prefix_orders.user_email. MySQL changes both
// together or neither, under LOCK TABLES with foreign_key_checks off;
// Postgres changes both in one transaction, the key dropped and added
// again, when both are declared with the new collation, and the column
// alone otherwise; on every engine a referenced column's change is refused
// while a row would reference nothing under the new collation.

// fkUsersT and fkOrdersT are the fixture's tables under prefix.
func fkUsersT(prefix string) sqlb.Table  { return sqlb.Table{Name: prefix + "_users"} }
func fkOrdersT(prefix string) sqlb.Table { return sqlb.Table{Name: prefix + "_orders"} }

// fkShop is the fixture at gen on e under prefix: prefix_users (id, email
// VARCHAR(40) NOT NULL under users, none for "") with the unique index
// prefix_users_email, and prefix_orders (id, user_email VARCHAR(40) NOT
// NULL under orders) with the foreign key prefix_orders_user to it. One
// owner, acme/shop, holds both, or with split acme/users and acme/orders
// each hold one. On MySQL each table's default is utf8mb4_0900_ai_ci,
// stated; on SQLite a collation is a built-in one's keyword.
func fkShop(e autoEngine, prefix string, gen int, users, orders string, split bool) []migrate.Contribution {
	u, o := fkUsersT(prefix), fkOrdersT(prefix)
	uid, email := sqlb.Col[int64](u, "id"), sqlb.Col[string](u, "email")
	oid, ref := sqlb.Col[int64](o, "id"), sqlb.Col[string](o, "user_email")
	vc := ddl.RawType[string]("VARCHAR(40)")
	uCols := []ddl.ColumnSpec{ddl.Column(uid), ddl.Column(email).As(vc)}
	oCols := []ddl.ColumnSpec{ddl.Column(oid), ddl.Column(ref).As(vc)}
	key := ddl.TableConstraint{Table: o, Name: prefix + "_orders_user"}
	ix := prefix + "_users_email"
	var ut, ot migrate.Table
	switch e.name {
	case render.DialectPostgres:
		uc, oc := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(uid)}, []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(oid), pg.ForeignKey(key, pg.RefPair(ref, email))}
		if users != "" {
			uc = append(uc, pg.ColumnCollate(email, users))
		}
		if orders != "" {
			oc = append(oc, pg.ColumnCollate(ref, orders))
		}
		ut = pg.CreateTable(u).Columns(uCols).Clause(uc...).Index(pg.CreateIndex(pg.Index{Name: ix}, u).Unique().OnColumns(email))
		ot = pg.CreateTable(o).Columns(oCols).Clause(oc...)
	case render.DialectSQLite:
		named := map[string]sqliteddl.Collation{"BINARY": sqliteddl.Binary, "NOCASE": sqliteddl.NoCase, "RTRIM": sqliteddl.RTrim}
		uc, oc := []ddl.TableClause[sqliteddl.Dialect]{sqliteddl.PrimaryKey(uid)}, []ddl.TableClause[sqliteddl.Dialect]{sqliteddl.PrimaryKey(oid), sqliteddl.ForeignKey(key, sqliteddl.RefPair(ref, email))}
		if users != "" {
			uc = append(uc, sqliteddl.ColumnCollate(email, named[users]))
		}
		if orders != "" {
			oc = append(oc, sqliteddl.ColumnCollate(ref, named[orders]))
		}
		ut = sqliteddl.CreateTable(u).Columns(uCols).Clause(uc...).Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: ix}, u).Unique().OnColumns(email))
		ot = sqliteddl.CreateTable(o).Columns(oCols).Clause(oc...)
	default:
		table := []ddl.TableClause[mysql.Dialect]{mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_0900_ai_ci")}
		uc := append([]ddl.TableClause[mysql.Dialect]{mysql.PrimaryKey(uid)}, table...)
		oc := append([]ddl.TableClause[mysql.Dialect]{mysql.PrimaryKey(oid), mysql.ForeignKey(key, mysql.RefPair(ref, email))}, table...)
		if users != "" {
			uc = append(uc, mysql.ColumnCollate(email, users))
		}
		if orders != "" {
			oc = append(oc, mysql.ColumnCollate(ref, orders))
		}
		ut = mysql.CreateTable(u).Columns(uCols).Clause(uc...).Index(mysql.CreateIndex(mysql.Index{Name: ix}, u).Unique().OnColumns(email))
		ot = mysql.CreateTable(o).Columns(oCols).Clause(oc...)
	}
	if split {
		return []migrate.Contribution{
			{Owner: "acme/users", Generation: gen, Tables: []migrate.Table{ut}},
			{Owner: "acme/orders", Generation: gen, Tables: []migrate.Table{ot}},
		}
	}
	return []migrate.Contribution{{Owner: "acme/shop", Generation: gen, Tables: []migrate.Table{ut, ot}}}
}

// freshShopDB opens e's database with none of prefix's tables, and drops
// them again, and the collation drop names when set, when the test ends.
func freshShopDB(t *testing.T, e autoEngine, db *sql.DB, prefix string, drop ...string) {
	t.Helper()
	clean := func() {
		for _, table := range []string{"_orders", "_users", "_ledger", "_ledger_lock"} {
			if _, err := db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(prefix+table)); err != nil {
				t.Errorf("dropping %s%s: %v", prefix, table, err)
			}
		}
		for _, q := range drop {
			if _, err := db.Exec(q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
}

// shopCollations is the collations of email and user_email as e prints
// them, "email/user_email": Postgres's collation_name ("default" for none),
// MySQL's.
func shopCollations(t *testing.T, e autoEngine, db *sql.DB, prefix string) string {
	t.Helper()
	switch e.name {
	case render.DialectPostgres:
		q := func(table, column string) string {
			return scalarOf(t, db, "SELECT coalesce(collation_name, 'default') FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = '"+table+"' AND column_name = '"+column+"'")
		}
		return q(prefix+"_users", "email") + "/" + q(prefix+"_orders", "user_email")
	}
	return columnCollation(t, db, prefix+"_users", "email") + "/" + columnCollation(t, db, prefix+"_orders", "user_email")
}

// alterCollations is the applied collation changes of res, their details.
func alterCollations(res migrate.Result) []string {
	var out []string
	for _, c := range res.Applied {
		if c.Kind == migrate.ChangeAlterCollation {
			out = append(out, c.Detail)
		}
	}
	return out
}

// TestChangeAlterCollation_MySQLForeignKey changes the collation of a column
// a foreign key joins on MySQL, with both tables in one owner and in two:
//
//  1. both columns declared utf8mb4_bin: refused while an order holds
//     'ALICE@…', which found 'alice@…' under utf8mb4_0900_ai_ci and would
//     reference nothing, naming it, both columns left as they were and the
//     key still enforced; with the row fixed, one change makes both, under
//     LOCK TABLES with foreign_key_checks off, and the key then refuses an
//     order matching only without case;
//  2. the referenced column declared back to the table's default and the
//     referencing one left: refused, naming the partner to declare;
//  3. both declared back: refused while two users differ only in case (the
//     unique key's duplicate check, under the lock), then made.
func TestChangeAlterCollation_MySQLForeignKey(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(map[bool]string{false: "one owner", true: "two owners"}[split], func(t *testing.T) {
			e := autoEngines()[render.DialectMySQL]
			db := e.open(t)
			freshShopDB(t, e, db, "fkm")
			ctx := context.Background()
			cfg := autoConfig(e, "fkm")
			run := func(gen int, users, orders string) (migrate.Result, error) {
				return migrate.Auto(ctx, db, cfg, fkShop(e, "fkm", gen, users, orders, split)...)
			}
			if _, err := run(1, "", ""); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, "INSERT INTO fkm_users (id, email) VALUES (1, 'alice@example.com'), (2, 'bob@example.com')")
			mustExec(t, db, "INSERT INTO fkm_orders (id, user_email) VALUES (1, 'ALICE@example.com'), (2, 'bob@example.com')")

			_, err := run(2, "utf8mb4_bin", "utf8mb4_bin")
			if !errors.Is(err, migrate.ErrOrphanRows) || !strings.Contains(err.Error(), `"ALICE@example.com"`) {
				t.Fatalf("a change leaving an order referencing nothing: %v, want ErrOrphanRows naming it", err)
			}
			if got := shopCollations(t, e, db, "fkm"); got != "utf8mb4_0900_ai_ci/utf8mb4_0900_ai_ci" {
				t.Fatalf("after the refusal the collations are %s", got)
			}
			if _, err := db.Exec("INSERT INTO fkm_orders (id, user_email) VALUES (9, 'nobody@example.com')"); err == nil {
				t.Fatal("after the refusal an order referencing nothing was accepted: foreign_key_checks left off")
			}

			mustExec(t, db, "UPDATE fkm_orders SET user_email = 'alice@example.com' WHERE id = 1")
			res, err := run(2, "utf8mb4_bin", "utf8mb4_bin")
			if got := alterCollations(res); err != nil || len(got) != 1 || !strings.Contains(got[0], "LOCK TABLES") || !strings.Contains(got[0], "fkm_orders_user") {
				t.Fatalf("applied %q, %v; want one collation change of both columns under LOCK TABLES", got, err)
			}
			if got := shopCollations(t, e, db, "fkm"); got != "utf8mb4_bin/utf8mb4_bin" {
				t.Fatalf("the collations are %s, want utf8mb4_bin on both", got)
			}
			if _, err := db.Exec("INSERT INTO fkm_orders (id, user_email) VALUES (3, 'BOB@example.com')"); err == nil {
				t.Fatal("an order matching a user only without case was accepted under utf8mb4_bin")
			}
			if err := migrate.Check(ctx, db, cfg, fkShop(e, "fkm", 2, "utf8mb4_bin", "utf8mb4_bin", split)...); err != nil {
				t.Fatalf("after the change: %v", err)
			}

			_, err = run(3, "", "utf8mb4_bin")
			if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "fkm_orders.user_email") || !strings.Contains(err.Error(), "declare the new collation on it too") {
				t.Fatalf("a referenced column changed without its partner: %v, want it refused naming the partner", err)
			}

			mustExec(t, db, "INSERT INTO fkm_users (id, email) VALUES (3, 'carol@example.com'), (4, 'CAROL@example.com')")
			_, err = run(3, "", "")
			if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), "fkm_users_email") {
				t.Fatalf("a change making two users one key: %v, want ErrDuplicateKeys", err)
			}
			mustExec(t, db, "DELETE FROM fkm_users WHERE id = 4")
			res, err = run(3, "", "")
			if got := alterCollations(res); err != nil || len(got) != 1 {
				t.Fatalf("applied %q, %v; want one collation change", got, err)
			}
			if got := shopCollations(t, e, db, "fkm"); got != "utf8mb4_0900_ai_ci/utf8mb4_0900_ai_ci" {
				t.Fatalf("the collations are %s, want the tables' default on both", got)
			}
		})
	}
}

// TestChangeAlterCollation_PostgresForeignKey changes the collation of a
// column a foreign key joins on Postgres, with both tables in one owner and
// in two:
//
//  1. both declared with a case-insensitive ICU collation: one change, the
//     key dropped, both columns changed and the key added again in one
//     transaction (Postgres 18 refuses either column alone), after which an
//     order 'ALICE@…' finds 'alice@…';
//  2. the referenced column declared "C" alone: refused while that order
//     would reference nothing under "C", which Postgres 17 would accept and
//     leave unvalidated;
//  3. both declared "C": refused for the same row, then made once it is
//     fixed;
//  4. the referenced column declared case-insensitive alone: changed alone,
//     which Postgres 17 accepts and Postgres 18 refuses, rolling it back.
func TestChangeAlterCollation_PostgresForeignKey(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(map[bool]string{false: "one owner", true: "two owners"}[split], func(t *testing.T) {
			e := autoEngines()[render.DialectPostgres]
			db := e.open(t)
			freshShopDB(t, e, db, "fkp", "DROP COLLATION IF EXISTS fkp_ci")
			mustExec(t, db, `CREATE COLLATION fkp_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`)
			version, err := strconv.Atoi(scalarOf(t, db, "SHOW server_version_num"))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			cfg := autoConfig(e, "fkp")
			run := func(gen int, users, orders string) (migrate.Result, error) {
				return migrate.Auto(ctx, db, cfg, fkShop(e, "fkp", gen, users, orders, split)...)
			}
			if _, err := run(1, "", ""); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, "INSERT INTO fkp_users (id, email) VALUES (1, 'alice@example.com')")
			mustExec(t, db, "INSERT INTO fkp_orders (id, user_email) VALUES (1, 'alice@example.com')")

			res, err := run(2, "fkp_ci", "fkp_ci")
			if got := alterCollations(res); err != nil || len(got) != 1 || !strings.Contains(got[0], "in one transaction") {
				t.Fatalf("applied %q, %v; want one change of both columns in one transaction", got, err)
			}
			if got := shopCollations(t, e, db, "fkp"); got != "fkp_ci/fkp_ci" {
				t.Fatalf("the collations are %s, want fkp_ci on both", got)
			}
			if got := scalarOf(t, db, "SELECT count(*) FROM pg_constraint WHERE conname = 'fkp_orders_user' AND contype = 'f' AND convalidated"); got != "1" {
				t.Fatalf("the foreign key after the change: %s validated keys, want 1", got)
			}
			mustExec(t, db, "INSERT INTO fkp_orders (id, user_email) VALUES (2, 'ALICE@example.com')")

			for _, orders := range []string{"fkp_ci", "C"} {
				_, err = run(3, "C", orders)
				if !errors.Is(err, migrate.ErrOrphanRows) || !strings.Contains(err.Error(), `"ALICE@example.com"`) {
					t.Fatalf("users.email to \"C\", orders %s, over an order matching only without case: %v, want ErrOrphanRows naming it", orders, err)
				}
			}
			if got := shopCollations(t, e, db, "fkp"); got != "fkp_ci/fkp_ci" {
				t.Fatalf("after the refusals the collations are %s", got)
			}
			mustExec(t, db, "DELETE FROM fkp_orders WHERE id = 2")
			res, err = run(3, "C", "C")
			if got := alterCollations(res); err != nil || len(got) != 1 {
				t.Fatalf("applied %q, %v; want one change", got, err)
			}
			if got := shopCollations(t, e, db, "fkp"); got != "C/C" {
				t.Fatalf("the collations are %s, want C on both", got)
			}

			res, err = run(4, "fkp_ci", "C")
			switch {
			case version >= 180000:
				if err == nil || !strings.Contains(err.Error(), "cannot be implemented") || shopCollations(t, e, db, "fkp") != "C/C" {
					t.Fatalf("Postgres %d, one side nondeterministic: %v, want the engine's refusal, rolled back", version, err)
				}
			default:
				if got := alterCollations(res); err != nil || len(got) != 1 || shopCollations(t, e, db, "fkp") != "fkp_ci/C" {
					t.Fatalf("Postgres %d, the referenced column alone: applied %q, %v", version, got, err)
				}
			}
		})
	}
}

// TestChangeAlterCollation_SQLiteForeignKey changes a referenced column from
// NOCASE to BINARY on SQLite while an order holds 'ALICE@…', which found
// 'alice@…' under NOCASE: the change's orphan check refuses it, naming the
// row, before the rebuild, whose own foreign_key_check would refuse it
// after; with the row fixed the rebuild makes it, and the referencing
// column keeps its NOCASE, SQLite looking a row up under the referenced
// column's collation.
func TestChangeAlterCollation_SQLiteForeignKey(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := sqliteDBs["memory"](t)
	ctx := context.Background()
	cfg := autoConfig(e, "fks")
	if _, err := migrate.Auto(ctx, db, cfg, fkShop(e, "fks", 1, "NOCASE", "NOCASE", false)...); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO fks_users (id, email) VALUES (1, 'alice@example.com')")
	mustExec(t, db, "INSERT INTO fks_orders (id, user_email) VALUES (1, 'ALICE@example.com')")
	_, err := migrate.Auto(ctx, db, cfg, fkShop(e, "fks", 2, "", "NOCASE", false)...)
	if !errors.Is(err, migrate.ErrOrphanRows) || !strings.Contains(err.Error(), `"ALICE@example.com"`) {
		t.Fatalf("a change leaving an order referencing nothing: %v, want ErrOrphanRows naming it", err)
	}
	mustExec(t, db, "UPDATE fks_orders SET user_email = 'alice@example.com'")
	res, err := migrate.Auto(ctx, db, cfg, fkShop(e, "fks", 2, "", "NOCASE", false)...)
	if got := alterCollations(res); err != nil || len(got) != 1 {
		t.Fatalf("applied %q, %v; want one change", got, err)
	}
	if _, err := db.Exec("INSERT INTO fks_orders (id, user_email) VALUES (2, 'ALICE@example.com')"); err == nil {
		t.Fatal("an order matching only without case was accepted after users.email became BINARY")
	}
	if got := appliedOf(res); !slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, "fks_users") }) {
		t.Fatalf("applied %v", got)
	}
}

// TestVersioned_CollationChangeOfAForeignKey writes a file per generation of
// fkShop, both columns under the default and then under another collation,
// in two owners, and runs Up on a database that applied the first file: the
// file's change carries the orphan check, which refuses while an order
// references a user only under the old collation, and then makes both
// columns, as Auto does (MySQL under LOCK TABLES, Postgres in one
// transaction); the second owner's change finds its column changed and is
// recorded without running.
func TestVersioned_CollationChangeOfAForeignKey(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	cases := map[string]struct{ to, want, orphan, fixed string }{
		render.DialectMySQL:    {"utf8mb4_bin", "utf8mb4_bin/utf8mb4_bin", "ALICE@example.com", "alice@example.com"},
		render.DialectPostgres: {"C", "C/C", "ALICE@example.com", "alice@example.com"},
	}
	for _, name := range []string{render.DialectMySQL, render.DialectPostgres} {
		t.Run(name, func(t *testing.T) {
			e, tc := autoEngines()[name], cases[name]
			db := e.open(t)
			drops := []string{}
			if name == render.DialectPostgres {
				drops = append(drops, "DROP COLLATION IF EXISTS fkv_ci")
			}
			freshShopDB(t, e, db, "fkv", drops...)
			from := ""
			if name == render.DialectPostgres {
				mustExec(t, db, `CREATE COLLATION fkv_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`)
				from = "fkv_ci"
			}
			cfg := autoConfig(e, "fkv")
			dir := migrate.Directory{Engine: migrate.Engine(e.name)}
			for gen, coll := range []string{from, tc.to} {
				f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "shop", Now: at.Add(time.Duration(gen) * time.Hour)}, fkShop(e, "fkv", gen+1, coll, coll, true)...)
				if err != nil {
					t.Fatalf("Diff at generation %d: %v", gen+1, err)
				}
				dir.Files = append(slices.Clone(dir.Files), f)
			}
			var orphans int
			for _, op := range dir.Files[1].Ops {
				for _, c := range op.Checks {
					if c.Kind == migrate.CheckCollationOrphans {
						orphans++
					}
				}
			}
			if orphans == 0 {
				t.Fatalf("the second file's operations carry no orphan check: %+v", dir.Files[1].Ops)
			}
			if _, err := migrate.Up(ctx, db, cfg, migrate.Directory{Engine: dir.Engine, Files: dir.Files[:1]}, migrate.UpOptions{}); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, "INSERT INTO fkv_users (id, email) VALUES (1, 'alice@example.com')")
			mustExec(t, db, "INSERT INTO fkv_orders (id, user_email) VALUES (1, '"+tc.orphan+"')")
			if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); !errors.Is(err, migrate.ErrOrphanRows) {
				t.Fatalf("Up over an order the new collation leaves referencing nothing: %v, want ErrOrphanRows", err)
			}
			mustExec(t, db, "UPDATE fkv_orders SET user_email = '"+tc.fixed+"'")
			if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); err != nil {
				t.Fatal(err)
			}
			if got := shopCollations(t, e, db, "fkv"); got != tc.want {
				t.Fatalf("after Up the collations are %s, want %s", got, tc.want)
			}
			if err := migrate.Check(ctx, db, cfg, fkShop(e, "fkv", 2, tc.to, tc.to, true)...); err != nil {
				t.Fatalf("Auto would still change the versioned database: %v", err)
			}
		})
	}
}
