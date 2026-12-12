package enginetest

import (
	"database/sql"
	"os"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/sqlite"
)

// A table whose unique index states a collation of its own on one key and
// none on another, and, on SQLite, whose primary key part states one too,
// created by each engine's builders, checked clean and then drifted: the
// index built again without its keys' collations (and on SQLite the table
// recreated without the key part's), each one FindingKeyCollation error. On
// Postgres a column of a domain declared COLLATE "C" that states none of its
// own is part of the table, and is clean: the collation is its type's.
var (
	kcTags  = expr.Table{Name: "kc_tags", Alias: "k"}
	kcID    = expr.Col[int64](kcTags, "id")
	kcLabel = expr.Col[string](kcTags, "label")
	kcSlug  = expr.Col[string](kcTags, "slug")
	kcCode  = expr.Col[string](kcTags, "code")
)

func TestCheckTables_KeyCollations_SQLite(t *testing.T) {
	db := memorySQLite(t)
	tags := sqlite.CreateTable(kcTags).Column(ddl.Column(kcID), ddl.Column(kcLabel), ddl.Column(kcSlug)).
		Clause(sqlite.PrimaryKeyOn(sqlite.Key(kcLabel).Collate(sqlite.NoCase), sqlite.Key(kcID))).
		Index(sqlite.CreateIndex(sqlite.Index{Name: "kc_tags_slug"}, kcTags).Unique().On(sqlite.IndexKey(kcSlug).Collate(sqlite.NoCase), sqlite.IndexKey(kcLabel)))
	keysCheck(t, db, render.DialectSQLite, []tableStmt{tags}, []string{
		`DROP TABLE kc_tags`,
		`CREATE TABLE kc_tags (id INTEGER NOT NULL, label TEXT NOT NULL, slug TEXT NOT NULL, PRIMARY KEY (label, id))`,
		`CREATE UNIQUE INDEX kc_tags_slug ON kc_tags (slug, label COLLATE RTRIM)`,
	}, []string{
		"error kc_tags: the DDL's primary key is (label COLLATE NOCASE), the database's is (label)",
		"error kc_tags: the DDL's unique index on (slug, label) has the keys slug COLLATE NOCASE, label, the database's slug, label COLLATE RTRIM",
	})
}

func TestCheckTables_KeyCollations_Postgres(t *testing.T) {
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run the Postgres key collation check")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		_, _ = db.Exec(`DROP TABLE IF EXISTS kc_tags`)
		_, _ = db.Exec(`DROP DOMAIN IF EXISTS kc_code`)
	}
	clean()
	t.Cleanup(func() { clean(); _ = db.Close() })
	if _, err := db.Exec(`CREATE DOMAIN kc_code AS text COLLATE "C"`); err != nil {
		t.Fatal(err)
	}
	tags := pg.CreateTable(kcTags).Column(ddl.Column(kcID), ddl.Column(kcLabel), ddl.Column(kcSlug), ddl.Column(kcCode).As(ddl.RawType[string]("kc_code"))).
		Clause(pg.PrimaryKey(kcID)).
		Index(pg.CreateIndex(pg.Index{Name: "kc_tags_slug"}, kcTags).Unique().On(pg.IndexKey(kcSlug).Collate("C"), pg.IndexKey(kcLabel), pg.IndexKey(kcCode)))
	keysCheck(t, db, render.DialectPostgres, []tableStmt{tags}, []string{
		`DROP INDEX kc_tags_slug`,
		`CREATE UNIQUE INDEX kc_tags_slug ON kc_tags (slug, label COLLATE "POSIX", code)`,
	}, []string{
		"error kc_tags: the DDL's unique index on (slug, label, code) has the keys slug COLLATE C, label, the database's slug, label COLLATE pg_catalog.POSIX",
	})
}

// A table with a unique index and a UNIQUE constraint, each NULLS NOT
// DISTINCT (Postgres 15), created by pg's builders, checked clean and then
// drifted: both made again NULLS DISTINCT, each one FindingIndexNullsDistinct
// error, since the database then takes two rows the DDL's key refuses.
var (
	nnVTags = expr.Table{Name: "nnv_tags", Alias: "n"}
	nnVID   = expr.Col[int64](nnVTags, "id")
	nnVCode = expr.Col[*string](nnVTags, "code")
	nnVSlug = expr.Col[*string](nnVTags, "slug")
)

func TestCheckTables_NullsNotDistinct_Postgres(t *testing.T) {
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run the Postgres NULLS NOT DISTINCT check")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	clean := func() { _, _ = db.Exec(`DROP TABLE IF EXISTS nnv_tags`) }
	clean()
	t.Cleanup(func() { clean(); _ = db.Close() })
	tags := pg.CreateTable(nnVTags).Column(ddl.Column(nnVID), ddl.Column(nnVCode).Nullable(), ddl.Column(nnVSlug).Nullable()).
		Clause(pg.PrimaryKey(nnVID), pg.Unique(pg.TableConstraint{Table: nnVTags, Name: "nnv_tags_slug"}, nnVSlug).NullsNotDistinct()).
		Index(pg.CreateIndex(pg.Index{Name: "nnv_tags_code"}, nnVTags).Unique().On(pg.IndexKey(nnVCode)).NullsNotDistinct())
	keysCheck(t, db, render.DialectPostgres, []tableStmt{tags}, []string{
		`DROP INDEX nnv_tags_code`,
		`CREATE UNIQUE INDEX nnv_tags_code ON nnv_tags (code)`,
		`ALTER TABLE nnv_tags DROP CONSTRAINT nnv_tags_slug`,
		`ALTER TABLE nnv_tags ADD CONSTRAINT nnv_tags_slug UNIQUE (slug)`,
	}, []string{
		"error nnv_tags: the DDL's unique index on (slug) is NULLS NOT DISTINCT (two NULL keys collide), the database's is NULLS DISTINCT (NULL keys never collide)",
		"error nnv_tags: the DDL's unique index on (code) is NULLS NOT DISTINCT (two NULL keys collide), the database's is NULLS DISTINCT (NULL keys never collide)",
	})
}
