package enginetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"slices"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/render"
)

// A MySQL plan is read in one REPEATABLE READ transaction (session.snapshot),
// whose snapshot information_schema is read from too, so a plan made beside
// a running Auto never mixes the catalogue before and after one of its
// changes. The test holds a PlanDB between its ledger read and its read of
// the table's columns, lets a second process's Auto add a column, and lets
// the plan go on: it must plan the column the database lacked when it began.

// myColumnsQuery is the catalogue's column read, held for one table.
const myColumnsQuery = "lower(c.data_type)"

// heldMySQLConnector opens MySQL connections whose queries pass through a
// heldQuery, held only for the table named table.
type heldMySQLConnector struct {
	driver.Connector
	table string
	hold  *heldQuery
}

// Connect opens a MySQL connection that waits on the hold before the held
// query.
func (c heldMySQLConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return heldMySQLConn{Conn: conn, table: c.table, hold: c.hold}, nil
}

// heldMySQLConn is a MySQL connection that waits on its hold before the held
// query; every other call is the driver's own.
type heldMySQLConn struct {
	driver.Conn
	table string
	hold  *heldQuery
}

// QueryContext waits on the hold when the query reads the held table, then
// runs it.
func (c heldMySQLConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if slices.ContainsFunc(args, func(a driver.NamedValue) bool { return a.Value == c.table }) {
		c.hold.wait(query)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// ExecContext runs a statement.
func (c heldMySQLConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

// BeginTx begins a transaction with the options asked.
func (c heldMySQLConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

// TestPlanDB_MySQLReadsOneSnapshot holds PlanDB after it read the ledger and
// before it reads ms_widgets' columns, lets another process's Auto add the
// color column, then lets the plan go on: it plans the column, the database
// as it was when the plan began. Read statement by statement it saw the
// column there and planned nothing.
func TestPlanDB_MySQLReadsOneSnapshot(t *testing.T) {
	e := autoEngines()[render.DialectMySQL]
	other := freshAutoDB(t, e, "ms")
	cfg := autoConfig(e, "ms")
	if _, err := migrate.Auto(context.Background(), other, cfg, widgetsAt(e, "ms", 1)); err != nil {
		t.Fatal(err)
	}
	dsn, err := gomysql.ParseDSN(os.Getenv("SQLB_MYSQL_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	connector, err := gomysql.NewConnector(dsn)
	if err != nil {
		t.Fatal(err)
	}
	hold := newHeldQuery(myColumnsQuery)
	held := sql.OpenDB(heldMySQLConnector{Connector: connector, table: "ms_widgets", hold: hold})
	t.Cleanup(func() { _ = held.Close() })
	next := widgetsAt(e, "ms", 2, colorColumn("ms"))

	var plan migrate.Changes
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
	if want := `add column table "ms_widgets" column "color"`; !slices.Contains(got, want) {
		t.Fatalf("PlanDB across another process's change planned\n%s\nwant the database before it: %s", plan.Text(), want)
	}
}
