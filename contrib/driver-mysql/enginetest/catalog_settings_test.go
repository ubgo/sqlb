package enginetest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/schema"
)

// settingLines is settings sorted, one line each, without those every table
// has.
func settingLines(settings []schema.Setting) []string {
	var out []string
	for _, s := range settings {
		if !s.Default {
			out = append(out, fmt.Sprintf("%s %q %s = %s", s.Of, s.Object, s.Name, s.Value))
		}
	}
	slices.Sort(out)
	return out
}

// TestCatalog_MySQLReadsSettings declares everything a CREATE TABLE can say
// that schema's types have no field for, and reads it back from what SHOW
// CREATE TABLE prints: the same settings schema.ReadStatement reads from the
// statement, by the same names and values. An expression is written here as the
// server prints it. A view, whose statement says nothing of a table, has none.
func TestCatalog_MySQLReadsSettings(t *testing.T) {
	ctx := context.Background()
	db := openOrSkip(t)
	drops := []string{`DROP VIEW IF EXISTS cat_set_view`, `DROP TABLE IF EXISTS cat_set_child, cat_set, cat_set_myisam, cat_set_memory, cat_set_parts`}
	cleanup(t, db, drops...)
	creates := map[string]string{
		"cat_set": "CREATE TABLE cat_set (id bigint NOT NULL AUTO_INCREMENT, name varchar(80) INVISIBLE, `body` text, doc json, spot point NOT NULL SRID 4326,\n" +
			" touched datetime(3) DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3) COMMENT 'ON UPDATE, INVISIBLE', fixed int COLUMN_FORMAT FIXED,\n" +
			" PRIMARY KEY (id) COMMENT 'the key', UNIQUE KEY cat_set_u (name(10) DESC, id) COMMENT 'it''s', KEY cat_set_hidden (touched) INVISIBLE,\n" +
			" KEY cat_set_block (touched, id) KEY_BLOCK_SIZE=4, KEY cat_set_btree (fixed, id) USING BTREE, UNIQUE (fixed, touched) COMMENT 'unnamed', KEY (fixed, name) COMMENT 'second',\n" +
			" FULLTEXT KEY cat_set_words (name, body) WITH PARSER ngram, SPATIAL KEY cat_set_spot (spot),\n" +
			" KEY cat_set_expr ((lower(`name`)) DESC, id) COMMENT 'by name', KEY cat_set_many ((cast(json_extract(`doc`,_utf8mb4'$.tags') as unsigned array))),\n" +
			" CONSTRAINT cat_set_off CHECK (fixed > 0) NOT ENFORCED, CONSTRAINT cat_set_on CHECK (fixed > 1)\n" +
			") ENGINE=InnoDB ROW_FORMAT=COMPRESSED KEY_BLOCK_SIZE=8 STATS_PERSISTENT=1 COMMENT='a; table' AUTO_INCREMENT=100 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci",
		"cat_set_child":  "CREATE TABLE cat_set_child (id bigint PRIMARY KEY, set_id bigint, CONSTRAINT cat_set_child_fk FOREIGN KEY (set_id) REFERENCES cat_set (id) ON DELETE SET NULL ON UPDATE CASCADE)",
		"cat_set_myisam": "CREATE TABLE cat_set_myisam (id bigint, KEY cat_set_myisam_id (id)) ENGINE=MyISAM",
		"cat_set_memory": "CREATE TABLE cat_set_memory (id bigint, n int, KEY cat_set_memory_id (id) USING BTREE, KEY cat_set_memory_n (n) USING HASH) ENGINE=MEMORY",
		"cat_set_parts":  "CREATE TABLE cat_set_parts (id bigint NOT NULL) PARTITION BY RANGE (`id`)\n(PARTITION p0 VALUES LESS THAN (10) ENGINE = InnoDB,\n PARTITION p1 VALUES LESS THAN MAXVALUE ENGINE = InnoDB)",
	}
	names := []string{"cat_set", "cat_set_child", "cat_set_myisam", "cat_set_memory", "cat_set_parts"}
	queries := drops
	for _, n := range names {
		queries = append(queries, creates[n])
	}
	for _, q := range append(queries, `CREATE VIEW cat_set_view AS SELECT id FROM cat_set`) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	snap, err := catalog.Read(ctx, db, mysql.Dialect{}, append(names, "cat_set_view"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		stated, ok := schema.ReadStatement("mysql", creates[n])
		if !ok {
			t.Fatalf("not read: %s", creates[n])
		}
		got, want := settingLines(snap.Tables[n].Settings), settingLines(stated.Settings())
		if !slices.Equal(got, want) || snap.Tables[n].SettingsUnread != "" {
			t.Errorf("%s (%s):\n got %s\nwant %s", n, snap.Tables[n].SettingsUnread, strings.Join(got, "\n     "), strings.Join(want, "\n     "))
		}
	}
	if v := snap.Tables["cat_set_view"]; v.Settings != nil || v.SettingsUnread != "" {
		t.Errorf("a view: %+v (%s)", v.Settings, v.SettingsUnread)
	}
}
