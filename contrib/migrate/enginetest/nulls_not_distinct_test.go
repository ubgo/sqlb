package enginetest

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// A Postgres unique key declared NULLS NOT DISTINCT (Postgres 15) counts NULL
// as a value: two rows whose keys are equal with NULL in the same places
// collide, and the server refuses to build the index over them. Until
// 2026-12-12 the option was not described, so the duplicate checks left rows
// with a NULL in the key out for such a key as for any other, passed, and
// the build failed on the server (23505; a CONCURRENTLY build leaving an
// invalid index behind); the planner could not see the option either, so
// adding or removing it on a declared index planned nothing. Each case runs
// in Auto and in versioned mode.

// nnShape is what nnTags declares.
type nnShape struct {
	// index declares the unique key nn_tags_code on (code, tenant): an index,
	// or with constraint a UNIQUE constraint, built CONCURRENTLY with
	// concurrent; notDistinct makes it NULLS NOT DISTINCT.
	index, constraint, concurrent, notDistinct bool
	// byLabel declares it on (code, label) instead, label nullable.
	byLabel bool
	// codeColl is code's collation, none for "".
	codeColl string
}

// nnTags is acme/tags at gen: nn_tags (id, tenant, code, label, code and
// label nullable) shaped by s.
func nnTags(gen int, s nnShape) migrate.Contribution {
	tags := sqlb.Table{Name: "nn_tags"}
	id, tenant := sqlb.Col[int64](tags, "id"), sqlb.Col[int64](tags, "tenant")
	code, label := sqlb.Col[*string](tags, "code"), sqlb.Col[*string](tags, "label")
	columns := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(tenant), ddl.Column(code).Nullable(), ddl.Column(label).Nullable()}
	clauses := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(id)}
	if s.codeColl != "" {
		clauses = append(clauses, pg.ColumnCollate(code, s.codeColl))
	}
	var second ddl.ColumnRef = tenant
	secondKey := pg.IndexElement(pg.IndexKey(tenant))
	if s.byLabel {
		second, secondKey = label, pg.IndexKey(label)
	}
	if s.index && s.constraint {
		u := pg.Unique(pg.TableConstraint{Table: tags, Name: "nn_tags_code"}, code, second)
		if s.notDistinct {
			u = u.NullsNotDistinct()
		}
		clauses = append(clauses, u)
	}
	ct := pg.CreateTable(tags).Columns(columns).Clause(clauses...)
	if s.index && !s.constraint {
		ix := pg.CreateIndex(pg.Index{Name: "nn_tags_code"}, tags).Unique()
		if s.concurrent {
			ix = ix.Concurrently()
		}
		ready := ix.On(pg.IndexKey(code), secondKey)
		if s.notDistinct {
			ready = ready.NullsNotDistinct()
		}
		ct = ct.Index(ready)
	}
	return migrate.Contribution{Owner: "acme/tags", Generation: gen, Tables: []migrate.Table{ct}}
}

// nnRunner is a qcRunner on a database with no nn_ tables and the
// collation nn_ci, a nondeterministic case-insensitive ICU collation.
func nnRunner(t *testing.T, versioned bool) *qcRunner {
	t.Helper()
	e := autoEngines()[render.DialectPostgres]
	db := e.open(t)
	freshShopDB(t, e, db, "nn", "DROP TABLE IF EXISTS nn_tags", "DROP COLLATION IF EXISTS nn_ci")
	mustExec(t, db, "DROP TABLE IF EXISTS nn_tags")
	mustExec(t, db, "DROP COLLATION IF EXISTS nn_ci")
	mustExec(t, db, "CREATE COLLATION nn_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)")
	cfg := autoConfig(e, "nn")
	// A concurrent build runs on Config.Direct; the test's connection has no
	// pooler in front of it.
	cfg.Direct = db
	return &qcRunner{t: t, db: db, cfg: cfg, versioned: versioned, dir: migrate.Directory{Engine: migrate.Engine(e.name)}}
}

// nnIndex is nn_tags_code as the catalogue has it: "absent", or whether it
// is valid and NULLS NOT DISTINCT, "valid true/nnd true".
func nnIndex(t *testing.T, r *qcRunner) string {
	t.Helper()
	got := scalarOf(t, r.db, `SELECT coalesce((SELECT 'valid ' || i.indisvalid || '/nnd ' || i.indnullsnotdistinct FROM pg_index i JOIN pg_class x ON x.oid = i.indexrelid
		WHERE x.relname = 'nn_tags_code'), 'absent')`)
	return strings.NewReplacer("true", "t", "false", "f").Replace(got)
}

// eachMode runs fn in Auto and in versioned mode.
func eachMode(t *testing.T, fn func(t *testing.T, versioned bool)) {
	for _, versioned := range []bool{false, true} {
		t.Run(map[bool]string{false: "auto", true: "versioned"}[versioned], func(t *testing.T) { fn(t, versioned) })
	}
}

// wantNullDuplicates requires ErrDuplicateKeys from the check naming a key
// whose value is NULL, written NULL, and the other values.
func wantNullDuplicates(t *testing.T, err error, values ...string) {
	t.Helper()
	if !errors.Is(err, migrate.ErrDuplicateKeys) {
		t.Fatalf("a NULLS NOT DISTINCT key two rows hold with a NULL in it: %v, want ErrDuplicateKeys from the check", err)
	}
	for _, v := range values {
		if !strings.Contains(err.Error(), v) {
			t.Fatalf("the refusal does not name %s: %v", v, err)
		}
	}
}

// TestCheckDuplicates_NullsNotDistinctCountsNullKeys adds a unique key
// declared NULLS NOT DISTINCT on (code, tenant) over rows (NULL, 1) and
// (NULL, 1), as a plain index, a CONCURRENTLY one and a UNIQUE constraint:
// refused by the check naming the key, NULL written as NULL, and no index,
// valid or invalid, left; then, the second row moved to tenant 2, built,
// and a third (NULL, 1) refused by it. Without NULLS NOT DISTINCT the same
// rows build the index, as before.
func TestCheckDuplicates_NullsNotDistinctCountsNullKeys(t *testing.T) {
	shapes := map[string]nnShape{
		"index":            {index: true, notDistinct: true},
		"index concurrent": {index: true, notDistinct: true, concurrent: true},
		"constraint":       {index: true, notDistinct: true, constraint: true},
	}
	for _, name := range slices.Sorted(maps.Keys(shapes)) {
		t.Run(name, func(t *testing.T) {
			eachMode(t, func(t *testing.T, versioned bool) {
				r := nnRunner(t, versioned)
				if err := r.run(nnTags(1, nnShape{})); err != nil {
					t.Fatal(err)
				}
				mustExec(t, r.db, "INSERT INTO nn_tags (id, tenant, code) VALUES (1, 1, NULL), (2, 1, NULL)")
				err := r.run(nnTags(2, shapes[name]))
				wantNullDuplicates(t, err, "(code, tenant) = (NULL, \"1\")")
				if got := nnIndex(t, r); got != "absent" {
					t.Fatalf("after the refusal nn_tags_code is %s, want absent", got)
				}
				mustExec(t, r.db, "UPDATE nn_tags SET tenant = 2 WHERE id = 2")
				if err := r.run(nnTags(2, shapes[name])); err != nil {
					t.Fatalf("the key with no duplicate: %v", err)
				}
				if got := nnIndex(t, r); got != "valid t/nnd t" {
					t.Fatalf("nn_tags_code is %s, want valid and NULLS NOT DISTINCT", got)
				}
				if _, err := r.db.Exec("INSERT INTO nn_tags (id, tenant, code) VALUES (3, 1, NULL)"); err == nil {
					t.Fatal("the index accepted a second (NULL, 1)")
				}
				if err := migrate.Check(context.Background(), r.db, r.cfg, nnTags(2, shapes[name])); err != nil {
					t.Fatalf("after the build: %v", err)
				}
			})
		})
	}
	t.Run("distinct", func(t *testing.T) {
		eachMode(t, func(t *testing.T, versioned bool) {
			r := nnRunner(t, versioned)
			if err := r.run(nnTags(1, nnShape{})); err != nil {
				t.Fatal(err)
			}
			mustExec(t, r.db, "INSERT INTO nn_tags (id, tenant, code) VALUES (1, 1, NULL), (2, 1, NULL)")
			if err := r.run(nnTags(2, nnShape{index: true})); err != nil {
				t.Fatalf("a NULLS DISTINCT key over two (NULL, 1) rows: %v, want it built", err)
			}
			if got := nnIndex(t, r); got != "valid t/nnd f" {
				t.Fatalf("nn_tags_code is %s, want valid and NULLS DISTINCT", got)
			}
		})
	})
}

// TestChangeReplaceIndex_NullsNotDistinctIsADifference declares NULLS NOT
// DISTINCT on a unique index the database has without it: a replace,
// refused by its duplicate check while two (NULL, 1) rows exist and the old
// index left as it was, then made once they differ; the next run plans
// nothing, and declaring it away again replaces it back.
func TestChangeReplaceIndex_NullsNotDistinctIsADifference(t *testing.T) {
	eachMode(t, func(t *testing.T, versioned bool) {
		r := nnRunner(t, versioned)
		if err := r.run(nnTags(1, nnShape{index: true})); err != nil {
			t.Fatal(err)
		}
		mustExec(t, r.db, "INSERT INTO nn_tags (id, tenant, code) VALUES (1, 1, NULL), (2, 1, NULL)")
		err := r.run(nnTags(2, nnShape{index: true, notDistinct: true}))
		wantNullDuplicates(t, err, "(code, tenant) = (NULL, \"1\")")
		if got := nnIndex(t, r); got != "valid t/nnd f" {
			t.Fatalf("after the refusal nn_tags_code is %s, want the old one", got)
		}
		mustExec(t, r.db, "DELETE FROM nn_tags WHERE id = 2")
		if err := r.run(nnTags(2, nnShape{index: true, notDistinct: true})); err != nil {
			t.Fatalf("the replace with no duplicate: %v", err)
		}
		if got := nnIndex(t, r); got != "valid t/nnd t" {
			t.Fatalf("nn_tags_code is %s, want NULLS NOT DISTINCT", got)
		}
		if !versioned {
			plan, err := migrate.PlanDB(context.Background(), r.db, r.cfg, nnTags(2, nnShape{index: true, notDistinct: true}))
			if err != nil || len(plan) != 0 {
				t.Fatalf("the plan after the replace: %+v, %v; want none", plan, err)
			}
		}
		if err := r.run(nnTags(3, nnShape{index: true})); err != nil {
			t.Fatalf("NULLS NOT DISTINCT declared away: %v", err)
		}
		if got := nnIndex(t, r); got != "valid t/nnd f" {
			t.Fatalf("nn_tags_code is %s, want NULLS DISTINCT again", got)
		}
	})
}

// TestCheckCollationDuplicates_NullsNotDistinctCountsNullKeys changes code's
// collation to a case-insensitive one under a NULLS NOT DISTINCT unique key
// on (code, label) over rows ('x', NULL) and ('X', NULL): the change makes
// them one key, which the collation change's duplicate check must see by
// counting the NULL label, where it once left both rows out and let the
// server fail the change (23505).
func TestCheckCollationDuplicates_NullsNotDistinctCountsNullKeys(t *testing.T) {
	eachMode(t, func(t *testing.T, versioned bool) {
		r := nnRunner(t, versioned)
		s := nnShape{index: true, notDistinct: true, byLabel: true}
		if err := r.run(nnTags(1, s)); err != nil {
			t.Fatal(err)
		}
		mustExec(t, r.db, "INSERT INTO nn_tags (id, tenant, code, label) VALUES (1, 1, 'x', NULL), (2, 1, 'X', NULL)")
		changed := s
		changed.codeColl = "nn_ci"
		err := r.run(nnTags(2, changed))
		if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), "makes one key") {
			t.Fatalf("a collation change making ('x', NULL) and ('X', NULL) one NULLS NOT DISTINCT key: %v, want ErrDuplicateKeys from the check", err)
		}
		for _, v := range []string{`"x", NULL`, `"X", NULL`} {
			if !strings.Contains(err.Error(), v) {
				t.Fatalf("the refusal does not name %s: %v", v, err)
			}
		}
		if got := scalarOf(t, r.db, "SELECT count(*) FROM nn_tags WHERE code = 'x'"); got != "1" {
			t.Fatalf("after the refusal code = 'x' matches %s rows, want 1 (the column kept its collation)", got)
		}
	})
}
