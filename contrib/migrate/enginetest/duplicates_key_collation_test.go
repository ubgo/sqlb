package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A unique index is checked for duplicate keys before it is built, so a
// run that cannot build it is refused naming the rows, rather than by the
// engine halfway through, which on Postgres leaves a concurrent build's
// invalid index behind. The check must compare each key as the index will:
// under the collation the key states of its own (Postgres
// pg.IndexKey(...).Collate, SQLite's index key or UNIQUE part COLLATE), not
// its column's. Until 2026-12-12 it grouped every key under its column's
// collation, so a key that makes more values equal than its column ('a' and
// 'A' under a case-insensitive key) passed the check and failed the build,
// and a key that makes fewer equal than its column was refused although the
// engine builds it. MySQL index keys take no collation of their own
// (CREATE INDEX ... (c COLLATE x) is error 1064; a functional key part is
// an engine index the planner does not build), so it has no case here.

// dupShape is what dupTags declares.
type dupShape struct {
	// labelColl and codeColl are the label and code columns' collations,
	// none for "".
	labelColl, codeColl string
	// key is the collation label's key part states of its own, none for
	// ""; on Postgres a name with a dot is a schema-qualified collation
	// (pg.IndexKeyElem.Collation).
	key string
	// index declares the unique index prefix_tags_label: on (label, tenant),
	// or on (code, label) when byCode.
	index, byCode bool
	// constraint makes it a SQLite UNIQUE table constraint; concurrent
	// builds it CONCURRENTLY on Postgres.
	constraint, concurrent bool
}

// dupTags is acme/tags at gen under prefix on e: prefix_tags (id, tenant,
// code, label) shaped by s.
func dupTags(e autoEngine, prefix string, gen int, s dupShape) migrate.Contribution {
	tags := sqlb.Table{Name: prefix + "_tags"}
	id, tenant := sqlb.Col[int64](tags, "id"), sqlb.Col[int64](tags, "tenant")
	code, label := sqlb.Col[string](tags, "code"), sqlb.Col[string](tags, "label")
	columns := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(tenant), ddl.Column(code), ddl.Column(label)}
	ixName := prefix + "_tags_label"
	var table migrate.Table
	if e.name == render.DialectPostgres {
		clauses := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(id)}
		if s.labelColl != "" {
			clauses = append(clauses, pg.ColumnCollate(label, s.labelColl))
		}
		if s.codeColl != "" {
			clauses = append(clauses, pg.ColumnCollate(code, s.codeColl))
		}
		ct := pg.CreateTable(tags).Columns(columns).Clause(clauses...)
		if s.index {
			key := pg.IndexKey(label)
			if schemaName, name, ok := strings.Cut(s.key, "."); ok {
				key = key.Collation(pg.Collation{Schema: schemaName, Name: name})
			} else if s.key != "" {
				key = key.Collate(s.key)
			}
			ix := pg.CreateIndex(pg.Index{Name: ixName}, tags).Unique()
			if s.concurrent {
				ix = ix.Concurrently()
			}
			if s.byCode {
				ct = ct.Index(ix.On(pg.IndexKey(code), key))
			} else {
				ct = ct.Index(ix.On(key, pg.IndexKey(tenant)))
			}
		}
		table = ct
	} else {
		named := map[string]sqliteddl.Collation{"BINARY": sqliteddl.Binary, "NOCASE": sqliteddl.NoCase, "RTRIM": sqliteddl.RTrim}
		clauses := []ddl.TableClause[sqliteddl.Dialect]{sqliteddl.PrimaryKey(id)}
		if s.labelColl != "" {
			clauses = append(clauses, sqliteddl.ColumnCollate(label, named[s.labelColl]))
		}
		if s.codeColl != "" {
			clauses = append(clauses, sqliteddl.ColumnCollate(code, named[s.codeColl]))
		}
		switch {
		case s.index && s.constraint:
			key := sqliteddl.Key(label)
			if s.key != "" {
				key = key.Collate(named[s.key])
			}
			first, second := key, sqliteddl.Key(tenant)
			if s.byCode {
				first, second = sqliteddl.Key(code), key
			}
			clauses = append(clauses, sqliteddl.UniqueOn(first, second).Named(sqliteddl.TableConstraint{Table: tags, Name: ixName}))
			table = sqliteddl.CreateTable(tags).Columns(columns).Clause(clauses...)
		case s.index:
			key := sqliteddl.IndexKey(label)
			if s.key != "" {
				key = key.Collate(named[s.key])
			}
			ix := sqliteddl.CreateIndex(sqliteddl.Index{Name: ixName}, tags).Unique().On(key, sqliteddl.IndexKey(tenant))
			if s.byCode {
				ix = sqliteddl.CreateIndex(sqliteddl.Index{Name: ixName}, tags).Unique().On(sqliteddl.IndexKey(code), key)
			}
			table = sqliteddl.CreateTable(tags).Columns(columns).Clause(clauses...).Index(ix)
		default:
			table = sqliteddl.CreateTable(tags).Columns(columns).Clause(clauses...)
		}
	}
	return migrate.Contribution{Owner: "acme/tags", Generation: gen, Tables: []migrate.Table{table}}
}

// dupDB is a database for the duplicate-check cases on e under prefix, with
// the Postgres collations they use: prefix_ci, a nondeterministic
// case-insensitive ICU collation, and the same in the schema prefix_colls as
// ci; prefix_tags and every collation are dropped before and after.
func dupDB(t *testing.T, e autoEngine, prefix string) *sql.DB {
	t.Helper()
	if e.name == render.DialectSQLite {
		return sqliteDBs["memory"](t)
	}
	db := freshAutoDB(t, e, prefix)
	drop := func() {
		_, _ = db.Exec("DROP TABLE IF EXISTS " + prefix + "_tags")
		_, _ = db.Exec("DROP SCHEMA IF EXISTS " + prefix + "_colls CASCADE")
		_, _ = db.Exec("DROP COLLATION IF EXISTS " + prefix + "_ci")
	}
	drop()
	t.Cleanup(drop)
	mustExec(t, db, "CREATE COLLATION "+prefix+"_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)")
	mustExec(t, db, "CREATE SCHEMA "+prefix+"_colls")
	mustExec(t, db, "CREATE COLLATION "+prefix+"_colls.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)")
	return db
}

// dupRun applies from, then the rows, then to, in Auto or in versioned
// mode, and returns the error of the run that applies to.
func dupRun(t *testing.T, e autoEngine, db *sql.DB, prefix string, versioned bool, from, to migrate.Contribution, rows string) error {
	t.Helper()
	ctx := context.Background()
	cfg := autoConfig(e, prefix)
	// A concurrent build runs on Config.Direct; the test's connection has
	// no pooler in front of it.
	cfg.Direct = db
	if !versioned {
		if _, err := migrate.Auto(ctx, db, cfg, from); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, rows)
		_, err := migrate.Auto(ctx, db, cfg, to)
		return err
	}
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	dir := migrate.Directory{Engine: migrate.Engine(e.name)}
	for i, c := range []migrate.Contribution{from, to} {
		f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "tags", Now: at.Add(time.Duration(i) * time.Hour)}, c)
		if err != nil {
			t.Fatalf("Diff at generation %d: %v", c.Generation, err)
		}
		dir.Files = append(slices.Clone(dir.Files), f)
	}
	if _, err := migrate.Up(ctx, db, cfg, migrate.Directory{Engine: dir.Engine, Files: dir.Files[:1]}, migrate.UpOptions{}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, rows)
	_, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{})
	return err
}

// indexCount is how many indexes named name the database has.
func indexCount(t *testing.T, e autoEngine, db *sql.DB, name string) string {
	t.Helper()
	if e.name == render.DialectPostgres {
		return scalarOf(t, db, "SELECT count(*) FROM pg_class WHERE relkind = 'i' AND relname = '"+name+"'")
	}
	return scalarOf(t, db, "SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = '"+name+"'")
}

// TestCheckDuplicates_ComparesAKeyUnderItsOwnCollation adds a unique index
// over rows ('a', 1) and ('A', 1), on Postgres and SQLite, in Auto and in
// versioned mode:
//
//   - a key whose own collation ignores case, over a column that does not
//     (Postgres: a nondeterministic ICU collation, named bare and qualified,
//     built CONCURRENTLY; SQLite: NOCASE, as an index and as a UNIQUE
//     constraint the table is rebuilt for): refused by the check with
//     ErrDuplicateKeys naming both rows, and no index, valid or invalid, is
//     left behind;
//   - a key whose own collation tells case apart, over a column that does
//     not: built, where the check once refused it.
func TestCheckDuplicates_ComparesAKeyUnderItsOwnCollation(t *testing.T) {
	type dupCase struct {
		engine, name string
		s            dupShape
		refused      bool
	}
	cases := []dupCase{
		{render.DialectPostgres, "case-insensitive key", dupShape{key: "dk_ci", concurrent: true}, true},
		{render.DialectPostgres, "case-insensitive key, qualified", dupShape{key: "dk_colls.ci"}, true},
		{render.DialectPostgres, "case-sensitive key on a case-insensitive column", dupShape{labelColl: "dk_ci", key: "C", concurrent: true}, false},
		{render.DialectSQLite, "case-insensitive key", dupShape{key: "NOCASE"}, true},
		{render.DialectSQLite, "case-insensitive key, constraint", dupShape{key: "NOCASE", constraint: true}, true},
		{render.DialectSQLite, "case-sensitive key on a case-insensitive column", dupShape{labelColl: "NOCASE", key: "BINARY"}, false},
		{render.DialectSQLite, "case-sensitive key on a case-insensitive column, constraint", dupShape{labelColl: "NOCASE", key: "BINARY", constraint: true}, false},
	}
	for _, c := range cases {
		for _, versioned := range []bool{false, true} {
			t.Run(c.engine+"/"+c.name+"/"+map[bool]string{false: "auto", true: "versioned"}[versioned], func(t *testing.T) {
				e := autoEngines()[c.engine]
				db := dupDB(t, e, "dk")
				before := c.s
				before.key, before.index, before.concurrent = "", false, false
				after := c.s
				after.index = true
				err := dupRun(t, e, db, "dk", versioned, dupTags(e, "dk", 1, before), dupTags(e, "dk", 2, after),
					"INSERT INTO dk_tags (id, tenant, code, label) VALUES (1, 1, 'x', 'a'), (2, 1, 'y', 'A')")
				if !c.refused {
					if err != nil {
						t.Fatalf("a key whose own collation holds 'a' and 'A' apart: %v, want the index built", err)
					}
					if got := indexCount(t, e, db, "dk_tags_label"); got != "1" && !c.s.constraint {
						t.Fatalf("%s indexes dk_tags_label, want 1", got)
					}
					if _, err := db.Exec("INSERT INTO dk_tags (id, tenant, code, label) VALUES (3, 1, 'z', 'a')"); err == nil {
						t.Fatal("the index accepted a second 'a' of tenant 1")
					}
					return
				}
				if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), `"a", "1"`) || !strings.Contains(err.Error(), `"A", "1"`) {
					t.Fatalf("a key whose own collation makes 'a' and 'A' one: %v, want ErrDuplicateKeys naming both rows", err)
				}
				if !strings.Contains(err.Error(), "label COLLATE "+c.s.key) {
					t.Fatalf("the refusal does not name the key's collation: %v", err)
				}
				if got := indexCount(t, e, db, "dk_tags_label"); got != "0" {
					t.Fatalf("after the refusal %s indexes dk_tags_label are left, want none", got)
				}
			})
		}
	}
}

// TestCheckCollationDuplicates_ComparesTheOtherKeysUnderTheirOwnCollation
// changes code's collation to a case-insensitive one under a unique key on
// (code, label) whose label part ignores case of its own, over rows
// ('x', 'B') and ('X', 'b'), on Postgres and SQLite, in Auto and in
// versioned mode. The key holds them apart only by code's case, so the
// change makes them one key: the collation change's duplicate check must
// compare label under its key collation too and refuse naming both rows,
// where it once compared it under the column's and let the engine fail the
// change.
func TestCheckCollationDuplicates_ComparesTheOtherKeysUnderTheirOwnCollation(t *testing.T) {
	type collCase struct {
		engine, name string
		key, to      string
		constraint   bool
	}
	cases := []collCase{
		{engine: render.DialectPostgres, name: "index", key: "dc_ci", to: "dc_ci"},
		{engine: render.DialectSQLite, name: "index", key: "NOCASE", to: "NOCASE"},
		{engine: render.DialectSQLite, name: "constraint", key: "NOCASE", to: "NOCASE", constraint: true},
	}
	for _, c := range cases {
		for _, versioned := range []bool{false, true} {
			t.Run(c.engine+"/"+c.name+"/"+map[bool]string{false: "auto", true: "versioned"}[versioned], func(t *testing.T) {
				e := autoEngines()[c.engine]
				db := dupDB(t, e, "dc")
				s := dupShape{key: c.key, index: true, byCode: true, constraint: c.constraint}
				changed := s
				changed.codeColl = c.to
				err := dupRun(t, e, db, "dc", versioned, dupTags(e, "dc", 1, s), dupTags(e, "dc", 2, changed),
					"INSERT INTO dc_tags (id, tenant, code, label) VALUES (1, 1, 'x', 'B'), (2, 1, 'X', 'b')")
				if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), "makes one key") {
					t.Fatalf("a collation change that makes two keys one through another key's collation: %v, want ErrDuplicateKeys from the check", err)
				}
				for _, v := range []string{`"x"`, `"X"`, `"b"`, `"B"`} {
					if !strings.Contains(err.Error(), v) {
						t.Fatalf("the refusal does not name %s: %v", v, err)
					}
				}
				if got := scalarOf(t, db, "SELECT count(*) FROM dc_tags WHERE code = 'x'"); got != "1" {
					t.Fatalf("after the refusal code = 'x' matches %s rows, want 1 (the column kept its collation)", got)
				}
			})
		}
	}
}
