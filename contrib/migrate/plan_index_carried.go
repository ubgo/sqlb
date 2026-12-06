package migrate

import (
	"fmt"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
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
// A UNIQUE constraint written inside CREATE TABLE, named or not, has no
// CREATE INDEX to build, and phase 2 adds no key constraint on MySQL, so it
// is refused with ErrNotInPhase1 and the advice to carry it as a unique
// CREATE INDEX.
func (p *planner) planCarriedIndex(c indexChange) {
	build, table, err := carriedIndex[mysql.Dialect](c.t.def, c.name, true)
	switch {
	case err == errNotAlterable:
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table can be created but not altered: adding an index needs the engine's own CREATE TABLE builder (%s), which carries the index's statement, and this table is a %T", c.kind, c.why, builderName(p.engine), c.t.def), nil)
		return
	case err == errNoIndexBuilder:
		p.refuse(c.path, fmt.Sprintf("%s on %s (%s): it is a UNIQUE constraint of the table, which is not added to an existing table on %s; carry it as a unique CREATE INDEX on the table (Index) to have it added", c.kind, p.engine, c.why, p.engine), ErrNotInPhase1)
		return
	}
	script, err := build()
	if err != nil {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the index does not build: %v", c.kind, c.why, err), nil)
		return
	}
	qualified := table.Qualified(p.cfg.Dialect)
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: c.kind, path: c.path, table: qualified,
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: indexDetail(c, false), script: script,
	}
	if c.desc != nil && c.desc.Unique {
		ch.effect = EffectBreaking
		ch.check = duplicatesCheck(p.cfg.Dialect, qualified, *c.desc)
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
