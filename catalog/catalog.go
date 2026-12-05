// Package catalog reads what a live database has: the columns of the tables a
// caller names, with their types, nullability and defaults, and their primary
// keys, indexes and foreign keys. It also holds the two comparers that judge a
// declared default or partial-index predicate against the text a catalogue
// reprinted.
//
// It exists so that the tools which compare declared tables with a database
// read that database one way. contrib/vet checks a library's tables at boot
// and contrib/migrate plans the changes that bring a database to its
// definitions; a contrib module never depends on a sibling, so the readers
// live here, in the root, and both import them. They moved here from
// contrib/vet, which now reads through this package and keeps no SQL of its
// own.
//
// What stays true:
//
//   - [Read] reads only the tables it is given. A table no caller names is
//     never inspected, so a migration that reads its owner's tables never
//     reads, and never judges, anybody else's.
//   - Every read is the engine's own catalogue, one query per question, each
//     naming the rows it means: Postgres 18 added NOT NULL constraints to
//     pg_constraint as contype 'n', so a read that does not say contype 'f'
//     for foreign keys reads rows it does not mean.
//   - Only the standard library and the layers below: render for the
//     dialect's name and placeholders, schema for the index, key and
//     foreign-key shapes a description already uses, and exec for DBTX, the
//     interface sqlb.DBTX aliases. Never the root facade, and never a driver.
//   - It takes a [Querier], so the read runs on whatever the caller holds: a
//     pool, a pinned connection, or the transaction a migration applies its
//     change in.
//
// Known normalisations the readers will own, not yet done here: a column
// collation found through search_path is described unqualified by
// pg.ColumnCollate and reported as schema.name by Postgres, so a reader of
// collations must bring both to one form before they are compared. Collations
// are not read yet; the reader that adds them owns that rule.
//
// The package stays out of the root facade, as scan, schema and ddl do: its
// Table, Column, Read and Key would collide with, or read as, the query
// builder's sqlb.Table and sqlb.Col. It is imported directly.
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

// Querier is what the readers need from a database handle: one method, so a
// *sql.DB, a *sql.Conn and a *sql.Tx all satisfy it. A migration passes the
// transaction its change runs in, so what it reads is what that transaction
// sees; a boot check passes its pool.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Snapshot is what [Read] found. DefaultSchema is the connection's default
// schema, current_schema() on Postgres, DATABASE() on MySQL and "main" on
// SQLite, which a reference written without a schema means. Tables holds one
// entry per table name Read was given that the database has, keyed by that
// name exactly as given; a name the database does not have is absent, never
// an empty Table.
type Snapshot struct {
	DefaultSchema string
	Tables        map[string]Table
}

// Table is one table as the catalogue describes it. Schema is the schema it
// was found in, so a name given bare reads back qualified. Columns are in the
// table's own order. PrimaryKey is the key's columns in key order, nil for a
// table without one. Indexes are every index on plain columns except the
// primary key's, each with its key orders, NULLS placement where the engine
// records one (Postgres) and a partial index's predicate in Where as the
// engine prints it; an index with an expression key is left out, because
// schema.Index has no place for one and its column list alone would call it
// something it is not. ForeignKeys carry RefTable as "schema.table" always.
type Table struct {
	Schema      string
	Name        string
	Columns     []Column
	PrimaryKey  []string
	Indexes     []schema.Index
	ForeignKeys []schema.ForeignKey
}

// Column is one column as the catalogue describes it. Type is the engine's
// own spelling, lower-cased, information_schema's data_type on Postgres and
// MySQL and the declared type on SQLite. ColumnType is MySQL's column_type,
// the type with its length and precision, varchar(255) where Type is varchar,
// and empty on the other engines, whose Type already carries it. Nullable is
// whether the engine lets the column hold NULL, which on SQLite follows its
// own primary-key rule (see [Read]). Default is the default as SQL text, nil
// for none; Postgres and SQLite report SQL already and MySQL's unquoted
// literal is quoted here, so every engine's is SQL. Compare it by meaning
// with [CompareDefault], never as a string.
type Column struct {
	Name       string
	Type       string
	ColumnType string
	Nullable   bool
	Default    *string
}

// Key is the name a table is given to [Read] and kept under in
// Snapshot.Tables: the bare name when schemaName is empty, which means the
// connection's default schema, otherwise "schemaName.name".
func Key(schemaName, name string) string {
	if schemaName == "" {
		return name
	}
	return schemaName + "." + name
}

// ErrUnknownAction is returned when a catalogue reports a referential action
// this package has no name for, rather than reading it as another one.
var ErrUnknownAction = errors.New("sqlb/catalog: the catalogue reports an unknown referential action")

// Read reads the tables named in tables from the database q reaches. d says
// which catalogue to ask, by render.DialectName: Postgres, SQLite or MySQL;
// any other fails with render.ErrUnsupportedDialect. Each name is "table",
// meaning the connection's default schema, or "schema.table", the first dot
// separating the two; [Key] builds one. On SQLite the only schema is "main".
//
// Nothing outside the named tables is inspected, with one exception on SQLite:
// a foreign key written REFERENCES t with no column list names t's primary
// key, which SQLite reports as NULL, so t's key columns are read to fill
// RefColumns.
//
// A SQLite primary-key column's nullability is SQLite's rule, not the SQL
// standard's: it holds NULL unless it is declared NOT NULL, the table is
// STRICT or WITHOUT ROWID, or the key is the rowid itself
// (https://www.sqlite.org/lang_createtable.html). Postgres and MySQL make
// every primary-key column NOT NULL.
func Read(ctx context.Context, q Querier, d render.Dialect, tables []string) (Snapshot, error) {
	switch name := render.DialectName(d); name {
	case render.DialectPostgres:
		return readInformationSchema(ctx, q, d, tables, postgresQueries)
	case render.DialectMySQL:
		return readInformationSchema(ctx, q, d, tables, mysqlQueries)
	case render.DialectSQLite:
		return readSQLite(ctx, q, tables)
	default:
		return Snapshot{}, unsupported(name)
	}
}

// Tables lists every user table the database q reaches has, in every user
// schema, each as "schema.table". On Postgres and MySQL it is what
// information_schema.columns lists, so it includes views and leaves out a
// table the connecting role has no privilege on; on SQLite it is every table
// in main. It is for a check that reads a whole database, contrib/vet's
// catalogue; a migration names its own tables and never calls it.
func Tables(ctx context.Context, q Querier, d render.Dialect) ([]string, error) {
	var query string
	switch name := render.DialectName(d); name {
	case render.DialectPostgres:
		query = postgresQueries.tables
	case render.DialectMySQL:
		query = mysqlQueries.tables
	case render.DialectSQLite:
		query = sqliteAllTablesQuery
	default:
		return nil, unsupported(name)
	}
	var out []string
	err := eachRow(ctx, q, query, nil, func(rows *sql.Rows) error {
		var sch, table string
		if err := rows.Scan(&sch, &table); err != nil {
			return err
		}
		out = append(out, Key(sch, table))
		return nil
	})
	return out, err
}

func unsupported(name string) error {
	return fmt.Errorf("%w: the catalogue readers know postgres, sqlite and mysql, not %q", render.ErrUnsupportedDialect, name)
}

// target is one table to read, resolved against the default schema.
type target struct{ schema, name string }

// resolve turns the given names into the tables they mean, in first-seen
// order, and remembers which given names each one answers.
func resolve(names []string, defaultSchema string) ([]target, map[target][]string) {
	var order []target
	asked := map[target][]string{}
	for _, n := range names {
		t := target{schema: defaultSchema, name: n}
		if sch, table, ok := strings.Cut(n, "."); ok {
			t = target{schema: sch, name: table}
		}
		if _, seen := asked[t]; !seen {
			order = append(order, t)
		}
		asked[t] = append(asked[t], n)
	}
	return order, asked
}

// snapshotBuilder collects the tables one Read finds, by the table they are.
type snapshotBuilder struct {
	tables map[target]*Table
}

func newSnapshotBuilder() *snapshotBuilder {
	return &snapshotBuilder{tables: map[target]*Table{}}
}

// table is the Table being built for sch.name, made on first use.
func (b *snapshotBuilder) table(sch, name string) *Table {
	t := target{schema: sch, name: name}
	if b.tables[t] == nil {
		b.tables[t] = &Table{Schema: sch, Name: name}
	}
	return b.tables[t]
}

// snapshot keys every table found under each name it was asked by.
func (b *snapshotBuilder) snapshot(defaultSchema string, asked map[target][]string) Snapshot {
	s := Snapshot{DefaultSchema: defaultSchema, Tables: map[string]Table{}}
	for t, tbl := range b.tables {
		for _, n := range asked[t] {
			s.Tables[n] = *tbl
		}
	}
	return s
}

// eachRow runs query and calls fn per row, closing the rows and returning the
// first error from the query, a row, iteration or Close.
func eachRow(ctx context.Context, q Querier, query string, args []any, fn func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("sqlb/catalog: %w", err)
	}
	for rows.Next() {
		if err := fn(rows); err != nil {
			_ = rows.Close()
			return err
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

// queryOne reads the one row query returns into dest. No row is
// sql.ErrNoRows, as QueryRow would say; it is never expected of the queries
// that use it.
func queryOne(ctx context.Context, q Querier, query string, args []any, dest ...any) error {
	found := false
	err := eachRow(ctx, q, query, args, func(rows *sql.Rows) error {
		if found {
			return nil
		}
		found = true
		return rows.Scan(dest...)
	})
	if err == nil && !found {
		err = fmt.Errorf("sqlb/catalog: %w", sql.ErrNoRows)
	}
	return err
}
