package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// The central ledger's shape on real engines: a ledger created by an earlier
// release is upgraded in place, column by column, as often as a start runs;
// the earlier release's own reader still reads it; the read paths read a
// ledger nobody has upgraded; and an earlier release's RefuseUnknown and
// Status judge only the rows the migrator writes that break it.

// shapeEngine is one engine the shape tests run on.
type shapeEngine struct {
	d    render.Dialect
	open func(t *testing.T) *sql.DB
	// v016Create is the CREATE TABLE contrib/migrate v0.1.6 ran, for the
	// table shp_ledger, pinned as text: the ledger every installed database
	// has today.
	v016Create string
	// v016Select is the SELECT v0.1.6's Applied ran, pinned as text, which
	// a release still deployed beside a newer one keeps running.
	v016Select string
}

// shapeEngines is every engine with a ledger; Postgres and MySQL skip loudly
// without their DSN.
func shapeEngines() map[string]shapeEngine {
	return map[string]shapeEngine{
		"sqlite": {
			d:          sqlb.SQLiteDialect{},
			open:       sqliteFile,
			v016Create: `CREATE TABLE IF NOT EXISTS "shp_ledger" ("owner" TEXT NOT NULL, "name" TEXT NOT NULL, "checksum" TEXT NOT NULL, "applied_at" TEXT NOT NULL, PRIMARY KEY ("owner", "name"))`,
			v016Select: `SELECT "shp_ledger"."owner", "shp_ledger"."name", "shp_ledger"."checksum", "shp_ledger"."applied_at" FROM "shp_ledger"`,
		},
		"postgres": {
			d:          sqlb.PostgresDialect{},
			open:       func(t *testing.T) *sql.DB { return openEnv(t, "pgx", "SQLB_PG_DSN") },
			v016Create: `CREATE TABLE IF NOT EXISTS "shp_ledger" ("owner" TEXT NOT NULL, "name" TEXT NOT NULL, "checksum" TEXT NOT NULL, "applied_at" TEXT NOT NULL, PRIMARY KEY ("owner", "name"))`,
			v016Select: `SELECT "shp_ledger"."owner", "shp_ledger"."name", "shp_ledger"."checksum", "shp_ledger"."applied_at" FROM "shp_ledger"`,
		},
		"mysql": {
			d:          sqlb.MySQLDialect{},
			open:       func(t *testing.T) *sql.DB { return openEnv(t, "mysql", "SQLB_MYSQL_DSN") },
			v016Create: "CREATE TABLE IF NOT EXISTS `shp_ledger` (`owner` VARCHAR(255) NOT NULL, `name` VARCHAR(255) NOT NULL, `checksum` VARCHAR(255) NOT NULL, `applied_at` VARCHAR(255) NOT NULL, PRIMARY KEY (`owner`, `name`))",
			v016Select: "SELECT `shp_ledger`.`owner`, `shp_ledger`.`name`, `shp_ledger`.`checksum`, `shp_ledger`.`applied_at` FROM `shp_ledger`",
		},
	}
}

// eachShapeEngine runs fn on every engine as a subtest, on a fresh
// shp_ledger table that is dropped again afterwards.
func eachShapeEngine(t *testing.T, fn func(t *testing.T, e shapeEngine, db *sql.DB)) {
	engines := shapeEngines()
	for _, name := range slices.Sorted(maps.Keys(engines)) {
		e := engines[name]
		t.Run(name, func(t *testing.T) {
			db := e.open(t)
			drop := "DROP TABLE IF EXISTS " + e.d.QuoteIdent("shp_ledger")
			if _, err := db.Exec(drop); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = db.Exec(drop) })
			fn(t, e, db)
		})
	}
}

// ordersHistory is what the code under test knows: two migrations of the
// orders owner.
func ordersHistory() []migrate.Migration {
	return []migrate.Migration{
		{Owner: "orders", Name: "0001_tables", Script: ddl.Script{{SQL: "SELECT 1", Transactional: true}}},
		{Owner: "orders", Name: "0002_index", Script: ddl.Script{{SQL: "SELECT 2", Transactional: true}}},
	}
}

// insertRow writes one ledger row by hand, every value already SQL text, the
// columns named in cols.
func insertRow(t *testing.T, db *sql.DB, d render.Dialect, cols []string, values ...string) {
	t.Helper()
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = d.QuoteIdent(c)
	}
	q := "INSERT INTO " + d.QuoteIdent("shp_ledger") + " (" + strings.Join(quoted, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%s: %v", q[:min(len(q), 200)], err)
	}
}

// v016Cols are the columns v0.1.6 writes.
var v016Cols = []string{"owner", "name", "checksum", "applied_at"}

// v016Ledger creates the ledger as v0.1.6 did and writes three rows as its
// Apply did: orders' two migrations and one of another owner, at chosen
// instants, two of them equal.
func v016Ledger(t *testing.T, e shapeEngine, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(e.v016Create); err != nil {
		t.Fatal(err)
	}
	h := ordersHistory()
	insertRow(t, db, e.d, v016Cols, "'orders'", "'0001_tables'", "'"+migrate.Checksum(h[0].Script)+"'", "'2026-01-02T03:04:05Z'")
	insertRow(t, db, e.d, v016Cols, "'orders'", "'0002_index'", "'"+migrate.Checksum(h[1].Script)+"'", "'2026-01-02T03:04:06.5Z'")
	insertRow(t, db, e.d, v016Cols, "'widgets'", "'0001_tables'", "'c'", "'2026-01-02T03:04:05Z'")
}

// ledgerColumns reads the ledger table's columns and their types with the
// engine's own catalogue SQL, not the ledger's reader.
func ledgerColumns(t *testing.T, e shapeEngine, db *sql.DB) map[string]string {
	t.Helper()
	var q string
	switch render.DialectName(e.d) {
	case render.DialectPostgres:
		q = "SELECT column_name, data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'shp_ledger'"
	case render.DialectMySQL:
		q = "SELECT column_name, data_type FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'shp_ledger'"
	default:
		q = "SELECT name, type FROM pragma_table_info('shp_ledger')"
	}
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			t.Fatal(err)
		}
		out[name] = strings.ToLower(typ)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// shapeLedger is the ledger under test, on shp_ledger with the engine's lock.
func shapeLedger(t *testing.T, d render.Dialect) migrate.Ledger {
	t.Helper()
	l, err := migrate.NewLedger(d, "shp_ledger", migrate.EngineLock(d, "shp_lock"))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// rowKeys is each row as owner/name, in order.
func rowKeys(rs []migrate.AppliedMigration) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Owner + "/" + r.Name
	}
	return out
}

// TestLedger_CreatesAFreshLedgerWithEveryColumn pins that a database with no
// ledger gets every column at once, and that a second start, whose guarded
// ADD COLUMN statements now all find their column, changes nothing.
func TestLedger_CreatesAFreshLedgerWithEveryColumn(t *testing.T) {
	eachShapeEngine(t, func(t *testing.T, e shapeEngine, db *sql.DB) {
		ctx := context.Background()
		l := shapeLedger(t, e.d)
		for run := 1; run <= 2; run++ {
			if got, err := l.ApplyDB(ctx, db, ordersHistory()...); err != nil || (run == 2) != (len(got) == 0) {
				t.Fatalf("start %d: %v, %v", run, got, err)
			}
		}
		cols := ledgerColumns(t, e, db)
		want := []string{"applied_at", "applied_by", "checksum", "detail", "effect", "generation", "kind", "name", "owner", "seq", "state"}
		if got := slices.Sorted(maps.Keys(cols)); !slices.Equal(got, want) {
			t.Fatalf("columns %v, want %v", got, want)
		}
		rows, err := l.AppliedDB(ctx, db)
		if err != nil || !slices.Equal(rowKeys(rows), []string{"orders/0001_tables", "orders/0002_index"}) {
			t.Fatalf("applied %v, %v", rows, err)
		}
		for _, r := range rows {
			if r.Kind != migrate.RowMigration || r.Seq != 0 || r.Generation != 0 || r.Effect != "" {
				t.Errorf("Apply writes what it always wrote, read as a migration with no sequence: %+v", r)
			}
		}
	})
}

// TestLedger_UpgradesAnEarlierLedgerInPlace takes a ledger exactly as
// contrib/migrate v0.1.6 left it, with rows, through the read paths and then
// two starts of this release: the read paths must read it without changing
// it, each start must add only what is missing, the rows must come through
// untouched, and v0.1.6's own SELECT, pinned as text, must still read the
// upgraded table, since that release may still be running beside this one.
func TestLedger_UpgradesAnEarlierLedgerInPlace(t *testing.T) {
	eachShapeEngine(t, func(t *testing.T, e shapeEngine, db *sql.DB) {
		ctx := context.Background()
		v016Ledger(t, e, db)
		l := shapeLedger(t, e.d)
		want := []string{"orders/0001_tables", "widgets/0001_tables", "orders/0002_index"}

		// Applied and Status take no lock and alter nothing, so they must
		// read the four columns there are and leave the table as it is.
		before, err := l.AppliedDB(ctx, db)
		if err != nil || !slices.Equal(rowKeys(before), want) {
			t.Fatalf("Applied on a ledger never upgraded: %v, %v", rowKeys(before), err)
		}
		st, err := l.StatusDB(ctx, db, ordersHistory()...)
		if err != nil || !st.Current() {
			t.Fatalf("Status on a ledger never upgraded: %+v, %v", st, err)
		}
		if got := slices.Sorted(maps.Keys(ledgerColumns(t, e, db))); !slices.Equal(got, []string{"applied_at", "checksum", "name", "owner"}) {
			t.Fatalf("a read path altered the ledger: %v", got)
		}

		// Two starts: the first adds the seven columns, the second finds
		// them and must not fail on a column that exists.
		for run := 1; run <= 2; run++ {
			if got, err := l.ApplyDB(ctx, db, ordersHistory()...); err != nil || len(got) != 0 {
				t.Fatalf("start %d on the earlier ledger: %v, %v", run, got, err)
			}
		}
		cols := ledgerColumns(t, e, db)
		if len(cols) != 11 {
			t.Fatalf("columns after the upgrade: %v", cols)
		}
		if render.DialectName(e.d) == render.DialectMySQL && (cols["state"] != "mediumtext" || cols["detail"] != "mediumtext") {
			t.Errorf("MySQL state and detail must be mediumtext: %v", cols)
		}
		after, err := l.AppliedDB(ctx, db)
		if err != nil || len(after) != len(before) {
			t.Fatalf("Applied after the upgrade: %v, %v", after, err)
		}
		for i := range before {
			if after[i] != before[i] {
				t.Errorf("row %d changed in the upgrade: %+v, was %+v", i, after[i], before[i])
			}
		}

		// The earlier release's reader, verbatim.
		rows, err := db.Query(e.v016Select)
		if err != nil {
			t.Fatalf("v0.1.6's SELECT on the upgraded ledger: %v", err)
		}
		var read []string
		for rows.Next() {
			var o, n, c, a string
			if err := rows.Scan(&o, &n, &c, &a); err != nil {
				t.Fatal(err)
			}
			read = append(read, o+"/"+n)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		slices.Sort(read)
		if !slices.Equal(read, slices.Sorted(slices.Values(want))) {
			t.Errorf("v0.1.6's SELECT read %v", read)
		}

		// A state of more than 64 KB fits, which MySQL's TEXT would not
		// hold and its VARCHAR(255) even less.
		big := strings.Repeat("x", 70_000)
		insertRow(t, db, e.d, append(slices.Clone(v016Cols), "seq", "kind", "generation", "state"),
			"'orders'", "'state/1'", "'d1:0'", "'2026-01-02T03:04:07Z'", "1", "'state'", "1", "'"+big+"'")
		var n int
		if err := db.QueryRow("SELECT length(" + e.d.QuoteIdent("state") + ") FROM " + e.d.QuoteIdent("shp_ledger") + " WHERE " + e.d.QuoteIdent("name") + " = 'state/1'").Scan(&n); err != nil || n != len(big) {
			t.Errorf("a 70 KB state read back as %d bytes: %v", n, err)
		}
	})
}

// TestLedger_IgnoresAutoRowsButRefusesBreaking is the bridge an application
// ships before it switches to the migrator: this release's RefuseUnknown and
// Status, given the migrations the application knows, ignore the state and
// additive change rows the migrator writes under the same owner, and refuse
// and report a breaking change by name. Applied orders the rows written
// without a sequence first, by time, and then the migrator's by sequence,
// whatever their times say.
func TestLedger_IgnoresAutoRowsButRefusesBreaking(t *testing.T) {
	eachShapeEngine(t, func(t *testing.T, e shapeEngine, db *sql.DB) {
		ctx := context.Background()
		l := shapeLedger(t, e.d)
		strict := l.RefuseUnknown()
		if got, err := l.ApplyDB(ctx, db, ordersHistory()...); err != nil || len(got) != 2 {
			t.Fatalf("first start: %v, %v", got, err)
		}
		all := append(slices.Clone(v016Cols), "seq", "kind", "generation", "effect", "detail", "applied_by", "state")
		// Times earlier than the migrations', so only the sequence can put
		// these rows after them.
		insertRow(t, db, e.d, all, "'orders'", "'change/1'", "'d1:a'", "'2000-01-01T00:00:00Z'", "1", "'change'", "2", "'additive'", "'orders.color: add column'", "'example.com/orders v1.2.3'", "NULL")
		insertRow(t, db, e.d, all, "'orders'", "'state/2'", "'d1:b'", "'2000-01-01T00:00:00Z'", "2", "'state'", "2", "NULL", "'1 table'", "'example.com/orders v1.2.3'", "'sqlb-def 1'")
		insertRow(t, db, e.d, all, "'orders'", "'statement/backfill'", "'d1:c'", "'2000-01-01T00:00:00Z'", "3", "'statement'", "2", "NULL", "NULL", "NULL", "NULL")

		rows, err := l.AppliedDB(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"orders/0001_tables", "orders/0002_index", "orders/change/1", "orders/state/2", "orders/statement/backfill"}; !slices.Equal(rowKeys(rows), want) {
			t.Fatalf("Applied order %v, want %v", rowKeys(rows), want)
		}
		change := rows[2]
		if change.Kind != migrate.RowChange || change.Seq != 1 || change.Generation != 2 || change.Effect != migrate.EffectAdditive {
			t.Errorf("change row read as %+v", change)
		}
		if got, err := strict.ApplyDB(ctx, db, ordersHistory()...); err != nil || len(got) != 0 {
			t.Fatalf("RefuseUnknown must ignore state, additive change and statement rows: %v, %v", got, err)
		}
		if st, err := l.StatusDB(ctx, db, ordersHistory()...); err != nil || !st.Current() {
			t.Fatalf("Status must report current: %+v, %v", st, err)
		}

		insertRow(t, db, e.d, all, "'orders'", "'change/4'", "'d1:d'", "'2000-01-01T00:00:00Z'", "4", "'change'", "3", "'breaking'", "'orders.name: rename to title'", "NULL", "NULL")
		_, err = strict.ApplyDB(ctx, db, ordersHistory()...)
		if !errors.Is(err, migrate.ErrUnknownMigration) || !strings.Contains(err.Error(), "orders/change/4") || strings.Contains(err.Error(), "change/1") || strings.Contains(err.Error(), "state/2") {
			t.Fatalf("RefuseUnknown must refuse the breaking change by name, and only it: %v", err)
		}
		st, err := l.StatusDB(ctx, db, ordersHistory()...)
		if err != nil || !slices.Equal(st.UnknownNames(), []string{"orders/change/4"}) || !st.Newer() {
			t.Fatalf("Status must report the breaking change as unknown: %+v, %v", st, err)
		}
		if got, err := l.ApplyDB(ctx, db, ordersHistory()...); err != nil || len(got) != 0 {
			t.Fatalf("plain Apply still ignores what it does not know: %v, %v", got, err)
		}
	})
}
