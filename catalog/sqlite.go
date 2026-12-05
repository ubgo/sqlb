package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"

	"github.com/ubgo/sqlb/schema"
)

// The SQLite queries. SQLite has no information_schema; each question is a
// pragma table-valued function over one table, so a table is read by name and
// a name it does not have reads nothing. Only main is read: sqlb writes no
// attached database, and the internal sqlite_ tables are never anybody's.
const (
	// sqliteMainSchema is the schema name of SQLite's own database file.
	sqliteMainSchema = "main"
	// sqliteNoEstimate is EstimatedRows on SQLite, which keeps no estimate
	// of a table's rows short of counting them.
	sqliteNoEstimate = -1
	// sqliteAllTablesQuery is Tables on SQLite.
	sqliteAllTablesQuery = `SELECT schema, name FROM pragma_table_list
		WHERE schema = 'main' AND type = 'table' AND name NOT LIKE 'sqlite_%'
		ORDER BY name`
	// sqliteTableQuery reads strict and wr (WITHOUT ROWID) from
	// pragma_table_list, SQLite 3.37 or later, because both decide whether a
	// primary-key column may hold NULL.
	sqliteTableQuery = `SELECT "strict", wr FROM pragma_table_list
		WHERE schema = 'main' AND type = 'table' AND name NOT LIKE 'sqlite_%' AND name = ?`
	// sqliteColumnsQuery reads the columns in the table's order; pk is the
	// column's position in the primary key, 0 for none.
	sqliteColumnsQuery = `SELECT name, lower(type), "notnull", pk, dflt_value FROM pragma_table_info(?) ORDER BY cid`
	// sqlitePKIndexQuery counts the index SQLite made for a primary key. A
	// rowid table's key has one unless the key is the rowid itself, which is
	// the one case SQLite enforces NOT NULL without being told.
	sqlitePKIndexQuery = `SELECT count(*) FROM pragma_index_list(?) WHERE origin = 'pk'`
	// sqlitePKQuery reads a table's key columns in key order, for a foreign
	// key that references a table Read was not asked for.
	sqlitePKQuery = `SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`
	// sqliteIndexListQuery skips the primary key's own index, which is the
	// primary key.
	sqliteIndexListQuery = `SELECT name, "unique", partial FROM pragma_index_list(?) WHERE origin <> 'pk' ORDER BY name`
	// sqliteIndexInfoQuery reads the key columns with their direction; key = 0
	// rows are the rowid and other auxiliary columns, not keys.
	sqliteIndexInfoQuery = `SELECT name, "desc" FROM pragma_index_xinfo(?) WHERE key = 1 ORDER BY seqno`
	// sqliteIndexSQLQuery reads a partial index's CREATE INDEX as written,
	// which is the only place SQLite keeps its predicate.
	sqliteIndexSQLQuery   = `SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`
	sqliteForeignKeyQuery = `SELECT id, "table", "from", "to", on_delete, on_update FROM pragma_foreign_key_list(?) ORDER BY id, seq`
)

// readSQLite is Read on SQLite: each named table in main, one at a time.
func readSQLite(ctx context.Context, q Querier, names []string) (Snapshot, error) {
	ts, asked := resolve(names, sqliteMainSchema)
	b := newSnapshotBuilder()
	for _, t := range ts {
		if t.schema != sqliteMainSchema {
			continue
		}
		if err := readSQLiteTable(ctx, q, t.name, b); err != nil {
			return Snapshot{}, err
		}
	}
	// A foreign key written REFERENCES t with no column list names t's
	// primary key, and SQLite reports the referenced column as NULL.
	for _, tbl := range b.tables {
		for i := range tbl.ForeignKeys {
			f := &tbl.ForeignKeys[i]
			if !slices.Contains(f.RefColumns, "") {
				continue
			}
			key, err := sqliteKeyOf(ctx, q, b, f.RefTable[len(sqliteMainSchema)+1:])
			if err != nil {
				return Snapshot{}, err
			}
			f.RefColumns = key
		}
	}
	return b.snapshot(sqliteMainSchema, asked), nil
}

// sqliteKeyOf is a table's primary key: from the snapshot when it read the
// table, from the catalogue otherwise.
func sqliteKeyOf(ctx context.Context, q Querier, b *snapshotBuilder, table string) ([]string, error) {
	if t, ok := b.tables[target{schema: sqliteMainSchema, name: table}]; ok {
		return t.PrimaryKey, nil
	}
	var key []string
	err := eachRow(ctx, q, sqlitePKQuery, []any{table}, func(rows *sql.Rows) error {
		var c string
		if err := rows.Scan(&c); err != nil {
			return err
		}
		key = append(key, c)
		return nil
	})
	return key, err
}

// readSQLiteTable reads one table into b; a table main does not have adds
// nothing.
func readSQLiteTable(ctx context.Context, q Querier, name string, b *snapshotBuilder) error {
	var strict, wr, found bool
	err := eachRow(ctx, q, sqliteTableQuery, []any{name}, func(rows *sql.Rows) error {
		found = true
		return rows.Scan(&strict, &wr)
	})
	if err != nil || !found {
		return err
	}
	var pkIndexes int
	if err := queryOne(ctx, q, sqlitePKIndexQuery, []any{name}, &pkIndexes); err != nil {
		return err
	}
	keyEnforced := strict || wr || pkIndexes == 0
	t := b.table(sqliteMainSchema, name)
	t.EstimatedRows = sqliteNoEstimate
	type keyed struct {
		pos  int
		name string
	}
	var key []keyed
	err = eachRow(ctx, q, sqliteColumnsQuery, []any{name}, func(rows *sql.Rows) error {
		var c, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&c, &typ, &notnull, &pk, &dflt); err != nil {
			return err
		}
		col := Column{Name: c, Type: typ, Nullable: notnull == 0 && (pk == 0 || !keyEnforced)}
		if dflt.Valid {
			v := dflt.String
			col.Default = &v
		}
		t.Columns = append(t.Columns, col)
		if pk > 0 {
			key = append(key, keyed{pk, c})
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(key, func(i, j int) bool { return key[i].pos < key[j].pos })
	for _, k := range key {
		t.PrimaryKey = append(t.PrimaryKey, k.name)
	}
	if err := readSQLiteIndexes(ctx, q, t); err != nil {
		return err
	}
	return readSQLiteForeignKeys(ctx, q, t)
}

func readSQLiteIndexes(ctx context.Context, q Querier, t *Table) error {
	type listed struct {
		name            string
		unique, partial bool
	}
	var idxs []listed
	if err := eachRow(ctx, q, sqliteIndexListQuery, []any{t.Name}, func(rows *sql.Rows) error {
		var l listed
		if err := rows.Scan(&l.name, &l.unique, &l.partial); err != nil {
			return err
		}
		idxs = append(idxs, l)
		return nil
	}); err != nil {
		return err
	}
	for _, l := range idxs {
		var cols []string
		var orders []schema.KeyOrder
		expr := false
		if err := eachRow(ctx, q, sqliteIndexInfoQuery, []any{l.name}, func(rows *sql.Rows) error {
			var c sql.NullString
			var desc bool
			if err := rows.Scan(&c, &desc); err != nil {
				return err
			}
			if !c.Valid {
				expr = true
			}
			cols = append(cols, c.String)
			o := schema.KeyOrder{Direction: schema.Ascending}
			if desc {
				o.Direction = schema.Descending
			}
			orders = append(orders, o)
			return nil
		}); err != nil {
			return err
		}
		if expr {
			t.EngineIndexes = append(t.EngineIndexes, schema.EngineIndexRef{Name: l.name})
			continue
		}
		ix := schema.Index{Name: l.name, Columns: cols, Unique: l.unique, Orders: orders}
		if l.partial {
			var create sql.NullString
			if err := queryOne(ctx, q, sqliteIndexSQLQuery, []any{l.name}, &create); err != nil {
				return err
			}
			where, err := sqliteIndexPredicate(create.String)
			if err != nil {
				return fmt.Errorf("%w: %s", err, l.name)
			}
			ix.Where = where
		}
		t.Indexes = append(t.Indexes, ix)
	}
	return nil
}

func readSQLiteForeignKeys(ctx context.Context, q Querier, t *Table) error {
	byID := map[int]*schema.ForeignKey{}
	var ids []int
	if err := eachRow(ctx, q, sqliteForeignKeyQuery, []any{t.Name}, func(rows *sql.Rows) error {
		var id int
		var ref, from, del, upd string
		var to sql.NullString
		if err := rows.Scan(&id, &ref, &from, &to, &del, &upd); err != nil {
			return err
		}
		f, ok := byID[id]
		if !ok {
			f = &schema.ForeignKey{RefTable: Key(sqliteMainSchema, ref), OnDelete: schema.Action(del), OnUpdate: schema.Action(upd)}
			byID[id] = f
			ids = append(ids, id)
		}
		f.Columns = append(f.Columns, from)
		f.RefColumns = append(f.RefColumns, to.String)
		return nil
	}); err != nil {
		return err
	}
	sort.Ints(ids)
	for _, id := range ids {
		t.ForeignKeys = append(t.ForeignKeys, *byID[id])
	}
	return nil
}
