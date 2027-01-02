package enginetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/render"
)

// showWorkers asks a session how many workers a query of it may have.
const showWorkers = "SHOW max_parallel_workers_per_gather"

// workersSeen is that setting as it stood on the connection at each catalogue
// read.
type workersSeen struct {
	mu   sync.Mutex
	seen []string
}

func (w *workersSeen) add(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = append(w.seen, s)
}

// watchedConnector opens pgx connections that note the setting before each
// read of the catalogue's indexes.
type watchedConnector struct {
	driver.Connector
	workers *workersSeen
}

// Connect opens a pgx connection that notes the setting.
func (c watchedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return watchedConn{Conn: conn.(*stdlib.Conn), workers: c.workers}, nil
}

// watchedConn is a pgx connection that notes the setting. Every other method
// is pgx's own.
type watchedConn struct {
	*stdlib.Conn
	workers *workersSeen
}

// QueryContext notes the setting when the query reads the catalogue, then runs
// the query.
func (c watchedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, indexQuery) {
		var n string
		if err := c.Conn.Conn().QueryRow(ctx, showWorkers).Scan(&n); err != nil {
			return nil, fmt.Errorf("%s: %w", showWorkers, err)
		}
		c.workers.add(n)
	}
	return c.Conn.QueryContext(ctx, query, args)
}

// TestPlanDB_PostgresReadsTheCatalogueWithoutWorkers plans on a session that
// may have workers: each catalogue read has none, since a parallel plan needs
// shared memory that a small server lacks, and the session has its own setting
// again after the plan.
func TestPlanDB_PostgresReadsTheCatalogueWithoutWorkers(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	freshAutoDB(t, e, "sw") // skips without a server
	conf, err := pgx.ParseConfig(os.Getenv("SQLB_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	conf.RuntimeParams["max_parallel_workers_per_gather"] = "3"
	workers := &workersSeen{}
	db := sql.OpenDB(watchedConnector{Connector: stdlib.GetConnector(*conf), workers: workers})
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1) // the session of the plan is the one asked after it

	plan, err := migrate.PlanDB(t.Context(), db, autoConfig(e, "sw"), widgetsAt(e, "sw", 1))
	if err != nil || len(plan) == 0 {
		t.Fatalf("PlanDB planned\n%s%v; want the table it lacks", plan.Text(), err)
	}
	if len(workers.seen) == 0 {
		t.Fatal("the plan never read the catalogue's indexes, so nothing was tested")
	}
	for i, n := range workers.seen {
		if n != "0" {
			t.Errorf("catalogue read %d may have %s workers, want 0", i+1, n)
		}
	}
	var after string
	if err := db.QueryRowContext(t.Context(), showWorkers).Scan(&after); err != nil || after != "3" {
		t.Errorf("after the plan the session may have %q workers, %v; want its own 3", after, err)
	}
}
