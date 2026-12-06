package sqlite_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/sqlite"
)

// TestRebuild_IntoDeclaredCreatesUnderTheTemporaryName rebuilds a table into
// its own declaration: the CREATE TABLE under the temporary name, the rows
// copied into it, the rename, then the declared index on the table's own
// name; a temporary name that is the table's own, or a declaration of
// another table, is refused.
func TestRebuild_IntoDeclaredCreatesUnderTheTemporaryName(t *testing.T) {
	w := sqlb.Table{Name: "widgets"}
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	def := sqlite.CreateTable(w).Column(ddl.Column(id), ddl.Column(name)).Clause(sqlite.PrimaryKey(id)).
		Index(sqlite.CreateIndex(sqlite.Index{Name: "widgets_by_name"}, w).OnColumns(name))
	s, err := sqlite.Rebuild(w).IntoDeclared(def, sqlb.Table{Name: "widgets_new"}).Copy(sqlite.CopyAs(id, id), sqlite.CopyAs(name, name)).Build()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"PRAGMA foreign_keys = OFF",
		`CREATE TABLE "widgets_new" ("id" INTEGER NOT NULL, "name" TEXT NOT NULL, PRIMARY KEY ("id"))`,
		`INSERT INTO "widgets_new" ("id", "name") SELECT "widgets"."id", "widgets"."name" FROM "widgets"`,
		`DROP TABLE "widgets"`,
		`ALTER TABLE "widgets_new" RENAME TO "widgets"`,
		`CREATE INDEX "widgets_by_name" ON "widgets" ("name")`,
		"PRAGMA foreign_key_check",
		"PRAGMA foreign_keys = ON",
	}
	if got := strings.Join(s.SQL(), "\n"); got != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	if _, err := sqlite.Rebuild(w).IntoDeclared(def, w).Copy(sqlite.CopyAs(id, id)).Build(); !errors.Is(err, sqlite.ErrRebuildSameName) {
		t.Errorf("a temporary name that is the table's own: %v", err)
	}
	if _, err := sqlite.Rebuild(sqlb.Table{Name: "gadgets"}).IntoDeclared(def, sqlb.Table{Name: "tmp"}).Copy(sqlite.CopyAs(id, id)).Build(); !errors.Is(err, sqlite.ErrRebuildOtherTable) {
		t.Errorf("a declaration of another table: %v", err)
	}
	if _, err := def.BuildUnder(w); !errors.Is(err, ddl.ErrUnderOwnName) {
		t.Errorf("BuildUnder its own name: %v", err)
	}
}
