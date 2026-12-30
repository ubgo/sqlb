package migrate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// gadgetsHolder is the catalogue reporting index widgets_by_name on table
// gadgets, a table the plan does not read, in the fixture's schema.
func gadgetsHolder(f fixture) map[string]catalog.Relation {
	return map[string]catalog.Relation{byName: {Schema: f.defaultSchema, Name: byName, Kind: catalog.RelationIndex, Table: "gadgets"}}
}

// TestDiff_RefusesAnIndexWhoseNameAnotherTableHolds plans widgets, whose
// index the database lacks while another table's index holds its name: on
// Postgres and SQLite the add is refused with ErrNameTaken, naming that
// index and its table, and nothing is planned; MySQL, whose index names are
// per table, adds it. Creating widgets is refused the same way, and a
// namespace holding nothing plans both as before.
func TestDiff_RefusesAnIndexWhoseNameAnotherTableHolds(t *testing.T) {
	for _, f := range fixtures {
		c := widgetsOwner(f.widgets(nil))
		lt := liveOf(t, f, c.Tables[0])
		lt.Indexes = slices.DeleteFunc(slices.Clone(lt.Indexes), func(ix schema.Index) bool { return ix.Name == byName })
		for _, live := range []catalog.Snapshot{snapshot(f, lt), snapshot(f)} {
			o := ownedOf(t, c)
			o.namespace = outsideNamespace(f.engine, live, gadgetsHolder(f)).with(live)
			changes, findings := diff(o, live, noCanon, recordedState{}, Config{Dialect: f.d})
			if !sharesNamespace(f.engine) {
				if len(findings) != 0 || len(changes) != 1 {
					t.Errorf("%s: %v %v, want the index planned", f.engine, changes, findings)
				}
				continue
			}
			holder := `index "widgets_by_name" on table "public.gadgets"`
			if f.engine == render.DialectSQLite {
				holder = `index "widgets_by_name" on table "gadgets"`
			}
			if len(changes) != 0 || len(findings) != 1 || !findings[0].Refused || !errors.Is(findings[0].Err, ErrNameTaken) ||
				findings[0].Object != `table "widgets" index "widgets_by_name"` || !strings.Contains(findings[0].Message, holder) {
				t.Errorf("%s (%d tables live): %v %v, want the index refused naming %s", f.engine, len(live.Tables), changes, findings, holder)
			}
			o.namespace = namespace{}
			if changes, findings := diff(o, live, noCanon, recordedState{}, Config{Dialect: f.d}); len(findings) != 0 || len(changes) != 1 {
				t.Errorf("%s: with nothing holding the name: %v %v", f.engine, changes, findings)
			}
		}
	}
}

// TestNamespace_HoldersOnTheReadTablesComeFromTheSnapshot pins where a
// holder is taken from: a relation on a table the plan reads is left to the
// snapshot, which says it as the owner's renames leave it, so an index the
// snapshot no longer holds under that name holds nothing; one on any other
// table, and any other relation, is kept. SQLite compares names without
// case.
func TestNamespace_HoldersOnTheReadTablesComeFromTheSnapshot(t *testing.T) {
	read := catalog.Snapshot{DefaultSchema: "public", Tables: map[string]catalog.Table{
		"widgets": {Schema: "public", Name: "widgets", PrimaryKeyName: "widgets_pkey", Indexes: []schema.Index{{Name: "widgets_old"}}},
	}}
	rels := map[string]catalog.Relation{
		"widgets_old":  {Schema: "public", Name: "widgets_old", Kind: catalog.RelationIndex, Table: "widgets"},
		"widgets":      {Schema: "public", Name: "widgets", Kind: catalog.RelationTable},
		"gadgets_seq":  {Schema: "public", Name: "gadgets_seq", Kind: catalog.RelationSequence},
		"gadgets_name": {Schema: "public", Name: "gadgets_name", Kind: catalog.RelationIndex, Table: "gadgets"},
	}
	outside := outsideNamespace(render.DialectPostgres, read, rels)
	if got := slices.Sorted(func(yield func(string) bool) {
		for _, h := range outside.held {
			if !yield(outside.text(h)) {
				return
			}
		}
	}); !slices.Equal(got, []string{`index "gadgets_name" on table "public.gadgets"`, `sequence "public.gadgets_seq"`}) {
		t.Errorf("outside the read tables: %v", got)
	}
	renamed := read
	renamed.Tables = map[string]catalog.Table{"widgets": {Schema: "public", Name: "widgets", PrimaryKeyName: "widgets_pkey", Indexes: []schema.Index{{Name: "widgets_new"}}}}
	ns := outside.with(renamed)
	for name, want := range map[string]string{
		"widgets_old": "", "widgets_new": `index "widgets_new" on table "public.widgets"`, "widgets_pkey": `index "widgets_pkey" on table "public.widgets"`,
		"widgets": `table "public.widgets"`, "gadgets_seq": `sequence "public.gadgets_seq"`,
	} {
		h, ok := ns.holder("", name)
		if got := map[bool]string{true: ns.text(h)}[ok]; got != want {
			t.Errorf("%s: held by %q, want %q", name, got, want)
		}
	}
	if _, ok := ns.holder("other", "widgets"); ok {
		t.Error("a name in another schema is held")
	}
	lite := outsideNamespace(render.DialectSQLite, catalog.Snapshot{DefaultSchema: "main"}, map[string]catalog.Relation{
		"by_name": {Schema: "main", Name: "By_Name", Kind: catalog.RelationIndex, Table: "gadgets"},
	})
	if h, ok := lite.holder("", "BY_NAME"); !ok || lite.text(h) != `index "By_Name" on table "gadgets"` {
		t.Errorf("sqlite, another case: %v %v", h, ok)
	}
	if my := outsideNamespace(render.DialectMySQL, read, rels).with(read); len(my.held) != 0 {
		t.Errorf("mysql holds %v", my.held)
	}
}

// TestMadeNames_AreWhatTheEngineNamesItself pins the names a plan asks
// about: on Postgres the table, every named index and UNIQUE constraint,
// whose index has its name, and the key a table rename would rename; on
// SQLite only the indexes the CREATE TABLE carries, since SQLite names a
// UNIQUE constraint's index itself; on MySQL none.
func TestMadeNames_AreWhatTheEngineNamesItself(t *testing.T) {
	w := sqlb.Table{Name: "widgets"}
	id, sku, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "sku"), sqlb.Col[string](w, "name")
	pgT := pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(sku), ddl.Column(name)).
		Clause(pg.PrimaryKey(id), pg.Unique(ddl.TableConstraint{Table: w, Name: "widgets_sku_key"}, sku)).
		Index(pg.CreateIndex(pg.Index{Name: "widgets_by_name"}, w).OnColumns(name))
	liteT := sqliteddl.CreateTable(w).Column(ddl.Column(id), ddl.Column(sku), ddl.Column(name)).
		Clause(sqliteddl.PrimaryKey(id), sqliteddl.Unique(sku).Named(ddl.TableConstraint{Table: w, Name: "widgets_sku_key"})).
		Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: "widgets_by_name"}, w).OnColumns(name))
	for _, tc := range []struct {
		engine string
		table  Table
		want   []string
	}{
		{render.DialectPostgres, pgT, []string{"widgets", "widgets_by_name", "widgets_pkey", "widgets_sku_key"}},
		{render.DialectSQLite, liteT, []string{"widgets", "widgets_by_name"}},
		{render.DialectMySQL, pgT, nil},
	} {
		if got := madeNames(tc.engine, ownedOf(t, widgetsOwner(tc.table))); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.engine, got, tc.want)
		}
	}
}

// TestFoldedSource_RelationsAreTheFoldedTables reads who holds a name from
// a folded directory: a table under its name, an index under its own, the
// key Postgres names after the table, nothing for a free name, and nothing
// at all on MySQL.
func TestFoldedSource_RelationsAreTheFoldedTables(t *testing.T) {
	widgets := schema.Table{Name: "widgets", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}, PrimaryKey: []string{"id"}, Indexes: []schema.Index{{Name: "widgets_by_id", Columns: []string{"id"}}}}
	st := State{tables: map[string]foldedTable{}}
	for _, s := range defaultSchemas {
		f := &foldedSource{defaultSchema: s, tables: st.tables}
		f.settle("acme/widgets", ownedState{tables: []schema.Table{widgets}}, stateHints{}, doubtUndeclared)
	}
	ctx := context.Background()
	f := newFoldedSource(Config{Dialect: pg.Dialect{}}, st, nil)
	got, err := f.relations(ctx, []string{"widgets", "public.widgets_by_id", "widgets_pkey", "gadgets"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]catalog.Relation{
		"widgets":              {Schema: "public", Name: "widgets", Kind: catalog.RelationTable},
		"public.widgets_by_id": {Schema: "public", Name: "widgets_by_id", Kind: catalog.RelationIndex, Table: "widgets"},
		"widgets_pkey":         {Schema: "public", Name: "widgets_pkey", Kind: catalog.RelationIndex, Table: "widgets"},
	}
	if len(got) != len(want) {
		t.Fatalf("relations = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %+v, want %+v", k, got[k], w)
		}
	}
	lite := newFoldedSource(Config{Dialect: sqliteddl.Dialect{}}, st, nil)
	if got, _ := lite.relations(ctx, []string{"WIDGETS_BY_ID"}); got["WIDGETS_BY_ID"].Table != "widgets" {
		t.Errorf("sqlite, another case: %v", got)
	}
	my := newFoldedSource(Config{Dialect: mysql.Dialect{}}, st, nil)
	if got, err := my.relations(ctx, []string{"widgets_by_id"}); got != nil || err != nil {
		t.Errorf("mysql: %v %v", got, err)
	}
}
