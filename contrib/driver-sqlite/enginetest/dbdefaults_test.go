package enginetest

import (
	"context"
	"database/sql"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	driversqlite "github.com/ubgo/sqlb/contrib/driver-sqlite"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/sqlite"
)

// A SQLite application that wants the database to stamp a row's creation time
// and give it a random id, as Postgres's now() and gen_random_uuid() do, with
// the columns read back through the same Col declarations.

var (
	dbdNotes   = sqlb.Table{Name: "dbd_notes", Alias: "n"}
	dbdID      = sqlb.Col[string](dbdNotes, "id")
	dbdCreated = sqlb.Col[time.Time](dbdNotes, "created_at")
	dbdBody    = sqlb.Col[string](dbdNotes, "body")
)

func dbdTable() *sqlite.CreateTableReady {
	return sqlite.CreateTable(dbdNotes).
		Column(ddl.Column(dbdID).DefaultExpr(sqlite.RandomUUID()), ddl.Column(dbdCreated).DefaultExpr(sqlite.UTCNow()), ddl.Column(dbdBody)).
		Clause(sqlite.PrimaryKey(dbdID))
}

var uuidForm = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestTask_SQLiteStampsCreationTimeAndID creates a table whose id and
// creation time are database defaults, inserts rows that set neither, and
// reads both back through the declarations: the time as a time.Time in UTC
// between the moments before and after the insert, to the millisecond, and
// the id as a version 4 UUID, every one distinct. It runs under the driver's
// default time format and under _time_format=sqlite, because what it proves
// is that the default reads back whatever the driver writes.
func TestTask_SQLiteStampsCreationTimeAndID(t *testing.T) {
	for _, format := range []string{"", "sqlite"} {
		t.Run("time format "+format, func(t *testing.T) {
			ctx := context.Background()
			db := dbdOpen(t, format)
			s, err := dbdTable().Build()
			run(t, db, s, err)
			before := time.Now().UTC().Truncate(time.Millisecond)
			const rows = 200
			for i := range rows {
				q, err := sqlite.Insert(dbdNotes).Row(sqlb.Set(dbdBody, "note")).Build()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, q.SQL, q.Args...); err != nil {
					t.Fatalf("row %d: %v", i, err)
				}
			}
			after := time.Now().UTC()
			var id string
			var created time.Time
			q, err := sqlite.Select().Columns(sqlb.Bind(dbdID, &id), sqlb.Bind(dbdCreated, &created)).From(dbdNotes).Build()
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			err = sqlb.Each(ctx, db, q, func() error {
				if created.Before(before) || created.After(after) || created.Location() != time.UTC {
					t.Errorf("created_at %v is not in UTC between %v and %v", created, before, after)
				}
				if !uuidForm.MatchString(id) || seen[id] {
					t.Errorf("id %q is not a fresh version 4 UUID", id)
				}
				seen[id] = true
				return nil
			})
			if err != nil || len(seen) != rows {
				t.Fatalf("read %d ids, %v", len(seen), err)
			}
		})
	}
}

// TestDDL_SQLiteUTCNowSortsAmongBoundTimes measures the ordering claim on
// UTCNow: the text it writes sorts in time order among the texts the driver
// writes for bound times in UTC, under both of the driver's write formats,
// including a bound time on a whole second (no fraction written), one equal
// to the default's instant, and ones in the same millisecond's neighbours.
// The default's instant is fixed by giving strftime a time rather than
// 'now', the only difference from UTCNow's text.
func TestDDL_SQLiteUTCNowSortsAmongBoundTimes(t *testing.T) {
	at := func(ms int) time.Time { return time.Date(2026, 12, 14, 9, 30, 0, ms*int(time.Millisecond), time.UTC) }
	for _, format := range []string{"", "sqlite"} {
		t.Run("time format "+format, func(t *testing.T) {
			ctx := context.Background()
			db := dbdOpen(t, format)
			s, err := dbdTable().Build()
			run(t, db, s, err)
			// The default's instant is 09:30:00.250: UTCNow's own text with
			// that time in place of 'now'.
			now, err := sqlite.Select().Exprs(sqlite.UTCNow()).Build()
			if err != nil || !strings.Contains(now.SQL, "'now'") {
				t.Fatalf("UTCNow renders %s, %v", now.SQL, err)
			}
			fixed := strings.Replace(strings.TrimPrefix(now.SQL, "SELECT "), "'now'", "'2026-12-14 09:30:00.250'", 1)
			if _, err := db.ExecContext(ctx, `INSERT INTO dbd_notes (id, created_at, body) VALUES ('d', `+fixed+`, 'default')`); err != nil {
				t.Fatal(err)
			}
			bound := map[string]time.Time{"whole": at(0), "before": at(249), "equal": at(250), "between": at(250).Add(500 * time.Microsecond), "after": at(251), "later": at(1500)}
			for name, v := range bound {
				q, err := sqlite.Insert(dbdNotes).Row(sqlb.Set(dbdID, name), sqlb.Set(dbdCreated, v), sqlb.Set(dbdBody, name)).Build()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, q.SQL, q.Args...); err != nil {
					t.Fatal(err)
				}
			}
			var created time.Time
			var body string
			q, err := sqlite.Select().Columns(sqlb.Bind(dbdCreated, &created), sqlb.Bind(dbdBody, &body)).From(dbdNotes).Order(sqlb.OrderBy(dbdCreated, sqlb.SortAsc)).Build()
			if err != nil {
				t.Fatal(err)
			}
			var order []string
			var times []time.Time
			if err := sqlb.Each(ctx, db, q, func() error { order, times = append(order, body), append(times, created); return nil }); err != nil {
				t.Fatal(err)
			}
			if !slices.IsSortedFunc(times, func(a, b time.Time) int { return a.Compare(b) }) || len(times) != 7 {
				t.Errorf("ORDER BY created_at gave %v", order)
			}
			if i := slices.Index(order, "default"); i < 0 || !times[i].Equal(at(250)) {
				t.Errorf("the default's row reads back as %v", times)
			}
		})
	}
}

// dbdOpen opens a file database with the driver's default pragmas and, when
// format is not empty, the driver's _time_format parameter.
func dbdOpen(t *testing.T, format string) *sql.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "notes.db")
	if format != "" {
		dsn += "?_time_format=" + format
	}
	db, err := driversqlite.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestDDL_SQLiteDefaultsAreReadBackAsDeclared reads the two defaults from the
// catalogue and compares them with the description, which is what
// contrib/vet and contrib/migrate do: equal, so neither reports a drift on a
// table created with them.
func TestDDL_SQLiteDefaultsAreReadBackAsDeclared(t *testing.T) {
	ctx := context.Background()
	db := dbdOpen(t, "")
	s, err := dbdTable().Build()
	run(t, db, s, err)
	desc, err := dbdTable().Describe()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := catalog.Read(ctx, db, sqlite.Dialect{}, []string{"dbd_notes"})
	if err != nil {
		t.Fatal(err)
	}
	live := snap.Tables["dbd_notes"]
	for _, c := range desc.Columns {
		i := slices.IndexFunc(live.Columns, func(l catalog.Column) bool { return l.Name == c.Name })
		if i < 0 {
			t.Fatalf("no column %s", c.Name)
		}
		if v := catalog.CompareDefault(c, live.Columns[i].Default); v != catalog.DefaultsEqual {
			t.Errorf("%s: declared %q, live %v: verdict %d", c.Name, c.Default, live.Columns[i].Default, v)
		}
	}
}

// TestDDL_SQLiteColumnCheckOnAnAddedColumn adds a column carrying its own
// CHECK to a table with rows, which SQLite takes where it refuses a table
// constraint afterwards: the rows already there hold NULL, which passes; a
// value outside the set is refused and one inside stored; the catalogue reads
// the check back with the text Describe gives. Then the engine half of the
// documented rule: a NOT NULL column whose default fails its check is
// refused on a table with rows and accepted on an empty one. And SQLite takes
// a column's check that names another column, which MySQL refuses.
func TestDDL_SQLiteColumnCheckOnAnAddedColumn(t *testing.T) {
	ctx := context.Background()
	db := openPeople(t)
	run(t, db, nil, insertPeople(ctx, db, 1, 2))
	tier := sqlb.Col[*string](ddlPeople, "tier")
	free, pro := "free", "pro"
	known := sqlite.TableConstraint{Table: ddlPeople, Name: "people_tier_known"}
	add := sqlite.AlterTable(ddlPeople).Clause(sqlite.AddColumn(ddl.Column(tier), sqlite.ColumnOneOf(known, tier, &free, &pro)))
	s, err := add.Build()
	if want := `ALTER TABLE "people" ADD COLUMN "tier" TEXT CONSTRAINT "people_tier_known" CHECK ("tier" IN ('free', 'pro'))`; err != nil || s[0].SQL != want {
		t.Fatalf("got %v, %v\nwant %s", s.SQL(), err, want)
	}
	run(t, db, s, err)
	if _, err := db.ExecContext(ctx, `UPDATE people SET tier = 'gold' WHERE id = 1`); err == nil {
		t.Error("a tier outside the set was stored; the added column's CHECK is missing")
	}
	if _, err := db.ExecContext(ctx, `UPDATE people SET tier = 'pro' WHERE id = 1`); err != nil {
		t.Errorf("a tier inside the set was refused: %v", err)
	}
	desc, err := sqlite.CreateTable(ddlPeople).Column(ddl.Column(ddlID), ddl.Column(tier)).Clause(sqlite.ColumnOneOf(known, tier, &free, &pro)).Describe()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := catalog.Read(ctx, db, sqlite.Dialect{}, []string{"people"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(snap.Tables["people"].Checks, desc.Checks[0]) {
		t.Errorf("the catalogue reads %v, the description %v", snap.Tables["people"].Checks, desc.Checks)
	}

	plan := sqlb.Col[string](ddlPeople, "plan")
	basic := ddl.Column(plan).Default("basic")
	planCheck := sqlite.ColumnOneOf(sqlite.TableConstraint{Table: ddlPeople, Name: "people_plan_known"}, plan, "free", "pro")
	s, err = sqlite.AlterTable(ddlPeople).Clause(sqlite.AddColumn(basic, planCheck)).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, s[0].SQL); err == nil {
		t.Error("a column whose default fails its check was added to a table with rows")
	}
	empty := openPeople(t)
	if _, err := empty.ExecContext(ctx, s[0].SQL); err != nil {
		t.Errorf("the same column on an empty table: %v", err)
	}

	other := sqlite.ColumnCheck(sqlite.TableConstraint{Table: ddlPeople, Name: "people_note_not_email"}, sqlb.Col[*string](ddlPeople, "note"),
		sqlb.NotEqExpr(sqlb.Col[string](ddlPeople, "note"), ddlEmail))
	s, err = sqlite.AlterTable(ddlPeople).Clause(sqlite.AddColumn(ddl.Column(sqlb.Col[*string](ddlPeople, "note")), other)).Build()
	run(t, db, s, err)
}

// insertPeople inserts people with the given ids.
func insertPeople(ctx context.Context, db *sql.DB, ids ...int64) error {
	for _, id := range ids {
		q, err := sqlite.Insert(ddlPeople).Row(sqlb.Set(ddlID, id), sqlb.Set(ddlEmail, "p@example.com")).Build()
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, q.SQL, q.Args...); err != nil {
			return err
		}
	}
	return nil
}
