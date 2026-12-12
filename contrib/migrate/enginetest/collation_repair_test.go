package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The recipe in docs/migrate/versioned.md, "Repairing a drifted SQLite
// collation", executed. A SQLite column given a collation outside the files
// stops versioned Up at the next file that rebuilds its table, with
// ErrColumnDrifted, and no file can repair it: the database is stuck before
// that file, and a file declaring the collation comes after it. SQLite has no ALTER for a
// collation, so the repair is SQLite's own table rebuild, run by hand, from
// the CREATE TABLE text the database keeps with only the COLLATE removed, so
// nothing but the collation changes whichever release the database is at.

// repairedNotes is acme/notes at gen under prefix: prefix_notes (id, title)
// with the index prefix_notes_by_title, title nullable at generation 1 and
// NOT NULL from 2, which SQLite makes by a rebuild; nocase declares title
// COLLATE NOCASE.
func repairedNotes(prefix string, gen int, nocase bool) migrate.Contribution {
	n := sqlb.Table{Name: prefix + "_notes"}
	id, title := sqlb.Col[int64](n, "id"), sqlb.Col[string](n, "title")
	spec := ddl.ColumnSpec(ddl.Column(sqlb.Col[*string](n, "title")))
	if gen >= 2 {
		spec = ddl.Column(title)
	}
	ct := sqliteddl.CreateTable(n).Column(ddl.Column(id), spec).Clause(sqliteddl.PrimaryKey(id)).
		Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: prefix + "_notes_by_title"}, n).OnColumns(title))
	if nocase {
		ct = ct.Clause(sqliteddl.ColumnCollate(title, sqliteddl.NoCase))
	}
	return migrate.Contribution{Owner: "acme/notes", Generation: gen, Tables: []migrate.Table{ct}}
}

// TestRawRecipes_SQLiteRepairADriftedCollation applies generation 1's file,
// gives title COLLATE NOCASE by hand with a table that references the notes
// and a view over them, and requires Up to refuse generation 2's rebuild. A
// definition that declares the collation now diffs to a collation change,
// but its file comes after generation 2's, which Up still refuses: a
// database stuck before a file already written is what the recipe is for.
// The test runs the recipe on one connection, as the page writes it under
// this test's names, and requires Up to apply the file, the column to
// compare with case again, the rows, the index, the reference and the view
// to be intact, and no foreign-key violation; then Up of the declared change
// gives title NOCASE back, the normal way. Measured on SQLite 3.50.3, each by taking the step
// out: without dropping the view first the RENAME fails ("error in view
// ...: no such table"), with foreign keys on the DROP TABLE fails ("FOREIGN
// KEY constraint failed"), and the DROP TABLE takes the index with it.
func TestRawRecipes_SQLiteRepairADriftedCollation(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	for name, open := range sqliteDBs {
		t.Run(name, func(t *testing.T) {
			db := open(t)
			cfg := autoConfig(autoEngines()["sqlite"], "sr")
			dir := migrate.Directory{Engine: migrate.EngineSQLite}
			for gen := 1; gen <= 2; gen++ {
				f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "notes", Now: at.Add(time.Duration(gen) * time.Hour)}, repairedNotes("sr", gen, false))
				if err != nil {
					t.Fatalf("Diff at generation %d: %v", gen, err)
				}
				dir.Files = append(slices.Clone(dir.Files), f)
			}
			if _, err := migrate.Up(ctx, db, cfg, migrate.Directory{Engine: dir.Engine, Files: dir.Files[:1]}, migrate.UpOptions{}); err != nil {
				t.Fatal(err)
			}
			// The drift: an operator's own rebuild that gave title
			// COLLATE NOCASE, and objects of the operator's that depend on
			// the table.
			for _, q := range []string{
				`INSERT INTO sr_notes (id, title) VALUES (1, 'widget'), (2, 'Gadget')`,
				`PRAGMA foreign_keys = OFF`,
				`CREATE TABLE sr_notes_new ("id" INTEGER NOT NULL, "title" TEXT COLLATE NOCASE, PRIMARY KEY ("id"))`,
				`INSERT INTO sr_notes_new SELECT id, title FROM sr_notes`,
				`DROP TABLE sr_notes`,
				`ALTER TABLE sr_notes_new RENAME TO sr_notes`,
				`CREATE INDEX "sr_notes_by_title" ON "sr_notes" ("title")`,
				`PRAGMA foreign_keys = ON`,
				`CREATE TABLE sr_pins (note_id INTEGER NOT NULL REFERENCES sr_notes (id))`,
				`INSERT INTO sr_pins VALUES (1)`,
				`CREATE VIEW sr_titles AS SELECT title FROM sr_notes`,
			} {
				mustExec(t, db, q)
			}
			t.Cleanup(func() {
				_, _ = db.Exec(`DROP VIEW IF EXISTS sr_titles`)
				_, _ = db.Exec(`DROP TABLE IF EXISTS sr_pins`)
			})
			if nocaseMatches(t, db, "sr") != 1 {
				t.Fatal("the drift did not make title compare without case")
			}
			if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); !errors.Is(err, migrate.ErrColumnDrifted) {
				t.Fatalf("Up over the drifted column: %v, want ErrColumnDrifted", err)
			}
			// Declaring the collation is a file of its own, the declared
			// change, which runs after generation 2's: Up still stops there.
			nocase, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "nocase", Now: at.Add(3 * time.Hour)}, repairedNotes("sr", 3, true))
			if err != nil || !slices.ContainsFunc(nocase.Ops, func(op migrate.Op) bool { return op.Kind == migrate.ChangeAlterCollation }) {
				t.Fatalf("Diff declaring the collation: %v, ops %+v, want an alter collation", err, nocase.Ops)
			}
			declared := migrate.Directory{Engine: dir.Engine, Files: append(slices.Clone(dir.Files), nocase)}
			if _, err := migrate.Up(ctx, db, cfg, declared, migrate.UpOptions{}); !errors.Is(err, migrate.ErrColumnDrifted) {
				t.Fatalf("Up with the declared change after the stuck file: %v, want ErrColumnDrifted at generation 2", err)
			}

			// Step 1 of the recipe: what the database keeps for the table.
			var create string
			if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type = 'table' AND name = 'sr_notes'`).Scan(&create); err != nil {
				t.Fatal(err)
			}
			// Step 2: the same text under another name, with only the
			// COLLATE the files never stated taken out.
			if want := `CREATE TABLE "sr_notes" ("id" INTEGER NOT NULL, "title" TEXT COLLATE NOCASE, PRIMARY KEY ("id"))`; create != want {
				t.Fatalf("the CREATE TABLE text the recipe edits:\n%s\nwant\n%s", create, want)
			}
			repaired := `CREATE TABLE "sr_notes_repair" ("id" INTEGER NOT NULL, "title" TEXT, PRIMARY KEY ("id"))`

			// Steps 3 to 7, on one connection: PRAGMA foreign_keys is per
			// connection, and the sqlite3 shell is one.
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			for _, q := range []string{
				`PRAGMA foreign_keys = OFF`,
				`BEGIN IMMEDIATE`,
				`DROP VIEW "sr_titles"`,
				repaired,
				`INSERT INTO "sr_notes_repair" ("id", "title") SELECT "id", "title" FROM "sr_notes"`,
				`DROP TABLE "sr_notes"`,
				`ALTER TABLE "sr_notes_repair" RENAME TO "sr_notes"`,
				`CREATE INDEX "sr_notes_by_title" ON "sr_notes" ("title")`,
				`CREATE VIEW sr_titles AS SELECT title FROM sr_notes`,
			} {
				if _, err := conn.ExecContext(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			if violations := repairRowCount(t, conn, `PRAGMA foreign_key_check`); violations != 0 {
				t.Fatalf("PRAGMA foreign_key_check returned %d rows", violations)
			}
			for _, q := range []string{`COMMIT`, `PRAGMA foreign_keys = ON`} {
				if _, err := conn.ExecContext(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			_ = conn.Close()
			if n := repairRowCount(t, db, `SELECT name FROM sqlite_schema WHERE type = 'index' AND name = 'sr_notes_by_title' AND tbl_name = 'sr_notes'`); n != 1 {
				t.Fatal("the recipe did not recreate the index the DROP TABLE removed")
			}

			if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); err != nil {
				t.Fatalf("Up after the repair: %v", err)
			}
			if got := collatedNotesText(t, db, "sr"); strings.Contains(got, "COLLATE") || !strings.Contains(got, `"title" TEXT NOT NULL`) {
				t.Errorf("after the repair and generation 2 the table is %s", got)
			}
			if nocaseMatches(t, db, "sr") != 0 {
				t.Error("title still compares without case")
			}
			var rows, pins, viewRows, index int
			for q, dst := range map[string]*int{
				`SELECT count(*) FROM sr_notes`:                                               &rows,
				`SELECT count(*) FROM sr_pins JOIN sr_notes ON sr_notes.id = sr_pins.note_id`: &pins,
				`SELECT count(*) FROM sr_titles`:                                              &viewRows,
				`SELECT count(*) FROM sqlite_schema WHERE type = 'index' AND name = 'sr_notes_by_title' AND tbl_name = 'sr_notes'`: &index,
			} {
				if err := db.QueryRowContext(ctx, q).Scan(dst); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			if rows != 2 || pins != 1 || viewRows != 2 || index != 1 {
				t.Errorf("rows %d, pinned %d, view rows %d, index %d; want 2, 1, 2, 1", rows, pins, viewRows, index)
			}
			if violations := repairRowCount(t, db, `PRAGMA foreign_key_check`); violations != 0 {
				t.Errorf("PRAGMA foreign_key_check returned %d rows", violations)
			}

			// Then the declared change, which is how a collation is
			// changed: the rebuild keeps the rows, the reference and the
			// view.
			if _, err := migrate.Up(ctx, db, cfg, declared, migrate.UpOptions{}); err != nil {
				t.Fatalf("Up of the declared change: %v", err)
			}
			if nocaseMatches(t, db, "sr") != 1 || repairRowCount(t, db, `SELECT title FROM sr_titles`) != 2 || repairRowCount(t, db, `SELECT note_id FROM sr_pins`) != 1 {
				t.Error("after the declared change title does not compare without case, or the view or the reference lost a row")
			}
		})
	}
}

// repairRowCount counts the rows q returns.
func repairRowCount(t *testing.T, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string) int {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n
}
