package enginetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/render"
	"modernc.org/sqlite"
)

// A SQLite plan is read in one deferred read transaction (session.snapshot),
// so a plan made beside a running Auto never mixes the catalogue before and
// after one of its changes. The test holds a PlanDB between its ledger read
// and its read of the table's columns, lets a second process's Auto add a
// column, and lets the plan go on: it must plan the column the database
// lacked when it began.

// liteColumnsQuery is the catalogue's column read, held for one table.
const liteColumnsQuery = `"notnull", pk, dflt_value, hidden FROM pragma_table_xinfo`

// heldLiteConnector opens modernc SQLite connections whose queries pass
// through a heldQuery, held only for the table named table.
type heldLiteConnector struct {
	dsn   string
	table string
	hold  *heldQuery
}

// Connect opens a SQLite connection that waits on the hold before a query.
func (c heldLiteConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return heldLiteConn{Conn: conn, table: c.table, hold: c.hold}, nil
}

// Driver is modernc's SQLite driver.
func (heldLiteConnector) Driver() driver.Driver { return &sqlite.Driver{} }

// heldLiteConn is a SQLite connection that waits on its hold before the held
// query; every other call is the driver's own.
type heldLiteConn struct {
	driver.Conn
	table string
	hold  *heldQuery
}

// QueryContext waits on the hold when the query reads the held table, then
// runs it.
func (c heldLiteConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) == 1 && args[0].Value == c.table {
		c.hold.wait(query)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// ExecContext runs a statement.
func (c heldLiteConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

// BeginTx begins a transaction.
func (c heldLiteConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

// TestPlanDB_SQLiteReadsOneSnapshot holds PlanDB after it read the ledger
// and before it reads widgets' columns, lets another process's Auto add the
// color column, then lets the plan go on: it plans the column, the database
// as it was when the plan began. Read statement by statement it saw the
// column there and planned nothing.
func TestPlanDB_SQLiteReadsOneSnapshot(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	path := filepath.Join(t.TempDir(), "snap.db")
	dsn := path + walPragmas
	other := openSQLite(t, path, walPragmas)
	cfg := autoConfig(e, "ss")
	if _, err := migrate.Auto(context.Background(), other, cfg, widgetsAt(e, "ss", 1)); err != nil {
		t.Fatal(err)
	}
	hold := newHeldQuery(liteColumnsQuery)
	held := sql.OpenDB(heldLiteConnector{dsn: dsn, table: "ss_widgets", hold: hold})
	t.Cleanup(func() { _ = held.Close() })
	next := widgetsAt(e, "ss", 2, colorColumn("ss"))

	var plan migrate.Changes
	var err error
	done := running(func() { plan, err = migrate.PlanDB(context.Background(), held, cfg, next) })
	reached(t, hold, done, "PlanDB")
	if res, err := migrate.Auto(context.Background(), other, cfg, next); err != nil || len(res.Applied) != 1 {
		t.Fatalf("the second process: applied\n%s%v", res.Applied.Text(), err)
	}
	close(hold.release)
	ended(t, done, "PlanDB")
	if err != nil {
		t.Fatalf("PlanDB across another process's change: %v", err)
	}
	var got []string
	for _, c := range plan {
		got = append(got, c.Kind.String()+" "+c.Object)
	}
	if want := `add column table "ss_widgets" column "color"`; !slices.Contains(got, want) {
		t.Fatalf("PlanDB across another process's change planned\n%s\nwant the database before it: %s", plan.Text(), want)
	}
}
