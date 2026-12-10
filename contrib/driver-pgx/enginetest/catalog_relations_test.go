package enginetest

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/postgres"
)

// TestCatalog_PostgresRelationsHoldTheSchemasNames reads from the server who
// holds each name in the namespace a CREATE INDEX makes its name in: a
// table, an index with the table it is on, a primary key's index, a
// sequence, a view, a materialized view, a composite type, a partitioned
// table and its index, one in a schema of its own, and none for a free name
// or an enum, which is a type and no relation. It also pins the reason the
// reader exists: CREATE INDEX IF NOT EXISTS of a name another table's index
// holds is skipped, and the table has no index.
func TestCatalog_PostgresRelationsHoldTheSchemasNames(t *testing.T) {
	ctx := context.Background()
	inTx(t, func(tx *sql.Tx) {
		exec(t, tx,
			`CREATE SCHEMA rel_other`,
			`CREATE TABLE rel_widgets (id bigint PRIMARY KEY, label text)`,
			`CREATE INDEX rel_by_label ON rel_widgets (label)`,
			`CREATE SEQUENCE rel_seq`,
			`CREATE VIEW rel_view AS SELECT 1 AS one`,
			`CREATE MATERIALIZED VIEW rel_matview AS SELECT 1 AS one`,
			`CREATE TYPE rel_pair AS (a int, b int)`,
			`CREATE TYPE rel_mood AS ENUM ('calm')`,
			`CREATE TABLE rel_events (day date) PARTITION BY RANGE (day)`,
			`CREATE INDEX rel_events_by_day ON rel_events (day)`,
			`CREATE TABLE rel_other.rel_gadgets (label text)`,
			`CREATE INDEX rel_gadgets_by_label ON rel_other.rel_gadgets (label)`,
			`CREATE TABLE rel_gadgets (label text)`,
			`CREATE INDEX IF NOT EXISTS rel_by_label ON rel_gadgets (label)`,
		)
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_index WHERE indrelid = 'rel_gadgets'::regclass`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("rel_gadgets has %d indexes (%v); IF NOT EXISTS was expected to skip a name another table's index holds", n, err)
		}
		got, err := catalog.Relations(ctx, tx, postgres.Dialect{}, []string{
			"rel_widgets", "rel_by_label", "rel_widgets_pkey", "rel_seq", "rel_view", "rel_matview", "rel_pair", "rel_mood",
			"rel_events", "public.rel_events_by_day", "rel_other.rel_gadgets_by_label", "rel_gadgets_by_label", "rel_free",
		})
		if err != nil {
			t.Fatal(err)
		}
		pub := func(name string, kind catalog.RelationKind, table string) catalog.Relation {
			return catalog.Relation{Schema: "public", Name: name, Kind: kind, Table: table}
		}
		want := map[string]catalog.Relation{
			"rel_widgets":                    pub("rel_widgets", catalog.RelationTable, ""),
			"rel_by_label":                   pub("rel_by_label", catalog.RelationIndex, "rel_widgets"),
			"rel_widgets_pkey":               pub("rel_widgets_pkey", catalog.RelationIndex, "rel_widgets"),
			"rel_seq":                        pub("rel_seq", catalog.RelationSequence, ""),
			"rel_view":                       pub("rel_view", catalog.RelationView, ""),
			"rel_matview":                    pub("rel_matview", catalog.RelationMaterializedView, ""),
			"rel_pair":                       pub("rel_pair", catalog.RelationCompositeType, ""),
			"rel_events":                     pub("rel_events", catalog.RelationTable, ""),
			"public.rel_events_by_day":       pub("rel_events_by_day", catalog.RelationIndex, "rel_events"),
			"rel_other.rel_gadgets_by_label": {Schema: "rel_other", Name: "rel_gadgets_by_label", Kind: catalog.RelationIndex, Table: "rel_gadgets"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Relations = %+v\nwant %+v", got, want)
		}
	})
}
