package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
)

// A library whose lookups rely on a byte-exact collation (utf8mb4_bin on
// MySQL, COLLATE "C" on Postgres) declares it, and a table adopted or drifted
// with another collation must not pass in silence: a declared table default
// is compared, and a column collation the definition does not state is
// reported.

// collatedNames is a MySQL table of names whose default charset and
// collation are stated.
func collatedNames(prefix string) migrate.Contribution {
	names := sqlb.Table{Name: prefix + "_names"}
	id, name := sqlb.Col[int64](names, "id"), sqlb.Col[string](names, "name")
	return migrate.Contribution{Owner: "acme/names", Generation: 1, Tables: []migrate.Table{
		mysql.CreateTable(names).Column(ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))).
			Clause(mysql.PrimaryKey(id), mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_bin")),
	}}
}

// findingAbout is the run's finding whose message holds what, if any.
func findingAbout(fs []migrate.Finding, what string) (migrate.Finding, bool) {
	for _, f := range fs {
		if strings.Contains(f.Message, what) {
			return f, true
		}
	}
	return migrate.Finding{}, false
}

// TestAuto_MySQLComparesTheTablesCollation creates the table with its stated
// options and finds nothing to do on a second run; then (1) on a database
// whose table has another default collation the run is refused, naming it,
// and changes nothing; (2) with the default right and one column changed by
// hand to another collation, the run reports that column and changes
// nothing. Before the table's options were described both passed in silence.
func TestAuto_MySQLComparesTheTablesCollation(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()["mysql"]
	db := e.open(t)
	drop := func() {
		_, _ = db.Exec("DROP TABLE IF EXISTS mc_names")
		_, _ = db.Exec("DROP TABLE IF EXISTS mc_ledger")
	}
	drop()
	t.Cleanup(drop)
	cfg := autoConfig(e, "mc")
	if _, err := migrate.Auto(ctx, db, cfg, collatedNames("mc")); err != nil {
		t.Fatal(err)
	}
	res, err := migrate.Auto(ctx, db, cfg, collatedNames("mc"))
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("a second run on the table it made: %v, applied\n%sfindings %+v", err, res.Applied.Text(), res.Findings)
	}

	drop()
	if _, err := db.Exec("CREATE TABLE mc_names (id BIGINT NOT NULL, name VARCHAR(100) NOT NULL, PRIMARY KEY (id)) DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci"); err != nil {
		t.Fatal(err)
	}
	_, err = migrate.Auto(ctx, db, cfg, collatedNames("mc"))
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "default collation: live utf8mb4_0900_ai_ci, declared utf8mb4_bin") {
		t.Fatalf("adopting a table with another default collation: %v, want it refused, naming both", err)
	}

	drop()
	for _, q := range []string{
		"CREATE TABLE mc_names (id BIGINT NOT NULL, name VARCHAR(100) NOT NULL, PRIMARY KEY (id)) DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin",
		"ALTER TABLE mc_names MODIFY name VARCHAR(100) NOT NULL COLLATE utf8mb4_0900_ai_ci",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	res, err = migrate.Auto(ctx, db, cfg, collatedNames("mc"))
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("a column with an undeclared collation: %v, applied\n%s", err, res.Applied.Text())
	}
	f, ok := findingAbout(res.Findings, "collation: live utf8mb4_0900_ai_ci, declared none")
	if !ok || f.Refused || f.Object != `table "mc_names" column "name"` {
		t.Fatalf("findings %+v, want the name column's collation reported", res.Findings)
	}
	if got := columnCollation(t, db, "mc_names", "name"); got != "utf8mb4_0900_ai_ci" {
		t.Fatalf("the reported column's collation is now %q", got)
	}
}

// columnCollation is a MySQL column's collation in the connection's
// database.
func columnCollation(t *testing.T, db *sql.DB, table, column string) string {
	t.Helper()
	var coll string
	if err := db.QueryRow("SELECT collation_name FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?", table, column).Scan(&coll); err != nil {
		t.Fatal(err)
	}
	return coll
}

// TestAuto_PostgresReportsAnUndeclaredCollation creates a table whose name
// column states no collation, changes it by hand to COLLATE "C", and runs
// again: the column is reported, nothing is changed, and a definition that
// states the collation is compared and quiet.
func TestAuto_PostgresReportsAnUndeclaredCollation(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()["postgres"]
	db := freshAutoDB(t, e, "pc")
	cfg := autoConfig(e, "pc")
	widgets := sqlb.Table{Name: "pc_widgets"}
	id, name := sqlb.Col[int64](widgets, "id"), sqlb.Col[string](widgets, "name")
	declared := func(clauses ...ddl.TableClause[pg.Dialect]) migrate.Contribution {
		return migrate.Contribution{Owner: "acme/widgets", Generation: 1, Tables: []migrate.Table{
			pg.CreateTable(widgets).Column(ddl.Column(id), ddl.Column(name)).Clause(append([]ddl.TableClause[pg.Dialect]{pg.PrimaryKey(id)}, clauses...)...),
		}}
	}
	if _, err := migrate.Auto(ctx, db, cfg, declared()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE pc_widgets ALTER COLUMN name TYPE text COLLATE "C"`); err != nil {
		t.Fatal(err)
	}
	res, err := migrate.Auto(ctx, db, cfg, declared())
	if err != nil || len(res.Applied) != 0 {
		t.Fatalf("a column with an undeclared collation: %v, applied\n%s", err, res.Applied.Text())
	}
	if f, ok := findingAbout(res.Findings, "collation: live pg_catalog.C, declared none"); !ok || f.Refused || f.Object != `table "pc_widgets" column "name"` {
		t.Fatalf("findings %+v, want the name column's collation reported", res.Findings)
	}
	var coll string
	if err := db.QueryRow(`SELECT collation_name FROM information_schema.columns WHERE table_name = 'pc_widgets' AND column_name = 'name'`).Scan(&coll); err != nil || coll != "C" {
		t.Fatalf("the reported column's collation is now %q (%v)", coll, err)
	}
	res, err = migrate.Auto(ctx, db, cfg, declared(pg.ColumnCollate(name, "C")))
	if err != nil || len(res.Findings) != 0 {
		t.Fatalf("the collation declared: %v, findings %+v", err, res.Findings)
	}
}

// TestAuto_MySQLReadsTheOldUTF8SpellingAsItsCollation creates a column
// declared COLLATE utf8_bin, which MySQL 8.4 reads back as utf8mb3_bin, and
// requires the second run to find nothing to do. Until catalog.SameCollation
// read utf8 as utf8mb3 the two spellings were two collations, so every run
// after the first was refused as a column changed outside the definitions.
func TestAuto_MySQLReadsTheOldUTF8SpellingAsItsCollation(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()["mysql"]
	db := e.open(t)
	drop := func() {
		_, _ = db.Exec("DROP TABLE IF EXISTS mu_codes")
		_, _ = db.Exec("DROP TABLE IF EXISTS mu_ledger")
	}
	drop()
	t.Cleanup(drop)
	codes := sqlb.Table{Name: "mu_codes"}
	id, code := sqlb.Col[int64](codes, "id"), sqlb.Col[string](codes, "code")
	contrib := migrate.Contribution{Owner: "acme/codes", Generation: 1, Tables: []migrate.Table{
		mysql.CreateTable(codes).Column(ddl.Column(id), ddl.Column(code).As(ddl.RawType[string]("VARCHAR(40)"))).
			Clause(mysql.PrimaryKey(id), mysql.ColumnCollate(code, "utf8_bin")),
	}}
	cfg := autoConfig(e, "mu")
	if _, err := migrate.Auto(ctx, db, cfg, contrib); err != nil {
		t.Fatal(err)
	}
	if got := columnCollation(t, db, "mu_codes", "code"); got != "utf8mb3_bin" {
		t.Fatalf("MySQL reads COLLATE utf8_bin back as %q, this test expects utf8mb3_bin", got)
	}
	res, err := migrate.Auto(ctx, db, cfg, contrib)
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 0 {
		t.Fatalf("a second run on the table it made: %v, applied\n%sfindings %+v", err, res.Applied.Text(), res.Findings)
	}
}
