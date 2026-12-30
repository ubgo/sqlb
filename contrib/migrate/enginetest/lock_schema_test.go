package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/migratetest"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
)

// An application that gives each tenant a schema of one Postgres database,
// reached by search_path, has a ledger in each. The migration lock is that
// ledger's: tenants do not wait for each other, the runs on one tenant do,
// and a release that knew only the table's name still excludes them all.

// tenantDB is a pool on a schema of its own, as a tenant's is.
func tenantDB(t *testing.T) *sql.DB {
	t.Helper()
	return migratetest.Postgres(t, openPGX, os.Getenv("SQLB_PG_DSN"))
}

// tenantTables is what every tenant's schema holds.
func tenantTables() migrate.Contribution {
	t := sqlb.Table{Name: "notes"}
	id := sqlb.Col[int64](t, "id")
	return migrate.Contribution{Owner: "acme/notes", Generation: 1, Engines: []migrate.Engine{migrate.EnginePostgres},
		Tables: []migrate.Table{pg.CreateTable(t).Column(ddl.Column(id), ddl.Column(sqlb.Col[string](t, "body"))).Clause(pg.PrimaryKey(id))}}
}

// tenantConfig is a run that names neither a schema nor a lock, waiting wait.
func tenantConfig(kind migrate.LockKind, wait time.Duration) migrate.Config {
	return migrate.Config{Dialect: pg.Dialect{}, Clock: fixedClock, Ledger: migrate.LedgerConfig{Lock: migrate.LockConfig{Kind: kind, Wait: wait}}}
}

// nothing is a step that does nothing, to hold the lock around.
func nothing(context.Context, sqlb.DBTX) error { return nil }

// eachLockKind runs fn for the two kinds of lock Postgres has.
func eachLockKind(t *testing.T, fn func(t *testing.T, kind migrate.LockKind)) {
	t.Helper()
	for _, kind := range []migrate.LockKind{migrate.LockTransaction, migrate.LockSession} {
		t.Run(kind.String(), func(t *testing.T) { fn(t, kind) })
	}
}

// TestLock_TenantsDoNotWaitForEachOther holds one tenant's migration lock,
// as its run part-way would, and runs another tenant's: with LockNoWait it
// applies. A second run on the first tenant is ErrLocked, whether it reaches
// the schema by search_path or names it.
func TestLock_TenantsDoNotWaitForEachOther(t *testing.T) {
	eachLockKind(t, func(t *testing.T, kind migrate.LockKind) {
		ctx := t.Context()
		one, two := tenantDB(t), tenantDB(t)
		cfg := tenantConfig(kind, migrate.LockNoWait)
		release, held := heldInside(t, one, cfg, nothing)
		res, err := migrate.Auto(ctx, two, cfg, tenantTables())
		if err != nil || len(res.Applied) != 1 {
			t.Fatalf("another tenant's run beside it: %v, applied\n%s", err, res.Applied.Text())
		}
		if _, err := migrate.Auto(ctx, one, cfg, tenantTables()); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("a second run on the tenant: %v, want ErrLocked", err)
		}
		var schema string
		if err := one.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
			t.Fatal(err)
		}
		named := cfg
		named.Ledger.Schema = schema
		if err := migrate.RunLocked(ctx, two, named, nothing); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("a run naming the tenant's schema: %v, want ErrLocked", err)
		}
		release()
		if err := collectRun(t, held); err != nil {
			t.Fatal(err)
		}
		if res, err := migrate.Auto(ctx, one, cfg, tenantTables()); err != nil || len(res.Applied) != 1 {
			t.Fatalf("the tenant's run once the lock is free: %v, applied\n%s", err, res.Applied.Text())
		}
	})
}

// TestLock_ExcludesAnOlderRelease is the deploy with both releases running:
// an older one locks by the table's name alone. While it holds that, no
// tenant's run of this release gets in; while tenants of this release run,
// two at once, it does not; and it does once they have ended.
func TestLock_ExcludesAnOlderRelease(t *testing.T) {
	eachLockKind(t, func(t *testing.T, kind migrate.LockKind) {
		ctx := t.Context()
		one, two := tenantDB(t), tenantDB(t)
		cfg := tenantConfig(kind, migrate.LockNoWait)
		old := cfg
		// The key the older releases derive, given as a name, is that lock.
		old.Ledger.Lock.Name = migrate.DefaultLedgerTable
		release, held := heldInside(t, one, old, nothing)
		for name, db := range map[string]*sql.DB{"the same tenant": one, "another tenant": two} {
			if _, err := migrate.Auto(ctx, db, cfg, tenantTables()); !errors.Is(err, migrate.ErrLocked) {
				t.Errorf("%s beside an older release: %v, want ErrLocked", name, err)
			}
		}
		release()
		if err := collectRun(t, held); err != nil {
			t.Fatal(err)
		}
		releaseOne, heldOne := heldInside(t, one, cfg, nothing)
		releaseTwo, heldTwo := heldInside(t, two, cfg, nothing)
		if _, err := migrate.Auto(ctx, one, old, tenantTables()); !errors.Is(err, migrate.ErrLocked) {
			t.Errorf("an older release beside two tenants: %v, want ErrLocked", err)
		}
		releaseOne()
		if err := collectRun(t, heldOne); err != nil {
			t.Fatal(err)
		}
		if _, err := migrate.Auto(ctx, one, old, tenantTables()); !errors.Is(err, migrate.ErrLocked) {
			t.Errorf("an older release beside one tenant: %v, want ErrLocked", err)
		}
		releaseTwo()
		if err := collectRun(t, heldTwo); err != nil {
			t.Fatal(err)
		}
		if res, err := migrate.Auto(ctx, one, old, tenantTables()); err != nil || len(res.Applied) != 1 {
			t.Errorf("an older release alone: %v, applied\n%s", err, res.Applied.Text())
		}
	})
}

// TestLock_IsReleasedWhenTheSearchPathMoved is a step that leaves the
// connection on another search_path, as a dump's preamble does: the session
// lock is released all the same, though the connection's schema is no longer
// the one the lock was named by.
func TestLock_IsReleasedWhenTheSearchPathMoved(t *testing.T) {
	db := tenantDB(t)
	cfg := tenantConfig(migrate.LockSession, migrate.LockNoWait)
	if err := migrate.RunLocked(t.Context(), db, cfg, func(ctx context.Context, tx sqlb.DBTX) error {
		_, err := tx.ExecContext(ctx, "SET search_path TO pg_catalog")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil || schema != "pg_catalog" {
		t.Fatalf("the pooled connection is on schema %q (%v), want the step's: the test proves nothing", schema, err)
	}
	var held int
	if err := db.QueryRow("SELECT count(*) FROM pg_catalog.pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid()").Scan(&held); err != nil || held != 0 {
		t.Fatalf("the connection went back to its pool holding %d locks (%v)", held, err)
	}
}

// lockTestExtension is an extension of Postgres's own that no other test
// creates, since a database has one of each.
const lockTestExtension = "dict_int"

// dropLockExtension leaves the database without lockTestExtension.
func dropLockExtension(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec("DROP EXTENSION IF EXISTS " + lockTestExtension); err != nil {
		t.Fatal(err)
	}
}

// TestLock_AnExtensionIsTheDatabases holds the extensions' lock, as another
// tenant's run creating an extension does. A run with no extension to create
// applies beside it; one with an extension to create waits, seen trying,
// and once the other has created it plans again, finds it there and creates
// its tables, recording no creation of its own.
func TestLock_AnExtensionIsTheDatabases(t *testing.T) {
	eachLockKind(t, func(t *testing.T, kind migrate.LockKind) {
		ctx := t.Context()
		one, two, admin := tenantDB(t), tenantDB(t), openEnv(t, "pgx", "SQLB_PG_DSN")
		dropLockExtension(t, admin)
		t.Cleanup(func() { dropLockExtension(t, admin) })
		tx, err := admin.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock($1)", migrate.AdvisoryKey("sqlb_migrations extensions")); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("CREATE EXTENSION " + lockTestExtension + " SCHEMA public"); err != nil {
			t.Fatal(err)
		}
		if res, err := migrate.Auto(ctx, one, tenantConfig(kind, migrate.LockNoWait), tenantTables()); err != nil || len(res.Applied) != 1 {
			t.Fatalf("a run with no extension: %v, applied\n%s", err, res.Applied.Text())
		}
		needs := tenantConfig(kind, migrate.LockNoWait)
		needs.Extensions = []migrate.Extension{{Name: lockTestExtension, Schema: "public"}}
		if _, err := migrate.Auto(ctx, two, needs, tenantTables()); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("a run that creates the extension: %v, want ErrLocked", err)
		}
		needs.Ledger.Lock.Wait = 30 * time.Second
		e := autoEngines()["postgres"]
		since := serverClock(t, e, admin)
		done := make(chan autoResult, 1)
		go func() {
			res, err := migrate.Auto(context.Background(), two, needs, tenantTables())
			done <- autoResult{res, err}
		}()
		seenTrying(t, e, admin, since, notYetAuto(t, done))
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		got := <-done
		if got.err != nil || len(got.res.Applied) != 1 || got.res.Applied[0].Kind != migrate.ChangeCreateTable {
			t.Fatalf("the run once the extension was there: %v, applied\n%s", got.err, got.res.Applied.Text())
		}
	})
}

// TestLock_TenantsCreateOneExtensionAtOnce starts six tenants' first runs
// together, each declaring one extension the database lacks, round after
// round: every run succeeds, and one of them created it.
func TestLock_TenantsCreateOneExtensionAtOnce(t *testing.T) {
	admin := openEnv(t, "pgx", "SQLB_PG_DSN")
	t.Cleanup(func() { dropLockExtension(t, admin) })
	for range 5 {
		dropLockExtension(t, admin)
		cfg := tenantConfig(migrate.LockTransaction, time.Minute)
		cfg.Extensions = []migrate.Extension{{Name: lockTestExtension, Schema: "public"}}
		start, done := make(chan struct{}), make(chan autoResult, 6)
		for range cap(done) {
			db := tenantDB(t)
			go func() {
				<-start
				res, err := migrate.Auto(context.Background(), db, cfg, tenantTables())
				done <- autoResult{res, err}
			}()
		}
		close(start)
		created := 0
		for range cap(done) {
			got := <-done
			if got.err != nil {
				t.Fatalf("a tenant's first run: %v", got.err)
			}
			if slices.ContainsFunc(got.res.Applied, func(c migrate.Change) bool { return c.Kind == migrate.ChangeCreateExtension }) {
				created++
			}
			if !strings.Contains(got.res.Applied.Text(), "notes") {
				t.Fatalf("a tenant's first run made no table:\n%s", got.res.Applied.Text())
			}
		}
		if created != 1 {
			t.Fatalf("%d runs created the extension, want one", created)
		}
	}
}
