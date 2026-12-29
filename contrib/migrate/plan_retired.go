package migrate

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A retired column the database keeps must not refuse the writes of the
// release that retired it. That release no longer names the column, so an
// INSERT leaves it out, and a column that is NOT NULL with no default then
// refuses every row: removing or splitting a required field broke every
// create until a run with Config.AllowDrop dropped the column. A run without
// AllowDrop therefore makes such a column nullable, keeping it and its data:
// Postgres ALTER COLUMN ... DROP NOT NULL, MySQL MODIFY COLUMN restating the
// column as the catalogue reads it, NULL, SQLite the table's rebuild, which
// carries every retired column it keeps (carryRetired). The change is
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
	return !lc.Nullable && lc.Default == nil && lc.Identity == schema.IdentityNone && lc.Generated == (schema.Generated{})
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
		p.relaxMySQLRetired(t, lc, cp)
	}
}

// relaxMySQLRetired makes the retired column lc nullable with MODIFY COLUMN,
// restating it as the catalogue reads it: its full type, its collation and
// its comment. MODIFY drops what no definition models, so a column holding
// any of it (Unmodelled) is reported and left as it is; the restatement
// carries CheckCollation and CheckUnmodelled, which read the column again
// before the statement, as every restating change does.
func (p *planner) relaxMySQLRetired(t ownedTable, lc catalog.Column, cp string) {
	if lc.Unmodelled != "" || lc.ColumnType == "" {
		p.report(cp, fmt.Sprintf("retired and kept NOT NULL with no default, so an insert that leaves it out fails; not made nullable: MODIFY COLUMN would drop what the catalogue reads of it (%s)", lc.Unmodelled))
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
		script: script, rewrites: true, check: checks{collationCheck(key, lc.Name, lc.Collation), unmodelledCheck(key, lc.Name)},
	})
}

// sqliteCarryRefusal is why a SQLite rebuild cannot carry the retired column
// lc of lt as a nullable column of its live type, empty when it can: a
// column with a default, a collation other than the built-in three, or no
// declared type is not restated from the catalogue, and the rebuild then
// refuses to drop it as before.
func sqliteCarryRefusal(lc catalog.Column, lt catalog.Table) string {
	switch {
	case lc.Default != nil:
		return "it has a default, which the rebuild does not restate"
	case lc.Type == "":
		return "it has no declared type"
	case catalog.HasStatedCollation(lc, lt) && sqliteCollation(lc.Collation) == 0:
		return "its collation " + lc.Collation + " is not one of BINARY, NOCASE and RTRIM"
	case lc.Generated != (schema.Generated{}):
		return "it is generated"
	}
	return ""
}

// sqliteCollation is the built-in SQLite collation named name, zero for
// another.
func sqliteCollation(name string) sqliteddl.Collation {
	for c, n := range map[sqliteddl.Collation]string{sqliteddl.Binary: "BINARY", sqliteddl.NoCase: "NOCASE", sqliteddl.RTrim: "RTRIM"} {
		if strings.EqualFold(n, name) {
			return c
		}
	}
	return 0
}

// carryRetired adds to the rebuild of a SQLite table, declared by ct and
// described by desc, every column of the live table lt that the owner
// retired and the declaration lacks, as a nullable column of its live type
// with its collation, so the rebuild keeps it and its rows' values; a column
// it cannot restate (sqliteCarryRefusal) is left out, and the rebuild then
// refuses to drop it, as it does any undeclared column. A carried column is
// always nullable, which is what makes it safe to keep (the top of this
// file) and what a folded directory reads after any rebuild of the table.
// A named check of lt the declaration lacks that names a carried column is
// carried with it, as the catalogue reads its text: the rebuild would
// otherwise drop it, and refused to, so a retired column with a check, a
// length rule say, could not be kept or dropped. Under Config.AllowDrop the
// column's own drop takes the check with it, as SQLite's DROP COLUMN would.
// The check is judged by whether its text names the column, as columnInUse
// judges, which may carry a check that does not use it, never drop one that
// does.
func (p *planner) carryRetired(ct *ddl.CreateTableReady[sqliteddl.Dialect], desc schema.Table, lt catalog.Table) (*ddl.CreateTableReady[sqliteddl.Dialect], schema.Table) {
	retired := p.h.retired[tablePath(desc)+" column"]
	table := ct.Table()
	var carried []string
	for _, lc := range lt.Columns {
		if !slices.Contains(retired, lc.Name) || slices.ContainsFunc(desc.Columns, func(c schema.Column) bool { return c.Name == lc.Name }) || sqliteCarryRefusal(lc, lt) != "" {
			continue
		}
		ct = ct.Column(ddl.Column(sqlb.Col[any](table, lc.Name)).As(ddl.RawType[any](lc.Type)).Nullable())
		sc := schema.Column{Name: lc.Name, Raw: lc.Type, Nullable: true}
		if catalog.HasStatedCollation(lc, lt) {
			ct = ct.Clause(sqliteddl.ColumnCollate(sqlb.Col[string](table, lc.Name), sqliteCollation(lc.Collation)))
			sc.Collation = lc.Collation
		}
		desc.Columns = append(slices.Clone(desc.Columns), sc)
		carried = append(carried, lc.Name)
	}
	for _, lc := range lt.Checks {
		if lc.Name == "" || slices.ContainsFunc(desc.Checks, func(c schema.Check) bool { return c.Name == lc.Name }) ||
			!slices.ContainsFunc(carried, func(name string) bool { return strings.Contains(lc.Expr, name) }) {
			continue
		}
		text := lc.Expr
		ct = ct.Constraint(ddl.Check(ddl.TableConstraint{Table: table, Name: lc.Name}, expr.PredicateOf(func(*render.Args) string { return text })))
		desc.Checks = append(slices.Clone(desc.Checks), schema.Check{Name: lc.Name, Expr: lc.Expr})
	}
	return ct, desc
}
