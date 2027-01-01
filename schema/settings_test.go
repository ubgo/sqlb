package schema_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/schema"
)

// TestReadStatement reads what each engine's statements say beside what
// Table's fields hold. The catalogue cases of each engine hold the reader
// against the server (TestCatalog_*ReadsSettings); this table is the grammar
// those leave out: what states an engine's own default, comments, quoting, the
// forms of ALTER TABLE, and words this package has no name for.
func TestReadStatement(t *testing.T) {
	for name, c := range map[string]struct {
		engine, sql, table string
		want               []string
	}{
		"a default stated is nothing": {"postgres", `CREATE TABLE IF NOT EXISTS app.t (id int, CHECK (id > 0) ENFORCED, CONSTRAINT f FOREIGN KEY (id) REFERENCES u MATCH SIMPLE ON DELETE SET NULL ON UPDATE NO ACTION NOT DEFERRABLE INITIALLY IMMEDIATE NOT VALID)`, "app.t", nil},
		"comments and quotes": {"postgres", `CREATE /* a ( */ TABLE "T ""x""" ("a,b" text DEFAULT 'it''s, STORAGE MAIN' -- STORAGE PLAIN
			STORAGE main, c text DEFAULT E'\'' COMPRESSION default)`, `.T "x"`, []string{`column "a,b" storage = MAIN`}},
		"set null of columns": {"postgres", `ALTER TABLE ONLY t ADD CONSTRAINT f FOREIGN KEY (a, PERIOD b) REFERENCES u (a, PERIOD b) ON DELETE SET NULL (a) DEFERRABLE INITIALLY DEFERRED`, ".t",
			[]string{`constraint "f" period = true`, `constraint "f" on delete columns = a`, `constraint "f" deferrable = INITIALLY DEFERRED`}},
		"postgres 18": {"postgres", `CREATE TABLE t (id int4range, at tstzrange, PRIMARY KEY (id, at WITHOUT OVERLAPS) USING INDEX TABLESPACE fast, CONSTRAINT c CHECK (true) NOT ENFORCED) USING heap2 TABLESPACE slow`, ".t",
			[]string{`"" access method = heap2`, `"" tablespace = slow`, `primary_key "" without overlaps = true`, `primary_key "" tablespace = fast`, `constraint "c" not enforced = true`}},
		"an unknown word of a constraint": {"postgres", `CREATE TABLE t (id int, CONSTRAINT c CHECK (true) PERIODICALLY)`, ".t", []string{`constraint "c" option periodically = PERIODICALLY`}},
		"an unknown word of a table":      {"postgres", `CREATE UNLOGGED TABLE t (id int) TWICE`, ".t", []string{`"" persistence = UNLOGGED`, `"" option twice = true`}},
		"an unknown word of an index":     {"postgres", `CREATE INDEX CONCURRENTLY i ON ONLY t (a) TWICE`, ".t", []string{`index "i" option twice = true`}},
		"a plain index says nothing":      {"postgres", `CREATE UNIQUE INDEX i ON t USING gin (a text_ops COLLATE "C" DESC) INCLUDE (b) NULLS NOT DISTINCT WHERE a > 0`, ".t", nil},
		"a column in parentheses":         {"postgres", `CREATE INDEX i ON t (("a")) WHERE ((a > 0))`, ".t", []string{`index "i" key 1 = a`, `index "i" predicate = a > 0`}},
		"parameters": {"postgres", `CREATE INDEX i ON t USING gist (a ops (siglen = 32, deep)) WITH (fillfactor = 70, "Buffering")`, ".t",
			[]string{`index "i" operator class parameter siglen of key 1 = 32`, `index "i" operator class parameter deep of key 1 = true`, `index "i" storage parameter fillfactor = 70`, `index "i" storage parameter Buffering = true`}},
		"mysql alter": {"mysql", "ALTER TABLE `t` MODIFY COLUMN a datetime ON UPDATE NOW(), CHANGE b c int INVISIBLE, ADD UNIQUE KEY u (c(4)) COMMENT = 'x', ADD PRIMARY KEY (a), DROP COLUMN d", ".t",
			[]string{`column "a" on update = NOW`, `column "c" invisible = true`, `index "u" prefix length of key 1 = 4`, `index "u" comment = x`}},
		"mysql version comments": {"mysql", "CREATE TABLE t (a int /*!80023 INVISIBLE */, b json, FULLTEXT KEY w (a) /*!50100 WITH PARSER `ngram` */) /*!50100 TABLESPACE `ts` */ DEFAULT CHARACTER SET = utf8mb4 ROW_FORMAT=DEFAULT /*!50100 PARTITION BY KEY () PARTITIONS 4 */", ".t",
			[]string{`"" tablespace = ts`, `"" partition by = KEY () PARTITIONS 4`, `column "a" invisible = true`, `index "w" kind = FULLTEXT`, `index "w" key 1 = a`, `index "w" parser = ngram`}},
		"mysql names an unnamed key": {"mysql", "CREATE TABLE t (a int, b int, UNIQUE (a) COMMENT 'x', KEY (a, b) COMMENT 'y')", ".t", []string{`index "a" comment = x`, `index "a_2" comment = y`}},
		"mysql keys on expressions": {"mysql", "CREATE TABLE t (a text, UNIQUE KEY u ((lower(a))), KEY k ((lower(a))))", ".t",
			[]string{`index "u" unique = true`, `index "u" key 1 = lower(a)`, `index "k" key 1 = lower(a)`}},
		"mysql index": {"mysql", "CREATE FULLTEXT INDEX w ON t (a) ALGORITHM = INPLACE LOCK = NONE ENGINE_ATTRIBUTE '{}'", ".t", []string{`index "w" kind = FULLTEXT`, `index "w" key 1 = a`, `index "w" option engine_attribute = {}`}},
		"sqlite brackets": {"sqlite", `CREATE TEMP TABLE [t t] ([a b] text NOT NULL ON CONFLICT ROLLBACK, CHECK ([a b] <> ')') ON CONFLICT IGNORE)`, ".t t",
			[]string{`"" persistence = TEMPORARY`, `column "a b" not null on conflict = ROLLBACK`, `constraint "" on conflict = IGNORE`}},
		"an unclosed statement": {"sqlite", `CREATE TABLE t (a text DEFAULT 'x`, ".t", nil},
	} {
		s, ok := schema.ReadStatement(c.engine, c.sql)
		if !ok || s.Schema+"."+s.Table != c.table && c.table != "."+s.Table {
			t.Errorf("%s: read %t of %q.%q", name, ok, s.Schema, s.Table)
			continue
		}
		var got []string
		for _, x := range s.Settings() {
			got = append(got, strings.TrimSpace(fmt.Sprintf("%s %q %s = %s", x.Of, x.Object, x.Name, x.Value)))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %s\nwant %s", name, strings.Join(got, "\n     "), strings.Join(c.want, "\n     "))
		}
	}
	for _, sql := range []string{"", "SELECT 1", "CREATE TABLE t AS SELECT 1", "CREATE VIEW v AS SELECT 1", "CREATE", "CREATE INDEX i", "ALTER TABLE t DROP COLUMN a", "ALTER TABLE t ADD", "DROP TABLE t"} {
		if s, ok := schema.ReadStatement("postgres", sql); ok {
			t.Errorf("%q read as %+v", sql, s)
		}
	}
}

// TestReadStatement_Alters: a statement that changes an object says what it
// gives and what it takes away, and nothing of the rest.
func TestReadStatement_Alters(t *testing.T) {
	for sql, want := range map[string]string{
		"postgres ALTER INDEX IF EXISTS app.i SET (fillfactor = 70, fastupdate = off)":                      `app.: index "i" +storage parameter fillfactor=70 +storage parameter fastupdate=off`,
		"postgres ALTER INDEX i RESET (fillfactor)":                                                         `.: index "i" -storage parameter fillfactor`,
		"postgres ALTER TABLE t SET (fillfactor = 70), RESET (toast.autovacuum_enabled), SET LOGGED":        `.t:  "" -storage parameter toast.autovacuum_enabled -persistence +storage parameter fillfactor=70`,
		"postgres ALTER TABLE t SET UNLOGGED, SET TABLESPACE fast, SET ACCESS METHOD heap2":                 `.t:  "" +persistence=UNLOGGED +tablespace=fast +access method=heap2`,
		`postgres ALTER TABLE t ALTER COLUMN "A" SET STORAGE external, ALTER b SET COMPRESSION lz4`:         `.t: column "A" -storage +storage=EXTERNAL; column "b" -compression +compression=lz4`,
		"postgres ALTER TABLE t ALTER a SET STORAGE DEFAULT, ALTER a SET COMPRESSION default":               `.t: column "a" -storage; column "a" -compression`,
		"postgres ALTER TABLE t ALTER COLUMN a TYPE text, ALTER COLUMN b SET DATA TYPE text":                `.t: column "a" -storage -compression; column "b" -storage -compression`,
		"postgres ALTER TABLE t ALTER CONSTRAINT f DEFERRABLE INITIALLY DEFERRED":                           `.t: constraint "f" -deferrable +deferrable=INITIALLY DEFERRED`,
		"postgres ALTER TABLE t ALTER CONSTRAINT f NOT DEFERRABLE, ALTER CONSTRAINT g NOT ENFORCED":         `.t: constraint "f" -deferrable; constraint "g" -not enforced +not enforced=true`,
		"mysql ALTER TABLE t ALTER INDEX i INVISIBLE, ALTER INDEX j VISIBLE, ALTER CHECK c ENFORCED":        `.t: index "i" +invisible=true; index "j" -invisible; constraint "c" -not enforced`,
		"mysql ALTER TABLE t ALTER COLUMN a SET VISIBLE, ROW_FORMAT = COMPRESSED, REMOVE PARTITIONING":      `.t: column "a" -invisible;  "" -partition by +row format=COMPRESSED`,
		"mysql ALTER TABLE t MODIFY a int INVISIBLE, ALTER INDEX i INVISIBLE, ALTER COLUMN b SET DEFAULT 1": `.t: column "a" invisible=true; index "i" +invisible=true`,
	} {
		engine, text, _ := strings.Cut(sql, " ")
		s, ok := schema.ReadStatement(engine, text)
		objects := make([]string, len(s.Objects))
		for i, o := range s.Objects {
			objects[i] = fmt.Sprintf("%s %q", o.Of, o.Name)
			for _, n := range o.Clears {
				objects[i] += " -" + n
			}
			for _, x := range o.Settings {
				plus := ""
				if o.Alters {
					plus = "+"
				}
				objects[i] += " " + plus + x.Name + "=" + x.Value
			}
		}
		if got := s.Schema + "." + s.Table + ": " + strings.Join(objects, "; "); !ok || got != want {
			t.Errorf("%s:\n got %s\nwant %s", sql, got, want)
		}
	}
	for _, sql := range []string{"ALTER INDEX i RENAME TO j", "ALTER TABLE t ALTER COLUMN a SET NOT NULL", "ALTER TABLE t ALTER COLUMN a", "ALTER INDEX i"} {
		if s, ok := schema.ReadStatement("postgres", sql); ok {
			t.Errorf("%q read as %+v", sql, s)
		}
	}
}

// TestStated_NamesEveryObject pins that an object a statement makes is named
// though it says nothing of it, which is how a tool tells an object that states
// no setting from one the statement is silent about.
func TestStated_NamesEveryObject(t *testing.T) {
	s, _ := schema.ReadStatement("postgres", `CREATE TABLE t (id int PRIMARY KEY, a int CONSTRAINT u UNIQUE CONSTRAINT c CHECK (a > 0) REFERENCES x, CONSTRAINT f FOREIGN KEY (a) REFERENCES x)`)
	var got []string
	for _, o := range s.Objects {
		got = append(got, strings.TrimSpace(string(o.Of)+" "+o.Name))
	}
	if want := []string{"", "primary_key", "column id", "index u", "constraint c", "constraint", "column a", "constraint f"}; !s.Created || !slices.Equal(got, want) {
		t.Errorf("objects %q, want %q", got, want)
	}
}

// TestKeyOrderText pins the one spelling of a key's order.
func TestKeyOrderText(t *testing.T) {
	for want, o := range map[string]schema.KeyOrder{
		"":                {Direction: schema.Ascending, Nulls: schema.NullsLast},
		"NULLS FIRST":     {Direction: schema.Ascending, Nulls: schema.NullsFirst},
		"DESC":            {Direction: schema.Descending, Nulls: schema.NullsFirst},
		"DESC NULLS LAST": {Direction: schema.Descending, Nulls: schema.NullsLast},
	} {
		if got := schema.KeyOrderText(o); got != want {
			t.Errorf("%+v reads %q, want %q", o, got, want)
		}
	}
}
