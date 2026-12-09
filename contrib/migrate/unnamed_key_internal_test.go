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
	mysqlddl "github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// Two rules a module whose tables an older release made with inline UNIQUE
// columns needs, judged without a database (the engine cases are in
// enginetest's unnamed_key_test.go): an unnamed key is declared on MySQL,
// whose name for it depends on the order an install's statements ran, and is
// matched by its columns; and an index name is unique where the engine keeps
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

// TestValidate_AnUnnamedKeyIsDeclaredOnMySQLOnly accepts an unnamed UNIQUE
// key on MySQL, as mysql.UnnamedUnique describes it, and refuses there an
// unnamed plain index and one key declared twice. On SQLite an unnamed key is
// refused with the advice to name it, since a named one is matched to its
// sqlite_autoindex; on Postgres with the name Postgres would give it.
func TestValidate_AnUnnamedKeyIsDeclaredOnMySQLOnly(t *testing.T) {
	widgets := sqlb.Table{Name: "widgets"}
	id, token := sqlb.Col[int64](widgets, "id"), sqlb.Col[string](widgets, "token_hash")
	declared := mysqlddl.CreateTable(widgets).Column(ddl.Column(id), ddl.Column(token)).Clause(mysqlddl.PrimaryKey(id), mysqlddl.UnnamedUnique(token))
	if got := refusalsOf(t, Config{Dialect: mysql.Dialect{}}, declared); len(got) != 0 {
		t.Errorf("an unnamed key on MySQL was refused: %v", got)
	}
	onSQLite := sqliteddl.CreateTable(widgets).Column(ddl.Column(id), ddl.Column(token)).Clause(sqliteddl.PrimaryKey(id), sqliteddl.Unique(token))
	if got := refusalsOf(t, Config{Dialect: sqlite.Dialect{}}, onSQLite); len(got) != 1 || !strings.Contains(got[0], "name it (sqlite.Unique(...).Named(...))") {
		t.Errorf("an unnamed key on SQLite: %v; want it refused with the advice to name it", got)
	}
	key := schema.Index{Columns: []string{"token_hash"}, Unique: true}
	for _, c := range []struct {
		name string
		cfg  Config
		ixs  []schema.Index
		want string
	}{
		{"a plain index", Config{Dialect: mysql.Dialect{}}, []schema.Index{{Columns: []string{"label"}}}, `named: acme/a: table "widgets": an index on [label] has no name; name every index`},
		{"one key twice", Config{Dialect: mysql.Dialect{}}, []schema.Index{key, key}, `named: acme/a: table "widgets" key ["token_hash"]: the table declares this unique key twice`},
		{"a key on SQLite", Config{Dialect: sqlite.Dialect{}}, []schema.Index{key}, `named: acme/a: table "widgets": a unique key on [token_hash] has no name; name it (sqlite.Unique(...).Named(...)): the plan matches a named unique key to the index sqlite_autoindex_widgets_<n> SQLite builds for it by its columns`},
		{"a predicate on SQLite", Config{Dialect: sqlite.Dialect{}}, []schema.Index{{Columns: []string{"label"}, Unique: true, Where: `"label" <> ''`}}, `named: acme/a: table "widgets": an index on [label] has no name; name every index`},
		{"a key on Postgres", Config{Dialect: postgres.Dialect{}}, []schema.Index{key}, `named: acme/a: table "widgets": a unique key on [token_hash] has no name; name it as postgres names an unnamed UNIQUE (widgets_token_hash_key)`},
		{"a partial index on Postgres", Config{Dialect: postgres.Dialect{}}, []schema.Index{{Columns: []string{"label"}, Unique: true, Where: `"label" <> ''`}}, `named: acme/a: table "widgets": an index on [label] has no name; name every index`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := refusalsOf(t, c.cfg, keyed(c.cfg.Dialect, "widgets", c.ixs...))
			if len(got) != 1 || !strings.Contains(got[0], c.want) {
				t.Errorf("refusals\n  %s\nwant one containing\n  %s", strings.Join(got, "\n  "), c.want)
			}
		})
	}
	// Keys on different columns are different identities, one first column
	// or not.
	if got := refusalsOf(t, Config{Dialect: mysql.Dialect{}}, keyed(mysql.Dialect{}, "widgets", key, schema.Index{Columns: []string{"token_hash", "label"}, Unique: true})); len(got) != 0 {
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

// mysqlFixture is the MySQL fixture of the diff tests.
func mysqlFixture(t *testing.T) fixture {
	t.Helper()
	i := slices.IndexFunc(fixtures, func(f fixture) bool { return f.engine == render.DialectMySQL })
	if i < 0 {
		t.Fatal("no MySQL fixture")
	}
	return fixtures[i]
}

// TestDiff_AnUnnamedKeyIsMatchedByItsColumns plans two unnamed keys on MySQL
// whose first column is one, so MySQL named them name and name_2 in the
// order they were made: each is matched to the index with its columns, the
// names crossed against the declaration order, and nothing is planned or
// reported. With neither, each key is missing under its columns' path and
// added by ALTER TABLE ... ADD UNIQUE of its own declaration, unnamed, so
// MySQL names it, breaking and checked for duplicate keys first. With a
// unique index of a key's shape
// under a name MySQL did not give, the key is refused as a second copy and
// told to declare that index by its name.
func TestDiff_AnUnnamedKeyIsMatchedByItsColumns(t *testing.T) {
	f := mysqlFixture(t)
	c := widgetsOwner(mysqlddl.CreateTable(widgetsT).Column(ddl.Column(wID), ddl.Column(wName).As(ddl.RawType[string]("VARCHAR(100)")), ddl.Column(wColor).As(ddl.RawType[*string]("VARCHAR(100)"))).
		Clause(mysqlddl.PrimaryKey(wID), mysqlddl.UnnamedUnique(wName), mysqlddl.UnnamedUnique(wName, wColor)))
	lt := liveOf(t, f, c.Tables[0])
	if len(lt.Indexes) != 2 || lt.Indexes[0].Name != "" || lt.Indexes[1].Name != "" {
		t.Fatalf("the live table's indexes: %+v", lt.Indexes)
	}
	lt.Indexes[0].Name, lt.Indexes[1].Name = "name_2", "name"
	changes, findings := diff(ownedOf(t, c), snapshot(f, lt), noCanon, recordedState{}, Config{Dialect: f.d})
	if len(changes) != 0 || len(findings) != 0 {
		t.Errorf("the keys MySQL named: changes %v, findings %v; want none", changes, findings)
	}

	missing := lt
	missing.Indexes = nil
	changes, findings = diff(ownedOf(t, c), snapshot(f, missing), noCanon, recordedState{}, Config{Dialect: f.d})
	paths := []string{`table "widgets" key ["name"]`, `table "widgets" key ["name" "color"]`}
	if len(changes) != 2 || len(findings) != 0 {
		t.Fatalf("missing keys: changes %v, findings %v; want two added", changes, findings)
	}
	adds := []string{"ALTER TABLE `widgets` ADD UNIQUE (`name`)", "ALTER TABLE `widgets` ADD UNIQUE (`name`, `color`)"}
	for i, ch := range changes {
		if ch.path != paths[i] || ch.changeKind != ChangeAddIndex || ch.effect != EffectBreaking || ch.check == nil ||
			len(ch.script) != 1 || ch.script[0].SQL != adds[i] {
			t.Errorf("missing key %d: %s %v %v %v; want %s adding it, breaking and checked", i, ch.path, ch.changeKind, ch.effect, ch.script, paths[i])
		}
	}

	named := lt
	named.Indexes = []schema.Index{lt.Indexes[1], {Name: "widgets_name_unique", Columns: []string{"name"}, Unique: true}}
	_, findings = diff(ownedOf(t, c), snapshot(f, named), noCanon, recordedState{}, Config{Dialect: f.d})
	if len(findings) != 2 || findings[0].Object != paths[0] || !findings[0].Refused ||
		!strings.Contains(findings[0].Message, `"widgets_name_unique"`) || !strings.Contains(findings[0].Message, "Declare that index by its name") ||
		findings[1].Refused || findings[1].Object != `table "widgets" index "widgets_name_unique"` {
		t.Errorf("a unique index of the key's shape under another name: %v; want the key refused, and the index reported as undeclared", findings)
	}
}

// TestMySQLKeyName_IsTheEnginesRule holds isMySQLKeyName to the names MySQL
// gives an unnamed key on first: first, then first_2, first_3 and on.
func TestMySQLKeyName_IsTheEnginesRule(t *testing.T) {
	for name, want := range map[string]bool{
		"name": true, "name_2": true, "name_3": true, "name_10": true,
		"name_1": false, "name_02": false, "name_": false, "name_x": false, "named": false, "label": false, "name_2_2": false,
	} {
		if got := isMySQLKeyName(name, "name"); got != want {
			t.Errorf("isMySQLKeyName(%q, name) = %t, want %t", name, got, want)
		}
	}
}
