package migrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/mysql"
)

// A MySQL change with a session setup, a collation change of a column a
// foreign key joins, runs between LOCK TABLES and UNLOCK TABLES, and MySQL's
// START TRANSACTION releases the tables LOCK TABLES holds: a body run in a
// transaction would let another session write to them between the checks and
// the last MODIFY COLUMN, with foreign_key_checks off. No engine test sees
// that, since the change succeeds either way, so the runner is driven over a
// driver that records what reaches the connection.

// sessionLog is what the recording driver saw, in order: each statement's
// text, and BEGIN, COMMIT and ROLLBACK for a transaction.
type sessionLog struct {
	mu   sync.Mutex
	seen []string
	// fail is the text of the statement that fails, empty for none.
	fail string
}

func (l *sessionLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, s)
}

func (l *sessionLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seen)
}

// sessionConnector opens the recording connection with no driver name
// registered, which a second run in one process (-count) could not take again.
type sessionConnector struct{ log *sessionLog }

func (c sessionConnector) Connect(context.Context) (driver.Conn, error) { return sessionConn(c), nil }
func (c sessionConnector) Driver() driver.Driver                        { return nil }

type sessionConn struct{ log *sessionLog }

func (c sessionConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("sessionConn: Prepare is not used")
}
func (c sessionConn) Close() error { return nil }
func (c sessionConn) Begin() (driver.Tx, error) {
	c.log.add("BEGIN")
	return sessionTx(c), nil
}

func (c sessionConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.log.add(query)
	if c.log.fail != "" && query == c.log.fail {
		return nil, errors.New("refused")
	}
	return driver.RowsAffected(0), nil
}

type sessionTx struct{ log *sessionLog }

func (t sessionTx) Commit() error   { t.log.add("COMMIT"); return nil }
func (t sessionTx) Rollback() error { t.log.add("ROLLBACK"); return nil }

// sessionRun runs script as one MySQL change through inSession over the
// recording driver, failing the statement fail when it is not empty, and
// returns what reached the connection and inSession's error.
func sessionRun(t *testing.T, script ddl.Script, fail string) ([]string, error) {
	t.Helper()
	log := &sessionLog{fail: fail}
	db := sql.OpenDB(sessionConnector{log: log})
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ledger, err := NewLedger(mysql.Dialect{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := runner{ledger: ledger, conn: conn}
	err = r.inSession(ctx, conn, change{kind: RowChange, changeKind: ChangeAlterCollation, script: script})
	return log.all(), err
}

// TestInSession_MySQLGroupRunsUnderItsLockWithNoTransaction holds a group's
// script to its order with no transaction anywhere in it, though its body
// statements are transactional ones, which execute would wrap in START
// TRANSACTION; and holds the teardown to running after a body statement
// fails and after the setup itself fails, so the connection is never left
// with tables locked or foreign_key_checks off.
func TestInSession_MySQLGroupRunsUnderItsLockWithNoTransaction(t *testing.T) {
	outside := func(s string) ddl.Statement { return ddl.Statement{SQL: s, OutsideTransaction: true} }
	inside := func(s string) ddl.Statement { return ddl.Statement{SQL: s, Transactional: true} }
	script := ddl.Script{
		outside("LOCK TABLES `users` WRITE, `orders` WRITE"),
		outside("SET SESSION foreign_key_checks = 0"),
		inside("ALTER TABLE `users` MODIFY COLUMN `email` VARCHAR(40) COLLATE utf8mb4_bin NOT NULL"),
		inside("ALTER TABLE `orders` MODIFY COLUMN `user_email` VARCHAR(40) COLLATE utf8mb4_bin NOT NULL"),
		outside("SET SESSION foreign_key_checks = 1"),
		outside("UNLOCK TABLES"),
	}
	texts := func(s ddl.Script) []string {
		var out []string
		for _, st := range s {
			out = append(out, st.SQL)
		}
		return out
	}
	t.Run("runs", func(t *testing.T) {
		seen, err := sessionRun(t, script, "")
		if err != nil {
			t.Fatal(err)
		}
		if want := texts(script); !slices.Equal(seen, want) {
			t.Fatalf("reached the connection:\n  %s\nwant, with no BEGIN between LOCK TABLES and UNLOCK TABLES:\n  %s", strings.Join(seen, "\n  "), strings.Join(want, "\n  "))
		}
	})
	t.Run("a body statement fails", func(t *testing.T) {
		seen, err := sessionRun(t, script, script[2].SQL)
		if err == nil {
			t.Fatal("inSession succeeded with a MODIFY COLUMN refused")
		}
		if want := texts(slices.Concat(script[:3], script[4:])); !slices.Equal(seen, want) {
			t.Fatalf("reached the connection:\n  %s\nwant the teardown after the refused statement:\n  %s", strings.Join(seen, "\n  "), strings.Join(want, "\n  "))
		}
	})
	t.Run("the setup fails", func(t *testing.T) {
		seen, err := sessionRun(t, script, script[1].SQL)
		if err == nil {
			t.Fatal("inSession succeeded with its setup refused")
		}
		if want := texts(slices.Concat(script[:2], script[4:])); !slices.Equal(seen, want) {
			t.Fatalf("reached the connection:\n  %s\nwant the teardown after the refused setup:\n  %s", strings.Join(seen, "\n  "), strings.Join(want, "\n  "))
		}
	})
}
