package migrate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The changes the planner writes, and the order it runs them in. A change is
// rendered from what the author declared, never from SQL text the planner
// derives: CREATE TABLE is the table's own Build, and ADD COLUMN is the
// engine's own AddColumn over the column definition and the column clauses
// the CREATE TABLE holds, read back through ddl.CreateTableReady's readers.
// The planner decides which statement to write; ddl and the engines decide
// how it reads (ADR-0003).

// createTable plans the creation of a table the database does not have: its
// own Build, so the carried indexes are built with it. It is refused when
// another object holds the table's name or one its indexes are made under
// (createdNamesTaken).
func (p *planner) createTable(t ownedTable) {
	tp := tablePath(t.desc)
	if p.createdNamesTaken(t) {
		return
	}
	script, err := t.def.Build()
	if err != nil {
		p.refuse(tp, "the table does not build: "+err.Error(), nil)
		return
	}
	detail := fmt.Sprintf("%s, %d columns", ChangeCreateTable, len(t.desc.Columns))
	if n := len(t.desc.Indexes) + len(t.desc.EngineIndexes); n > 0 {
		detail += fmt.Sprintf(", %d indexes", n)
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeCreateTable, path: tp,
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: detail, script: script,
	})
	for _, ix := range p.saidTwice(t) {
		p.planIndex(indexChange{kind: ChangeAddIndex, t: t, name: ix.Name, desc: &ix, path: indexPath(tp, ix), why: "Postgres makes one of the constraints on the same key in a CREATE TABLE"})
	}
}

// addColumn plans the addition of a declared column a table does not have. A
// NOT NULL column with no default is refused on every engine before anything
// is rendered: the table may hold rows, and they would have no value for it.
// The statement is the engine's own ADD COLUMN, which needs the column's
// definition and clauses, so a table that is not the engine's CREATE TABLE
// builder can be created but not altered, and the refusal says so.
func (p *planner) addColumn(t ownedTable, c schema.Column, cp string) {
	if !c.Nullable && !catalog.HasDefault(c.Default) && c.Identity == schema.IdentityNone && c.Generated.Expr == "" {
		p.refuse(cp, "a NOT NULL column with no default cannot be added to a table that may have rows; give it a default, or make it nullable", nil)
		return
	}
	add, ok := columnAdders[p.engine]
	if !ok {
		return
	}
	script, table, err := add(t.def, c, p.cfg.Dialect)
	switch {
	case errors.Is(err, errNotAlterable):
		p.refuse(cp, fmt.Sprintf("the table can be created but not altered: adding a column needs the engine's own CREATE TABLE builder (%s), whose column definitions and clauses an ADD COLUMN takes, and this table is a %T", builderName(p.engine), t.def), nil)
		return
	case err != nil && p.engine == render.DialectSQLite && sqliteNeedsRebuild(err):
		p.needRebuild(ChangeAddColumn, cp, fmt.Sprintf("SQLite's ADD COLUMN cannot add it: %v", err), EffectAdditive, nil)
		return
	case err != nil:
		p.refuse(cp, "the column does not build as an ADD COLUMN: "+err.Error(), nil)
		return
	}
	rewrites, why := p.rewrites(t.desc, c)
	detail := ChangeAddColumn.String()
	if c.Nullable {
		detail += ", nullable"
	}
	if rewrites {
		detail += ", rewrites the table: " + why
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeAddColumn, path: cp, table: table,
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: detail, script: script, rewrites: rewrites,
	})
}

// rewrites reports whether adding c makes the engine rewrite the table, and
// why. Postgres fills a column with a non-volatile default from the catalogue
// and rewrites for a volatile one, which canonicalise measured; it computes an
// identity or a stored generated column for every row. MySQL adds a column
// with a literal default or CURRENT_TIMESTAMP in place and copies the table
// for any parenthesised expression default, measured on 8.4 with
// ALGORITHM=INSTANT; it computes a stored generated column for every row.
// SQLite adds only what it can without touching a row.
func (p *planner) rewrites(t schema.Table, c schema.Column) (bool, string) {
	switch {
	case p.engine == render.DialectSQLite:
		return false, ""
	case c.Identity != schema.IdentityNone:
		return true, "an identity numbers every row"
	case c.Generated.Expr != "" && c.Generated.Stored:
		return true, "a stored generated column is computed for every row"
	case !catalog.HasDefault(c.Default):
		return false, ""
	case p.engine == render.DialectMySQL:
		if strings.HasPrefix(strings.TrimSpace(c.Default), "(") {
			return true, "MySQL copies the table for an expression default"
		}
		return false, ""
	}
	r, ok := p.canon.rewrites[columnKey{table: catalog.Key(t.Schema, t.Name), column: c.Name}]
	if !ok {
		return true, "the default's volatility was not measured"
	}
	return r.rewrites, r.why
}

// errNotAlterable is a table an adder cannot alter, because it is not the
// engine's CREATE TABLE builder.
var errNotAlterable = errors.New("migrate: not the engine's CREATE TABLE builder")

// columnAdder renders ADD COLUMN for the declared column c of a table, with
// the column clauses its CREATE TABLE holds for it, and anything else the
// engine needs to write for the column as declared (Postgres's COMMENT ON),
// and names the table as the change locks it, quoted and qualified in dialect
// d. It returns errNotAlterable for a table that is not its engine's builder.
type columnAdder func(def Table, c schema.Column, d render.Dialect) (ddl.Script, string, error)

// columnAdders is the adder of every engine the ledger runs on.
var columnAdders = map[string]columnAdder{
	render.DialectPostgres: addPostgresColumn,
	render.DialectSQLite:   addSQLiteColumn,
	render.DialectMySQL:    addMySQLColumn,
}

// builderName is the CREATE TABLE builder an engine's tables must be to be
// altered.
func builderName(engine string) string {
	switch engine {
	case render.DialectSQLite:
		return "sqlite.CreateTable"
	case render.DialectMySQL:
		return "mysql.CreateTable"
	}
	return "pg.CreateTable"
}

// declaredColumn is the definition of the column named name in a CREATE TABLE
// and every column clause the statement holds for it, an identity, a
// generated expression or a collation, in the order given.
func declaredColumn[D render.Dialect](ct *ddl.CreateTableReady[D], name string) (ddl.ColumnSpec, []ddl.ColumnClause[D], error) {
	var spec ddl.ColumnSpec
	for _, s := range ct.ColumnSpecs() {
		if s.ColumnName() == name {
			spec = s
			break
		}
	}
	if spec == nil {
		return nil, nil, fmt.Errorf("migrate: the CREATE TABLE has no column %q", name)
	}
	var with []ddl.ColumnClause[D]
	for _, cl := range ct.TableClauses() {
		if cc, ok := cl.(ddl.ColumnClause[D]); ok && cc.Target() != nil && cc.Target().Name() == name {
			with = append(with, cc)
		}
	}
	return spec, with, nil
}

// sqliteNeedsRebuild reports whether a SQLite ADD COLUMN failed on one of
// the limits SQLite's ALTER TABLE has, which a table rebuild lifts.
func sqliteNeedsRebuild(err error) bool {
	return errors.Is(err, ddl.ErrAddNotNull) || errors.Is(err, ddl.ErrAddNonConstantDefault) ||
		errors.Is(err, ddl.ErrAddConstraint) || errors.Is(err, sqliteddl.ErrAddStored)
}

// creationOrder is the tables to create in foreign-key order: each after the
// tables among them it references, ties by schema and name, so the order
// never depends on how the owner listed them. A reference to a table outside
// the list is to one that exists already, or belongs to an owner planned
// before; a cycle among them, which no engine but SQLite could create, is
// broken by name, and the CREATE TABLE that cannot run fails at the server.
func creationOrder(tables []ownedTable) []ownedTable {
	key := func(t ownedTable) string { return ddl.RefTableName(t.desc.Schema, t.desc.Name) }
	index := map[string]int{}
	for i, t := range tables {
		index[key(t)] = i
	}
	order := topoOrder(len(tables), func(i, j int) bool {
		a, b := tables[i].desc, tables[j].desc
		return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name)) < 0
	}, func(i int) []int {
		var deps []int
		for _, fk := range tables[i].desc.ForeignKeys {
			if j, ok := index[refKey(tables[i].desc.Schema, fk.RefTable)]; ok && j != i {
				deps = append(deps, j)
			}
		}
		return deps
	})
	out := make([]ownedTable, len(order.sorted))
	for i, j := range order.sorted {
		out[i] = tables[j]
	}
	return out
}

// refKey is the reference name a foreign key's RefTable means from a table in
// schema s: a qualified name as it is, a bare one in the same schema as the
// declaring table, which is how ddl writes a reference to a table in a
// schema of its own.
func refKey(s, ref string) string {
	if strings.Contains(ref, ".") {
		return ref
	}
	return ddl.RefTableName(s, ref)
}

// ErrOwnerCycle is owners whose tables reference each other's both ways, so
// neither can be planned first: a run plans and applies one owner after
// another, and each owner's tables must exist before an owner whose foreign
// keys reference them. Move the tables that close the cycle into one owner.
var ErrOwnerCycle = errors.New("migrate: owners' foreign keys reference each other both ways")

// ownerOrder is the owners in the order a run plans them: each after every
// owner whose tables its foreign keys reference or its extensions extend,
// and every owner its Contribution.After names, ties by owner name, so the
// order never depends on how the application listed its contributions. Two
// owners that need each other first are ErrOwnerCycle, naming them.
func ownerOrder(owners []owned) ([]owned, error) {
	byTable := map[string]int{}
	byOwner := map[string]int{}
	for i, o := range owners {
		byOwner[o.c.Owner] = i
		for _, t := range o.tables {
			byTable[ddl.RefTableName(t.desc.Schema, t.desc.Name)] = i
		}
	}
	order := topoOrder(len(owners), func(i, j int) bool { return owners[i].c.Owner < owners[j].c.Owner }, func(i int) []int {
		var deps []int
		for _, t := range owners[i].tables {
			for _, fk := range t.desc.ForeignKeys {
				if j, ok := byTable[refKey(t.desc.Schema, fk.RefTable)]; ok && j != i {
					deps = append(deps, j)
				}
			}
		}
		for _, name := range owners[i].c.After {
			if j, ok := byOwner[name]; ok && j != i {
				deps = append(deps, j)
			}
		}
		deps = append(deps, enumDeps(owners, i)...)
		return append(deps, extensionDeps(owners, byTable, i)...)
	})
	if len(order.cycle) > 0 {
		names := make([]string, len(order.cycle))
		for i, j := range order.cycle {
			names[i] = owners[j].c.Owner
		}
		slices.Sort(names)
		return nil, fmt.Errorf("%w: %s", ErrOwnerCycle, strings.Join(names, ", "))
	}
	out := make([]owned, len(order.sorted))
	for i, j := range order.sorted {
		out[i] = owners[j]
	}
	return out, nil
}

// topology is a topological order of n items: every item once, each after
// the items it depends on, and the items left in a cycle, which are placed
// last, by the tie-break order, so sorted always holds every item.
type topology struct {
	sorted, cycle []int
}

// topoOrder orders n items so each comes after its deps, choosing among the
// items that are ready the one less puts first.
func topoOrder(n int, less func(i, j int) bool, deps func(i int) []int) topology {
	waits := make([]int, n)
	dependents := make([][]int, n)
	for i := range n {
		ds := slices.Clone(deps(i))
		slices.Sort(ds)
		ds = slices.Compact(ds)
		waits[i] = len(ds)
		for _, d := range ds {
			dependents[d] = append(dependents[d], i)
		}
	}
	var ready, sorted []int
	for i := range n {
		if waits[i] == 0 {
			ready = append(ready, i)
		}
	}
	byLess := func(a, b int) int {
		switch {
		case less(a, b):
			return -1
		case less(b, a):
			return 1
		}
		return 0
	}
	for len(ready) > 0 {
		slices.SortStableFunc(ready, byLess)
		i := ready[0]
		ready = ready[1:]
		sorted = append(sorted, i)
		for _, d := range dependents[i] {
			if waits[d]--; waits[d] == 0 {
				ready = append(ready, d)
			}
		}
	}
	var cycle []int
	for i := range n {
		if waits[i] > 0 {
			cycle = append(cycle, i)
		}
	}
	slices.SortStableFunc(cycle, byLess)
	return topology{sorted: append(sorted, cycle...), cycle: cycle}
}
