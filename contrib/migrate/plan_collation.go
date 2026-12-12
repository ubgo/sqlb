package migrate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// A column's collation is changed when its definition's changes: the
// declared collation differs from the one the owner's recorded state
// declared, and the live column has the recorded one. Removing a declared
// collation is the same change, back to the one a column that states none
// takes (the database's default on Postgres, the table's on MySQL, BINARY on
// SQLite). Each engine makes it with the statement that restates the column:
//
//   - Postgres: ALTER COLUMN ... SET DATA TYPE with the column's own declared
//     type and the new COLLATE, or none. The rows are not rewritten, but
//     every index on the column is built again, under the table's ACCESS
//     EXCLUSIVE lock (measured on Postgres 17 and 18: the heap's and an
//     unrelated index's relfilenode kept, the column's index's changed; an
//     index with its own COLLATE kept too). Postgres refuses it on a column
//     a view uses, which the plan refuses first, a generated column or a
//     partition key uses, which the engine refuses and the change rolls back.
//     Folded into a type change of the same column, whose statement already
//     states the declared collation.
//   - MySQL: the column's one MODIFY COLUMN, restating it from its
//     declaration with the new COLLATE, or none for the table's default;
//     MySQL copies the table (measured on 8.4: ALGORITHM=INSTANT and, for
//     most changes, INPLACE refused). MySQL refuses it on a column a foreign
//     key joins unless the other side changes in the same statement (3780),
//     which no plan does, so it is refused naming the key. A collation of
//     another character set converts every value, so it carries
//     CheckConvertsMySQL.
//   - SQLite: the table's rebuild, which writes the new COLLATE from the
//     declaration; SQLite has no other way.
//
// The change is breaking, since every comparison, sort, LIKE and key on the
// column changes meaning, and checked first: CheckCollationChange, that the
// live column still has the collation the plan read (in a versioned file,
// the one the files last declared), and CheckCollationDuplicates for every
// primary key and unique index on the column, which refuses it while two
// rows hold keys the new collation makes equal, naming their values (a key
// that states its own collation for the column keeps it, and is passed by).
// Every
// engine refuses such a change itself (Postgres while it builds the unique
// index again, MySQL with 1062, SQLite while it copies the rows), naming
// one key and only after the work began; the check names them before any.
//
// Drift no definition declared is never changed: a live collation other
// than the recorded one, when the definition did not change, or when it did
// and the column no longer has what was recorded, is refused, and a
// versioned file's CheckCollationChange refuses it with ErrColumnDrifted.
// The one drift a plan accepts is the column already having the declared
// collation: Auto then plans nothing, and a versioned file's change, whose
// check finds it, records its row and runs nothing (change.runChecks).

// collationChange is a planned change of a column's collation, from the one
// the owner's recorded state declared, which the live column has, to the
// declared one, either empty for the one a column that states none takes.
type collationChange struct {
	from, to string
	// what says, for a detail, what differs.
	what string
	// folded is set when a Postgres type change of the same column took
	// the change into its own statement.
	folded bool
}

// collationDecision is what decideCollation made of one column's collation:
// a change, a refusal or a report, or nothing.
type collationDecision struct {
	change         *collationChange
	refuse, report string
}

// decideCollation compares the declared collation of column c with the live
// one lc of lt, at path cp, as the top of this file says.
func (p *planner) decideCollation(lt catalog.Table, c schema.Column, lc catalog.Column, cp string) collationDecision {
	declared := c.Collation
	if p.declaredCollationIs(c, lc, lt) {
		return collationDecision{}
	}
	undeclared := fmt.Sprintf("collation: live %s, declared none (a column that states none has the %s); state it with ColumnCollate to have it compared, or change the column", lc.Collation, defaultCollationText(p.engine, lt))
	what := fmt.Sprintf("collation: live %s, declared %s", lc.Collation, collationText(p.engine, declared, lt))
	recorded := p.prev.collationOf(cp)
	switch {
	case !p.prev.declares(cp) && declared == "", p.prev.declares(cp) && declared == "" && recorded == "":
		// A collation the column has and no definition ever stated is drift
		// a comparison of stated collations cannot see: reported on every
		// run, never changed, since the definition may simply not say what
		// it relies on.
		return collationDecision{report: undeclared}
	case !p.prev.declares(cp):
		return collationDecision{refuse: "adopting it, the database's differs: " + what + "; declare it as the database has it, or change the database first"}
	case declared == recorded:
		return collationDecision{refuse: fmt.Sprintf("%s; the owner's recorded state declared %s too, so the column was changed outside the definitions: declare the collation it has to keep it, or change it back by hand", what, collationText(p.engine, recorded, lt))}
	case !collationIs(recorded, lc, lt):
		return collationDecision{refuse: fmt.Sprintf("%s; the owner's recorded state declared %s, which the column no longer has, so it was changed outside the definitions to a collation none declared: change it back by hand, or declare the one it has, then plan again", what, collationText(p.engine, recorded, lt))}
	}
	// The change is told in the definitions' terms, the recorded and the
	// declared collation, which the live column was just found to have and
	// is to have: a versioned file, which reads no database, writes the
	// same detail and the same check.
	return collationDecision{change: &collationChange{from: recorded, to: declared,
		what: fmt.Sprintf("collation: from %s to %s", declaredCollation(recorded), declaredCollation(declared))}}
}

// declaredCollation is a declared collation for a detail, "none" for none:
// the same text whichever catalogue a plan read.
func declaredCollation(name string) string {
	if name == "" {
		return "none (the default)"
	}
	return name
}

// planCollation plans the collation change cc of column c of t, at path cp,
// on the engine's own statement.
func (p *planner) planCollation(t ownedTable, lt catalog.Table, c schema.Column, cp string, cc *collationChange) {
	p.markCollationChange(p.qualify(catalog.Key(t.desc.Schema, t.desc.Name)), c.Name)
	keys := collationKeyChecks(t.desc, c.Name, cc.to)
	switch p.engine {
	case render.DialectPostgres:
		together, orphans := p.postgresPartners(t, lt, c, cp, cc, keys)
		switch {
		case together:
		case cc.folded:
			// The column's type change states the new collation: its
			// statement is the one the orphan checks guard.
			for i := range p.changes {
				if ch := &p.changes[i]; ch.path == cp && ch.changeKind == ChangeAlterType {
					ch.check = append(ch.check, orphans...)
				}
			}
		default:
			p.alterPostgresCollation(t, lt, c, cp, cc, append(keys, orphans...))
		}
	case render.DialectMySQL:
		group, ok := p.mysqlPartners(t, c, cp, cc)
		switch {
		case !ok:
			return
		case group != nil && group.done:
			// An earlier column of the group planned the change that makes
			// this one's collation too.
			return
		}
		p.mysqlGroup = group
		check := keys
		if cc.to != "" && mysqlCharset(cc.to) != mysqlCharset(cmp.Or(cc.from, lt.Collation)) {
			spelling := declaredType(p.engine, c) + " COLLATE " + p.cfg.Dialect.QuoteIdent(cc.to)
			check = append(check, mysqlValuesConvert(tableRef(t.desc).Qualified(p.cfg.Dialect), p.cfg.Dialect.QuoteIdent(c.Name), spelling)...)
		}
		p.needModify(columnDifference{kind: ChangeAlterCollation, what: "MySQL copies the table; " + cc.what, effect: EffectBreaking, rewrites: true, check: check})
	case render.DialectSQLite:
		if p.rebuildCollations == nil {
			p.rebuildCollations = map[string]collationChange{}
		}
		p.rebuildCollations[c.Name] = *cc
		var orphans checks
		if g, why := p.gatherGroup(t, c); why != "" {
			p.refuse(cp, cc.what+"; "+why, nil)
			return
		} else if len(g.keys) > 0 {
			orphans = p.orphanChecks(g, g.columns[:1], cc.to)
		}
		p.needRebuild(ChangeAlterCollation, cp, cc.what, EffectBreaking, orphans)
	}
}

// alterPostgresCollation plans the Postgres collation change cc of column c,
// with keys its duplicate checks: ALTER COLUMN ... SET DATA TYPE with the
// column's declared type and collation, refused on a column a view uses.
func (p *planner) alterPostgresCollation(t ownedTable, lt catalog.Table, c schema.Column, cp string, cc *collationChange, keys checks) {
	if views := viewsOn(lt, c.Name); len(views) > 0 {
		p.refuse(cp, fmt.Sprintf("%s; Postgres refuses to change the collation of a column a view uses (%s): change it by hand, dropping and creating the view around it", cc.what, strings.Join(views, ", ")), nil)
		return
	}
	script, table, _, err := alterPostgresType(t.def, c, false, p.cfg.Dialect)
	switch {
	case errors.Is(err, errNotAlterable):
		p.refuse(cp, fmt.Sprintf("%s; the table can be created but not altered: changing a column's collation needs the engine's own CREATE TABLE builder (%s), and this table is a %T", cc.what, builderName(p.engine), t.def), nil)
		return
	case err != nil:
		p.refuse(cp, cc.what+"; the change does not build: "+err.Error(), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeAlterCollation, path: cp, table: table,
		effect: EffectBreaking, generation: int64(p.o.c.Generation), script: script,
		detail: ChangeAlterCollation.String() + ", builds every index on the column again, the rows are not rewritten; " + cc.what,
		check:  append(checks{collationChangeCheck(catalog.Key(t.desc.Schema, t.desc.Name), c.Name, cc.from, cc.to)}, keys...),
	})
}

// collationKeyChecks is a CheckCollationDuplicates for the primary key and
// every unique index of the table desc describes that holds column, whose
// collation becomes to. A key whose part for column states a collation of
// its own (SQLite's UNIQUE (email COLLATE NOCASE)) is passed by: the key
// keeps that collation when the column's changes, so its uniqueness does
// not change and checking it under the new one would refuse a change the
// engine makes. A key's other parts that state one are compared under it.
func collationKeyChecks(desc schema.Table, column, to string) checks {
	key := catalog.Key(desc.Schema, desc.Name)
	var out checks
	if slices.Contains(desc.PrimaryKey, column) && !keyStatesCollation(desc.PrimaryKey, desc.PrimaryKeyCollations, column) {
		ch := collationDuplicatesCheck(key, column, to, schema.Index{Columns: desc.PrimaryKey, Collations: desc.PrimaryKeyCollations})
		ch.Key = slices.Clone(desc.PrimaryKey)
		out = append(out, ch)
	}
	for _, ix := range desc.Indexes {
		if ix.Unique && slices.Contains(ix.Columns, column) && !keyStatesCollation(ix.Columns, ix.Collations, column) {
			out = append(out, collationDuplicatesCheck(key, column, to, ix))
		}
	}
	return out
}

// keyStatesCollation reports whether the part of a key over columns that is
// column states a collation of its own in collations, one per column.
func keyStatesCollation(columns, collations []string, column string) bool {
	i := slices.Index(columns, column)
	return i >= 0 && i < len(collations) && collations[i] != ""
}

// mysqlCharset is the character set a MySQL collation belongs to, the name
// up to its first underscore (utf8mb4_bin, latin1_swedish_ci), utf8 read as
// MySQL 8.4 reports it, utf8mb3; empty for none.
func mysqlCharset(collation string) string {
	cs, _, _ := strings.Cut(strings.ToLower(collation), "_")
	if cs == "utf8" {
		return "utf8mb3"
	}
	return cs
}

// foldedKind is the kind of a change that folds differences of kinds: the
// first that is not a collation change, so that a change of kind
// ChangeAlterCollation holds nothing else, which is what lets its checks
// find its work done and record it without running it (change.runChecks).
func foldedKind(kinds ...ChangeKind) ChangeKind {
	for _, k := range kinds {
		if k != ChangeAlterCollation {
			return k
		}
	}
	return ChangeAlterCollation
}

// markCollationChange records that the plan changes the collation of column
// of table, qualified (schema.table).
func (p *planner) markCollationChange(table, column string) {
	if p.collationChanging == nil {
		p.collationChanging = map[string]bool{}
	}
	p.collationChanging[collationColumnKey(table, column)] = true
}

// collationColumnKey is a column's key in planner.collationChanging.
func collationColumnKey(table, column string) string { return table + "\x00" + column }

// createdTable is a table the plan creates and the changes that create it,
// p.changes[from:to].
type createdTable struct {
	t        ownedTable
	from, to int
}

// createAfterCollationChanges moves the creation of every table in made
// whose foreign key references a column the plan changes the collation of,
// and of every created table that references one so moved, after the
// owner's changes to its existing tables, keeping their creation order. A
// table is created first otherwise, before the changes that may need it.
//
// Such a table declares the key's column with the new collation, which is
// the only way MySQL takes the key, and is empty, so it needs nothing of the
// collation group a live partner is changed in (plan_collation_fk.go): no
// MODIFY, no orphan or duplicate check, no lock. What it needs is to be
// created after the change rather than before: created first, its key joins
// two columns of different collations, which MySQL refuses (3780) and
// Postgres 18 refuses where one is nondeterministic (42P21), measured on
// 2026-12-12; Postgres 17 accepts it and SQLite checks no collation, but the
// order is right there too. A key the run adds to an existing table is a
// constraint change, which runs after every other, and needs no move. On
// SQLite nothing is moved: a rebuild of an existing table that gains a key
// to the new table needs it first, and SQLite takes the key either way.
func (p *planner) createAfterCollationChanges(made []createdTable) {
	if len(p.collationChanging) == 0 || p.engine == render.DialectSQLite {
		return
	}
	moved := map[string]bool{}
	var later []createdTable
	for _, m := range made {
		self := p.qualify(catalog.Key(m.t.desc.Schema, m.t.desc.Name))
		for _, fk := range m.t.desc.ForeignKeys {
			ref := p.qualify(refKey(m.t.desc.Schema, fk.RefTable))
			if moved[ref] && ref != self || slices.ContainsFunc(fk.RefColumns, func(c string) bool { return p.collationChanging[collationColumnKey(ref, c)] }) {
				moved[self] = true
				later = append(later, m)
				break
			}
		}
	}
	if len(later) == 0 {
		return
	}
	var tail []change
	cut := map[int]bool{}
	for _, m := range later {
		for i := m.from; i < m.to; i++ {
			cut[i] = true
		}
		tail = append(tail, p.changes[m.from:m.to]...)
	}
	kept := make([]change, 0, len(p.changes))
	for i, c := range p.changes {
		if !cut[i] {
			kept = append(kept, c)
		}
	}
	kept = append(kept, tail...)
	p.changes = kept
}

// collationVisible is whether the search path finds the Postgres collation c
// declares in a schema by its bare name, as catalog.Read reports it of a
// column it reads (Column.CollationVisible), resolved as
// catalog.SameDeclaredCollation resolves a bare name: a collation of
// pg_catalog or of the default schema. It is what makes a column described
// from a declaration (a versioned plan, which reads no database) compare as
// a read one does, so a column declared "public.ci" and declared bare "ci"
// since are one collation in both modes. False for a collation declared bare
// and on MySQL and SQLite, whose collations have no schema.
func collationVisible(engine, defaultSchema string, c schema.Column) bool {
	return engine == render.DialectPostgres && c.CollationSchema != "" && c.Collation != "" &&
		(c.CollationSchema == defaultSchema || c.CollationSchema == pgCatalogSchema)
}

// pgCatalogSchema is the schema of Postgres's built-in objects, which the
// search path searches first unless it names it later.
const pgCatalogSchema = "pg_catalog"

// declaredCollationIs reports whether the live column lc of lt has the
// collation the declaration c states, empty for the default: collationIs,
// and, for a column described rather than read, the same question asked the
// other way, the description's text as the declaration and c as a column
// read (collationVisible). A versioned plan describes each column from the
// declaration its files last recorded, a bare "ci" as the text "ci", which
// collationIs, written for a catalogue's qualified names, judges different
// from a declaration "public.ci"; the reverse reading finds them one. On a
// column a catalogue read the second question changes nothing: a read
// collation is always qualified, so it equals c's text only when collationIs
// already said so.
func (p *planner) declaredCollationIs(c schema.Column, lc catalog.Column, lt catalog.Table) bool {
	if collationIs(c.Collation, lc, lt) {
		return true
	}
	return c.Collation != "" && lc.Collation != "" &&
		catalog.SameCollation(lc.Collation, catalog.Column{Collation: c.Collation, CollationVisible: collationVisible(p.engine, p.live.DefaultSchema, c)})
}

// sameLiveCollation reports whether two columns, each read or described,
// have one collation: catalog.SameCollation asked both ways, so a read
// column's qualified name and a described column's bare one meet, and
// Postgres's names are compared with their case. Two columns with none are
// alike; one with none is not like one with some.
func sameLiveCollation(a, b catalog.Column) bool {
	if a.Collation == "" || b.Collation == "" {
		return a.Collation == b.Collation
	}
	return catalog.SameCollation(a.Collation, b) || catalog.SameCollation(b.Collation, a)
}
