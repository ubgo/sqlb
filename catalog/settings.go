package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// What a database has of a table and its objects beside what schema's types
// hold (schema.Setting), under the names schema.ReadStatement gives the same
// thing in a definition's statement. SQLite keeps the statement and MySQL
// prints it, so the same reader reads them; Postgres keeps neither, and is
// asked column by column of its catalogue.

// statedSettings is the settings of one statement an engine keeps or prints.
func statedSettings(engine, statement string) []schema.Setting {
	s, _ := schema.ReadStatement(engine, statement)
	return s.Settings()
}

// pgSettingsQuery reads, for each table, one row a setting: what it is of, the
// object's name, the setting's name and value, and whether an object that
// states none has it too. A storage parameter is read as the server keeps it,
// name=value, of an index, a table, or an operator class (attoptions of the
// index's own column). An index with an expression key has every fact of it
// here, since schema.Index has no place for one; a class or a collation of an
// expression is its own when the server prints it none. What only a newer server has
// is read through to_jsonb, NULL on an older one: NOT ENFORCED and WITHOUT
// OVERLAPS or PERIOD (18), the columns of ON DELETE SET NULL (15).
const pgSettingsQuery = `SELECT n.nspname, c.relname, s.kind, s.object, s.name, s.value, s.dflt
	FROM pg_class c
	JOIN pg_namespace n ON n.oid = c.relnamespace
	CROSS JOIN LATERAL (
		SELECT '' AS kind, '' AS object, 'persistence' AS name, CASE c.relpersistence WHEN 'u' THEN 'UNLOGGED' ELSE 'TEMPORARY' END AS value, false AS dflt
			WHERE c.relpersistence <> 'p'
		UNION ALL
		SELECT '', '', 'access method', am.amname, am.amname = current_setting('default_table_access_method')
			FROM pg_am am WHERE am.oid = c.relam
		UNION ALL
		SELECT '', '', 'tablespace', ts.spcname, false FROM pg_tablespace ts WHERE ts.oid = c.reltablespace
		UNION ALL
		SELECT '', '', 'storage parameter ' || split_part(o.opt, '=', 1), substr(o.opt, strpos(o.opt, '=') + 1), false
			FROM unnest(c.reloptions) AS o(opt)
		UNION ALL
		SELECT '', '', 'storage parameter toast.' || split_part(o.opt, '=', 1), substr(o.opt, strpos(o.opt, '=') + 1), false
			FROM pg_class tc CROSS JOIN LATERAL unnest(tc.reloptions) AS o(opt) WHERE tc.oid = c.reltoastrelid
		UNION ALL
		SELECT '', '', 'partition by', CASE WHEN 0 = ANY (p.partattrs::int2[]) THEN pg_get_partkeydef(c.oid) ELSE
				CASE p.partstrat WHEN 'r' THEN 'RANGE' WHEN 'l' THEN 'LIST' ELSE 'HASH' END || ' (' ||
				(SELECT string_agg(a.attname, ', ' ORDER BY k.ord) FROM unnest(p.partattrs::int2[]) WITH ORDINALITY AS k(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum) || ')' END, false
			FROM pg_partitioned_table p WHERE p.partrelid = c.oid
		UNION ALL
		SELECT '', '', 'inherits', string_agg(pn.nspname || '.' || pc.relname, ', ' ORDER BY h.inhseqno), false
			FROM pg_inherits h JOIN pg_class pc ON pc.oid = h.inhparent JOIN pg_namespace pn ON pn.oid = pc.relnamespace
			WHERE h.inhrelid = c.oid AND NOT c.relispartition HAVING count(*) > 0
		UNION ALL
		SELECT 'column', a.attname, 'storage', CASE a.attstorage WHEN 'p' THEN 'PLAIN' WHEN 'e' THEN 'EXTERNAL' WHEN 'm' THEN 'MAIN' ELSE 'EXTENDED' END, a.attstorage = ty.typstorage
				OR EXISTS (SELECT 1 FROM pg_inherits h JOIN pg_attribute pa ON pa.attrelid = h.inhparent WHERE h.inhrelid = c.oid AND pa.attname = a.attname AND pa.attstorage = a.attstorage)
			FROM pg_attribute a JOIN pg_type ty ON ty.oid = a.atttypid
			WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		UNION ALL
		SELECT 'column', a.attname, 'compression', CASE a.attcompression WHEN 'p' THEN 'pglz' WHEN 'l' THEN 'lz4' ELSE a.attcompression::text END,
				EXISTS (SELECT 1 FROM pg_inherits h JOIN pg_attribute pa ON pa.attrelid = h.inhparent WHERE h.inhrelid = c.oid AND pa.attname = a.attname AND pa.attcompression = a.attcompression)
			FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attcompression <> ''
		UNION ALL
		SELECT 'constraint', k.conname, f.name, f.value, false
			FROM pg_constraint k
			CROSS JOIN LATERAL (VALUES
				('match', CASE WHEN k.contype = 'f' AND k.confmatchtype <> 's' THEN CASE k.confmatchtype WHEN 'f' THEN 'FULL' ELSE 'PARTIAL' END END),
				('deferrable', CASE WHEN k.condeferrable THEN CASE WHEN k.condeferred THEN 'INITIALLY DEFERRED' ELSE 'INITIALLY IMMEDIATE' END END),
				('not enforced', CASE WHEN to_jsonb(k) ->> 'conenforced' = 'false' THEN 'true' END),
				('no inherit', CASE WHEN k.contype = 'c' AND k.connoinherit THEN 'true' END),
				('period', CASE WHEN k.contype = 'f' AND to_jsonb(k) ->> 'conperiod' = 'true' THEN 'true' END),
				('on delete columns', CASE WHEN k.contype = 'f' THEN
					(SELECT string_agg(a.attname, ', ' ORDER BY d.ord)
						FROM jsonb_array_elements_text(CASE jsonb_typeof(to_jsonb(k) -> 'confdelsetcols') WHEN 'array' THEN to_jsonb(k) -> 'confdelsetcols' ELSE '[]' END) WITH ORDINALITY AS d(num, ord)
						JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.num::int2) END),
				('exclusion', CASE WHEN k.contype = 'x' THEN regexp_replace(pg_get_constraintdef(k.oid), '^EXCLUDE ', '') END)
			) AS f(name, value)
			WHERE k.conrelid = c.oid AND k.contype IN ('f', 'c', 'x') AND f.value IS NOT NULL
		UNION ALL
		SELECT CASE WHEN i.indisprimary THEN 'primary_key' ELSE 'index' END, CASE WHEN i.indisprimary THEN '' ELSE x.relname END, f.name, f.value, f.dflt
			FROM pg_index i
			JOIN pg_class x ON x.oid = i.indexrelid
			JOIN pg_am am ON am.oid = x.relam
			LEFT JOIN pg_constraint k ON k.conindid = i.indexrelid AND k.conrelid = i.indrelid AND k.contype IN ('p', 'u')
			CROSS JOIN LATERAL (
				SELECT 'storage parameter ' || split_part(o.opt, '=', 1) AS name, substr(o.opt, strpos(o.opt, '=') + 1) AS value, false AS dflt
					FROM unnest(x.reloptions) AS o(opt)
				UNION ALL
				SELECT 'operator class parameter ' || split_part(o.opt, '=', 1) || ' of key ' || ia.attnum, substr(o.opt, strpos(o.opt, '=') + 1), false
					FROM pg_attribute ia CROSS JOIN LATERAL unnest(ia.attoptions) AS o(opt) WHERE ia.attrelid = i.indexrelid
				UNION ALL
				SELECT 'tablespace', ts.spcname, false FROM pg_tablespace ts WHERE ts.oid = x.reltablespace
				UNION ALL
				SELECT 'deferrable', CASE WHEN k.condeferred THEN 'INITIALLY DEFERRED' ELSE 'INITIALLY IMMEDIATE' END, false WHERE k.condeferrable
				UNION ALL
				SELECT 'without overlaps', 'true', false WHERE to_jsonb(k) ->> 'conperiod' = 'true'
				UNION ALL
				SELECT 'included columns', string_agg(a.attname, ', ' ORDER BY ic.ord), false
					FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS ic(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ic.attnum
					WHERE ic.ord > i.indnkeyatts AND (i.indisprimary OR 0 = ANY (i.indkey::int2[])) HAVING count(*) > 0
				UNION ALL
				SELECT w.name, w.value, w.dflt FROM (VALUES
						('method', am.amname, am.amname = 'btree'),
						('unique', CASE WHEN i.indisunique THEN 'true' END, false),
						('nulls not distinct', CASE WHEN i.indisunique THEN nullif(to_jsonb(i) ->> 'indnullsnotdistinct', 'false') END, false),
						('predicate', pg_get_expr(i.indpred, i.indrelid), false)
					) AS w(name, value, dflt)
					WHERE 0 = ANY (i.indkey::int2[]) AND w.value IS NOT NULL
				UNION ALL
				SELECT w.name || ' ' || ic.ord, w.value, w.dflt
					FROM unnest(i.indkey::int2[], i.indclass::oid[], i.indcollation::oid[], i.indoption::int2[]) WITH ORDINALITY AS ic(attnum, opc, coll, opt, ord)
					JOIN pg_opclass oc ON oc.oid = ic.opc
					LEFT JOIN pg_collation co ON co.oid = ic.coll
					LEFT JOIN pg_namespace cn ON cn.oid = co.collnamespace
					LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ic.attnum AND ic.attnum > 0
					CROSS JOIN LATERAL (VALUES
						('key', coalesce(a.attname::text, pg_get_indexdef(i.indexrelid, ic.ord::int, false)), false),
						('operator class of key', oc.opcname::text, CASE WHEN a.attnum IS NULL THEN pg_get_indexdef(i.indexrelid) !~ (' ' || oc.opcname || '[ ,)]')
							ELSE oc.opcdefault AND NOT EXISTS (
								SELECT 1 FROM pg_opclass own WHERE own.opcmethod = oc.opcmethod AND own.opcdefault AND own.opcintype = a.atttypid AND own.oid <> oc.oid) END),
						('collation of key', CASE WHEN pg_collation_is_visible(co.oid) THEN co.collname::text ELSE cn.nspname || '.' || co.collname END,
							CASE WHEN a.attnum IS NULL THEN strpos(pg_get_indexdef(i.indexrelid),
								' COLLATE ' || CASE WHEN pg_collation_is_visible(co.oid) THEN '' ELSE quote_ident(cn.nspname) || '.' END || quote_ident(co.collname)) = 0 ELSE ic.coll = a.attcollation END),
						('order of key', nullif(trim(CASE WHEN ic.opt & 1 = 1 THEN 'DESC' ELSE '' END ||
							CASE WHEN ic.opt & 1 = 0 AND ic.opt & 2 = 2 THEN ' NULLS FIRST' WHEN ic.opt & 1 = 1 AND ic.opt & 2 = 0 THEN ' NULLS LAST' ELSE '' END), ''), false)
					) AS w(name, value, dflt)
					WHERE 0 = ANY (i.indkey::int2[]) AND ic.ord <= i.indnkeyatts AND w.value IS NOT NULL
			) AS f
			WHERE i.indrelid = c.oid
	) AS s
	WHERE c.relkind IN ('r', 'p') AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_' AND %s
	ORDER BY n.nspname, c.relname, s.kind, s.object, s.name`

// readPostgresSettings reads the named tables' settings into b.
func readPostgresSettings(ctx context.Context, q Querier, filter string, args []any, b *snapshotBuilder) error {
	return eachRow(ctx, q, fmt.Sprintf(pgSettingsQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, kind string
		var s schema.Setting
		if err := rows.Scan(&sch, &table, &kind, &s.Object, &s.Name, &s.Value, &s.Default); err != nil {
			return err
		}
		s.Of = schema.SettingOf(kind)
		if s.Of == schema.SettingOfIndex && (s.Name == schema.SettingPredicate || strings.HasPrefix(s.Name, schema.SettingKey+" ")) {
			s.Value = stripOuterParens(s.Value)
		}
		t := b.table(sch, table)
		t.Settings = append(t.Settings, s)
		return nil
	})
}

// readMySQLSettings reads what SHOW CREATE TABLE prints of each of ts. It is
// asked of tables alone, a view's statement being another's; one the connection
// may not read is left unread, saying so, since everything else of it was read.
func readMySQLSettings(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error {
	for _, tg := range ts {
		t, ok := b.tables[tg]
		if !ok {
			continue
		}
		err := eachRow(ctx, q, "SHOW CREATE TABLE "+d.QuoteIdent(tg.schema)+"."+d.QuoteIdent(tg.name), nil, func(rows *sql.Rows) error {
			cols, err := rows.Columns()
			if err != nil || len(cols) != 2 {
				return err
			}
			var name, create string
			if err := rows.Scan(&name, &create); err != nil {
				return err
			}
			t.Settings = statedSettings(render.DialectMySQL, create)
			return nil
		})
		switch {
		case err != nil && ctx.Err() == nil && mysqlDenied(err):
			t.SettingsUnread = err.Error()
		case err != nil:
			return err
		}
	}
	return nil
}

// mysqlDenied reports whether err is MySQL refusing a privilege, 1142 or 1227:
// no driver is imported here, so its number is read from its text, as every
// driver writes it.
func mysqlDenied(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if s := e.Error(); strings.Contains(s, "1142") || strings.Contains(s, "1227") {
			return true
		}
	}
	return false
}
