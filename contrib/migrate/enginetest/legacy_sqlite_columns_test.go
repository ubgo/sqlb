package enginetest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// sqliteNotes is one owner's one table on SQLite.
func sqliteNotes() migrate.Contribution {
	notes := sqlb.Table{Name: "notes"}
	id, body := sqlb.Col[int64](notes, "id"), sqlb.Col[string](notes, "body")
	return migrate.Contribution{Owner: "acme/notes", Generation: 1, Tables: []migrate.Table{
		sqliteddl.CreateTable(notes).Column(ddl.Column(id), ddl.Column(body)).Clause(sqliteddl.PrimaryKey(id)),
	}}
}

// TestAuto_SQLiteRefusesALegacyLedgerMissingColumns pins that a legacy
// ledger without the four columns is refused, naming the ones it lacks, by
// every call that reads it, and that nothing is created or adopted. SQLite
// reads a double-quoted name that is no column as a string, so without the
// check SELECT "owner" returned the text owner on every row, and Auto
// adopted nothing for acme/notes and created its table as on a fresh
// database. A ledger whose columns are spelt in upper case is the same
// columns to SQLite and is adopted.
func TestAuto_SQLiteRefusesALegacyLedgerMissingColumns(t *testing.T) {
	ctx := context.Background()
	db := fileDB(t)
	for _, q := range []string{
		"CREATE TABLE old_migrations (name TEXT NOT NULL, checksum TEXT NOT NULL, ran_at TEXT NOT NULL)",
		"INSERT INTO old_migrations VALUES ('001_notes', 'abc', '2026-11-01T10:00:00Z')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cfg := migrate.Config{Dialect: sqliteddl.Dialect{}, Legacy: []migrate.LegacyLedger{{Table: "old_migrations", Owner: "acme/notes"}}}
	want := "it has no column owner, applied_at"
	if _, err := migrate.Auto(ctx, db, cfg, sqliteNotes()); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Auto on a legacy ledger missing owner and applied_at: %v, want %q", err, want)
	}
	if _, err := migrate.PlanDB(ctx, db, cfg, sqliteNotes()); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("PlanDB: %v, want %q", err, want)
	}
	if _, err := migrate.Inspect(ctx, db, cfg, sqliteNotes()); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Inspect: %v, want %q", err, want)
	}
	var made int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = 'notes'").Scan(&made); err != nil || made != 0 {
		t.Fatalf("the refused run created notes: %d (%v)", made, err)
	}

	for _, q := range []string{
		"DROP TABLE old_migrations",
		"CREATE TABLE old_migrations (OWNER TEXT NOT NULL, Name TEXT NOT NULL, CHECKSUM TEXT NOT NULL, Applied_At TEXT NOT NULL)",
		"INSERT INTO old_migrations VALUES ('acme/notes', '001_notes', 'abc', '2026-11-01T10:00:00Z')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	res, err := migrate.Auto(ctx, db, cfg, sqliteNotes())
	if err != nil || len(res.Adopted) != 1 || res.Adopted[0].Owner != "acme/notes" || res.Adopted[0].Name != "001_notes" {
		t.Fatalf("a legacy ledger with its columns in upper case: adopted %+v (%v), want 001_notes of acme/notes", res.Adopted, err)
	}
}

// TestAuto_RefusalWrapsTheTablesError pins that a contribution refused for a
// table that does not build wraps the builder's error, so errors.Is finds
// ddl.ErrForeignColumn from Auto as it does from Install, beside ErrInvalid.
func TestAuto_RefusalWrapsTheTablesError(t *testing.T) {
	notes, other := sqlb.Table{Name: "notes"}, sqlb.Table{Name: "tags"}
	bad := migrate.Contribution{Owner: "acme/notes", Generation: 1, Tables: []migrate.Table{
		sqliteddl.CreateTable(notes).Column(ddl.Column(sqlb.Col[int64](notes, "id")), ddl.Column(sqlb.Col[int64](other, "id"))),
	}}
	if _, err := migrate.Install(bad); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Fatalf("Install: %v, want ddl.ErrForeignColumn", err)
	}
	_, err := migrate.Auto(context.Background(), fileDB(t), migrate.Config{Dialect: sqliteddl.Dialect{}}, bad)
	if !errors.Is(err, ddl.ErrForeignColumn) || !errors.Is(err, migrate.ErrInvalid) {
		t.Fatalf("Auto: %v, want ddl.ErrForeignColumn and ErrInvalid", err)
	}
}
