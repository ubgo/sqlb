package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// columnSep joins column names in one catalogue row. It is the ASCII unit
// separator, which no identifier this module writes can contain, so a column
// named "a,b" stays one column.
const columnSep = "\x1f"

// engineQueries is what one information_schema engine is asked. The %s in
// columns is the filter pairsIn renders over its two named expressions.
// extensions is empty for an engine that has none.
type engineQueries struct {
	defaultSchema  string
	extensions     string
	tables         string
	columns        string
	columnsFilter  [2]string
	quotedDefaults bool // MySQL reports a literal default unquoted
	// unmodelled is MySQL's: the columns query's extra holds attributes no
	// schema.Column field holds, which mysqlUnmodelled keeps.
	unmodelled bool
	objects    func(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error
}

// The Postgres queries. Each reads only user schemas: the system schemas,
// pg_toast and the pg_temp_N ones are excluded by prefix rather than by LIKE,
// so no escape character is involved. information_schema shows only columns
// the connecting role can access, so a table the role has no privilege on
// reads as absent. Every name is compared as text, so a driver never has to
// encode a parameter as information_schema's sql_identifier or as name.
//
// The columns query joins pg_attribute for what information_schema does not
// say plainly: the type with its length, precision and array marker,
// format_type(atttypid, atttypmod), where data_type says only "character
// varying" or "ARRAY"; attidentity ('a' ALWAYS, 'd' BY DEFAULT), attgenerated ('s'
// stored, 'v' virtual on Postgres 18) with the expression from pg_attrdef,
// the serial columns (identity 'S', no default; see postgresSerial),
// the collation by attcollation, qualified, with pg_collation_is_visible, the
// collation the column's type gives it by the type's typcollation, which for
// a domain declared with a COLLATE is that collation (measured on Postgres 17
// and 18: a domain over text COLLATE "C" gives a column that states none
// attcollation "C", and an array of the domain the same),
// and the comments. information_schema's collation_name is NULL for a column
// on its type's default and its column_default NULL for a generated column,
// so neither would do. The table's comment and reltuples ride on each of its
// column rows rather than costing a query of their own.
var postgresQueries = engineQueries{
	defaultSchema: `SELECT current_schema()`,
	extensions: `SELECT e.extname, n.nspname, e.extversion
		FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
		ORDER BY e.extname`,
	tables: `SELECT DISTINCT table_schema::text, table_name::text
		FROM information_schema.columns
		WHERE table_schema <> 'information_schema' AND left(table_schema, 3) <> 'pg_'
		ORDER BY 1, 2`,
	columns: `SELECT c.table_schema, c.table_name, c.column_name, lower(c.data_type), c.is_nullable = 'YES',
			CASE WHEN sr.serial THEN NULL ELSE c.column_default END, '', format_type(a.atttypid, a.atttypmod),
			COALESCE(col_description(t.oid, a.attnum), ''), CASE WHEN sr.serial THEN 'S' ELSE a.attidentity::text END, a.attgenerated::text,
			CASE WHEN a.attgenerated <> '' THEN pg_get_expr(ad.adbin, ad.adrelid) END,
			COALESCE(cn.nspname::text, ''), COALESCE(co.collname::text, ''), COALESCE(pg_collation_is_visible(co.oid), false),
			COALESCE(obj_description(t.oid, 'pg_class'), ''), '', '', t.reltuples::bigint,
			COALESCE(tn.nspname::text, ''), COALESCE(tcn.nspname::text || '.' || tco.collname::text, '')
		FROM information_schema.columns c
		JOIN pg_namespace n ON n.nspname = c.table_schema::name
		JOIN pg_class t ON t.relnamespace = n.oid AND t.relname = c.table_name::name
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = c.column_name::name
		LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		LEFT JOIN LATERAL (` + postgresSerial + `) sr ON true
		LEFT JOIN pg_collation co ON co.oid = a.attcollation
		LEFT JOIN pg_namespace cn ON cn.oid = co.collnamespace
		JOIN pg_type ty ON ty.oid = a.atttypid
		LEFT JOIN pg_namespace tn ON tn.oid = ty.typnamespace AND tn.nspname NOT IN ('pg_catalog', 'information_schema')
		LEFT JOIN pg_collation tco ON tco.oid = ty.typcollation
		LEFT JOIN pg_namespace tcn ON tcn.oid = tco.collnamespace
		WHERE c.table_schema <> 'information_schema' AND left(c.table_schema, 3) <> 'pg_' AND %s
		ORDER BY c.table_schema, c.table_name, c.ordinal_position`,
	columnsFilter: [2]string{"c.table_schema::text", "c.table_name::text"},
	objects:       readPostgresObjects,
}

// postgresSerial answers whether the column a is a serial: no identity, not
// generated, and its default exactly nextval() of a sequence the column owns
// (pg_depend 'a', what serial and ALTER SEQUENCE ... OWNED BY record). It
// goes by ownership, never by the sequence's name, which follows the table's
// name when the column was made, cut to fit 63 bytes, keeps it when the table
// is renamed and is schema-qualified when the schema is not on the
// search_path; measured on Postgres 17 and 18. A nextval() default on a
// sequence the column does not own is an ordinary default. The default text
// and the sequence's name are both printed under the connection's
// search_path, so they agree. It is part of the columns template, which goes
// through fmt.Sprintf, so its format's %L is written %%L.
const postgresSerial = `SELECT true AS serial FROM pg_depend own
			JOIN pg_class s ON s.oid = own.objid AND s.relkind = 'S'
			WHERE own.classid = 'pg_class'::regclass AND own.refclassid = 'pg_class'::regclass
				AND own.refobjid = a.attrelid AND own.refobjsubid = a.attnum AND own.deptype = 'a'
				AND a.attidentity = '' AND a.attgenerated = ''
				AND pg_get_expr(ad.adbin, ad.adrelid) = format('nextval(%%L::regclass)', s.oid::regclass::text)
			LIMIT 1`

// The MySQL queries, over every schema but the server's own. The columns
// query states identity and generated in Postgres's letters, from extra, so
// one scan reads both engines: 'd' for auto_increment, which takes an
// explicit value as a BY DEFAULT identity does, and 's' or 'v' for a STORED
// or VIRTUAL GENERATED column. extra also carries a spatial column's SRID,
// which mysqlUnmodelled keeps with whatever else it says that no
// schema.Column field holds. MySQL's collations have no schema. A table's
// default collation is table_collation, and its character set the one
// information_schema.collations gives that collation; Postgres has no
// table-level default and reads both empty. table_rows is NULL for a view,
// which has no estimate.
var mysqlQueries = engineQueries{
	defaultSchema: `SELECT DATABASE()`,
	tables: `SELECT DISTINCT table_schema, table_name
		FROM information_schema.columns
		WHERE table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		ORDER BY 1, 2`,
	columns: `SELECT c.table_schema, c.table_name, c.column_name, lower(c.data_type), c.is_nullable = 'YES', c.column_default,
			CONCAT(c.extra, CASE WHEN c.srs_id IS NULL THEN '' ELSE CONCAT(' SRID ', c.srs_id) END), c.column_type,
			c.column_comment,
			CASE WHEN LOCATE('auto_increment', c.extra) > 0 THEN 'd' ELSE '' END,
			CASE WHEN LOCATE('STORED GENERATED', c.extra) > 0 THEN 's' WHEN LOCATE('VIRTUAL GENERATED', c.extra) > 0 THEN 'v' ELSE '' END,
			NULLIF(c.generation_expression, ''),
			'', COALESCE(c.collation_name, ''), false,
			t.table_comment, COALESCE(tc.character_set_name, ''), COALESCE(t.table_collation, ''), COALESCE(t.table_rows, -1), '', ''
		FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		LEFT JOIN information_schema.collations tc ON tc.collation_name = t.table_collation
		WHERE c.table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') AND %s
		ORDER BY c.table_schema, c.table_name, c.ordinal_position`,
	columnsFilter:  [2]string{"c.table_schema", "c.table_name"},
	quotedDefaults: true,
	unmodelled:     true,
	objects:        readMySQLObjects,
}

// identityKinds maps the columns query's identity letter to schema's kind.
var identityKinds = map[string]schema.IdentityKind{
	"": schema.IdentityNone, "a": schema.IdentityAlways, "d": schema.IdentityByDefault, "S": schema.IdentitySerial,
}

// The columns query's generated letters: stored, virtual, or not generated.
const (
	generatedStored  = "s"
	generatedVirtual = "v"
)

// ErrUnknownColumnKind is returned when a catalogue reports an identity or
// generated kind this package has no name for, rather than reading the
// column as an ordinary one.
var ErrUnknownColumnKind = errors.New("sqlb/catalog: the catalogue reports an unknown identity or generated kind")

// pairsIn renders "(a, b) IN ((p1, p2), ...)" over the targets in the
// dialect's placeholders, and its arguments.
func pairsIn(d render.Dialect, exprs [2]string, ts []target) (string, []any) {
	var b strings.Builder
	args := make([]any, 0, 2*len(ts))
	b.WriteString("(" + exprs[0] + ", " + exprs[1] + ") IN (")
	for i, t := range ts {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("(" + d.Placeholder(len(args)+1) + ", " + d.Placeholder(len(args)+2) + ")")
		args = append(args, t.schema, t.name)
	}
	b.WriteString(")")
	return b.String(), args
}

// readInformationSchema is Read on Postgres and MySQL: the default schema
// and the extensions, then the named tables' columns, then everything else
// about them.
func readInformationSchema(ctx context.Context, q Querier, d render.Dialect, names []string, e engineQueries) (Snapshot, error) {
	var def sql.NullString
	if err := queryOne(ctx, q, e.defaultSchema, nil, &def); err != nil {
		return Snapshot{}, err
	}
	exts, err := readExtensions(ctx, q, e.extensions)
	if err != nil {
		return Snapshot{}, err
	}
	ts, asked := resolve(names, def.String)
	b := newSnapshotBuilder()
	if len(ts) > 0 {
		if err := readColumns(ctx, q, d, ts, e, b); err != nil {
			return Snapshot{}, err
		}
		if err := e.objects(ctx, q, d, ts, b); err != nil {
			return Snapshot{}, err
		}
	}
	snap := b.snapshot(def.String, asked)
	snap.Extensions = exts
	return snap, nil
}

// readExtensions reads every installed extension by name; an engine with no
// extensions query has none, and nil is returned.
func readExtensions(ctx context.Context, q Querier, query string) (map[string]Extension, error) {
	if query == "" {
		return nil, nil
	}
	out := map[string]Extension{}
	err := eachRow(ctx, q, query, nil, func(rows *sql.Rows) error {
		var name string
		var x Extension
		if err := rows.Scan(&name, &x.Schema, &x.Version); err != nil {
			return err
		}
		out[name] = x
		return nil
	})
	return out, err
}

// readColumns reads the named tables' columns, and the table facts that ride
// on each column row, into b.
func readColumns(ctx context.Context, q Querier, d render.Dialect, ts []target, e engineQueries, b *snapshotBuilder) error {
	filter, args := pairsIn(d, e.columnsFilter, ts)
	return eachRow(ctx, q, fmt.Sprintf(e.columns, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, typ, extra, colType, comment, identity, generated, collSchema, collName, tableComment, tableCharset, tableCollation, typeSchema, typeCollation string
		var nullable, collVisible bool
		var dflt, genExpr sql.NullString
		var estimate int64
		if err := rows.Scan(&sch, &table, &name, &typ, &nullable, &dflt, &extra, &colType,
			&comment, &identity, &generated, &genExpr, &collSchema, &collName, &collVisible, &tableComment, &tableCharset, &tableCollation, &estimate, &typeSchema, &typeCollation); err != nil {
			return err
		}
		col := Column{Name: name, Type: typ, Nullable: nullable, ColumnType: colType, Comment: comment,
			Collation: Key(collSchema, collName), CollationVisible: collVisible, TypeSchema: typeSchema, TypeCollation: typeCollation}
		kind, ok := identityKinds[identity]
		if !ok {
			return fmt.Errorf("%w: identity %q on %s.%s", ErrUnknownColumnKind, identity, table, name)
		}
		col.Identity = kind
		if e.unmodelled {
			col.Unmodelled = mysqlUnmodelled(extra)
		}
		switch generated {
		case "":
		case generatedStored, generatedVirtual:
			col.Generated = schema.Generated{Expr: genExpr.String, Stored: generated == generatedStored}
		default:
			return fmt.Errorf("%w: generated %q on %s.%s", ErrUnknownColumnKind, generated, table, name)
		}
		if dflt.Valid {
			v := dflt.String
			col.Default = &v
			if e.quotedDefaults {
				col.Default = mysqlCatalogueDefault(&v, extra)
			}
		}
		t := b.table(sch, table)
		t.Comment, t.Charset, t.Collation, t.EstimatedRows = tableComment, tableCharset, tableCollation, estimate
		t.Columns = append(t.Columns, col)
		return nil
	})
}

// notValidColumn is the select-list column that is false when a foreign key
// or check is waiting for its VALIDATE: convalidated, except for a constraint
// declared NOT ENFORCED, which Postgres 18 stores with convalidated false and
// refuses to validate ("cannot validate NOT ENFORCED constraint", measured on
// 18.7), so it is never reported as waiting. conenforced exists only from
// Postgres 18, and a column a server lacks fails the whole query, so it is read
// through the row's JSON, where it is simply absent on 17 and the constraint
// counts as enforced, as every constraint there is.
const notValidColumn = `(con.convalidated OR NOT COALESCE((to_jsonb(con) ->> 'conenforced')::boolean, true))`

// The Postgres queries for everything but columns. Each was checked against
// Postgres 17's and 18's own output.
const (
	// pgIndexQuery reads every index with its key columns in order: INCLUDE
	// columns (beyond indnkeyatts) are not key columns. An expression key is
	// attnum 0, and such an index is flagged so it is named rather than
	// described. indoption holds one flag word per key column, bit 1 DESC
	// and bit 2 NULLS FIRST; a partial index's predicate is pg_get_expr of
	// indpred, NULL for an index that is not. indisvalid and indisready say
	// how far its build got. The last column is each key's own collation:
	// indcollation records the collation every collatable key compares
	// under, its column's unless the key states another, so a key whose
	// entry differs from its column's attcollation stated one (measured on
	// Postgres 17 and 18: pg_get_indexdef prints COLLATE for exactly those
	// keys, and a key that states none follows its column when the column's
	// collation changes), written qualified with whether the search path
	// finds it, and every other key empty. After it comes whether a unique
	// index is NULLS NOT DISTINCT, read through to_jsonb because the column
	// is Postgres 15's and a missing one must read false on an older server,
	// not fail the whole read. After it comes whether it is a UNIQUE
	// constraint's, by contype 'u': conindid alone also names the index a
	// foreign key references. Then the access method, the INCLUDE columns in
	// order, and each key's operator class with whether it is the one a key of
	// the column's type has when it names none: opcdefault, unless the type
	// has a default class of its own, since text takes bpchar's too.
	pgIndexQuery = `SELECT n.nspname, c.relname, i.indisprimary, i.indisunique,
			(SELECT string_agg(a.attname, chr(31) ORDER BY k.ord)
				FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE k.ord <= i.indnkeyatts),
			x.relname,
			(SELECT string_agg(o.opt::text, chr(31) ORDER BY o.ord)
				FROM unnest(i.indoption::int2[]) WITH ORDINALITY AS o(opt, ord)
				WHERE o.ord <= i.indnkeyatts),
			pg_get_expr(i.indpred, i.indrelid),
			0 = ANY (i.indkey::int2[]), i.indisvalid, i.indisready,
			(SELECT string_agg(CASE WHEN k.coll <> 0 AND k.coll <> a.attcollation
					THEN kn.nspname || '.' || ko.collname || chr(30) || CASE WHEN pg_collation_is_visible(ko.oid) THEN 't' ELSE 'f' END
					ELSE '' END, chr(31) ORDER BY k.ord)
				FROM unnest(i.indkey::int2[], i.indcollation::oid[]) WITH ORDINALITY AS k(attnum, coll, ord)
				LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				LEFT JOIN pg_collation ko ON ko.oid = k.coll
				LEFT JOIN pg_namespace kn ON kn.oid = ko.collnamespace
				WHERE k.ord <= i.indnkeyatts),
			COALESCE((to_jsonb(i) ->> 'indnullsnotdistinct')::boolean, false),
			EXISTS (SELECT 1 FROM pg_constraint u WHERE u.conindid = i.indexrelid AND u.contype = 'u'),
			am.amname,
			(SELECT string_agg(a.attname, chr(31) ORDER BY k.ord)
				FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE k.ord > i.indnkeyatts),
			(SELECT string_agg(oc.opcname || chr(30) || CASE WHEN oc.opcdefault AND NOT EXISTS (
						SELECT 1 FROM pg_opclass own
						WHERE own.opcmethod = oc.opcmethod AND own.opcdefault AND own.opcintype = a.atttypid AND own.oid <> oc.oid)
					THEN 't' ELSE 'f' END, chr(31) ORDER BY k.ord)
				FROM unnest(i.indkey::int2[], i.indclass::oid[]) WITH ORDINALITY AS k(attnum, opc, ord)
				JOIN pg_opclass oc ON oc.oid = k.opc
				LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE k.ord <= i.indnkeyatts)
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indrelid
		JOIN pg_class x ON x.oid = i.indexrelid
		JOIN pg_am am ON am.oid = x.relam
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_' AND %s
		ORDER BY n.nspname, c.relname, x.relname`
	// pgForeignKeyQuery reads each foreign key once, by contype 'f': Postgres
	// 18 also keeps NOT NULL constraints in pg_constraint, as contype 'n', and
	// the filter, not the join on the referenced table that happens to drop
	// every row without one, is what says which rows are meant. A partition's
	// copy of its parent's key has conparentid set and is skipped.
	// The last column is false only for a key added NOT VALID and not yet
	// validated: notValidColumn says why it is not convalidated alone.
	pgForeignKeyQuery = `SELECT n.nspname, c.relname, con.conname, rn.nspname, rc.relname,
			con.confdeltype, con.confupdtype,
			(SELECT string_agg(a.attname, chr(31) ORDER BY k.ord)
				FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum),
			(SELECT string_agg(a.attname, chr(31) ORDER BY k.ord)
				FROM unnest(con.confkey) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.attnum),
			` + notValidColumn + `
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_class rc ON rc.oid = con.confrelid
		JOIN pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.contype = 'f' AND con.conparentid = 0
			AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_' AND %s
		ORDER BY n.nspname, c.relname, con.conname`
	// pgCheckQuery reads each CHECK constraint by contype 'c', for the reason
	// pgForeignKeyQuery names its type: a NOT NULL constraint on Postgres 18
	// is a contype 'n' row with no expression. pg_get_expr prints the
	// predicate as Postgres reprints it, (price > 0) for price > 0, and the
	// last column is notValidColumn.
	pgCheckQuery = `SELECT n.nspname, c.relname, con.conname, pg_get_expr(con.conbin, con.conrelid), ` + notValidColumn + `
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE con.contype = 'c'
			AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_' AND %s
		ORDER BY n.nspname, c.relname, con.conname`
	// pgDependentsQuery reads, from pg_depend, every view, index and
	// constraint that uses a named table or one of its columns, one branch
	// per kind of object. refobjsubid is the column's attnum, 0 for the table
	// as a whole. Only normal ('n') and automatic ('a') dependencies are
	// meant; the internal ones are the table's own row type, TOAST table and
	// identity sequence. A view is reached through its rewrite rule, whose
	// own dependency on the view is skipped. A constraint is named by its
	// kind: 'c' check and 'f' foreign key, and 'p', 'u' and 'x' report their
	// index, which depends on the constraint rather than on the columns. The
	// list of kinds is what keeps out Postgres 18's NOT NULL constraints,
	// contype 'n', which depend on their column too. A check depends on its
	// columns twice, once of each kind, hence UNION rather than UNION ALL.
	// %[1]s is the filter, which every branch repeats over the same numbered
	// placeholders.
	pgDependentsQuery = `SELECT n.nspname, c.relname, d.refobjsubid, COALESCE(a.attname::text, ''), 'view', vn.nspname, v.relname, v.relname
		FROM pg_depend d
		JOIN pg_class c ON c.oid = d.refobjid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid AND d.refobjsubid > 0
		JOIN pg_rewrite r ON r.oid = d.objid
		JOIN pg_class v ON v.oid = r.ev_class
		JOIN pg_namespace vn ON vn.oid = v.relnamespace
		WHERE d.refclassid = 'pg_class'::regclass AND d.classid = 'pg_rewrite'::regclass AND d.deptype IN ('n', 'a')
			AND v.oid <> d.refobjid AND %[1]s
	UNION
	SELECT n.nspname, c.relname, d.refobjsubid, COALESCE(a.attname::text, ''), 'index', tn.nspname, t.relname, x.relname
		FROM pg_depend d
		JOIN pg_class c ON c.oid = d.refobjid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid AND d.refobjsubid > 0
		JOIN pg_index i ON i.indexrelid = d.objid
		JOIN pg_class x ON x.oid = i.indexrelid
		JOIN pg_class t ON t.oid = i.indrelid
		JOIN pg_namespace tn ON tn.oid = t.relnamespace
		WHERE d.refclassid = 'pg_class'::regclass AND d.classid = 'pg_class'::regclass AND d.deptype IN ('n', 'a') AND %[1]s
	UNION
	SELECT n.nspname, c.relname, d.refobjsubid, COALESCE(a.attname::text, ''),
			CASE con.contype WHEN 'c' THEN 'check' WHEN 'f' THEN 'foreign key' ELSE 'index' END, tn.nspname, t.relname, con.conname
		FROM pg_depend d
		JOIN pg_class c ON c.oid = d.refobjid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid AND d.refobjsubid > 0
		JOIN pg_constraint con ON con.oid = d.objid
		JOIN pg_class t ON t.oid = con.conrelid
		JOIN pg_namespace tn ON tn.oid = t.relnamespace
		WHERE d.refclassid = 'pg_class'::regclass AND d.classid = 'pg_constraint'::regclass AND d.deptype IN ('n', 'a')
			AND con.contype IN ('c', 'f', 'p', 'u', 'x') AND %[1]s
	ORDER BY 1, 2, 3, 5, 6, 7, 8`
)

// pgTableFilter is the pair the Postgres queries filter on, as text.
var pgTableFilter = [2]string{"n.nspname::text", "c.relname::text"}

// pgActions maps pg_constraint's action letters to schema's names.
var pgActions = map[string]schema.Action{
	"a": schema.NoAction, "r": schema.Restrict, "c": schema.Cascade, "n": schema.SetNull, "d": schema.SetDefault,
}

// pgDependentKinds maps pgDependentsQuery's kind column to DependentKind.
var pgDependentKinds = map[string]DependentKind{
	"view": DependentView, "index": DependentIndex, "check": DependentCheck, "foreign key": DependentForeignKey,
}

func splitCols(s sql.NullString) []string {
	if !s.Valid || s.String == "" {
		return nil
	}
	return strings.Split(s.String, columnSep)
}

// readPostgresObjects reads the named tables' indexes, foreign keys, checks
// and dependents into b.
func readPostgresObjects(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error {
	filter, args := pairsIn(d, pgTableFilter, ts)
	for _, read := range []func(context.Context, Querier, string, []any, *snapshotBuilder) error{
		readPostgresIndexes, readPostgresForeignKeys, readPostgresChecks, readPostgresDependents, readPostgresSettings,
	} {
		if err := read(ctx, q, filter, args, b); err != nil {
			return err
		}
	}
	return nil
}

func readPostgresIndexes(ctx context.Context, q Querier, filter string, args []any, b *snapshotBuilder) error {
	return eachRow(ctx, q, fmt.Sprintf(pgIndexQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, method string
		var primary, unique, expr, valid, ready, nullsNotDistinct, constraint bool
		var cols, opts, pred, colls, include, classes sql.NullString
		if err := rows.Scan(&sch, &table, &primary, &unique, &cols, &name, &opts, &pred, &expr, &valid, &ready, &colls, &nullsNotDistinct, &constraint, &method, &include, &classes); err != nil {
			return err
		}
		t := b.table(sch, table)
		collations := pgKeyCollations(colls, t)
		if !valid {
			t.InvalidIndexes = append(t.InvalidIndexes, InvalidIndex{Name: name, Ready: ready})
		}
		switch {
		case expr:
			t.EngineIndexes = append(t.EngineIndexes, schema.EngineIndexRef{Name: name})
			return nil
		case primary:
			t.PrimaryKey = splitCols(cols)
			t.PrimaryKeyName = name
			t.PrimaryKeyCollations = collations
			return nil
		}
		if constraint {
			t.UniqueConstraints = append(t.UniqueConstraints, UniqueConstraint{Name: name, Index: name, Columns: splitCols(cols)})
		}
		orders, err := pgOrders(opts)
		if err != nil {
			return fmt.Errorf("sqlb/catalog: index %s: %w", name, err)
		}
		t.Indexes = append(t.Indexes, schema.Index{Name: name, Columns: splitCols(cols), Unique: unique, Orders: orders, Collations: collations, Where: pred.String,
			NullsNotDistinct: unique && nullsNotDistinct, Method: method, Include: splitCols(include), OpClasses: pgOpClasses(classes)})
		return nil
	})
}

// pgOpClasses reads the index query's operator classes: one entry per key,
// its name and whether it is the default for the key's type.
func pgOpClasses(s sql.NullString) []schema.OpClass {
	var out []schema.OpClass
	for _, e := range splitCols(s) {
		name, def, _ := strings.Cut(e, pgFlagSep)
		out = append(out, schema.OpClass{Name: name, Default: def == "t"})
	}
	return out
}

// pgKeyCollations reads the index query's key collations: one entry per key,
// "schema.name" and a visibility flag for a key that states a collation of
// its own, empty for one that does not. The visibility of each goes into
// t's VisibleCollations. It is nil when no key states one, which is what an
// index described without key collations means too.
func pgKeyCollations(s sql.NullString, t *Table) []string {
	entries := splitCols(s)
	var out []string
	for i, e := range entries {
		name, visible, ok := strings.Cut(e, pgFlagSep)
		if !ok {
			continue
		}
		if out == nil {
			out = make([]string, len(entries))
		}
		out[i] = name
		if visible == "t" {
			if t.VisibleCollations == nil {
				t.VisibleCollations = map[string]bool{}
			}
			t.VisibleCollations[name] = true
		}
	}
	return out
}

// pgFlagSep separates a key's collation or operator class from its flag in
// the index query's output: chr(30), which no identifier holds.
const pgFlagSep = "\x1e"

func readPostgresForeignKeys(ctx context.Context, q Querier, filter string, args []any, b *snapshotBuilder) error {
	return eachRow(ctx, q, fmt.Sprintf(pgForeignKeyQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, rsch, rtable, del, upd string
		var cols, rcols sql.NullString
		var validated bool
		if err := rows.Scan(&sch, &table, &name, &rsch, &rtable, &del, &upd, &cols, &rcols, &validated); err != nil {
			return err
		}
		onDel, ok1 := pgActions[del]
		onUpd, ok2 := pgActions[upd]
		if !ok1 || !ok2 {
			return fmt.Errorf("%w: %q, %q on %s", ErrUnknownAction, del, upd, name)
		}
		t := b.table(sch, table)
		t.ForeignKeys = append(t.ForeignKeys, schema.ForeignKey{
			Name: name, Columns: splitCols(cols), RefTable: rsch + "." + rtable, RefColumns: splitCols(rcols),
			OnDelete: onDel, OnUpdate: onUpd,
		})
		if !validated {
			t.NotValid = append(t.NotValid, name)
		}
		return nil
	})
}

func readPostgresChecks(ctx context.Context, q Querier, filter string, args []any, b *snapshotBuilder) error {
	err := eachRow(ctx, q, fmt.Sprintf(pgCheckQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, expr string
		var validated bool
		if err := rows.Scan(&sch, &table, &name, &expr, &validated); err != nil {
			return err
		}
		t := b.table(sch, table)
		t.Checks = append(t.Checks, schema.Check{Name: name, Expr: expr})
		if !validated {
			t.NotValid = append(t.NotValid, name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, t := range b.tables {
		slices.Sort(t.NotValid)
	}
	return nil
}

func readPostgresDependents(ctx context.Context, q Querier, filter string, args []any, b *snapshotBuilder) error {
	return eachRow(ctx, q, fmt.Sprintf(pgDependentsQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, col, kind, dsch, dtable, name string
		var attnum int
		if err := rows.Scan(&sch, &table, &attnum, &col, &kind, &dsch, &dtable, &name); err != nil {
			return err
		}
		k, ok := pgDependentKinds[kind]
		if !ok {
			return fmt.Errorf("sqlb/catalog: unknown dependent kind %q on %s.%s", kind, sch, table)
		}
		t := b.table(sch, table)
		t.Dependents = append(t.Dependents, Dependent{Column: col, Kind: k, Table: Key(dsch, dtable), Name: name})
		return nil
	})
}

// The indoption flags Postgres sets on an index key column.
const (
	pgIndOptionDesc       = 1
	pgIndOptionNullsFirst = 2
)

// pgOrders turns indoption's per-key flag words into key orders, stating the
// NULLS placement for every key because Postgres records one for every key.
func pgOrders(opts sql.NullString) ([]schema.KeyOrder, error) {
	words := splitCols(opts)
	if words == nil {
		return nil, nil
	}
	out := make([]schema.KeyOrder, len(words))
	for i, w := range words {
		n, err := strconv.Atoi(w)
		if err != nil {
			return nil, err
		}
		out[i] = schema.KeyOrder{Direction: schema.Ascending, Nulls: schema.NullsLast}
		if n&pgIndOptionDesc != 0 {
			out[i].Direction = schema.Descending
		}
		if n&pgIndOptionNullsFirst != 0 {
			out[i].Nulls = schema.NullsFirst
		}
	}
	return out, nil
}

// The MySQL key queries, checked against MySQL 8.4's own output.
const (
	// mysqlIndexQuery reads every index column in order; an expression key
	// part has no column_name, and its index is named rather than described. collation is A for
	// ascending, D for descending and NULL for a key that is not sorted, a
	// HASH or FULLTEXT one. MySQL has no partial indexes.
	mysqlIndexQuery = `SELECT table_schema, table_name, index_name, non_unique = 0, column_name, collation
		FROM information_schema.statistics
		WHERE table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') AND %s
		ORDER BY table_schema, table_name, index_name, seq_in_index`
	mysqlForeignKeyQuery = `SELECT k.table_schema, k.table_name, k.constraint_name, k.column_name,
			k.referenced_table_schema, k.referenced_table_name, k.referenced_column_name, r.delete_rule, r.update_rule
		FROM information_schema.key_column_usage k
		JOIN information_schema.referential_constraints r
			ON r.constraint_schema = k.constraint_schema AND r.constraint_name = k.constraint_name AND r.table_name = k.table_name
		WHERE k.referenced_table_name IS NOT NULL
			AND k.table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') AND %s
		ORDER BY k.table_schema, k.table_name, k.constraint_name, k.ordinal_position`
	// mysqlCheckQuery reads each CHECK constraint of a table, a column's
	// included, with its predicate as MySQL prints it, (`price` > 0). MySQL
	// has no NOT VALID; its NOT ENFORCED is not read, as on Postgres.
	mysqlCheckQuery = `SELECT tc.table_schema, tc.table_name, tc.constraint_name, cc.check_clause
		FROM information_schema.table_constraints tc
		JOIN information_schema.check_constraints cc
			ON cc.constraint_schema = tc.constraint_schema AND cc.constraint_name = tc.constraint_name
		WHERE tc.constraint_type = 'CHECK'
			AND tc.table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') AND %s
		ORDER BY tc.table_schema, tc.table_name, tc.constraint_name`
	// mysqlPrimaryIndex is the name MySQL gives every primary key's index.
	mysqlPrimaryIndex = "PRIMARY"
)

// readMySQLObjects reads the named tables' indexes, foreign keys, checks
// and dependents into b.
func readMySQLObjects(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error {
	if err := readMySQLKeys(ctx, q, d, ts, b); err != nil {
		return err
	}
	filter, args := pairsIn(d, [2]string{"tc.table_schema", "tc.table_name"}, ts)
	err := eachRow(ctx, q, fmt.Sprintf(mysqlCheckQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, expr string
		if err := rows.Scan(&sch, &table, &name, &expr); err != nil {
			return err
		}
		t := b.table(sch, table)
		t.Checks = append(t.Checks, schema.Check{Name: name, Expr: expr})
		return nil
	})
	if err != nil {
		return err
	}
	if err := readMySQLSettings(ctx, q, d, ts, b); err != nil {
		return err
	}
	return readMySQLDependents(ctx, q, d, ts, b)
}

// The MySQL dependents queries. MySQL keeps no dependency catalogue like
// pg_depend, so a named table's dependents are put together from what reads
// them: the views over it from view_table_usage, which names the table and
// never the columns a view uses, and the foreign keys referencing it, its own
// included, from key_column_usage by the referenced table.
const (
	mysqlViewQuery = `SELECT table_schema, table_name, view_schema, view_name
		FROM information_schema.view_table_usage
		WHERE %s
		ORDER BY view_schema, view_name`
	mysqlReferencingQuery = `SELECT r.referenced_table_schema, r.referenced_table_name, r.referenced_column_name,
			r.table_schema, r.table_name, r.constraint_name
		FROM information_schema.key_column_usage r
		WHERE r.referenced_table_name IS NOT NULL AND %s
		ORDER BY r.table_schema, r.table_name, r.constraint_name, r.ordinal_position`
)

// readMySQLDependents fills the named tables' Dependents, which on Postgres
// pg_depend lists and on MySQL are put together, read after the keys and
// checks they are partly derived from:
//
//   - each view over the table, as a dependent of the table as a whole
//     (Column empty), since MySQL does not say which columns it uses:
//     dropping one it uses succeeds and leaves the view broken (measured on
//     8.4);
//   - each foreign key referencing a column of the table, from another table
//     or its own;
//   - each of the table's own indexes on a column, the primary key's under
//     PRIMARY, and an expression index as a dependent of the table as a
//     whole: MySQL drops a dropped column from an index on it without a
//     word, narrowing (a, b) to (a) (measured);
//   - each of the table's own foreign keys on a column;
//   - each of its checks on every column the predicate names, found as MySQL
//     prints every column of a check, between backticks: MySQL drops a check
//     on a dropped column without a word too (measured).
//
// A generated column is not a dependent, as on Postgres: MySQL refuses to
// drop a column one uses (3108), so nothing is lost silently.
func readMySQLDependents(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error {
	filter, args := pairsIn(d, [2]string{"table_schema", "table_name"}, ts)
	err := eachRow(ctx, q, fmt.Sprintf(mysqlViewQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, vsch, view string
		if err := rows.Scan(&sch, &table, &vsch, &view); err != nil {
			return err
		}
		t := b.table(sch, table)
		t.Dependents = append(t.Dependents, Dependent{Kind: DependentView, Table: Key(vsch, view), Name: view})
		return nil
	})
	if err != nil {
		return err
	}
	filter, args = pairsIn(d, [2]string{"r.referenced_table_schema", "r.referenced_table_name"}, ts)
	err = eachRow(ctx, q, fmt.Sprintf(mysqlReferencingQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, col, fsch, ftable, name string
		if err := rows.Scan(&sch, &table, &col, &fsch, &ftable, &name); err != nil {
			return err
		}
		t := b.table(sch, table)
		t.Dependents = append(t.Dependents, Dependent{Column: col, Kind: DependentForeignKey, Table: Key(fsch, ftable), Name: name})
		return nil
	})
	if err != nil {
		return err
	}
	for _, t := range ts {
		tbl, ok := b.tables[t]
		if !ok {
			continue
		}
		tbl.Dependents = append(tbl.Dependents, mysqlOwnDependents(tbl)...)
		sortDependents(tbl)
	}
	return nil
}

// mysqlOwnDependents is what of a MySQL table's own, read already, uses one
// of its columns: its indexes, the primary key's among them, its foreign keys
// and its checks, as readMySQLDependents says.
func mysqlOwnDependents(t *Table) []Dependent {
	self := Key(t.Schema, t.Name)
	var out []Dependent
	on := func(kind DependentKind, name string, cols []string) {
		for _, c := range cols {
			out = append(out, Dependent{Column: c, Kind: kind, Table: self, Name: name})
		}
	}
	on(DependentIndex, mysqlPrimaryIndex, t.PrimaryKey)
	for _, ix := range t.Indexes {
		on(DependentIndex, ix.Name, ix.Columns)
	}
	for _, ix := range t.EngineIndexes {
		out = append(out, Dependent{Kind: DependentIndex, Table: self, Name: ix.Name})
	}
	for _, fk := range t.ForeignKeys {
		on(DependentForeignKey, fk.Name, fk.Columns)
	}
	for _, c := range t.Checks {
		for _, col := range t.Columns {
			if strings.Contains(c.Expr, "`"+strings.ReplaceAll(col.Name, "`", "``")+"`") {
				on(DependentCheck, c.Name, []string{col.Name})
			}
		}
	}
	return out
}

// sortDependents orders t's dependents as Dependent says, by column, the
// table as a whole first, then by kind, table and name, without repeats: a
// table's foreign key to itself is read both as its own and as referencing
// it.
func sortDependents(t *Table) {
	slices.SortFunc(t.Dependents, func(a, b Dependent) int {
		return cmp.Or(strings.Compare(a.Column, b.Column), strings.Compare(string(a.Kind), string(b.Kind)),
			strings.Compare(a.Table, b.Table), strings.Compare(a.Name, b.Name))
	})
	t.Dependents = slices.Compact(t.Dependents)
}

func readMySQLKeys(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error {
	type idx struct {
		sch, table, name string
		unique, expr     bool
		cols             []string
		orders           []schema.KeyOrder
	}
	var order []string
	byKey := map[string]*idx{}
	filter, args := pairsIn(d, [2]string{"table_schema", "table_name"}, ts)
	err := eachRow(ctx, q, fmt.Sprintf(mysqlIndexQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name string
		var unique bool
		var col, coll sql.NullString
		if err := rows.Scan(&sch, &table, &name, &unique, &col, &coll); err != nil {
			return err
		}
		k := sch + "\x00" + table + "\x00" + name
		x, ok := byKey[k]
		if !ok {
			x = &idx{sch: sch, table: table, name: name, unique: unique}
			byKey[k] = x
			order = append(order, k)
		}
		if !col.Valid {
			x.expr = true
			return nil
		}
		x.cols = append(x.cols, col.String)
		o := schema.KeyOrder{Direction: schema.Ascending}
		if coll.String == "D" {
			o.Direction = schema.Descending
		}
		x.orders = append(x.orders, o)
		return nil
	})
	if err != nil {
		return err
	}
	for _, k := range order {
		x := byKey[k]
		t := b.table(x.sch, x.table)
		if x.expr {
			t.EngineIndexes = append(t.EngineIndexes, schema.EngineIndexRef{Name: x.name})
			continue
		}
		if x.name == mysqlPrimaryIndex {
			t.PrimaryKey = x.cols
			continue
		}
		t.Indexes = append(t.Indexes, schema.Index{Name: x.name, Columns: x.cols, Unique: x.unique, Orders: x.orders})
	}
	type fk struct {
		sch, table string
		key        schema.ForeignKey
	}
	var fkOrder []string
	fks := map[string]*fk{}
	filter, args = pairsIn(d, [2]string{"k.table_schema", "k.table_name"}, ts)
	err = eachRow(ctx, q, fmt.Sprintf(mysqlForeignKeyQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, col, rsch, rtable, rcol, del, upd string
		if err := rows.Scan(&sch, &table, &name, &col, &rsch, &rtable, &rcol, &del, &upd); err != nil {
			return err
		}
		k := sch + "\x00" + table + "\x00" + name
		f, ok := fks[k]
		if !ok {
			f = &fk{sch: sch, table: table, key: schema.ForeignKey{
				Name: name, RefTable: rsch + "." + rtable, OnDelete: schema.Action(del), OnUpdate: schema.Action(upd),
			}}
			fks[k] = f
			fkOrder = append(fkOrder, k)
		}
		f.key.Columns = append(f.key.Columns, col)
		f.key.RefColumns = append(f.key.RefColumns, rcol)
		return nil
	})
	if err != nil {
		return err
	}
	for _, k := range fkOrder {
		f := fks[k]
		t := b.table(f.sch, f.table)
		t.ForeignKeys = append(t.ForeignKeys, f.key)
	}
	return nil
}

// mysqlModelledExtra is every word MySQL's EXTRA uses for an attribute a
// schema.Column holds: AUTO_INCREMENT is Identity, DEFAULT_GENERATED marks an
// expression Default, and STORED and VIRTUAL GENERATED are Generated.
var mysqlModelledExtra = []string{"auto_increment", "default_generated", "stored generated", "virtual generated"}

// mysqlUnmodelled is what MySQL's EXTRA, with the SRID the columns query
// appends, says of a column beyond mysqlModelledExtra, as MySQL prints it:
// "on update CURRENT_TIMESTAMP", "INVISIBLE", "SRID 4326". It keeps anything
// it does not recognise rather than listing what it knows, so an attribute a
// later server adds reads as unmodelled, never as nothing.
func mysqlUnmodelled(extra string) string {
	rest := extra
	for _, w := range mysqlModelledExtra {
		for {
			i := strings.Index(strings.ToLower(rest), w)
			if i < 0 {
				break
			}
			rest = rest[:i] + rest[i+len(w):]
		}
	}
	return strings.Join(strings.Fields(rest), " ")
}

// mysqlCatalogueDefault turns MySQL's COLUMN_DEFAULT and EXTRA into SQL text:
// a literal's value is unquoted there, so it is quoted here, and an
// expression, marked DEFAULT_GENERATED, is kept as MySQL printed it.
func mysqlCatalogueDefault(value *string, extra string) *string {
	if value == nil {
		return nil
	}
	if strings.Contains(strings.ToUpper(extra), "DEFAULT_GENERATED") {
		return value
	}
	quoted := "'" + strings.ReplaceAll(*value, "'", "''") + "'"
	return &quoted
}
