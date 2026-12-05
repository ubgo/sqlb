package migrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// errUnexpected is a statement the fake was not told about. A fault test
// requires its error not to be this one, so a case that failed only because
// the test was wrong does not pass as one that failed where it meant to.
var errUnexpected = errors.New("faultdb: unexpected statement")

// faultDB is a database/sql driver that fails where a test says: a
// connection, a BEGIN, a COMMIT, an Exec or a query matched by substring, a
// row mid-read. Execute's error branches cannot be reached with a real
// database without breaking it, and this reaches every one of them. It
// records what ran, in order, so a test can check what a failure left behind.
type faultDB struct {
	connectErr, beginErr, commitErr error
	exec                            map[string]error // substring → error; nil value is success
	query                           map[string]fakeQuery
	// affected is the row count an Exec matched by substring reports;
	// zero for one it does not name.
	affected map[string]int64
	mu       sync.Mutex
	log      []string
	// open counts transactions begun and not yet committed or rolled back.
	openTxs int
}

// openTx is how many transactions are begun and not ended. A connection
// with one open cannot be closed, so a caller checks this before closing.
func (f *faultDB) openTx() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openTxs
}

func (f *faultDB) ended() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openTxs--
}

type fakeQuery struct {
	err, rowErr, closeErr error
	rows                  int // how many rows to return
	failAt                int // 1-based row that fails with rowErr
	// values, when set, is every row's columns; otherwise a row is one
	// column holding 1.
	values []driver.Value
}

func (f *faultDB) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, s)
}

func (f *faultDB) open() *sql.DB {
	db := sql.OpenDB(fakeConnector{f})
	db.SetMaxOpenConns(1)
	return db
}

type fakeConnector struct{ db *faultDB }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) {
	if c.db.connectErr != nil {
		return nil, c.db.connectErr
	}
	return &faultConn{db: c.db}, nil
}

func (c fakeConnector) Driver() driver.Driver { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return nil, errors.New("faultdb: use OpenDB") }

type faultConn struct{ db *faultDB }

func (c *faultConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("faultdb: no Prepare")
}
func (c *faultConn) Close() error { return nil }
func (c *faultConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *faultConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	if c.db.beginErr != nil {
		return nil, c.db.beginErr
	}
	c.db.record("BEGIN")
	c.db.mu.Lock()
	c.db.openTxs++
	c.db.mu.Unlock()
	return fakeTx{db: c.db}, nil
}

func (c *faultConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	for match, err := range c.db.exec {
		if strings.Contains(q, match) {
			if err != nil {
				return nil, err
			}
			c.db.record(q)
			return driver.RowsAffected(c.db.affected[match]), nil
		}
	}
	return nil, fmt.Errorf("%w: %s", errUnexpected, q)
}

func (c *faultConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	for match, fq := range c.db.query {
		if strings.Contains(q, match) {
			if fq.err != nil {
				return nil, fq.err
			}
			c.db.record(q)
			return &fakeRows{q: fq}, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", errUnexpected, q)
}

type fakeTx struct{ db *faultDB }

func (t fakeTx) Commit() error {
	// database/sql ends a transaction whose commit fails, as a server does.
	if t.db.commitErr != nil {
		t.db.ended()
		return t.db.commitErr
	}
	t.db.record("COMMIT")
	t.db.ended()
	return nil
}

func (t fakeTx) Rollback() error { t.db.record("ROLLBACK"); t.db.ended(); return nil }

type fakeRows struct {
	q fakeQuery
	i int
}

func (r *fakeRows) Columns() []string {
	if len(r.q.values) == 0 {
		return []string{"x"}
	}
	return make([]string, len(r.q.values))
}
func (r *fakeRows) Close() error { return r.q.closeErr }

func (r *fakeRows) Next(dest []driver.Value) error {
	if r.q.failAt != 0 && r.i+1 == r.q.failAt {
		return r.q.rowErr
	}
	if r.i >= r.q.rows {
		return io.EOF
	}
	if len(r.q.values) == 0 {
		dest[0] = int64(1)
	} else {
		copy(dest, r.q.values)
	}
	r.i++
	return nil
}
