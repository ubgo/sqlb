package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
)

var (
	tiWidgets = sqlb.Table{Name: "ti_widgets", Alias: "w"}
	tiID      = sqlb.Col[int64](tiWidgets, "id")
	tiOrg     = sqlb.Col[string](tiWidgets, "org")
	tiSerial  = sqlb.Col[string](tiWidgets, "serial")
	tiNote    = sqlb.Col[string](tiWidgets, "note")
)

// tiTable is the table the three fixes are written for: its columns from a
// slice, its keys as plain columns, and its indexes carried by the table,
// a FULLTEXT one among them.
func tiTable() *mysql.CreateTableReady {
	cols := []ddl.ColumnSpec{ddl.Column(tiID), ddl.Column(tiOrg).As(ddl.RawType[string]("varchar(64)")),
		ddl.Column(tiSerial).As(ddl.RawType[string]("varchar(64)")), ddl.Column(tiNote)}
	return mysql.CreateTable(tiWidgets).IfNotExists().Columns(cols).Clause(mysql.PrimaryKey(tiID)).Index(
		mysql.CreateIndex(mysql.Index{Name: "ti_widgets_serial"}, tiWidgets).Unique().OnColumns(tiSerial),
		mysql.CreateIndex(mysql.Index{Name: "ti_widgets_org_serial"}, tiWidgets).OnColumns(tiOrg, tiSerial),
		mysql.CreateIndex(mysql.Index{Name: "ti_widgets_note"}, tiWidgets).Fulltext().OnColumns(tiNote),
	)
}

// TestTask_CreateATableWithItsIndexesOnMySQL installs the table carrying its
// indexes twice through a runner that honours SkipIf, which is how MySQL's
// CREATE INDEX is repeatable, proves the unique index is enforced, and reads
// the indexes back from information_schema against the description, the
// FULLTEXT index in the catalogue and named in the description's
// EngineIndexes rather than its Indexes.
func TestTask_CreateATableWithItsIndexesOnMySQL(t *testing.T) {
	db := openOrSkip(t)
	ctx := context.Background()
	cleanup(t, db, "DROP TABLE IF EXISTS ti_widgets")
	run := func(s ddl.Script) error {
		for _, st := range s {
			if st.SkipIf != "" {
				var one int
				switch err := db.QueryRowContext(ctx, st.SkipIf).Scan(&one); {
				case err == nil:
					continue
				case errors.Is(err, sql.ErrNoRows):
				default:
					return err
				}
			}
			if _, err := db.ExecContext(ctx, st.SQL); err != nil {
				return fmt.Errorf("%s: %w", st.SQL, err)
			}
		}
		return nil
	}
	for boot := 0; boot < 2; boot++ {
		s, err := tiTable().Build()
		if err != nil {
			t.Fatal(err)
		}
		if err := run(s); err != nil {
			t.Fatalf("boot %d: %v", boot, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO ti_widgets VALUES (1, 'acme', 'a-1', 'blue')`); err != nil {
		t.Fatal(err)
	}
	if !fails(db, `INSERT INTO ti_widgets VALUES (2, 'acme', 'a-1', 'red')`) {
		t.Fatal("the carried unique index did not refuse a duplicate")
	}
	d, err := tiTable().Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, ix := range d.Indexes {
		want[ix.Name] = strings.Join(ix.Columns, ",") + map[bool]string{true: " unique", false: ""}[ix.Unique]
	}
	rows, err := db.QueryContext(ctx, `SELECT index_name, MIN(non_unique), MIN(index_type), GROUP_CONCAT(column_name ORDER BY seq_in_index) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'ti_widgets' AND index_name <> 'PRIMARY' GROUP BY index_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]string{}
	fulltext := false
	for rows.Next() {
		var name, kind, cols string
		var nonUnique int
		if err := rows.Scan(&name, &nonUnique, &kind, &cols); err != nil {
			t.Fatal(err)
		}
		if kind == "FULLTEXT" {
			fulltext = name == "ti_widgets_note"
			continue
		}
		got[name] = cols + map[bool]string{true: " unique", false: ""}[nonUnique == 0]
	}
	if !fulltext || len(want) != 2 || !reflect.DeepEqual(got, want) || len(d.EngineIndexes) != 1 || d.EngineIndexes[0].Name != "ti_widgets_note" {
		t.Fatalf("catalogue %v (fulltext %v)\ndescribed %v, engine indexes %+v", got, fulltext, want, d.EngineIndexes)
	}
}
