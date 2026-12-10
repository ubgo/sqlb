package catalog

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ubgo/sqlb/render"
)

// Relation is the object [Relations] found holding a name in the namespace
// a table's or an index's name is made in. Schema is the schema it is in,
// always "main" on SQLite. Name is its name as the catalogue has it, which
// on SQLite may differ in case from the name asked, since SQLite compares
// names without case. Kind is what it is. Table is, for an index, the table
// it is on, in the same schema, and empty for anything else.
type Relation struct {
	Schema string
	Name   string
	Kind   RelationKind
	Table  string
}

// RelationKind is what kind of object a [Relation] is. It is a closed set
// the readers produce and nothing renders, named so a message can say it.
type RelationKind string

// The relation kinds: Postgres's relkinds, a partitioned table read as a
// table and a partitioned index as an index, and SQLite's table, index and
// view.
const (
	RelationTable            RelationKind = "table"
	RelationIndex            RelationKind = "index"
	RelationView             RelationKind = "view"
	RelationMaterializedView RelationKind = "materialized view"
	RelationSequence         RelationKind = "sequence"
	RelationForeignTable     RelationKind = "foreign table"
	RelationCompositeType    RelationKind = "composite type"
	RelationTOASTTable       RelationKind = "TOAST table"
)

// pgRelKinds maps pg_class's relkind to a RelationKind.
var pgRelKinds = map[string]RelationKind{
	"r": RelationTable, "p": RelationTable, "i": RelationIndex, "I": RelationIndex,
	"v": RelationView, "m": RelationMaterializedView, "S": RelationSequence,
	"f": RelationForeignTable, "c": RelationCompositeType, "t": RelationTOASTTable,
}

// pgRelationsQuery reads the relation holding each (schema, name) pair the
// filter names, and for an index the table it is on. The %s is the filter
// pairsIn renders.
const pgRelationsQuery = `SELECT n.nspname::text, c.relname::text, c.relkind::text, coalesce(t.relname::text, '')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_index i ON i.indexrelid = c.oid
		LEFT JOIN pg_class t ON t.oid = i.indrelid
		WHERE %s`

// sqliteRelationQuery reads the table, index or view holding a name in
// main, compared without case as SQLite compares names. A trigger is not
// read: SQLite keeps trigger names apart (measured: CREATE INDEX of a
// trigger's name succeeds).
const sqliteRelationQuery = `SELECT type, name, tbl_name FROM sqlite_master
		WHERE type IN ('table', 'index', 'view') AND name = ? COLLATE NOCASE`

// Relations reads which object holds each of names in the namespace where
// a CREATE TABLE or CREATE INDEX makes its name: on Postgres every relation
// of the name's schema (pg_class: tables, indexes, sequences, views,
// materialized views, foreign tables and composite types share it), and on
// SQLite every table, index and view of the database. Each name is "name",
// meaning the connection's default schema, or "schema.name", the first dot
// separating the two; [Key] builds one. The result holds an entry for each
// name some object holds, keyed by the name exactly as given; a name nothing
// holds is absent.
//
// It exists because an index name is not the table's own on those engines:
// CREATE INDEX IF NOT EXISTS of a name another table's index holds is
// skipped without an error, so a migration that only reads its own tables
// would believe it built an index it never did. MySQL keeps index names per
// table, so no other table's object can hold one, and it fails with
// render.ErrUnsupportedDialect, as does any other dialect.
func Relations(ctx context.Context, q Querier, d render.Dialect, names []string) (map[string]Relation, error) {
	switch name := render.DialectName(d); name {
	case render.DialectPostgres:
		return pgRelations(ctx, q, d, names)
	case render.DialectSQLite:
		return sqliteRelations(ctx, q, names)
	case render.DialectMySQL:
		return nil, fmt.Errorf("%w: MySQL keeps index names per table, so no other table's object holds one", render.ErrUnsupportedDialect)
	default:
		return nil, unsupported(name)
	}
}

// pgRelations is Relations on Postgres: one query for every name.
func pgRelations(ctx context.Context, q Querier, d render.Dialect, names []string) (map[string]Relation, error) {
	out := map[string]Relation{}
	if len(names) == 0 {
		return out, nil
	}
	var def sql.NullString
	if err := queryOne(ctx, q, postgresQueries.defaultSchema, nil, &def); err != nil {
		return nil, err
	}
	ts, asked := resolve(names, def.String)
	filter, args := pairsIn(d, [2]string{"n.nspname::text", "c.relname::text"}, ts)
	err := eachRow(ctx, q, fmt.Sprintf(pgRelationsQuery, filter), args, func(rows *sql.Rows) error {
		var r Relation
		var relkind string
		if err := rows.Scan(&r.Schema, &r.Name, &relkind, &r.Table); err != nil {
			return err
		}
		kind, ok := pgRelKinds[relkind]
		if !ok {
			return fmt.Errorf("sqlb/catalog: relation %q has relkind %q, which this package has no name for", r.Name, relkind)
		}
		r.Kind = kind
		for _, n := range asked[target{schema: r.Schema, name: r.Name}] {
			out[n] = r
		}
		return nil
	})
	return out, err
}

// sqliteRelations is Relations on SQLite: one query per name in main; a
// name in any other schema is not read, as Read reads only main.
func sqliteRelations(ctx context.Context, q Querier, names []string) (map[string]Relation, error) {
	out := map[string]Relation{}
	ts, asked := resolve(names, sqliteMainSchema)
	for _, t := range ts {
		if t.schema != sqliteMainSchema {
			continue
		}
		var typ, name, table string
		found := false
		err := eachRow(ctx, q, sqliteRelationQuery, []any{t.name}, func(rows *sql.Rows) error {
			if found {
				return nil
			}
			found = true
			return rows.Scan(&typ, &name, &table)
		})
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		r := Relation{Schema: sqliteMainSchema, Name: name, Kind: RelationKind(typ)}
		if r.Kind == RelationIndex {
			r.Table = table
		}
		for _, n := range asked[t] {
			out[n] = r
		}
	}
	return out, nil
}
