package enginetest

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// The engine cases of the extension phase, through Auto on Postgres: an
// extension the application declares (Config.Extensions) and the database
// lacks is created before any owner's tables, which may use its types, and
// recorded under the ledger owner "app"; one the database has where and as
// declared is left alone; one in another schema, or below AtLeast, refuses
// the run before any owner; and a role that may not create one stops the run
// with ErrExtensionPrivilege and the statement to run. Each case reads
// pg_extension with SQL of its own. Extensions belong to the whole database,
// not to a schema or a prefix, so each case uses extensions no other case
// and no other package's engine tests create, and drops them when it ends.

// withExtensions is a run under prefix's ledger declaring xs.
func withExtensions(prefix string, xs ...migrate.Extension) migrate.Config {
	cfg := autoConfig(autoEngines()[render.DialectPostgres], prefix)
	cfg.Extensions = xs
	return cfg
}

// requiring is acme/widgets at generation 1 on Postgres requiring names:
// prefix_widgets with an id, a name and the extra columns given.
func requiring(prefix string, names []string, extra ...ddl.ColumnSpec) migrate.Contribution {
	c := widgetsAt(autoEngines()[render.DialectPostgres], prefix, 1, extra...)
	c.Requires = names
	return c
}

// dropExtensions drops the extensions names now and when the test ends, and
// fails the test when a drop fails. A drop that failed in silence is how a
// reused database broke these cases: another package's engine tests left
// earthdistance installed, which depends on cube, so DROP EXTENSION cube was
// refused, the case found cube already there and recorded nothing. Never
// CASCADE: it would drop another package's extension or table from under it.
// Postgres refuses a drop while an object uses the extension, so a case whose
// table uses one drops that table in a cleanup registered after this call,
// which runs first.
func dropExtensions(t *testing.T, db *sql.DB, names ...string) {
	t.Helper()
	drop := func() error {
		for _, n := range names {
			if _, err := db.Exec(`DROP EXTENSION IF EXISTS ` + pg.Dialect{}.QuoteIdent(n)); err != nil {
				return fmt.Errorf("DROP EXTENSION %s: %w", n, err)
			}
		}
		return nil
	}
	if err := drop(); err != nil {
		t.Fatalf("before the case: %v", err)
	}
	t.Cleanup(func() {
		if err := drop(); err != nil {
			t.Errorf("after the case: %v", err)
		}
	})
}

// installed is the schema and version pg_extension holds for name, and
// whether it holds it.
func installed(t *testing.T, db *sql.DB, name string) (schema, version string, ok bool) {
	t.Helper()
	err := db.QueryRow(`SELECT n.nspname, e.extversion FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = $1`, name).Scan(&schema, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return schema, version, true
}

// appRow is the ledger row extension/name of prefix's ledger: its checksum,
// seq and whether its generation is NULL, and whether the row exists.
type appRow struct {
	checksum string
	seq      int64
	noGen    bool
}

// extensionRow reads extension/name's row under the owner "app".
func extensionRow(t *testing.T, db *sql.DB, prefix, name string) (appRow, bool) {
	t.Helper()
	var r appRow
	err := db.QueryRow(`SELECT checksum, seq, generation IS NULL FROM `+pg.Dialect{}.QuoteIdent(prefix+"_ledger")+
		` WHERE owner = 'app' AND name = $1 AND kind = 'extension'`, "extension/"+name).Scan(&r.checksum, &r.seq, &r.noGen)
	if errors.Is(err, sql.ErrNoRows) {
		return appRow{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

// TestChangeCreateExtension_Postgres declares three extensions: hstore, which
// the database lacks and the widgets table uses as a column type, so it is
// created before the table; isn, which an operator created already, so it is
// left alone and gets no row; and tablefunc, created and later dropped by
// hand, so the next run creates it again and moves its one row. Each row is
// extension/<name> under "app", its checksum the version pg_extension
// reports, its generation NULL; the plan afterwards is empty, and Inspect
// reports the application first.
func TestChangeCreateExtension_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xc")
	dropExtensions(t, db, "hstore", "isn", "tablefunc")
	// xc_widgets has an hstore column, so it goes before the extension.
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS xc_widgets`) })
	if _, err := db.Exec(`CREATE EXTENSION isn`); err != nil {
		t.Fatal(err)
	}
	cfg := withExtensions("xc", migrate.Extension{Name: "hstore", Schema: "public", AtLeast: "1.4"}, migrate.Extension{Name: "isn"}, migrate.Extension{Name: "tablefunc"})
	attrs := ddl.Column(sqlb.Col[*string](widgetsT("xc"), "attrs")).As(ddl.RawType[*string]("hstore"))
	widgets := requiring("xc", []string{"hstore"}, attrs)

	if text := planText(t, db, cfg, widgets); !strings.HasPrefix(text, "app\n  extension \"hstore\": create extension, in schema \"public\", version 1.4 or later\n    CREATE EXTENSION IF NOT EXISTS \"hstore\" SCHEMA \"public\"\n  extension \"tablefunc\": create extension\n") {
		t.Errorf("the plan does not start with the application's extensions:\n%s", text)
	}
	res, err := migrate.Auto(t.Context(), db, cfg, widgets)
	want := []string{`create extension extension "hstore"`, `create extension extension "tablefunc"`, `create table table "xc_widgets"`}
	if err != nil || !slices.Equal(appliedKinds(res), want) {
		t.Fatalf("applied %v, %v; want %v", appliedKinds(res), err, want)
	}
	for _, name := range []string{"hstore", "tablefunc"} {
		_, version, ok := installed(t, db, name)
		row, recorded := extensionRow(t, db, "xc", name)
		if !ok || !recorded || row.checksum != version || !row.noGen {
			t.Errorf("%s: installed %v at %q; row %v %+v, want its checksum the version and no generation", name, ok, version, recorded, row)
		}
	}
	if s, _, _ := installed(t, db, "hstore"); s != "public" {
		t.Errorf("hstore is in schema %q", s)
	}
	if _, recorded := extensionRow(t, db, "xc", "isn"); recorded {
		t.Error("isn, which the run did not create, has a row")
	}
	seedWidgets(t, e, db, "xc")
	if _, err := db.Exec(`UPDATE xc_widgets SET attrs = 'size => 2'`); err != nil {
		t.Fatal(err)
	}
	if text := planText(t, db, cfg, widgets); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
	st, err := migrate.Inspect(t.Context(), db, cfg, widgets)
	if err != nil || len(st) != 2 || st[0].Owner != "app" || len(st[0].Applied) != 2 || len(st[0].Pending) != 0 || st[0].Refusal != nil || st[1].Owner != "acme/widgets" {
		t.Fatalf("Inspect: %+v, %v; want the application first with its two rows and nothing pending", st, err)
	}

	before, _ := extensionRow(t, db, "xc", "tablefunc")
	if _, err := db.Exec(`DROP EXTENSION tablefunc`); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Check(t.Context(), db, cfg, widgets); !errors.Is(err, migrate.ErrPending) || !strings.Contains(err.Error(), `extension "tablefunc"`) {
		t.Errorf("Check with tablefunc dropped: %v, want ErrPending naming it", err)
	}
	res, err = migrate.Auto(t.Context(), db, cfg, widgets)
	if err != nil || !slices.Equal(appliedKinds(res), []string{`create extension extension "tablefunc"`}) {
		t.Fatalf("applied %v, %v; want tablefunc created again", appliedKinds(res), err)
	}
	after, recorded := extensionRow(t, db, "xc", "tablefunc")
	if _, _, ok := installed(t, db, "tablefunc"); !ok || !recorded || after.seq <= before.seq {
		t.Errorf("tablefunc installed %v; its row %v moved from seq %d to %d", ok, recorded, before.seq, after.seq)
	}
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM xc_ledger WHERE owner = 'app'`).Scan(&rows); err != nil || rows != 2 {
		t.Errorf("the application has %d rows (%v), want 2: one row per extension, updated when it is created again", rows, err)
	}
	widgetsIntact(t, e, db, "xc")
	var attrsValue string
	if err := db.QueryRow(`SELECT attrs -> 'size' FROM xc_widgets LIMIT 1`).Scan(&attrsValue); err != nil || attrsValue != "2" {
		t.Errorf("the hstore column reads %q, %v", attrsValue, err)
	}
}

// TestChangeCreateExtension_Postgres_WrongSchema pins the schema check:
// uuid-ossp, which an operator installed in public, declared in another
// schema refuses the run before any owner, naming both schemas and the
// statement that moves it, and changes nothing; declared in public, or with
// no schema, the run starts. A missing extension declared in a schema is
// created there.
func TestChangeCreateExtension_Postgres_WrongSchema(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xs")
	dropExtensions(t, db, "uuid-ossp", "seg")
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS xs_ext CASCADE`) })
	if _, err := db.Exec(`DROP SCHEMA IF EXISTS xs_ext CASCADE; CREATE SCHEMA xs_ext; CREATE EXTENSION "uuid-ossp" SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	widgets := requiring("xs", []string{"uuid-ossp"})

	_, err := migrate.Auto(t.Context(), db, withExtensions("xs", migrate.Extension{Name: "uuid-ossp", Schema: "xs_ext"}), widgets)
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), `extension "uuid-ossp": the database has it in schema "public" and Config.Extensions declares schema "xs_ext"`) ||
		!strings.Contains(err.Error(), `ALTER EXTENSION "uuid-ossp" SET SCHEMA "xs_ext"`) {
		t.Fatalf("declared in another schema: %v, want ErrRefused naming both schemas", err)
	}
	if tableExists(t, e, db, "xs_widgets") {
		t.Error("the refused run created the owner's table")
	}
	if s, _, _ := installed(t, db, "uuid-ossp"); s != "public" {
		t.Errorf("the refused run moved uuid-ossp to %q", s)
	}
	if _, err := migrate.PlanDB(t.Context(), db, withExtensions("xs", migrate.Extension{Name: "uuid-ossp", Schema: "xs_ext"}), widgets); !errors.Is(err, migrate.ErrRefused) {
		t.Errorf("PlanDB: %v, want the same refusal", err)
	}

	for _, x := range []migrate.Extension{{Name: "uuid-ossp", Schema: "public"}, {Name: "uuid-ossp"}} {
		if _, err := migrate.Auto(t.Context(), db, withExtensions("xs", x), widgets); err != nil {
			t.Fatalf("declared as %+v: %v", x, err)
		}
	}
	if !tableExists(t, e, db, "xs_widgets") {
		t.Error("the owner's table was not created once the declaration matched")
	}
	if _, recorded := extensionRow(t, db, "xs", "uuid-ossp"); recorded {
		t.Error("uuid-ossp, which the run did not create, has a row")
	}

	if _, err := migrate.Auto(t.Context(), db, withExtensions("xs", migrate.Extension{Name: "uuid-ossp"}, migrate.Extension{Name: "seg", Schema: "xs_ext"}), widgets); err != nil {
		t.Fatal(err)
	}
	if s, _, ok := installed(t, db, "seg"); !ok || s != "xs_ext" {
		t.Errorf("seg, declared in xs_ext, is installed %v in %q", ok, s)
	}
}

// TestChangeCreateExtension_Postgres_BelowAtLeast pins the version check:
// intarray installed by an operator and declared AtLeast 99 refuses the run
// before any owner, naming its version and ALTER EXTENSION UPDATE, and the
// table is not created; bloom, missing and declared AtLeast 99, is created
// and found below it in the same transaction, which rolls back, so the
// database has neither the extension nor a row; declared AtLeast its version,
// the run starts.
func TestChangeCreateExtension_Postgres_BelowAtLeast(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xv")
	dropExtensions(t, db, "intarray", "bloom")
	if _, err := db.Exec(`CREATE EXTENSION intarray`); err != nil {
		t.Fatal(err)
	}
	_, version, _ := installed(t, db, "intarray")
	widgets := requiring("xv", []string{"intarray"})

	_, err := migrate.Auto(t.Context(), db, withExtensions("xv", migrate.Extension{Name: "intarray", AtLeast: "99"}), widgets)
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), `extension "intarray": the database has version `+version+`, below the 99 Config.Extensions needs`) ||
		!strings.Contains(err.Error(), `ALTER EXTENSION "intarray" UPDATE`) {
		t.Fatalf("installed below AtLeast: %v, want ErrRefused naming the version", err)
	}
	if tableExists(t, e, db, "xv_widgets") {
		t.Error("the refused run created the owner's table")
	}

	_, err = migrate.Auto(t.Context(), db, withExtensions("xv", migrate.Extension{Name: "intarray"}, migrate.Extension{Name: "bloom", AtLeast: "99"}), widgets)
	if err == nil || !strings.Contains(err.Error(), `extension "bloom"`) || !strings.Contains(err.Error(), "below the 99 Config.Extensions needs, so nothing was created") {
		t.Fatalf("created below AtLeast: %v, want the run stopped naming the version", err)
	}
	if _, _, ok := installed(t, db, "bloom"); ok {
		t.Error("bloom, created below AtLeast, was left installed")
	}
	if _, recorded := extensionRow(t, db, "xv", "bloom"); recorded {
		t.Error("bloom, rolled back, has a row")
	}
	if tableExists(t, e, db, "xv_widgets") {
		t.Error("the stopped run created the owner's table")
	}

	if _, err := migrate.Auto(t.Context(), db, withExtensions("xv", migrate.Extension{Name: "intarray", AtLeast: version}, migrate.Extension{Name: "bloom", AtLeast: "1.0"}), widgets); err != nil {
		t.Fatalf("declared AtLeast the installed versions: %v", err)
	}
	if !tableExists(t, e, db, "xv_widgets") {
		t.Error("the owner's table was not created")
	}
}

// TestChangeCreateExtension_Postgres_RoleMayNotCreate pins decision 9: a run
// connected as a role that is not a superuser, declaring dblink, which only a
// superuser may create, stops before any owner with ErrExtensionPrivilege and
// the statement to run, keeping Postgres's own error; the owner's table is
// not created and the application has no row. Once a superuser has created
// it, the same role's run starts.
func TestChangeCreateExtension_Postgres_RoleMayNotCreate(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	admin := e.open(t)
	dropExtensions(t, admin, "dblink")
	const role = "sqlb_xr_role"
	reset := func() {
		_, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + role + ` CASCADE`)
		_, _ = admin.Exec(`DROP ROLE IF EXISTS ` + role)
	}
	reset()
	if _, err := admin.Exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD 'xr'`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(`CREATE SCHEMA ` + role + ` AUTHORIZATION ` + role); err != nil {
		reset()
		t.Fatal(err)
	}
	cc, err := pgx.ParseConfig(dsnOf(t))
	if err != nil {
		reset()
		t.Fatal(err)
	}
	cc.User, cc.Password = role, "xr"
	db := stdlib.OpenDB(*cc)
	// Registered after reset, so it runs first: the role's connections close
	// before its schema and the role are dropped.
	t.Cleanup(reset)
	t.Cleanup(func() { _ = db.Close() })

	var super bool
	if err := db.QueryRow(`SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil || super {
		t.Fatalf("the run's role is a superuser (%v, %v); the case needs one that is not", super, err)
	}
	cfg := withExtensions("xr", migrate.Extension{Name: "dblink"})
	widgets := requiring("xr", []string{"dblink"})
	_, err = migrate.Auto(t.Context(), db, cfg, widgets)
	if !errors.Is(err, migrate.ErrExtensionPrivilege) || !strings.Contains(err.Error(), `Ask a superuser, or for a trusted extension the database's owner, to run CREATE EXTENSION IF NOT EXISTS "dblink" and start again`) ||
		!strings.Contains(err.Error(), "42501") {
		t.Fatalf("a role that may not create dblink: %v, want ErrExtensionPrivilege with the statement and Postgres's error", err)
	}
	var tables, rows int
	if err := db.QueryRow(`SELECT count(*) FROM pg_tables WHERE schemaname = $1 AND tablename = 'xr_widgets'`, role).Scan(&tables); err != nil || tables != 0 {
		t.Errorf("the stopped run created the owner's table (%d, %v)", tables, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM xr_ledger WHERE owner = 'app'`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("the application has %d rows (%v), want none", rows, err)
	}

	if _, err := admin.Exec(`CREATE EXTENSION dblink`); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Auto(t.Context(), db, cfg, widgets); err != nil {
		t.Fatalf("with dblink created by a superuser: %v", err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM pg_tables WHERE schemaname = $1 AND tablename = 'xr_widgets'`, role).Scan(&tables); err != nil || tables != 1 {
		t.Errorf("the owner's table was not created in the role's schema (%d, %v)", tables, err)
	}
}

// dsnOf is the Postgres DSN the engine tests run against.
func dsnOf(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run the Postgres cases")
	}
	return dsn
}
