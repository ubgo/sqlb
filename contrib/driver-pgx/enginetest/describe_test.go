package enginetest

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

var (
	dcItems  = sqlb.Table{Name: "dc_items", Alias: "i"}
	dcID     = sqlb.Col[int64](dcItems, "id")
	dcSeq    = sqlb.Col[int32](dcItems, "seq")
	dcPrice  = sqlb.Col[int64](dcItems, "price")
	dcDouble = sqlb.Col[int64](dcItems, "double_price")
	dcTriple = sqlb.Col[int64](dcItems, "triple_price")
	dcName   = sqlb.Col[string](dcItems, "name")
	dcCode   = sqlb.Col[string](dcItems, "code")
	dcColl   = pg.Collation{Schema: "public", Name: "dc_c"}
)

// dcTable is one table using every Postgres clause that adds to a column's
// description or adds a check, and an index schema.Index cannot describe. On
// Postgres 18 it also has a virtual generated column and a NOT ENFORCED check.
func dcTable(pg18 bool) *pg.CreateTableReady {
	cols := []ddl.ColumnSpec{ddl.Column(dcID), ddl.Column(dcSeq).Nullable(), ddl.Column(dcPrice), ddl.Column(dcDouble), ddl.Column(dcName), ddl.Column(dcCode)}
	nameOK := pg.Check(pg.TableConstraint{Table: dcItems, Name: "dc_items_name_ok"}, sqlb.NotEq(dcName, `a\b`)).NoInherit()
	clauses := []pg.TableClause{
		pg.Identity(dcID, pg.Always), pg.Identity(dcSeq, pg.ByDefault), pg.PrimaryKey(dcID),
		pg.GeneratedStored(dcDouble, sqlb.Mul(dcPrice, sqlb.Literal[int64]("2"))),
		pg.ColumnCollate(dcName, "C"), pg.ColumnCollation(dcCode, dcColl),
		pg.Check(pg.TableConstraint{Table: dcItems, Name: "dc_items_price_ok"}, sqlb.Greater(dcPrice, int64(0))),
	}
	if pg18 {
		cols = append(cols, ddl.Column(dcTriple))
		clauses = append(clauses, pg.GeneratedVirtual(dcTriple, sqlb.Mul(dcPrice, sqlb.Literal[int64]("3"))), nameOK.NotEnforced())
	} else {
		clauses = append(clauses, nameOK)
	}
	return pg.CreateTable(dcItems).Columns(cols).Clause(clauses...).
		Index(pg.CreateIndex(pg.Index{Name: "dc_items_name_lower"}, dcItems).On(pg.IndexExpr(sqlb.Lower(dcName))))
}

// TestDescribe_CatalogueMatchesTheDescriptionOnPostgres creates dcTable and
// reads back from pg_attribute, pg_attrdef, pg_collation, pg_constraint and
// pg_indexes every field the description gained: each column's identity kind,
// generated expression and storage, collation and nullability, every check,
// and the index the description names in EngineIndexes. Nullability is part of
// it because two of the description's answers are Postgres's rule rather than
// the definition's: an identity is NOT NULL even when its definition is
// nullable, and a generated column is nullable because no NOT NULL is written.
//
// An expression is compared by meaning, not text, since the catalogue reprints
// it: the described text is executed again on a probe table, a column's
// expression as a generated column and a check's as a check, and the server's
// reprint of the probe must equal its reprint of the real table.
func TestDescribe_CatalogueMatchesTheDescriptionOnPostgres(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		ctx := context.Background()
		var version int
		if err := tx.QueryRowContext(ctx, `SHOW server_version_num`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		pg18 := version >= 180000
		if !pg18 {
			t.Logf("SKIPPED, NOT PASSED: GeneratedVirtual and NOT ENFORCED need Postgres 18, server is %d; the rest runs", version/10000)
		}
		s, err := pg.CreateCollationFrom(dcColl, pg.Collation{Name: "C"}).Build()
		runTx(t, tx, s, err)
		s, err = dcTable(pg18).Build()
		runTx(t, tx, s, err)
		d, err := dcTable(pg18).Describe()
		if err != nil {
			t.Fatal(err)
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT a.attname, a.attnotnull, a.attidentity::text, a.attgenerated::text,
			       coalesce(pg_get_expr(ad.adbin, ad.adrelid), ''),
			       CASE WHEN a.attcollation = 0 OR a.attcollation = ty.typcollation THEN ''
			            WHEN n.nspname = 'pg_catalog' THEN c.collname
			            ELSE n.nspname || '.' || c.collname END
			FROM pg_attribute a
			JOIN pg_type ty ON ty.oid = a.atttypid
			LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
			LEFT JOIN pg_collation c ON c.oid = a.attcollation
			LEFT JOIN pg_namespace n ON n.oid = c.collnamespace
			WHERE a.attrelid = 'dc_items'::regclass AND a.attnum > 0 AND NOT a.attisdropped
			ORDER BY a.attnum`)
		if err != nil {
			t.Fatal(err)
		}
		type liveColumn struct {
			col  schema.Column
			expr string // the catalogue's reprint of a generated expression
		}
		live := map[string]liveColumn{}
		for rows.Next() {
			var name, identity, generated, expr, collation string
			var notNull bool
			if err := rows.Scan(&name, &notNull, &identity, &generated, &expr, &collation); err != nil {
				t.Fatal(err)
			}
			c := schema.Column{Name: name, Nullable: !notNull, Collation: collation,
				Identity: map[string]schema.IdentityKind{"": schema.IdentityNone, "a": schema.IdentityAlways, "d": schema.IdentityByDefault}[identity]}
			lc := liveColumn{col: c}
			if generated != "" {
				c.Generated.Stored = generated == "s"
				lc.col, lc.expr = c, expr
			}
			live[name] = lc
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		if len(live) != len(d.Columns) {
			t.Fatalf("the catalogue has %d columns, the description %d", len(live), len(d.Columns))
		}
		for _, dc := range d.Columns {
			lc := live[dc.Name]
			want := schema.Column{Name: dc.Name, Nullable: dc.Nullable, Identity: dc.Identity, Collation: dc.Collation, Generated: schema.Generated{Stored: dc.Generated.Stored}}
			if !reflect.DeepEqual(lc.col, want) {
				t.Errorf("column %s: catalogue %+v, description %+v", dc.Name, lc.col, want)
			}
			if dc.Generated.Expr == "" {
				continue
			}
			kind := "VIRTUAL"
			if dc.Generated.Stored {
				kind = "STORED"
			}
			probe := pgReprint(t, tx, `ALTER TABLE dc_probe ADD COLUMN g bigint GENERATED ALWAYS AS (`+dc.Generated.Expr+`) `+kind,
				`SELECT pg_get_expr(adbin, adrelid) FROM pg_attrdef WHERE adrelid = 'dc_probe'::regclass AND adnum = (SELECT attnum FROM pg_attribute WHERE attrelid = 'dc_probe'::regclass AND attname = 'g')`)
			if probe != lc.expr {
				t.Errorf("column %s: the described expression reprints as %q, the catalogue holds %q", dc.Name, probe, lc.expr)
			}
		}

		checks := map[string]string{}
		rows, err = tx.QueryContext(ctx, `SELECT conname, pg_get_expr(conbin, conrelid) FROM pg_constraint WHERE conrelid = 'dc_items'::regclass AND contype = 'c'`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name, def string
			if err := rows.Scan(&name, &def); err != nil {
				t.Fatal(err)
			}
			checks[name] = def
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		if len(checks) != len(d.Checks) || len(checks) != 2 {
			t.Fatalf("the catalogue has checks %v, the description %+v", checks, d.Checks)
		}
		for _, ck := range d.Checks {
			def, ok := checks[ck.Name]
			if !ok {
				t.Errorf("check %s is described but not in the catalogue", ck.Name)
				continue
			}
			probe := pgReprint(t, tx, `ALTER TABLE dc_probe ADD CONSTRAINT dc_probe_ck CHECK (`+ck.Expr+`)`,
				`SELECT pg_get_expr(conbin, conrelid) FROM pg_constraint WHERE conrelid = 'dc_probe'::regclass AND conname = 'dc_probe_ck'`)
			if probe != def {
				t.Errorf("check %s: the described expression reprints as %q, the catalogue holds %q", ck.Name, probe, def)
			}
		}

		var indexes []string
		rows, err = tx.QueryContext(ctx, `SELECT indexname FROM pg_indexes WHERE tablename = 'dc_items' AND indexname <> 'dc_items_pkey' ORDER BY indexname`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			indexes = append(indexes, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		if !reflect.DeepEqual(indexes, []string{"dc_items_name_lower"}) || !reflect.DeepEqual(d.EngineIndexes, []schema.EngineIndexRef{{Name: "dc_items_name_lower"}}) || len(d.Indexes) != 0 {
			t.Errorf("catalogue indexes %v; described indexes %+v, engine indexes %+v", indexes, d.Indexes, d.EngineIndexes)
		}
		if err := d.Validate(); err != nil {
			t.Errorf("the description is invalid: %v", err)
		}
	})
}

// pgReprint runs add on a fresh copy of dc_items's columns, plain, with no
// constraint, identity or generation, reads back the server's reprint with
// read, and drops the copy, so a described expression is checked by what the
// server makes of it rather than by its spelling.
func pgReprint(t *testing.T, tx *sql.Tx, add, read string) string {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{`DROP TABLE IF EXISTS dc_probe`, `CREATE TABLE dc_probe (LIKE dc_items)`, add} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var out string
	if err := tx.QueryRowContext(ctx, read).Scan(&out); err != nil {
		t.Fatalf("%s: %v", read, err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatalf("%s read nothing", read)
	}
	return out
}
