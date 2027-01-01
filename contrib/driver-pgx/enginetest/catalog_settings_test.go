package enginetest

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/schema"
)

// settingLines is settings sorted, one line each, without those an object that
// states none has too, which live marks.
func settingLines(settings, live []schema.Setting) []string {
	var out []string
	for _, s := range settings {
		own := s
		own.Default = true
		if !slices.Contains(live, own) {
			out = append(out, fmt.Sprintf("%s %q %s = %s", s.Of, s.Object, s.Name, s.Value))
		}
	}
	slices.Sort(out)
	return out
}

// TestCatalog_PostgresReadsSettings declares everything a CREATE TABLE and a
// CREATE INDEX can say that schema's types have no field for, and reads it back
// from the catalogue: the same settings schema.ReadStatement reads from the
// statements, by the same names and values, so a declaration and a live table
// compare with no translation. What the server prints in its own words, a
// key's expression and a predicate, is written here as it prints it.
func TestCatalog_PostgresReadsSettings(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx, `CREATE EXTENSION IF NOT EXISTS btree_gist`, `CREATE TABLE set_users (id bigint, region text, PRIMARY KEY (id) INCLUDE (region) WITH (fillfactor = 80))`)
		cases := map[string][]string{
			"set_plain": {
				`CREATE TABLE set_plain (id bigint CONSTRAINT set_plain_id UNIQUE, name text STORAGE EXTERNAL, doc jsonb STORAGE EXTENDED COMPRESSION pglz, tags text[], code "char", n numeric,
					PRIMARY KEY (id) WITH (fillfactor = 80)) WITH (fillfactor = 70, autovacuum_enabled = false, toast.autovacuum_enabled = false)`,
				`CREATE INDEX set_fill ON set_plain (name) WITH (fillfactor = 70, deduplicate_items = off)`,
				`CREATE INDEX set_gin ON set_plain USING gin (doc) WITH (fastupdate = off, gin_pending_list_limit = 128)`,
				`CREATE INDEX set_brin ON set_plain USING brin (id) WITH (pages_per_range = 32, autosummarize = true)`,
				`CREATE INDEX set_bloom ON set_plain USING brin (id int8_bloom_ops (n_distinct_per_range = 500), name text_bloom_ops)`,
				`CREATE INDEX set_expr ON set_plain USING btree (lower(name) COLLATE "C" text_pattern_ops DESC, id, upper(name) DESC NULLS LAST, code NULLS FIRST) INCLUDE (n, tags) WITH (fillfactor = 60) WHERE (id > 0)`,
				`CREATE UNIQUE INDEX set_unique ON set_plain (lower(name)) NULLS NOT DISTINCT`,
				`CREATE INDEX set_hash ON set_plain USING hash (lower(name))`,
				`CREATE INDEX set_cast ON set_plain (((id)::text), ((doc ->> 'a'::text)))`,
			},
			"set_held": {
				`CREATE TABLE set_held (id bigint, user_id bigint, team_id bigint, a int CHECK (a > 0) NO INHERIT, span int4range,
					CONSTRAINT set_late UNIQUE (id) INCLUDE (a) WITH (fillfactor = 50) DEFERRABLE INITIALLY DEFERRED,
					CONSTRAINT set_held_pkey PRIMARY KEY (id, user_id) DEFERRABLE,
					CONSTRAINT set_fk FOREIGN KEY (user_id) REFERENCES set_users (id) MATCH FULL ON DELETE SET NULL DEFERRABLE,
					CONSTRAINT set_cols FOREIGN KEY (team_id) REFERENCES set_users (id) ON DELETE SET NULL (team_id),
					CONSTRAINT set_out EXCLUDE USING gist (id WITH =, span WITH &&) WHERE ((a > 0)),
					CONSTRAINT set_check CHECK (a < 10) NO INHERIT)`,
			},
			"set_log":   {`CREATE TABLE set_log (at date, "Kind" text) PARTITION BY RANGE (at, "Kind")`},
			"set_quick": {`CREATE UNLOGGED TABLE set_quick (at date)`},
			"set_child": {`CREATE TABLE set_child (extra int) INHERITS (set_plain)`},
		}
		for _, name := range []string{"set_plain", "set_held", "set_log", "set_quick", "set_child"} {
			var stated []schema.Setting
			for _, sql := range cases[name] {
				exec(t, tx, sql)
				s, ok := schema.ReadStatement("postgres", sql)
				if !ok {
					t.Fatalf("not read: %s", sql)
				}
				stated = append(stated, s.Settings()...)
			}
			snap, err := catalog.Read(context.Background(), tx, postgres.Dialect{}, []string{name})
			if err != nil {
				t.Fatal(err)
			}
			live := snap.Tables[name].Settings
			want, got := settingLines(stated, live), settingLines(live, live)
			for i := range got {
				got[i] = strings.Replace(got[i], "public.set_plain", "set_plain", 1)
				// An unnamed constraint is named by the server.
				got[i] = strings.Replace(got[i], `"set_held_a_check"`, `""`, 1)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("%s:\n got %s\nwant %s", name, strings.Join(got, "\n     "), strings.Join(want, "\n     "))
			}
		}
	})
}
