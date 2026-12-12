package enginetest

import (
	"database/sql"
	"os"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/sqlite"
)

// One table whose text columns declare a collation, declare one in another
// spelling than the catalogue prints, and declare none, created on each
// engine by that engine's builders, checked clean and drifted three ways:
// a declared collation changed to another, a declared one changed back to
// the default, and a collation given to a column that declares none.
var (
	clWidgets = expr.Table{Name: "cl_widgets", Alias: "w"}
	clID      = expr.Col[int64](clWidgets, "id")
	clName    = expr.Col[string](clWidgets, "name")
	clCode    = expr.Col[string](clWidgets, "code")
	clTitle   = expr.Col[string](clWidgets, "title")
	clNote    = expr.Col[string](clWidgets, "note")
	// clTabled is MySQL's table whose default charset and collation the DDL
	// states, and whose one column takes them.
	clTabled = expr.Table{Name: "cl_tabled", Alias: "t"}
	clTID    = expr.Col[int64](clTabled, "id")
	clLabel  = expr.Col[string](clTabled, "label")
)

func TestCheckTables_Collations_SQLite(t *testing.T) {
	db := memorySQLite(t)
	widgets := sqlite.CreateTable(clWidgets).Column(
		ddl.Column(clID), ddl.Column(clName), ddl.Column(clCode), ddl.Column(clTitle), ddl.Column(clNote),
	).Clause(sqlite.PrimaryKey(clID),
		sqlite.ColumnCollate(clName, sqlite.NoCase), sqlite.ColumnCollate(clCode, sqlite.NoCase), sqlite.ColumnCollate(clNote, sqlite.NoCase))
	// SQLite alters no collation, so the drift is the table recreated; code
	// keeps its collation in lower case, the same one.
	keysCheck(t, db, render.DialectSQLite, []tableStmt{widgets}, []string{
		`DROP TABLE cl_widgets`,
		`CREATE TABLE cl_widgets (id INTEGER NOT NULL, name TEXT NOT NULL COLLATE RTRIM, code TEXT NOT NULL COLLATE nocase,
			title TEXT NOT NULL COLLATE RTRIM, note TEXT NOT NULL, PRIMARY KEY (id))`,
	}, []string{
		"error cl_widgets.name: the DDL's collation is NOCASE, the database's is RTRIM",
		"error cl_widgets.note: the DDL's collation is NOCASE, the database's is BINARY, the default, BINARY",
		"warning cl_widgets.title: the database's collation is RTRIM and the DDL states none (a column that states none has the default, BINARY)",
	})
}

func TestCheckTables_Collations_Postgres(t *testing.T) {
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run the Postgres collation check")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS cl_widgets`); _ = db.Close() })
	// name declares C bare, as search_path finds it, and code POSIX
	// qualified; Postgres reports both qualified.
	widgets := pg.CreateTable(clWidgets).Column(
		ddl.Column(clID), ddl.Column(clName), ddl.Column(clCode), ddl.Column(clTitle), ddl.Column(clNote),
	).Clause(pg.PrimaryKey(clID), pg.ColumnCollate(clName, "C"),
		pg.ColumnCollation(clCode, pg.Collation{Schema: "pg_catalog", Name: "POSIX"}), pg.ColumnCollate(clNote, "C"))
	keysCheck(t, db, render.DialectPostgres, []tableStmt{widgets}, []string{
		`ALTER TABLE cl_widgets ALTER COLUMN name TYPE text COLLATE "POSIX", ALTER COLUMN title TYPE text COLLATE "C",
			ALTER COLUMN note TYPE text COLLATE "default"`,
	}, []string{
		"error cl_widgets.name: the DDL's collation is C, the database's is pg_catalog.POSIX",
		"error cl_widgets.note: the DDL's collation is C, the database's is pg_catalog.default, the database's default",
		"warning cl_widgets.title: the database's collation is pg_catalog.C and the DDL states none (a column that states none has the database's default, or its type's for a domain declared with a COLLATE)",
	})
}

func TestCheckTables_Collations_MySQL(t *testing.T) {
	dsn := os.Getenv("SQLB_MYSQL_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_MYSQL_DSN to run the MySQL collation check")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP TABLE IF EXISTS cl_widgets, cl_tabled`); _ = db.Close() })
	// code declares utf8_bin, which MySQL 8.4 reads back as utf8mb3_bin.
	widgets := mysql.CreateTable(clWidgets).Column(
		ddl.Column(clID), ddl.Column(clName), ddl.Column(clCode), ddl.Column(clTitle), ddl.Column(clNote),
	).Clause(mysql.PrimaryKey(clID), mysql.ColumnCollate(clName, "utf8mb4_bin"),
		mysql.ColumnCollate(clCode, "utf8_bin"), mysql.ColumnCollate(clNote, "utf8mb4_bin"),
		mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_0900_ai_ci"))
	tabled := mysql.CreateTable(clTabled).Column(ddl.Column(clTID), ddl.Column(clLabel)).
		Clause(mysql.PrimaryKey(clTID), mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_bin"))
	// cl_tabled's default drifts and its column keeps the declared one: a
	// finding at the table, none at the column.
	keysCheck(t, db, render.DialectMySQL, []tableStmt{widgets, tabled}, []string{
		`ALTER TABLE cl_widgets MODIFY COLUMN name VARCHAR(255) NOT NULL COLLATE utf8mb4_general_ci,
			MODIFY COLUMN title VARCHAR(255) NOT NULL COLLATE utf8mb4_bin, MODIFY COLUMN note VARCHAR(255) NOT NULL`,
		`ALTER TABLE cl_tabled DEFAULT CHARSET = latin1 COLLATE = latin1_swedish_ci`,
	}, []string{
		"error cl_widgets.name: the DDL's collation is utf8mb4_bin, the database's is utf8mb4_general_ci",
		"error cl_widgets.note: the DDL's collation is utf8mb4_bin, the database's is utf8mb4_0900_ai_ci, the table's default, utf8mb4_0900_ai_ci",
		"warning cl_widgets.title: the database's collation is utf8mb4_bin and the DDL states none (a column that states none has the table's default, utf8mb4_0900_ai_ci)",
		"error cl_tabled: the DDL's default charset is utf8mb4, the database's is latin1",
		"error cl_tabled: the DDL's default collation is utf8mb4_bin, the database's is latin1_swedish_ci",
	})
}
