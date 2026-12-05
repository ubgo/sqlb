package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// The engine cases of the index changes, on Postgres, the one engine that
// makes them in phase 1. Each runs through Auto on prefix_widgets holding
// three rows (two share a colour), reads each index back from pg_index with
// SQL of its own, pinned by the index's name, checks the rows are intact and
// requires an empty plan afterwards.

// indexed is acme/widgets at generation gen on Postgres: prefix_widgets with
// an id, a name and a nullable colour, carrying the given indexes.
func indexed(prefix string, gen int, ixs ...ddl.CarriedIndex[pg.Dialect]) migrate.Contribution {
	w := widgetsT(prefix)
	id, name, color := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"), sqlb.Col[*string](w, "color")
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{
		pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(color)).Clause(pg.PrimaryKey(id)).Index(ixs...),
	}}
}

// The columns of prefix_widgets an index names.
func nameCol(prefix string) sqlb.Expr[string]   { return sqlb.Col[string](widgetsT(prefix), "name") }
func colorCol(prefix string) sqlb.Expr[*string] { return sqlb.Col[*string](widgetsT(prefix), "color") }

// index starts the index prefix_<name> on prefix_widgets.
func index(prefix, name string) *pg.CreateIndexQuery {
	return pg.CreateIndex(pg.Index{Name: prefix + "_" + name}, widgetsT(prefix))
}

// indexedStart creates prefix_widgets with no index but its key through Auto
// and gives it three rows, two of them red.
func indexedStart(t *testing.T, db *sql.DB, cfg migrate.Config, prefix string) {
	t.Helper()
	if _, err := migrate.Auto(t.Context(), db, cfg, indexed(prefix, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO " + prefix + "_widgets (id, name, color) VALUES (1, 'bolt', 'red'), (2, 'nut', 'red'), (3, 'gear', NULL)"); err != nil {
		t.Fatal(err)
	}
}

// indexedIntact fails unless prefix_widgets still holds the three rows
// indexedStart wrote, with the colours given, NULL written as -.
func indexedIntact(t *testing.T, db *sql.DB, prefix string, want string) {
	t.Helper()
	rows, err := db.Query("SELECT id, name, coalesce(color, '-') FROM " + prefix + "_widgets ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var id int64
		var name, color string
		if err := rows.Scan(&id, &name, &color); err != nil {
			t.Fatal(err)
		}
		got = append(got, name+" "+color)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if g := strings.Join(got, ", "); g != want {
		t.Errorf("prefix_widgets holds %q, want %q", g, want)
	}
}

// indexDef is the index named name in the current schema as pg_index and
// pg_get_indexdef describe it, read with SQL of the test's own and pinned by
// the name: "valid " or "INVALID " then the definition with the schema left
// out, or "absent".
func indexDef(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var valid bool
	var def string
	err := db.QueryRow(`SELECT i.indisvalid, replace(pg_get_indexdef(i.indexrelid), quote_ident(current_schema()) || '.', '')
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND n.nspname = current_schema()`, name).Scan(&valid, &def)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "absent"
	case err != nil:
		t.Fatal(err)
	}
	if !valid {
		return "INVALID " + def
	}
	return "valid " + def
}

// appliedKinds is each applied change as "kind object".
func appliedKinds(res migrate.Result) []string {
	var out []string
	for _, c := range res.Applied {
		out = append(out, c.Kind.String()+" "+c.Object)
	}
	return out
}

// TestChangeAddIndex_Postgres adds a plain, a partial, a unique and an
// engine index to a table holding rows, refuses a unique index the rows
// would break with one of the duplicated keys, refuses an index built
// CONCURRENTLY with IF NOT EXISTS before anything runs, and builds a
// concurrent index on Config.Direct, refusing it in the plan without one.
func TestChangeAddIndex_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xa")
	ctx := context.Background()
	cfg := autoConfig(e, "xa")
	indexedStart(t, db, cfg, "xa")

	byColor := index("xa", "by_color").OnColumns(colorCol("xa"))
	named := index("xa", "named").OnColumns(nameCol("xa")).Where(sqlb.IsNotNull(colorCol("xa")))
	nameKey := index("xa", "name_key").Unique().OnColumns(nameCol("xa"))
	lower := index("xa", "lower_name").On(pg.IndexExpr(sqlb.Lower(nameCol("xa"))))
	gen2 := indexed("xa", 2, byColor, named, nameKey, lower)
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	want := []string{
		`add index table "xa_widgets" engine_index "xa_lower_name"`,
		`add index table "xa_widgets" index "xa_by_color"`,
		`add index table "xa_widgets" index "xa_name_key"`,
		`add index table "xa_widgets" index "xa_named"`,
	}
	if got := appliedKinds(res); err != nil || !slices.Equal(got, want) {
		t.Fatalf("applied %v, %v; want %v", got, err, want)
	}
	for name, def := range map[string]string{
		"xa_by_color":   "valid CREATE INDEX xa_by_color ON xa_widgets USING btree (color)",
		"xa_named":      "valid CREATE INDEX xa_named ON xa_widgets USING btree (name) WHERE (color IS NOT NULL)",
		"xa_name_key":   "valid CREATE UNIQUE INDEX xa_name_key ON xa_widgets USING btree (name)",
		"xa_lower_name": "valid CREATE INDEX xa_lower_name ON xa_widgets USING btree (lower(name))",
	} {
		if got := indexDef(t, db, name); got != def {
			t.Errorf("%s is %q, want %q", name, got, def)
		}
	}
	rows := ledgerRows(t, e, db, "xa")
	if !slices.ContainsFunc(rows, func(r string) bool {
		return strings.HasSuffix(r, ` change 2 breaking table "xa_widgets" index "xa_name_key": add index, unique: the database does not have it`)
	}) {
		t.Errorf("the unique index is not recorded as breaking:\n  %s", strings.Join(rows, "\n  "))
	}
	indexedIntact(t, db, "xa", "bolt red, nut red, gear -")
	if text := planText(t, db, cfg, gen2); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
	// An engine index is matched by name and validity only: another
	// expression under the same name is not a change.
	if text := planText(t, db, cfg, indexed("xa", 2, byColor, named, nameKey, index("xa", "lower_name").On(pg.IndexExpr(sqlb.Lower(sqlb.Col[string](widgetsT("xa"), "color")))))); text != "nothing to apply\n" {
		t.Errorf("a changed engine index under the same name was planned:\n%s", text)
	}

	t.Run("duplicates", func(t *testing.T) {
		before := ledgerRows(t, e, db, "xa")
		colorKey := index("xa", "color_key").Unique().OnColumns(colorCol("xa"))
		_, err := migrate.Auto(ctx, db, cfg, indexed("xa", 3, byColor, named, nameKey, lower, colorKey))
		if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), `2 rows hold (color) = ("red")`) {
			t.Fatalf("a unique index over two red rows: %v; want ErrDuplicateKeys naming the key", err)
		}
		if got := indexDef(t, db, "xa_color_key"); got != "absent" {
			t.Errorf("the refused index is %q", got)
		}
		if got := ledgerRows(t, e, db, "xa"); !slices.Equal(got, before) {
			t.Errorf("the refused change wrote rows:\n  %s", strings.Join(got, "\n  "))
		}
		// NULLs are not duplicates, and a partial index counts only its rows.
		partialKey := index("xa", "color_key").Unique().OnColumns(colorCol("xa")).Where(sqlb.NotEq(nameCol("xa"), "nut"))
		res, err := migrate.Auto(ctx, db, cfg, indexed("xa", 3, byColor, named, nameKey, lower, partialKey))
		if err != nil || len(res.Applied) != 1 {
			t.Fatalf("a unique index the rows fit: applied\n%s%v", res.Applied.Text(), err)
		}
		if got := indexDef(t, db, "xa_color_key"); got != "valid CREATE UNIQUE INDEX xa_color_key ON xa_widgets USING btree (color) WHERE (name <> 'nut'::text)" {
			t.Errorf("xa_color_key is %q", got)
		}
		indexedIntact(t, db, "xa", "bolt red, nut red, gear -")
	})

	t.Run("concurrently", func(t *testing.T) {
		before := ledgerRows(t, e, db, "xa")
		both := index("xa", "both").Concurrently().IfNotExists().OnColumns(nameCol("xa"), colorCol("xa"))
		if _, err := migrate.Auto(ctx, db, cfg, indexed("xa", 4, both)); err == nil || !strings.Contains(err.Error(), "CONCURRENTLY with IF NOT EXISTS") {
			t.Fatalf("an index built CONCURRENTLY with IF NOT EXISTS: %v; want it refused", err)
		}
		concurrent := index("xa", "concurrent").Concurrently().OnColumns(nameCol("xa"), colorCol("xa"))
		gen4 := indexed("xa", 4, byColor, named, nameKey, lower, concurrent)
		_, err := migrate.Auto(ctx, db, cfg, gen4)
		if !errors.Is(err, migrate.ErrRefused) || !errors.Is(err, migrate.ErrPoolerNeedsDirect) {
			t.Fatalf("a concurrent build without Config.Direct: %v; want it refused in the plan", err)
		}
		for _, name := range []string{"xa_both", "xa_concurrent"} {
			if got := indexDef(t, db, name); got != "absent" {
				t.Errorf("the refused %s is %q", name, got)
			}
		}
		if got := ledgerRows(t, e, db, "xa"); !slices.Equal(got, before) {
			t.Errorf("the refused runs wrote rows:\n  %s", strings.Join(got, "\n  "))
		}
		direct := cfg
		direct.Direct = db
		res, err := migrate.Auto(ctx, db, direct, gen4)
		if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`add index table "xa_widgets" index "xa_concurrent"`}) {
			t.Fatalf("a concurrent build on Direct: applied %v, %v", got, err)
		}
		if got := indexDef(t, db, "xa_concurrent"); got != "valid CREATE INDEX xa_concurrent ON xa_widgets USING btree (name, color)" {
			t.Errorf("xa_concurrent is %q", got)
		}
		indexedIntact(t, db, "xa", "bolt red, nut red, gear -")
		if text := planText(t, db, direct, gen4); text != "nothing to apply\n" {
			t.Errorf("the plan afterwards:\n%s", text)
		}
	})
}

// TestChangeAddIndex_Postgres_BehindATransactionPooler adds a column and a
// concurrent index through PgBouncer in transaction mode: without
// Config.Direct the plan is refused and nothing of it runs, not even the
// column planned before the index; with Direct both are applied and no
// advisory lock is left held.
func TestChangeAddIndex_Postgres_BehindATransactionPooler(t *testing.T) {
	p := startPooler(t)
	ctx := context.Background()
	e := autoEngines()[render.DialectPostgres]
	direct, pooled := openPG(t, p.direct), openPG(t, p.pooled)
	cfg := autoConfig(e, "xp")
	indexedStart(t, pooled, cfg, "xp")
	rows := ledgerRows(t, e, direct, "xp")

	w := widgetsT("xp")
	id, name, color, size := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"), sqlb.Col[*string](w, "color"), sqlb.Col[*int64](w, "size")
	gen2 := migrate.Contribution{Owner: "acme/widgets", Generation: 2, Tables: []migrate.Table{
		pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(color), ddl.Column(size)).Clause(pg.PrimaryKey(id)).
			Index(index("xp", "by_size").Concurrently().OnColumns(size)),
	}}
	_, err := migrate.Auto(ctx, pooled, cfg, gen2)
	if !errors.Is(err, migrate.ErrRefused) || !errors.Is(err, migrate.ErrPoolerNeedsDirect) || !strings.Contains(err.Error(), "Config.Direct") {
		t.Fatalf("a concurrent build through the pooler without Direct: %v; want it refused in the plan", err)
	}
	if got := columnShape(t, e, direct, "xp_widgets", "size"); got != "" {
		t.Errorf("the column planned before the refused index was added: %q", got)
	}
	if got := indexDef(t, direct, "xp_by_size"); got != "absent" {
		t.Errorf("the refused index is %q", got)
	}
	if got := ledgerRows(t, e, direct, "xp"); !slices.Equal(got, rows) {
		t.Fatalf("the refused plan wrote rows:\n  %s", strings.Join(got, "\n  "))
	}
	noAdvisoryLocks(t, direct, "after a refused plan")

	cfg.Direct = direct
	res, err := migrate.Auto(ctx, pooled, cfg, gen2)
	if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`add column table "xp_widgets" column "size"`, `add index table "xp_widgets" index "xp_by_size"`}) {
		t.Fatalf("the plan on Direct: applied %v, %v", got, err)
	}
	if got := indexDef(t, direct, "xp_by_size"); got != "valid CREATE INDEX xp_by_size ON xp_widgets USING btree (size)" {
		t.Errorf("xp_by_size is %q", got)
	}
	indexedIntact(t, direct, "xp", "bolt red, nut red, gear -")
	noAdvisoryLocks(t, direct, "after the build on Direct")
	if text := planText(t, pooled, cfg, gen2); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
}

// TestChangeRebuildIndex_Postgres leaves an invalid unique index behind the
// way production does, a CREATE UNIQUE INDEX CONCURRENTLY that failed on
// duplicates, and declares it: the rebuild is refused with the duplicated key
// while the rows still hold it, the invalid index left as it was, and once
// the duplicate is gone it is dropped concurrently and built again, valid.
func TestChangeRebuildIndex_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xb")
	ctx := context.Background()
	cfg := autoConfig(e, "xb")
	cfg.Direct = db
	indexedStart(t, db, cfg, "xb")
	if _, err := db.Exec("CREATE UNIQUE INDEX CONCURRENTLY xb_color_key ON xb_widgets (color)"); err == nil {
		t.Fatal("a unique build over two red rows succeeded")
	}
	const invalid = "INVALID CREATE UNIQUE INDEX xb_color_key ON xb_widgets USING btree (color)"
	if got := indexDef(t, db, "xb_color_key"); got != invalid {
		t.Fatalf("the failed build left %q", got)
	}
	gen2 := indexed("xb", 2, index("xb", "color_key").Unique().Concurrently().OnColumns(colorCol("xb")))
	if _, err := migrate.Auto(ctx, db, cfg, gen2); !errors.Is(err, migrate.ErrDuplicateKeys) {
		t.Fatalf("a rebuild over duplicates: %v; want ErrDuplicateKeys", err)
	}
	if got := indexDef(t, db, "xb_color_key"); got != invalid {
		t.Errorf("the refused rebuild touched the invalid index: %q", got)
	}
	if _, err := db.Exec("UPDATE xb_widgets SET color = 'blue' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	res, err := migrate.Auto(ctx, db, cfg, gen2)
	if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`rebuild index table "xb_widgets" index "xb_color_key"`}) {
		t.Fatalf("the rebuild: applied %v, %v", got, err)
	}
	if got := indexDef(t, db, "xb_color_key"); got != "valid CREATE UNIQUE INDEX xb_color_key ON xb_widgets USING btree (color)" {
		t.Errorf("xb_color_key is %q", got)
	}
	indexedIntact(t, db, "xb", "bolt red, nut blue, gear -")
	if text := planText(t, db, cfg, gen2); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
}

// TestChangeReplaceIndex_Postgres changes a declared index's columns, then
// makes it a concurrent unique index, then finishes two replaces a crash
// interrupted: one that left the new index under its temporary name beside
// the old, and one that had already dropped the old.
func TestChangeReplaceIndex_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "xc")
	ctx := context.Background()
	cfg := autoConfig(e, "xc")
	cfg.Direct = db
	indexedStart(t, db, cfg, "xc")
	if _, err := migrate.Auto(ctx, db, cfg, indexed("xc", 2, index("xc", "by_name").OnColumns(nameCol("xc")))); err != nil {
		t.Fatal(err)
	}
	replace := func(t *testing.T, gen int, ix ddl.CarriedIndex[pg.Dialect], def string) {
		t.Helper()
		c := indexed("xc", gen, ix)
		res, err := migrate.Auto(ctx, db, cfg, c)
		if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`replace index table "xc_widgets" index "xc_by_name"`}) {
			t.Fatalf("applied %v, %v", got, err)
		}
		if got := indexDef(t, db, "xc_by_name"); got != def {
			t.Errorf("xc_by_name is %q, want %q", got, def)
		}
		if got := indexDef(t, db, "xc_by_name_sqlb_new"); got != "absent" {
			t.Errorf("the temporary index is left: %q", got)
		}
		indexedIntact(t, db, "xc", "bolt red, nut red, gear -")
		if text := planText(t, db, cfg, c); text != "nothing to apply\n" {
			t.Errorf("the plan afterwards:\n%s", text)
		}
	}
	t.Run("columns", func(t *testing.T) {
		replace(t, 3, index("xc", "by_name").OnColumns(nameCol("xc"), colorCol("xc")),
			"valid CREATE INDEX xc_by_name ON xc_widgets USING btree (name, color)")
	})
	t.Run("unique and concurrently", func(t *testing.T) {
		replace(t, 4, index("xc", "by_name").Unique().Concurrently().OnColumns(nameCol("xc")),
			"valid CREATE UNIQUE INDEX xc_by_name ON xc_widgets USING btree (name)")
	})
	t.Run("interrupted before the old was dropped", func(t *testing.T) {
		if _, err := db.Exec("CREATE INDEX xc_by_name_sqlb_new ON xc_widgets (color)"); err != nil {
			t.Fatal(err)
		}
		replace(t, 5, index("xc", "by_name").Concurrently().OnColumns(colorCol("xc")),
			"valid CREATE INDEX xc_by_name ON xc_widgets USING btree (color)")
	})
	t.Run("interrupted after the old was dropped", func(t *testing.T) {
		if _, err := db.Exec("ALTER INDEX xc_by_name RENAME TO xc_by_name_sqlb_new"); err != nil {
			t.Fatal(err)
		}
		c := indexed("xc", 5, index("xc", "by_name").Concurrently().OnColumns(colorCol("xc")))
		res, err := migrate.Auto(ctx, db, cfg, c)
		if got := appliedKinds(res); err != nil || !slices.Equal(got, []string{`add index table "xc_widgets" index "xc_by_name"`}) {
			t.Fatalf("applied %v, %v; want the index built again, not refused as a copy of the leftover", got, err)
		}
		if got := indexDef(t, db, "xc_by_name"); got != "valid CREATE INDEX xc_by_name ON xc_widgets USING btree (color)" {
			t.Errorf("xc_by_name is %q", got)
		}
		if got := indexDef(t, db, "xc_by_name_sqlb_new"); got != "absent" {
			t.Errorf("the leftover is %q", got)
		}
		if text := planText(t, db, cfg, c); text != "nothing to apply\n" {
			t.Errorf("the plan afterwards:\n%s", text)
		}
	})
}
