package migrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// MySQL makes every change kind with a plain statement, and commits each
// DDL statement on its own, so the runner runs every change but a data-only
// one alone and writes its ledger row after it (runner.go). A change is
// therefore one statement wherever MySQL has one, an ALTER TABLE being atomic
// on 8.4, so a run stopped between the statement and its row finds the change
// made or not made, never half made, and plans from the catalogue again:
//
//   - A column's nullability, type and comment change only by MODIFY COLUMN,
//     which restates the whole column. It is rendered from the column's
//     declaration, its CREATE TABLE definition and column clauses, the same
//     text CREATE TABLE and ADD COLUMN write, never from the catalogue: MySQL
//     prints an expression default as _utf8mb4\'x\', which does not restate
//     (measured on 8.4). So the planner makes one MODIFY per column and plan,
//     folding every difference of the column into it, its default's
//     included, much as SQLite folds a table's differences into one rebuild:
//     the kind is the first difference's and the detail lists every one. The
//     restatement carries the live collation when the declaration names none
//     and the column has another than the table's default, since MODIFY
//     without COLLATE gives the column the table's default, and is refused
//     while the database has a setting of the column, ON UPDATE
//     CURRENT_TIMESTAMP, INVISIBLE, an SRID (settings.go), that the definition
//     neither states nor stated before, which it would drop. A column whose
//     collation is the table's default is restated with none, as a versioned
//     file, which never read it, restates it, so the two modes write one
//     statement; and the change carries CheckCollation and CheckUnmodelled,
//     which read the column again before the statement and refuse it,
//     ErrColumnDrifted, when it is no longer what the plan read. Auto meets them only when the column
//     changed after it planned; a versioned file meets them whenever it was
//     changed outside the files, which it cannot see when it is written.
//   - A default alone is ALTER COLUMN SET DEFAULT with the declared text
//     (mysql.SetDefaultFrom) or DROP DEFAULT, which touch nothing else; MySQL
//     refuses SET DEFAULT on a JSON, TEXT, BLOB or GEOMETRY column in any
//     form (1101), so there a default is set by MODIFY, whose restatement
//     writes it in the expression form ('x') those types take
//     (render.ExpressionDefaults), and dropped by DROP DEFAULT, which they
//     take (both measured on 8.4).
//   - A table's comment is ALTER TABLE ... COMMENT.
//   - A foreign key or check is added by ADD CONSTRAINT after the check of the
//     rows, a check replaced and a constraint renamed by DROP and ADD in one
//     ALTER TABLE (MySQL renames a foreign key's own index with it, measured).
//   - An index is replaced by building the declared index under its
//     temporary name, then dropping the old and renaming the new in one ALTER
//     TABLE, so the table keeps an index throughout; a leftover under the
//     temporary name is dropped first, as on Postgres.
//
// MySQL never leaves an index invalid or a constraint NOT VALID, so rebuild
// index and validate constraint never arise.

// columnDifference is one difference of a MySQL column the planner folds into
// its column's one change.
type columnDifference struct {
	kind ChangeKind
	what string
	// effect is what the difference does to a release that does not know
	// it; check is its data check, nil for none.
	effect Effect
	check  checks
	// rewrites says MySQL rebuilds the table to make it.
	rewrites bool
}

// needModify records a difference of the MySQL column being compared that
// only MODIFY COLUMN makes.
func (p *planner) needModify(d columnDifference) { p.modify = append(p.modify, d) }

// mysqlNoSetDefault is the data types MySQL refuses ALTER COLUMN SET DEFAULT
// on, whatever the form of the default (1101): their default is an
// expression, which only a column definition takes. ALTER COLUMN DROP
// DEFAULT it takes on them.
var mysqlNoSetDefault = []string{
	"json", "tinytext", "text", "mediumtext", "longtext", "tinyblob", "blob", "mediumblob", "longblob",
	"geometry", "point", "linestring", "polygon", "multipoint", "multilinestring", "multipolygon", "geomcollection", "geometrycollection",
}

// mysqlCharacterTypes is the names of MySQL's character types, the ones a
// column's collation belongs to.
var mysqlCharacterTypes = []string{"char", "varchar", "tinytext", "text", "mediumtext", "longtext", "enum", "set"}

// planMySQLColumn ends the comparison of a MySQL column: the differences
// recorded since compareColumn began become one MODIFY COLUMN, or, when the
// default alone differs, SET DEFAULT or DROP DEFAULT.
func (p *planner) planMySQLColumn(t ownedTable, lt catalog.Table, c schema.Column, lc catalog.Column, cp string) {
	diffs, def := p.modify, p.defaultDiff
	p.modify, p.defaultDiff = nil, nil
	if def != nil && (len(diffs) > 0 || slices.Contains(mysqlNoSetDefault, lc.Type) && (def.kind == ChangeSetDefault || c.Nullable)) {
		diffs, def = append(diffs, *def), nil
	}
	ct, ok := t.def.(*ddl.CreateTableReady[mysql.Dialect])
	if (def != nil || len(diffs) > 0) && !ok {
		all := diffs
		if def != nil {
			all = append(all, *def)
		}
		p.refuse(cp, fmt.Sprintf("%s: the table can be created but not altered: changing a column needs the engine's own CREATE TABLE builder (%s), whose column definition the change restates, and this table is a %T", columnWhat(all), builderName(p.engine), t.def), nil)
		return
	}
	if def != nil {
		p.mysqlDefaultChange(ct, c, cp, *def)
		return
	}
	if len(diffs) == 0 {
		return
	}
	stated := p.statedColumnSettings(t.desc, lt, c.Name)
	if others := otherColumnSettings(lt, lc, stated); others != "" {
		p.refuse(cp, fmt.Sprintf("%s needs MODIFY COLUMN, which restates the column from its declaration and would drop what the database has that no definition states: %s; declare it, or change the column by hand", columnWhat(diffs), others), nil)
		return
	}
	spec, with, err := declaredColumn(ct, c.Name)
	// The table keeps the column's CHECK through MODIFY COLUMN, and a second
	// one of its name is refused (3822), so the restatement leaves it out.
	with = withoutColumnChecks(with)
	key := catalog.Key(t.desc.Schema, t.desc.Name)
	restated := checks{unmodelledCheck(key, c.Name, stated)}
	switch cc := p.collation; {
	case cc != nil:
		// The column's collation changes: the restatement states the
		// declared one, and its check accepts the one the plan changes it
		// from as well as that one.
		restated = append(restated, collationChangeCheck(key, c.Name, cc.from, cc.to))
	case mysqlCharacter(declaredType(p.engine, c)):
		collation := c.Collation
		if err == nil && collation == "" && catalog.HasStatedCollation(lc, lt) {
			collation = lc.Collation
			with = append(with, mysql.ColumnCollate(sqlb.Col[string](ct.Table(), c.Name), collation))
		}
		restated = append(restated, collationCheck(key, c.Name, collation))
	}
	var script ddl.Script
	if err == nil {
		script, err = mysql.AlterTable(ct.Table()).Clause(mysql.ModifyColumn(spec, with...)).Build()
	}
	if err != nil {
		p.refuse(cp, fmt.Sprintf("%s: the MODIFY COLUMN does not build: %v", columnWhat(diffs), err), nil)
		return
	}
	kinds := make([]ChangeKind, len(diffs))
	for i, d := range diffs {
		kinds[i] = d.kind
	}
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: foldedKind(kinds...), path: cp, table: ct.Table().Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), script: script,
		detail: "modify column, restating it from its declaration: " + columnWhat(diffs),
	}
	all := restated
	for _, d := range diffs {
		if d.effect == EffectBreaking {
			ch.effect = EffectBreaking
		}
		all = append(all, d.check...)
		ch.rewrites = ch.rewrites || d.rewrites
	}
	ch.check = all
	if g := p.mysqlGroup; g != nil && p.collation != nil {
		// The columns foreign keys join to this one change with it, under
		// one LOCK TABLES with foreign_key_checks off (plan_collation_fk.go):
		// every column's own checks first, then the keys' and the orphans'.
		ch.script = slices.Concat(g.setup, ch.script, g.script, g.teardown)
		ch.check = slices.Concat(restated, g.check, all[len(restated):], g.keys)
		ch.effect = EffectBreaking
		with := strings.Join(g.names, ", ")
		if with == "" {
			with = "every column joined to it, which has the collation already"
		}
		ch.detail += fmt.Sprintf("; with %s, joined by %s, under LOCK TABLES with foreign_key_checks off, since MySQL refuses either side changed alone (3780)", with, strings.Join(g.keyNames, ", "))
		p.groupsPlanned[g.id] = true
	}
	p.changes = append(p.changes, ch)
}

// mysqlDefaultChange plans SET DEFAULT to the declared default of a MySQL
// column whose default alone differs, or removes it. Removing is DROP DEFAULT
// on a NOT NULL column and SET DEFAULT NULL on a nullable one, because DROP
// DEFAULT leaves a nullable column with no default at all, so an INSERT that
// leaves it out fails under a strict sql_mode (1364), where the declaration,
// a nullable column with no default, is DEFAULT NULL on a new install; the
// catalogue reads the two alike (measured on 8.4). A nullable JSON, TEXT or
// BLOB column refuses SET DEFAULT NULL too (1101), and planMySQLColumn sends
// it to MODIFY COLUMN instead, which restates it with DEFAULT NULL.
func (p *planner) mysqlDefaultChange(ct *ddl.CreateTableReady[mysql.Dialect], c schema.Column, cp string, d columnDifference) {
	col := sqlb.Col[any](ct.Table(), c.Name)
	clause := mysql.DropDefault(col)
	if c.Nullable {
		clause = mysql.SetDefault[any](col, nil)
	}
	if d.kind == ChangeSetDefault {
		spec, _, err := declaredColumn(ct, c.Name)
		if err != nil {
			p.refuse(cp, fmt.Sprintf("%s (%s): %v", d.kind, d.what, err), nil)
			return
		}
		clause = mysql.SetDefaultFrom(spec)
	}
	script, err := mysql.AlterTable(ct.Table()).Clause(clause).Build()
	if err != nil {
		p.refuse(cp, fmt.Sprintf("%s (%s) does not build: %v", d.kind, d.what, err), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: d.kind, path: cp, table: ct.Table().Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: d.kind.String() + "; " + d.what, script: script,
	})
}

// mysqlCharacter reports whether a MySQL type spelling is a character type.
func mysqlCharacter(spelling string) bool {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(spelling)), "(")
	name, _, _ = strings.Cut(name, " ")
	return slices.Contains(mysqlCharacterTypes, name)
}

// columnWhat is a column's differences for a detail or a refusal: each kind
// with what differs.
func columnWhat(diffs []columnDifference) string {
	parts := make([]string, len(diffs))
	for i, d := range diffs {
		parts[i] = fmt.Sprintf("%s (%s)", d.kind, d.what)
	}
	return strings.Join(parts, "; ")
}

// alterMySQLType records the type change of column c for its column's
// MODIFY COLUMN: a widening of mysqlWidening's table keeps every
// value; any other change, allowed by Config.AllowTypeChange, is checked
// first by mysqlValuesConvert.
func (p *planner) alterMySQLType(c schema.Column, _, what string, widening catalog.TypeWidening) {
	switch widening {
	case catalog.WidensInPlace:
		p.needModify(columnDifference{kind: ChangeAlterType, what: "widens in place; " + what, effect: EffectAdditive})
	case catalog.WidensWithRewrite:
		p.needModify(columnDifference{kind: ChangeAlterType, what: "widens, MySQL copies the table; " + what, effect: EffectAdditive, rewrites: true})
	default:
		spelling := declaredType(p.engine, c)
		p.needModify(columnDifference{kind: ChangeAlterType, what: "converts every value, allowed by AllowTypeChange, each checked first, MySQL copies the table; " + what,
			effect: EffectBreaking, rewrites: true,
			check: mysqlValuesConvert(tableRef(p.tableBeingCompared).Qualified(p.cfg.Dialect), p.cfg.Dialect.QuoteIdent(c.Name), spelling)})
	}
}

// mysqlConvertTable is the temporary table mysqlValuesConvert copies a column
// into. A temporary table belongs to its session alone, and creating or
// dropping one commits nothing.
const mysqlConvertTable = "sqlb_convert"

// mysqlTableComment plans ALTER TABLE ... COMMENT for a MySQL table whose
// declared comment differs from the live one.
func (p *planner) mysqlTableComment(t schema.Table, path, declared, what string) {
	script, err := mysql.AlterTable(tableRef(t)).Clause(mysql.SetTableComment(declared)).Build()
	if err != nil {
		p.refuse(path, "the comment does not build as an ALTER TABLE ... COMMENT: "+err.Error(), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeComment, path: path, table: tableRef(t).Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: what, script: script,
	})
}

// planMySQLConstraint plans adding a foreign key or check, or replacing a
// check, on MySQL: ADD CONSTRAINT of the table's own declaration, after the
// check of the rows, and for a replace DROP CHECK and ADD CONSTRAINT in one
// ALTER TABLE, so the check is never missing and a stopped run finds the old
// one or the new one.
func (p *planner) planMySQLConstraint(c constraintChange) {
	ct, ok := c.t.def.(*ddl.CreateTableReady[mysql.Dialect])
	if !ok {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table can be created but not altered: adding a constraint needs the engine's own CREATE TABLE builder (%s), which carries the constraint, and this table is a %T", c.kind, c.why, builderName(p.engine), c.t.def), nil)
		return
	}
	con, err := findMySQLConstraint(ct, c.name)
	if err != nil {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table's CREATE TABLE holds no foreign key or check of this name, so nothing builds it", c.kind, c.why), nil)
		return
	}
	var clauses []mysql.AlterClause
	if c.kind == ChangeReplaceCheck {
		clauses = append(clauses, mysql.DropCheck(mysql.TableConstraint{Table: ct.Table(), Name: c.name}))
	}
	clauses = append(clauses, mysql.AddConstraint(con))
	script, err := mysql.AlterTable(ct.Table()).Clause(clauses[0], clauses[1:]...).Build()
	if err != nil {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the constraint does not build: %v", c.kind, c.why, err), nil)
		return
	}
	effect, check := c.effect(), p.rowsCheck(c)
	if c.check != nil && notEnforced(c.t.desc, c.name) {
		// It refuses nothing, so the rows are not read for it.
		effect, check = EffectAdditive, nil
	}
	p.constraintChanges = append(p.constraintChanges, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: c.kind, path: c.path, table: ct.Table().Qualified(p.cfg.Dialect),
		effect: effect, generation: int64(p.o.c.Generation), detail: c.kind.String() + ": " + c.why,
		script: script, check: check,
	})
}

// findMySQLConstraint is the declaration of the foreign key or check named
// name on a MySQL table: a mysql.ForeignKey or mysql.Check among its clauses,
// or a check declared through ddl.Check or ddl.OneOf, or inside its column
// (mysql.ColumnCheck), restated by mysql.CheckOf; errNoConstraintBuilder when
// it declares none.
func findMySQLConstraint(ct *ddl.CreateTableReady[mysql.Dialect], name string) (mysql.Constraint, error) {
	for _, cl := range ct.TableClauses() {
		var t schema.Table
		switch c := cl.(type) {
		case mysql.ForeignKeyClause:
			c.DescribeInto(&t)
			if len(t.ForeignKeys) == 1 && t.ForeignKeys[0].Name == name {
				return c, nil
			}
		case mysql.CheckClause:
			c.DescribeRendered(&t, render.NewInlineArgs(ct.Dialect()))
			if len(t.Checks) == 1 && t.Checks[0].Name == name {
				return c, nil
			}
		}
	}
	for _, con := range declaredChecks(ct.Constraints(), ct.TableClauses()) {
		if ref, ok := ddl.ConstraintRef(con); ok && ref.Name == name {
			return mysql.CheckOf(con), nil
		}
	}
	return nil, errNoConstraintBuilder
}

// renameMySQLConstraint renames the foreign key or check from to the
// declared one named to: MySQL renames neither, so it is DROP and ADD of the
// declaration in one ALTER TABLE, atomic, which for a foreign key also
// renames the index MySQL made for it (measured on 8.4).
func renameMySQLConstraint(def Table, lt catalog.Table, from, to string) (ddl.Script, error) {
	ct, ok := def.(*ddl.CreateTableReady[mysql.Dialect])
	if !ok {
		return nil, errNotAlterable
	}
	con, err := findMySQLConstraint(ct, to)
	if err != nil {
		return nil, err
	}
	old := mysql.TableConstraint{Table: ct.Table(), Name: from}
	drop := mysql.DropCheck(old)
	if slices.ContainsFunc(lt.ForeignKeys, func(fk schema.ForeignKey) bool { return fk.Name == from }) {
		drop = mysql.DropForeignKey(old)
	}
	return mysql.AlterTable(ct.Table()).Clause(drop, mysql.AddConstraint(con)).Build()
}

// errNoMySQLIndex is a declared MySQL index its CREATE TABLE does not carry
// as a CREATE INDEX, a key written inside CREATE TABLE, which has no
// statement to build under another name.
var errNoMySQLIndex = errors.New("migrate: the CREATE TABLE carries no CREATE INDEX of this name")

// mysqlIndexScript is a MySQL index change's statements: the leftover of an
// interrupted replace dropped first, then for a replace the declared index
// built under its temporary name and one ALTER TABLE dropping the old and
// renaming the new into place, or for a rename RENAME INDEX.
func mysqlIndexScript(ct *ddl.CreateTableReady[mysql.Dialect], c indexChange) (ddl.Script, error) {
	var carried *mysql.CreateIndexReady
	for _, ix := range ct.CarriedIndexes() {
		if ci, ok := ix.(*mysql.CreateIndexReady); ok && ci.IndexName() == c.name {
			carried = ci
		}
	}
	if carried == nil {
		return nil, errNoMySQLIndex
	}
	var out ddl.Script
	if c.leftover != "" {
		s, err := mysql.DropIndex(mysql.Index{Name: c.leftover}, ct.Table()).Build()
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	tmp := identifierLimits[render.DialectMySQL].temporaryIndexName(c.name)
	build, err := carried.Named(mysql.Index{Name: tmp}).BuildIndex(false)
	if err != nil {
		return nil, err
	}
	swap, err := mysql.AlterTable(ct.Table()).Clause(mysql.DropKey(mysql.TableConstraint{Table: ct.Table(), Name: c.name}),
		mysql.RenameIndex(mysql.Index{Name: tmp}, mysql.Index{Name: c.name})).Build()
	if err != nil {
		return nil, err
	}
	return append(append(out, build...), swap...), nil
}

// planMySQLIndex plans replacing a MySQL index (mysqlIndexScript); adding
// one is planCarriedIndex's.
func (p *planner) planMySQLIndex(c indexChange) {
	ct, ok := c.t.def.(*ddl.CreateTableReady[mysql.Dialect])
	if !ok {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table can be created but not altered: changing an index needs the engine's own CREATE TABLE builder (%s), which carries the index's statement, and this table is a %T", c.kind, c.why, builderName(p.engine), c.t.def), nil)
		return
	}
	script, err := mysqlIndexScript(ct, c)
	switch {
	case errors.Is(err, errNoMySQLIndex):
		p.refuse(c.path, fmt.Sprintf("%s (%s): it is a key written inside CREATE TABLE, which cannot be built under a temporary name beside the old one; carry it as a CREATE INDEX, declare it as the database has it, or under a new name", c.kind, c.why), nil)
		return
	case err != nil:
		p.refuse(c.path, fmt.Sprintf("%s (%s): the index does not build: %v", c.kind, c.why, err), nil)
		return
	}
	table := ct.Table().Qualified(p.cfg.Dialect)
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: c.kind, path: c.path, table: table,
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: indexDetail(c, false), script: script,
	}
	if c.desc != nil && c.desc.Unique {
		ch.effect, ch.check = EffectBreaking, duplicatesCheck(table, *c.desc)
	} else if c.desc == nil {
		ch.check = uniqueExprCheck(ct, table, c.name)
	}
	p.changes = append(p.changes, ch)
}

// renameMySQLIndex renames the index from to to with RENAME INDEX, one
// atomic ALTER TABLE.
func renameMySQLIndex(t sqlb.Table, from, to string) (ddl.Script, error) {
	return mysql.AlterTable(t).Clause(mysql.RenameIndex(mysql.Index{Name: from}, mysql.Index{Name: to})).Build()
}

// mysqlChange is the change that drops the target from lt on MySQL: DROP
// TABLE, DROP COLUMN, DROP INDEX, and for a constraint DROP FOREIGN KEY with
// the index MySQL made for it when no definition declares that index, DROP
// CHECK, or DROP INDEX of a UNIQUE key.
func (t dropTarget) mysqlChange(d render.Dialect, lt catalog.Table) (change, error) {
	var script ddl.Script
	var err error
	detail := t.kind.String()
	switch t.kind {
	case ChangeDropTable:
		script, err = mysql.DropTable(t.table).Build()
		detail += ", " + t.why() + "; " + rowsText(lt.EstimatedRows)
	case ChangeDropColumn:
		script, err = mysql.AlterTable(t.table).Action(ddl.DropColumn(sqlb.Col[any](t.table, t.name))).Build()
		detail += ", " + t.why() + "; the table holds " + rowsText(lt.EstimatedRows)
	case ChangeDropIndex:
		script, err = mysql.DropIndex(mysql.Index{Name: t.name}, t.table).Build()
		detail += ", " + t.why()
	case ChangeDropConstraint:
		con := mysql.TableConstraint{Table: t.table, Name: t.name}
		switch word := constraintWord(lt, t.name); word {
		case "foreign key":
			clauses := []mysql.AlterClause{mysql.DropForeignKey(con)}
			if t.ownIndex(lt) {
				clauses = append(clauses, mysql.DropKey(con))
				detail += " with the index MySQL made for it"
			}
			script, err = mysql.AlterTable(t.table).Clause(clauses[0], clauses[1:]...).Build()
			detail += ", " + t.why() + " " + word
		case "check":
			script, err = mysql.AlterTable(t.table).Clause(mysql.DropCheck(con)).Build()
			detail += ", " + t.why() + " " + word
		default:
			script, err = mysql.AlterTable(t.table).Clause(mysql.DropKey(con)).Build()
			detail += ", " + t.why() + " " + word
		}
	default:
		return change{}, fmt.Errorf("migrate: %s is not a drop", t.kind)
	}
	if err != nil {
		return change{}, err
	}
	return change{
		owner: t.owner, kind: RowChange, changeKind: t.kind, path: t.path, table: t.table.Qualified(d),
		effect: EffectBreaking, generation: t.generation, detail: detail, script: script,
	}, nil
}

// ownIndex reports whether lt holds an index named as the retired foreign key
// on exactly its columns, the one MySQL made for it, and the owner declares
// no index of that name: dropping the key leaves that index behind, which no
// definition would then account for.
func (t dropTarget) ownIndex(lt catalog.Table) bool {
	i := slices.IndexFunc(lt.ForeignKeys, func(fk schema.ForeignKey) bool { return fk.Name == t.name })
	if i < 0 {
		return false
	}
	declared := slices.ContainsFunc(t.on.desc.Indexes, func(ix schema.Index) bool { return ix.Name == t.name })
	return !declared && slices.ContainsFunc(lt.Indexes, func(ix schema.Index) bool {
		return ix.Name == t.name && slices.Equal(ix.Columns, lt.ForeignKeys[i].Columns)
	})
}

// textOf is expr cast to the engine's character type, to read a value as
// text in a data check: text on Postgres and SQLite, CHAR on MySQL, whose
// CAST has no text type.
func textOf(d render.Dialect, expr string) string {
	if render.DialectName(d) == render.DialectMySQL {
		return "CAST(" + expr + " AS CHAR)"
	}
	return "CAST(" + expr + " AS text)"
}

// addMySQLColumn is the MySQL columnAdder: ALTER TABLE ... ADD COLUMN through
// mysql.AddColumn, at the end of the table, with the column's clauses from
// the CREATE TABLE, its inline COMMENT among them.
func addMySQLColumn(def Table, c schema.Column, d render.Dialect) (ddl.Script, string, error) {
	ct, ok := def.(*ddl.CreateTableReady[mysql.Dialect])
	if !ok {
		return nil, "", errNotAlterable
	}
	spec, with, err := declaredColumn(ct, c.Name)
	if err != nil {
		return nil, "", err
	}
	script, err := mysql.AlterTable(ct.Table()).Clause(mysql.AddColumn(spec, with...)).Build()
	return script, ct.Table().Qualified(d), err
}
