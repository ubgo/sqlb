package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// A Postgres collation in a schema of its own, declared with
// pg.ColumnCollation, is two identifiers, "schema"."name", and a change of
// such a column must write it so. Until 2026-12-12 the collation change's
// statement (SET DATA TYPE ... COLLATE), a type change restating the column,
// and the foreign-key orphan check wrote the description's "schema.name" as
// one quoted identifier, a collation that does not exist, so every such run
// failed on the server; the description cannot say where the schema ends,
// since a collation's own name may hold a dot (the libc "en_US.utf8"), which
// is why schema.Column.CollationSchema says it. Each case runs in Auto and
// in versioned mode, whose files are written with no database to ask.

// qcCollations are the collations the cases declare, in the schema
// qc_colls: a case-insensitive and a case-sensitive ICU collation, each
// under a plain name and under one holding a dot.
var qcCollations = map[string]string{
	"ci":    "und-u-ks-level2",
	"cs":    "und-u-ks-level3",
	"ci.v1": "und-u-ks-level2",
	"cs.v1": "und-u-ks-level3",
}

// qcDB is the Postgres database of the cases with the schema qc_colls and
// its collations, the tables and the schema dropped before and after.
func qcDB(t *testing.T) (autoEngine, *sql.DB) {
	t.Helper()
	e := autoEngines()[render.DialectPostgres]
	db := e.open(t)
	freshShopDB(t, e, db, "qc", "DROP TABLE IF EXISTS qc_widgets", "DROP SCHEMA IF EXISTS qc_colls CASCADE", `DROP COLLATION IF EXISTS "qc.bare"`, `DROP COLLATION IF EXISTS qc_pub_ci`)
	mustExec(t, db, "DROP TABLE IF EXISTS qc_widgets")
	mustExec(t, db, "DROP SCHEMA IF EXISTS qc_colls CASCADE")
	mustExec(t, db, `DROP COLLATION IF EXISTS "qc.bare"`)
	mustExec(t, db, `DROP COLLATION IF EXISTS qc_pub_ci`)
	mustExec(t, db, `CREATE COLLATION "qc.bare" (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`)
	mustExec(t, db, `CREATE COLLATION qc_pub_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`)
	mustExec(t, db, "CREATE SCHEMA qc_colls")
	for name, locale := range qcCollations {
		deterministic := "false"
		if strings.HasPrefix(name, "cs") {
			deterministic = "true"
		}
		mustExec(t, db, `CREATE COLLATION qc_colls."`+name+`" (provider = icu, locale = '`+locale+`', deterministic = `+deterministic+`)`)
	}
	return e, db
}

// qcColl is the collation name of qc_colls, none for "", and for "qc.bare"
// that collation of the search path's schema, named bare.
func qcColl(name string) pg.Collation {
	switch name {
	case "":
		return pg.Collation{}
	case "qc.bare":
		return pg.Collation{Name: name}
	}
	return pg.Collation{Schema: "qc_colls", Name: name}
}

// qcShop is acme/shop at gen: qc_users (id, email VARCHAR(40) NOT NULL
// under users) with the unique index qc_users_email, and qc_orders (id,
// user_email VARCHAR(40) under orders) with the foreign key qc_orders_user
// to it; each collation in qc_colls, none for "".
func qcShop(gen int, users, orders string) migrate.Contribution {
	return qcShopWith(gen, qcColl(users), qcColl(orders))
}

// qcShopWith is qcShop with each column's collation given as declared, none
// for the zero Collation.
func qcShopWith(gen int, users, orders pg.Collation) migrate.Contribution {
	u, o := fkUsersT("qc"), fkOrdersT("qc")
	uid, email := sqlb.Col[int64](u, "id"), sqlb.Col[string](u, "email")
	oid, ref := sqlb.Col[int64](o, "id"), sqlb.Col[string](o, "user_email")
	vc := ddl.RawType[string]("VARCHAR(40)")
	uc := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(uid)}
	oc := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(oid), pg.ForeignKey(ddl.TableConstraint{Table: o, Name: "qc_orders_user"}, pg.RefPair(ref, email))}
	if users.Name != "" {
		uc = append(uc, pg.ColumnCollation(email, users))
	}
	if orders.Name != "" {
		oc = append(oc, pg.ColumnCollation(ref, orders))
	}
	ut := pg.CreateTable(u).Columns([]ddl.ColumnSpec{ddl.Column(uid), ddl.Column(email).As(vc)}).Clause(uc...).
		Index(pg.CreateIndex(pg.Index{Name: "qc_users_email"}, u).Unique().OnColumns(email))
	ot := pg.CreateTable(o).Columns([]ddl.ColumnSpec{ddl.Column(oid), ddl.Column(ref).As(vc)}).Clause(oc...)
	return migrate.Contribution{Owner: "acme/shop", Generation: gen, Tables: []migrate.Table{ut, ot}}
}

// qcWidgets is acme/widgets at gen: qc_widgets (id, tenant, name of the
// type typ under coll in qc_colls) with the unique index
// qc_widgets_name_tenant on (name, tenant).
func qcWidgets(gen int, typ, coll string) migrate.Contribution {
	w := sqlb.Table{Name: "qc_widgets"}
	id, tenant, name := sqlb.Col[int64](w, "id"), sqlb.Col[int64](w, "tenant"), sqlb.Col[string](w, "name")
	clauses := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(id)}
	if coll != "" {
		clauses = append(clauses, pg.ColumnCollation(name, qcColl(coll)))
	}
	table := pg.CreateTable(w).Columns([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(tenant), ddl.Column(name).As(ddl.RawType[string](typ))}).Clause(clauses...).
		Index(pg.CreateIndex(pg.Index{Name: "qc_widgets_name_tenant"}, w).Unique().OnColumns(name, tenant))
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
}

// qcRunner applies one generation after another, in Auto or in versioned
// mode, where each generation is a file written by Diff from the files
// before it and applied by Up.
type qcRunner struct {
	t         *testing.T
	db        *sql.DB
	cfg       migrate.Config
	versioned bool
	dir       migrate.Directory
}

// run applies c, the next generation, or in versioned mode the files up to
// it, writing its file the first time it is asked for.
func (r *qcRunner) run(c migrate.Contribution) error {
	r.t.Helper()
	ctx := context.Background()
	if !r.versioned {
		_, err := migrate.Auto(ctx, r.db, r.cfg, c)
		return err
	}
	if len(r.dir.Files) < c.Generation {
		at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC).Add(time.Duration(c.Generation) * time.Hour)
		f, err := migrate.Diff(ctx, r.cfg, r.dir, migrate.DiffOptions{Name: "qc", Now: at}, c)
		if err != nil {
			r.t.Fatalf("Diff at generation %d: %v", c.Generation, err)
		}
		r.dir.Files = append(slices.Clone(r.dir.Files), f)
	}
	_, err := migrate.Up(ctx, r.db, r.cfg, r.dir, migrate.UpOptions{})
	return err
}

// qcCollationOf is table.column's collation as Postgres's catalogue names
// it, schema.name, or "default".
func qcCollationOf(t *testing.T, db *sql.DB, table, column string) string {
	t.Helper()
	return scalarOf(t, db, `SELECT coalesce(n.nspname || '.' || c.collname, 'default') FROM pg_attribute a
		LEFT JOIN pg_collation c ON c.oid = a.attcollation AND a.attcollation <> 100
		LEFT JOIN pg_namespace n ON n.oid = c.collnamespace
		WHERE a.attrelid = '`+table+`'::regclass AND a.attname = '`+column+`'`)
}

// TestChangeAlterCollation_PostgresQualifiedCollation changes the collation
// of a column a foreign key joins, and of its partner with it, to a
// collation qualified by its schema, under a plain name and under one
// holding a dot, in Auto and in versioned mode:
//
//  1. both to qc_colls.ci, case-insensitive: one change in one transaction,
//     after which an order 'ALICE@…' finds 'alice@…';
//  2. both to qc_colls.cs, case-sensitive: refused by the orphan check, which
//     compares under the qualified collation, naming that order;
//  3. the order removed: made.
func TestChangeAlterCollation_PostgresQualifiedCollation(t *testing.T) {
	for _, suffix := range []string{"", ".v1"} {
		for _, versioned := range []bool{false, true} {
			t.Run("name "+map[string]string{"": "plain", ".v1": "with a dot"}[suffix]+"/"+map[bool]string{false: "auto", true: "versioned"}[versioned], func(t *testing.T) {
				e, db := qcDB(t)
				r := &qcRunner{t: t, db: db, cfg: autoConfig(e, "qc"), versioned: versioned, dir: migrate.Directory{Engine: migrate.Engine(e.name)}}
				ci, cs := "ci"+suffix, "cs"+suffix
				if err := r.run(qcShop(1, "", "")); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, "INSERT INTO qc_users (id, email) VALUES (1, 'alice@example.com')")
				mustExec(t, db, "INSERT INTO qc_orders (id, user_email) VALUES (1, 'alice@example.com')")

				if err := r.run(qcShop(2, ci, ci)); err != nil {
					t.Fatalf("both columns to qc_colls.%q: %v", ci, err)
				}
				want := "qc_colls." + ci
				if u, o := qcCollationOf(t, db, "qc_users", "email"), qcCollationOf(t, db, "qc_orders", "user_email"); u != want || o != want {
					t.Fatalf("the collations are %s/%s, want %s on both", u, o, want)
				}
				mustExec(t, db, "INSERT INTO qc_orders (id, user_email) VALUES (2, 'ALICE@example.com')")

				err := r.run(qcShop(3, cs, cs))
				if !errors.Is(err, migrate.ErrOrphanRows) || !strings.Contains(err.Error(), `"ALICE@example.com"`) {
					t.Fatalf("both columns to qc_colls.%q over an order matching only without case: %v, want ErrOrphanRows naming it", cs, err)
				}
				mustExec(t, db, "DELETE FROM qc_orders WHERE id = 2")
				if err := r.run(qcShop(3, cs, cs)); err != nil {
					t.Fatalf("both columns to qc_colls.%q, the order removed: %v", cs, err)
				}
				want = "qc_colls." + cs
				if u, o := qcCollationOf(t, db, "qc_users", "email"), qcCollationOf(t, db, "qc_orders", "user_email"); u != want || o != want {
					t.Fatalf("the collations are %s/%s, want %s on both", u, o, want)
				}
				if err := migrate.Check(context.Background(), db, r.cfg, qcShop(3, cs, cs)); err != nil {
					t.Fatalf("after the changes: %v", err)
				}
			})
		}
	}
}

// TestChangeAlterCollation_PostgresQualifiedCollationAlone changes one
// column's collation, under a unique index, to a qualified collation, then
// widens its type, which restates the collation, in Auto and in versioned
// mode, under a plain name and under one holding a dot: each statement
// writes the collation as two identifiers, and the column keeps it. A
// collation named bare whose name holds a dot, "qc.bare" in the search
// path's schema, stays one identifier, which splitting the description's
// text at its dot would have broken.
func TestChangeAlterCollation_PostgresQualifiedCollationAlone(t *testing.T) {
	for _, suffix := range []string{"", ".v1", "bare"} {
		for _, versioned := range []bool{false, true} {
			t.Run("name "+map[string]string{"": "plain", ".v1": "with a dot", "bare": "bare with a dot"}[suffix]+"/"+map[bool]string{false: "auto", true: "versioned"}[versioned], func(t *testing.T) {
				e, db := qcDB(t)
				cfg := autoConfig(e, "qc")
				cfg.AllowTypeChange = true
				r := &qcRunner{t: t, db: db, cfg: cfg, versioned: versioned, dir: migrate.Directory{Engine: migrate.Engine(e.name)}}
				ci, want := "ci"+suffix, "qc_colls.ci"+suffix
				if suffix == "bare" {
					ci, want = "qc.bare", "public.qc.bare"
				}
				if err := r.run(qcWidgets(1, "VARCHAR(40)", "")); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, "INSERT INTO qc_widgets (id, tenant, name) VALUES (1, 1, 'Alice'), (2, 2, 'alice')")
				if err := r.run(qcWidgets(2, "VARCHAR(40)", ci)); err != nil {
					t.Fatalf("name to %s: %v", want, err)
				}
				if got := qcCollationOf(t, db, "qc_widgets", "name"); got != want {
					t.Fatalf("the collation is %s, want %s", got, want)
				}
				if err := r.run(qcWidgets(3, "VARCHAR(80)", ci)); err != nil {
					t.Fatalf("name widened to VARCHAR(80) under %s: %v", want, err)
				}
				if got := qcCollationOf(t, db, "qc_widgets", "name"); got != want {
					t.Fatalf("after the type change the collation is %s, want %s", got, want)
				}
				if got := scalarOf(t, db, "SELECT character_maximum_length FROM information_schema.columns WHERE table_name = 'qc_widgets' AND column_name = 'name'"); got != "80" {
					t.Fatalf("the column's length is %s, want 80", got)
				}
				if _, err := db.Exec("INSERT INTO qc_widgets (id, tenant, name) VALUES (3, 1, 'ALICE')"); err == nil {
					t.Fatal("the unique index accepted 'ALICE' of tenant 1 beside 'Alice' under a case-insensitive collation")
				}
			})
		}
	}
}

// TestChangeAlterCollation_PostgresPartnerSpelledOtherwise changes the
// collation of a column a foreign key joins, and of its partner with it, when
// the two declarations spell one collation two ways: one qualified by its
// schema, the other bare, which the search path resolves to the same
// collation, in Auto and in versioned mode. The two columns are one change,
// in one transaction, the key dropped and added again. Until 2026-12-12 the
// planner compared the two declared texts lower-cased, judged "public.ci" and
// "ci" two collations and changed each column alone: Postgres 17 accepted
// that, two changes, and 18 refused the first one (42P21), since a key whose
// sides differ where one is nondeterministic cannot be implemented.
//
//   - qc_pub_ci, nondeterministic, in the default schema: users declares it
//     as public.qc_pub_ci, orders bare, then the reverse back to none and to
//     it again;
//   - "C", which pg_catalog holds and the search path searches first: users
//     declares pg_catalog.C, orders bare C.
func TestChangeAlterCollation_PostgresPartnerSpelledOtherwise(t *testing.T) {
	pub := pg.Collation{Schema: "public", Name: "qc_pub_ci"}
	bare := pg.Collation{Name: "qc_pub_ci"}
	sysC := pg.Collation{Schema: "pg_catalog", Name: "C"}
	bareC := pg.Collation{Name: "C"}
	for _, c := range []struct {
		name          string
		users, orders pg.Collation
		want          string
		caseSensitive bool
	}{
		{"default schema, users qualified", pub, bare, "public.qc_pub_ci", false},
		{"default schema, orders qualified", bare, pub, "public.qc_pub_ci", false},
		{"pg_catalog", sysC, bareC, "pg_catalog.C", true},
	} {
		for _, versioned := range []bool{false, true} {
			t.Run(c.name+"/"+map[bool]string{false: "auto", true: "versioned"}[versioned], func(t *testing.T) {
				e, db := qcDB(t)
				r := &qcRunner{t: t, db: db, cfg: autoConfig(e, "qc"), versioned: versioned, dir: migrate.Directory{Engine: migrate.Engine(e.name)}}
				if err := r.run(qcShopWith(1, pg.Collation{}, pg.Collation{})); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, "INSERT INTO qc_users (id, email) VALUES (1, 'alice@example.com')")
				mustExec(t, db, "INSERT INTO qc_orders (id, user_email) VALUES (1, 'alice@example.com')")

				next := qcShopWith(2, c.users, c.orders)
				if !versioned {
					changes, err := migrate.PlanDB(context.Background(), db, r.cfg, next)
					if err != nil {
						t.Fatalf("PlanDB: %v", err)
					}
					var kinds []migrate.ChangeKind
					for _, ch := range changes {
						kinds = append(kinds, ch.Kind)
					}
					if n := qcCollationChanges(kinds); n != 1 {
						t.Fatalf("the plan holds %d collation changes, want the two columns in one: %v", n, changes)
					}
				}
				if err := r.run(next); err != nil {
					t.Fatalf("both columns to %s, spelled two ways: %v", c.want, err)
				}
				if versioned {
					var kinds []migrate.ChangeKind
					for _, op := range r.dir.Files[len(r.dir.Files)-1].Ops {
						kinds = append(kinds, op.Kind)
					}
					if n := qcCollationChanges(kinds); n != 1 {
						t.Fatalf("the file holds %d collation changes, want the two columns in one", n)
					}
				}
				if u, o := qcCollationOf(t, db, "qc_users", "email"), qcCollationOf(t, db, "qc_orders", "user_email"); u != c.want || o != c.want {
					t.Fatalf("the collations are %s/%s, want %s on both", u, o, c.want)
				}
				if !c.caseSensitive {
					mustExec(t, db, "INSERT INTO qc_orders (id, user_email) VALUES (2, 'ALICE@example.com')")
				}
				if err := migrate.Check(context.Background(), db, r.cfg, next); err != nil {
					t.Fatalf("after the change: %v", err)
				}

				// Both again, to qc_colls.ci: the partner's collation, as
				// the plan reads or (versioned) describes it, is the planned
				// column's spelled the other way, which is the collation the
				// change starts from, not one changed outside the definitions.
				third := qcShopWith(3, qcColl("ci"), qcColl("ci"))
				if err := r.run(third); err != nil {
					t.Fatalf("both columns on to qc_colls.ci: %v", err)
				}
				if u, o := qcCollationOf(t, db, "qc_users", "email"), qcCollationOf(t, db, "qc_orders", "user_email"); u != "qc_colls.ci" || o != "qc_colls.ci" {
					t.Fatalf("the collations are %s/%s, want qc_colls.ci on both", u, o)
				}
				if err := migrate.Check(context.Background(), db, r.cfg, third); err != nil {
					t.Fatalf("after the second change: %v", err)
				}
			})
		}
	}
}

// TestChangeAlterCollation_PostgresRespelledIsNoChange declares a column's
// collation one way and then another way that names the same collation, in
// Auto and in versioned mode: bare and then qualified by the default schema,
// the reverse, and "C" and then "pg_catalog.C". Nothing changes in either
// mode, and the run records the new spelling. Until 2026-12-12 Auto planned
// nothing, reading the column's qualified collation, while a versioned diff,
// which reads no database and describes the column from the text its files
// last declared, wrote a breaking alter collation change that rebuilt every
// index on the column to give it the collation it had: the state did not
// record a collation's schema, so the two spellings could not be told from
// two collations.
func TestChangeAlterCollation_PostgresRespelledIsNoChange(t *testing.T) {
	for _, c := range []struct {
		name          string
		before, after pg.Collation
		want          string
	}{
		{"bare, then qualified", pg.Collation{Name: "qc_pub_ci"}, pg.Collation{Schema: "public", Name: "qc_pub_ci"}, "public.qc_pub_ci"},
		{"qualified, then bare", pg.Collation{Schema: "public", Name: "qc_pub_ci"}, pg.Collation{Name: "qc_pub_ci"}, "public.qc_pub_ci"},
		{"C, then pg_catalog.C", pg.Collation{Name: "C"}, pg.Collation{Schema: "pg_catalog", Name: "C"}, "pg_catalog.C"},
		{"pg_catalog.C, then C", pg.Collation{Schema: "pg_catalog", Name: "C"}, pg.Collation{Name: "C"}, "pg_catalog.C"},
	} {
		for _, versioned := range []bool{false, true} {
			t.Run(c.name+"/"+map[bool]string{false: "auto", true: "versioned"}[versioned], func(t *testing.T) {
				e, db := qcDB(t)
				r := &qcRunner{t: t, db: db, cfg: autoConfig(e, "qc"), versioned: versioned, dir: migrate.Directory{Engine: migrate.Engine(e.name)}}
				if err := r.run(qcShopWith(1, c.before, c.before)); err != nil {
					t.Fatal(err)
				}
				next := qcShopWith(2, c.after, c.after)
				var kinds []migrate.ChangeKind
				if !versioned {
					changes, err := migrate.PlanDB(context.Background(), db, r.cfg, next)
					if err != nil {
						t.Fatalf("PlanDB: %v", err)
					}
					for _, ch := range changes {
						kinds = append(kinds, ch.Kind)
					}
				}
				if err := r.run(next); err != nil {
					t.Fatalf("respelled: %v", err)
				}
				if versioned {
					for _, op := range r.dir.Files[len(r.dir.Files)-1].Ops {
						kinds = append(kinds, op.Kind)
					}
				}
				if n := qcCollationChanges(kinds); n != 0 {
					t.Fatalf("respelling one collation planned %d collation changes, want none", n)
				}
				if u, o := qcCollationOf(t, db, "qc_users", "email"), qcCollationOf(t, db, "qc_orders", "user_email"); u != c.want || o != c.want {
					t.Fatalf("the collations are %s/%s, want %s on both", u, o, c.want)
				}
				if err := migrate.Check(context.Background(), db, r.cfg, next); err != nil {
					t.Fatalf("after the respelling: %v", err)
				}
			})
		}
	}
}

// qcCollationChanges counts the collation changes among kinds.
func qcCollationChanges(kinds []migrate.ChangeKind) int {
	n := 0
	for _, k := range kinds {
		if k == migrate.ChangeAlterCollation {
			n++
		}
	}
	return n
}
