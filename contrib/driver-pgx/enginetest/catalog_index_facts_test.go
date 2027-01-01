package enginetest

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/schema"
)

// TestCatalog_PostgresReadsIndexFacts reads what an index is beside its keys:
// its method, its INCLUDE columns in order, and each key's operator class with
// whether it is the one a key that names none has. That is asked of the server
// too: pg_get_indexdef prints a class exactly when it is not.
func TestCatalog_PostgresReadsIndexFacts(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx,
			`CREATE TYPE cat_mood AS ENUM ('calm', 'wild')`,
			`CREATE DOMAIN cat_code AS varchar(20)`,
			`CREATE TABLE cat_facts (id bigint, name text, tag varchar(20), code cat_code, mood cat_mood, doc jsonb, words text[], span int4range, fixed char(5),
				CONSTRAINT cat_facts_key UNIQUE (name) INCLUDE (id, tag))`)
		def := func(name string) schema.OpClass { return schema.OpClass{Name: name, Default: true} }
		named := func(name string) schema.OpClass { return schema.OpClass{Name: name} }
		cases := []struct {
			on      string
			method  string
			include []string
			classes []schema.OpClass
		}{
			{"(name, tag, code, mood, words, fixed)", "btree", nil, []schema.OpClass{def("text_ops"), def("text_ops"), def("text_ops"), def("enum_ops"), def("array_ops"), def("bpchar_ops")}},
			{"(name text_pattern_ops DESC, id int8_ops) INCLUDE (tag, mood) WHERE id > 0", "btree", []string{"tag", "mood"}, []schema.OpClass{named("text_pattern_ops"), def("int8_ops")}},
			{"(name varchar_ops, name bpchar_ops, tag varchar_ops)", "btree", nil, []schema.OpClass{named("varchar_ops"), named("bpchar_ops"), named("varchar_ops")}},
			{"USING hash (name)", "hash", nil, []schema.OpClass{def("text_ops")}},
			{"USING gin (doc)", "gin", nil, []schema.OpClass{def("jsonb_ops")}},
			{"USING gin (doc jsonb_path_ops, words)", "gin", nil, []schema.OpClass{named("jsonb_path_ops"), def("array_ops")}},
			{"USING gist (span) INCLUDE (id)", "gist", []string{"id"}, []schema.OpClass{def("range_ops")}},
			{"USING brin (id int8_bloom_ops, name)", "brin", nil, []schema.OpClass{named("int8_bloom_ops"), def("text_minmax_ops")}},
		}
		for i, c := range cases {
			exec(t, tx, fmt.Sprintf("CREATE INDEX cat_facts_%d ON cat_facts %s", i, c.on))
		}
		snap, err := catalog.Read(context.Background(), tx, postgres.Dialect{}, []string{"cat_facts"})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]schema.Index{}
		for _, ix := range snap.Tables["cat_facts"].Indexes {
			got[ix.Name] = ix
		}
		for i, c := range cases {
			ix := got[fmt.Sprintf("cat_facts_%d", i)]
			if ix.Method != c.method || !reflect.DeepEqual(ix.Include, c.include) || !reflect.DeepEqual(ix.OpClasses, c.classes) {
				t.Errorf("%s reads %s, include %v, classes %+v", c.on, ix.Method, ix.Include, ix.OpClasses)
			}
			for _, oc := range ix.OpClasses {
				if printed := scalar(t, tx, fmt.Sprintf(`SELECT pg_get_indexdef('cat_facts_%d'::regclass) ~ ' %s[ ,)]'`, i, oc.Name)); printed != fmt.Sprint(!oc.Default) {
					t.Errorf("%s: %s reads default %t, and pg_get_indexdef prints it: %s", c.on, oc.Name, oc.Default, printed)
				}
			}
		}
		if u := got["cat_facts_key"]; u.Method != "btree" || !reflect.DeepEqual(u.Include, []string{"id", "tag"}) || !reflect.DeepEqual(u.Columns, []string{"name"}) {
			t.Errorf("the constraint's index reads %+v", u)
		}
	})
}
