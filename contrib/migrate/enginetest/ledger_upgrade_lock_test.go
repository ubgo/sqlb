package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/render"
)

// Every start brings the ledger to its shape, and on Postgres ADD COLUMN
// takes the table's ACCESS EXCLUSIVE lock even when IF NOT EXISTS then finds
// the column. A start that altered on every run would therefore queue behind
// any transaction still reading the ledger, a plan's snapshot or a report,
// and every query on the ledger would queue behind it. The test here holds
// such a reader open for the whole of a start, rather than racing one.

// TestAuto_PostgresStartOnALedgerAtItsShapeTakesNoLock takes a ledger as
// v0.1.6 created it, four columns and no more, through a first Auto, which
// must upgrade it to eleven. Then a transaction on a connection of its own
// reads the ledger and stays open, holding its ACCESS SHARE lock, while a
// second Auto starts: that start must end, with nothing applied, while the
// reader is still open, and no lock request on the ledger may wait at any
// moment of it. A start that alters an existing column runs into the reader
// and is caught waiting.
func TestAuto_PostgresStartOnALedgerAtItsShapeTakesNoLock(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "lu")
	ctx := context.Background()
	cfg := autoConfig(e, "lu")
	cs := widgetsAt(e, "lu", 1)

	if _, err := db.Exec(`CREATE TABLE "lu_ledger" ("owner" TEXT NOT NULL, "name" TEXT NOT NULL, "checksum" TEXT NOT NULL, "applied_at" TEXT NOT NULL, PRIMARY KEY ("owner", "name"))`); err != nil {
		t.Fatal(err)
	}
	if res, err := migrate.Auto(ctx, db, cfg, cs); err != nil || len(res.Applied) != 1 {
		t.Fatalf("the first start on a four-column ledger: applied\n%s%v", res.Applied.Text(), err)
	}
	want := []string{"applied_at", "applied_by", "checksum", "detail", "effect", "generation", "kind", "name", "owner", "seq", "state"}
	if got := luLedgerColumns(t, db); !slices.Equal(got, want) {
		t.Fatalf("the four-column ledger after a start has %v, want %v", got, want)
	}

	reader, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	tx, err := reader.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var rows int
	if err := tx.QueryRow(`SELECT count(*) FROM "lu_ledger"`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("the reader read %d rows: %v", rows, err)
	}

	var res migrate.Result
	var runErr error
	done := running(func() { res, runErr = migrate.Auto(ctx, db, cfg, cs) })
	deadline := time.After(30 * time.Second)
watch:
	for {
		select {
		case <-done:
			break watch
		case <-deadline:
			_ = tx.Rollback()
			ended(t, done, "the second start")
			t.Fatal("the second start did not end within 30 seconds while a reader held the ledger")
		default:
		}
		if mode, waiting := waitingOn(t, db, "lu_ledger"); waiting {
			_ = tx.Rollback()
			ended(t, done, "the second start")
			t.Fatalf("the second start on a ledger at its shape waited for %s on it behind an open reader; it must not alter the ledger", mode)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runErr != nil || len(res.Applied) != 0 {
		t.Fatalf("the second start: applied\n%s%v; want nothing and no error", res.Applied.Text(), runErr)
	}
	if err := tx.QueryRow(`SELECT count(*) FROM "lu_ledger"`).Scan(&rows); err != nil {
		t.Fatalf("the reader is no longer open after the second start, so the start was not held against it: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// luLedgerColumns is lu_ledger's columns, sorted, read from Postgres's own
// catalogue.
func luLedgerColumns(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'lu_ledger'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols[c] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(cols))
}

// waitingOn reports whether any session is waiting for a lock on table, and
// in which mode.
func waitingOn(t *testing.T, db *sql.DB, table string) (string, bool) {
	t.Helper()
	var mode string
	err := db.QueryRow(`SELECT mode FROM pg_catalog.pg_locks WHERE relation = to_regclass($1) AND NOT granted LIMIT 1`, table).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return mode, true
}
