package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// A column's default and its nullability are changed on Postgres as below
// (spec 7.4), on SQLite by the table's rebuild (plan_sqlite.go) and on MySQL
// by MODIFY COLUMN or ALTER COLUMN (plan_mysql.go), after the same check for
// a NULL.
//
// A default is compared by meaning (catalog.CompareDefault). Two literals, or
// a default on one side only, are judged, and a difference is SET DEFAULT or
// DROP DEFAULT. An expression is printed by the engine in a form of its own
// (now() + interval '1 day' comes back as (now() + '1 day'::interval)), so a
// live expression that only may differ from the declared one is never acted
// on for that alone: SET DEFAULT runs only when the declared text differs
// from the text the owner's recorded state holds, that is when the definition
// changed (decision A5). Adopting a column whose expression may differ is
// reported once, for a person to look at.
//
// DROP NOT NULL is one change. SET NOT NULL is three, each its own
// transaction, so the table is never locked while every row is read:
//
//  1. a check of the rows for a NULL, refused with an example row, then ADD
//     CONSTRAINT <temporary> CHECK (col IS NOT NULL) NOT VALID, which takes
//     its strong lock only briefly and refuses a NULL from then on;
//  2. VALIDATE CONSTRAINT, which reads every row under a lock that lets
//     writes through;
//  3. SET NOT NULL, which Postgres proves from the validated check without
//     reading the rows (measured on 17 and 18), then DROP CONSTRAINT, as two
//     statements: in one ALTER TABLE the check could be dropped before SET
//     NOT NULL looked for it.
//
// A run that stops between them leaves the temporary check, NOT VALID or
// valid. The next run plans from the catalogue and starts at the step the
// check shows; a check left on a column the definition now declares
// nullable is dropped, since it would go on refusing NULL. The temporary
// check is the plan's own, so it is never reported as an undeclared check.

// ErrColumnHoldsNull is a column declared NOT NULL that holds NULL in a row:
// the change that would make it NOT NULL is refused before any statement of
// it runs, and the error names the owner, the column and one such row by its
// primary key (by ctid on Postgres, rowid on SQLite, when the table has
// none). Fill the NULLs, or keep the
// column nullable, then run again.
var ErrColumnHoldsNull = errors.New("migrate: a column declared NOT NULL holds NULL")

// notNullCheckSuffix ends the name of the temporary check SET NOT NULL is made
// through. It differs from Postgres 18's own name for a NOT NULL constraint,
// <table>_<column>_not_null, which SET NOT NULL creates beside it.
const notNullCheckSuffix = "_sqlb_nn"

// notNullCheckName is the name of the temporary check that makes the column
// column of table NOT NULL: <table>_<column>_sqlb_nn, or, when that is longer
// than Postgres keeps, sqlb_nn_ and a hash of the column's name, which fits
// whatever the names' lengths and is still one per column of the table.
func notNullCheckName(table, column string) string {
	if n := table + "_" + column + notNullCheckSuffix; len(n) <= identifierLimits[render.DialectPostgres].max {
		return n
	}
	sum := sha256.Sum256([]byte(column))
	return "sqlb_nn_" + hex.EncodeToString(sum[:8])
}

// notNullLeftover is the temporary check of the column named column the
// database holds, and whether it is validated; an empty name is none. A check
// the table itself declares under that name is the owner's, not a leftover.
func (p *planner) notNullLeftover(t schema.Table, lt catalog.Table, column string) (name string, valid bool) {
	if p.engine != render.DialectPostgres {
		return "", false
	}
	name = notNullCheckName(t.Name, column)
	if !slices.ContainsFunc(lt.Checks, func(c schema.Check) bool { return c.Name == name }) ||
		slices.ContainsFunc(t.Checks, func(c schema.Check) bool { return c.Name == name }) {
		return "", false
	}
	return name, !slices.Contains(lt.NotValid, name)
}

// withoutNotNullLeftovers is lt without the temporary checks of t's declared
// columns, for the comparison of checks, which would report them as
// undeclared: the nullability of their column drops them.
func (p *planner) withoutNotNullLeftovers(t schema.Table, lt catalog.Table) catalog.Table {
	ours := map[string]bool{}
	for _, c := range t.Columns {
		if name, _ := p.notNullLeftover(t, lt, c.Name); name != "" {
			ours[name] = true
		}
	}
	if len(ours) == 0 {
		return lt
	}
	lt.Checks = slices.DeleteFunc(slices.Clone(lt.Checks), func(c schema.Check) bool { return ours[c.Name] })
	lt.NotValid = slices.DeleteFunc(slices.Clone(lt.NotValid), func(n string) bool { return ours[n] })
	return lt
}

// compareDefault compares the declared default of column c of t with the
// live one, lc's, and plans the change or refuses it, as the top of this file
// says.
func (p *planner) compareDefault(t schema.Table, c schema.Column, lc catalog.Column, cp string) {
	what := fmt.Sprintf("default: live %s, declared %s", defaultText(deref(lc.Default)), defaultText(c.Default))
	switch catalog.CompareDefault(c, lc.Default) {
	case catalog.DefaultsEqual:
	case catalog.DefaultsDiffer:
		k := ChangeSetDefault
		if !catalog.HasDefault(c.Default) {
			k = ChangeDropDefault
		}
		if !p.prev.declares(cp) || changeEngines[k].on(p.engine) != supportRuns {
			p.differs(cp, k, what)
			return
		}
		p.setDefault(t, c, cp, k, what)
	case catalog.DefaultsMayDiffer:
		switch {
		case !p.prev.declares(cp):
			p.report(cp, fmt.Sprintf("adopted without comparing its default (the engine prints an expression in a form of its own): live %s, declared %s; check it by eye", deref(lc.Default), c.Default))
		case p.prev.defaultOf(cp) == c.Default:
			// The definition did not change since the recorded state, so
			// the difference is the engine's printing, or a change by hand
			// no comparison of the two texts can tell from it.
		case changeEngines[ChangeSetDefault].on(p.engine) != supportRuns:
			p.notPlanned(ChangeSetDefault, cp, what+"; the definition changed since the recorded state")
		default:
			p.setDefault(t, c, cp, ChangeSetDefault, what+"; the definition changed since the recorded state")
		}
	}
}

// setDefault plans SET DEFAULT to c's declared default, or DROP DEFAULT,
// through pg's own clauses. The default is the text Describe gave, the very
// text the table's CREATE TABLE writes after DEFAULT, so a table that is not
// pg.CreateTable's builder gets the change too.
func (p *planner) setDefault(t schema.Table, c schema.Column, cp string, k ChangeKind, what string) {
	switch p.engine {
	case render.DialectSQLite:
		p.needRebuild(k, cp, what, EffectAdditive, nil)
		return
	case render.DialectMySQL:
		p.defaultDiff = &columnDifference{kind: k, what: what, effect: EffectAdditive}
		return
	}
	col := sqlb.Col[any](tableRef(t), c.Name)
	clause := pg.DropDefault(col)
	if k == ChangeSetDefault {
		clause = pg.SetDefaultExpr(col, sqlb.Literal[any](c.Default))
	}
	script, err := pg.AlterTable(tableRef(t)).Clause(clause).Build()
	if err != nil {
		p.refuse(cp, fmt.Sprintf("%s (%s) does not build: %v", k, what, err), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: k, path: cp, table: tableRef(t).Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: k.String() + "; " + what, script: script,
	})
}

// compareNullability compares the declared nullability of column c of t with
// the live one, lc's, and plans DROP NOT NULL or the steps of SET NOT NULL
// still to run, or refuses them; a temporary check an interrupted SET NOT
// NULL left is finished or dropped even when the nullability already matches.
func (p *planner) compareNullability(t schema.Table, lt catalog.Table, c schema.Column, lc catalog.Column, cp string) {
	nullable := declaredNullable(p.engine, t, c)
	leftover, valid := p.notNullLeftover(t, lt, c.Name)
	if nullable == lc.Nullable && leftover == "" {
		return
	}
	k, what := ChangeSetNotNull, "nullability: live NULL, declared NOT NULL"
	if nullable {
		k, what = ChangeDropNotNull, "nullability: live NOT NULL, declared NULL"
	}
	if nullable == lc.Nullable {
		what = fmt.Sprintf("drops the check %q an interrupted set not null left", leftover)
	}
	if nullable != lc.Nullable && (!p.prev.declares(cp) || changeEngines[k].on(p.engine) != supportRuns) {
		p.differs(cp, k, what)
		return
	}
	n := notNull{t: t, column: c.Name, check: notNullCheckName(t.Name, c.Name), d: p.cfg.Dialect}
	if p.engine == render.DialectMySQL {
		if nullable {
			p.needModify(columnDifference{kind: k, what: what, effect: EffectAdditive, rewrites: true})
		} else {
			p.needModify(columnDifference{kind: k, what: what, effect: EffectBreaking, check: n.nullsCheck(), rewrites: true})
		}
		return
	}
	if p.engine == render.DialectSQLite {
		if nullable {
			p.needRebuild(k, cp, what, EffectAdditive, nil)
		} else {
			p.needRebuild(k, cp, what, EffectBreaking, n.nullsCheck())
		}
		return
	}
	if nullable {
		p.addNotNullStep(n, cp, k, EffectAdditive, k.String()+"; "+what, nil, func() (ddl.Script, error) { return n.dropNotNull(!lc.Nullable, leftover != "") })
		return
	}
	first := 1
	switch {
	case !lc.Nullable || valid:
		first = 3
	case leftover != "":
		first = 2
	}
	if first == 1 {
		p.addNotNullStep(n, cp, k, EffectBreaking, fmt.Sprintf("set not null, step 1 of 3: adds the check %q (%s IS NOT NULL) NOT VALID, which refuses a NULL from now on without reading the rows; %s", n.check, c.Name, what),
			n.nullsCheck(), n.addCheck)
	}
	if first <= 2 {
		// Resumed at this step, the rows were not checked in this run: a
		// NULL written before the check was added fails VALIDATE, so the
		// check names it first.
		var check func(context.Context, sqlb.DBTX) error
		if first == 2 {
			check = n.nullsCheck()
		}
		p.addNotNullStep(n, cp, k, EffectAdditive, fmt.Sprintf("set not null, step 2 of 3: validates the check %q, reading every row under a lock that lets writes through; %s", n.check, what),
			check, n.validate)
	}
	p.addNotNullStep(n, cp, k, EffectAdditive, fmt.Sprintf("set not null, step 3 of 3: SET NOT NULL, which the validated check proves without reading the rows, then drops the check %q; %s", n.check, what),
		nil, n.setNotNull)
}

// addNotNullStep appends one change of n's column's nullability, or refuses
// it when its statements do not build.
func (p *planner) addNotNullStep(n notNull, cp string, k ChangeKind, effect Effect, detail string, check func(context.Context, sqlb.DBTX) error, build func() (ddl.Script, error)) {
	script, err := build()
	if err != nil {
		p.refuse(cp, fmt.Sprintf("%s does not build: %v", k, err), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: k, path: cp, table: tableRef(n.t).Qualified(n.d),
		effect: effect, generation: int64(p.o.c.Generation), detail: detail, script: script, check: check,
	})
}

// notNull renders the statements that change the nullability of one column
// of a Postgres table, every one through pg's own clauses.
type notNull struct {
	t      schema.Table
	column string
	// check is the name of the column's temporary check.
	check string
	d     render.Dialect
}

// col is the column, as a statement names it.
func (n notNull) col() sqlb.Expr[any] { return sqlb.Col[any](tableRef(n.t), n.column) }

// constraint is the temporary check, as a statement names it.
func (n notNull) constraint() pg.TableConstraint {
	return pg.TableConstraint{Table: tableRef(n.t), Name: n.check}
}

// addCheck is step 1: ADD CONSTRAINT <check> CHECK (col IS NOT NULL) NOT
// VALID.
func (n notNull) addCheck() (ddl.Script, error) {
	return pg.AlterTable(tableRef(n.t)).Clause(pg.AddConstraintNotValid(pg.Check(n.constraint(), sqlb.IsNotNull(n.col())))).Build()
}

// validate is step 2: VALIDATE CONSTRAINT <check>.
func (n notNull) validate() (ddl.Script, error) {
	return pg.AlterTable(tableRef(n.t)).Clause(pg.ValidateConstraint(n.constraint())).Build()
}

// setNotNull is step 3: SET NOT NULL, then DROP CONSTRAINT <check> as a
// statement of its own.
func (n notNull) setNotNull() (ddl.Script, error) {
	set, err := pg.AlterTable(tableRef(n.t)).Clause(pg.SetNotNull(n.col())).Build()
	if err != nil {
		return nil, err
	}
	drop, err := pg.AlterTable(tableRef(n.t)).Clause(pg.DropConstraint(n.constraint())).Build()
	return append(set, drop...), err
}

// dropNotNull is DROP NOT NULL when the column is NOT NULL, then DROP
// CONSTRAINT of the temporary check when one is left.
func (n notNull) dropNotNull(notNull, leftover bool) (ddl.Script, error) {
	var out ddl.Script
	if notNull {
		s, err := pg.AlterTable(tableRef(n.t)).Clause(pg.DropNotNull(n.col())).Build()
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	if leftover {
		s, err := pg.AlterTable(tableRef(n.t)).Clause(pg.DropConstraint(n.constraint())).Build()
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	return out, nil
}

// nullsCheck is the data check of SET NOT NULL, run in the change's
// transaction before its statements: it reads one row whose column is NULL,
// by its primary key, or by ctid or rowid when the table has none (on MySQL,
// which has neither, by nothing, so the row is not named), and refuses the
// change with ErrColumnHoldsNull naming it. It takes no lock beyond reading,
// so writes go on while it reads.
func (n notNull) nullsCheck() func(context.Context, sqlb.DBTX) error {
	table := tableRef(n.t).Qualified(n.d)
	keys := n.t.PrimaryKey
	if len(keys) == 0 {
		keys = []string{physicalRowID(n.d)}
	}
	texts := make([]string, len(keys))
	for i, k := range keys {
		texts[i] = textOf(n.d, k)
		if k != physicalRowID(n.d) {
			texts[i] = textOf(n.d, n.d.QuoteIdent(k))
		}
	}
	query := "SELECT " + strings.Join(texts, ", ") + " FROM " + table + " WHERE " + n.d.QuoteIdent(n.column) + " IS NULL LIMIT 1"
	return func(ctx context.Context, q sqlb.DBTX) error {
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("checking %s column %q for NULL: %w", table, n.column, err)
		}
		values := make([]string, len(keys))
		dest := make([]any, len(values))
		for i := range values {
			dest[i] = &values[i]
		}
		found := rows.Next()
		if found {
			err = rows.Scan(dest...)
		}
		if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("checking %s column %q for NULL: %w", table, n.column, err)
		}
		if !found {
			return nil
		}
		quoted := make([]string, len(values))
		for i, v := range values {
			quoted[i] = fmt.Sprintf("%q", v)
		}
		return fmt.Errorf("%w: %s column %q is NULL in the row (%s) = (%s); fill it, or keep the column nullable, then run again",
			ErrColumnHoldsNull, table, n.column, strings.Join(keys, ", "), strings.Join(quoted, ", "))
	}
}
