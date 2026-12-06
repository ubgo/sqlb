package migrate

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// Two rules a module whose tables an older release made with inline UNIQUE
// columns needs, judged without a database (the engine cases are in
// enginetest's unnamed_key_test.go): an unnamed key is declared on SQLite,
// where the engine gives its index no name a declaration can write, and is
// known by its columns; and an index name is unique where the engine keeps
// it, per table on MySQL and per schema on Postgres and SQLite.

// keyed is a table of one dialect with the given indexes.
func keyed(d render.Dialect, name string, ixs ...schema.Index) definedTable {
	return definedTable{d: d, t: schema.Table{
		Name:       name,
		Columns:    []schema.Column{{Name: "id", Type: schema.TypeBigInt}, {Name: "token_hash", Type: schema.TypeText}, {Name: "label", Type: schema.TypeText}},
		PrimaryKey: []string{"id"},
		Indexes:    ixs,
	}}
}

// refusalsOf validates one contribution per table under cfg and returns the
// refusals' texts.
func refusalsOf(t *testing.T, cfg Config, tables ...Table) []string {
	t.Helper()
	var cs []Contribution
	for i, tbl := range tables {
		cs = append(cs, Contribution{Owner: "acme/" + string(rune('a'+i)), Generation: 1, Tables: []Table{tbl}})
	}
	_, err := validateContributions(cfg, cs)
	if err != nil && !errors.Is(err, errInvalidContribution) {
		t.Fatal(err)
	}
	var out []string
	for _, r := range refusals(err) {
		out = append(out, r.rule+": "+strings.TrimPrefix(r.Error(), "migrate: refused "))
	}
	return out
}

// TestValidate_AnUnnamedKeyIsDeclaredOnSQLiteOnly accepts an unnamed UNIQUE
// key on SQLite, as sqlite.Unique describes it, and refuses there an unnamed
// plain index, an unnamed index with a predicate and one key declared twice.
// On Postgres and MySQL an unnamed key is refused with the name the engine
// would give it, the one to declare.
func TestValidate_AnUnnamedKeyIsDeclaredOnSQLiteOnly(t *testing.T) {
	widgets := sqlb.Table{Name: "widgets"}
	id, token := sqlb.Col[int64](widgets, "id"), sqlb.Col[string](widgets, "token_hash")
	real := sqliteddl.CreateTable(widgets).Column(ddl.Column(id), ddl.Column(token)).Clause(sqliteddl.PrimaryKey(id), sqliteddl.Unique(token))
	if got := refusalsOf(t, Config{Dialect: sqlite.Dialect{}}, real); len(got) != 0 {
		t.Errorf("an unnamed key on SQLite was refused: %v", got)
	}
	key := schema.Index{Columns: []string{"token_hash"}, Unique: true}
	for _, c := range []struct {
		name string
		cfg  Config
		ixs  []schema.Index
		want string
	}{
		{"a plain index", Config{Dialect: sqlite.Dialect{}}, []schema.Index{{Columns: []string{"label"}}}, `named: acme/a: table "widgets": an index on [label] has no name; name every index`},
		{"a predicate", Config{Dialect: sqlite.Dialect{}}, []schema.Index{{Columns: []string{"label"}, Unique: true, Where: `"label" <> ''`}}, `named: acme/a: table "widgets": an index on [label] has no name; name every index`},
		{"one key twice", Config{Dialect: sqlite.Dialect{}}, []schema.Index{key, key}, `named: acme/a: table "widgets" key ["token_hash"]: the table declares this unique key twice`},
		{"a key on Postgres", Config{Dialect: postgres.Dialect{}}, []schema.Index{key}, `named: acme/a: table "widgets": a unique key on [token_hash] has no name; name it as postgres names an unnamed UNIQUE (widgets_token_hash_key)`},
		{"a partial index on Postgres", Config{Dialect: postgres.Dialect{}}, []schema.Index{{Columns: []string{"label"}, Unique: true, Where: `"label" <> ''`}}, `named: acme/a: table "widgets": an index on [label] has no name; name every index`},
		{"a key on MySQL", Config{Dialect: mysql.Dialect{}}, []schema.Index{{Columns: []string{"token_hash", "label"}, Unique: true}}, `named: acme/a: table "widgets": a unique key on [token_hash label] has no name; name it as mysql names an unnamed UNIQUE (token_hash)`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := refusalsOf(t, c.cfg, keyed(c.cfg.Dialect, "widgets", c.ixs...))
			if len(got) != 1 || !strings.Contains(got[0], c.want) {
				t.Errorf("refusals\n  %s\nwant one containing\n  %s", strings.Join(got, "\n  "), c.want)
			}
		})
	}
	// Two keys on different columns are two identities.
	if got := refusalsOf(t, Config{Dialect: sqlite.Dialect{}}, keyed(sqlite.Dialect{}, "widgets", key, schema.Index{Columns: []string{"label"}, Unique: true})); len(got) != 0 {
		t.Errorf("two unnamed keys on different columns were refused: %v", got)
	}
}

// TestValidate_IndexNamesAreUniqueWhereTheEngineKeepsThem gives two tables of
// two owners an index of one name, and an index the name of the other table:
// MySQL, which keeps index names per table apart from table names, accepts
// both; Postgres and SQLite, which keep one namespace per schema, refuse each
// naming both objects. Two indexes of one name on one table are refused on
// every engine.
func TestValidate_IndexNamesAreUniqueWhereTheEngineKeepsThem(t *testing.T) {
	ix := func(name string) schema.Index {
		return schema.Index{Name: name, Columns: []string{"token_hash"}, Unique: true}
	}
	for _, d := range []render.Dialect{postgres.Dialect{}, sqlite.Dialect{}, mysql.Dialect{}} {
		engine := render.DialectName(d)
		t.Run(engine, func(t *testing.T) {
			cfg := Config{Dialect: d}
			sameIndex := refusalsOf(t, cfg, keyed(d, "orders", ix("token_hash")), keyed(d, "widgets", ix("token_hash")))
			tableName := refusalsOf(t, cfg, keyed(d, "orders", ix("widgets")), keyed(d, "widgets"))
			if engine == render.DialectMySQL {
				if len(sameIndex) != 0 || len(tableName) != 0 {
					t.Errorf("MySQL refused names it keeps apart:\n  %s", strings.Join(slices.Concat(sameIndex, tableName), "\n  "))
				}
			} else {
				want := `names unique: acme/b: table "widgets" index "token_hash": the name "token_hash" is also table "orders" index "token_hash" of acme/a`
				if len(sameIndex) != 1 || sameIndex[0] != want {
					t.Errorf("two tables with index token_hash:\n  %s\nwant\n  %s", strings.Join(sameIndex, "\n  "), want)
				}
				want = `names unique: acme/b: table "widgets": the name "widgets" is also table "orders" index "widgets" of acme/a`
				if len(tableName) != 1 || tableName[0] != want {
					t.Errorf("an index named like a table:\n  %s\nwant\n  %s", strings.Join(tableName, "\n  "), want)
				}
			}
			twice := refusalsOf(t, cfg, keyed(d, "widgets", ix("token_hash"), schema.Index{Name: "token_hash", Columns: []string{"label"}}))
			if !slices.ContainsFunc(twice, func(s string) bool {
				return strings.HasPrefix(s, "names unique: ") && strings.Contains(s, `the name "token_hash" is also table "widgets" index "token_hash" of acme/a`)
			}) {
				t.Errorf("two indexes of one name on one table:\n  %s", strings.Join(twice, "\n  "))
			}
		})
	}
}

// sqliteKeyed is widgets on SQLite with an unnamed key on name.
func sqliteKeyed() Table {
	return sqliteddl.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName)).Clause(sqliteddl.PrimaryKey(wID), sqliteddl.Unique(wName))
}

// sqliteFixture is the SQLite fixture of the diff tests.
func sqliteFixture(t *testing.T) fixture {
	t.Helper()
	i := slices.IndexFunc(fixtures, func(f fixture) bool { return f.engine == render.DialectSQLite })
	if i < 0 {
		t.Fatal("no SQLite fixture")
	}
	return fixtures[i]
}

// TestDiff_AnUnnamedKeyIsMatchedByItsColumns plans an unnamed key on SQLite
// against the database: the engine's sqlite_autoindex on the same columns is
// the key, so nothing is planned or reported; with none, the key is missing
// under its columns' path, and adding a constraint to the table is phase 2's,
// refused with the advice to carry it as a unique CREATE INDEX; with a
// named unique index of the same shape instead, the key is refused as a
// second copy and told to declare that index by its name.
func TestDiff_AnUnnamedKeyIsMatchedByItsColumns(t *testing.T) {
	f := sqliteFixture(t)
	c := widgetsOwner(sqliteKeyed())
	path := `table "widgets" key ["name"]`
	lt := liveOf(t, f, c.Tables[0])
	if len(lt.Indexes) != 1 || lt.Indexes[0].Name != "" {
		t.Fatalf("the live table's indexes: %+v", lt.Indexes)
	}
	lt.Indexes[0].Name = "sqlite_autoindex_widgets_1"
	changes, findings := diff(ownedOf(t, c), snapshot(f, lt), noCanon, recordedState{}, Config{Dialect: f.d})
	if len(changes) != 0 || len(findings) != 0 {
		t.Errorf("the autoindex on the key's columns: changes %v, findings %v; want none", changes, findings)
	}

	missing := lt
	missing.Indexes = nil
	changes, findings = diff(ownedOf(t, c), snapshot(f, missing), noCanon, recordedState{}, Config{Dialect: f.d})
	if len(changes) != 0 || len(findings) != 1 || findings[0].Object != path || !errors.Is(findings[0].Err, ErrNotInPhase1) ||
		!strings.Contains(findings[0].Message, "carry it as a unique CREATE INDEX") {
		t.Errorf("a missing key: changes %v, findings %v; want one ErrNotInPhase1 at %s, advising a carried unique index", changes, findings, path)
	}

	named := lt
	named.Indexes = []schema.Index{{Name: "widgets_name_unique", Columns: []string{"name"}, Unique: true, Orders: lt.Indexes[0].Orders}}
	_, findings = diff(ownedOf(t, c), snapshot(f, named), noCanon, recordedState{}, Config{Dialect: f.d})
	if len(findings) != 2 || findings[0].Object != path || !findings[0].Refused ||
		!strings.Contains(findings[0].Message, `"widgets_name_unique"`) || !strings.Contains(findings[0].Message, "Declare that index by its name") ||
		findings[1].Refused || findings[1].Object != `table "widgets" index "widgets_name_unique"` {
		t.Errorf("a named index of the key's shape: %v; want the key refused, and the index reported as undeclared", findings)
	}
}

// TestRecorded_AnUnnamedKeyIsKnownByItsColumns records a state declaring a
// key on name, then declares a second key whose columns sort first, which
// moves the first key's number in the encoding from #1 to #2. The recorded
// state still declares the first key by its columns, so a plan judges a
// difference in it as a change to the owner's key, not as the refusal to
// adopt a key that differs the first time it is declared.
func TestRecorded_AnUnnamedKeyIsKnownByItsColumns(t *testing.T) {
	f := sqliteFixture(t)
	before := widgetsOwner(sqliteKeyed())
	text, err := ownerState(f.d, before)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, `table "widgets" index #1 columns ["name"]`) {
		t.Fatalf("the encoding of one key:\n%s", text)
	}
	after := sqliteddl.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName), ddl.Column(wColor)).
		Clause(sqliteddl.PrimaryKey(wID), sqliteddl.Unique(wName), sqliteddl.Unique(wColor))
	moved, err := ownerState(f.d, widgetsOwner(after))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(moved, `table "widgets" index #2 columns ["name"]`) {
		t.Fatalf("the key on name did not move to #2, so this case proves nothing:\n%s", moved)
	}
	r := recordedOf(t, f.d, before)
	if !r.declares(keyPath(`table "widgets"`, []string{"name"})) || r.declares(keyPath(`table "widgets"`, []string{"color"})) {
		t.Errorf("the recorded state declares %v; want the key on name and not the one on color", r.declared)
	}
	// The key differs from the database's (its order), and was declared
	// before: a change to plan, which SQLite makes in phase 2, not a refusal
	// to adopt it.
	c := widgetsOwner(after)
	lt := liveOf(t, f, c.Tables[0])
	for i := range lt.Indexes {
		lt.Indexes[i].Name = "sqlite_autoindex_widgets_" + string(rune('1'+i))
	}
	at := slices.IndexFunc(lt.Indexes, func(ix schema.Index) bool { return slices.Equal(ix.Columns, []string{"name"}) })
	lt.Indexes[at].Orders = []schema.KeyOrder{{Direction: schema.Descending}}
	c.Tables[0] = sqliteddl.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName), ddl.Column(wColor)).
		Clause(sqliteddl.PrimaryKey(wID), sqliteddl.UniqueOn(sqliteddl.Key(wName).Asc()), sqliteddl.Unique(wColor))
	_, findings := diff(ownedOf(t, c), snapshot(f, lt), noCanon, r, Config{Dialect: f.d})
	if len(findings) != 1 || findings[0].Object != `table "widgets" key ["name"]` || !errors.Is(findings[0].Err, ErrNotInPhase1) {
		t.Errorf("a recorded key that differs: %v; want one ErrNotInPhase1 at its columns' path", findings)
	}
	_, findings = diff(ownedOf(t, c), snapshot(f, lt), noCanon, recordedState{}, Config{Dialect: f.d})
	if len(findings) != 1 || findings[0].Object != `table "widgets" key ["name"]` || findings[0].Err != nil || !strings.Contains(findings[0].Message, "adopting it, the database's differs: order") {
		t.Errorf("the same key never recorded: %v; want the refusal to adopt it", findings)
	}
}
