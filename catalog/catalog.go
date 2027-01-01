// Package catalog reads what a live database has: the columns of the tables a
// caller names, with their types, nullability, defaults, identity, generated
// expressions, collations and comments, and their primary keys, indexes with
// their validity, foreign keys, checks and the objects that depend on them,
// beside the extensions the database has. It also holds the comparers that
// judge a declared default, partial-index predicate, collation, type, key
// order, referenced table or referential action against what a catalogue
// reported.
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
//     for foreign keys, 'c' for checks and which kinds it means for
//     dependents reads rows it does not mean.
//   - A collation is compared in one form. Postgres reports a column's
//     collation as schema.name, while a declaration names a collation found
//     through search_path bare; [SameCollation] brings both to the qualified
//     form, using whether the collation is visible on the search path.
//   - Only the standard library and the layers below: render for the
//     dialect's name and placeholders, schema for the index, key and
//     foreign-key shapes a description already uses, and exec for DBTX, the
//     interface sqlb.DBTX aliases. Never the root facade, and never a driver.
//   - It takes a [Querier], so the read runs on whatever the caller holds: a
//     pool, a pinned connection, or the transaction a migration applies its
//     change in.
//
// What is read on which engine. Postgres is read in full. MySQL adds to the
// columns, keys and foreign keys its comments, identity (AUTO_INCREMENT),
// generated columns, collations, checks, estimated rows, indexes with an
// expression key by name, what EXTRA says of a column that no schema.Column
// field holds (Column.Unmodelled), and a table's dependents, put together
// from view_table_usage, the foreign keys referencing it and its own indexes,
// keys and checks, since MySQL has no pg_depend; it has no index validity,
// NOT VALID constraint or extension to read. Left to a later phase is SQLite's
// identity (AUTOINCREMENT), which exists only in the CREATE TABLE text in
// sqlite_master. Read from that text already, since no pragma reports them:
// every CHECK of the element list, named by its CONSTRAINT or unnamed, with
// its predicate as written, every UNIQUE constraint with its name, every
// foreign key's name, a generated column's expression, and the COLLATE of
// every column definition, BINARY for a column that states none. SQLite names
// its expression indexes and keeps no comments, row estimates or anything
// Postgres-only.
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
// an empty Table. Extensions is every extension the database has installed,
// keyed by name, on Postgres; the other engines have none, and it is nil.
type Snapshot struct {
	DefaultSchema string
	Tables        map[string]Table
	Extensions    map[string]Extension
}

// Extension is one installed Postgres extension: the schema its objects were
// created in and its installed version, as pg_extension records them. A
// migration reads it to refuse an extension installed in another schema than
// declared, or below the version it needs, rather than creating it twice.
type Extension struct {
	Schema  string
	Version string
}

// Table is one table as the catalogue describes it. Schema is the schema it
// was found in, so a name given bare reads back qualified. Comment is the
// table's comment, empty for none. Charset and Collation are the table's
// default character set and collation on MySQL, information_schema's
// table_collation and the character set it belongs to, which a column that
// states no collation takes. SQLite has no table-level default, but every
// column that states no collation has BINARY, so a SQLite table's Collation
// is [SQLiteDefaultCollation] and its Charset empty; both are empty on
// Postgres, whose columns take the database's default. Compare a declared
// one with [SameCharset] and [SameTableCollation]. EstimatedRows is the engine's estimate of
// its row count, for a message about how long a change may take and never
// for a decision: Postgres's reltuples, MySQL's table_rows, and -1 where
// there is no estimate, on SQLite and for a Postgres table never vacuumed or
// analysed. Columns are in the table's own order. PrimaryKey is the key's
// columns in key order, nil for a table without one. PrimaryKeyName is the
// key's own name where it differs from table to table, Postgres's constraint
// name (widgets_pkey), which a table rename keeps and a migrator renames with
// the table; it is empty on MySQL, whose key is always PRIMARY, on SQLite,
// which names none, and for a table without a key.
//
// Indexes are every index on plain columns except the primary key's, each
// with its key orders, NULLS placement where the engine records one
// (Postgres) and a partial index's predicate in Where as the engine prints
// it. An index with an expression key is not among them, because
// schema.Index has no place for one and its column list alone would call it
// something it is not; it is named in EngineIndexes instead, which is how a
// declaration's schema.EngineIndexRef finds it. InvalidIndexes names every
// index, of either list, that Postgres has not finished building: a
// CREATE INDEX CONCURRENTLY that failed leaves one behind under its name,
// which is taken, and the planner must not use it. Such an index is still
// listed where its shape puts it.
//
// An index key that states a collation of its own, one its column does not
// have, has it in the index's Collations, one entry per key and empty for a
// key that compares as its column does; Collations is nil when no key states
// one. Postgres records the collation every key compares under (indcollation)
// and SQLite reports it (pragma_index_xinfo's coll), so a key is read as
// stating one exactly when it differs from its column's; a key that states
// its own column's collation reads as stating none, which means the same.
// PrimaryKeyCollations is the primary key's, the same way: SQLite lets a
// primary key's part state one, Postgres's grammar does not. MySQL's index
// keys take no collation, so both are always nil there. A Postgres key
// collation is qualified, "schema.name", and VisibleCollations holds each one
// the connection's search_path finds by its bare name, which is what lets a
// declaration name it bare; compare a declared key collation with
// [KeyCollationDifference], never as a string.
//
// UniqueConstraints says which unique indexes are a UNIQUE constraint's, on
// Postgres and SQLite ([UniqueConstraint]): the index is in Indexes as any
// other, and only this tells that it is dropped, renamed and replaced as a
// constraint. MySQL knows no difference between the two, and it is nil there.
//
// ForeignKeys carry RefTable as "schema.table" always; a SQLite key's Name is
// read from the CREATE TABLE text, empty for one given none. Checks are the
// table's CHECK constraints with the predicate as the engine prints it.
// NotValid names every check and foreign key waiting for its validation, one
// added NOT VALID whose VALIDATE has not run, so a migration validates it
// rather than adding it again. A constraint declared NOT ENFORCED (Postgres
// 18) is never in it: Postgres stores one as not validated but refuses to
// validate it, so it is not waiting for anything. Dependents are the objects that use the table or one of its
// columns (see [Dependent]).
//
// Settings is everything else the database has of the table and its objects, by
// the names a definition's statement has it under (schema.Setting), so the two
// compare: storage parameters, how a foreign key is deferred, a column's
// storage, the keys of an index schema.Index has no place for. One marked
// Default is what an object that states none has. Postgres's are read from
// pg_class, pg_index, pg_attribute and pg_constraint; SQLite's and MySQL's from
// the statement the engine keeps or prints, SHOW CREATE TABLE on MySQL, which
// needs SELECT on the table: where the connection may not, Settings is nil and
// SettingsUnread says why.
type Table struct {
	Schema         string
	Name           string
	Comment        string
	Charset        string
	Collation      string
	EstimatedRows  int64
	Columns        []Column
	PrimaryKey     []string
	PrimaryKeyName string
	// PrimaryKeyCollations and VisibleCollations: see the key collations
	// above.
	PrimaryKeyCollations []string
	VisibleCollations    map[string]bool
	Indexes              []schema.Index
	EngineIndexes        []schema.EngineIndexRef
	InvalidIndexes       []InvalidIndex
	UniqueConstraints    []UniqueConstraint
	ForeignKeys          []schema.ForeignKey
	Checks               []schema.Check
	NotValid             []string
	Dependents           []Dependent
	// Settings and SettingsUnread: see the settings above.
	Settings       []schema.Setting
	SettingsUnread string
}

// UniqueConstraint is one UNIQUE constraint of a table: a key that is part of
// the table's definition, where a CREATE UNIQUE INDEX is an object beside it.
// Postgres refuses DROP INDEX on one, and SQLite changes one only by making
// the table anew.
//
// Name is the constraint's, empty for one SQLite was given no name for. Index
// is the name of its index in Table.Indexes: the constraint's own on Postgres,
// sqlite_autoindex_<table>_<n> on SQLite, which makes one index for all the
// constraints on the same columns, so two may name one index, and none for a
// constraint on the primary key's columns, for which it is empty. Columns are
// the key's columns in order. Conflict is SQLite's ON CONFLICT action as
// written, upper-cased, empty for none: SQLite reports neither the name nor
// the action anywhere but in the CREATE TABLE text, which they are read from.
type UniqueConstraint struct {
	Name     string
	Index    string
	Columns  []string
	Conflict string
}

// InvalidIndex is an index Postgres does not use for queries, pg_index's
// indisvalid false. Ready is indisready: true when writes still maintain it,
// a build that failed while validating, and false when they do not, a build
// that failed before. Either way it is dropped and built again, never
// trusted; Ready only says how far the failed build got.
type InvalidIndex struct {
	Name  string
	Ready bool
}

// Dependent is an object that uses a table, or one of its columns, which a
// change to that table must account for: Postgres drops an index or check on
// a dropped column silently, and refuses the drop while a view or another
// table's foreign key uses it. Column is the column of the read table that
// is used, or empty when the object depends on the table as a whole (an
// expression index does both). Table is the relation the object belongs to,
// as "schema.table": the table an index or constraint is on, which for a
// foreign key from another table is that other table, and for a view the
// view itself. Name is the index's, the constraint's or the view's own name.
// One object using two columns is two dependents. They are ordered by
// column, the table as a whole first, then by kind, table and name.
type Dependent struct {
	Column string
	Kind   DependentKind
	Table  string
	Name   string
}

// DependentKind is what kind of object a [Dependent] is. It is a closed set
// the readers produce and nothing renders, named so a message can say it.
type DependentKind string

// The dependent kinds. DependentIndex includes the index behind a primary
// key, unique or exclusion constraint, under the constraint's name, which
// is the index's. A generated column is not a dependent: Postgres refuses to
// drop a column one uses, naming it, so nothing is lost silently.
const (
	DependentView       DependentKind = "view"
	DependentIndex      DependentKind = "index"
	DependentCheck      DependentKind = "check"
	DependentForeignKey DependentKind = "foreign key"
)

// Column is one column as the catalogue describes it. Type is the engine's
// own spelling, lower-cased, information_schema's data_type on Postgres and
// MySQL and the declared type on SQLite. ColumnType is the type with its
// length, precision and array marker, where Type has none: Postgres's
// format_type, "character varying(20)" or "integer[]" where Type is
// "character varying" or "array", and MySQL's column_type, lower-cased,
// "varchar(255)" where Type is "varchar"; empty on SQLite, whose Type is the
// declaration and already carries it. Compare a declared type with
// [CompareType], never as a string. Nullable is
// whether the engine lets the column hold NULL, which on SQLite follows its
// own primary-key rule (see [Read]) and on Postgres is false for every
// identity column, as schema describes one. Default is the default as SQL
// text, nil for none; Postgres and SQLite report SQL already and MySQL's
// unquoted literal is quoted here, so every engine's is SQL. Compare it by
// meaning with [CompareDefault], never as a string. Comment is the column's
// comment, empty for none.
//
// Identity is the engine supplying the value: a Postgres identity's kind,
// schema.IdentitySerial for a Postgres serial (a default drawn from a
// sequence the column owns), and schema.IdentityByDefault for a MySQL
// AUTO_INCREMENT. Generated is a generated column's expression as the engine
// prints it and whether it is stored; an identity, serial or generated column
// has no Default.
//
// Collation is the collation the column has, empty for a type that takes
// none: on Postgres always qualified, "schema.name", the database default
// included as "pg_catalog.default"; on MySQL the collation's name, which
// has no schema; and on SQLite the name the column's COLLATE gives, unquoted,
// the built-in BINARY, NOCASE and RTRIM upper-cased, or
// [SQLiteDefaultCollation] when the definition states none, on a column of
// any type, since SQLite applies a column's collation to every text value it
// compares. CollationVisible is whether Postgres finds that collation by
// its bare name through the connection's search_path, which is what lets a
// declaration name it bare; compare a declared collation with
// [SameCollation], never as a string.
//
// TypeCollation is, on Postgres, the collation the column's type gives a
// column that states none, qualified as Collation is: the database's
// default, pg_catalog.default, for text and the other built-in collatable
// types, the domain's own for a domain declared with a COLLATE, and empty
// for a type that takes none. It is what tells a collation the column's
// definition stated from the one its type brings: a column of a domain
// COLLATE "C" has the collation "C" while stating none. Always empty on
// MySQL and SQLite, whose types bring no collation of their own.
//
// TypeSchema is, on Postgres, the schema of the column's type when the type
// is not built in, an enum's, a domain's or an extension's, and empty for a
// pg_catalog type; always empty on MySQL and SQLite, whose types have no
// schema. ColumnType prints such a type bare when the search path finds it
// and qualified when it does not, so the two together say which type it is;
// [CompareType] reads both.
//
// Unmodelled is what the catalogue reads of the column that no schema.Column
// field holds, as the engine prints it, empty for none: on MySQL an
// ON UPDATE CURRENT_TIMESTAMP, INVISIBLE, a spatial column's SRID, and
// whatever else EXTRA says beyond AUTO_INCREMENT, an expression default and a
// generated column; always empty on Postgres and SQLite. A statement that
// restates the whole column from its declaration, MySQL's MODIFY COLUMN,
// would drop it, so a migration refuses to write one while it is set.
type Column struct {
	Name             string
	Type             string
	ColumnType       string
	Nullable         bool
	Default          *string
	Comment          string
	Identity         schema.IdentityKind
	Generated        schema.Generated
	Collation        string
	CollationVisible bool
	Unmodelled       string
	TypeSchema       string
	TypeCollation    string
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
// Nothing outside the named tables is inspected, with two exceptions. The
// objects that depend on a named table are named in its Dependents, a view
// or another table's foreign key included, without reading their shapes;
// and on SQLite a foreign key written REFERENCES t with no column list names
// t's primary key, which SQLite reports as NULL, so t's key columns are read
// to fill RefColumns. On Postgres the installed extensions are read whatever
// the tables, since they belong to the database rather than to a table.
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
