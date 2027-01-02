package migrate

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A rename is never guessed. Without a hint, a column the database has and
// the definitions do not, beside one they declare and the database lacks, is
// an undeclared column left in place and a column added (the report suggests
// the hint when the two have the same type); with RenameTable, RenameColumn,
// RenameIndex or RenameConstraint the live object is renamed instead.
//
// Renames are a step of their own between reading the catalogue and the
// diff, as canonicalise is: planRenames finds, from the snapshot alone, every
// object of the owner the database holds under a name a hint says it had,
// and returns the changes that rename them and the snapshot as it will read
// once they ran. The engine's questions and the diff are asked of that
// snapshot, so a renamed column is compared as the declared column, and an
// index on it as an index on the declared name; a plan lists the renames and
// then what the definitions need beside them. Auto runs an owner's renames
// first and alone, each a change with its ledger row, and then plans the
// owner again from the catalogue they made: the engine reprints a check or a
// predicate that names a renamed column with its new name only once it is
// renamed, which the snapshot planRenames returns cannot know. That snapshot
// writes the new name in place of the old one in both (renameColumnInTexts),
// which is what SQLite does to the text it keeps, and what a folded directory,
// planned without a database, needs on every engine.
//
// Each rename is breaking: a release from before it still uses the old name,
// so it refuses to start on the database by default (NewerRefuseBreaking).
// The database holding an object under both its declared name and one it
// had is refused, naming both, since either may hold the data. A table
// keeps its indexes' and constraints' names when it is renamed (measured on
// Postgres 17 and 18); its primary key is renamed with it when it has the
// name Postgres derives from the table, <table>_pkey, because a fresh
// database's CREATE TABLE names it after the declared table. Every other
// index or constraint named after the old table needs its own hint; without
// one the plan refuses to build a second copy of an index the renamed table
// already has (decision A12).

// renamePlan is one owner's renames, planned from the catalogue as it was
// read.
type renamePlan struct {
	// changes rename the owner's objects, in the order they run: each table
	// by schema and name, its own rename first, then its columns, indexes,
	// engine indexes, foreign keys and checks, each kind by declared name.
	changes []change
	// from is the name each object changes renames has now, by its path.
	from map[string]string
	// findings are the refusals: an object the database holds under two of
	// its names, or a rename the engine does not make.
	findings []Finding
	// after is the catalogue's snapshot as it reads once the renames ran,
	// including those the engine refused, so the diff never meets an old
	// name; and with every foreign key to a table or column any owner's
	// hints rename naming the new one.
	after catalog.Snapshot
}

// planRenames plans o's renames against live, the catalogue's snapshot of
// the owner's tables and of every old name a hint gives them (liveNames),
// with h the owner's resolved hints and refs every owner's table and column
// renames. It is pure, like the diff.
func planRenames(o owned, live catalog.Snapshot, h hints, refs references, cfg Config) renamePlan {
	p := &planner{engine: render.DialectName(cfg.Dialect), cfg: cfg, o: o, h: h, live: live, renaming: map[string]string{}}
	p.reads = catalogReads[p.engine]
	after := live
	after.Tables = maps.Clone(live.Tables)
	tables := slices.Concat(o.tables, o.extends)
	slices.SortFunc(tables, func(a, b ownedTable) int {
		return cmp.Or(strings.Compare(a.desc.Schema, b.desc.Schema), strings.Compare(a.desc.Name, b.desc.Name))
	})
	for _, t := range tables {
		p.renameTable(t, after.Tables)
	}
	for _, t := range o.extends {
		readExtendedRenamed(t, live, refs, after.Tables)
	}
	for key, lt := range after.Tables {
		after.Tables[key] = refs.rewrite(lt, live.DefaultSchema)
	}
	return renamePlan{changes: p.changes, from: p.renaming, findings: p.findings, after: after}
}

// renameTable plans the renames of declared table t and its objects, and
// writes the table as it will read into after, under its declared name. A
// table the database has under neither name is created by the diff and has
// nothing to rename.
func (p *planner) renameTable(t ownedTable, after map[string]catalog.Table) {
	tp := tablePath(t.desc)
	key := catalog.Key(t.desc.Schema, t.desc.Name)
	_, have := p.live.Tables[key]
	from, found := p.oldName(tp, "table", t.desc.Name, func(n string) bool {
		_, ok := p.live.Tables[catalog.Key(t.desc.Schema, n)]
		return ok
	})
	if !have && !found {
		return
	}
	tr := tableRef(t.desc)
	lt := cloneTable(p.live.Tables[key])
	if found {
		oldKey := catalog.Key(t.desc.Schema, from)
		lt = cloneTable(p.live.Tables[oldKey])
		delete(after, oldKey)
		old := sqlb.Table{Schema: t.desc.Schema, Name: from}
		newKey := derivedKeyName(t.desc.Name)
		withKey := p.engine == render.DialectPostgres && lt.PrimaryKeyName == derivedKeyName(from) && lt.PrimaryKeyName != newKey
		detail := fmt.Sprintf("from %q", from)
		if withKey {
			detail += fmt.Sprintf(", and its primary key from %q to %q", lt.PrimaryKeyName, newKey)
		}
		what := fmt.Sprintf("%s from %q", ChangeRenameTable, from)
		taken := p.nameTaken(tp, what, t.desc.Schema, t.desc.Name, "renaming the table to it would fail")
		if withKey && p.nameTaken(tp, what+fmt.Sprintf(", and its primary key from %q", lt.PrimaryKeyName), t.desc.Schema, newKey, "renaming the primary key to it would fail") {
			taken = true
		}
		liveKey := lt.PrimaryKeyName
		var notNullColumns, allColumns []string
		for _, c := range lt.Columns {
			allColumns = append(allColumns, c.Name)
			if !c.Nullable {
				notNullColumns = append(notNullColumns, c.Name)
			}
		}
		p.renameChangeUnless(taken, ChangeRenameTable, tp, old, from, detail, func() (ddl.Script, error) {
			switch p.engine {
			case render.DialectSQLite:
				return sqliteddl.AlterTable(old).Clause(sqliteddl.RenameTo(tr)).Build()
			case render.DialectMySQL:
				return mysql.RenameTable(old, tr).Build()
			}
			s, err := pg.AlterTable(old).Clause(pg.RenameTo(tr)).Build()
			if err != nil {
				return s, err
			}
			if withKey {
				k, err := pg.AlterTable(tr).Clause(pg.RenameConstraint(pg.TableConstraint{Table: tr, Name: liveKey}, pg.TableConstraint{Table: tr, Name: newKey})).Build()
				if err != nil {
					return nil, err
				}
				s = append(s, k...)
			}
			nn, err := renameNotNullConstraints(p.cfg.Dialect, tr, from, notNullColumns)
			if err != nil {
				return nil, err
			}
			s = append(s, nn...)
			sq, err := renameOwnedSequences(p.cfg.Dialect, tr, from, allColumns)
			return append(s, sq...), err
		})
		lt.Name = t.desc.Name
		if withKey {
			lt.PrimaryKeyName = newKey
		}
	}
	// Each kind's names are read from lt as the renames before it left it.
	for _, c := range sortedNames(columnNames(&t.desc)) {
		cp := tp + " column " + quote(c)
		if from, ok := p.oldName(cp, "column", c, func(n string) bool {
			return slices.ContainsFunc(lt.Columns, func(lc catalog.Column) bool { return lc.Name == n })
		}); ok {
			p.renameChange(ChangeRenameColumn, cp, tr, from, fmt.Sprintf("from %q", from), func() (ddl.Script, error) {
				rename := ddl.RenameColumn(sqlb.Col[any](tr, from), sqlb.Col[any](tr, c))
				switch p.engine {
				case render.DialectSQLite:
					return sqliteddl.AlterTable(tr).Action(rename).Build()
				case render.DialectMySQL:
					return mysql.AlterTable(tr).Action(rename).Build()
				}
				return pg.AlterTable(tr).Action(rename).Build()
			})
			renameColumnIn(&lt, from, c)
			renameColumnInTexts(&lt, from, p.cfg.Dialect.QuoteIdent(c))
			renameColumnInSettings(lt.Settings, from, c, p.cfg.Dialect.QuoteIdent(c))
		}
	}
	hasIndex := func(n string) bool {
		return slices.ContainsFunc(lt.Indexes, func(ix schema.Index) bool { return ix.Name == n }) ||
			slices.ContainsFunc(lt.EngineIndexes, func(ix schema.EngineIndexRef) bool { return ix.Name == n })
	}
	for _, kind := range []struct {
		word  string
		names []string
	}{{"index", indexNames(&t.desc)}, {"engine_index", engineIndexNames(&t.desc)}} {
		for _, ix := range sortedNames(kind.names) {
			if p.engine == render.DialectSQLite && declaresConstraint(t, ix) {
				// Only the table's rebuild names a constraint, so the diff
				// plans its rename (plan_keys.go).
				continue
			}
			ip := tp + " " + kind.word + " " + quote(ix)
			if from, ok := p.oldName(ip, "index", ix, hasIndex); ok {
				failing := "ALTER INDEX ... RENAME TO it would fail"
				if p.engine == render.DialectSQLite {
					failing = "the rename, which SQLite makes by dropping the index and building it again, would fail, or with IF NOT EXISTS leave the table without the index"
				}
				taken := p.nameTaken(ip, fmt.Sprintf("%s from %q", ChangeRenameIndex, from), t.desc.Schema, ix, failing)
				p.renameChangeUnless(taken, ChangeRenameIndex, ip, tr, from, fmt.Sprintf("from %q", from), func() (ddl.Script, error) {
					switch p.engine {
					case render.DialectSQLite:
						return renameSQLiteIndex(t.def, from, ix)
					case render.DialectMySQL:
						return renameMySQLIndex(tr, from, ix)
					}
					return pg.RenameIndex(pg.Index{Schema: t.desc.Schema, Name: from}, pg.Index{Name: ix}).Build()
				})
				renameIndexIn(&lt, from, ix)
			}
		}
	}
	hasConstraint := func(n string) bool {
		return slices.ContainsFunc(lt.ForeignKeys, func(fk schema.ForeignKey) bool { return fk.Name == n }) ||
			slices.ContainsFunc(lt.Checks, func(c schema.Check) bool { return c.Name == n })
	}
	for _, c := range p.constraintPaths(t) {
		if from, ok := p.oldName(c.path, "constraint", c.name, hasConstraint); ok {
			renaming := lt
			p.renameChange(ChangeRenameConstraint, c.path, tr, from, fmt.Sprintf("from %q", from), func() (ddl.Script, error) {
				if p.engine == render.DialectMySQL {
					return renameMySQLConstraint(t.def, renaming, from, c.name)
				}
				return pg.AlterTable(tr).Clause(pg.RenameConstraint(pg.TableConstraint{Table: tr, Name: from}, pg.TableConstraint{Table: tr, Name: c.name})).Build()
			})
			renameConstraintIn(&lt, from, c.name)
		}
	}
	after[key] = lt
}

// namedPath is a declared object's name and path.
type namedPath struct{ name, path string }

// constraintPaths is the declared foreign keys and checks of t whose names
// the engine's catalogue reads, sorted by path: a catalogue that reads no
// checks reads no check names. SQLite renames a constraint only by rebuilding
// the table, which the diff plans (compareChecks, compareForeignKeys), so it
// has none here.
func (p *planner) constraintPaths(t ownedTable) []namedPath {
	tp := tablePath(t.desc)
	var out []namedPath
	if p.engine == render.DialectSQLite {
		return nil
	}
	for _, fk := range t.desc.ForeignKeys {
		out = append(out, namedPath{fk.Name, tp + " foreign_key " + quote(fk.Name)})
	}
	if p.reads.checks {
		for _, c := range t.desc.Checks {
			out = append(out, namedPath{c.Name, tp + " check " + quote(c.Name)})
		}
	}
	slices.SortFunc(out, func(a, b namedPath) int { return strings.Compare(a.path, b.path) })
	return out
}

// oldName is the name the rename hint at path says the object declared as
// name had, when the database has the object under that name and not under
// name: the name to rename it from. The database having it under both, or
// under two of its old names, is refused, naming them: renaming one onto the
// other is not possible, and either may hold the data.
func (p *planner) oldName(path, word, name string, has func(string) bool) (string, bool) {
	var olds []string
	for _, old := range p.h.renamedFrom[path] {
		if has(old) {
			olds = append(olds, old)
		}
	}
	switch {
	case len(olds) == 0:
		return "", false
	case has(name):
		p.refuse(path, fmt.Sprintf("the database has both %s %q and %q, the name a rename hint says it had; a rename cannot leave both, and either may hold the data: drop or rename the one that is not the declared %s by hand, or remove the hint", word, name, olds[0], word), nil)
		return "", false
	case len(olds) > 1:
		p.refuse(path, fmt.Sprintf("the database has %s %q under %d of the names a rename hint says it had (%s); rename the one that holds the data by hand, or remove the others", word, name, len(olds), quoteEach(olds)), nil)
		return "", false
	}
	return olds[0], true
}

// renameChangeUnless is renameChange, unless the rename was refused
// already (taken), when it plans nothing: the snapshot is still written as
// the rename leaves it, as for any refused rename, so the diff meets no old
// name.
func (p *planner) renameChangeUnless(refused bool, k ChangeKind, path string, locks sqlb.Table, from, detail string, build func() (ddl.Script, error)) {
	if !refused {
		p.renameChange(k, path, locks, from, detail, build)
	}
}

// renameChange plans the rename of kind k of the object at path from its old
// name, rendered by build, on table locks, the relation it takes its lock on:
// a breaking change, or a refusal on an engine that does not make it.
func (p *planner) renameChange(k ChangeKind, path string, locks sqlb.Table, from, detail string, build func() (ddl.Script, error)) {
	if changeEngines[k].on(p.engine) != supportRuns {
		p.notPlanned(k, path, fmt.Sprintf("the database has it as %q", from))
		return
	}
	script, err := build()
	if err != nil {
		p.refuse(path, fmt.Sprintf("the %s does not build: %v", k, err), nil)
		return
	}
	p.changes = append(p.changes, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: k, path: path, table: locks.Qualified(p.cfg.Dialect),
		effect: EffectBreaking, generation: int64(p.o.c.Generation), script: script,
		detail: fmt.Sprintf("%s %s; breaking: a release from before it still uses %q", k, detail, from),
	})
	p.renaming[path] = from
}

// derivedKeyName is the name Postgres gives the primary key of table when
// its definition names none: <table>_pkey, the table's name cut to fit
// (postgresObjectName).
func derivedKeyName(table string) string { return postgresObjectName(table, "", "pkey") }

// postgresObjectName is the name Postgres makes for an object it names
// itself, makeObjectName in its source: name1, "_" and name2 when there is
// one, "_" and label, with name1 and name2 cut until the whole fits the 63
// bytes an identifier keeps, the longer of the two one byte at a time, each
// then at a character boundary. Measured on Postgres 17: of a 62-byte table, the
// primary key is the table's first 58 bytes and _pkey, a UNIQUE on
// token_hash its first 48 bytes and _token_hash_key, a UNIQUE on (a, b) its
// first 55 bytes and _a_b_key.
func postgresObjectName(name1, name2, label string) string {
	const limit = 63
	overhead := len(label) + 1
	if name2 != "" {
		overhead++
	}
	n1, n2 := len(name1), len(name2)
	for n1+n2 > limit-overhead {
		if n1 > n2 {
			n1--
		} else {
			n2--
		}
	}
	out := cutToCharacter(name1, n1)
	if name2 != "" {
		out += "_" + cutToCharacter(name2, n2)
	}
	return out + "_" + label
}

// cutToCharacter is s's first n bytes, less the bytes of a character n cuts.
func cutToCharacter(s string, n int) string {
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// postgresKeyName is the name Postgres gives a UNIQUE constraint on columns
// of table when its definition names none: <table>_<columns>_key, cut to fit
// (postgresObjectName), the columns joined by "_" until they reach 64
// bytes, as ChooseIndexNameAddition joins them. A name already taken gets a
// number Postgres picks at that moment, which this cannot know.
func postgresKeyName(table string, columns []string) string {
	var cols string
	for _, c := range columns {
		if cols != "" {
			cols += "_"
		}
		cols += c
		if len(cols) >= 64 {
			break
		}
	}
	return postgresObjectName(table, cols, "key")
}

// sortedNames is names sorted, a copy.
func sortedNames(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)
	return out
}

// cloneTable is a copy of lt whose slices renaming may write to without
// changing lt.
func cloneTable(lt catalog.Table) catalog.Table {
	lt.Columns = slices.Clone(lt.Columns)
	lt.PrimaryKey = slices.Clone(lt.PrimaryKey)
	lt.Indexes = slices.Clone(lt.Indexes)
	for i := range lt.Indexes {
		lt.Indexes[i].Columns = slices.Clone(lt.Indexes[i].Columns)
		lt.Indexes[i].Include = slices.Clone(lt.Indexes[i].Include)
	}
	lt.EngineIndexes = slices.Clone(lt.EngineIndexes)
	lt.InvalidIndexes = slices.Clone(lt.InvalidIndexes)
	lt.UniqueConstraints = slices.Clone(lt.UniqueConstraints)
	for i := range lt.UniqueConstraints {
		lt.UniqueConstraints[i].Columns = slices.Clone(lt.UniqueConstraints[i].Columns)
	}
	lt.ForeignKeys = slices.Clone(lt.ForeignKeys)
	for i := range lt.ForeignKeys {
		lt.ForeignKeys[i].Columns = slices.Clone(lt.ForeignKeys[i].Columns)
		lt.ForeignKeys[i].RefColumns = slices.Clone(lt.ForeignKeys[i].RefColumns)
	}
	lt.Checks = slices.Clone(lt.Checks)
	lt.NotValid = slices.Clone(lt.NotValid)
	lt.Settings = slices.Clone(lt.Settings)
	return lt
}

// renamed is the names with from replaced by to, in place.
func renamed(names []string, from, to string) {
	for i, n := range names {
		if n == from {
			names[i] = to
		}
	}
}

// renameColumnIn renames column from to to in lt, a clone, wherever the
// catalogue names it: the column itself, the primary key, and the columns of
// its indexes and foreign keys.
func renameColumnIn(lt *catalog.Table, from, to string) {
	for i := range lt.Columns {
		if lt.Columns[i].Name == from {
			lt.Columns[i].Name = to
		}
	}
	renamed(lt.PrimaryKey, from, to)
	for i := range lt.Indexes {
		renamed(lt.Indexes[i].Columns, from, to)
		renamed(lt.Indexes[i].Include, from, to)
	}
	for i := range lt.UniqueConstraints {
		renamed(lt.UniqueConstraints[i].Columns, from, to)
	}
	for i := range lt.ForeignKeys {
		renamed(lt.ForeignKeys[i].Columns, from, to)
	}
}

// renameColumnInTexts writes the quoted name to in place of column from in
// every check, partial index's predicate and generated expression of lt, a
// clone, as an engine's RENAME COLUMN rewrites what it keeps of each. Without it a check whose text still named the old
// column would be planned as a changed one, and could not be carried through
// a rebuild that no longer has the column (plan_sqlite_carry.go).
func renameColumnInTexts(lt *catalog.Table, from, to string) {
	for i := range lt.Checks {
		lt.Checks[i].Expr = renameInCheck(lt.Checks[i].Expr, from, to)
	}
	for i := range lt.Indexes {
		lt.Indexes[i].Where = renameInCheck(lt.Indexes[i].Where, from, to)
	}
	for i := range lt.Columns {
		lt.Columns[i].Generated.Expr = renameInCheck(lt.Columns[i].Generated.Expr, from, to)
	}
}

// renameIndexIn renames index from to to in lt, a clone, in whichever list
// holds it, with the Postgres UNIQUE constraint it is of, whose name it has.
func renameIndexIn(lt *catalog.Table, from, to string) {
	renameObjectInSettings(lt.Settings, from, to, schema.SettingOfIndex)
	for i := range lt.Indexes {
		if lt.Indexes[i].Name == from {
			lt.Indexes[i].Name = to
		}
	}
	for i, u := range lt.UniqueConstraints {
		if u.Index == from {
			lt.UniqueConstraints[i].Name, lt.UniqueConstraints[i].Index = to, to
		}
	}
	for i := range lt.EngineIndexes {
		if lt.EngineIndexes[i].Name == from {
			lt.EngineIndexes[i].Name = to
		}
	}
	for i := range lt.InvalidIndexes {
		if lt.InvalidIndexes[i].Name == from {
			lt.InvalidIndexes[i].Name = to
		}
	}
}

// renameConstraintIn renames constraint from to to in lt, a clone: a
// foreign key or a check, and its NotValid entry.
func renameConstraintIn(lt *catalog.Table, from, to string) {
	renameObjectInSettings(lt.Settings, from, to, schema.SettingOfConstraint)
	for i := range lt.ForeignKeys {
		if lt.ForeignKeys[i].Name == from {
			lt.ForeignKeys[i].Name = to
		}
	}
	for i := range lt.Checks {
		if lt.Checks[i].Name == from {
			lt.Checks[i].Name = to
		}
	}
	renamed(lt.NotValid, from, to)
}

// readExtendedRenamed makes after read table t, which the owner extends and
// another owner renames (refs), under its declared name when the snapshot
// has it only under its old one: in a plan made from one snapshot (PlanDB,
// Check, Status) the table's owner's rename has not run, and the owner's
// columns and indexes on it would read as missing. Auto plans each owner
// after the ones before it ran, so it finds the table under its new name and
// this does nothing. The table's owner plans the rename; this plans nothing.
func readExtendedRenamed(t ownedTable, live catalog.Snapshot, refs references, after map[string]catalog.Table) {
	key := catalog.Key(t.desc.Schema, t.desc.Name)
	if _, ok := after[key]; ok {
		return
	}
	for _, old := range extendedOldNames(t, refs) {
		lt, ok := live.Tables[old]
		if !ok {
			continue
		}
		lt = cloneTable(lt)
		lt.Name = t.desc.Name
		after[key] = lt
		return
	}
}

// extendedOldNames is every name, as catalog.Key writes it, that another
// owner's rename hint (refs) says extended table t had, sorted.
func extendedOldNames(t ownedTable, refs references) []string {
	var out []string
	for old, to := range refs.tables {
		// The key is catalog.Key(schema, old name): the extended table's
		// schema, or bare in the default one.
		sameSchema := !strings.Contains(old, ".")
		if t.desc.Schema != "" {
			sameSchema = strings.HasPrefix(old, t.desc.Schema+".")
		}
		if to == t.desc.Name && sameSchema {
			out = append(out, old)
		}
	}
	slices.Sort(out)
	return out
}

// references is every table and column rename the hints of a run's owners
// make, by the names a foreign key's reference reads in the catalogue: a
// foreign key on one owner's table to a table another owner renames still
// reads the old name until that owner's renames ran, which in a plan made
// from one snapshot (PlanDB, Check, Inspect) is never, and would read as a
// foreign key whose reference changed.
type references struct {
	// tables is each renamed table's new name, by its old name as
	// catalog.Key writes it: bare in the default schema.
	tables map[string]string
	// columns is each renamed column's new name by its old one, by its
	// table's declared name as catalog.Key writes it.
	columns map[string]map[string]string
}

// referencesOf is the table and column renames the hints of owners make.
// Validation resolved every hint, so each names a declared object.
func referencesOf(owners []owned) references {
	r := references{tables: map[string]string{}, columns: map[string]map[string]string{}}
	for _, o := range owners {
		for _, h := range o.c.Renames {
			switch h.kind {
			case kindTable:
				r.tables[catalog.Key(h.table.Schema, h.from)] = h.to
			case kindColumn:
				key := catalog.Key(h.table.Schema, h.table.Name)
				if r.columns[key] == nil {
					r.columns[key] = map[string]string{}
				}
				r.columns[key][h.from] = h.to
			}
		}
	}
	return r
}

// rewrite is lt with every foreign key to a renamed table or column naming
// the new one. A reference reads "schema.table" whatever the declaration
// wrote, so a table of defaultSchema is also looked up bare.
func (r references) rewrite(lt catalog.Table, defaultSchema string) catalog.Table {
	if len(r.tables) == 0 && len(r.columns) == 0 {
		return lt
	}
	fks := slices.Clone(lt.ForeignKeys)
	for i, fk := range fks {
		sch, name, ok := strings.Cut(fk.RefTable, ".")
		if !ok {
			continue
		}
		keys := []string{fk.RefTable}
		if sch == defaultSchema {
			keys = append(keys, name)
		}
		for _, k := range keys {
			if to, ok := r.tables[k]; ok {
				name = to
				fks[i].RefTable = sch + "." + to
				break
			}
		}
		keys = []string{sch + "." + name}
		if sch == defaultSchema {
			keys = append(keys, name)
		}
		for _, k := range keys {
			if cols, ok := r.columns[k]; ok {
				ref := slices.Clone(fk.RefColumns)
				for j, c := range ref {
					if to, ok := cols[c]; ok {
						ref[j] = to
					}
				}
				fks[i].RefColumns = ref
				break
			}
		}
	}
	lt.ForeignKeys = fks
	return lt
}

// renameOwnedSequences renames, after table from was renamed to tr, the
// sequence each of columns owns (a serial or bigserial column's, or an
// identity column's) whose name is the one Postgres derived from the old
// table, <table>_<column>_seq cut to fit (postgresObjectName), or that name
// with the number Postgres appends when another relation of the schema
// already had it, to the name a fresh CREATE TABLE of tr gives it. Postgres
// keeps a sequence's name when its table is renamed, and the column's
// default follows the sequence by its oid, so without this a renamed table
// and a fresh one differ only in that name (pg_dump prints the old one). The
// sequence is found by its ownership in pg_depend, so a sequence the column
// does not own, or one named by hand, is left alone, and so is one whose new
// name another relation of the schema already holds. One DO block per
// table.
func renameOwnedSequences(d render.Dialect, tr sqlb.Table, from string, columns []string) (ddl.Script, error) {
	lit, ok := d.(render.LiteralQuoting)
	if !ok {
		return nil, fmt.Errorf("%w: the Postgres dialect writes no literal", render.ErrUnsupportedDialect)
	}
	var firstErr error
	q := func(v string) string {
		out, err := lit.QuoteLiteral(v)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return out
	}
	var rows []string
	for _, c := range columns {
		was, now := postgresObjectName(from, c, "seq"), postgresObjectName(tr.Name, c, "seq")
		if was != now {
			rows = append(rows, "("+q(c)+", "+q(was)+", "+q(now)+")")
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	table := q(tr.Qualified(d))
	if firstErr != nil {
		return nil, firstErr
	}
	sql := "DO $sqlb_owned_seq$ DECLARE r record; BEGIN FOR r IN " +
		"SELECT s.oid::regclass AS seq, v.now FROM pg_catalog.pg_depend dep " +
		"JOIN pg_catalog.pg_class s ON s.oid = dep.objid AND s.relkind = 'S' " +
		"JOIN pg_catalog.pg_attribute a ON a.attrelid = dep.refobjid AND a.attnum = dep.refobjsubid " +
		"JOIN (VALUES " + strings.Join(rows, ", ") + ") AS v(col, was, now) ON v.col = a.attname " +
		"WHERE dep.classid = 'pg_catalog.pg_class'::regclass AND dep.refclassid = 'pg_catalog.pg_class'::regclass " +
		"AND dep.refobjid = " + table + "::regclass AND dep.deptype IN ('a', 'i') " +
		"AND left(s.relname, length(v.was)) = v.was AND substr(s.relname, length(v.was) + 1) ~ '^[0-9]*$' AND s.relname <> v.now " +
		"AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_class o WHERE o.relname = v.now AND o.relnamespace = s.relnamespace) " +
		"LOOP EXECUTE format('ALTER SEQUENCE %s RENAME TO %I', r.seq, r.now); END LOOP; END $sqlb_owned_seq$"
	return ddl.Script{{SQL: sql, Transactional: true}}, nil
}

// renameNotNullConstraints renames, after table from was renamed to tr, the
// NOT NULL constraint of each of columns whose name is the one Postgres
// derived from the old table, <table>_<column>_not_null cut to fit
// (postgresObjectName), or that name with the number Postgres appends when
// another constraint in the schema already had it, to the name a fresh
// CREATE TABLE of tr gives it. Postgres 18 catalogues NOT NULL as a named
// constraint and keeps its name when the table is renamed, so without this a
// renamed table and a fresh one differ in those names (pg_dump prints the
// old ones). The constraint is found by its column in the catalogue, so a
// name given by hand is left alone, and on Postgres 17, which has no such
// constraint, the statement finds nothing. One DO block per table.
func renameNotNullConstraints(d render.Dialect, tr sqlb.Table, from string, columns []string) (ddl.Script, error) {
	lit, ok := d.(render.LiteralQuoting)
	if !ok {
		return nil, fmt.Errorf("%w: the Postgres dialect writes no literal", render.ErrUnsupportedDialect)
	}
	var firstErr error
	q := func(v string) string {
		out, err := lit.QuoteLiteral(v)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return out
	}
	var rows []string
	for _, c := range columns {
		was, now := postgresObjectName(from, c, "not_null"), postgresObjectName(tr.Name, c, "not_null")
		if was != now {
			rows = append(rows, "("+q(c)+", "+q(was)+", "+q(now)+")")
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	table := q(tr.Qualified(d))
	if firstErr != nil {
		return nil, firstErr
	}
	sql := "DO $sqlb_not_null$ DECLARE r record; BEGIN FOR r IN " +
		"SELECT con.conname, v.now FROM pg_catalog.pg_constraint con " +
		"JOIN pg_catalog.pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = con.conkey[1] " +
		"JOIN (VALUES " + strings.Join(rows, ", ") + ") AS v(col, was, now) ON v.col = a.attname " +
		"WHERE con.conrelid = " + table + "::regclass AND con.contype = 'n' AND cardinality(con.conkey) = 1 " +
		"AND left(con.conname, length(v.was)) = v.was AND substr(con.conname, length(v.was) + 1) ~ '^[0-9]*$' AND con.conname <> v.now " +
		"LOOP EXECUTE format('ALTER TABLE %s RENAME CONSTRAINT %I TO %I', " + table + ", r.conname, r.now); END LOOP; END $sqlb_not_null$"
	return ddl.Script{{SQL: sql, Transactional: true}}, nil
}
