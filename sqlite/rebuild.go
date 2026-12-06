package sqlite

import (
	"errors"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
)

// ErrRebuildIncomplete is returned for a rebuild with no new definition or no
// column copied.
var ErrRebuildIncomplete = errors.New("sqlb/sqlite: a rebuild needs the old table, Into and at least one Copy")

// ErrRebuildSameName is returned for a rebuild whose new table has the old
// one's name; the new one is created alongside and renamed into place.
var ErrRebuildSameName = errors.New("sqlb/sqlite: the rebuilt table needs a name of its own until the rename")

// CopyPair is one column of a rebuild: the new table's column and the
// expression over the old table that fills it.
type CopyPair struct {
	to   ddl.ColumnRef
	from sqlb.SQLer
}

// CopyAs fills a column of the new table with e, an expression of the new
// column's own Go type over the old table, so a type change is only writable
// with a conversion that produces the new type: text to integer needs a cast
// returning int64.
func CopyAs[T any](to, e sqlb.Expr[T]) CopyPair { return CopyPair{to: to, from: e} }

// RebuildQuery is a table rebuild with no new definition yet.
type RebuildQuery struct{ old sqlb.Table }

// Rebuild starts the table rebuild SQLite's documentation gives for every
// change ALTER TABLE cannot make: a column's type, a constraint, a key. It
// creates the new table, copies the rows, drops the old one and renames the
// new one into its place, with foreign-key enforcement off for the duration.
func Rebuild(old sqlb.Table) *RebuildQuery { return &RebuildQuery{old: old} }

// Into gives the new table's definition. Its table must have another name,
// which the rebuild renames to the old one at the end. Indexes the definition
// carries, declared on that other name, are created after the old table is
// dropped and before the rename, so they may reuse the old indexes' names and
// end up on the renamed table.
func (x *RebuildQuery) Into(def *CreateTableReady) *RebuildStatement {
	return &RebuildStatement{old: x.old, def: def}
}

// IntoDeclared gives the new table's definition as its author declared it,
// under the old table's own name, and the temporary name tmp it is created
// under beside the old one. It is the form for a planner that brings a table
// to its declaration: the definition needs no second copy under another
// name, the rows are copied into tmp, the old table is dropped, tmp is
// renamed to the old name, and then the statements after the definition's
// CREATE TABLE and the indexes it carries run on the renamed table, under
// the names they were declared with. Copy takes columns of the declared
// table. A tmp that is empty or the old table's name is ErrRebuildSameName,
// and a definition of another table than old is ErrRebuildOtherTable.
func (x *RebuildQuery) IntoDeclared(def *CreateTableReady, tmp sqlb.Table) *RebuildStatement {
	return &RebuildStatement{old: x.old, def: def, tmp: tmp, declared: true}
}

// ErrRebuildOtherTable is returned by a rebuild IntoDeclared whose definition
// declares another table than the one rebuilt.
var ErrRebuildOtherTable = errors.New("sqlb/sqlite: a rebuild into its declaration needs the declaration of the table it rebuilds")

// RebuildStatement is a rebuild with its new definition.
type RebuildStatement struct {
	old sqlb.Table
	def *CreateTableReady
	// tmp is the name the declared table is created under, and declared is
	// true, when the rebuild was started with IntoDeclared.
	tmp      sqlb.Table
	declared bool
	copies   []CopyPair
	recreate []interface{ Build() (ddl.Script, error) }
}

// Copy says how each column of the new table is filled from the old one.
func (x *RebuildStatement) Copy(first CopyPair, more ...CopyPair) *RebuildStatement {
	c := *x
	c.copies = append(append(append([]CopyPair(nil), x.copies...), first), more...)
	return &c
}

// Recreate names the indexes, triggers and views on the old table, which the
// DROP removes and nothing brings back. The rebuild cannot find them without
// reading the database, which this package never does, so the caller lists
// them (a planner that reads the catalogue can fill the list itself);
// a rebuild that forgets one silently loses it, which is why the execution
// test compares sqlite_schema before and after.
func (x *RebuildStatement) Recreate(bs ...interface{ Build() (ddl.Script, error) }) *RebuildStatement {
	c := *x
	c.recreate = append(append([]interface{ Build() (ddl.Script, error) }(nil), x.recreate...), bs...)
	return &c
}

// Build renders the rebuild. It holds no BEGIN or COMMIT: its first and last
// statements, which turn foreign-key enforcement off and on, are marked
// OutsideTransaction, and a runner executes everything between them in one
// transaction. The foreign-key check before the end is MustReturnNoRows.
func (x *RebuildStatement) Build() (ddl.Script, error) {
	if x.def == nil || len(x.copies) == 0 || x.old.Name == "" {
		return nil, ErrRebuildIncomplete
	}
	newT := x.def.Table()
	var created ddl.Script
	var err error
	switch {
	case !x.declared:
		created, err = x.def.Build()
	case newT.Name != x.old.Name || newT.Schema != x.old.Schema:
		return nil, ErrRebuildOtherTable
	case x.tmp.Name == "" || x.tmp.Name == x.old.Name:
		return nil, ErrRebuildSameName
	default:
		created, err = x.def.BuildUnder(x.tmp)
	}
	if err != nil {
		return nil, err
	}
	// into is the table the rows are copied into: the definition's own, or
	// the temporary name a declared definition is created under.
	into := newT
	if x.declared {
		into = x.tmp
	} else if newT.Name == x.old.Name {
		return nil, ErrRebuildSameName
	}
	a := sqlb.NewInlineArgs(Dialect{})
	d := a.Dialect()
	names := make([]string, len(x.copies))
	exprs := make([]sqlb.SQLer, len(x.copies))
	for i, c := range x.copies {
		if c.to == nil || c.from == nil || c.to.Name() == "" {
			return nil, ddl.ErrNotAColumn
		}
		if !onTable(c.to, newT) {
			return nil, ddl.ErrForeignColumn
		}
		names[i] = d.QuoteIdent(c.to.Name())
		exprs[i] = c.from
	}
	var sel strings.Builder
	Select(exprs...).From(x.old).WriteSQL(&sel, a)
	if err := a.Err(); err != nil {
		return nil, err
	}
	off, _ := ForeignKeys(false).Build()
	on, _ := ForeignKeys(true).Build()
	// created is the CREATE TABLE and then the indexes the definition carries,
	// in that order (ddl.CreateTableReady.Build). The indexes go after the old
	// table is dropped: SQLite's index names are per schema, so the old
	// table's indexes of the same names would refuse them before that. A
	// definition under its own name has them on that name, so they run after
	// the rename; one under a name of its own has them on it, and the rename
	// carries them to the old name.
	out := ddl.Script{off[0], created[0]}
	out = append(out,
		ddl.Statement{SQL: "INSERT INTO " + d.QuoteIdent(into.Name) + " (" + strings.Join(names, ", ") + ") " + sel.String(), Transactional: true},
		ddl.Statement{SQL: "DROP TABLE " + d.QuoteIdent(x.old.Name), Transactional: true},
	)
	rename := ddl.Statement{SQL: "ALTER TABLE " + d.QuoteIdent(into.Name) + " " + kwRenameTo + " " + d.QuoteIdent(x.old.Name), Transactional: true}
	if x.declared {
		out = append(out, rename)
		out = append(out, created[1:]...)
	} else {
		out = append(out, created[1:]...)
		out = append(out, rename)
	}
	for _, b := range x.recreate {
		s, err := b.Build()
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	check, err := ForeignKeyCheck().Build()
	if err != nil {
		return nil, err
	}
	out = append(out, check[0], on[0])
	return out, nil
}
