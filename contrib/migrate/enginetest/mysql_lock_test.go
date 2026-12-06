package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
)

// MySQL's GET_LOCK names belong to the server, not to a database, so a
// default lock named after the ledger table alone made two applications on
// one server, each in a database of its own, wait on each other's runs, and
// a run with a bounded wait failed because of another database's. The
// default is now the database's own (MySQLNamedLock.PerDatabase).

// heldReport is a slog.Handler that stops the run reporting to it at its
// first line until release is closed: a run held there is part-way through,
// under its migration lock, which is how these tests hold a real run's lock
// rather than a copy of it.
type heldReport struct {
	once    *sync.Once
	reached chan struct{}
	release chan struct{}
}

func newHeldReport() heldReport {
	return heldReport{once: &sync.Once{}, reached: make(chan struct{}), release: make(chan struct{})}
}

// Enabled takes every line.
func (heldReport) Enabled(context.Context, slog.Level) bool { return true }

// Handle signals the first line and waits for release.
func (h heldReport) Handle(context.Context, slog.Record) error {
	h.once.Do(func() { close(h.reached) })
	<-h.release
	return nil
}

// WithAttrs is the handler itself.
func (h heldReport) WithAttrs([]slog.Attr) slog.Handler { return h }

// WithGroup is the handler itself.
func (h heldReport) WithGroup(string) slog.Handler { return h }

// mysqlDatabases creates n databases of their own on the server
// SQLB_MYSQL_DSN names and opens each, dropping them when the test ends.
func mysqlDatabases(t *testing.T, n int) []*sql.DB {
	t.Helper()
	admin := openEnv(t, "mysql", "SQLB_MYSQL_DSN")
	conf, err := gomysql.ParseDSN(os.Getenv("SQLB_MYSQL_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	s := suffix(t)
	var out []*sql.DB
	for i := range n {
		name := "lockdb" + string(rune('a'+i)) + "_" + s
		if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
			t.Skipf("SKIPPED, NOT PASSED: the DSN's user cannot create a database: %v", err)
		}
		t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE IF EXISTS " + name) })
		c := conf.Clone()
		c.DBName = name
		db, err := sql.Open("mysql", c.FormatDSN())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		out = append(out, db)
	}
	return out
}

// lockedNotes is one owner's one table, in a database of the test's own.
func lockedNotes() migrate.Contribution {
	notes := sqlb.Table{Name: "notes"}
	id, body := sqlb.Col[int64](notes, "id"), sqlb.Col[string](notes, "body")
	return migrate.Contribution{Owner: "acme/notes", Generation: 1, Tables: []migrate.Table{
		mysql.CreateTable(notes).Column(ddl.Column(id), ddl.Column(body).As(ddl.RawType[string]("VARCHAR(100)"))).Clause(mysql.PrimaryKey(id)),
	}}
}

// TestAuto_MySQLDefaultLockIsPerDatabase holds a run in database a
// part-way, under its default lock, and then (1) runs database b of the same
// server with a wait of LockNoWait, which must apply, since another
// database's run is no reason to wait; (2) runs database a again with
// LockNoWait, which must fail with ErrLocked, since one database's runs
// still exclude each other; (3) checks the name the held run took is the
// one MySQLNamedLock.PerDatabase documents, computed in SQL; and (4) lets
// the held run finish. Without the per-database default, (1) fails on the
// lock that a's run holds.
func TestAuto_MySQLDefaultLockIsPerDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	dbs := mysqlDatabases(t, 2)
	a, b := dbs[0], dbs[1]
	held := newHeldReport()
	done := make(chan error, 1)
	go func() {
		_, err := migrate.Auto(ctx, a, migrate.Config{Dialect: mysql.Dialect{}, Report: slog.New(held)}, lockedNotes())
		done <- err
	}()
	select {
	case <-held.reached:
	case err := <-done:
		t.Fatalf("the run in a ended before it reported: %v", err)
	case <-ctx.Done():
		t.Fatal("the run in a never reported")
	}
	released := false
	release := func() {
		if !released {
			released = true
			close(held.release)
		}
	}
	defer release()

	noWait := migrate.Config{Dialect: mysql.Dialect{}, Ledger: migrate.LedgerConfig{Lock: migrate.LockConfig{Wait: migrate.LockNoWait}}}
	res, err := migrate.Auto(ctx, b, noWait, lockedNotes())
	if err != nil || len(res.Applied) != 1 {
		t.Fatalf("database b while a's run holds its lock: %v, applied:\n%s", err, res.Applied.Text())
	}
	if _, err := migrate.Auto(ctx, a, noWait, lockedNotes()); !errors.Is(err, migrate.ErrLocked) {
		t.Fatalf("a second run in a while the first holds the lock: %v, want ErrLocked", err)
	}
	var holder sql.NullInt64
	const documented = "SELECT IS_USED_LOCK(CONCAT(LEFT('sqlb_migrations', 47), '@', LEFT(SHA2(CONCAT('sqlb_migrations', CHAR(0), DATABASE()), 256), 16)))"
	if err := a.QueryRowContext(ctx, documented).Scan(&holder); err != nil || !holder.Valid {
		t.Fatalf("the documented name in a is held by %v (%v), want a's run", holder, err)
	}
	var server sql.NullInt64
	if err := a.QueryRowContext(ctx, "SELECT IS_USED_LOCK('sqlb_migrations')").Scan(&server); err != nil || server.Valid {
		t.Fatalf("the server-wide name sqlb_migrations is held by %v (%v), want no one", server, err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("the held run in a: %v", err)
	}
	if err := a.QueryRowContext(ctx, documented).Scan(&holder); err != nil || holder.Valid {
		t.Fatalf("after a's run the name is held by %v (%v), want released", holder, err)
	}
}

// TestMySQLNamedLock_PerDatabaseNames pins the lock outside Auto: two
// connections in two databases take one PerDatabase lock at once, and a
// second connection in the first database cannot, while the lock without
// PerDatabase is the server's, so a's holding it stops b.
func TestMySQLNamedLock_PerDatabaseNames(t *testing.T) {
	ctx := t.Context()
	dbs := mysqlDatabases(t, 2)
	conn := func(db *sql.DB) *sql.Conn {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	a1, a2, b1 := conn(dbs[0]), conn(dbs[0]), conn(dbs[1])
	for _, perDatabase := range []bool{true, false} {
		lock := migrate.MySQLNamedLock{Name: "pn_lock", Wait: migrate.LockNoWait, PerDatabase: perDatabase}
		if err := lock.Lock(ctx, a1); err != nil {
			t.Fatal(err)
		}
		errB := lock.Lock(ctx, b1)
		if perDatabase && errB != nil {
			t.Errorf("PerDatabase: database b while a holds the lock: %v", errB)
		}
		if !perDatabase && !errors.Is(errB, migrate.ErrLocked) {
			t.Errorf("server-wide: database b while a holds the lock: %v, want ErrLocked", errB)
		}
		if errB == nil {
			_ = lock.Unlock(ctx, b1)
		}
		if err := lock.Lock(ctx, a2); !errors.Is(err, migrate.ErrLocked) {
			t.Errorf("PerDatabase %v: a second connection in a: %v, want ErrLocked", perDatabase, err)
		} else if perDatabase && !strings.Contains(err.Error(), "pn_lock@") {
			t.Errorf("the refusal names %q, want the per-database name", err)
		}
		if err := lock.Unlock(ctx, a1); err != nil {
			t.Fatal(err)
		}
		if err := lock.Lock(ctx, a2); err != nil {
			t.Errorf("PerDatabase %v: a2 after a1 released: %v", perDatabase, err)
		}
		_ = lock.Unlock(ctx, a2)
	}
}
