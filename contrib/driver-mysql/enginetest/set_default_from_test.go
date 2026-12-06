package enginetest

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

// TestSetDefaultFrom_ExecutesAsDeclared sets four defaults from their
// definitions and reads each back from the catalogue: a negative number and a
// quoted string stay literal defaults (no DEFAULT_GENERATED), which a
// parenthesised (-5) would not, and an expression is an expression default.
// A JSON column's default MySQL refuses to set this way, even in the
// expression form its CREATE TABLE takes (1101, measured on 8.4), which is
// why a migration changes one by MODIFY COLUMN.
func TestSetDefaultFrom_ExecutesAsDeclared(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	tbl := sqlb.Table{Name: "d_defaults"}
	id, n, s, e := sqlb.Col[int64](tbl, "id"), sqlb.Col[int64](tbl, "n"), sqlb.Col[string](tbl, "s"), sqlb.Col[string](tbl, "e")
	doc := sqlb.Col[*json.RawMessage](tbl, "doc")
	cleanup(t, db, "DROP TABLE IF EXISTS d_defaults")
	runDDL(t, db, mysql.CreateTable(tbl).Column(ddl.Column(id), ddl.Column(n), ddl.Column(s).As(ddl.RawType[string]("VARCHAR(20)")),
		ddl.Column(e).As(ddl.RawType[string]("VARCHAR(20)")), ddl.Column(doc).As(ddl.Portable[*json.RawMessage](schema.TypeJSON))).Clause(mysql.PrimaryKey(id)))
	raw := json.RawMessage(`{"a":1}`)
	runDDL(t, db, mysql.AlterTable(tbl).Clause(
		mysql.SetDefaultFrom(ddl.Column(n).Default(-5)),
		mysql.SetDefaultFrom(ddl.Column(s).As(ddl.RawType[string]("VARCHAR(20)")).Default("it's")),
		mysql.SetDefaultFrom(ddl.Column(e).As(ddl.RawType[string]("VARCHAR(20)")).DefaultExpr(sqlb.Lower(sqlb.Literal[string]("'X'")))),
	))
	json, err := mysql.AlterTable(tbl).Clause(mysql.SetDefaultFrom(ddl.Column(doc).As(ddl.Portable[*json.RawMessage](schema.TypeJSON)).Default(&raw))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, json[0].SQL); err == nil || !strings.Contains(err.Error(), "1101") {
		t.Errorf("%s: %v, want MySQL's refusal 1101", json[0].SQL, err)
	}
	for col, want := range map[string]string{"n": "-5 ", "s": "it's ", "e": "lower(_utf8mb4\\'X\\') DEFAULT_GENERATED"} {
		var def sql.NullString
		var extra string
		if err := db.QueryRowContext(ctx, "SELECT column_default, extra FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'd_defaults' AND column_name = ?", col).Scan(&def, &extra); err != nil {
			t.Fatal(err)
		}
		if got := def.String + " " + extra; got != want {
			t.Errorf("%s: default and extra %q, want %q", col, got, want)
		}
	}
}
