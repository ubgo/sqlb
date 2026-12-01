package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// statusSuite pins Status on one engine: a database nobody migrated reports
// every migration pending and creates nothing; after Apply everything is
// applied; an older program (fewer migrations) sees the newer one's row as
// unknown, while another owner's rows are not judged; an edited migration
// is changed; and none of it writes to the database.
func statusSuite(t *testing.T, d render.Dialect, db *sql.DB, prefix string) {
	ctx := context.Background()
	l, err := migrate.NewLedger(d, prefix+"_ledger", migrate.EngineLock(d, prefix+"_lock"))
	if err != nil {
		t.Fatal(err)
	}
	newer := migrations(prefix)
	older := newer[:1]

	st, err := l.StatusDB(ctx, db, newer...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Pending, []string{"lib/001_create", "lib/002_add"}) || len(st.Applied) != 0 || st.Newer() || st.Current() {
		t.Fatalf("a fresh database: %+v", st)
	}
	if rows, err := l.AppliedDB(ctx, db); err != nil || len(rows) != 0 {
		t.Fatalf("Status created or wrote the ledger: %v %v", rows, err)
	}

	if _, err := l.ApplyDB(ctx, db, newer...); err != nil {
		t.Fatal(err)
	}
	// Another package's row in the same ledger table.
	other := migrate.Migration{Owner: "other", Name: "001", Script: ddl.Script{{SQL: "CREATE TABLE " + prefix + "_o (id INTEGER)", Transactional: true}}}
	if _, err := l.ApplyDB(ctx, db, other); err != nil {
		t.Fatal(err)
	}
	st, err = l.StatusDB(ctx, db, newer...)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Current() || !slices.Equal(st.Applied, []string{"lib/001_create", "lib/002_add"}) {
		t.Fatalf("after Apply: %+v", st)
	}

	st, err = l.StatusDB(ctx, db, older...)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Newer() || !slices.Equal(st.UnknownNames(), []string{"lib/002_add"}) || len(st.Pending) != 0 || len(st.Changed) != 0 {
		t.Fatalf("an older program: %+v", st)
	}
	// The same older program's Apply from RefuseUnknown agrees.
	if _, err := l.RefuseUnknown().ApplyDB(ctx, db, older...); !errors.Is(err, migrate.ErrUnknownMigration) {
		t.Fatalf("RefuseUnknown disagrees with Status: %v", err)
	}

	edited := slices.Clone(newer)
	edited[0].Script = ddl.Script{{SQL: "CREATE TABLE " + prefix + "_t (id BIGINT)", Transactional: true}}
	st, err = l.StatusDB(ctx, db, edited...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Changed, []string{"lib/001_create"}) || st.Current() {
		t.Fatalf("an edited migration: %+v", st)
	}

	if _, err := l.StatusDB(ctx, db, migrate.Migration{Owner: "lib"}); !errors.Is(err, migrate.ErrBadMigration) {
		t.Errorf("a bad migration: %v", err)
	}
	if _, err := (migrate.Ledger{}).StatusDB(ctx, db, newer...); !errors.Is(err, migrate.ErrNoLedgerDialect) {
		t.Errorf("a zero ledger: %v", err)
	}
}

// TestStatus_SQLite runs the suite on a SQLite file.
func TestStatus_SQLite(t *testing.T) {
	statusSuite(t, sqlb.SQLiteDialect{}, sqliteFile(t), "st")
}

// TestStatus_Postgres runs the suite on Postgres.
func TestStatus_Postgres(t *testing.T) {
	db := openEnv(t, "pgx", "SQLB_PG_DSN")
	drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS st_t, st_o, st_ledger") }
	drop()
	t.Cleanup(drop)
	statusSuite(t, sqlb.PostgresDialect{}, db, "st")
}

// TestStatus_MySQL runs the suite on MySQL.
func TestStatus_MySQL(t *testing.T) {
	db := openEnv(t, "mysql", "SQLB_MYSQL_DSN")
	drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS st_t, st_o, st_ledger") }
	drop()
	t.Cleanup(drop)
	statusSuite(t, sqlb.MySQLDialect{}, db, "st")
}
