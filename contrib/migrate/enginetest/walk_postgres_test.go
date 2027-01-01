package enginetest

import (
	"database/sql"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// walkPostgresFacts reads every column of Postgres' catalogue tables of
// indexes, columns and constraints. An expression is read as the server prints
// it, since the tree it keeps says where in its statement each part stood, and
// a table or an index by its name.
const walkPostgresFacts = `
WITH r AS (SELECT oid, relname, relkind FROM pg_class WHERE relname IN ('wlk_widgets', 'wlk_notes')
	UNION SELECT c.oid, c.relname, c.relkind FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE i.indrelid::regclass::text IN ('wlk_widgets', 'wlk_notes')),
f(src, obj, doc) AS (
	SELECT 'pg_index', r.relname::text, to_jsonb(i) || jsonb_build_object('indexprs', pg_get_expr(i.indexprs, i.indrelid), 'indpred', pg_get_expr(i.indpred, i.indrelid))
		FROM pg_index i JOIN r ON r.oid = i.indexrelid
	UNION ALL SELECT 'pg_class of an index', r.relname, to_jsonb(c) FROM pg_class c JOIN r USING (oid) WHERE r.relkind IN ('i', 'I')
	UNION ALL SELECT 'pg_class of a table', r.relname, to_jsonb(c) || jsonb_build_object('partition', pg_get_partkeydef(c.oid), 'parents', ARRAY(SELECT inhparent::regclass::text FROM pg_inherits WHERE inhrelid = c.oid ORDER BY inhseqno))
		FROM pg_class c JOIN r USING (oid) WHERE r.relkind NOT IN ('i', 'I')
	UNION ALL SELECT 'pg_attribute of a table', r.relname || '.' || a.attname, to_jsonb(a) || jsonb_build_object('comment', col_description(a.attrelid, a.attnum)) FROM pg_attribute a JOIN r ON r.oid = a.attrelid WHERE r.relkind NOT IN ('i', 'I') AND a.attnum > 0 AND NOT a.attisdropped
	UNION ALL SELECT 'pg_attribute of an index', r.relname || '.' || a.attnum, to_jsonb(a) FROM pg_attribute a JOIN r ON r.oid = a.attrelid WHERE r.relkind IN ('i', 'I')
	UNION ALL SELECT 'pg_attrdef', r.relname || '.' || a.attname, to_jsonb(d) || jsonb_build_object('adbin', pg_get_expr(d.adbin, d.adrelid))
		FROM pg_attrdef d JOIN r ON r.oid = d.adrelid JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
	UNION ALL SELECT 'pg_constraint', r.relname || '.' || o.conname, to_jsonb(o) || jsonb_build_object('conbin', pg_get_expr(o.conbin, o.conrelid), 'confrelid', o.confrelid::regclass, 'conindid', o.conindid::regclass)
		FROM pg_constraint o JOIN r ON r.oid = o.conrelid
	UNION ALL SELECT 'pg_sequence', r.relname || '.' || a.attname, to_jsonb(s)
		FROM pg_sequence s JOIN pg_depend d ON d.objid = s.seqrelid AND d.classid = 'pg_class'::regclass AND d.deptype = 'i' JOIN r ON r.oid = d.refobjid JOIN pg_attribute a ON a.attrelid = r.oid AND a.attnum = d.refobjsubid
)
SELECT src, obj, doc FROM f`

// walkPostgresIgnored are the properties no plan compares.
var walkPostgresIgnored = func() map[string]string {
	const (
		identity = "the server's number for the object"
		work     = "the server's own bookkeeping"
		operator = "set by the operator, no builder declares it; kept, and left at rest"
		rebuilt  = "set by the operator on the built index, no builder declares it; left at rest, and gone when the index is replaced"
		follows  = "follows from another property that is compared"
		elsewise = "says nothing of an index"
		partOf   = "says how the table hangs under a parent, which no plan changes"
	)
	return map[string]string{
		"pg_class of a table.oid": identity, "pg_class of a table.relfilenode": identity, "pg_class of a table.reltype": identity, "pg_class of a table.reltoastrelid": identity,
		"pg_class of a table.relname": "the name is the table: another is another table, or a declared rename", "pg_class of a table.relnamespace": "another schema is another table",
		"pg_class of a table.reloftype": "a table of a type is made by no builder a plan takes, and no plan changes it", "pg_class of a table.relowner": operator, "pg_class of a table.relacl": operator, "pg_class of a table.reltablespace": operator, "pg_class of a table.relreplident": operator,
		"pg_class of a table.relrowsecurity": "no CREATE TABLE declares it: a statement of the owner's own turns it on; kept, and left at rest", "pg_class of a table.relforcerowsecurity": "no CREATE TABLE declares it: a statement of the owner's own turns it on; kept, and left at rest",
		"pg_class of a table.relpages": work, "pg_class of a table.reltuples": work, "pg_class of a table.relallvisible": work, "pg_class of a table.relallfrozen": work, "pg_class of a table.relhasindex": work, "pg_class of a table.relisshared": work,
		"pg_class of a table.relchecks": follows, "pg_class of a table.relnatts": follows, "pg_class of a table.relhasrules": work, "pg_class of a table.relhastriggers": work, "pg_class of a table.relhassubclass": work,
		"pg_class of a table.relispopulated": work, "pg_class of a table.relispartition": partOf, "pg_class of a table.relpartbound": partOf, "pg_class of a table.relrewrite": work, "pg_class of a table.relfrozenxid": work, "pg_class of a table.relminmxid": work,

		"pg_index.indexrelid": identity, "pg_index.indrelid": identity,
		"pg_index.indisclustered": rebuilt, "pg_index.indisreplident": rebuilt,
		"pg_index.indisprimary":   "an index is the primary key's only as the primary key, which is compared",
		"pg_index.indisexclusion": "an index is an exclusion constraint's only with the constraint, which is compared",
		"pg_index.indcheckxmin":   work, "pg_index.indislive": work, "pg_index.indisready": "false only while a concurrent build runs or after one failed, which leaves indisvalid false too",

		"pg_class of an index.oid": identity, "pg_class of an index.relfilenode": identity, "pg_class of an index.relowner": operator,
		"pg_class of an index.relname": "the name is the index: another is another index", "pg_class of an index.relnamespace": "an index is in its table's schema",
		"pg_class of an index.reltablespace": rebuilt, "pg_class of an index.relpersistence": "an index is logged as its table is",
		"pg_class of an index.reltype": elsewise, "pg_class of an index.reloftype": elsewise, "pg_class of an index.reltoastrelid": elsewise,
		"pg_class of an index.relpages": work, "pg_class of an index.reltuples": work, "pg_class of an index.relallvisible": work, "pg_class of an index.relallfrozen": work,
		"pg_class of an index.relfrozenxid": work, "pg_class of an index.relminmxid": work, "pg_class of an index.relrewrite": work,
		"pg_class of an index.relhasindex": elsewise, "pg_class of an index.relisshared": elsewise, "pg_class of an index.relkind": follows,
		"pg_class of an index.relchecks": elsewise, "pg_class of an index.relhasrules": elsewise, "pg_class of an index.relhastriggers": elsewise,
		"pg_class of an index.relhassubclass": partOf, "pg_class of an index.relispartition": partOf, "pg_class of an index.relpartbound": partOf,
		"pg_class of an index.relrowsecurity": elsewise, "pg_class of an index.relforcerowsecurity": elsewise, "pg_class of an index.relispopulated": elsewise,
		"pg_class of an index.relreplident": elsewise, "pg_class of an index.relacl": elsewise,

		"pg_attribute of an index.attrelid": identity, "pg_attribute of an index.attname": "the server's name for the key",
		"pg_attribute of an index.attstattarget": rebuilt, "pg_attribute of an index.attnum": follows,

		"pg_attribute of a table.attrelid": identity, "pg_attribute of a table.attname": "the name is the column: another is another column, or a declared rename",
		"pg_attribute of a table.attnum": "where the column stands, which Postgres never changes", "pg_attribute of a table.attisdropped": "a dropped column is none",
		"pg_attribute of a table.attstattarget": operator, "pg_attribute of a table.attoptions": operator, "pg_attribute of a table.attacl": operator,
		"pg_attribute of a table.attfdwoptions": "only a foreign table's column has them", "pg_attribute of a table.attcacheoff": work,
		"pg_attribute of a table.atthasmissing": work, "pg_attribute of a table.attmissingval": work,
		"pg_attribute of a table.attislocal": partOf, "pg_attribute of a table.attinhcount": partOf,

		"pg_attribute of an index.attacl": elsewise, "pg_attribute of an index.attfdwoptions": elsewise, "pg_attribute of an index.attcacheoff": work,
		"pg_attribute of an index.atthasdef": elsewise, "pg_attribute of an index.atthasmissing": elsewise, "pg_attribute of an index.attmissingval": elsewise,
		"pg_attribute of an index.attidentity": elsewise, "pg_attribute of an index.attgenerated": elsewise, "pg_attribute of an index.attisdropped": elsewise,
		"pg_attribute of an index.attislocal": elsewise, "pg_attribute of an index.attinhcount": elsewise, "pg_attribute of an index.attnotnull": elsewise,
		"pg_attribute of an index.attndims": follows, "pg_attribute of an index.attcompression": "an index entry is compressed as its column says",

		"pg_attrdef.oid": identity, "pg_attrdef.adrelid": identity, "pg_attrdef.adnum": follows,

		"pg_constraint.oid": identity, "pg_constraint.conrelid": identity, "pg_constraint.conname": "the name is the constraint: another is another constraint",
		"pg_constraint.connamespace": "a constraint is in its table's schema", "pg_constraint.contypid": "only a domain's constraint has one",
		"pg_constraint.contype":     "another kind of constraint is another object, and the server refuses it while the old one has the name",
		"pg_constraint.conppeqop":   "the referenced column's type, which is its own table's",
		"pg_constraint.conparentid": partOf, "pg_constraint.conislocal": partOf, "pg_constraint.coninhcount": partOf,

		"pg_sequence.seqrelid":     identity,
		"pg_sequence.seqstart":     operator,
		"pg_sequence.seqincrement": operator, "pg_sequence.seqmin": operator, "pg_sequence.seqcache": operator, "pg_sequence.seqcycle": operator,
	}
}()

// walkPostgres is the walk on Postgres.
func walkPostgres(t *testing.T) walkEngine {
	e := autoEngines()[render.DialectPostgres]
	n := sqlb.Table{Name: walkPrefix + "_notes"}
	other, more := sqlb.Col[int64](n, "id"), sqlb.Col[int64](n, "other")
	x := walkEngine{
		e: e, ignored: walkPostgresIgnored, cases: walkPostgresCases(),
		notes: pg.CreateTable(n).Column(ddl.Column(other), ddl.Column(more)).Clause(pg.PrimaryKey(other),
			pg.Unique(pg.TableConstraint{Table: n, Name: "wlk_notes_other"}, more)),
		facts: func(t *testing.T, db *sql.DB) walkFacts {
			t.Helper()
			rows, err := db.Query(walkPostgresFacts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			out := walkFacts{}
			for rows.Next() {
				var src, obj, doc string
				if err := rows.Scan(&src, &obj, &doc); err != nil {
					t.Fatal(err)
				}
				var columns map[string]json.RawMessage
				if err := json.Unmarshal([]byte(doc), &columns); err != nil {
					t.Fatal(err)
				}
				for c, v := range columns {
					out.add(src+"."+c, obj, string(v))
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return out
		},
	}
	mustExec(t, e.open(t), "DO $$ BEGIN CREATE ACCESS METHOD wlk_heap TYPE TABLE HANDLER heap_tableam_handler; EXCEPTION WHEN duplicate_object THEN NULL; END $$")
	if db := e.open(t); scalarOf(t, db, "SHOW server_version_num") >= "180000" {
		// A key WITHOUT OVERLAPS is a GiST index, with its classes for numbers.
		mustExec(t, db, "CREATE EXTENSION IF NOT EXISTS btree_gist")
	} else {
		for name := range walkPostgres18 {
			delete(x.cases, name)
		}
	}
	return x
}

// walkPostgres18 are the cases that need Postgres 18.
var walkPostgres18 = map[string]bool{
	"check not enforced": true, "foreign key not enforced": true, "column generated virtual": true,
	"unique without overlaps": true, "foreign key period": true,
}

// pgTable is the table of a case: id, name, size, n, doc, words and during,
// with clauses.
func pgTable(clauses ...any) walkTables {
	return func(w sqlb.Table) migrate.Table {
		spec := map[string]ddl.ColumnSpec{}
		var tcs []pg.TableClause
		var ix *pg.CreateIndexReady
		key := pg.TableClause(pg.PrimaryKey(sqlb.Col[int64](w, "id")))
		for _, c := range clauses {
			switch c := c.(type) {
			case func(sqlb.Table) ddl.ColumnSpec:
				s := c(w)
				spec[s.ColumnName()] = s
			case func(sqlb.Table) pg.PrimaryKeyClause:
				key = c(w)
			case pgClause:
				tcs = append(tcs, c(w))
			case func(sqlb.Table) *pg.CreateIndexReady:
				ix = c(w)
			default:
				panic("not a clause of pgTable")
			}
		}
		cols := []ddl.ColumnSpec{
			ddl.Column(sqlb.Col[int64](w, "id")),
			ddl.Column(sqlb.Col[string](w, "name")),
			ddl.Column(sqlb.Col[*string](w, "size")),
			ddl.Column(sqlb.Col[int32](w, "n")).Default(0),
			ddl.Column(sqlb.Col[*int64](w, "note")),
			ddl.Column(sqlb.Col[*json.RawMessage](w, "doc")).As(ddl.RawType[*json.RawMessage]("jsonb")),
			ddl.Column(sqlb.Col[*string](w, "words")).As(ddl.RawType[*string]("tsvector")),
			ddl.Column(sqlb.Col[pg.Range[int32]](w, "during")).As(ddl.RawType[pg.Range[int32]]("int4range")).Nullable(),
		}
		for i, c := range cols {
			if s, ok := spec[c.ColumnName()]; ok {
				cols[i] = s
			}
		}
		ct := pg.CreateTable(w).Columns(cols).Clause(append(tcs, key)...)
		if ix != nil {
			ct = ct.Index(ix)
		}
		return ct
	}
}

// pgIndex is an index wlk_ix on keys, changed by with.
func pgIndex(with func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady, keys func(w sqlb.Table) []pg.IndexElement) func(sqlb.Table) *pg.CreateIndexReady {
	return func(w sqlb.Table) *pg.CreateIndexReady {
		ks := keys(w)
		ix := pg.CreateIndex(pg.Index{Name: "wlk_ix"}, w).On(ks[0], ks[1:]...)
		if with != nil {
			ix = with(ix, w)
		}
		return ix
	}
}

// pgKey is the keys of an index on one text column, changed by with.
func pgKey(column string, with func(k pg.IndexKeyElem[string]) pg.IndexKeyElem[string]) func(w sqlb.Table) []pg.IndexElement {
	return func(w sqlb.Table) []pg.IndexElement {
		k := pg.IndexKey(sqlb.Col[string](w, column))
		if with != nil {
			k = with(k)
		}
		return []pg.IndexElement{k}
	}
}

// pgClause is a clause of a case's table.
type pgClause = func(w sqlb.Table) pg.TableClause

// pgText is the column size, changed by with.
func pgText(with func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string]) func(sqlb.Table) ddl.ColumnSpec {
	return func(w sqlb.Table) ddl.ColumnSpec { return with(ddl.Column(sqlb.Col[*string](w, "size"))) }
}

// pgConstraint is the constraint wlk_con of w.
func pgConstraint(w sqlb.Table) pg.TableConstraint {
	return pg.TableConstraint{Table: w, Name: "wlk_con"}
}

// pgForeign is a foreign key wlk_con of note to wlk_notes, changed by with.
func pgForeign(ref string, with func(f pg.ForeignKeyClause) pg.ForeignKeyClause) pgClause {
	return func(w sqlb.Table) pg.TableClause {
		f := pg.ForeignKey(pgConstraint(w), pg.RefPair(sqlb.Col[int64](w, "note"), sqlb.Col[int64](sqlb.Table{Name: walkPrefix + "_notes"}, ref)))
		if with != nil {
			f = with(f)
		}
		return f
	}
}

// pgCheck is a check wlk_con that n is over more, changed by with.
func pgCheck(more int32, with func(c pg.CheckClause) pg.CheckClause) pgClause {
	return func(w sqlb.Table) pg.TableClause {
		c := pg.Check(pgConstraint(w), sqlb.Greater(sqlb.Col[int32](w, "n"), more))
		if with != nil {
			c = with(c)
		}
		return c
	}
}

// pgUnique is a UNIQUE constraint wlk_con on name, changed by with.
func pgUnique(with func(u pg.UniqueClause) pg.UniqueClause) pgClause {
	return func(w sqlb.Table) pg.TableClause {
		u := pg.Unique(pgConstraint(w), sqlb.Col[string](w, "name"))
		if with != nil {
			u = with(u)
		}
		return u
	}
}

// pgExclude is an exclusion constraint wlk_con on during.
func pgExclude(op pg.ExcludeOp, with func(x pg.ExcludeClause) pg.ExcludeClause) pgClause {
	return func(w sqlb.Table) pg.TableClause {
		x := pg.Exclude(pgConstraint(w), pg.GiST, pg.ExcludeOn(sqlb.Col[pg.Range[int32]](w, "during"), op))
		if with != nil {
			x = with(x)
		}
		return x
	}
}

// walkPostgresCases is the walk's cases on Postgres.
func walkPostgresCases() map[string]walkCase {
	name := pgKey("name", nil)
	index := func(with func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady) func(sqlb.Table) *pg.CreateIndexReady {
		return pgIndex(with, name)
	}
	key := func(with func(k pg.IndexKeyElem[string]) pg.IndexKeyElem[string]) walkTables {
		return pgTable(pgIndex(nil, pgKey("name", with)))
	}
	lowered := func(c string, with func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady) walkTables {
		return pgTable(pgIndex(with, func(w sqlb.Table) []pg.IndexElement {
			return []pg.IndexElement{pg.IndexExpr(sqlb.Lower(sqlb.Col[string](w, c)))}
		}))
	}
	param := func(name string, v int64) func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady {
		return func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady {
			return x.With(pg.NewIndexParam(name, v))
		}
	}
	gin := func(more ...func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady) walkTables {
		return pgTable(pgIndex(func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady {
			x = x.Using(pg.GIN)
			for _, m := range more {
				x = m(x, w)
			}
			return x
		}, pgKey("words", nil)))
	}
	signature := func(n int64) walkTables {
		return pgTable(pgIndex(func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Using(pg.GiST) },
			pgKey("words", func(k pg.IndexKeyElem[string]) pg.IndexKeyElem[string] {
				return k.OpclassWith(pg.NewOpClass[string]("tsvector_ops"), pg.IntParameter("siglen", n))
			})))
	}
	size := func(c ...pgClause) walkTables {
		all := make([]any, len(c))
		for i := range c {
			all[i] = c[i]
		}
		return pgTable(all...)
	}
	text := func(with func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string]) walkTables {
		return pgTable(pgText(with))
	}
	identity := func(k pg.IdentityKind) pgClause {
		return func(w sqlb.Table) pg.TableClause { return pg.Identity(sqlb.Col[int64](w, "id"), k) }
	}
	computed := func(e func(c sqlb.Expr[string]) sqlb.Expr[string]) pgClause {
		return func(w sqlb.Table) pg.TableClause {
			return pg.GeneratedStored(sqlb.Col[string](w, "size"), e(sqlb.Col[string](w, "name")))
		}
	}
	plain := pgTable()
	primary := func(with func(k pg.PrimaryKeyClause, w sqlb.Table) pg.PrimaryKeyClause) walkTables {
		return pgTable(func(w sqlb.Table) pg.PrimaryKeyClause { return with(pg.PrimaryKey(sqlb.Col[int64](w, "id")), w) })
	}
	fk := func(with func(f pg.ForeignKeyClause) pg.ForeignKeyClause) walkTables {
		return size(pgForeign("id", with))
	}
	during := func(w sqlb.Table) sqlb.Expr[pg.Range[int32]] { return sqlb.Col[pg.Range[int32]](w, "during") }
	spans := func(name string, period bool) pgClause {
		return func(w sqlb.Table) pg.TableClause {
			con := pg.TableConstraint{Table: w, Name: name}
			if period {
				return pg.Unique(con, sqlb.Col[int64](w, "id")).WithoutOverlaps(pg.Period(during(w)))
			}
			return pg.Unique(con, sqlb.Col[int64](w, "id"), during(w))
		}
	}
	span := func(period bool) pgClause {
		return func(w sqlb.Table) pg.TableClause {
			note := pg.RefPair(sqlb.Col[int64](w, "note"), sqlb.Col[int64](w, "id"))
			if period {
				return pg.ForeignKey(pgConstraint(w), note).Period(pg.Period(during(w)), pg.Period(during(w)))
			}
			return pg.ForeignKey(pgConstraint(w), note, pg.RefPair(during(w), during(w)))
		}
	}
	return map[string]walkCase{
		"index column": {from: pgTable(index(nil)), to: pgTable(pgIndex(nil, pgKey("size", nil)))},
		"index columns": {from: pgTable(index(nil)), to: pgTable(pgIndex(nil, func(w sqlb.Table) []pg.IndexElement {
			return []pg.IndexElement{pg.IndexKey(sqlb.Col[string](w, "name")), pg.IndexKey(sqlb.Col[string](w, "size"))}
		}))},
		"index unique": {from: pgTable(index(nil)), to: pgTable(index(func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Unique() }))},
		"index method": {from: pgTable(index(nil)), to: pgTable(index(func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Using(pg.Hash) }))},
		"index include": {from: pgTable(index(nil)), to: pgTable(index(func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady {
			return x.Include(sqlb.Col[string](w, "size"))
		}))},
		"index nulls not distinct": {
			from: pgTable(index(func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Unique() })),
			to:   pgTable(index(func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Unique().NullsNotDistinct() })),
		},
		"index predicate": {from: pgTable(index(nil)), to: pgTable(index(func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady {
			return x.Where(sqlb.Greater(sqlb.Col[int32](w, "n"), 1))
		}))},
		"index class": {from: key(nil), to: key(func(k pg.IndexKeyElem[string]) pg.IndexKeyElem[string] {
			return k.Opclass(pg.NewOpClass[string]("text_pattern_ops"))
		})},
		"index collation":                   {from: key(nil), to: key(func(k pg.IndexKeyElem[string]) pg.IndexKeyElem[string] { return k.Collate("C") })},
		"index order":                       {from: key(nil), to: key(func(k pg.IndexKeyElem[string]) pg.IndexKeyElem[string] { return k.Desc().NullsLast() })},
		"index fillfactor":                  {from: pgTable(index(nil)), to: pgTable(index(param("fillfactor", 70)))},
		"index fillfactor of two":           {from: pgTable(index(param("fillfactor", 90))), to: pgTable(index(param("fillfactor", 70)))},
		"index fastupdate":                  {from: gin(), to: gin(param("fastupdate", 0))},
		"index fastupdate and pending list": {from: gin(param("fastupdate", 0)), to: gin(param("gin_pending_list_limit", 128)), keeps: "the database has the storage parameter fastupdate 0"},
		"index autosummarize": {
			from: pgTable(index(func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Using(pg.BRIN) })),
			to: pgTable(index(func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady {
				return x.Using(pg.BRIN).With(pg.NewIndexParam("autosummarize", 1))
			})),
		},
		"index class parameter":   {from: signature(64), to: signature(128)},
		"index expression":        {from: lowered("name", nil), to: lowered("size", nil)},
		"index expression unique": {from: lowered("name", nil), to: lowered("name", func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Unique() })},
		"index expression include": {from: lowered("name", nil), to: lowered("name", func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady {
			return x.Include(sqlb.Col[string](w, "size"))
		})},
		"index expression predicate": {from: lowered("name", nil), to: lowered("name", func(x *pg.CreateIndexReady, w sqlb.Table) *pg.CreateIndexReady {
			return x.Where(sqlb.Greater(sqlb.Col[int32](w, "n"), 1))
		})},
		"index expression method":  {from: lowered("name", nil), to: lowered("name", func(x *pg.CreateIndexReady, _ sqlb.Table) *pg.CreateIndexReady { return x.Using(pg.Hash) })},
		"index expression storage": {from: lowered("name", nil), to: lowered("name", param("fillfactor", 70))},
		"index invalid":            {from: pgTable(index(nil)), spoils: "UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'wlk_ix'::regclass"},

		"column type": {from: text(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] {
			return c.As(ddl.RawType[*string]("varchar(40)"))
		}), to: plain},
		"column type modifier": {from: text(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] {
			return c.As(ddl.RawType[*string]("varchar(40)"))
		}), to: text(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] {
			return c.As(ddl.RawType[*string]("varchar(50)"))
		})},
		"column array": {from: plain, to: text(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] { return c.As(ddl.RawType[*string]("text[]")) })},
		"column number": {from: plain, to: pgTable(func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[int32](w, "n")).As(ddl.RawType[int32]("bigint")).Default(0)
		})},
		"column number by reference": {from: plain, to: pgTable(func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[int32](w, "n")).As(ddl.RawType[int32]("numeric")).Default(0)
		})},
		"column type modifier of an index": {
			from: pgTable(pgIndex(nil, pgKey("size", nil)), pgText(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] {
				return c.As(ddl.RawType[*string]("varchar(40)"))
			})),
			to: pgTable(pgIndex(nil, pgKey("size", nil)), pgText(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] {
				return c.As(ddl.RawType[*string]("varchar(50)"))
			})),
		},
		"column type of a foreign key": {
			from: pgTable(pgForeign("id", nil), func(w sqlb.Table) ddl.ColumnSpec {
				return ddl.Column(sqlb.Col[*int64](w, "note")).As(ddl.RawType[*int64]("integer"))
			}),
			to: fk(nil),
		},
		"column generated or not": {from: plain, to: size(computed(sqlb.Lower)), told: "generated"},
		"column not null":         {from: plain, to: text(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] { return c.NotNull() })},
		"column default":          {from: plain, to: text(func(c ddl.ColumnDef[*string]) ddl.ColumnDef[*string] { s := "m"; return c.Default(&s) })},
		"column another default":  {from: plain, to: pgTable(func(w sqlb.Table) ddl.ColumnSpec { return ddl.Column(sqlb.Col[int32](w, "n")).Default(3) })},
		"column collation":        {from: plain, to: size(func(w sqlb.Table) pg.TableClause { return pg.ColumnCollate(sqlb.Col[string](w, "size"), "C") })},
		"column identity":         {from: size(identity(pg.Always)), to: size(identity(pg.ByDefault)), told: "identity"},
		"column identity number": {from: pgTable(identity(pg.Always), func(w sqlb.Table) ddl.ColumnSpec {
			return ddl.Column(sqlb.Col[int64](w, "id")).As(ddl.RawType[int64]("integer"))
		}), to: size(identity(pg.Always))},
		"column generated": {from: size(computed(sqlb.Lower)), to: size(computed(sqlb.Upper))},
		"column generated virtual": {from: size(computed(sqlb.Lower)), to: size(func(w sqlb.Table) pg.TableClause {
			return pg.GeneratedVirtual(sqlb.Col[string](w, "size"), sqlb.Lower(sqlb.Col[string](w, "name")))
		}), told: "generated"},
		"column comment": {from: plain, to: size(func(w sqlb.Table) pg.TableClause { return pg.ColumnComment(sqlb.Col[string](w, "size"), "how big") })},
		"column storage": {from: plain, to: size(func(w sqlb.Table) pg.TableClause {
			return pg.ColumnStorage(sqlb.Col[string](w, "size"), pg.StorageExternal)
		})},
		"column compression": {from: plain, to: size(func(w sqlb.Table) pg.TableClause { return pg.ColumnCompression(sqlb.Col[string](w, "size"), "lz4") })},

		"check expression":   {from: size(pgCheck(1, nil)), to: size(pgCheck(2, nil))},
		"check no inherit":   {from: size(pgCheck(1, nil)), to: size(pgCheck(1, pg.CheckClause.NoInherit))},
		"check not enforced": {from: size(pgCheck(1, nil)), to: size(pgCheck(1, pg.CheckClause.NotEnforced))},
		"check not valid":    {from: size(pgCheck(1, nil)), spoils: "ALTER TABLE wlk_widgets DROP CONSTRAINT wlk_con, ADD CONSTRAINT wlk_con CHECK (n > 1) NOT VALID"},

		"foreign key deferrable": {from: fk(nil), to: fk(func(f pg.ForeignKeyClause) pg.ForeignKeyClause { return f.Deferrable(pg.InitiallyImmediate) })},
		"foreign key deferred":   {from: fk(nil), to: fk(func(f pg.ForeignKeyClause) pg.ForeignKeyClause { return f.Deferrable(pg.InitiallyDeferred) })},
		"foreign key match":      {from: fk(nil), to: fk(func(f pg.ForeignKeyClause) pg.ForeignKeyClause { return f.Match(pg.MatchFull) }), told: "match"},
		"foreign key set null columns": {
			from:   fk(func(f pg.ForeignKeyClause) pg.ForeignKeyClause { return f.OnDelete(pg.RefSetNull) }),
			spoils: "ALTER TABLE wlk_widgets DROP CONSTRAINT wlk_con, ADD CONSTRAINT wlk_con FOREIGN KEY (note) REFERENCES wlk_notes (id) ON DELETE SET NULL (note)",
			told:   "on delete columns",
		},
		"foreign key not enforced": {from: fk(nil), to: fk(pg.ForeignKeyClause.NotEnforced), told: "not enforced"},
		"foreign key on delete":    {from: fk(nil), to: fk(func(f pg.ForeignKeyClause) pg.ForeignKeyClause { return f.OnDelete(pg.RefCascade) }), told: "on delete"},
		"foreign key on update":    {from: fk(nil), to: fk(func(f pg.ForeignKeyClause) pg.ForeignKeyClause { return f.OnUpdate(pg.RefCascade) }), told: "on update"},

		"foreign key referenced column": {from: fk(nil), to: size(pgForeign("other", nil)), told: "foreign key"},
		"foreign key referenced table": {from: fk(nil), to: size(func(w sqlb.Table) pg.TableClause {
			return pg.ForeignKey(pgConstraint(w), pg.RefPair(sqlb.Col[int64](w, "note"), sqlb.Col[int64](w, "id")))
		}), told: "foreign key"},
		"foreign key column": {from: fk(nil), to: size(func(w sqlb.Table) pg.TableClause {
			return pg.ForeignKey(pgConstraint(w), pg.RefPair(sqlb.Col[int64](w, "id"), sqlb.Col[int64](sqlb.Table{Name: walkPrefix + "_notes"}, "id")))
		}), told: "foreign key"},
		"unique deferrable": {from: size(pgUnique(nil)), spoils: "ALTER TABLE wlk_widgets DROP CONSTRAINT wlk_con, ADD CONSTRAINT wlk_con UNIQUE (name) DEFERRABLE", told: "deferrable"},
		"primary key columns": {from: plain, to: pgTable(func(w sqlb.Table) pg.PrimaryKeyClause {
			return pg.PrimaryKey(sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name"))
		}), told: "primary key"},
		"unique include": {from: size(pgUnique(nil)), to: size(pgUnique(func(u pg.UniqueClause) pg.UniqueClause {
			return u.Include(sqlb.Col[string](widgetsT(walkPrefix), "size"))
		})), told: "included"},
		"unique storage": {from: size(pgUnique(nil)), to: size(pgUnique(func(u pg.UniqueClause) pg.UniqueClause { return u.With(pg.IntParameter("fillfactor", 70)) }))},
		"primary key storage": {from: plain, to: primary(func(k pg.PrimaryKeyClause, _ sqlb.Table) pg.PrimaryKeyClause {
			return k.With(pg.IntParameter("fillfactor", 70))
		})},
		"primary key include": {from: plain, to: primary(func(k pg.PrimaryKeyClause, w sqlb.Table) pg.PrimaryKeyClause {
			return k.Include(sqlb.Col[string](w, "name"))
		}), told: "include"},
		"unique without overlaps": {from: size(spans("wlk_con", false)), to: size(spans("wlk_con", true)), told: "as a UNIQUE constraint"},
		"foreign key period":      {from: size(spans("wlk_one", false), spans("wlk_two", true), span(false)), to: size(spans("wlk_one", false), spans("wlk_two", true), span(true)), told: "period"},

		"table storage parameter": {from: plain, to: size(func(sqlb.Table) pg.TableClause { return pg.TableStorage(pg.IntParameter("fillfactor", 70)) })},
		"table storage parameter of two": {from: size(func(sqlb.Table) pg.TableClause { return pg.TableStorage(pg.IntParameter("fillfactor", 80)) }),
			to: size(func(sqlb.Table) pg.TableClause {
				return pg.TableStorage(pg.TextParameter("autovacuum_enabled", "false"))
			}), keeps: "the database has the storage parameter fillfactor 80"},
		"table unlogged":      {from: plain, to: size(func(sqlb.Table) pg.TableClause { return pg.Unlogged() }), told: "persistence"},
		"table access method": {from: plain, to: size(func(sqlb.Table) pg.TableClause { return pg.TableAccessMethod(pg.AccessMethod("wlk_heap")) }), told: "access method"},
		"table partition":     {from: plain, to: size(func(w sqlb.Table) pg.TableClause { return pg.PartitionByHash(sqlb.Col[int64](w, "id")) }), told: "partition by"},
		"table inherits":      {from: plain, to: size(func(sqlb.Table) pg.TableClause { return pg.Inherits(sqlb.Table{Name: walkPrefix + "_notes"}) }), told: "inherits"},

		"exclusion operator": {from: size(pgExclude(pg.OpOverlaps, nil)), to: size(pgExclude(pg.OpAdjacent, nil)), told: "exclu"},
		"exclusion predicate": {from: size(pgExclude(pg.OpOverlaps, nil)), to: size(pgExclude(pg.OpOverlaps, func(x pg.ExcludeClause) pg.ExcludeClause {
			return x.Where(sqlb.Greater(sqlb.Col[int32](widgetsT(walkPrefix), "n"), 1))
		})), told: "exclu"},
	}
}

// TestWalk_Postgres is the walk on Postgres.
func TestWalk_Postgres(t *testing.T) { walkPostgres(t).walk(t) }

// TestWalk_OldRelease_Postgres is the walk's cases on what an older release of
// contrib/migrate made on Postgres.
func TestWalk_OldRelease_Postgres(t *testing.T) { walkPostgres(t).oldRelease(t) }

// TestWalk_Operator_Postgres sets by hand what the walk ignores as its
// operator's: a start leaves each as it is, and one that replaces the index
// keeps what is the table's and loses what was the old index's.
func TestWalk_Operator_Postgres(t *testing.T) {
	x := walkPostgres(t)
	ctx, cfg := t.Context(), x.config()
	index := func(parameters ...pg.IndexParam) walkTables {
		return func(w sqlb.Table) migrate.Table {
			id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
			ix := pg.CreateIndex(pg.Index{Name: "wlk_ix"}, w).On(pg.IndexKey(name), pg.IndexExpr(sqlb.Lower(name))).With(parameters...)
			unique := pg.CreateIndex(pg.Index{Name: "wlk_one"}, w).OnColumns(name).Unique().With(parameters...)
			return pg.CreateTable(w).Columns([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(name)}).
				Clause(pg.PrimaryKey(id), pg.Identity(id, pg.Always)).Index(ix).Index(unique)
		}
	}
	db := freshAutoDB(t, x.e, walkPrefix)
	if _, err := migrate.Auto(ctx, db, cfg, x.at(1, index())...); err != nil {
		t.Fatal(err)
	}
	set := map[string]string{
		"pg_index.indisclustered":                "ALTER TABLE wlk_widgets CLUSTER ON wlk_ix",
		"pg_index.indisreplident":                "ALTER TABLE wlk_widgets REPLICA IDENTITY USING INDEX wlk_one",
		"pg_attribute of an index.attstattarget": "ALTER INDEX wlk_ix ALTER COLUMN 2 SET STATISTICS 500",
		"pg_attribute of a table.attstattarget":  "ALTER TABLE wlk_widgets ALTER COLUMN name SET STATISTICS 500",
		"pg_attribute of a table.attoptions":     "ALTER TABLE wlk_widgets ALTER COLUMN name SET (n_distinct = 7)",
		"pg_attribute of a table.attacl":         "GRANT SELECT (name) ON wlk_widgets TO PUBLIC",
		"pg_sequence.seqcache":                   "ALTER TABLE wlk_widgets ALTER COLUMN id SET CACHE 20 SET INCREMENT BY 2 SET MINVALUE 0 SET START WITH 4 SET CYCLE",
	}
	was := x.facts(t, db)
	for _, sql := range set {
		mustExec(t, db, sql)
	}
	now := x.facts(t, db)
	for p := range set {
		if _, ok := x.ignored[p]; !ok || maps.Equal(was[p], now[p]) {
			t.Errorf("%s: is not ignored, or its statement does not change it", p)
		}
	}
	if res, err := migrate.Auto(ctx, db, cfg, x.at(1, index())...); err != nil || len(res.Applied) != 0 {
		t.Fatalf("Auto: %v\n%s", err, res.Applied.Text())
	}
	if got := x.facts(t, db); !reflect.DeepEqual(got, now) {
		t.Errorf("a start changed what the operator set: %v, was %v", got, now)
	}
	if _, err := migrate.Auto(ctx, db, cfg, x.at(2, index(pg.NewIndexParam("fillfactor", 70)))...); err != nil {
		t.Fatal(err)
	}
	after := x.facts(t, db)
	for p := range set {
		want := now[p]
		if strings.Contains(x.ignored[p], "gone when the index is replaced") {
			want = was[p]
		}
		if !maps.Equal(after[p], want) {
			t.Errorf("%s is %v after the index was replaced, want %v", p, after[p], want)
		}
	}
}
