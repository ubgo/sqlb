package enginetest

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// What a Postgres index is beside its keys, its method, its INCLUDE columns
// and its operator classes, is changed under its own name as its columns are
// (issue #33).

// indexFacts are the indexes of these tests on prefix_widgets, each named
// prefix_ix, by what they say beside their key.
func indexFacts(prefix string) map[string]*pg.CreateIndexReady {
	w := widgetsT(prefix)
	name, size := sqlb.Col[string](w, "name"), sqlb.Col[string](w, "size")
	on := func(k pg.IndexElement) *pg.CreateIndexReady {
		return pg.CreateIndex(pg.Index{Name: prefix + "_ix"}, w).On(k)
	}
	pattern := pg.IndexKey(name).Opclass(pg.NewOpClass[string]("text_pattern_ops"))
	return map[string]*pg.CreateIndexReady{
		"plain":                 on(pg.IndexKey(name)),
		"include":               on(pg.IndexKey(name)).Include(size),
		"hash":                  on(pg.IndexKey(name)).Using(pg.Hash),
		"btree by name":         on(pg.IndexKey(name)).Using(pg.BTree),
		"class":                 on(pattern),
		"default class by name": on(pg.IndexKey(name).Opclass(pg.NewOpClass[string]("text_ops"))),
		"unique and include":    on(pg.IndexKey(name)).Unique().Include(size),
		"all":                   on(pattern.Desc().NullsLast().Collate("C")).Include(size).Where(sqlb.NotEq(size, "none")),
		"expression":            on(pg.IndexExpr(sqlb.Lower(name))).Include(size),
	}
}

// factsAt is the widgets owner at gen with ix.
func factsAt(e autoEngine, prefix string, gen int, ix *pg.CreateIndexReady) []migrate.Contribution {
	size := ddl.Column(sqlb.Col[string](widgetsT(prefix), "size")).Nullable()
	return []migrate.Contribution{{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{widgetsWith(e, prefix, size, ix)}}}
}

// TestKeys_IndexFactsChange_Postgres takes an index through a release that
// changes one fact of it, each way, by Auto and by files, and requires the
// database's index to be the one a database made at that release has.
func TestKeys_IndexFactsChange_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	openEnv(t, "pgx", "SQLB_PG_DSN")
	for _, c := range []struct{ from, to, def string }{
		{"plain", "include", `USING btree (name) INCLUDE (size)`},
		{"include", "plain", `USING btree (name)`},
		{"plain", "hash", `USING hash (name)`},
		{"hash", "btree by name", `USING btree (name)`},
		{"plain", "class", `USING btree (name text_pattern_ops)`},
		{"class", "default class by name", `USING btree (name)`},
		{"plain", "unique and include", `USING btree (name) INCLUDE (size)`},
		{"class", "all", `USING btree (name COLLATE "C" text_pattern_ops DESC NULLS LAST) INCLUDE (size) WHERE (size <> 'none'::text)`},
		{"hash", "expression", `USING btree (lower(name)) INCLUDE (size)`},
	} {
		t.Run(c.from+" to "+c.to, func(t *testing.T) {
			ixs := indexFacts("kif")
			cfg := releasesConfig{fill: "INSERT INTO kif_widgets (id, name, size) VALUES (1, 'bolt', 'm')"}
			db := takeReleases(t, e, "kif", cfg, factsAt(e, "kif", 1, ixs[c.from]), factsAt(e, "kif", 2, ixs[c.to]))
			if def := indexDef(t, db, "kif_ix"); !strings.HasSuffix(def, c.def) {
				t.Errorf("the index is %s, want %s", def, c.def)
			}
		})
	}
}

// factLines are the lines of a state and of a file's operations that
// contrib/migrate up to v0.1.41 did not write.
var factLines = regexp.MustCompile(`(?m)^.* index "[^"]*" (?:method|include|operator_classes) .*\n`)

// TestKeys_IndexFactsAtRest_Postgres starts a release on the database, and on
// the files, an earlier release of contrib/migrate made for it, whose recorded
// states say nothing of an index's facts: the index stays as it is. A release that then
// changes the index replaces it, and so does one whose change that earlier
// release passed over.
func TestKeys_IndexFactsAtRest_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	for what, ix := range indexFacts("kir") {
		t.Run(what, func(t *testing.T) {
			ctx := t.Context()
			db := freshAutoDB(t, e, "kir")
			cfg := autoConfig(e, "kir")
			one := factsAt(e, "kir", 1, ix)
			if _, err := migrate.Auto(ctx, db, cfg, one...); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `UPDATE kir_ledger SET state = regexp_replace(state, '[^\n]* index "[^"]*" (method|include|operator_classes) [^\n]*\n', '', 'g') WHERE state IS NOT NULL`)
			oid := func() (n int64) {
				if err := db.QueryRow("SELECT 'kir_ix'::regclass::oid::bigint").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			was := oid()
			if err := migrate.Check(ctx, db, cfg, one...); err != nil {
				t.Errorf("the database reads as behind: %v", err)
			}
			for range 2 {
				if res, err := migrate.Auto(ctx, db, cfg, one...); err != nil || len(res.Applied) != 0 {
					t.Fatalf("Auto again: %v\n%s", err, res.Applied.Text())
				}
			}
			if oid() != was {
				t.Error("the index was built again")
			}

			dir := migrate.Directory{Engine: migrate.Engine(e.name)}
			f := diffRelease(t, cfg, dir, 0, one)
			for i := range f.Ops {
				f.Ops[i].State = factLines.ReplaceAllString(f.Ops[i].State, "")
			}
			dir.Files = []migrate.File{f}
			for _, op := range diffRelease(t, cfg, dir, 1, one).Ops {
				if op.Row != migrate.RowState {
					t.Errorf("Diff wrote %s %s %s", op.Row, op.Object, op.Detail)
				}
			}
			// What the earlier release passed over: the files hold the
			// index as it was, under a state of generation 2.
			late := f
			late.Version, late.Ops = "20260101000001", nil
			for _, op := range f.Ops {
				if op.Row == migrate.RowState {
					op.Generation = 2
					late.Ops = append(late.Ops, op)
				}
			}
			dir.Files = append(dir.Files, late)
			next := "include"
			if what == next {
				next = "class"
			}
			replaced := opsText(diffRelease(t, cfg, dir, 2, factsAt(e, "kir", 2, indexFacts("kir")[next])))
			if !strings.Contains(replaced, "index") {
				t.Errorf("Diff passes over the change to %s:%s", next, replaced)
			}
			if _, err := migrate.Auto(ctx, db, cfg, factsAt(e, "kir", 1, indexFacts("kir")[next])...); err != nil {
				t.Fatal(err)
			}
			if oid() == was {
				t.Errorf("Auto passes over the change to %s", next)
			}
		})
	}
}

// TestKeys_IndexFactsOfAConstraint_Postgres: a UNIQUE constraint's index is at
// rest with its INCLUDE columns, and a change of them is refused, as one of its
// columns is, with what to do.
func TestKeys_IndexFactsOfAConstraint_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	openEnv(t, "pgx", "SQLB_PG_DSN")
	w := widgetsT("kic")
	id, name, size := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"), sqlb.Col[string](w, "size")
	at := func(gen int, key pg.UniqueClause) []migrate.Contribution {
		ct := pg.CreateTable(w).Column(ddl.Column(id), ddl.Column(name), ddl.Column(size)).Clause(pg.PrimaryKey(id), key)
		return []migrate.Contribution{{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{ct}}}
	}
	plain := pg.Unique(pg.TableConstraint{Table: w, Name: "kic_ix"}, name)
	takeReleases(t, e, "kic", releasesConfig{}, at(1, plain), at(2, plain))
	takeReleases(t, e, "kic", releasesConfig{}, at(1, plain.Include(size)), at(2, plain.Include(size)))
	refuseRelease(t, e, "kic", releasesConfig{}, at(1, plain), at(2, plain.Include(size)), "included columns: live (), declared (size)", "RetireConstraint")
}

// TestKeys_IncludedColumnRenamed_Postgres renames a column an index includes:
// the index goes with it, and is not built again.
func TestKeys_IncludedColumnRenamed_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	openEnv(t, "pgx", "SQLB_PG_DSN")
	w := widgetsT("kin")
	at := func(gen int, included string) []migrate.Contribution {
		c := sqlb.Col[string](w, included)
		ix := pg.CreateIndex(pg.Index{Name: "kin_ix"}, w).OnColumns(sqlb.Col[string](w, "name")).Include(c)
		return []migrate.Contribution{{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{widgetsWith(e, "kin", ddl.Column(c).Nullable(), ix)}}}
	}
	two := at(2, "length")
	two[0].Renames = []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](w, "length"), "size")}
	db := takeReleases(t, e, "kin", releasesConfig{}, at(1, "size"), two)
	var replaced int
	if err := db.QueryRow("SELECT count(*) FROM kin_ledger WHERE detail LIKE '%replace index%'").Scan(&replaced); err != nil || replaced != 0 {
		t.Errorf("the index was replaced %d times (%v)", replaced, err)
	}
}
