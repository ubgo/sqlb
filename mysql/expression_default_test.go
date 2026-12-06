package mysql_test

import (
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

// TestExpressionDefaults_WriteALiteralInParenthesesOnBlobTypes pins that a
// literal default of a TEXT, BLOB or spatial column is written in its
// expression form ('x') on MySQL, which refuses DEFAULT 'x' there (1101,
// measured on 8.4), whatever the type's case, length or character set, and
// not on the VARCHAR(255) the portable text type spells there; that
// a nil default stays a bare NULL; that every other type keeps the bare
// literal; and that Postgres, which declines render.ExpressionDefaults,
// writes the same column's default bare.
func TestExpressionDefaults_WriteALiteralInParenthesesOnBlobTypes(t *testing.T) {
	tbl := sqlb.Table{Name: "notes"}
	body, raw, opt := sqlb.Col[string](tbl, "body"), sqlb.Col[[]byte](tbl, "raw"), sqlb.Col[*string](tbl, "opt")
	for _, c := range []struct {
		spec ddl.ColumnSpec
		want string
	}{
		{ddl.Column(body).As(ddl.RawType[string]("TEXT")).Default("it's"), "`body` TEXT NOT NULL DEFAULT ('it''s')"},
		{ddl.Column(body).As(ddl.RawType[string]("longtext")).Default("x"), "`body` longtext NOT NULL DEFAULT ('x')"},
		{ddl.Column(body).As(ddl.RawType[string]("TEXT(200) CHARACTER SET utf8mb4")).Default("x"), "`body` TEXT(200) CHARACTER SET utf8mb4 NOT NULL DEFAULT ('x')"},
		{ddl.Column(body).As(ddl.Portable[string](schema.TypeText)).Default("x"), "`body` VARCHAR(255) NOT NULL DEFAULT 'x'"},
		{ddl.Column(raw).As(ddl.RawType[[]byte]("MEDIUMBLOB")).Default([]byte{1, 2}), "`raw` MEDIUMBLOB NOT NULL DEFAULT (X'0102')"},
		{ddl.Column(opt).As(ddl.RawType[*string]("TEXT")).Default(nil), "`opt` TEXT DEFAULT NULL"},
		{ddl.Column(body).As(ddl.RawType[string]("VARCHAR(40)")).Default("x"), "`body` VARCHAR(40) NOT NULL DEFAULT 'x'"},
		{ddl.Column(body).As(ddl.RawType[string]("TINYTEXTUAL")).Default("x"), "`body` TINYTEXTUAL NOT NULL DEFAULT 'x'"},
	} {
		s, err := mysql.CreateTable(tbl).Column(c.spec).Build()
		if err != nil {
			t.Fatal(err)
		}
		if want := "CREATE TABLE `notes` (" + c.want + ")"; len(s) != 1 || s[0].SQL != want {
			t.Errorf("got %v\nwant %s", s, want)
		}
	}
	s, err := ddl.NewCreateTable(postgres.Dialect{}, tbl).Column(ddl.Column(body).As(ddl.RawType[string]("TEXT")).Default("x")).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `CREATE TABLE "notes" ("body" TEXT NOT NULL DEFAULT 'x')`; s[0].SQL != want {
		t.Errorf("Postgres: got %s\nwant %s", s[0].SQL, want)
	}
}
