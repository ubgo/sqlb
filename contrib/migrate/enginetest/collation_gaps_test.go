package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// TestAuto_PostgresDomainCollationIsNotStated declares a column of a domain
// created COLLATE "C", stating no collation of its own. The column has "C",
// which its type brings, so a run reports nothing about it: until the
// catalogue read the type's collation, every run reported "collation: live
// pg_catalog.C, declared none". A hand change to another collation is still
// reported, and declaring the domain's collation on the column is quiet too.
func TestAuto_PostgresDomainCollationIsNotStated(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "pd")
	t.Cleanup(func() { _, _ = db.Exec(`DROP DOMAIN IF EXISTS pd_code`) })
	_, _ = db.Exec(`DROP TABLE IF EXISTS pd_widgets`)
	mustExec(t, db, `DROP DOMAIN IF EXISTS pd_code`)
	mustExec(t, db, `CREATE DOMAIN pd_code AS text COLLATE "C"`)
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS pd_widgets`) })
	cfg := autoConfig(e, "pd")
	widgets := sqlb.Table{Name: "pd_widgets"}
	id, code := sqlb.Col[int64](widgets, "id"), sqlb.Col[string](widgets, "code")
	declared := func(gen int, clauses ...ddl.TableClause[pg.Dialect]) migrate.Contribution {
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{
			pg.CreateTable(widgets).Column(ddl.Column(id), ddl.Column(code).As(ddl.RawType[string]("pd_code"))).
				Clause(append([]ddl.TableClause[pg.Dialect]{pg.PrimaryKey(id)}, clauses...)...),
		}}
	}
	if _, err := migrate.Auto(ctx, db, cfg, declared(1)); err != nil {
		t.Fatal(err)
	}
	res, err := migrate.Auto(ctx, db, cfg, declared(1))
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("a domain column stating no collation: %v, applied %v, findings %+v", err, appliedOf(res), res.Findings)
	}
	if err := migrate.Check(ctx, db, cfg, declared(1)); err != nil {
		t.Fatalf("Check: %v", err)
	}
	mustExec(t, db, `ALTER TABLE pd_widgets ALTER COLUMN code TYPE pd_code COLLATE "POSIX"`)
	res, err = migrate.Auto(ctx, db, cfg, declared(1))
	if f, ok := findingAbout(res.Findings, "collation: live pg_catalog.POSIX, declared none"); err != nil || !ok || f.Refused {
		t.Fatalf("a hand change of the domain column's collation: %v, findings %+v", err, res.Findings)
	}
	mustExec(t, db, `ALTER TABLE pd_widgets ALTER COLUMN code TYPE pd_code`)
	res, err = migrate.Auto(ctx, db, cfg, declared(2, pg.ColumnCollate(code, "C")))
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("the domain's collation declared on the column: %v, applied %v, findings %+v", err, appliedOf(res), res.Findings)
	}
}

// keyCollationTable is prefix_tags (id, label) with the unique index
// prefix_tags_label on label under the key collation coll, none for "", on
// e: Postgres's pg.IndexKey(...).Collate, SQLite's NOCASE or BINARY.
func keyCollationTable(e autoEngine, prefix, coll string) migrate.Table {
	tags := sqlb.Table{Name: prefix + "_tags"}
	id, label := sqlb.Col[int64](tags, "id"), sqlb.Col[string](tags, "label")
	ix := prefix + "_tags_label"
	if e.name == render.DialectPostgres {
		key := pg.IndexKey(label)
		if coll != "" {
			key = key.Collate(coll)
		}
		return pg.CreateTable(tags).Column(ddl.Column(id), ddl.Column(label)).Clause(pg.PrimaryKey(id)).
			Index(pg.CreateIndex(pg.Index{Name: ix}, tags).Unique().On(key))
	}
	key := sqliteddl.IndexKey(label)
	switch coll {
	case "NOCASE":
		key = key.Collate(sqliteddl.NoCase)
	case "BINARY":
		key = key.Collate(sqliteddl.Binary)
	}
	return sqliteddl.CreateTable(tags).Column(ddl.Column(id), ddl.Column(label)).Clause(sqliteddl.PrimaryKey(id)).
		Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: ix}, tags).Unique().On(key))
}

// TestAuto_IndexKeyCollations declares a unique index whose key states a
// collation of its own, on Postgres and SQLite (MySQL's keys take none):
//
//  1. created, the next run plans nothing: the catalogue reads the key's
//     collation and it matches the declaration;
//  2. the index rebuilt by hand without it: refused as drift, naming the
//     key, since the owner's recorded state declared the same collation;
//  3. the declaration made to say what the database has, no key
//     collation: nothing to do; then the collation declared again, a
//     change of the definition: the index is replaced, after which it
//     refuses a key the collation makes equal, and the next run plans
//     nothing.
func TestAuto_IndexKeyCollations(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{render.DialectPostgres, render.DialectSQLite} {
		t.Run(name, func(t *testing.T) {
			e := autoEngines()[name]
			db := freshAutoDB(t, e, "kc")
			drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent("kc_tags")) }
			drop()
			t.Cleanup(drop)
			coll, rebuilt := "C", `CREATE UNIQUE INDEX "kc_tags_label" ON "kc_tags" ("label")`
			if name == render.DialectSQLite {
				coll = "NOCASE"
			}
			cfg := autoConfig(e, "kc")
			run := func(gen int, coll string) (migrate.Result, error) {
				return migrate.Auto(ctx, db, cfg, migrate.Contribution{Owner: "acme/tags", Generation: gen, Tables: []migrate.Table{keyCollationTable(e, "kc", coll)}})
			}
			if _, err := run(1, coll); err != nil {
				t.Fatal(err)
			}
			res, err := run(1, coll)
			if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
				t.Fatalf("the index as declared: %v, applied %v, findings %+v", err, appliedOf(res), res.Findings)
			}
			mustExec(t, db, `DROP INDEX "kc_tags_label"`)
			mustExec(t, db, rebuilt)
			_, err = run(1, coll)
			if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "key collations") || !strings.Contains(err.Error(), "changed outside the definitions") {
				t.Fatalf("an index rebuilt by hand without its key collation: %v, want it refused as drift", err)
			}
			res, err = run(2, "")
			if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
				t.Fatalf("the declaration made to say what the hand-built index has: %v, applied %v, findings %+v", err, appliedOf(res), res.Findings)
			}
			res, err = run(3, coll)
			if err != nil || len(res.Applied) != 1 || res.Applied[0].Kind != migrate.ChangeReplaceIndex {
				t.Fatalf("the key collation declared again: %v, applied %v", err, appliedOf(res))
			}
			if res, err = run(3, coll); err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
				t.Fatalf("after the replace: %v, applied %v, findings %+v", err, appliedOf(res), res.Findings)
			}
			mustExec(t, db, "INSERT INTO kc_tags (id, label) VALUES (1, 'b')")
			var dup error
			if name == render.DialectSQLite {
				_, dup = db.Exec("INSERT INTO kc_tags (id, label) VALUES (2, 'B')")
			} else {
				_, dup = db.Exec("INSERT INTO kc_tags (id, label) VALUES (2, 'b')")
			}
			if dup == nil {
				t.Fatal("the unique index under its key collation accepted a duplicate")
			}
		})
	}
}

// TestChangeAlterCollation_PartnerCreatedInTheSameRun changes the collation
// of a referenced column in the run that creates the table referencing it,
// declared with the new collation, in one owner and in two. The new table is
// empty and declared alike, so it needs nothing of the collation group a
// live partner is changed in; it needs to be created after the change.
// Created before it, its foreign key joins two columns of different
// collations, which MySQL refuses (3780) and Postgres 18 refuses where one is
// nondeterministic (42P21); MySQL's LOCK TABLES must also leave out the table
// it has not created yet. Postgres 17 and SQLite take either order.
func TestChangeAlterCollation_PartnerCreatedInTheSameRun(t *testing.T) {
	type engineCase struct {
		name, prefix, to string
		setup, drop      []string
	}
	cases := []engineCase{
		{name: render.DialectMySQL, prefix: "fnm", to: "utf8mb4_bin"},
		{name: render.DialectPostgres, prefix: "fnp", to: "fnp_ci",
			setup: []string{`CREATE COLLATION fnp_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`},
			drop:  []string{"DROP COLLATION IF EXISTS fnp_ci"}},
		{name: render.DialectSQLite, prefix: "fns", to: "NOCASE"},
	}
	for _, c := range cases {
		for _, split := range []bool{false, true} {
			t.Run(c.name+"/"+map[bool]string{false: "one owner", true: "two owners"}[split], func(t *testing.T) {
				e := autoEngines()[c.name]
				var db *sql.DB
				if c.name == render.DialectSQLite {
					db = sqliteDBs["memory"](t)
				} else {
					db = e.open(t)
				}
				freshShopDB(t, e, db, c.prefix, c.drop...)
				for _, q := range c.setup {
					mustExec(t, db, q)
				}
				ctx := context.Background()
				cfg := autoConfig(e, c.prefix)
				first := fkShop(e, c.prefix, 1, "", "", split)
				if split {
					first = first[:1]
				} else {
					first[0].Tables = first[0].Tables[:1]
				}
				if _, err := migrate.Auto(ctx, db, cfg, first...); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, "INSERT INTO "+c.prefix+"_users (id, email) VALUES (1, 'alice@example.com')")
				res, err := migrate.Auto(ctx, db, cfg, fkShop(e, c.prefix, 2, c.to, c.to, split)...)
				if got := alterCollations(res); err != nil || len(got) != 1 {
					t.Fatalf("applied %v, %v; want the collation change and the new table", appliedOf(res), err)
				}
				var order []string
				for _, a := range res.Applied {
					order = append(order, a.Kind.String())
				}
				if c.name != render.DialectSQLite && strings.Join(order, ",") != migrate.ChangeAlterCollation.String()+","+migrate.ChangeCreateTable.String() {
					t.Fatalf("applied in the order %v, want the collation change before the table that references it", order)
				}
				mustExec(t, db, "INSERT INTO "+c.prefix+"_orders (id, user_email) VALUES (1, 'alice@example.com')")
				if _, err := db.Exec("INSERT INTO " + c.prefix + "_orders (id, user_email) VALUES (2, 'nobody@example.com')"); err == nil {
					t.Fatal("the new table's foreign key accepted an order referencing nothing")
				}
				if err := migrate.Check(ctx, db, cfg, fkShop(e, c.prefix, 2, c.to, c.to, split)...); err != nil {
					t.Fatalf("after the run: %v", err)
				}
			})
		}
	}
}
