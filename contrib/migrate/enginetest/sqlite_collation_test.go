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

// A SQLite column's collation lives only in its table's CREATE TABLE text,
// and SQLite changes a table by rebuilding it from its declaration. A column
// given COLLATE NOCASE outside the declaration, by hand or by an older
// release, therefore lost it on the next rebuild, in Auto and in versioned
// Up alike, and every lookup on it silently became case-sensitive: the
// catalogue read no SQLite collation, so the planner could not see what the
// rebuild would drop. Measured on SQLite 3.50.3 before the fix: both modes
// rebuilt "title" without its COLLATE NOCASE.

// collatedNotes is acme/notes at gen under prefix: prefix_notes (id, title),
// title nullable at generation 1 and NOT NULL from 2, which SQLite makes by
// a rebuild; collate gives title COLLATE NOCASE in the declaration.
func collatedNotes(prefix string, gen int, collate bool) migrate.Contribution {
	n := sqlb.Table{Name: prefix + "_notes"}
	id := sqlb.Col[int64](n, "id")
	title := ddl.ColumnSpec(ddl.Column(sqlb.Col[*string](n, "title")))
	if gen >= 2 {
		title = ddl.Column(sqlb.Col[string](n, "title"))
	}
	ct := sqliteddl.CreateTable(n).Column(ddl.Column(id), title).Clause(sqliteddl.PrimaryKey(id))
	if collate {
		ct = ct.Clause(sqliteddl.ColumnCollate(sqlb.Col[string](n, "title"), sqliteddl.NoCase))
	}
	return migrate.Contribution{Owner: "acme/notes", Generation: gen, Tables: []migrate.Table{ct}}
}

// collatedNotesText is prefix_notes's CREATE TABLE as SQLite keeps it.
func collatedNotesText(t *testing.T, db *sql.DB, prefix string) string {
	t.Helper()
	var text string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", prefix+"_notes").Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

// nocaseMatches is how many rows of prefix_notes match 'WIDGET' by title,
// which is 1 only while title compares without case.
func nocaseMatches(t *testing.T, db *sql.DB, prefix string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + prefix + "_notes WHERE title = 'WIDGET'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// sqliteDBs are the two SQLite databases a test runs on: a file with a pool,
// and one in memory on its one connection.
var sqliteDBs = map[string]func(t *testing.T) *sql.DB{
	"file": sqliteFile,
	"memory": func(t *testing.T) *sql.DB {
		db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	},
}

// TestAuto_SQLiteRebuildRefusesToDropAnUndeclaredCollation adopts a table
// made by hand with title COLLATE NOCASE, which the declaration does not
// state: the run reports it and changes nothing. The next generation makes
// title NOT NULL, which SQLite makes by a rebuild from the declaration, and
// the run is refused, naming the collation, with the table untouched. With
// the collation declared, the rebuild runs and keeps it.
func TestAuto_SQLiteRebuildRefusesToDropAnUndeclaredCollation(t *testing.T) {
	ctx := context.Background()
	for name, open := range sqliteDBs {
		t.Run(name, func(t *testing.T) {
			db := open(t)
			e := autoEngines()["sqlite"]
			cfg := autoConfig(e, "sc")
			for _, q := range []string{
				`CREATE TABLE sc_notes (id INTEGER NOT NULL, title TEXT COLLATE NOCASE, PRIMARY KEY (id))`,
				`INSERT INTO sc_notes (id, title) VALUES (1, 'widget')`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			res, err := migrate.Auto(ctx, db, cfg, collatedNotes("sc", 1, false))
			if err != nil {
				t.Fatal(err)
			}
			if f, ok := findingAbout(res.Findings, "collation: live NOCASE, declared none"); !ok || !strings.Contains(f.Message, "BINARY") {
				t.Fatalf("adopting a column with an undeclared collation: findings %+v, want it reported", res.Findings)
			}
			before := collatedNotesText(t, db, "sc")
			_, err = migrate.Auto(ctx, db, cfg, collatedNotes("sc", 2, false))
			if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), `the collation NOCASE of column "title"`) {
				t.Fatalf("a rebuild that would drop title's COLLATE NOCASE: %v, want it refused, naming it", err)
			}
			if got := collatedNotesText(t, db, "sc"); got != before || nocaseMatches(t, db, "sc") != 1 {
				t.Fatalf("after the refusal the table is %s", got)
			}
			if _, err := migrate.Auto(ctx, db, cfg, collatedNotes("sc", 2, true)); err != nil {
				t.Fatalf("the rebuild with the collation declared: %v", err)
			}
			if got := collatedNotesText(t, db, "sc"); !strings.Contains(got, `"title" TEXT COLLATE NOCASE NOT NULL`) || nocaseMatches(t, db, "sc") != 1 {
				t.Fatalf("after the rebuild the table is %s", got)
			}
		})
	}
}

// TestVersioned_SQLiteUpRefusesARebuildDroppingACollation writes a file per
// generation of collatedNotes with no collation declared, applies the first,
// gives title COLLATE NOCASE by hand (SQLite's own rebuild), and requires Up
// to refuse the file that rebuilds the table with ErrColumnDrifted, leaving
// the column as it was, where it once dropped the collation in silence.
func TestVersioned_SQLiteUpRefusesARebuildDroppingACollation(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for name, open := range sqliteDBs {
		t.Run(name, func(t *testing.T) {
			db := open(t)
			e := autoEngines()["sqlite"]
			cfg := autoConfig(e, "sv")
			dir := migrate.Directory{Engine: migrate.EngineSQLite}
			for gen := 1; gen <= 2; gen++ {
				f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "notes", Now: at.Add(time.Duration(gen) * time.Hour)}, collatedNotes("sv", gen, false))
				if err != nil {
					t.Fatalf("Diff at generation %d: %v", gen, err)
				}
				dir.Files = append(slices.Clone(dir.Files), f)
			}
			if _, err := migrate.Up(ctx, db, cfg, migrate.Directory{Engine: dir.Engine, Files: dir.Files[:1]}, migrate.UpOptions{}); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{
				`INSERT INTO sv_notes (id, title) VALUES (1, 'widget')`,
				`CREATE TABLE sv_notes_new (id INTEGER NOT NULL, title TEXT COLLATE NOCASE, PRIMARY KEY (id))`,
				`INSERT INTO sv_notes_new SELECT id, title FROM sv_notes`,
				`DROP TABLE sv_notes`,
				`ALTER TABLE sv_notes_new RENAME TO sv_notes`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			before := collatedNotesText(t, db, "sv")
			_, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{})
			if !errors.Is(err, migrate.ErrColumnDrifted) || !strings.Contains(err.Error(), `column "title" has the collation NOCASE`) {
				t.Fatalf("Up rebuilding a column given a collation by hand: %v, want ErrColumnDrifted naming it", err)
			}
			if got := collatedNotesText(t, db, "sv"); got != before || nocaseMatches(t, db, "sv") != 1 {
				t.Fatalf("after the refusal the table is %s", got)
			}
		})
	}
}
