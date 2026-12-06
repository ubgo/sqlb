package enginetest

import (
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// Upper-case names in an owner whose Engines lists postgres alone, the one
// engine that keeps a quoted name's case and tells two names apart by it.
// The tables an older start-up made by hand with mixed-case quoted names are
// adopted, then changed through every path that names an object: an added
// column and index, a renamed column, index and table (whose primary key
// Postgres named after it), and a retired check, index and column dropped.
// Each step reads the catalogue back with SQL of its own, pinned by the exact
// name, so a step that folded a name would leave a lower-case object or none.
// TestNames_SQLiteAndMySQLMatchRegardlessOfCase measures why the other
// engines stay lower case.

// mixedLeases is acme/leases at one generation: table ("Key", the holder
// column, "Fence" with its check "Leases_Fence_Check" while fence is set,
// "ExpiresAt" with its index "Leases_By_Expires" while expires is set), its
// index on the holder column named byHolder unless that is empty, and
// "Holds" referencing it by "Holds_Lease_FK"; each step of the case passes
// what its generation declares, with its hints.
type mixedLeases struct {
	gen               int
	table, holderName string
	byHolder          string
	fence, expires    bool
	renames           []migrate.Rename
	retired           []migrate.Retirement
}

// contribution is the owner as m declares it.
func (m mixedLeases) contribution() migrate.Contribution {
	l := sqlb.Table{Name: m.table}
	key, holder := sqlb.Col[string](l, "Key"), sqlb.Col[string](l, m.holderName)
	fence, expires := sqlb.Col[int64](l, "Fence"), sqlb.Col[*int64](l, "ExpiresAt")
	cols := []ddl.ColumnSpec{ddl.Column(key), ddl.Column(holder)}
	clauses := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(key)}
	var indexes []ddl.CarriedIndex[pg.Dialect]
	if m.fence {
		cols = append(cols, ddl.Column(fence).Default(0))
		clauses = append(clauses, pg.Check(ddl.TableConstraint{Table: l, Name: "Leases_Fence_Check"}, sqlb.GreaterEq(fence, int64(0))))
	}
	if m.byHolder != "" {
		indexes = append(indexes, pg.CreateIndex(pg.Index{Name: m.byHolder}, l).OnColumns(holder))
	}
	if m.expires {
		cols = append(cols, ddl.Column(expires))
		indexes = append(indexes, pg.CreateIndex(pg.Index{Name: "Leases_By_Expires"}, l).OnColumns(expires))
	}
	table := pg.CreateTable(l).Columns(cols).Clause(clauses...).Index(indexes...)
	h := sqlb.Table{Name: "Holds"}
	hid, lease := sqlb.Col[int64](h, "ID"), sqlb.Col[*string](h, "Lease_Key")
	holds := pg.CreateTable(h).Column(ddl.Column(hid), ddl.Column(lease)).
		Clause(pg.PrimaryKey(hid), pg.ForeignKey(ddl.TableConstraint{Table: h, Name: "Holds_Lease_FK"}, pg.RefPair(lease, sqlb.Col[*string](l, "Key"))))
	return migrate.Contribution{Owner: "acme/leases", Generation: m.gen, Engines: []migrate.Engine{migrate.EnginePostgres},
		Tables: []migrate.Table{table, holds}, Renames: m.renames, Retired: m.retired}
}

// TestMixedCase_Postgres adopts, adds to, renames and drops from tables with
// mixed-case names on Postgres, a step at a time, each read back by its exact
// name, the rows intact at the end, and a run after each step finding
// nothing to do.
func TestMixedCase_Postgres(t *testing.T) {
	db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
	for _, q := range []string{
		`CREATE TABLE "Leases" ("Key" text NOT NULL PRIMARY KEY, "Holder" text NOT NULL, "Fence" bigint NOT NULL DEFAULT 0, CONSTRAINT "Leases_Fence_Check" CHECK ("Fence" >= 0))`,
		`CREATE INDEX "Leases_By_Holder" ON "Leases" ("Holder")`,
		`CREATE TABLE "Holds" ("ID" bigint NOT NULL PRIMARY KEY, "Lease_Key" text, CONSTRAINT "Holds_Lease_FK" FOREIGN KEY ("Lease_Key") REFERENCES "Leases" ("Key"))`,
		`INSERT INTO "Leases" VALUES ('a', 'alice', 1), ('b', 'bob', 2)`,
		`INSERT INTO "Holds" VALUES (1, 'a'), (2, NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cfg := migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock}
	// step applies m's owner and requires the changes want, by kind, then an
	// empty plan and a second run that applies nothing.
	step := func(name string, cfg migrate.Config, m mixedLeases, want ...migrate.ChangeKind) {
		t.Helper()
		c := m.contribution()
		res, err := migrate.Auto(t.Context(), db, cfg, c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got []migrate.ChangeKind
		for _, ch := range res.Applied {
			got = append(got, ch.Kind)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: applied %v, want %v:\n%s", name, got, want, res.Applied.Text())
		}
		if plan, err := migrate.PlanDB(t.Context(), db, cfg, c); err != nil || len(plan) != 0 {
			t.Fatalf("%s: the plan after it: %v\n%s", name, err, plan.Text())
		}
		if again, err := migrate.Auto(t.Context(), db, cfg, c); err != nil || len(again.Applied) != 0 {
			t.Fatalf("%s: a second run: %v\n%s", name, err, again.Applied.Text())
		}
	}

	first := mixedLeases{gen: 1, table: "Leases", holderName: "Holder", byHolder: "Leases_By_Holder", fence: true}
	step("adoption", cfg, first)
	if rows := ledgerOf(t, db, "acme/leases"); !slices.Equal(rows, []string{"state"}) {
		t.Errorf("adoption recorded %v, want the state row alone", rows)
	}

	second := first
	second.gen, second.expires = 2, true
	step("an added column and index", cfg, second, migrate.ChangeAddColumn, migrate.ChangeAddIndex)
	exact(t, db, "column", `SELECT count(*) FROM pg_attribute WHERE attrelid = '"Leases"'::regclass AND attname = 'ExpiresAt'`)
	exact(t, db, "index", `SELECT count(*) FROM pg_class WHERE relname = 'Leases_By_Expires' AND relkind = 'i'`)

	third := second
	third.gen, third.table, third.holderName, third.byHolder = 3, "Locks", "Owner", "Locks_By_Owner"
	locks := sqlb.Table{Name: "Locks"}
	third.renames = []migrate.Rename{
		migrate.RenameTable(locks, "Leases"),
		migrate.RenameColumn(sqlb.Col[string](locks, "Owner"), "Holder"),
		migrate.RenameIndex(pg.CreateIndex(pg.Index{Name: "Locks_By_Owner"}, locks).OnColumns(sqlb.Col[string](locks, "Owner")), "Leases_By_Holder"),
	}
	step("a renamed table, column and index", cfg, third, migrate.ChangeRenameTable, migrate.ChangeRenameColumn, migrate.ChangeRenameIndex)
	exact(t, db, "table", `SELECT count(*) FROM pg_class WHERE relname = 'Locks' AND relkind = 'r'`)
	exact(t, db, "column", `SELECT count(*) FROM pg_attribute WHERE attrelid = '"Locks"'::regclass AND attname = 'Owner'`)
	exact(t, db, "index", `SELECT count(*) FROM pg_class WHERE relname = 'Locks_By_Owner' AND relkind = 'i'`)
	exact(t, db, "primary key", `SELECT count(*) FROM pg_constraint WHERE conrelid = '"Locks"'::regclass AND contype = 'p' AND conname = 'Locks_pkey'`)
	exact(t, db, "foreign key", `SELECT count(*) FROM pg_constraint WHERE conname = 'Holds_Lease_FK' AND contype = 'f' AND confrelid = '"Locks"'::regclass`)

	fourth := third
	fourth.gen, fourth.fence, fourth.byHolder, fourth.renames = 4, false, "", nil
	fourth.retired = []migrate.Retirement{
		migrate.RetireConstraint(ddl.TableConstraint{Table: locks, Name: "Leases_Fence_Check"}),
		migrate.RetireIndex(locks, "Locks_By_Owner"),
		migrate.RetireColumn(locks, "Fence"),
	}
	step("a retired check, index and column", allowDrop(cfg), fourth, migrate.ChangeDropConstraint, migrate.ChangeDropIndex, migrate.ChangeDropColumn)
	gone(t, db, "check", `SELECT count(*) FROM pg_constraint WHERE conname = 'Leases_Fence_Check'`)
	gone(t, db, "index", `SELECT count(*) FROM pg_class WHERE relname = 'Locks_By_Owner'`)
	gone(t, db, "column", `SELECT count(*) FROM pg_attribute WHERE attrelid = '"Locks"'::regclass AND attname = 'Fence' AND NOT attisdropped`)
	gone(t, db, "any lower-case object", `SELECT count(*) FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relname IN ('leases', 'locks', 'holds', 'locks_by_owner', 'leases_by_expires')`)

	var kept string
	if err := db.QueryRow(`SELECT string_agg("Key" || '=' || "Owner", ',' ORDER BY "Key") FROM "Locks"`).Scan(&kept); err != nil || kept != "a=alice,b=bob" {
		t.Errorf("the rows after every step: %q (%v)", kept, err)
	}
}

// ledgerOf is the kinds of owner's rows in the default ledger, oldest first.
func ledgerOf(t *testing.T, db *sql.DB, owner string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT kind FROM sqlb_migrations WHERE owner = $1 ORDER BY seq`, owner)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

// exact requires the count query q to find exactly one object.
func exact(t *testing.T, db *sql.DB, what, q string) {
	t.Helper()
	if n := count(t, db, q); n != 1 {
		t.Errorf("%s by its exact name: %d, want 1 (%s)", what, n, q)
	}
}

// gone requires the count query q to find nothing.
func gone(t *testing.T, db *sql.DB, what, q string) {
	t.Helper()
	if n := count(t, db, q); n != 0 {
		t.Errorf("%s still there: %d (%s)", what, n, q)
	}
}

// count is the count query q's answer.
func count(t *testing.T, db *sql.DB, q string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestNames_SQLiteAndMySQLMatchRegardlessOfCase measures the reason an owner
// that may run on SQLite or MySQL must declare lower case: both match names
// regardless of case, so "Leases" and "leases" are one table on SQLite and
// "Name" and "name" one column on MySQL, while Postgres keeps both apart.
// The engine refusing the second name is the evidence: each statement is
// otherwise legal, as the first of each pair shows.
func TestNames_SQLiteAndMySQLMatchRegardlessOfCase(t *testing.T) {
	collide := func(t *testing.T, db *sql.DB, q func(string) string, stmts [2]string, tables ...string) error {
		t.Helper()
		drop := func() {
			for _, tb := range tables {
				_, _ = db.Exec("DROP TABLE IF EXISTS " + q(tb))
			}
		}
		drop()
		t.Cleanup(drop)
		if _, err := db.Exec(stmts[0]); err != nil {
			t.Fatalf("the first spelling: %v", err)
		}
		_, err := db.Exec(stmts[1])
		return err
	}
	t.Run("sqlite", func(t *testing.T) {
		db := sqliteFile(t)
		q := func(s string) string { return `"` + s + `"` }
		if err := collide(t, db, q, [2]string{`CREATE TABLE "Mc_Leases" (id INTEGER)`, `CREATE TABLE "mc_leases" (id INTEGER)`}, "Mc_Leases"); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("a second table differing only in case: %v, want already exists", err)
		}
		var stored string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'mc_leases'`).Scan(&stored); err != nil || stored != "Mc_Leases" {
			t.Errorf("sqlite_master holds %q (%v), want the spelling written", stored, err)
		}
		if n := count(t, db, `SELECT count(*) FROM sqlite_master WHERE name = 'mc_leases'`); n != 0 {
			t.Errorf("an exact read of the lower-case name found %d rows: a catalogue read by name would see the table", n)
		}
	})
	t.Run("mysql", func(t *testing.T) {
		db := openEnv(t, "mysql", "SQLB_MYSQL_DSN")
		q := func(s string) string { return "`" + s + "`" }
		err := collide(t, db, q, [2]string{"CREATE TABLE `mc_leases` (`Name` TEXT)", "ALTER TABLE `mc_leases` ADD COLUMN `name` TEXT"}, "mc_leases")
		if err == nil || !strings.Contains(err.Error(), "1060") {
			t.Errorf("a second column differing only in case: %v, want error 1060 (duplicate column)", err)
		}
	})
	t.Run("postgres", func(t *testing.T) {
		db := migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
		q := func(s string) string { return `"` + s + `"` }
		if err := collide(t, db, q, [2]string{`CREATE TABLE "Mc_Leases" ("Name" text)`, `CREATE TABLE "mc_leases" ("name" text)`}, "Mc_Leases", "mc_leases"); err != nil {
			t.Errorf("Postgres refused a second table differing only in case: %v", err)
		}
	})
}
