package migrate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The index changes. On SQLite every one is planned by planSQLiteIndex: the
// carried CREATE INDEX, a replaced index dropped and built again in one
// transaction, a UNIQUE constraint by the table's rebuild. MySQL adds a
// carried index (planCarriedIndex) and replaces one through a temporary name
// (planMySQLIndex); rebuilding never arises there. On Postgres each is
// rendered from the index's own
// declaration (findPostgresIndex) and runs as one change:
//
//   - add: the declared CREATE INDEX, or ALTER TABLE ... ADD CONSTRAINT for a
//     UNIQUE constraint;
//   - rebuild, for an index Postgres holds invalid, which a failed
//     CREATE INDEX CONCURRENTLY leaves under the declared name: DROP INDEX
//     CONCURRENTLY, then the declared build;
//   - replace, for an index whose columns, order, uniqueness or predicate
//     changed since the owner last declared it: the declared build under the
//     temporary name, DROP INDEX of the old one, then ALTER INDEX ... RENAME
//     TO the declared name, so the table keeps an index while the new one is
//     built.
//
// A declaration that says Concurrently() makes every build and drop of the
// change CONCURRENTLY, so the change runs alone, outside a transaction, on
// Config.Direct; a plain one runs the whole change in one transaction. The
// build is the declaration's own: the planner never adds IF NOT EXISTS, so
// it never pairs it with CONCURRENTLY, which would skip the invalid index a
// failed build leaves (validation refuses a declaration that does).
//
// A concurrent change can stop part-way, and its statements cannot be rolled
// back: a replace may leave the new index under its temporary name, with or
// without the old one. The next run plans from the catalogue, so it finds the
// declared index missing, changed or invalid, and the leftover under the
// temporary name, which the change for that index drops first. A leftover is
// never judged an undeclared index, nor a copy of the declared one (A12).

// ErrDuplicateKeys is a unique index, or a UNIQUE constraint, a change would
// build over rows that already hold one key more than once: the build would
// fail on them, and a concurrent build would leave an invalid index behind.
// The change is refused before any statement runs; the error names the index,
// one duplicated key and how many rows hold it. Rows with a NULL in the key
// are not duplicates for Postgres and are not counted; an index declared
// NULLS NOT DISTINCT is held to that rule by the server alone, which refuses
// the build. Remove or change the duplicates, then run again.
var ErrDuplicateKeys = errors.New("migrate: a unique index's key is held by more than one row")

// indexChange is one index change to plan: what it is about, and the
// leftover of an interrupted replace to drop first, if the catalogue holds
// one.
type indexChange struct {
	kind ChangeKind
	t    ownedTable
	// name is the declared index's name.
	name string
	// desc is its description, nil for an engine index, which is matched
	// by name and has no description to check rows against.
	desc *schema.Index
	// path is the index's path; why says what the catalogue showed.
	path, why string
	// leftover is the temporary name of an interrupted replace the
	// catalogue holds, empty for none.
	leftover string
}

// planIndex plans one index change, or refuses it: with the reason
// notPlanned gives when the engine does not make the kind, and otherwise
// when the table's declaration cannot render it.
func (p *planner) planIndex(c indexChange) {
	if changeEngines[c.kind].on(p.engine) != supportRuns {
		p.notPlanned(c.kind, c.path, c.why)
		return
	}
	switch {
	case p.engine == render.DialectSQLite:
		p.planSQLiteIndex(c)
		return
	case p.engine == render.DialectMySQL && c.kind == ChangeAddIndex:
		p.planCarriedIndex(c)
		return
	case p.engine == render.DialectMySQL:
		p.planMySQLIndex(c)
		return
	}
	ix, err := findPostgresIndex(c.t.def, c.name)
	if err != nil {
		p.indexRefused(c, ix, err)
		return
	}
	script, concurrent, err := indexScript(c, ix)
	if err != nil {
		p.indexRefused(c, ix, err)
		return
	}
	ch := change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: c.kind, path: c.path, table: ix.table.Qualified(p.cfg.Dialect),
		effect: EffectAdditive, generation: int64(p.o.c.Generation), detail: indexDetail(c, concurrent), script: script,
	}
	if c.desc != nil && c.desc.Unique {
		// A unique index refuses the writes of a release that does not
		// know it, so it is breaking (Effect's own definition).
		ch.effect = EffectBreaking
		ch.check = duplicatesCheck(p.cfg.Dialect, ix.table.Qualified(p.cfg.Dialect), *c.desc)
	}
	p.changes = append(p.changes, ch)
}

// indexRefused refuses an index change its declaration cannot render.
func (p *planner) indexRefused(c indexChange, ix postgresIndex, err error) {
	switch {
	case errors.Is(err, errNotAlterable):
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table can be created but not altered: changing an index needs the engine's own CREATE TABLE builder (%s), which carries the index's statement, and this table is a %T", c.kind, c.why, builderName(p.engine), c.t.def), nil)
	case errors.Is(err, errNotRenamable):
		p.refuse(c.path, fmt.Sprintf("%s (%s): it is declared as %s, which cannot be built under a temporary name beside the old one; declare it as the database has it, or under a new name, or change the database by hand", c.kind, c.why, ix.describeName()), nil)
	case errors.Is(err, errNoIndexBuilder):
		p.refuse(c.path, fmt.Sprintf("%s (%s): the table's CREATE TABLE neither carries an index of this name nor holds a UNIQUE constraint of it, so nothing builds it", c.kind, c.why), nil)
	default:
		p.refuse(c.path, fmt.Sprintf("%s (%s): the index does not build: %v", c.kind, c.why, err), nil)
	}
}

// indexScript is c's statements, and whether they run CONCURRENTLY: the
// leftover dropped first, then the kind's own. The declared build decides
// concurrency for every statement of the change, except that an invalid
// index is always dropped concurrently (spec 7.4).
func indexScript(c indexChange, ix postgresIndex) (ddl.Script, bool, error) {
	declared, err := ix.build(c.name)
	if err != nil {
		return nil, false, err
	}
	concurrent := !declared.Transactional()
	var parts []func() (ddl.Script, error)
	if c.leftover != "" {
		parts = append(parts, func() (ddl.Script, error) { return ix.drop(c.leftover, concurrent) })
	}
	switch c.kind {
	case ChangeAddIndex:
		parts = append(parts, func() (ddl.Script, error) { return declared, nil })
	case ChangeRebuildIndex:
		parts = append(parts,
			func() (ddl.Script, error) { return ix.drop(c.name, true) },
			func() (ddl.Script, error) { return declared, nil })
	case ChangeReplaceIndex:
		tmp := identifierLimits[render.DialectPostgres].temporaryIndexName(c.name)
		parts = append(parts,
			func() (ddl.Script, error) { return ix.build(tmp) },
			func() (ddl.Script, error) { return ix.drop(c.name, concurrent) },
			func() (ddl.Script, error) { return ix.rename(tmp) })
	default:
		return nil, false, fmt.Errorf("migrate: %s is not an index change", c.kind)
	}
	var out ddl.Script
	for _, part := range parts {
		s, err := part()
		if err != nil {
			return nil, false, err
		}
		out = append(out, s...)
	}
	return out, concurrent, nil
}

// indexDetail is an index change's detail: its kind, what kind of index,
// then what the catalogue showed.
func indexDetail(c indexChange, concurrent bool) string {
	parts := []string{c.kind.String()}
	if c.desc != nil && c.desc.Unique {
		parts = append(parts, "unique")
	}
	if c.desc != nil && c.desc.Where != "" {
		parts = append(parts, "partial")
	}
	if c.desc == nil {
		parts = append(parts, "engine index")
	}
	if concurrent {
		parts = append(parts, "concurrently")
	}
	if c.leftover != "" {
		parts = append(parts, fmt.Sprintf("dropping %q, left by an interrupted replace", c.leftover))
	}
	return strings.Join(parts, ", ") + ": " + c.why
}

// duplicatesQuery finds one key of ix that more than one row of table holds:
// the key's columns as text, and how many rows hold it. Rows with a NULL in
// the key are left out, as Postgres leaves them out of a unique index, and a
// partial index counts only the rows its predicate takes.
func duplicatesQuery(d render.Dialect, table string, ix schema.Index) string {
	cols := make([]string, len(ix.Columns))
	texts := make([]string, len(ix.Columns))
	conds := make([]string, 0, len(ix.Columns)+1)
	for i, c := range ix.Columns {
		cols[i] = d.QuoteIdent(c)
		texts[i] = textOf(d, cols[i])
		conds = append(conds, cols[i]+" IS NOT NULL")
	}
	if ix.Where != "" {
		conds = append(conds, "("+ix.Where+")")
	}
	return "SELECT " + strings.Join(texts, ", ") + ", count(*) FROM " + table +
		" WHERE " + strings.Join(conds, " AND ") +
		" GROUP BY " + strings.Join(cols, ", ") + " HAVING count(*) > 1 LIMIT 1"
}

// duplicatesCheck is the data check of a change that builds the unique index
// ix on table: ErrDuplicateKeys naming one duplicated key and its count when
// the rows hold one, before any statement of the change runs.
func duplicatesCheck(d render.Dialect, table string, ix schema.Index) func(ctx context.Context, q sqlb.DBTX) error {
	query := duplicatesQuery(d, table, ix)
	// what names the index, or an unnamed key by its columns, which is all
	// it has until the engine names it.
	what := fmt.Sprintf("index %q", ix.Name)
	if ix.Name == "" {
		what = fmt.Sprintf("the unique key on (%s)", strings.Join(ix.Columns, ", "))
	}
	return func(ctx context.Context, q sqlb.DBTX) error {
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("checking %s for duplicate keys of %s: %w", table, what, err)
		}
		values := make([]string, len(ix.Columns))
		var count int64
		dest := make([]any, 0, len(values)+1)
		for i := range values {
			dest = append(dest, &values[i])
		}
		dest = append(dest, &count)
		found := rows.Next()
		if found {
			err = rows.Scan(dest...)
		}
		if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("checking %s for duplicate keys of %s: %w", table, what, err)
		}
		if !found {
			return nil
		}
		quoted := make([]string, len(values))
		for i, v := range values {
			quoted[i] = fmt.Sprintf("%q", v)
		}
		return fmt.Errorf("%w: %s on %s: %d rows hold (%s) = (%s); remove or change the duplicates, then run again",
			ErrDuplicateKeys, what, table, count, strings.Join(ix.Columns, ", "), strings.Join(quoted, ", "))
	}
}
