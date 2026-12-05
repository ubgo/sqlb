package migrate

import (
	"errors"
	"fmt"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// addPostgresColumn is the Postgres columnAdder: ALTER TABLE ... ADD COLUMN
// through pg.AddColumn, with the column's identity, generated expression or
// collation from the CREATE TABLE.
func addPostgresColumn(def Table, name string, d render.Dialect) (ddl.Script, string, error) {
	ct, ok := def.(*ddl.CreateTableReady[pg.Dialect])
	if !ok {
		return nil, "", errNotAlterable
	}
	spec, with, err := declaredColumn(ct, name)
	if err != nil {
		return nil, "", err
	}
	script, err := pg.AlterTable(ct.Table()).Clause(pg.AddColumn(spec, with...)).Build()
	return script, ct.Table().Qualified(d), err
}

// postgresIndex is one index of a Postgres table as its declaration builds
// it: the CREATE INDEX the table's pg.CreateTable carries, or a UNIQUE
// constraint among its clauses, which Describe lists as a unique index.
// Every statement an index change runs is rendered from it or from pg's own
// DROP INDEX and ALTER INDEX ... RENAME TO, never from text the planner
// derives. Exactly one of carried and constraint is set.
type postgresIndex struct {
	// table is the table the index is on; the index lives in its schema.
	table sqlb.Table
	// carried is the CREATE INDEX the CREATE TABLE carries.
	carried ddl.CarriedIndex[pg.Dialect]
	// constraint is the UNIQUE constraint, added by ALTER TABLE.
	constraint pg.UniqueClause
}

// errNoIndexBuilder is a declared index the table's CREATE TABLE neither
// carries nor holds as a UNIQUE constraint, so nothing can build it.
var errNoIndexBuilder = errors.New("migrate: the CREATE TABLE declares no index or UNIQUE constraint of this name")

// errNotRenamable is an index that cannot be built under a temporary name:
// a UNIQUE constraint, which is added and dropped as a constraint, or a
// carried index that is not pg.CreateIndex's.
var errNotRenamable = errors.New("migrate: the index cannot be built under a temporary name")

// findPostgresIndex is the declaration of the index named name on a Postgres
// table: errNotAlterable when the table is not pg.CreateTable's builder, and
// errNoIndexBuilder when the builder declares no such index.
func findPostgresIndex(def Table, name string) (postgresIndex, error) {
	ct, ok := def.(*ddl.CreateTableReady[pg.Dialect])
	if !ok {
		return postgresIndex{}, errNotAlterable
	}
	for _, ix := range ct.CarriedIndexes() {
		if ix != nil && ix.IndexName() == name {
			return postgresIndex{table: ct.Table(), carried: ix}, nil
		}
	}
	for _, cl := range ct.TableClauses() {
		u, ok := cl.(pg.UniqueClause)
		if !ok {
			continue
		}
		var t schema.Table
		u.DescribeInto(&t)
		if len(t.Indexes) == 1 && t.Indexes[0].Name == name {
			return postgresIndex{table: ct.Table(), constraint: u}, nil
		}
	}
	return postgresIndex{}, errNoIndexBuilder
}

// build renders the index under name, its own or a temporary one: the
// carried CREATE INDEX with only the options it states (the planner never
// adds IF NOT EXISTS, so it never pairs it with CONCURRENTLY), or ALTER TABLE
// ... ADD CONSTRAINT for a UNIQUE constraint, which has no other name.
func (x postgresIndex) build(name string) (ddl.Script, error) {
	if x.carried == nil {
		if name != x.name() {
			return nil, errNotRenamable
		}
		return pg.AlterTable(x.table).Clause(pg.AddConstraint(x.constraint)).Build()
	}
	if name == x.name() {
		return x.carried.BuildIndex(false)
	}
	ci, ok := x.carried.(*pg.CreateIndexReady)
	if !ok {
		return nil, errNotRenamable
	}
	return ci.Named(pg.Index{Schema: x.table.Schema, Name: name}).BuildIndex(false)
}

// name is the index's declared name.
func (x postgresIndex) name() string {
	if x.carried != nil {
		return x.carried.IndexName()
	}
	var t schema.Table
	x.constraint.DescribeInto(&t)
	return t.Indexes[0].Name
}

// drop renders DROP INDEX of the index named name on the table,
// CONCURRENTLY when concurrently is true.
func (x postgresIndex) drop(name string, concurrently bool) (ddl.Script, error) {
	s := pg.DropIndex(pg.Index{Schema: x.table.Schema, Name: name})
	if concurrently {
		s = s.Concurrently()
	}
	return s.Build()
}

// rename renders ALTER INDEX from RENAME TO the declared name.
func (x postgresIndex) rename(from string) (ddl.Script, error) {
	return pg.RenameIndex(pg.Index{Schema: x.table.Schema, Name: from}, pg.Index{Name: x.name()}).Build()
}

// describeName is the index for a refusal: the builder that declares it.
func (x postgresIndex) describeName() string {
	if x.carried == nil {
		return "a UNIQUE constraint"
	}
	return fmt.Sprintf("a %T", x.carried)
}
