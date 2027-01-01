package ddl

import (
	"errors"
	"fmt"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// ErrDuplicateIndex is returned by Build for a CREATE TABLE carrying two
// indexes of one name. The second CREATE INDEX would fail at the server, or,
// when the table is IfNotExists and so every index is too, be skipped without
// a word, leaving the table without the index its description lists.
var ErrDuplicateIndex = errors.New("sqlb/ddl: CREATE TABLE carries two indexes of one name")

// CarriedIndex is an engine's CREATE INDEX carried by the CREATE TABLE of its
// table, so one value builds the table and its indexes and describes the table
// with them. pg, sqlite and mysql's CreateIndexReady implement it, each for its
// own dialect: the CarriedIndexOf marker is what makes a Postgres index on a
// SQLite table a compile error, as TableClauseOf does for a clause. It is named for what the table does with it, to keep it apart from mysql.TableIndex, an INDEX written inside the CREATE TABLE.
//
// An index must be on the statement's own table, by schema and name, and name
// only columns the statement defines; Build fails with ErrForeignColumn and
// ErrUnknownColumn otherwise, as it does for a constraint.
type CarriedIndex[D render.Dialect] interface {
	// CarriedIndexOf marks the index as the dialect's.
	CarriedIndexOf(D)
	// IndexName is the index's name, which a CREATE TABLE checks is not
	// carried twice.
	IndexName() string
	// TableNamer's ClauseTable is the table the index is on.
	TableNamer
	// ColumnNamer's NamedColumns is every column the index names, its keys
	// and any non-key columns; an expression key names none.
	ColumnNamer
	// BuildIndex renders the index, with IF NOT EXISTS (or the engine's
	// equivalent) when ifNotExists is true or the index already asked for it.
	BuildIndex(ifNotExists bool) (Script, error)
	// Describe is the schema.Index the statement creates, or an error
	// wrapping ErrNotDescribable for an index schema.Index has no place for.
	Describe() (schema.Index, error)
}

// UniqueKey is what a unique index lets one row hold: each key as SQL text
// that reads it from a row of the table, a column or an expression, under the
// collation the key states, without its order; the predicate of a partial
// index; and whether a NULL counts as a value. pg, sqlite and mysql's
// CreateIndexReady give theirs by UniqueKey, for a tool that looks for the
// rows a unique index would be refused over before it builds the index: an
// expression key has no place in the schema.Index Describe returns.
type UniqueKey struct {
	// Exprs is the keys, in order.
	Exprs []string
	// Where is a partial index's predicate, empty for none.
	Where string
	// NullsNotDistinct is true for a Postgres index declared NULLS NOT
	// DISTINCT.
	NullsNotDistinct bool
}

// Index adds indexes on the table, built after the CREATE TABLE in the order
// given and described with it. See CreateTableReady.Index.
func (c *CreateTable[D]) Index(ixs ...CarriedIndex[D]) *CreateTable[D] {
	n := c.core.derive()
	n.indexes = append(n.indexes, ixs...)
	return &CreateTable[D]{core: n}
}

// Index adds indexes on the table, built after the CREATE TABLE in the order
// given and described with it, so a table's indexes are declared where the
// table is and its description cannot leave them out.
//
// When the table is IfNotExists every index is built IfNotExists too. A second
// run of the script skips the table, and an index without the guard would then
// fail on itself; there is one coherent form, so the statement writes it
// rather than refusing and making the caller write it (ADR-0004's rule for
// option order). An index that is IfNotExists on a table that is not keeps its
// own choice.
func (c *CreateTableReady[D]) Index(ixs ...CarriedIndex[D]) *CreateTableReady[D] {
	n := c.core.derive()
	n.indexes = append(n.indexes, ixs...)
	return &CreateTableReady[D]{core: n}
}

// buildIndexes builds every carried index after checking it is one, belongs
// to the table, names only columns the table defines and does not repeat a
// name. It runs before the table is rendered, so a TableChecker handed the
// indexes' descriptions meets only indexes that build.
func (c createCore[D]) buildIndexes() (Script, error) {
	defined := make(map[string]bool, len(c.columns))
	for _, col := range c.columns {
		defined[col.ColumnName()] = true
	}
	names := make(map[string]bool, len(c.indexes))
	var out Script
	for _, ix := range c.indexes {
		if ix == nil {
			return nil, ErrZeroValue
		}
		// BuildIndex first: it refuses a nil or zero index before the
		// accessors below read it.
		s, err := ix.BuildIndex(c.ifNotExists)
		if err != nil {
			return nil, err
		}
		if on := ix.ClauseTable(); !sameTable(on, c.table) {
			return nil, fmt.Errorf("%w: an index on %s in CREATE TABLE %s", ErrForeignColumn, on.Name, c.table.Name)
		}
		for _, r := range ix.NamedColumns() {
			if !defined[r.Name()] {
				return nil, fmt.Errorf("%w: %s", ErrUnknownColumn, r.Name())
			}
		}
		if names[ix.IndexName()] {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateIndex, ix.IndexName())
		}
		names[ix.IndexName()] = true
		out = append(out, s...)
	}
	return out, nil
}

// describeIndexes adds the description of each carried index to t, in the
// order they were given. An index schema.Index has no place for, one with an
// expression key or a MySQL FULLTEXT index, is named in t.EngineIndexes
// rather than described: the index's own Describe reports ErrNotDescribable
// for it, and a description that called it something it is not would be
// wrong, while one that left it out entirely would let a tool comparing the
// table with a live database judge the index undeclared. What the index is
// Describe has in Settings. Any other error is the index's and fails the
// description.
func (c createCore[D]) describeIndexes(t *schema.Table) error {
	for _, ix := range c.indexes {
		if ix == nil {
			return ErrZeroValue
		}
		d, err := ix.Describe()
		if errors.Is(err, ErrNotDescribable) {
			t.EngineIndexes = append(t.EngineIndexes, schema.EngineIndexRef{Name: ix.IndexName()})
			continue
		}
		if err != nil {
			return err
		}
		t.Indexes = append(t.Indexes, d)
	}
	return nil
}
