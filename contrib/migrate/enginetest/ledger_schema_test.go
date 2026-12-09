package enginetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The ledger in a schema of its own (LedgerConfig.Schema): a library whose
// tables live in schema app keeps the ledger beside them, so the role that
// runs Auto needs CREATE on that schema only, which is all the library's
// start-up needed before it moved to auto mode. Each engine case runs as a
// role or user with rights on the named schema alone, first without Schema,
// which fails where the role may not create the ledger, then with it.

// suffix is a random name part, so cases on one server never share a role,
// a user, a schema or a database.
func suffix(t *testing.T) string {
	t.Helper()
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

// TestLedgerSchema_Postgres runs Auto as a role with USAGE and CREATE on its
// schema app_<suffix> and USAGE alone on the schema its search path names:
// without LedgerConfig.Schema the ledger would be created in the search path
// schema and the run fails on the privilege; with it the ledger, its rows and
// the owner's tables are all in app, a second run writes nothing, and
// PlanDB, Check and Inspect read the same ledger.
func TestLedgerSchema_Postgres(t *testing.T) {
	// A deadline, so a run that cannot find its ledger fails here rather
	// than planning again until the test binary's timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	admin, db, app, home := pgSchemaRole(t)

	leases := sqlb.Table{Schema: app, Name: "leases"}
	key, holder := sqlb.Col[string](leases, "key"), sqlb.Col[string](leases, "holder")
	c := migrate.Contribution{Owner: "acme/leases", Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres}, Tables: []migrate.Table{
		pg.CreateTable(leases).Column(ddl.Column(key), ddl.Column(holder)).Clause(pg.PrimaryKey(key)).
			Index(pg.CreateIndex(pg.Index{Schema: app, Name: "leases_by_holder"}, leases).OnColumns(holder)),
	}}

	if _, err := migrate.Auto(ctx, db, migrate.Config{Dialect: pg.Dialect{}}, c); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("Auto with the ledger in the search path: %v, want permission denied", err)
	}
	cfg := migrate.Config{Dialect: pg.Dialect{}, Ledger: migrate.LedgerConfig{Schema: app}, Clock: fixedClock}
	res, err := migrate.Auto(ctx, db, cfg, c)
	if err != nil {
		t.Fatalf("Auto with the ledger in %s: %v", app, err)
	}
	if len(res.Applied) != 1 {
		t.Errorf("applied %d changes, want the table's one:\n%s", len(res.Applied), res.Applied.Text())
	}
	var inApp, inHome bool
	if err := admin.QueryRow("SELECT to_regclass($1) IS NOT NULL, to_regclass($2) IS NOT NULL", app+".sqlb_migrations", home+".sqlb_migrations").Scan(&inApp, &inHome); err != nil {
		t.Fatal(err)
	}
	if !inApp || inHome {
		t.Errorf("the ledger is in %s: %v, in %s: %v; want %s only", app, inApp, home, inHome, app)
	}
	var rows int
	if err := admin.QueryRow("SELECT count(*) FROM " + app + ".sqlb_migrations WHERE owner = 'acme/leases'").Scan(&rows); err != nil || rows != 2 {
		t.Errorf("the ledger in %s holds %d rows of acme/leases (%v), want the change and the state", app, rows, err)
	}

	again, err := migrate.Auto(ctx, db, cfg, c)
	if err != nil || len(again.Applied) != 0 {
		t.Errorf("a second Auto: %v, applied:\n%s", err, again.Applied.Text())
	}
	if err := migrate.Check(ctx, db, cfg, c); err != nil {
		t.Errorf("Check: %v", err)
	}
	st, err := migrate.Inspect(ctx, db, cfg, c)
	if err != nil || len(st) != 1 || st[0].Recorded != 1 || len(st[0].Pending) != 0 {
		t.Errorf("Inspect: %+v (%v), want acme/leases recorded at generation 1 with nothing pending", st, err)
	}
	if plan, err := migrate.PlanDB(ctx, db, cfg, c); err != nil || len(plan) != 0 {
		t.Errorf("PlanDB: %v (%v), want nothing", plan.Text(), err)
	}
	if adopted, err := migrate.AdoptLedger(ctx, db, migrate.Config{Dialect: pg.Dialect{}, Ledger: cfg.Ledger, Legacy: []migrate.LegacyLedger{{Owner: "acme/leases"}}}); err != nil || len(adopted) != 0 {
		t.Errorf("AdoptLedger in place on the ledger in %s: %v (%v), want nothing to adopt", app, adopted, err)
	}
}

// pgSchemaRole is a pool logged in as a role of its own with USAGE and CREATE
// on schema app_<suffix> and USAGE alone on home_<suffix>, which its search
// path names, beside the DSN's own pool, admin; the role, both schemas and
// everything in them are dropped when the test ends. It skips when the DSN's
// role cannot create roles or the DSN is not a URL.
func pgSchemaRole(t *testing.T) (admin, db *sql.DB, app, home string) {
	t.Helper()
	admin = openEnv(t, "pgx", "SQLB_PG_DSN")
	dsn := os.Getenv("SQLB_PG_DSN")
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Skip("SKIPPED, NOT PASSED: SQLB_PG_DSN is not a postgres:// URL, so the case cannot log in as a role of its own")
	}
	s := suffix(t)
	role := "sqlbrole_" + s
	app, home = "app_"+s, "home_"+s
	for _, q := range []string{
		"CREATE ROLE " + role + " LOGIN PASSWORD 'sqlb'",
		"CREATE SCHEMA " + app,
		"CREATE SCHEMA " + home,
		"GRANT USAGE, CREATE ON SCHEMA " + app + " TO " + role,
		"GRANT USAGE ON SCHEMA " + home + " TO " + role,
		"ALTER ROLE " + role + " SET search_path = " + home,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Skipf("SKIPPED, NOT PASSED: the DSN's role cannot set up a role of its own (%s): %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{"DROP SCHEMA IF EXISTS " + app + " CASCADE", "DROP SCHEMA IF EXISTS " + home + " CASCADE", "DROP OWNED BY " + role, "DROP ROLE IF EXISTS " + role} {
			_, _ = admin.Exec(q)
		}
	})
	u.User = url.UserPassword(role, "sqlb")
	db, err = sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var mayCreate bool
	if err := db.QueryRow("SELECT has_schema_privilege(current_schema(), 'CREATE')").Scan(&mayCreate); err != nil || mayCreate {
		t.Fatalf("the role may create in its search path schema (%v): the case would prove nothing", err)
	}
	return admin, db, app, home
}

// TestLedgerSchema_PostgresPrefixedWithLegacy is the shape a store with a
// table prefix under a schema of its own takes: the ledger
// <prefix>sqlb_migrations in that schema, the lock key every earlier release
// took (<schema>.<prefix>migrate, held by another session here so the run
// must wait for exactly that key), and its numbered history copied from its
// old ledger <prefix>migrations in the same schema, checked against Known.
// The role may create in that schema alone.
func TestLedgerSchema_PostgresPrefixedWithLegacy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	admin, db, app, _ := pgSchemaRole(t)
	initial := migrate.Migration{Owner: "acme/wf", Name: "001_initial", Script: ddl.Script{{SQL: "CREATE TABLE " + app + ".wf_runs (id bigint NOT NULL PRIMARY KEY, state text NOT NULL)", Transactional: true}}}
	for _, q := range []string{
		initial.Script[0].SQL,
		"CREATE TABLE " + app + ".wf_migrations (owner text NOT NULL, name text NOT NULL, checksum text NOT NULL, applied_at text NOT NULL, PRIMARY KEY (owner, name))",
		"INSERT INTO " + app + ".wf_migrations VALUES ('acme/wf', '001_initial', '" + migrate.Checksum(initial.Script) + "', '2026-11-01T10:00:00Z')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	runs := sqlb.Table{Schema: app, Name: "wf_runs"}
	id, state := sqlb.Col[int64](runs, "id"), sqlb.Col[string](runs, "state")
	c := migrate.Contribution{Owner: "acme/wf", Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres}, Tables: []migrate.Table{
		pg.CreateTable(runs).Column(ddl.Column(id), ddl.Column(state)).Clause(pg.PrimaryKey(id)),
	}}
	key := app + ".wf_migrate"
	cfg := migrate.Config{
		Dialect: pg.Dialect{}, Clock: fixedClock,
		Ledger: migrate.LedgerConfig{Schema: app, Table: "wf_sqlb_migrations", Lock: migrate.LockConfig{Name: key}},
		Legacy: []migrate.LegacyLedger{{Schema: app, Table: "wf_migrations", Owner: "acme/wf", Known: []migrate.Migration{initial}}},
	}

	st, err := migrate.Inspect(ctx, db, cfg, c)
	if err != nil || len(st) != 1 || len(st[0].Adopting) != 1 || len(st[0].Pending) != 0 {
		t.Fatalf("Inspect before the switch: %+v (%v), want 001_initial adopting and nothing pending", st, err)
	}

	held, err := admin.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.ExecContext(ctx, "SELECT pg_advisory_lock($1)", migrate.AdvisoryKey(key)); err != nil {
		t.Fatal(err)
	}
	waiting := cfg
	waiting.Ledger.Lock.Wait = migrate.LockNoWait
	if _, err := migrate.Auto(ctx, db, waiting, c); !errors.Is(err, migrate.ErrLocked) {
		t.Errorf("Auto while another session holds %s: %v, want ErrLocked", key, err)
	}
	_, _ = held.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", migrate.AdvisoryKey(key))
	_ = held.Close()

	res, err := migrate.Auto(ctx, db, cfg, c)
	if err != nil {
		t.Fatalf("Auto: %v", err)
	}
	if len(res.Applied) != 0 || len(res.Adopted) != 1 || res.Adopted[0].From != app+".wf_migrations" {
		t.Errorf("Auto applied %d and adopted %+v, want nothing applied and 001_initial adopted from %s.wf_migrations", len(res.Applied), res.Adopted, app)
	}
	var detail string
	if err := admin.QueryRow("SELECT detail FROM " + app + ".wf_sqlb_migrations WHERE owner = 'acme/wf' AND name = '001_initial' AND kind = 'baseline'").Scan(&detail); err != nil || detail != "adopted from "+app+".wf_migrations" {
		t.Errorf("the baseline row in %s.wf_sqlb_migrations: %q (%v)", app, detail, err)
	}
	var oldRows int
	if err := admin.QueryRow("SELECT count(*) FROM " + app + ".wf_migrations").Scan(&oldRows); err != nil || oldRows != 1 {
		t.Errorf("the old ledger holds %d rows (%v), want its one row, untouched", oldRows, err)
	}
	if again, err := migrate.Auto(ctx, db, cfg, c); err != nil || len(again.Applied) != 0 || len(again.Adopted) != 0 {
		t.Errorf("a second Auto: %v, applied %d, adopted %d", err, len(again.Applied), len(again.Adopted))
	}
	if err := migrate.Check(ctx, db, cfg, c); err != nil {
		t.Errorf("Check: %v", err)
	}
	// The old ledger's end and the way back, spelt schema.table as
	// AdoptedRow.From spells it, by the role with rights on app alone.
	source := app + ".wf_migrations"
	if found, err := migrate.DropLedgerSource(ctx, db, cfg, source); err != nil || found != (migrate.SourceLedger{Table: source, There: true, Rows: 1}) {
		t.Errorf("dropping %s found %+v: %v", source, found, err)
	}
	if rows, err := migrate.SplitLedger(ctx, db, cfg, source); err != nil || len(rows) != 1 || rows[0] != (migrate.CompletedRow{Owner: "acme/wf", Name: "001_initial", Into: source}) {
		t.Errorf("splitting into %s wrote %+v: %v", source, rows, err)
	}
	var back string
	if err := admin.QueryRow("SELECT owner || ' ' || name || ' ' || checksum || ' ' || applied_at FROM " + source).Scan(&back); err != nil || back != "acme/wf 001_initial "+migrate.Checksum(initial.Script)+" 2026-11-01T10:00:00Z" {
		t.Errorf("%s after the split: %q (%v), want the row as it was", source, back, err)
	}
}

// TestLedgerSchema_MySQL runs Auto as a user with rights on database
// app_<suffix> alone, connected with no default database: without
// LedgerConfig.Schema the ledger has nowhere to go and the run fails; with it
// the ledger, its rows and the owner's table are all in that database, the
// rows of an old ledger in the same database are copied (LegacyLedger.Schema),
// a second run writes nothing, and Check reads the same ledger.
func TestLedgerSchema_MySQL(t *testing.T) {
	// A deadline, so a run that cannot find its ledger fails here rather
	// than planning again until the test binary's timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	admin := openEnv(t, "mysql", "SQLB_MYSQL_DSN")
	conf, err := gomysql.ParseDSN(os.Getenv("SQLB_MYSQL_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	s := suffix(t)
	user, app := "sqlbuser_"+s, "app_"+s
	for _, q := range []string{
		"CREATE DATABASE " + app,
		"CREATE USER '" + user + "'@'%' IDENTIFIED BY 'sqlb'",
		"GRANT ALL ON " + app + ".* TO '" + user + "'@'%'",
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Skipf("SKIPPED, NOT PASSED: the DSN's user cannot set up a user of its own (%s): %v", q, err)
		}
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + app)
		_, _ = admin.Exec("DROP USER IF EXISTS '" + user + "'@'%'")
	})
	conf.User, conf.Passwd, conf.DBName = user, "sqlb", ""
	db, err := sql.Open("mysql", conf.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	leases := sqlb.Table{Schema: app, Name: "leases"}
	key, holder := sqlb.Col[string](leases, "lease_key"), sqlb.Col[string](leases, "holder")
	c := migrate.Contribution{Owner: "acme/leases", Generation: 1, Tables: []migrate.Table{
		mysql.CreateTable(leases).Column(ddl.Column(key).As(ddl.RawType[string]("VARCHAR(100)")), ddl.Column(holder).As(ddl.RawType[string]("VARCHAR(100)"))).Clause(mysql.PrimaryKey(key)),
	}}
	if _, err := migrate.Auto(ctx, db, migrate.Config{Dialect: mysql.Dialect{}}, c); err == nil || !strings.Contains(err.Error(), "No database selected") {
		t.Fatalf("Auto with no database for the ledger: %v, want No database selected", err)
	}
	// The module's old ledger, in the same database, recorded a migration
	// the contribution no longer lists; the run copies it as a baseline row.
	for _, q := range []string{
		"CREATE TABLE " + app + ".old_migrations (owner VARCHAR(100) NOT NULL, name VARCHAR(100) NOT NULL, checksum VARCHAR(100) NOT NULL, applied_at VARCHAR(40) NOT NULL, PRIMARY KEY (owner, name))",
		"INSERT INTO " + app + ".old_migrations VALUES ('acme/leases', '001_seed', 'abc', '2026-11-01T10:00:00Z')",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cfg := migrate.Config{Dialect: mysql.Dialect{}, Ledger: migrate.LedgerConfig{Schema: app}, Clock: fixedClock,
		Legacy: []migrate.LegacyLedger{{Schema: app, Table: "old_migrations", Owner: "acme/leases"}}}
	res, err := migrate.Auto(ctx, db, cfg, c)
	if err != nil {
		t.Fatalf("Auto with the ledger in %s: %v", app, err)
	}
	if len(res.Applied) != 1 || len(res.Adopted) != 1 || res.Adopted[0].From != app+".old_migrations" {
		t.Errorf("applied %d changes and adopted %+v, want the table's one change and 001_seed from %s.old_migrations:\n%s", len(res.Applied), res.Adopted, app, res.Applied.Text())
	}
	var rows int
	if err := admin.QueryRow("SELECT count(*) FROM " + app + ".sqlb_migrations WHERE owner = 'acme/leases'").Scan(&rows); err != nil || rows != 3 {
		t.Errorf("the ledger in %s holds %d rows of acme/leases (%v), want the baseline, the change and the state", app, rows, err)
	}
	var elsewhere int
	if err := admin.QueryRow("SELECT count(*) FROM information_schema.tables WHERE table_name = 'sqlb_migrations' AND table_schema = DATABASE()").Scan(&elsewhere); err != nil || elsewhere != 0 {
		t.Errorf("a ledger in the admin connection's database: %d (%v)", elsewhere, err)
	}
	again, err := migrate.Auto(ctx, db, cfg, c)
	if err != nil || len(again.Applied) != 0 {
		t.Errorf("a second Auto: %v, applied:\n%s", err, again.Applied.Text())
	}
	if err := migrate.Check(ctx, db, cfg, c); err != nil {
		t.Errorf("Check: %v", err)
	}
	// The old ledger's end and the way back, spelt database.table as
	// AdoptedRow.From spells it, by the user with rights on app alone.
	source := app + ".old_migrations"
	if found, err := migrate.DropLedgerSource(ctx, db, cfg, source); err != nil || found != (migrate.SourceLedger{Table: source, There: true, Rows: 1}) {
		t.Errorf("dropping %s found %+v: %v", source, found, err)
	}
	if rows, err := migrate.SplitLedger(ctx, db, cfg, source); err != nil || len(rows) != 1 || rows[0] != (migrate.CompletedRow{Owner: "acme/leases", Name: "001_seed", Into: source}) {
		t.Errorf("splitting into %s wrote %+v: %v", source, rows, err)
	}
	var back string
	if err := admin.QueryRow("SELECT CONCAT_WS(' ', owner, name, checksum, applied_at) FROM " + source).Scan(&back); err != nil || back != "acme/leases 001_seed abc 2026-11-01T10:00:00Z" {
		t.Errorf("%s after the split: %q (%v), want the row as it was", source, back, err)
	}
}

// TestLedgerSchema_SQLiteIsRefused pins that a LedgerConfig.Schema on SQLite
// is refused before the database is touched: the file is never written.
func TestLedgerSchema_SQLiteIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	w := sqlb.Table{Name: "widgets"}
	c := migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{sqliteddl.CreateTable(w).Column(ddl.Column(sqlb.Col[int64](w, "id")))}}
	_, err = migrate.Auto(t.Context(), db, migrate.Config{Dialect: sqliteddl.Dialect{}, Ledger: migrate.LedgerConfig{Schema: "aux"}}, c)
	if !errors.Is(err, migrate.ErrInvalid) || !strings.Contains(err.Error(), "SQLite has no schemas") {
		t.Fatalf("Auto with a ledger schema on SQLite: %v, want ErrInvalid", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the database file exists after the refusal: %v", err)
	}
}
