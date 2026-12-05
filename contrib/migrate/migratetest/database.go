package migratetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
)

// A library's migration tests need a database of their own per test, and the
// database an older release of the library left behind, so that a test can
// adopt it and run Auto on it as a deployed application will (spec 10.8).

// Postgres is a pool on a schema of its own, created for the test on the
// server dsn reaches and dropped with everything in it when the test ends,
// so tests running at once on one server never see each other's tables or
// ledger. open is the driver's opener, sql.Open with the driver's name, which
// this module cannot import. An empty dsn skips the test, saying so, as a
// test that needs a server does in this repository.
//
// The schema is set as every connection's search_path by adding
// options=-csearch_path=<schema> to the DSN, so it holds on every connection
// the pool opens; a SET on one connection would hold on that connection only.
// The pool is checked to resolve unqualified names to the schema before it is
// returned, so a driver that ignores the option fails the test rather than
// running it in the server's default schema. A DSN may be a URL, whose
// options are kept, or key=value pairs that set no options.
func Postgres(t testing.TB, open func(dsn string) (*sql.DB, error), dsn string) *sql.DB {
	t.Helper()
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: migratetest.Postgres was given no DSN; this test needs a Postgres server")
	}
	ctx := context.WithoutCancel(t.Context())
	base, err := open(dsn)
	if err != nil {
		t.Fatalf("migratetest: opening the server: %v", err)
	}
	schema := "sqlbtest_" + randomHex(8)
	if _, err := base.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		_ = base.Close()
		t.Fatalf("migratetest: creating schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		_, _ = base.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = base.Close()
	})
	scoped, err := withSearchPath(dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	db, err := open(scoped)
	if err != nil {
		t.Fatalf("migratetest: opening schema %s: %v", schema, err)
	}
	// Registered after the drop, so it runs before it: the schema is dropped
	// once nothing of the test's pool still uses it.
	t.Cleanup(func() { _ = db.Close() })
	var current sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT current_schema()").Scan(&current); err != nil {
		t.Fatalf("migratetest: reading the search path of schema %s: %v", schema, err)
	}
	if current.String != schema {
		t.Fatalf("migratetest: the pool resolves names in %q, not %q: the driver did not apply options=-csearch_path", current.String, schema)
	}
	return db
}

// errOptionsInDSN is a key=value DSN that already sets options, which
// Postgres would take only once.
var errOptionsInDSN = errors.New("migratetest: the key=value DSN sets options already; pass it as a URL, whose options are kept")

// withSearchPath is dsn with -csearch_path=<schema> added to its startup
// options.
func withSearchPath(dsn, schema string) (string, error) {
	opt := "-csearch_path=" + schema
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", err
		}
		q := u.Query()
		if prev := q.Get("options"); prev != "" {
			opt = prev + " " + opt
		}
		q.Set("options", opt)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	if strings.Contains(dsn, "options=") {
		return "", errOptionsInDSN
	}
	return strings.TrimSpace(dsn+" options='"+opt) + "'", nil
}

// randomHex is n random bytes in hex, for a schema name no other test has.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// FromScript builds the database an older release of a library left behind:
// it runs that release's numbered migrations, ms, through l, the Ledger that
// release ran them with, as its Ledger.Apply did, so the tables and the
// ledger rows are what a deployed application has. A test then runs
// migrate.Auto with the new release's contribution and the old ledger in
// Config.Legacy, which must adopt the rows and apply nothing. It fails the test when a
// migration fails, and when ms were not all applied, which means the database
// was not fresh and the test is not testing what it claims.
func FromScript(t testing.TB, db *sql.DB, l migrate.Ledger, ms ...migrate.Migration) {
	t.Helper()
	applied, err := l.ApplyDB(t.Context(), db, ms...)
	if err != nil {
		t.Fatalf("migratetest: the older release's migrations: %v", err)
	}
	if len(applied) != len(ms) {
		t.Fatalf("migratetest: %d of the older release's %d migrations ran (%s); FromScript needs a database without them", len(applied), len(ms), strings.Join(applied, ", "))
	}
}
