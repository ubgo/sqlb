package enginetest

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A module whose older releases made their tables with an inline UNIQUE
// column, "token_hash ... NOT NULL UNIQUE" on two tables, switches to Auto:
// the tables are adopted as they are, with no change, and a second run is
// silent. Each engine names the index behind such a key its own way,
// measured here: SQLite sqlite_autoindex_<table>_<n>, which no declaration
// can write, so the key is declared unnamed and matched by its columns;
// Postgres <table>_<column>_key and MySQL the column's name, each declared
// under that name. On MySQL both tables then have an index named token_hash,
// which MySQL keeps per table.

// inlineKeyTables are the two tables under prefix as the older release made
// them, one statement each, the key written inline on its column.
func inlineKeyTables(e autoEngine, prefix string) []string {
	text := "TEXT"
	if e.name == render.DialectMySQL {
		text = "VARCHAR(100)"
	}
	var out []string
	for _, table := range []string{"_widgets", "_orders"} {
		out = append(out, "CREATE TABLE "+e.d.QuoteIdent(prefix+table)+" (id "+text+" NOT NULL PRIMARY KEY, token_hash "+text+" NOT NULL UNIQUE, label "+text+")")
	}
	return out
}

// inlineKeyOwner declares the two tables with the engine's builder: the key
// unnamed on SQLite, and under the name the engine gave it elsewhere.
func inlineKeyOwner(e autoEngine, prefix string) migrate.Contribution {
	var tables []migrate.Table
	for _, name := range []string{prefix + "_widgets", prefix + "_orders"} {
		tb := sqlb.Table{Name: name}
		id, token, label := sqlb.Col[string](tb, "id"), sqlb.Col[string](tb, "token_hash"), sqlb.Col[*string](tb, "label")
		switch e.name {
		case render.DialectSQLite:
			tables = append(tables, sqliteddl.CreateTable(tb).Column(ddl.Column(id), ddl.Column(token), ddl.Column(label)).
				Clause(sqliteddl.PrimaryKey(id), sqliteddl.Unique(token)))
		case render.DialectPostgres:
			tables = append(tables, pg.CreateTable(tb).Column(ddl.Column(id), ddl.Column(token), ddl.Column(label)).
				Clause(pg.PrimaryKey(id), pg.Unique(ddl.TableConstraint{Table: tb, Name: name + "_token_hash_key"}, token)))
		case render.DialectMySQL:
			v := ddl.RawType[string]("VARCHAR(100)")
			tables = append(tables, mysql.CreateTable(tb).Column(ddl.Column(id).As(v), ddl.Column(token).As(v), ddl.Column(label).As(ddl.RawType[*string]("VARCHAR(100)"))).
				Clause(mysql.PrimaryKey(id), mysql.Unique(ddl.TableConstraint{Table: tb, Name: "token_hash"}, token)))
		}
	}
	return migrate.Contribution{Owner: "acme/tokens", Generation: 1, Tables: tables}
}

// liveIndexNames is the names of table's indexes as the engine lists them,
// read with SQL of the test's own, sorted; the primary key's left out.
func liveIndexNames(t *testing.T, e autoEngine, db *sql.DB, table string) []string {
	t.Helper()
	var q string
	switch e.name {
	case render.DialectSQLite:
		q = "SELECT name FROM pragma_index_list(?) WHERE origin <> 'pk'"
	case render.DialectPostgres:
		q = "SELECT i.relname FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid WHERE x.indrelid = to_regclass($1) AND NOT x.indisprimary"
	case render.DialectMySQL:
		q = "SELECT DISTINCT index_name FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name <> 'PRIMARY'"
	}
	rows, err := db.Query(q, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// TestAuto_AdoptsInlineUniqueKeys makes the two tables with the inline
// statements, checks the index names each engine gave the keys, and runs
// Auto with the declaration: no change is applied, no finding is made, the
// only row written is the owner's state, and a second run applies nothing,
// writes nothing and plans nothing. Then the same declaration on an empty
// database creates the tables, and its second run is silent too: the keys
// CREATE TABLE writes as table constraints are matched as the inline ones
// were.
func TestAuto_AdoptsInlineUniqueKeys(t *testing.T) {
	wantNames := map[string][]string{
		render.DialectSQLite:   {"sqlite_autoindex_uk_widgets_2"},
		render.DialectPostgres: {"uk_widgets_token_hash_key"},
		render.DialectMySQL:    {"token_hash"},
	}
	eachAutoEngine(t, "uk", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		for _, stmt := range inlineKeyTables(e, "uk") {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		if got := liveIndexNames(t, e, db, "uk_widgets"); !slices.Equal(got, wantNames[e.name]) {
			t.Fatalf("%s named the inline key's index %v, want %v", e.name, got, wantNames[e.name])
		}
		cfg := autoConfig(e, "uk")
		c := inlineKeyOwner(e, "uk")
		res, err := migrate.Auto(ctx, db, cfg, c)
		if err != nil {
			t.Fatalf("the first run: %v", err)
		}
		if len(res.Applied) != 0 || len(res.Findings) != 0 {
			t.Fatalf("the first run applied\n%s\nfindings %v; want nothing", res.Applied.Text(), res.Findings)
		}
		want := []string{"acme/tokens state/1 state 1 - state: 2 tables"}
		if got := ledgerRows(t, e, db, "uk"); !slices.Equal(got, want) {
			t.Fatalf("the ledger holds\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
		again, err := migrate.Auto(ctx, db, cfg, c)
		if err != nil || len(again.Applied) != 0 || len(again.Findings) != 0 {
			t.Fatalf("the second run: applied\n%s\nfindings %v, %v", again.Applied.Text(), again.Findings, err)
		}
		if got := ledgerRows(t, e, db, "uk"); !slices.Equal(got, want) {
			t.Fatalf("the second run wrote rows:\n  %s", strings.Join(got, "\n  "))
		}
		if text := planText(t, db, cfg, c); text != "nothing to apply\n" {
			t.Errorf("PlanDB after the runs:\n%s", text)
		}

		fresh := freshAutoDB(t, e, "uk")
		if _, err := migrate.Auto(ctx, fresh, cfg, c); err != nil {
			t.Fatalf("the run on an empty database: %v", err)
		}
		if got := liveIndexNames(t, e, fresh, "uk_orders"); len(got) != 1 {
			t.Errorf("uk_orders created with indexes %v, want its one key", got)
		}
		if res, err := migrate.Auto(ctx, fresh, cfg, c); err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
			t.Errorf("the second run on the created tables: applied\n%s\nfindings %v, %v", res.Applied.Text(), res.Findings, err)
		}
	})
}

// TestNamesUnique_AreTheEngines measures the namespace an index name lives
// in, which validation's name rule follows: a second table's index of the
// same name, and an index named like a table, are refused by Postgres and
// SQLite, which keep tables and indexes in one namespace per schema, and
// accepted by MySQL, which keeps index names per table.
func TestNamesUnique_AreTheEngines(t *testing.T) {
	eachAutoEngine(t, "un", func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		q := e.d.QuoteIdent
		for _, stmt := range inlineKeyTables(e, "un") {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		defer func() {
			if e.name != render.DialectMySQL {
				_, _ = db.ExecContext(ctx, "DROP INDEX IF EXISTS "+q("un_by_id"))
			}
		}()
		mustExec := func(stmt string) {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		mustExec("CREATE INDEX " + q("un_by_id") + " ON " + q("un_widgets") + " (id, label)")
		perTable := e.name == render.DialectMySQL
		for _, stmt := range []string{
			"CREATE INDEX " + q("un_by_id") + " ON " + q("un_orders") + " (id, label)",
			"CREATE INDEX " + q("un_widgets") + " ON " + q("un_orders") + " (label)",
		} {
			_, err := db.ExecContext(ctx, stmt)
			if perTable && err != nil {
				t.Errorf("%s refused %s: %v", e.name, stmt, err)
			}
			if !perTable && err == nil {
				t.Errorf("%s accepted %s", e.name, stmt)
			}
		}
	})
}
