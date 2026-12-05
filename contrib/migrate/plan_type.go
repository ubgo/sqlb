package migrate

import (
	"context"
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

// A column's type is changed only on Postgres in phase 1, and in one of two
// ways (spec 7.4). A widening keeps every value, so it runs without asking:
// catalog.Widening's closed table says which changes are one and whether the
// server rewrites the table for it, integer to bigint, or changes only its
// catalogue, a longer varchar. Any other change can lose or alter a value, so
// it runs only under Config.AllowTypeChange, after a check of every value in
// the change's own transaction, and converts through the values' text, the
// conversion the check asked about, so a value the check passed is one the
// change converts.

// ErrValueDoesNotConvert is a type change under Config.AllowTypeChange that
// was refused because a value the column holds does not convert to the
// declared type: text that is not a number, a string longer than the new
// length. The error names the owner, the column and one such value; the
// change is rolled back and every earlier change stays applied.
var ErrValueDoesNotConvert = errors.New("migrate: a value the column holds does not convert to the declared type")

// alterType plans the change of a declared column's type, which the owner
// declared before, to the declared type from the live one lc has, or refuses
// it: a change that is not a widening without Config.AllowTypeChange; a
// change that would drop the column's collation, since ALTER COLUMN TYPE
// without COLLATE gives the column its new type's default (measured on
// Postgres 17 and 18: a "C" column became "default"); and a column a view
// uses, which Postgres refuses to change.
func (p *planner) alterType(t ownedTable, c schema.Column, lc catalog.Column, lt catalog.Table, cp, what string) {
	widening := catalog.Widening(p.engine, c, lc)
	if widening == catalog.NotWidening && !p.cfg.AllowTypeChange {
		p.refuse(cp, what+"; not a widening (a longer varchar, varchar to text, a wider integer, a numeric of greater precision), so it can lose or change a value: it needs Config.AllowTypeChange, which checks every value converts before the change", nil)
		return
	}
	if c.Collation == "" && lc.Collation != "" && lc.Collation != pgDefaultCollation {
		p.refuse(cp, fmt.Sprintf("%s; the column has the collation %s and the definition declares none, and changing its type without one gives it the type's default: declare it with pg.ColumnCollate", what, lc.Collation), nil)
		return
	}
	if views := viewsOn(lt, c.Name); len(views) > 0 {
		p.refuse(cp, fmt.Sprintf("%s; Postgres refuses to change the type of a column a view uses (%s): change it by hand, dropping and creating the view around it", what, strings.Join(views, ", ")), nil)
		return
	}
	convert := widening == catalog.NotWidening
	script, table, check, err := alterPostgresType(t.def, c, convert, p.cfg.Dialect)
	switch {
	case errors.Is(err, errNotAlterable):
		p.refuse(cp, fmt.Sprintf("%s; the table can be created but not altered: changing a column's type needs the engine's own CREATE TABLE builder (%s), and this table is a %T", what, builderName(p.engine), t.def), nil)
		return
	case err != nil:
		p.refuse(cp, what+"; the change does not build: "+err.Error(), nil)
		return
	}
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeAlterType, path: cp, table: table,
		effect: EffectAdditive, generation: int64(p.o.c.Generation), script: script,
	}
	switch widening {
	case catalog.WidensWithRewrite:
		ch.detail, ch.rewrites = ChangeAlterType.String()+", widens, rewrites the table: every row is written again at the wider size; "+what, true
	case catalog.WidensInPlace:
		ch.detail = ChangeAlterType.String() + ", widens in place; " + what
	default:
		ch.detail, ch.rewrites, ch.effect, ch.check = ChangeAlterType.String()+", converts every value, rewrites the table: allowed by AllowTypeChange, each value checked first; "+what, true, EffectBreaking, check
	}
	p.changes = append(p.changes, ch)
}

// pgDefaultCollation is how the catalogue names the database's default
// collation, which a column of a collatable type has unless it declares
// another.
const pgDefaultCollation = "pg_catalog.default"

// viewsOn is the names of the views that use the column named column of lt,
// sorted.
func viewsOn(lt catalog.Table, column string) []string {
	var out []string
	for _, d := range lt.Dependents {
		if d.Kind == catalog.DependentView && d.Column == column {
			out = append(out, d.Table)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// alterPostgresType renders ALTER TABLE ... ALTER COLUMN ... SET DATA TYPE
// for the declared column c of a Postgres table, through pg.AlterType, with
// the type the column's own definition spells (its RawType, or the spelling
// schema.EngineType gives its portable type, which is what its CREATE TABLE
// writes) and its declared collation, so the change does not drop it. With
// convert it adds USING CAST(CAST(col AS text) AS type), the conversion the
// value check it also returns asks pg_input_is_valid about, and the check;
// without, Postgres's own cast widens the column and there is no check. It
// names the table as the change locks it, and returns errNotAlterable for a
// table that is not pg's CREATE TABLE builder.
func alterPostgresType(def Table, c schema.Column, convert bool, d render.Dialect) (ddl.Script, string, func(context.Context, sqlb.DBTX) error, error) {
	ct, ok := def.(*ddl.CreateTableReady[pg.Dialect])
	if !ok {
		return nil, "", nil, errNotAlterable
	}
	spelling := c.Raw
	if spelling == "" {
		spelling, _ = schema.EngineType(render.DialectPostgres, c.Type)
	}
	col := sqlb.Col[any](ct.Table(), c.Name)
	alter := pg.AlterType(col, ddl.RawType[any](spelling))
	if c.Collation != "" {
		alter = alter.Collate(c.Collation)
	}
	var check func(context.Context, sqlb.DBTX) error
	if convert {
		alter = alter.Using(sqlb.Cast[any](sqlb.Cast[string](col, "text"), spelling))
		check = valuesConvert(ct.Table().Qualified(d), d.QuoteIdent(c.Name), spelling)
	}
	script, err := pg.AlterTable(ct.Table()).Clause(alter).Build()
	return script, ct.Table().Qualified(d), check, err
}

// valuesConvert is the check of a type change that is not a widening, run in
// the change's transaction before it: it locks the table, so no row is
// written between the check and the change, then reads one non-NULL value of
// the column whose text pg_input_is_valid (Postgres 16 and later) says the
// declared type does not take, and refuses the change naming it.
func valuesConvert(table, column, spelling string) func(context.Context, sqlb.DBTX) error {
	return func(ctx context.Context, q sqlb.DBTX) error {
		if _, err := q.ExecContext(ctx, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
		rows, err := q.QueryContext(ctx, "SELECT CAST("+column+" AS text) FROM "+table+
			" WHERE "+column+" IS NOT NULL AND NOT pg_input_is_valid(CAST("+column+" AS text), $1) LIMIT 1", spelling)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			return rows.Err()
		}
		var bad string
		if err := rows.Scan(&bad); err != nil {
			return err
		}
		return fmt.Errorf("%w: the column holds %q, which is not a %s", ErrValueDoesNotConvert, bad, spelling)
	}
}
