package enginetest

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// myDocs is the declaration of prefix_docs on MySQL: a JSON, a TEXT and a
// BLOB column, the types MySQL takes a default on only in its expression form
// and refuses ALTER COLUMN SET DEFAULT on in any form (1101, measured on 8.4),
// with the defaults a generation declares, a NOT NULL TEXT column title whose
// default 'untitled' is dropped when noTitleDefault is set, and a MEDIUMTEXT
// column note added with a default when withNote is set.
type myDocs struct {
	doc            *json.RawMessage
	body           *string
	raw            []byte
	noTitleDefault bool
	withNote       bool
}

// at is the docs as owner acme/docs at generation gen.
func (s myDocs) at(prefix string, gen int) migrate.Contribution {
	tbl := sqlb.Table{Name: prefix + "_docs"}
	id := sqlb.Col[int64](tbl, "id")
	doc := ddl.Column(sqlb.Col[*json.RawMessage](tbl, "doc")).As(ddl.Portable[*json.RawMessage](schema.TypeJSON))
	if s.doc != nil {
		doc = doc.Default(s.doc)
	}
	body := ddl.Column(sqlb.Col[*string](tbl, "body")).As(ddl.RawType[*string]("TEXT"))
	if s.body != nil {
		body = body.Default(s.body)
	}
	raw := ddl.Column(sqlb.Col[[]byte](tbl, "raw")).As(ddl.RawType[[]byte]("BLOB")).Nullable()
	if s.raw != nil {
		raw = raw.Default(s.raw)
	}
	title := ddl.Column(sqlb.Col[string](tbl, "title")).As(ddl.RawType[string]("TEXT"))
	if !s.noTitleDefault {
		title = title.Default("untitled")
	}
	columns := []ddl.ColumnSpec{ddl.Column(id), doc, body, raw, title}
	if s.withNote {
		columns = append(columns, ddl.Column(sqlb.Col[*string](tbl, "note")).As(ddl.RawType[*string]("MEDIUMTEXT")).Default(ptr("none")))
	}
	return migrate.Contribution{Owner: "acme/docs", Generation: gen, Tables: []migrate.Table{mysql.CreateTable(tbl).Columns(columns).Clause(mysql.PrimaryKey(id))}}
}

// TestChangeSetDefault_MySQLOnJSONTextAndBlob changes, adds and drops the
// defaults of a JSON, a TEXT and a BLOB column of a table holding rows, drops
// a NOT NULL TEXT column's, and adds a MEDIUMTEXT column with a default to
// it. Each set default goes by one MODIFY COLUMN per column, written in the
// expression form ('...') MySQL takes on these types; a NOT NULL column's
// default is dropped by ALTER COLUMN DROP DEFAULT, which MySQL takes on them,
// and a nullable one's by a MODIFY COLUMN that leaves it DEFAULT NULL, as a
// new install has it, since SET DEFAULT NULL is refused there too (1101); a
// row inserted without the columns gets each default, the
// rows already there keep their values, and every step leaves an empty plan
// and a second run that applies nothing.
func TestChangeSetDefault_MySQLOnJSONTextAndBlob(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()[render.DialectMySQL]
	db := e.open(t)
	const prefix = "mj"
	drop := func() {
		for _, name := range []string{"_docs", "_ledger", "_ledger_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS `" + prefix + name + "`")
		}
	}
	drop()
	t.Cleanup(drop)
	cfg := autoConfig(e, prefix)
	if _, err := migrate.Auto(ctx, db, cfg, myDocs{}.at(prefix, 1)); err != nil {
		t.Fatal(err)
	}
	myExec(t, db, "INSERT INTO `mj_docs` (id, doc, body, raw) VALUES (1, '{\"k\": 1}', 'first', X'ff'), (2, NULL, 'second', NULL)")

	step := func(next migrate.Contribution, want ...migrate.ChangeKind) {
		t.Helper()
		res, err := migrate.Auto(ctx, db, cfg, next)
		if err != nil {
			t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
		}
		var got []migrate.ChangeKind
		for _, c := range res.Applied {
			if c.Kind != 0 {
				got = append(got, c.Kind)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("applied %v, want %v:\n%s", got, want, res.Applied.Text())
		}
		var rows string
		if err := db.QueryRow("SELECT GROUP_CONCAT(CONCAT_WS('|', id, COALESCE(doc, '-'), body, COALESCE(HEX(raw), '-')) ORDER BY id SEPARATOR ';') FROM `mj_docs` WHERE id IN (1, 2)").Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != `1|{"k": 1}|first|FF;2|-|second|-` {
			t.Errorf("the rows are %q", rows)
		}
		if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
			t.Errorf("the plan afterwards:\n%s", text)
		}
		again, err := migrate.Auto(ctx, db, cfg, next)
		if err != nil || slices.ContainsFunc(again.Applied, func(c migrate.Change) bool { return c.Kind != 0 }) {
			t.Errorf("a second run applied\n%s%v", again.Applied.Text(), err)
		}
	}
	// fresh is the row a new insert without the defaulted columns gets, as
	// doc|body|raw[|note], "-" for NULL.
	fresh := func(withNote bool) string {
		t.Helper()
		myExec(t, db, "DELETE FROM `mj_docs` WHERE id = 3", "INSERT INTO `mj_docs` (id, title) VALUES (3, 't')")
		q := "SELECT CONCAT_WS('|', COALESCE(doc, '-'), COALESCE(body, '-'), COALESCE(HEX(raw), '-')) FROM `mj_docs` WHERE id = 3"
		if withNote {
			q = "SELECT CONCAT_WS('|', COALESCE(doc, '-'), COALESCE(body, '-'), COALESCE(HEX(raw), '-'), COALESCE(note, '-')) FROM `mj_docs` WHERE id = 3"
		}
		var got sql.NullString
		if err := db.QueryRow(q).Scan(&got); err != nil {
			t.Fatal(err)
		}
		myExec(t, db, "DELETE FROM `mj_docs` WHERE id = 3")
		return got.String
	}

	a, b := json.RawMessage(`{"a":1}`), json.RawMessage(`{"b":[2]}`)
	step(myDocs{doc: &a, body: ptr("it's"), raw: []byte{1, 2}, withNote: true}.at(prefix, 2),
		migrate.ChangeAddColumn, migrate.ChangeSetDefault, migrate.ChangeSetDefault, migrate.ChangeSetDefault)
	if got := fresh(true); got != `{"a": 1}|it's|0102|none` {
		t.Errorf("a new row after the defaults are set is %q", got)
	}
	step(myDocs{doc: &b, body: ptr("x"), raw: []byte{1, 2}, withNote: true}.at(prefix, 3),
		migrate.ChangeSetDefault, migrate.ChangeSetDefault)
	if got := fresh(true); got != `{"b": [2]}|x|0102|none` {
		t.Errorf("a new row after the defaults change is %q", got)
	}
	step(myDocs{noTitleDefault: true, withNote: true}.at(prefix, 4),
		migrate.ChangeDropDefault, migrate.ChangeDropDefault, migrate.ChangeDropDefault, migrate.ChangeDropDefault)
	if got := fresh(true); got != "-|-|-|none" {
		t.Errorf("a new row after the defaults are dropped is %q", got)
	}
	// The insert above, leaving doc, body and raw out, is what shows they are
	// DEFAULT NULL: SHOW CREATE TABLE prints it for the JSON column only.
	create := myCreate(t, db, "mj_docs")
	for _, want := range []string{"`doc` json DEFAULT NULL", "`title` text NOT NULL,"} {
		if !strings.Contains(create, want) {
			t.Errorf("the table has no %s:\n%s", want, create)
		}
	}
	for _, col := range []string{"doc", "body", "raw", "title"} {
		if def := columnDefault(t, db, "mj_docs", col); def.Valid {
			t.Errorf("%s still has the default %q", col, def.String)
		}
	}
}

// columnDefault is a MySQL column's COLUMN_DEFAULT.
func columnDefault(t *testing.T, db *sql.DB, table, column string) sql.NullString {
	t.Helper()
	var def sql.NullString
	if err := db.QueryRow("SELECT column_default FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?", table, column).Scan(&def); err != nil {
		t.Fatal(err)
	}
	return def
}
