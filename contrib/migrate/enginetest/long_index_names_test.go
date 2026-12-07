package enginetest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A library that names its indexes after a table name the application picks
// makes index names as long as the engine keeps: an earlier release made
// them, and Auto must adopt the table and still change its indexes. Up to
// contrib/migrate 0.1.16 validation refused any index whose name and
// "_sqlb_new", the temporary name a changed index is built under, passed the
// engine's limit, so such a table could not be adopted at all.

// longIndexPrefix is the prefix of the tables these tests make.
const longIndexPrefix = "lx"

// longIndexLimit is the longest index name e keeps: Postgres 63 bytes,
// MySQL 64 characters; SQLite has no limit, and gets Postgres's, which is
// what a library writing for every engine stays within.
func longIndexLimit(e autoEngine) int {
	if e.name == render.DialectMySQL {
		return 64
	}
	return 63
}

// longIndexNames are two index names of exactly the engine's limit that
// share every byte but the last, so their temporary names share every byte
// kept and differ only by the hash of the whole name.
func longIndexNames(e autoEngine) (a, b string) {
	stem := longIndexPrefix + "_widgets_" + strings.Repeat("x", longIndexLimit(e)-len(longIndexPrefix)-len("_widgets_")-1)
	return stem + "a", stem + "b"
}

// cutTemporaryName is the temporary name contrib/migrate builds a changed
// index named n under when n and "_sqlb_new" pass the limit, as its README
// documents it: n cut to fit, "_", eight hex digits of SHA-256(n), and
// "_sqlb_new". It is pinned here, by the documented formula rather than by
// the package's own function, because a release that changed it would no
// longer find the leftover of a replace an earlier release left.
func cutTemporaryName(n string, limit int) string {
	sum := sha256.Sum256([]byte(n))
	tail := "_" + hex.EncodeToString(sum[:])[:8] + "_sqlb_new"
	return n[:limit-len(tail)] + tail
}

// longIndexed is acme/widgets at generation gen on e: prefix_widgets with an
// id, a name and a nullable colour, index a on aCols and index b on the
// colour.
func longIndexed(e autoEngine, gen int, aCols ...string) migrate.Contribution {
	w := widgetsT(longIndexPrefix)
	a, b := longIndexNames(e)
	id := sqlb.Col[int64](w, "id")
	name, color := sqlb.Col[string](w, "name"), sqlb.Col[*string](w, "color")
	cols := map[string]sqlb.Expr[string]{"name": name}
	var table migrate.Table
	switch e.name {
	case render.DialectPostgres:
		on := func(ix *pg.CreateIndexQuery, cs ...string) *pg.CreateIndexReady {
			if len(cs) == 2 {
				return ix.OnColumns(cols[cs[0]], color)
			}
			return ix.OnColumns(cols[cs[0]])
		}
		table = pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(color)).Clause(pg.PrimaryKey(id)).
			Index(on(pg.CreateIndex(pg.Index{Name: a}, w), aCols...), pg.CreateIndex(pg.Index{Name: b}, w).OnColumns(color))
	case render.DialectMySQL:
		on := func(ix *mysql.CreateIndexQuery, cs ...string) *mysql.CreateIndexReady {
			if len(cs) == 2 {
				return ix.OnColumns(cols[cs[0]], color)
			}
			return ix.OnColumns(cols[cs[0]])
		}
		table = mysql.CreateTable(w).Column(ddl.Column(id), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)")), ddl.Column(color).As(ddl.RawType[*string]("VARCHAR(100)"))).Clause(mysql.PrimaryKey(id)).
			Index(on(mysql.CreateIndex(mysql.Index{Name: a}, w), aCols...), mysql.CreateIndex(mysql.Index{Name: b}, w).OnColumns(color))
	default:
		on := func(ix *sqliteddl.CreateIndexQuery, cs ...string) *sqliteddl.CreateIndexReady {
			if len(cs) == 2 {
				return ix.OnColumns(cols[cs[0]], color)
			}
			return ix.OnColumns(cols[cs[0]])
		}
		table = sqliteddl.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(color)).Clause(sqliteddl.PrimaryKey(id)).
			Index(on(sqliteddl.CreateIndex(sqliteddl.Index{Name: a}, w), aCols...), sqliteddl.CreateIndex(sqliteddl.Index{Name: b}, w).OnColumns(color))
	}
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
}

// tableIndexes is every index of table but its primary key, as "name(col,col)"
// sorted, read with SQL of the test's own; on Postgres an invalid index
// reads "INVALID name(...)".
func tableIndexes(t *testing.T, e autoEngine, db *sql.DB, table string) []string {
	t.Helper()
	var q string
	switch e.name {
	case render.DialectPostgres:
		q = `SELECT CASE WHEN i.indisvalid THEN '' ELSE 'INVALID ' END || c.relname || '(' || string_agg(a.attname, ',' ORDER BY k.ord) || ')'
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_class r ON r.oid = i.indrelid JOIN pg_namespace n ON n.oid = r.relnamespace
			CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
			WHERE r.relname = $1 AND n.nspname = current_schema() AND NOT i.indisprimary GROUP BY c.relname, i.indisvalid`
	case render.DialectMySQL:
		q = "SELECT CONCAT(index_name, '(', GROUP_CONCAT(column_name ORDER BY seq_in_index), ')') FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name <> 'PRIMARY' GROUP BY index_name"
	default:
		q = "SELECT l.name || '(' || (SELECT group_concat(name, ',') FROM (SELECT name FROM pragma_index_info(l.name) ORDER BY seqno)) || ')' FROM pragma_index_list(?) l WHERE l.origin = 'c'"
	}
	rows, err := db.Query(q, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// TestAuto_AdoptsAndChangesIndexesNamedUpToTheLimit installs prefix_widgets
// with two indexes named exactly as long as the engine keeps, as an earlier
// release of a library would have, outside any ledger; Auto adopts it
// without a change, replaces one index whose columns changed (on Postgres
// and MySQL under a temporary name cut to fit, the two names' temporary
// names differing by their hash), and finishes a replace an earlier run left
// half done under the cut temporary name. The rows stay intact throughout.
func TestAuto_AdoptsAndChangesIndexesNamedUpToTheLimit(t *testing.T) {
	eachAutoEngine(t, longIndexPrefix, func(t *testing.T, e autoEngine, db *sql.DB) {
		ctx := context.Background()
		cfg := autoConfig(e, longIndexPrefix)
		table := longIndexPrefix + "_widgets"
		a, b := longIndexNames(e)
		gen1 := longIndexed(e, 1, "name")
		script, err := migrate.Install(gen1)
		if err != nil {
			t.Fatal(err)
		}
		if err := migrate.ExecuteDB(ctx, db, script); err != nil {
			t.Fatalf("the earlier release's install: %v", err)
		}
		if _, err := db.Exec("INSERT INTO " + e.d.QuoteIdent(table) + " (id, name, color) VALUES (1, 'bolt', 'red'), (2, 'nut', 'red'), (3, 'gear', NULL)"); err != nil {
			t.Fatal(err)
		}
		rowsIntact := func(t *testing.T) {
			t.Helper()
			var n int
			if err := db.QueryRow("SELECT count(*) FROM " + e.d.QuoteIdent(table) + " WHERE name IN ('bolt', 'nut', 'gear')").Scan(&n); err != nil || n != 3 {
				t.Errorf("the table holds %d of its 3 rows (%v)", n, err)
			}
		}
		want := func(t *testing.T, ixs ...string) {
			t.Helper()
			slices.Sort(ixs)
			if got := tableIndexes(t, e, db, table); !slices.Equal(got, ixs) {
				t.Errorf("the table's indexes are\n%v\nwant\n%v", got, ixs)
			}
		}
		want(t, a+"(name)", b+"(color)")

		res, err := migrate.Auto(ctx, db, cfg, gen1)
		if err != nil {
			t.Fatalf("adopting a table with %d-long index names: %v", longIndexLimit(e), err)
		}
		if len(res.Applied) != 0 {
			t.Errorf("adoption applied %v, want nothing", appliedKinds(res))
		}
		if text := planText(t, db, cfg, gen1); text != "nothing to apply\n" {
			t.Errorf("the plan after adoption:\n%s", text)
		}

		gen2 := longIndexed(e, 2, "name", "color")
		res, err = migrate.Auto(ctx, db, cfg, gen2)
		replaced := []string{`replace index table "` + table + `" index "` + a + `"`}
		if got := appliedKinds(res); err != nil || !slices.Equal(got, replaced) {
			t.Fatalf("changing index a: applied %v, %v; want %v", got, err, replaced)
		}
		want(t, a+"(name,color)", b+"(color)")
		rowsIntact(t)
		if text := planText(t, db, cfg, gen2); text != "nothing to apply\n" {
			t.Errorf("the plan after the change:\n%s", text)
		}

		if e.name == render.DialectSQLite {
			return // SQLite drops and builds an index again under its own name; it has no temporary one
		}
		ta, tb := cutTemporaryName(a, longIndexLimit(e)), cutTemporaryName(b, longIndexLimit(e))
		if ta == tb || len(ta) != longIndexLimit(e) {
			t.Fatalf("the cut temporary names %q and %q are one name or not %d long", ta, tb, longIndexLimit(e))
		}
		// A replace an earlier run left half done: the new index built under
		// its cut temporary name beside the old.
		if _, err := db.Exec("CREATE INDEX " + e.d.QuoteIdent(ta) + " ON " + e.d.QuoteIdent(table) + " (name)"); err != nil {
			t.Fatal(err)
		}
		want(t, a+"(name,color)", b+"(color)", ta+"(name)")
		gen3 := longIndexed(e, 3, "name")
		res, err = migrate.Auto(ctx, db, cfg, gen3)
		if got := appliedKinds(res); err != nil || !slices.Equal(got, replaced) {
			t.Fatalf("changing index a back, a leftover beside it: applied %v, %v; want %v", got, err, replaced)
		}
		want(t, a+"(name)", b+"(color)")
		rowsIntact(t)
		if text := planText(t, db, cfg, gen3); text != "nothing to apply\n" {
			t.Errorf("the plan after the leftover was finished:\n%s", text)
		}
	})
}
