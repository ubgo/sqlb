package migrate

import (
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestFoldedFacts_ReadsWhatTheStatementsMade folds statements in the
// spellings a planner and a person write, and reads what the index k of each
// is beside its keys.
func TestFoldedFacts_ReadsWhatTheStatementsMade(t *testing.T) {
	plain := schema.Index{Method: "btree"}
	for _, c := range []struct {
		name string
		sql  []string
		want schema.Index
	}{
		{"plain", []string{`CREATE INDEX "k" ON "t" ("a", "b" DESC NULLS LAST)`}, plain},
		{"every part", []string{`CREATE UNIQUE INDEX CONCURRENTLY "k" ON "public"."t" USING "gist" ("a" COLLATE "pg_catalog"."C" "app"."x_ops" (siglen = 32) DESC, "b") INCLUDE ("c,(", "d""e") NULLS NOT DISTINCT WHERE "a" > 0`},
			schema.Index{Method: "gist", OpClasses: []schema.OpClass{{Name: "x_ops"}, {}}, Include: []string{"c,(", `d"e`}}},
		{"by hand", []string{"create index if not exists K on t using GIN(doc JSONB_PATH_OPS, name asc)\ninclude (Size) -- include (no)"},
			schema.Index{Method: "gin", OpClasses: []schema.OpClass{{Name: "jsonb_path_ops"}, {}}, Include: []string{"size"}}},
		{"a predicate's words", []string{`CREATE INDEX k ON t (a) WHERE b = 'INCLUDE (c)'`}, plain},
		{"a constraint", []string{`CREATE TABLE "t" ("a" text, CONSTRAINT "k" UNIQUE NULLS NOT DISTINCT ("a") INCLUDE ("b"), CONSTRAINT "l" UNIQUE ("b"))`},
			schema.Index{Method: "btree", Include: []string{"b"}}},
		{"a constraint without overlaps", []string{`ALTER TABLE "t" ADD CONSTRAINT "k" UNIQUE ("a", "during" WITHOUT OVERLAPS)`}, schema.Index{Method: "gist"}},
		{"replaced", []string{`CREATE INDEX k ON t (a) INCLUDE (b)`, `CREATE INDEX "tmp" ON "t" USING "hash" ("a")`, `DROP INDEX "k"`, `ALTER INDEX "tmp" RENAME TO "k"`}, schema.Index{Method: "hash"}},
		{"no statement", []string{`CREATE INDEX l ON t (a)`}, schema.Index{}},
	} {
		f := &foldedSource{engine: render.DialectPostgres, defaultSchema: "public", uniques: map[string]bool{}, built: map[string]schema.Index{}}
		for _, s := range c.sql {
			f.noteUniques(ddl.Script{{SQL: s}})
		}
		name := "k"
		if c.name == "by hand" {
			name = "K"
		}
		if got := f.built[f.uniqueKey("", name)]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestFactsDifference_JudgesOnlyWhatBothState: a side that states no method
// has nothing to compare, and a key that names no class has the default one.
func TestFactsDifference_JudgesOnlyWhatBothState(t *testing.T) {
	index := func(method string, include []string, classes ...schema.OpClass) schema.Index {
		return schema.Index{Columns: []string{"a"}, Method: method, Include: include, OpClasses: classes}
	}
	def := schema.OpClass{Name: "text_ops", Default: true}
	for _, c := range []struct {
		name           string
		declared, live schema.Index
		want           []string
	}{
		{"not declared", index("", nil), index("hash", []string{"b"}, def), nil},
		{"not read", index("gin", []string{"b"}), index("", nil), nil},
		{"the default class", index("btree", nil), index("btree", nil, def), nil},
		{"the default class by name", index("btree", nil, schema.OpClass{Name: "text_ops"}), index("btree", nil, def), nil},
		{"method", index("btree", nil), index("hash", nil, def), []string{"method: live hash, declared btree"}},
		{"include", index("btree", []string{"b"}), index("btree", nil, def), []string{"included columns: live (), declared (b)"}},
		{"another class", index("btree", nil, schema.OpClass{Name: "text_pattern_ops"}), index("btree", nil, def), []string{"operator class of a: live text_ops, declared text_pattern_ops"}},
		{"no class any more", index("btree", nil), index("btree", nil, schema.OpClass{Name: "text_pattern_ops"}), []string{"operator class of a: live text_pattern_ops, declared the default"}},
	} {
		if got := factsDifference(c.declared, c.live); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
