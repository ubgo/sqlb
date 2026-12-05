package catalog

import (
	"context"
	"database/sql"
	"fmt"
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
type engineQueries struct {
	defaultSchema  string
	tables         string
	columns        string
	columnsFilter  [2]string
	quotedDefaults bool // MySQL reports a literal default unquoted
	keys           func(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error
}

// The Postgres queries. Each reads only user schemas: the system schemas,
// pg_toast and the pg_temp_N ones are excluded by prefix rather than by LIKE,
// so no escape character is involved. information_schema shows only columns
// the connecting role can access, so a table the role has no privilege on
// reads as absent. Every name is compared as text, so a driver never has to
// encode a parameter as information_schema's sql_identifier or as name.
var postgresQueries = engineQueries{
	defaultSchema: `SELECT current_schema()`,
	tables: `SELECT DISTINCT table_schema::text, table_name::text
		FROM information_schema.columns
		WHERE table_schema <> 'information_schema' AND left(table_schema, 3) <> 'pg_'
		ORDER BY 1, 2`,
	columns: `SELECT table_schema, table_name, column_name, lower(data_type), is_nullable = 'YES', column_default, '', ''
		FROM information_schema.columns
		WHERE table_schema <> 'information_schema' AND left(table_schema, 3) <> 'pg_' AND %s
		ORDER BY table_schema, table_name, ordinal_position`,
	columnsFilter: [2]string{"table_schema::text", "table_name::text"},
	keys:          readPostgresKeys,
}

// The MySQL queries, over every schema but the server's own.
var mysqlQueries = engineQueries{
	defaultSchema: `SELECT DATABASE()`,
	tables: `SELECT DISTINCT table_schema, table_name
		FROM information_schema.columns
		WHERE table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		ORDER BY 1, 2`,
	columns: `SELECT table_schema, table_name, column_name, lower(data_type), is_nullable = 'YES', column_default, extra, lower(column_type)
		FROM information_schema.columns
		WHERE table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') AND %s
		ORDER BY table_schema, table_name, ordinal_position`,
	columnsFilter:  [2]string{"table_schema", "table_name"},
	quotedDefaults: true,
	keys:           readMySQLKeys,
}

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

// readInformationSchema is Read on Postgres and MySQL: the default schema,
// then the named tables' columns, then their keys.
func readInformationSchema(ctx context.Context, q Querier, d render.Dialect, names []string, e engineQueries) (Snapshot, error) {
	var def sql.NullString
	if err := queryOne(ctx, q, e.defaultSchema, nil, &def); err != nil {
		return Snapshot{}, err
	}
	ts, asked := resolve(names, def.String)
	b := newSnapshotBuilder()
	if len(ts) == 0 {
		return b.snapshot(def.String, asked), nil
	}
	filter, args := pairsIn(d, e.columnsFilter, ts)
	err := eachRow(ctx, q, fmt.Sprintf(e.columns, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, typ, extra, colType string
		var nullable bool
		var dflt sql.NullString
		if err := rows.Scan(&sch, &table, &name, &typ, &nullable, &dflt, &extra, &colType); err != nil {
			return err
		}
		col := Column{Name: name, Type: typ, Nullable: nullable, ColumnType: colType}
		if dflt.Valid {
			v := dflt.String
			col.Default = &v
			if e.quotedDefaults {
				col.Default = mysqlCatalogueDefault(&v, extra)
			}
		}
		t := b.table(sch, table)
		t.Columns = append(t.Columns, col)
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	if err := e.keys(ctx, q, d, ts, b); err != nil {
		return Snapshot{}, err
	}
	return b.snapshot(def.String, asked), nil
}

// The Postgres key queries. Each was checked against Postgres 17's and 18's
// own output.
const (
	// pgIndexQuery reads every index with its key columns in order: INCLUDE
	// columns (beyond indnkeyatts) are not key columns, and an expression key
	// is attnum 0 and its index is skipped. indoption holds one flag word per
	// key column, bit 1 DESC and bit 2 NULLS FIRST; a partial index's
	// predicate is pg_get_expr of indpred, NULL for an index that is not.
	pgIndexQuery = `SELECT n.nspname, c.relname, i.indisprimary, i.indisunique,
			(SELECT string_agg(a.attname, chr(31) ORDER BY k.ord)
				FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
				WHERE k.ord <= i.indnkeyatts),
			x.relname,
			(SELECT string_agg(o.opt::text, chr(31) ORDER BY o.ord)
				FROM unnest(i.indoption::int2[]) WITH ORDINALITY AS o(opt, ord)
				WHERE o.ord <= i.indnkeyatts),
			pg_get_expr(i.indpred, i.indrelid)
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indrelid
		JOIN pg_class x ON x.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'
			AND NOT (0 = ANY (i.indkey::int2[])) AND %s
		ORDER BY n.nspname, c.relname, x.relname`
	// pgForeignKeyQuery reads each foreign key once, by contype 'f': Postgres
	// 18 also keeps NOT NULL constraints in pg_constraint, as contype 'n', and
	// the filter, not the join on the referenced table that happens to drop
	// every row without one, is what says which rows are meant. A partition's
	// copy of its parent's key has conparentid set and is skipped.
	pgForeignKeyQuery = `SELECT n.nspname, c.relname, con.conname, rn.nspname, rc.relname,
			con.confdeltype, con.confupdtype,
			(SELECT string_agg(a.attname, chr(31) ORDER BY k.ord)
				FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum),
			(SELECT string_agg(a.attname, chr(31) ORDER BY k.ord)
				FROM unnest(con.confkey) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.attnum)
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_class rc ON rc.oid = con.confrelid
		JOIN pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.contype = 'f' AND con.conparentid = 0
			AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_' AND %s
		ORDER BY n.nspname, c.relname, con.conname`
)

// pgTableFilter is the pair the Postgres key queries filter on, as text.
var pgTableFilter = [2]string{"n.nspname::text", "c.relname::text"}

// pgActions maps pg_constraint's action letters to schema's names.
var pgActions = map[string]schema.Action{
	"a": schema.NoAction, "r": schema.Restrict, "c": schema.Cascade, "n": schema.SetNull, "d": schema.SetDefault,
}

func splitCols(s sql.NullString) []string {
	if !s.Valid || s.String == "" {
		return nil
	}
	return strings.Split(s.String, columnSep)
}

func readPostgresKeys(ctx context.Context, q Querier, d render.Dialect, ts []target, b *snapshotBuilder) error {
	filter, args := pairsIn(d, pgTableFilter, ts)
	err := eachRow(ctx, q, fmt.Sprintf(pgIndexQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name string
		var primary, unique bool
		var cols, opts, pred sql.NullString
		if err := rows.Scan(&sch, &table, &primary, &unique, &cols, &name, &opts, &pred); err != nil {
			return err
		}
		orders, err := pgOrders(opts)
		if err != nil {
			return fmt.Errorf("sqlb/catalog: index %s: %w", name, err)
		}
		t := b.table(sch, table)
		if primary {
			t.PrimaryKey = splitCols(cols)
			return nil
		}
		t.Indexes = append(t.Indexes, schema.Index{Name: name, Columns: splitCols(cols), Unique: unique, Orders: orders, Where: pred.String})
		return nil
	})
	if err != nil {
		return err
	}
	return eachRow(ctx, q, fmt.Sprintf(pgForeignKeyQuery, filter), args, func(rows *sql.Rows) error {
		var sch, table, name, rsch, rtable, del, upd string
		var cols, rcols sql.NullString
		if err := rows.Scan(&sch, &table, &name, &rsch, &rtable, &del, &upd, &cols, &rcols); err != nil {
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
	// part has no column_name and makes its index skipped. collation is A for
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
	// mysqlPrimaryIndex is the name MySQL gives every primary key's index.
	mysqlPrimaryIndex = "PRIMARY"
)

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
		if x.expr {
			continue
		}
		t := b.table(x.sch, x.table)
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
