package migrate

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestFoldedUniques_ReadsWhatTheStatementsMade folds statements in the
// spellings a planner and a person write, and reads which unique keys are
// constraints after them: the last statement to name one says which it is.
func TestFoldedUniques_ReadsWhatTheStatementsMade(t *testing.T) {
	for _, c := range []struct {
		name, engine string
		sql          []string
		want         []string
	}{
		{"made in the table", render.DialectPostgres, []string{`CREATE TABLE "t" ("a" text, CONSTRAINT "t_a" UNIQUE ("a"), CONSTRAINT "t_ok" CHECK ("a" <> 'CONSTRAINT x UNIQUE'))`, `CREATE UNIQUE INDEX "t_b" ON "t" ("b")`}, []string{"public.t_a"}},
		{"added, in its schema", render.DialectPostgres, []string{`ALTER TABLE ONLY app."t" ADD CONSTRAINT t_a UNIQUE NULLS NOT DISTINCT (a)`}, []string{"app.t_a"}},
		{"made an index", render.DialectPostgres, []string{`ALTER TABLE "s"."t" ADD CONSTRAINT "k" UNIQUE ("a")`, `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS "k" ON "s"."t" ("a")`}, nil},
		{"renamed", render.DialectPostgres, []string{`ALTER TABLE t ADD CONSTRAINT "a""b" UNIQUE (a)`, `ALTER TABLE t RENAME CONSTRAINT "a""b" TO c`, `ALTER INDEX c RENAME TO d`}, []string{"public.d"}},
		{"commented out", render.DialectPostgres, []string{"CREATE UNIQUE INDEX k ON t (a) -- CONSTRAINT k UNIQUE\n/* CONSTRAINT k\nUNIQUE */"}, nil},
		{"a column's, on SQLite, without case", render.DialectSQLite, []string{"create table [t] (a TEXT constraint `K` unique, b TEXT)"}, []string{"main.k"}},
		{"MySQL knows no difference", render.DialectMySQL, []string{"CREATE TABLE t (a INT, CONSTRAINT k UNIQUE (a))"}, nil},
	} {
		f := &foldedSource{engine: c.engine, defaultSchema: defaultSchemas[c.engine], uniques: map[string]bool{}, built: map[string]schema.Index{}}
		for _, s := range c.sql {
			f.noteUniques(ddl.Script{{SQL: s}})
		}
		var want []string
		for _, w := range c.want {
			sch, name, _ := strings.Cut(w, ".")
			want = append(want, nameKey(c.engine, sch, name))
		}
		if got := slices.Sorted(maps.Keys(f.uniques)); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", c.name, got, want)
		}
	}
}
