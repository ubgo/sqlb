package catalog_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/clickhouse"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
)

// pgRelations and sqliteRelation are the queries Relations asks, matched by
// a fragment of their text.
const (
	pgRelations    = "LEFT JOIN pg_index i ON i.indexrelid = c.oid"
	sqliteRelation = "type IN ('table', 'index', 'view')"
)

// TestRelations_Postgres reads every holder in one query over the names
// resolved against the default schema: an index with its table, a
// partitioned table and index as a table and an index, a sequence; keyed by
// the name as given, a bare and a qualified spelling of one name both
// answered, a name nothing holds absent.
func TestRelations_Postgres(t *testing.T) {
	f := &faultDB{queries: []fakeQuery{
		{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
		{match: pgRelations, cols: []string{"s", "n", "k", "t"}, rows: [][]driver.Value{
			{"public", "widgets_by_name", "i", "widgets"},
			{"public", "events", "p", ""},
			{"public", "events_by_day", "I", "events"},
			{"auth", "users_id_seq", "S", ""},
		}},
	}}
	got, err := catalog.Relations(context.Background(), f.open(), postgres.Dialect{}, []string{"widgets_by_name", "public.widgets_by_name", "events", "events_by_day", "auth.users_id_seq", "free"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]catalog.Relation{
		"widgets_by_name":        {Schema: "public", Name: "widgets_by_name", Kind: catalog.RelationIndex, Table: "widgets"},
		"public.widgets_by_name": {Schema: "public", Name: "widgets_by_name", Kind: catalog.RelationIndex, Table: "widgets"},
		"events":                 {Schema: "public", Name: "events", Kind: catalog.RelationTable},
		"events_by_day":          {Schema: "public", Name: "events_by_day", Kind: catalog.RelationIndex, Table: "events"},
		"auth.users_id_seq":      {Schema: "auth", Name: "users_id_seq", Kind: catalog.RelationSequence},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Relations = %+v\nwant %+v", got, want)
	}
	if n := len(f.seen); n != 2 {
		t.Errorf("%d queries, want the default schema and one read", n)
	}
	if args := f.seen[1].args; len(args) != 10 || args[0] != "public" || args[1] != "widgets_by_name" || args[6] != "auth" {
		t.Errorf("pairs asked: %v", args)
	}
}

// TestRelations_SQLite reads each name in main, compared without case: the
// object's own spelling comes back, an index with its table, a view without
// one, and a name in another schema is not read.
func TestRelations_SQLite(t *testing.T) {
	f := &faultDB{queries: []fakeQuery{
		{match: sqliteRelation, args: []any{"WIDGETS_BY_NAME"}, cols: []string{"type", "name", "tbl_name"}, rows: [][]driver.Value{{"index", "widgets_by_name", "widgets"}}},
		{match: sqliteRelation, args: []any{"recent"}, cols: []string{"type", "name", "tbl_name"}, rows: [][]driver.Value{{"view", "recent", "recent"}}},
		{match: sqliteRelation, args: []any{"free"}, cols: []string{"type", "name", "tbl_name"}},
	}}
	got, err := catalog.Relations(context.Background(), f.open(), sqlite.Dialect{}, []string{"WIDGETS_BY_NAME", "main.recent", "free", "aux.widgets"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]catalog.Relation{
		"WIDGETS_BY_NAME": {Schema: "main", Name: "widgets_by_name", Kind: catalog.RelationIndex, Table: "widgets"},
		"main.recent":     {Schema: "main", Name: "recent", Kind: catalog.RelationView},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Relations = %+v\nwant %+v", got, want)
	}
}

// TestRelations_RefusesWhatItCannotAnswer pins the errors: MySQL, whose
// index names are per table, and an engine with no reader are refused as
// render.ErrUnsupportedDialect; a relkind this package has no name for, and
// a failed query, are errors rather than an empty answer.
func TestRelations_RefusesWhatItCannotAnswer(t *testing.T) {
	ctx := context.Background()
	db := (&faultDB{}).open()
	if _, err := catalog.Relations(ctx, db, mysql.Dialect{}, []string{"x"}); !errors.Is(err, render.ErrUnsupportedDialect) || !strings.Contains(err.Error(), "per table") {
		t.Errorf("mysql: %v", err)
	}
	if _, err := catalog.Relations(ctx, db, clickhouse.Dialect{}, []string{"x"}); !errors.Is(err, render.ErrUnsupportedDialect) {
		t.Errorf("clickhouse: %v", err)
	}
	if got, err := catalog.Relations(ctx, db, postgres.Dialect{}, nil); err != nil || len(got) != 0 {
		t.Errorf("no names: %v %v", got, err)
	}
	unknown := &faultDB{queries: []fakeQuery{
		{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
		{match: pgRelations, cols: []string{"s", "n", "k", "t"}, rows: [][]driver.Value{{"public", "x", "z", ""}}},
	}}
	if _, err := catalog.Relations(ctx, unknown.open(), postgres.Dialect{}, []string{"x"}); err == nil || !strings.Contains(err.Error(), `relkind "z"`) {
		t.Errorf("unknown relkind: %v", err)
	}
	boom := errors.New("boom")
	for name, f := range map[string]*faultDB{
		"default schema": {queries: []fakeQuery{{match: pgDefault, err: boom}}},
		"relations": {queries: []fakeQuery{
			{match: pgDefault, cols: []string{"s"}, rows: [][]driver.Value{{"public"}}},
			{match: pgRelations, err: boom},
		}},
	} {
		if _, err := catalog.Relations(ctx, f.open(), postgres.Dialect{}, []string{"x"}); !errors.Is(err, boom) {
			t.Errorf("postgres, %s fails: %v", name, err)
		}
	}
	lite := &faultDB{queries: []fakeQuery{{match: sqliteRelation, err: boom}}}
	if _, err := catalog.Relations(ctx, lite.open(), sqlite.Dialect{}, []string{"x"}); !errors.Is(err, boom) {
		t.Errorf("sqlite fails: %v", err)
	}
}
