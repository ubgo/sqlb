package migrate

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A generated column's expression is changed when its definition's changes:
//
//   - Postgres: ALTER COLUMN ... SET EXPRESSION AS (...), which Postgres has
//     since 17 and which computes a stored column again for every row, under a
//     lock that blocks reads. An older server refuses the statement and the
//     change rolls back; there the column is replaced by hand, or a second one
//     declared under another name and the first retired.
//   - MySQL: the column's one MODIFY COLUMN, restating it from its declaration;
//     a stored column's table is copied.
//   - SQLite: the table's rebuild, which computes the column from its
//     declaration. A rebuild also turns a stored column into a virtual one and
//     back, which the other two refuse in place, as they do here.
//
// The change is breaking: a release from before it reads values it does not
// expect. No row's own values are lost, since every value is computed.
//
// Two expressions are compared as a check's predicate is
// (generatedPredicate): Postgres prints both, SQLite keeps the text a
// definition wrote, and MySQL reprints an expression in a way no text can be
// compared with, so there only a definition that changed since the owner's
// recorded state is a change. When the definition did not change and the
// database has another expression, SQLite's rebuild puts the declared one
// back; Postgres reports it, since undoing it rewrites the table under a lock
// on a start that changed nothing, and only on 17 or later.
//
// Whether a column is generated at all is never changed: an ordinary column's
// values would be thrown away, and a generated one's kept as if a person had
// written them.

// generatedPredicate is a generated column's expression as a predicate the
// catalogue's comparers take: they compare two predicates of a table, and two
// expressions are the same exactly when these are.
func generatedPredicate(expr string) string { return "(" + expr + ") IS NOT NULL" }

// sameGeneratedText reports whether two expressions have one normal form,
// each a definition's own text or SQLite's, which keeps it. The parentheses
// around the whole of one are no difference, which generatedPredicate, having
// put its own around them, could not tell.
func sameGeneratedText(a, b string) bool {
	m, _ := catalog.PredicatesByText(schema.Table{}, a, b)
	return m == catalog.PredicateSame
}

// generatedDifference says how the declared column's generation differs from
// the live one's, for a message, and what the difference is: whether either
// is generated at all, or only whether the value is stored. Both false is no
// difference but, perhaps, the expression's.
func generatedDifference(declared, live schema.Generated) (what string, kind, stored bool) {
	kind = (declared.Expr != "") != (live.Expr != "")
	stored = !kind && declared.Expr != "" && declared.Stored != live.Stored
	return fmt.Sprintf("live %s, declared %s", generatedText(live), generatedText(declared)), kind, stored
}

// generatedText is a generated column for a message.
func generatedText(g schema.Generated) string {
	switch {
	case g.Expr == "":
		return "not generated"
	case g.Stored:
		return "stored (" + g.Expr + ")"
	}
	return "virtual (" + g.Expr + ")"
}

// compareGenerated compares the declared generation of column c of t with the
// live one's, lc's, at path cp, as the top of this file says.
func (p *planner) compareGenerated(t ownedTable, c schema.Column, lc catalog.Column, cp string) {
	what, kind, stored := generatedDifference(c.Generated, lc.Generated)
	what = "generated: " + what
	m, why := catalog.PredicateSame, ""
	if !kind && !sameGeneratedText(c.Generated.Expr, lc.Generated.Expr) {
		m, why = p.canon.predicate(t.desc, generatedPredicate(c.Generated.Expr), generatedPredicate(lc.Generated.Expr))
	}
	switch {
	case kind, stored && p.engine != render.DialectSQLite:
		p.refuse(cp, what+"; a generated column is not changed in place, it needs the column dropped and added, which a plan never does", nil)
		return
	case c.Generated.Expr == "":
		return
	case stored && (p.prev.declares(cp) || m == catalog.PredicateSame):
		// Found there for the first time, it is one a person added: SQLite's
		// ADD COLUMN takes no stored one, and a version that did not read
		// generated columns left adding it to them. Its values are the same.
		p.alterGenerated(t, c, cp, what)
		return
	}
	if stored {
		p.adopting(cp, what)
		return
	}
	recorded := p.prev.generatedOf(cp)
	unchanged := recorded == "" || sameGeneratedText(recorded, c.Generated.Expr)
	switch {
	case m == catalog.PredicateSame:
	case !p.prev.declares(cp) && m == catalog.PredicateDifferent:
		p.adopting(cp, what)
	case !p.prev.declares(cp):
		p.report(cp, fmt.Sprintf("adopted without comparing its generated expression (%s): %s; check it by eye", why, what))
	case unchanged && m == catalog.PredicateNotCompared:
		// The definition did not change since the recorded state, so the
		// difference is the engine's printing, or a change by hand no
		// comparison of the two texts can tell from it.
	case unchanged && p.engine != render.DialectSQLite:
		p.report(cp, what+"; the definition did not change since the recorded state, so the column was changed outside the definitions, or by a version that did not compare expressions; left as it is: declare the expression it has, or change it by hand with ALTER COLUMN ... SET EXPRESSION (Postgres 17 and later)")
	default:
		p.alterGenerated(t, c, cp, what)
	}
}

// alterGenerated plans what brings the generated column c of t, at path cp,
// to its declaration, what saying what differs.
func (p *planner) alterGenerated(t ownedTable, c schema.Column, cp, what string) {
	switch p.engine {
	case render.DialectSQLite:
		p.needRebuild(ChangeAlterGenerated, cp, what, EffectBreaking, nil)
		return
	case render.DialectMySQL:
		if c.Generated.Stored {
			what = "MySQL copies the table; " + what
		}
		p.needModify(columnDifference{kind: ChangeAlterGenerated, what: what, effect: EffectBreaking, rewrites: c.Generated.Stored})
		return
	}
	table := tableRef(t.desc)
	script, err := pg.AlterTable(table).Clause(pg.SetExpression(sqlb.Col[any](table, c.Name), verbatim[any](c.Generated.Expr))).Build()
	if err != nil {
		p.refuse(cp, fmt.Sprintf("%s (%s) does not build: %v", ChangeAlterGenerated, what, err), nil)
		return
	}
	detail := ChangeAlterGenerated.String() + ", on Postgres 17 and later"
	if c.Generated.Stored {
		detail += ", computes it again for every row"
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeAlterGenerated, path: cp, table: table.Qualified(p.cfg.Dialect),
		effect: EffectBreaking, generation: int64(p.o.c.Generation), detail: detail + "; " + what, script: script, rewrites: c.Generated.Stored,
	})
}

// inComparedOrder is t's columns in the order they are compared, and so
// added: as declared, but a generated column computed from one the live table
// lt lacks after every other, since no engine adds it before that column, and
// among those the one of the smaller generatedDepth first.
func inComparedOrder(t schema.Table, lt catalog.Table) []schema.Column {
	has := func(name string) bool {
		return slices.ContainsFunc(lt.Columns, func(c catalog.Column) bool { return c.Name == name })
	}
	early := func(c schema.Column) bool {
		return c.Generated.Expr == "" || !slices.ContainsFunc(t.Columns, func(o schema.Column) bool {
			return o.Name != c.Name && !has(o.Name) && checkNames(c.Generated.Expr, o.Name)
		})
	}
	declared := catalog.Table{Columns: make([]catalog.Column, len(t.Columns))}
	for i, c := range t.Columns {
		declared.Columns[i] = catalog.Column{Name: c.Name, Generated: c.Generated}
	}
	depth := func(c schema.Column) int {
		if early(c) {
			return 0
		}
		return generatedDepth(declared, c.Name)
	}
	out := slices.Clone(t.Columns)
	slices.SortStableFunc(out, func(a, b schema.Column) int { return cmp.Compare(depth(a), depth(b)) })
	return out
}

// inTwo is s with the ones first holds for before the others, each part in
// its own order.
func inTwo[T any](s []T, first func(T) bool) []T {
	out := make([]T, 0, len(s))
	var after []T
	for _, v := range s {
		if first(v) {
			out = append(out, v)
			continue
		}
		after = append(after, v)
	}
	return append(out, after...)
}

// computedFrom is the names of lt's generated columns whose expression names
// column, in the table's order.
func computedFrom(lt catalog.Table, column string) []string {
	var out []string
	for _, c := range lt.Columns {
		if c.Name != column && c.Generated.Expr != "" && checkNames(c.Generated.Expr, column) {
			out = append(out, c.Name)
		}
	}
	return out
}

// generatedDepth is how many generated columns of lt stand between column and
// a column that holds a value of its own, itself included: 0 for an ordinary
// column, 1 for one computed from ordinary columns alone. A column is dropped
// after every column of a greater depth, since an engine refuses to drop one
// another is computed from. seen stops at a cycle, which no engine makes.
func generatedDepth(lt catalog.Table, column string, seen ...string) int {
	i := slices.IndexFunc(lt.Columns, func(c catalog.Column) bool { return c.Name == column })
	if i < 0 || lt.Columns[i].Generated.Expr == "" || slices.Contains(seen, column) {
		return 0
	}
	depth := 0
	for _, c := range lt.Columns {
		if c.Name != column && checkNames(lt.Columns[i].Generated.Expr, c.Name) {
			depth = max(depth, generatedDepth(lt, c.Name, append(seen, column)...))
		}
	}
	return depth + 1
}

// byDepth orders two columns dropped from lt: the one of the greater
// generatedDepth first.
func byDepth(lt catalog.Table, a, b string) int {
	return cmp.Compare(generatedDepth(lt, b), generatedDepth(lt, a))
}

// carriedGenerated is the clause that restates the live generated column lc
// of a SQLite table, and whether every column its expression names is in desc,
// so that it computes there what it computed before. SQLite reads a
// double-quoted name no column has as a string, silently.
func carriedGenerated(table sqlb.Table, desc schema.Table, lt catalog.Table, lc catalog.Column) (ddl.ColumnClause[sqliteddl.Dialect], bool) {
	for _, c := range lt.Columns {
		if checkNames(lc.Generated.Expr, c.Name) && !slices.ContainsFunc(desc.Columns, func(d schema.Column) bool { return d.Name == c.Name }) {
			return nil, false
		}
	}
	if !quotedNamesIn(lc.Generated.Expr, desc.Columns) {
		return nil, false
	}
	col, e := sqlb.Col[any](table, lc.Name), verbatim[any](lc.Generated.Expr)
	if lc.Generated.Stored {
		return sqliteddl.GeneratedStored(col, e), true
	}
	return sqliteddl.GeneratedVirtual(col, e), true
}
