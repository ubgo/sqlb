package enginetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// A plan is made from several catalogue queries: the ledger, the columns,
// then the indexes, keys and checks. Read one statement at a time, each sees
// the database as it is when that statement starts, so a change another
// process commits between two of them is half seen: the columns read before
// a CREATE TABLE committed and the indexes after it give a table with a
// primary key and no columns. Behind a transaction pooler the statements may
// even reach different server connections. The tests here stop a run between
// its columns query and its index query, held rather than raced, let a second
// process create the tables, and then let the first go on: its plan must be
// the database as one moment saw it.

// heldQuery stops the first query a pool runs whose text contains marker
// until the test lets it go.
type heldQuery struct {
	marker  string
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

// newHeldQuery holds the first query containing marker.
func newHeldQuery(marker string) *heldQuery {
	return &heldQuery{marker: marker, reached: make(chan struct{}), release: make(chan struct{})}
}

// wait is called before every query: the first one containing the marker
// signals that it was reached and waits to be released.
func (h *heldQuery) wait(query string) {
	if !strings.Contains(query, h.marker) {
		return
	}
	h.once.Do(func() {
		close(h.reached)
		<-h.release
	})
}

// heldConnector opens pgx connections whose queries pass through a
// heldQuery first.
type heldConnector struct {
	driver.Connector
	hold *heldQuery
}

// Connect opens a pgx connection that waits on the hold before each query.
func (c heldConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return heldConn{Conn: conn.(*stdlib.Conn), hold: c.hold}, nil
}

// heldConn is a pgx connection that waits on its hold before each query.
// Every other method is pgx's own, so database/sql uses it as it uses pgx.
type heldConn struct {
	*stdlib.Conn
	hold *heldQuery
}

// QueryContext waits on the hold, then runs the query.
func (c heldConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.hold.wait(query)
	return c.Conn.QueryContext(ctx, query, args)
}

// openHeld opens SQLB_PG_DSN through pgx with hold in front of every query,
// and closes it when the test ends.
func openHeld(t *testing.T, hold *heldQuery) *sql.DB {
	t.Helper()
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run on Postgres")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(heldConnector{Connector: stdlib.GetConnector(*cfg), hold: hold})
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// The queries the tests hold: the catalogue's index query, which follows its
// columns query, and the ledger's existence check, the first read of a plan.
const (
	indexQuery   = "indisprimary"
	ledgerExists = "SELECT to_regclass($1) IS NOT NULL"
)

// running runs fn in the background and returns a channel closed when it
// ends.
func running(fn func()) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	return done
}

// reached waits until a run that is to be held reaches its hold, failing the
// test when it ends first or never gets there.
func reached(t *testing.T, h *heldQuery, done chan struct{}, what string) {
	t.Helper()
	select {
	case <-h.reached:
	case <-done:
		t.Fatalf("%s ended before it reached the held query", what)
	case <-time.After(30 * time.Second):
		t.Fatalf("%s never reached the held query", what)
	}
}

// ended waits for a run to end, failing the test after a minute.
func ended(t *testing.T, done chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatalf("%s did not end", what)
	}
}

// TestPlanDB_PostgresReadsOneSnapshot stops PlanDB on an empty database
// between its columns query and its index query, lets a second process's
// Auto create both tables, and lets it go on. Its plan is the database as it
// was when the plan began, both tables to create; read statement by
// statement it found widgets with a key and an index but no columns and
// refused to add them.
func TestPlanDB_PostgresReadsOneSnapshot(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	other := freshAutoDB(t, e, "sn")
	hold := newHeldQuery(indexQuery)
	held := openHeld(t, hold)
	cfg := autoConfig(e, "sn")
	cs := []migrate.Contribution{widgetsAt(e, "sn", 1), ordersAt(e, "sn")}

	var plan migrate.Changes
	var err error
	done := running(func() { plan, err = migrate.PlanDB(context.Background(), held, cfg, cs...) })
	reached(t, hold, done, "PlanDB")
	if res, err := migrate.Auto(context.Background(), other, cfg, cs...); err != nil || len(res.Applied) != 2 {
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
	if want := []string{`create table table "sn_widgets"`, `create table table "sn_orders"`}; !slices.Equal(got, want) {
		t.Fatalf("PlanDB across another process's change planned\n%s\nwant the database before it: %v", plan.Text(), want)
	}
}

// TestAuto_PostgresPlansFromOneSnapshot stops one Auto between its columns
// query and its index query on an empty database while a second Auto
// creates both tables, then lets it go on: it must find the work done, with
// no error, nothing applied and the ledger as the second run wrote it. Read
// statement by statement it found widgets with a key and an index but no
// columns and refused the plan. A start whose ledger upgrade alters the
// table would wait for a plan being read, so the second run, which creates
// the ledger, is first held at its own first plan read, past its upgrade,
// and the first starts on a ledger already at its shape.
func TestAuto_PostgresPlansFromOneSnapshot(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	freshAutoDB(t, e, "sa")
	holdFirst, holdSecond := newHeldQuery(indexQuery), newHeldQuery(ledgerExists)
	first, second := openHeld(t, holdFirst), openHeld(t, holdSecond)
	cfg := autoConfig(e, "sa")
	cs := []migrate.Contribution{widgetsAt(e, "sa", 1), ordersAt(e, "sa")}

	var res, res2 migrate.Result
	var err, err2 error
	secondDone := running(func() { res2, err2 = migrate.Auto(context.Background(), second, cfg, cs...) })
	reached(t, holdSecond, secondDone, "the second run")
	firstDone := running(func() { res, err = migrate.Auto(context.Background(), first, cfg, cs...) })
	reached(t, holdFirst, firstDone, "the first run")
	close(holdSecond.release)
	ended(t, secondDone, "the second run")
	if err2 != nil || len(res2.Applied) != 2 {
		t.Fatalf("the second run: applied\n%s%v", res2.Applied.Text(), err2)
	}
	close(holdFirst.release)
	ended(t, firstDone, "the first run")
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("Auto across another process's change: applied\n%s%v; want nothing and no error", res.Applied.Text(), err)
	}
	want := []string{
		`acme/widgets change/1 change 1 additive table "sa_widgets": create table, 2 columns, 1 indexes`,
		`acme/widgets state/2 state 1 - state: 1 tables`,
		`acme/orders change/3 change 1 additive table "sa_orders": create table, 2 columns`,
		`acme/orders state/4 state 1 - state: 1 tables`,
	}
	if got := ledgerRows(t, e, first, "sa"); !slices.Equal(got, want) {
		t.Fatalf("the ledger holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestPlanDB_PostgresAsksTheEngineForEveryOwnerInOneSnapshot plans two
// owners from one snapshot, each adding a column with a default, so the
// engine is asked twice in one transaction: whether each addition rewrites
// its table is measured with a temporary probe table, which must be gone
// before the next owner's probe makes it again. Both additions are measured
// as in place.
func TestPlanDB_PostgresAsksTheEngineForEveryOwnerInOneSnapshot(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "sm")
	freshAutoDB(t, e, "sm2")
	cfg := autoConfig(e, "sm")
	parts := func(gen int, extra ...ddl.ColumnSpec) migrate.Contribution {
		return migrate.Contribution{Owner: "acme/parts", Generation: gen, Tables: []migrate.Table{e.widgets("sm2", extra...)}}
	}
	qty := func(prefix string) ddl.ColumnSpec {
		return ddl.Column(sqlb.Col[int64](widgetsT(prefix), "qty")).Default(0)
	}
	if res, err := migrate.Auto(context.Background(), db, cfg, widgetsAt(e, "sm", 1), parts(1)); err != nil || len(res.Applied) != 2 {
		t.Fatalf("the first release: applied\n%s%v", res.Applied.Text(), err)
	}
	plan, err := migrate.PlanDB(context.Background(), db, cfg, widgetsAt(e, "sm", 2, qty("sm")), parts(2, qty("sm2")))
	if err != nil || len(plan) != 2 {
		t.Fatalf("two owners adding a column with a default: planned\n%s%v; want two additions", plan.Text(), err)
	}
	for _, c := range plan {
		if c.Kind != migrate.ChangeAddColumn || c.Rewrites {
			t.Errorf("%s %s: %s, rewrites %v (%s); want add column, measured in place", c.Owner, c.Object, c.Kind, c.Rewrites, c.Detail)
		}
	}
}
