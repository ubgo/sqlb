package migrate

import (
	"fmt"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// A retired column the database keeps must not refuse the writes of the
// release that retired it. That release no longer names the column, so an
// INSERT leaves it out, and a column that is NOT NULL with no default then
// refuses every row: removing or splitting a required field broke every
// create until a run with Config.AllowDrop dropped the column. A run without
// AllowDrop therefore makes such a column nullable, keeping it and its data:
// Postgres ALTER COLUMN ... DROP NOT NULL, MySQL MODIFY COLUMN restating the
// column as the catalogue reads it, NULL, SQLite the table's rebuild, which
// carries the owner's retired columns so relaxed (carryLive). The change is
// additive: a release from before the retirement writes the column as it
// always did, and reads a NULL only in a row the new release wrote. A column
// with an identity or a generated expression is left alone, since an insert
// that leaves it out is given a value; one with a default likewise.

// relaxedRetiredWhat is the detail of the change that makes a kept retired
// column nullable.
const relaxedRetiredWhat = "retired and kept: live NOT NULL with no default, so an insert that leaves it out fails; made nullable until a run with Config.AllowDrop drops it"

// needsRelaxing reports whether the kept retired column lc refuses an insert
// that leaves it out.
func needsRelaxing(lc catalog.Column) bool {
	return refusesOmission(lc.Nullable, lc.Default != nil, lc.Identity, lc.Generated)
}

// refusesOmission reports whether a column so declared, live or folded from
// files, refuses an insert that leaves it out: NOT NULL, with nothing to
// give it a value.
func refusesOmission(nullable, hasDefault bool, identity schema.IdentityKind, generated schema.Generated) bool {
	return !nullable && !hasDefault && identity == schema.IdentityNone && generated == (schema.Generated{})
}

// relaxRetired plans making the retired column lc of t's live table lt
// nullable, on a run without Config.AllowDrop, when it refuses an insert
// that leaves it out; cp is its path.
func (p *planner) relaxRetired(t ownedTable, lt catalog.Table, lc catalog.Column, cp string) {
	if p.cfg.AllowDrop || !needsRelaxing(lc) {
		return
	}
	switch p.engine {
	case render.DialectPostgres:
		n := notNull{t: t.desc, column: lc.Name, check: notNullCheckName(t.desc.Name, lc.Name), d: p.cfg.Dialect}
		p.addNotNullStep(n, cp, ChangeDropNotNull, EffectAdditive, ChangeDropNotNull.String()+"; "+relaxedRetiredWhat, nil,
			func() (ddl.Script, error) { return n.dropNotNull(true, false) })
	case render.DialectSQLite:
		if why := sqliteCarryRefusal(lc, lt); why != "" {
			p.report(cp, "retired and kept NOT NULL with no default, so an insert that leaves it out fails; not made nullable: "+why)
			return
		}
		p.needRebuild(ChangeDropNotNull, cp, relaxedRetiredWhat, EffectAdditive, nil)
	case render.DialectMySQL:
		p.relaxMySQLRetired(t, lt, lc, cp)
	}
}

// relaxMySQLRetired makes the retired column lc nullable with MODIFY COLUMN,
// restating it as the catalogue reads it: its full type, its collation and
// its comment. MODIFY drops a setting it does not state, so a column holding
// one (settings.go) is reported and left as it is; the restatement
// carries CheckCollation and CheckUnmodelled, which read the column again
// before the statement, as every restating change does.
func (p *planner) relaxMySQLRetired(t ownedTable, lt catalog.Table, lc catalog.Column, cp string) {
	if others := otherColumnSettings(lt, lc, nil); others != "" || lc.ColumnType == "" {
		p.report(cp, fmt.Sprintf("retired and kept NOT NULL with no default, so an insert that leaves it out fails; not made nullable: MODIFY COLUMN would drop what the catalogue reads of it (%s)", others))
		return
	}
	table := tableRef(t.desc)
	col := sqlb.Col[any](table, lc.Name)
	var with []ddl.ColumnClause[mysql.Dialect]
	if lc.Collation != "" {
		with = append(with, mysql.ColumnCollate(sqlb.Col[string](table, lc.Name), lc.Collation))
	}
	if lc.Comment != "" {
		with = append(with, mysql.ColumnComment(sqlb.Col[string](table, lc.Name), lc.Comment))
	}
	spec := ddl.Column(col).As(ddl.RawType[any](lc.ColumnType)).Nullable()
	script, err := mysql.AlterTable(table).Clause(mysql.ModifyColumn(spec, with...)).Build()
	if err != nil {
		p.refuse(cp, fmt.Sprintf("%s (%s) does not build: %v", ChangeDropNotNull, relaxedRetiredWhat, err), nil)
		return
	}
	key := catalog.Key(t.desc.Schema, t.desc.Name)
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeDropNotNull, path: cp, table: table.Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: ChangeDropNotNull.String() + "; " + relaxedRetiredWhat,
		script: script, rewrites: true, check: checks{collationCheck(key, lc.Name, lc.Collation), unmodelledCheck(key, lc.Name, nil)},
	})
}
