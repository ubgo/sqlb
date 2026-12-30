package migrate

import (
	"fmt"
	"slices"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// planCarriedIndex plans ChangeAddIndex on MySQL: the index's own CREATE
// INDEX, as the table's CREATE TABLE builder carries it (an owned table's
// Index, or an extension's index), which is how a plugin's index on another
// owner's table reaches an existing database. MySQL commits DDL implicitly,
// so it runs alone with its row written after it, and is built with the
// engine's IF NOT EXISTS, a SkipIf query on the catalogue: a run stopped
// between the index and its row finds the index and skips it, and the change
// is safe to repeat. A unique index is checked for duplicate keys first, as
// on Postgres. (SQLite adds its carried index through planSQLiteIndex, in
// the change's transaction.)
//
// A key written inside CREATE TABLE has no CREATE INDEX to build: a UNIQUE
// constraint, named (mysql.Unique) or not (mysql.UnnamedUnique, an inline
// UNIQUE column), or a TableIndex or TableFulltext. It is added by ALTER
// TABLE ... ADD of the table's own declaration of the key (tableKey), the
// text CREATE TABLE writes for it, so a named key gets its declared name and
// an unnamed one the name MySQL gives it on that table, its first column, or
// with _2, _3 when that is taken, as every older install got it; the plan
// matches it by its columns either way. It runs alone with its row after, and
// a run stopped between the two finds the key and plans nothing for it, so
// it is safe to repeat. A unique key is checked for duplicate keys first, the
// same check as a unique CREATE INDEX, which names one duplicated key, its
// table and its columns, before MySQL's own refusal (1062, "Duplicate entry
// 'x' for key 't.k'", measured on 8.4) could arise.
func (p *planner) planCarriedIndex(c indexChange) {
	build, table, err := carriedIndex[mysql.Dialect](c.t.def, c.name, true)
	detail := indexDetail(c, false)
	switch err {
	case errNotAlterable:
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table can be created but not altered: adding an index needs the engine's own CREATE TABLE builder (%s), which carries the index's statement, and this table is a %T", c.kind, c.why, builderName(p.engine), c.t.def), nil)
		return
	case errNoIndexBuilder:
		ct := c.t.def.(*ddl.CreateTableReady[mysql.Dialect])
		key, ok := tableKey(ct, c)
		if !ok {
			p.refuse(c.path, fmt.Sprintf("%s (%s): the table's CREATE TABLE carries no index and declares no key of this name, so nothing builds it", c.kind, c.why), nil)
			return
		}
		build = func() (ddl.Script, error) {
			return mysql.AlterTable(ct.Table()).Clause(mysql.AddConstraint(key)).Build()
		}
		detail = "add the key the table declares, by ALTER TABLE ... ADD: " + c.why
		if c.name == "" {
			detail = "add the unnamed unique key the table declares, by ALTER TABLE ... ADD, named by MySQL after its first column: " + c.why
		}
	}
	script, err := build()
	if err != nil {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the index does not build: %v", c.kind, c.why, err), nil)
		return
	}
	qualified := table.Qualified(p.cfg.Dialect)
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: c.kind, path: c.path, table: qualified,
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: detail, script: script,
	}
	if c.desc != nil && c.desc.Unique {
		ch.effect = EffectBreaking
		ch.check = duplicatesCheck(qualified, *c.desc)
	} else if c.desc == nil {
		ch.check = uniqueExprCheck(c.t.def, qualified, c.name)
	}
	p.changes = append(p.changes, ch)
}

// carriedIndex finds the index named name among those def, an engine's CREATE
// TABLE builder, carries, and returns what builds it, with ifNotExists, and
// the table: errNotAlterable for another Table, errNoIndexBuilder when no
// carried index has the name (the index is a constraint of the table, or an
// unnamed key).
func carriedIndex[D render.Dialect](def Table, name string, ifNotExists bool) (func() (ddl.Script, error), sqlb.Table, error) {
	ct, ok := def.(*ddl.CreateTableReady[D])
	if !ok {
		return nil, sqlb.Table{}, errNotAlterable
	}
	for _, ix := range ct.CarriedIndexes() {
		if ix != nil && name != "" && ix.IndexName() == name {
			return func() (ddl.Script, error) { return ix.BuildIndex(ifNotExists) }, ct.Table(), nil
		}
	}
	return nil, ct.Table(), errNoIndexBuilder
}

// tableKey is the key clause of ct, a MySQL CREATE TABLE, that declares the
// index c adds: a unique key, a TableIndex or a TableFulltext of c's name, or
// for an unnamed unique key (c.name empty) the unnamed one on c's columns;
// false when the table declares none.
func tableKey(ct *ddl.CreateTableReady[mysql.Dialect], c indexChange) (mysql.KeyClause, bool) {
	for _, cl := range ct.TableClauses() {
		k, ok := cl.(mysql.KeyClause)
		if !ok {
			continue
		}
		var t schema.Table
		k.DescribeInto(&t)
		for _, ix := range t.Indexes {
			if ix.Name == c.name && (c.name != "" || c.desc != nil && ix.Unique && slices.Equal(ix.Columns, c.desc.Columns)) {
				return k, true
			}
		}
		for _, ix := range t.EngineIndexes {
			if c.name != "" && ix.Name == c.name {
				return k, true
			}
		}
	}
	return mysql.KeyClause{}, false
}
