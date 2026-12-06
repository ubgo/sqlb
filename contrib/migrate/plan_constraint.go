package migrate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The foreign key and check changes. SQLite makes them by the table's rebuild
// (plan_sqlite.go), and MySQL by one ALTER TABLE (planMySQLConstraint), after
// the same check of the rows. On Postgres adding a constraint checks every
// row, and in one statement Postgres holds the table's strong lock for the
// whole scan, so a declared constraint the database lacks arrives as two
// changes, each in its own transaction (spec 7.4):
//
//   - ALTER TABLE ... ADD CONSTRAINT ... NOT VALID, which checks only the rows
//     written from then on, so its lock is brief;
//   - ALTER TABLE ... VALIDATE CONSTRAINT, which checks the rows already
//     there under a lock that lets writes through.
//
// In one transaction the first change's lock would be held until the second
// commits, which is the outage NOT VALID exists to avoid (measured on
// Postgres 17), so they are never merged. A named check whose predicate
// changed since the owner last declared it is dropped and added NOT VALID in
// one statement, then validated the same way. A constraint the database
// already holds NOT VALID, the state a run stopped between the two changes
// leaves, is validated, never added again.
//
// Each change that adds or validates first reads the rows the constraint
// would refuse and is refused naming one, before any statement runs: for a
// foreign key a row whose key has no NULL and matches no referenced row, for
// a check a row the predicate is false for (NULL passes a check, as the
// server says). The add checks so a refused constraint changes nothing; the
// validate checks again because it also runs alone, after an interrupted run,
// and because a row written between the add's check and its ADD would
// otherwise fail VALIDATE with no row named. A foreign key declared MATCH
// FULL also refuses a key that is partly NULL, which the read leaves to the
// server's VALIDATE.
//
// A constraint declared NOT ENFORCED (Postgres 18) refuses nothing and cannot
// be validated, so it is added by one plain ADD CONSTRAINT, with no check of
// the rows and nothing to validate.
//
// The constraint is the table's own declaration: a pg.ForeignKey or pg.Check
// among the CREATE TABLE's clauses, or a check declared for every engine with
// ddl.Check or ddl.OneOf, which pg.CheckOf restates as Postgres's.

// ErrOrphanRows is a foreign key a change would add or validate while rows
// of its table reference no row of the table it names: VALIDATE would fail on
// them. The change is refused before any statement runs; the error names the
// key and one such row's key values. Rows with a NULL in the key reference
// nothing and are not counted. Delete or change those rows, or add the rows
// they reference, then run again.
var ErrOrphanRows = errors.New("migrate: rows reference no row of the table a foreign key names")

// ErrCheckViolated is a check a change would add or validate while rows of
// its table break it, the predicate false for them: VALIDATE would fail on
// them. The change is refused before any statement runs; the error names the
// check and one such row, by its primary key, or by its physical position
// (ctid) when the table has none. Change those rows, then run again.
var ErrCheckViolated = errors.New("migrate: rows break a check a change adds")

// errNoConstraintBuilder is a declared foreign key or check the table's CREATE
// TABLE does not hold under that name, so nothing can build it.
var errNoConstraintBuilder = errors.New("migrate: the CREATE TABLE declares no foreign key or check of this name")

// constraintChange is one foreign key or check change to plan.
type constraintChange struct {
	kind ChangeKind
	t    ownedTable
	// name is the declared constraint's name.
	name string
	// path is the constraint's path; why says what the catalogue showed.
	path, why string
	// fk is the declared foreign key, for a foreign key's change; check the
	// declared check, for a check's. Exactly one is set; it is what the rows
	// are read against.
	fk    *schema.ForeignKey
	check *schema.Check
}

// planConstraint plans one constraint change, or refuses it: with the reason
// notPlanned gives when the engine does not make the kind, and otherwise when
// the table's declaration cannot render it. An add or a replace is followed
// by the validate change, unless the constraint is not enforced.
func (p *planner) planConstraint(c constraintChange) {
	if changeEngines[c.kind].on(p.engine) != supportRuns {
		p.notPlanned(c.kind, c.path, c.why)
		return
	}
	if c.kind == ChangeValidateConstraint {
		p.validateConstraint(c, tableRef(c.t.desc), c.why)
		return
	}
	switch p.engine {
	case render.DialectSQLite:
		p.needRebuild(c.kind, c.path, c.why, EffectBreaking, p.rowsCheck(c))
		return
	case render.DialectMySQL:
		p.planMySQLConstraint(c)
		return
	}
	pc, err := findPostgresConstraint(c.t.def, c.name)
	switch {
	case errors.Is(err, errNotAlterable):
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table can be created but not altered: adding a constraint needs the engine's own CREATE TABLE builder (%s), which carries the constraint, and this table is a %T", c.kind, c.why, builderName(p.engine), c.t.def), nil)
		return
	case errors.Is(err, errNoConstraintBuilder):
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table's CREATE TABLE holds no foreign key or check of this name, so nothing builds it", c.kind, c.why), nil)
		return
	}
	var clauses []pg.AlterClause
	if c.kind == ChangeReplaceCheck {
		clauses = append(clauses, pg.DropConstraint(pg.TableConstraint{Table: pc.table, Name: c.name}))
	}
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: c.kind, path: c.path, table: pc.table.Qualified(p.cfg.Dialect),
		generation: int64(p.o.c.Generation),
	}
	if pc.enforced {
		clauses = append(clauses, pg.AddConstraintNotValid(pc.clause))
		// An enforced constraint refuses the writes of a release that does
		// not know it, so it is breaking (Effect's own definition).
		ch.effect, ch.check = EffectBreaking, p.rowsCheck(c)
		ch.detail = c.kind.String() + ", NOT VALID, validated by the next change: " + c.why
	} else {
		clauses = append(clauses, pg.AddConstraint(pc.clause))
		ch.effect = EffectAdditive
		ch.detail = c.kind.String() + ", NOT ENFORCED, so there is nothing to validate: " + c.why
	}
	script, err := pg.AlterTable(pc.table).Clause(clauses[0], clauses[1:]...).Build()
	if err != nil {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the constraint does not build: %v", c.kind, c.why, err), nil)
		return
	}
	ch.script = script
	p.constraintChanges = append(p.constraintChanges, ch)
	if pc.enforced {
		p.validateConstraint(c, pc.table, "after "+c.kind.String())
	}
}

// validateConstraint plans VALIDATE CONSTRAINT of c's constraint on table,
// with the check of the rows before it. It needs only the names and the
// description, so it is planned for any table, whatever builder declared it.
func (p *planner) validateConstraint(c constraintChange, table sqlb.Table, why string) {
	script, err := pg.AlterTable(table).Clause(pg.ValidateConstraint(pg.TableConstraint{Table: table, Name: c.name})).Build()
	if err != nil {
		p.refuse(c.path, fmt.Sprintf("%s (%s): the statement does not build: %v", ChangeValidateConstraint, why, err), nil)
		return
	}
	p.constraintChanges = append(p.constraintChanges, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeValidateConstraint, path: c.path, table: table.Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: ChangeValidateConstraint.String() + ": " + why,
		script: script, check: p.rowsCheck(c),
	})
}

// rowsCheck is the check of the rows c's constraint would refuse, run in the
// change's transaction before its statements.
func (p *planner) rowsCheck(c constraintChange) func(context.Context, sqlb.DBTX) error {
	d, table := p.cfg.Dialect, tableRef(c.t.desc).Qualified(p.cfg.Dialect)
	if c.fk != nil {
		return orphansCheck(d, table, *c.fk)
	}
	return violationsCheck(d, table, c.t.desc.PrimaryKey, *c.check)
}

// postgresConstraint is one foreign key or check of a Postgres table as its
// declaration builds it.
type postgresConstraint struct {
	// table is the table the constraint is on.
	table sqlb.Table
	// clause is the constraint, as ALTER TABLE adds it.
	clause pg.Validatable
	// enforced is false for a constraint declared NOT ENFORCED.
	enforced bool
}

// findPostgresConstraint is the declaration of the foreign key or check named
// name on a Postgres table: a pg.ForeignKey or pg.Check among its clauses, or
// a check declared through ddl.Check or ddl.OneOf, restated by pg.CheckOf.
// errNotAlterable when the table is not pg.CreateTable's builder, and
// errNoConstraintBuilder when it declares no such constraint.
func findPostgresConstraint(def Table, name string) (postgresConstraint, error) {
	ct, ok := def.(*ddl.CreateTableReady[pg.Dialect])
	if !ok {
		return postgresConstraint{}, errNotAlterable
	}
	for _, cl := range ct.TableClauses() {
		var t schema.Table
		switch c := cl.(type) {
		case pg.ForeignKeyClause:
			c.DescribeInto(&t)
			if len(t.ForeignKeys) == 1 && t.ForeignKeys[0].Name == name {
				return postgresConstraint{table: ct.Table(), clause: c, enforced: c.Enforced()}, nil
			}
		case pg.CheckClause:
			c.DescribeRendered(&t, render.NewInlineArgs(ct.Dialect()))
			if len(t.Checks) == 1 && t.Checks[0].Name == name {
				return postgresConstraint{table: ct.Table(), clause: c, enforced: c.Enforced()}, nil
			}
		}
	}
	for _, con := range ct.Constraints() {
		if ref, ok := ddl.ConstraintRef(con); ok && ref.Name == name {
			return postgresConstraint{table: ct.Table(), clause: pg.CheckOf(con), enforced: true}, nil
		}
	}
	return postgresConstraint{}, errNoConstraintBuilder
}

// orphansQuery finds one row of table whose key fk references no row: the
// key's columns as text. A row with a NULL in the key references nothing, as
// MATCH SIMPLE, the default, has it, and is left out. The two tables are
// aliased, so a key that references its own table reads correctly.
func orphansQuery(d render.Dialect, table string, fk schema.ForeignKey) string {
	refSchema, refName, qualified := strings.Cut(fk.RefTable, ".")
	if !qualified {
		refSchema, refName = "", fk.RefTable
	}
	ref := sqlb.Table{Schema: refSchema, Name: refName}.Qualified(d)
	child, parent := d.QuoteIdent("child"), d.QuoteIdent("parent")
	texts := make([]string, len(fk.Columns))
	conds := make([]string, 0, len(fk.Columns))
	match := make([]string, len(fk.Columns))
	for i, c := range fk.Columns {
		col := child + "." + d.QuoteIdent(c)
		texts[i] = textOf(d, col)
		conds = append(conds, col+" IS NOT NULL")
		match[i] = parent + "." + d.QuoteIdent(fk.RefColumns[i]) + " = " + col
	}
	return "SELECT " + strings.Join(texts, ", ") + " FROM " + table + " AS " + child +
		" WHERE " + strings.Join(conds, " AND ") +
		" AND NOT EXISTS (SELECT 1 FROM " + ref + " AS " + parent + " WHERE " + strings.Join(match, " AND ") + ") LIMIT 1"
}

// orphansCheck is the check of a change that adds or validates the foreign
// key fk on table: ErrOrphanRows naming one row's key when a row references
// nothing.
func orphansCheck(d render.Dialect, table string, fk schema.ForeignKey) func(context.Context, sqlb.DBTX) error {
	query := orphansQuery(d, table, fk)
	return func(ctx context.Context, q sqlb.DBTX) error {
		values, found, err := firstRow(ctx, q, query, len(fk.Columns))
		if err != nil {
			return fmt.Errorf("checking %s for rows foreign key %q refuses: %w", table, fk.Name, err)
		}
		if !found {
			return nil
		}
		return fmt.Errorf("%w: foreign key %q on %s: a row holds (%s) = (%s), which %s%s does not have; delete or change such rows, or add the rows they reference, then run again",
			ErrOrphanRows, fk.Name, table, strings.Join(fk.Columns, ", "), quoteEach(values), fk.RefTable, cols(fk.RefColumns))
	}
}

// violationsQuery finds one row of table the check's predicate is false for,
// named by its primary key as one row value written as text, (7) or
// (7,"a b"), or by its ctid, (0,3), when the table has no primary key, so the
// message names the row without printing what it holds. NOT of a NULL
// predicate is NULL, so a row the check lets through by NULL is left out, as
// the server lets it through.
func violationsQuery(d render.Dialect, table string, key []string, check schema.Check) string {
	id := textOf(d, physicalRowID(d))
	switch {
	case len(key) > 0 && render.DialectName(d) == render.DialectSQLite:
		// SQLite has no row value cast to text, so the key is written as
		// one: (7,a b).
		texts := make([]string, len(key))
		for i, c := range key {
			texts[i] = "CAST(" + d.QuoteIdent(c) + " AS text)"
		}
		id = "'(' || " + strings.Join(texts, " || ',' || ") + " || ')'"
	case len(key) > 0 && render.DialectName(d) == render.DialectMySQL:
		// Nor has MySQL, whose || is OR: (7,a b) by CONCAT.
		texts := make([]string, len(key))
		for i, c := range key {
			texts[i] = textOf(d, d.QuoteIdent(c))
		}
		id = "CONCAT('(', CONCAT_WS(',', " + strings.Join(texts, ", ") + "), ')')"
	case len(key) > 0:
		quoted := make([]string, len(key))
		for i, c := range key {
			quoted[i] = d.QuoteIdent(c)
		}
		id = "CAST(ROW(" + strings.Join(quoted, ", ") + ") AS text)"
	}
	return "SELECT " + id + " FROM " + table + " WHERE NOT (" + check.Expr + ") LIMIT 1"
}

// violationsCheck is the check of a change that adds or validates check on
// table, whose primary key is key: ErrCheckViolated naming one row the
// predicate is false for.
func violationsCheck(d render.Dialect, table string, key []string, check schema.Check) func(context.Context, sqlb.DBTX) error {
	query := violationsQuery(d, table, key, check)
	return func(ctx context.Context, q sqlb.DBTX) error {
		values, found, err := firstRow(ctx, q, query, 1)
		if err != nil {
			return fmt.Errorf("checking %s for rows check %q refuses: %w", table, check.Name, err)
		}
		if !found {
			return nil
		}
		row := "the row at " + physicalRowID(d) + " " + values[0]
		if len(key) > 0 {
			row = "the row with " + cols(key) + " = " + values[0]
		}
		return fmt.Errorf("%w: check %q on %s: %s breaks %s; change such rows, then run again", ErrCheckViolated, check.Name, table, row, check.Expr)
	}
}

// physicalRowID is the column that names a row of a table with no primary
// key in a message: ctid on Postgres, rowid on SQLite; MySQL has none, and
// such a row is read as the constant '?'.
func physicalRowID(d render.Dialect) string {
	switch render.DialectName(d) {
	case render.DialectSQLite:
		return "rowid"
	case render.DialectMySQL:
		return "'?'"
	}
	return "ctid"
}

// firstRow runs query on q and reads its first row of n text columns, and
// whether there was one.
func firstRow(ctx context.Context, q sqlb.DBTX, query string, n int) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, false, err
	}
	values := make([]string, n)
	dest := make([]any, n)
	for i := range values {
		dest[i] = &values[i]
	}
	found := rows.Next()
	if found {
		err = rows.Scan(dest...)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, false, err
	}
	return values, found, nil
}

// quoteEach is values for a message, each quoted, comma-separated.
func quoteEach(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = fmt.Sprintf("%q", v)
	}
	return strings.Join(quoted, ", ")
}
