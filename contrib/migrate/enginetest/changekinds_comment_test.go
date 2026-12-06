package enginetest

import (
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
)

// The engine cases of the comment change. Postgres sets a comment with
// COMMENT ON, so a declared comment is created with its table or column and
// set again when the declaration changes. MySQL writes its comments inline,
// so CREATE TABLE and ADD COLUMN carry them, and changing one is refused in
// phase 1. SQLite has no comment to declare. Each comment is read back with
// SQL of the test's own, pinned by the table's and the column's name.

// commentedOn is acme/widgets at generation gen on Postgres: prefix_widgets
// with an id and a name, the extra columns given, its key and the comment
// clauses given.
func commentedOn(prefix string, gen int, extra []ddl.ColumnSpec, comments ...pg.TableClause) migrate.Contribution {
	w := widgetsT(prefix)
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{
		pg.CreateTable(w).Columns(append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name)}, extra...)).
			Clause(append([]pg.TableClause{pg.PrimaryKey(id)}, comments...)...),
	}}
}

// liveComment is the comment Postgres holds on table, or on its column when
// column is not empty, from obj_description and col_description, pinned by
// the names in the current schema; empty for none.
func liveComment(t *testing.T, db *sql.DB, table, column string) string {
	t.Helper()
	var c sql.NullString
	var err error
	if column == "" {
		err = db.QueryRow(`SELECT obj_description(to_regclass(quote_ident($1)), 'pg_class')`, table).Scan(&c)
	} else {
		err = db.QueryRow(`SELECT col_description(a.attrelid, a.attnum) FROM pg_attribute a
			WHERE a.attrelid = to_regclass(quote_ident($1)) AND a.attname = $2 AND NOT a.attisdropped`, table, column).Scan(&c)
	}
	if err != nil {
		t.Fatal(err)
	}
	return c.String
}

// TestChangeComment_Postgres creates a table declaring its comment and a
// column's, the text holding a quote and a backslash, and gives it rows; then
// changes the table's comment and adds a column with one; then finds a
// comment set by hand on a column no definition comments and leaves it,
// reporting it. Each step reads the comments back from the catalogue, the
// rows stay intact and the plan afterwards is empty.
func TestChangeComment_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "kn")
	cfg := autoConfig(e, "kn")
	w := widgetsT("kn")
	name, color := sqlb.Col[string](w, "name"), sqlb.Col[*string](w, "color")
	label := `shown on the label: 'a\b'`

	first := commentedOn("kn", 1, nil, pg.TableComment(w, "things for sale"), pg.ColumnComment(name, label))
	res, err := migrate.Auto(t.Context(), db, cfg, first)
	if err != nil || !slices.Equal(appliedKinds(res), []string{`create table table "kn_widgets"`}) {
		t.Fatalf("applied %v, %v", appliedKinds(res), err)
	}
	if got := liveComment(t, db, "kn_widgets", ""); got != "things for sale" {
		t.Errorf("the table's comment is %q", got)
	}
	if got := liveComment(t, db, "kn_widgets", "name"); got != label {
		t.Errorf("name's comment is %q, want %q", got, label)
	}
	seedWidgets(t, e, db, "kn")

	next := commentedOn("kn", 2, []ddl.ColumnSpec{ddl.Column(color)},
		pg.TableComment(w, "things we sell"), pg.ColumnComment(name, label), pg.ColumnComment(color, "as painted"))
	res, err = migrate.Auto(t.Context(), db, cfg, next)
	want := []string{`add column table "kn_widgets" column "color"`, `comment table "kn_widgets"`}
	if err != nil || !slices.Equal(appliedKinds(res), want) {
		t.Fatalf("applied %v, %v; want %v", appliedKinds(res), err, want)
	}
	for column, want := range map[string]string{"": "things we sell", "name": label, "color": "as painted"} {
		if got := liveComment(t, db, "kn_widgets", column); got != want {
			t.Errorf("the comment on %q is %q, want %q", column, got, want)
		}
	}
	widgetsIntact(t, e, db, "kn")
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}

	if _, err := db.Exec(`COMMENT ON COLUMN kn_widgets.id IS 'by hand'`); err != nil {
		t.Fatal(err)
	}
	res, err = migrate.Auto(t.Context(), db, cfg, next)
	if err != nil || len(res.Applied) != 0 || len(res.Findings) != 1 || res.Findings[0].Refused ||
		res.Findings[0].Object != `table "kn_widgets" column "id"` || !strings.Contains(res.Findings[0].Message, `the database has the comment "by hand"`) {
		t.Fatalf("applied %v, findings %v, %v; want only the hand-written comment reported", appliedKinds(res), res.Findings, err)
	}
	if got := liveComment(t, db, "kn_widgets", "id"); got != "by hand" {
		t.Errorf("the undeclared comment is now %q; a run must never remove one", got)
	}
	widgetsIntact(t, e, db, "kn")
}

// TestChangeComment_MySQL pins comments on MySQL: CREATE TABLE and ADD
// COLUMN write the declared comments inline, so the plan afterwards is empty;
// a changed table comment is ALTER TABLE ... COMMENT and a changed column
// comment the column's MODIFY COLUMN, restated from its declaration, each
// read back from information_schema, the rows intact.
func TestChangeComment_MySQL(t *testing.T) {
	e := autoEngines()[render.DialectMySQL]
	db := freshAutoDB(t, e, "km")
	cfg := autoConfig(e, "km")
	w := widgetsT("km")
	id, name, color := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"), sqlb.Col[*string](w, "color")
	at := func(gen int, table string, extra []ddl.ColumnSpec, comments ...mysql.TableClause) migrate.Contribution {
		cols := append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))}, extra...)
		clauses := append([]mysql.TableClause{mysql.PrimaryKey(id), mysql.TableComment(table), mysql.ColumnComment(name, "shown on the label")}, comments...)
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{mysql.CreateTable(w).Columns(cols).Clause(clauses...)}}
	}
	comment := func(column string) string {
		t.Helper()
		var c string
		q := "SELECT table_comment FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?"
		args := []any{"km_widgets"}
		if column != "" {
			q = "SELECT column_comment FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?"
			args = append(args, column)
		}
		if err := db.QueryRow(q, args...).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}

	if _, err := migrate.Auto(t.Context(), db, cfg, at(1, "things for sale", nil)); err != nil {
		t.Fatal(err)
	}
	seedWidgets(t, e, db, "km")
	next := at(2, "things for sale", []ddl.ColumnSpec{ddl.Column(color)}, mysql.ColumnComment(color, "as painted"))
	res, err := migrate.Auto(t.Context(), db, cfg, next)
	if err != nil || !slices.Equal(appliedKinds(res), []string{`add column table "km_widgets" column "color"`}) {
		t.Fatalf("applied %v, %v", appliedKinds(res), err)
	}
	for column, want := range map[string]string{"": "things for sale", "name": "shown on the label", "color": "as painted"} {
		if got := comment(column); got != want {
			t.Errorf("the comment on %q is %q, want %q", column, got, want)
		}
	}
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}

	gen3 := at(3, "things we sell", []ddl.ColumnSpec{ddl.Column(color)}, mysql.ColumnComment(color, "as it's painted"))
	res, err = migrate.Auto(t.Context(), db, cfg, gen3)
	if err != nil || !slices.Equal(appliedKinds(res), []string{`comment table "km_widgets" column "color"`, `comment table "km_widgets"`}) {
		t.Fatalf("a changed comment on MySQL: applied %v, %v", appliedKinds(res), err)
	}
	for column, want := range map[string]string{"": "things we sell", "name": "shown on the label", "color": "as it's painted"} {
		if got := comment(column); got != want {
			t.Errorf("the comment on %q is %q, want %q", column, got, want)
		}
	}
	if text := planText(t, db, cfg, gen3); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
	widgetsIntact(t, e, db, "km")
}
