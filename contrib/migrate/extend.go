package migrate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// An extension is one owner's columns and indexes on a table another owner
// declares: a plugin that adds a column to its library's users table is an
// owner of its own, with its own generation and ledger rows, and the table
// stays its library's. Each column and index of the table therefore has one
// owner, and the run keeps the two apart:
//
//   - Order: an owner that extends a table is planned after the table's
//     owner (ownerOrder), so the table exists when its columns are added.
//   - The split of the live table (claims): every name an owner says
//     anything about on a table, a column or index it declares, renames from
//     or retires, is that owner's, and two owners saying something about one
//     name is refused naming both. The table's owner then compares the table
//     without the extensions' objects, so it never reports one as
//     undeclared, and the extending owner compares only its own, as a table
//     it owns with no key, no foreign key and no check: every change kind a
//     table's column or index has (add, default, NOT NULL, type, rename,
//     replace, retire and drop) is planned for it the same way, recorded
//     under the extending owner, and judged against its own recorded state.
//   - The state: the extension is part of the extending owner's canonical
//     encoding, at the table's path, with `extends true`, so changing it
//     needs that owner's new generation and never the table owner's.
//
// A column the live table has that no owner names stays the table owner's,
// reported as undeclared, so a plugin taken out of the list leaves its
// columns in place and reported, as a removed contribution leaves its tables.

// TableExtension is an owner's columns and indexes on a table another
// contribution of the run declares, the extension of a library's table by a
// plugin that is an owner of its own: the plugin's columns are added after
// the table exists, recorded under the plugin, and compared on every run as
// the plugin's, while the table's owner never sees them.
//
// Columns are the same specs CreateTable.Column takes, over the extended
// table: ddl.Column(sqlb.Col[bool](users, "two_factor_enabled")).As(...).
// Indexes are the values CreateTable.Index takes, written for the run's
// engine, and may name the extended table's other columns besides the
// extension's own. Validation refuses an extension of a table no
// contribution of the run declares, a column or index on another table, a
// name the table's owner or another extension also declares, renames from
// or retires, and a second extension of one table by one owner.
//
// An extension's columns and indexes are renamed and retired by the
// extending owner's own Contribution.Renames and Retired, naming the extended
// table (RenameColumn(sqlb.Col[T](users, "new"), "old"),
// RetireColumn(users, "old")). An extension with no column and no index is
// valid: it is what keeps the table the owner's to retire a column on once
// the plugin declares none.
//
// Checks are CHECKs declared inside the extension's own columns,
// pg.ColumnOneOf(...), sqlite.ColumnOneOf(...) or mysql.ColumnOneOf(...) and
// their ColumnCheck, written for the run's engine: an enum column a plugin
// adds keeps its values in the database, on SQLite too, which cannot add a
// constraint to a table afterwards. Each arrives with its column's ADD
// COLUMN, is the extending owner's like its columns (the table's owner never
// sees it, and a name the owner or another extension declares is refused),
// and is replaced when its predicate changes. A check on a column the
// extension does not declare is refused.
type TableExtension struct {
	// Table is the extended table, as its owner declares it.
	Table sqlb.Table
	// Columns are the columns the extension adds, each on Table.
	Columns []ddl.ColumnSpec
	// Indexes are the indexes the extension adds, each on Table and named.
	Indexes []ExtensionIndex
	// Checks are the CHECKs declared inside the extension's columns.
	Checks []ExtensionCheck
}

// ExtensionCheck is a CHECK declared inside one of an extension's columns:
// every engine's ColumnCheck and ColumnOneOf is one. It is an interface
// without a dialect, as ExtensionIndex is, and validation refuses one not
// written for the run's engine.
type ExtensionCheck interface {
	// ColumnChecker's ColumnCheck is the check as a table constraint.
	ddl.ColumnChecker
	// Target is the column whose definition carries the check.
	Target() ddl.ColumnRef
}

// ExtensionIndex is an index an extension declares: every engine's CREATE
// INDEX builder is one (pg.CreateIndex(...), sqlite.CreateIndex(...),
// mysql.CreateIndex(...)), the values CREATE TABLE carries with Index. It is
// an interface without a dialect, so one TableExtension type serves every
// engine; validation refuses an index not written for the run's engine, as it
// refuses a table.
type ExtensionIndex interface {
	// NamedIndex is the index's name and its table.
	NamedIndex
	// ColumnNamer's NamedColumns is every column the index names.
	ddl.ColumnNamer
	// BuildIndex renders the index.
	BuildIndex(ifNotExists bool) (ddl.Script, error)
	// Describe is the index as schema describes it, or an error wrapping
	// ddl.ErrNotDescribable for one schema has no place for.
	Describe() (schema.Index, error)
}

// errExtension is an extension that cannot be described for the run's
// engine: a column or index on another table, an index of another engine, a
// column spec that declares more than a column.
var errExtension = errors.New("migrate: the table extension cannot be described")

// extensionTable is x described for engine, as the owner's diff reads it: a
// table holding the extension's columns and indexes only, whose definition
// is the engine's CREATE TABLE builder carrying them, so ADD COLUMN, a
// changed type and every index change are rendered from it as for an owned
// table. The builder is never built whole, since its indexes may name the
// extended table's other columns.
func extensionTable(engine string, x TableExtension) (ownedTable, error) {
	switch engine {
	case render.DialectPostgres:
		return describeExtension(pg.Dialect{}, x)
	case render.DialectSQLite:
		return describeExtension(sqliteddl.Dialect{}, x)
	case render.DialectMySQL:
		return describeExtension(mysql.Dialect{}, x)
	}
	return ownedTable{}, fmt.Errorf("%w: engine %s has no CREATE TABLE builder", errExtension, engine)
}

// describeExtension is extensionTable for dialect d.
func describeExtension[D render.Dialect](d D, x TableExtension) (ownedTable, error) {
	if x.Table.Name == "" {
		return ownedTable{}, fmt.Errorf("%w: it names no table", errExtension)
	}
	desc := schema.Table{Schema: x.Table.Schema, Name: x.Table.Name}
	ct := ddl.NewCreateTable(d, x.Table).Columns(x.Columns)
	if len(x.Columns) > 0 {
		cd, err := ct.Describe()
		if err != nil {
			return ownedTable{}, fmt.Errorf("%w: %w", errExtension, err)
		}
		if len(cd.PrimaryKey) > 0 || len(cd.ForeignKeys) > 0 || len(cd.Checks) > 0 || len(cd.Indexes) > 0 || len(cd.EngineIndexes) > 0 {
			return ownedTable{}, fmt.Errorf("%w: a column spec declares a key, a foreign key, a check or an index; an extension adds columns and indexes, and its columns' checks through Checks", errExtension)
		}
		desc.Columns, desc.Settings = cd.Columns, extensionSettings(cd)
	}
	if len(x.Checks) > 0 {
		var err error
		var cd schema.Table
		if ct, cd, err = extensionChecks(d, ct, x); err != nil {
			return ownedTable{}, err
		}
		desc.Checks, desc.Settings = cd.Checks, extensionSettings(cd)
	}
	carried := make([]ddl.CarriedIndex[D], 0, len(x.Indexes))
	for i, ix := range x.Indexes {
		if isNil(ix) {
			return ownedTable{}, fmt.Errorf("%w: index %d is nil", errExtension, i+1)
		}
		ci, ok := ix.(ddl.CarriedIndex[D])
		if !ok {
			return ownedTable{}, fmt.Errorf("%w: index %q is a %T, not an index written for %s", errExtension, ix.IndexName(), ix, render.DialectName(d))
		}
		if t := ix.ClauseTable(); t.Schema != x.Table.Schema || t.Name != x.Table.Name {
			return ownedTable{}, fmt.Errorf("%w: index %q is on table %q, not the extended table %q", errExtension, ix.IndexName(), ddl.RefTableName(t.Schema, t.Name), refName(x.Table))
		}
		id, err := ix.Describe()
		switch {
		case errors.Is(err, ddl.ErrNotDescribable):
			desc.EngineIndexes = append(desc.EngineIndexes, schema.EngineIndexRef{Name: ix.IndexName()})
		case err != nil:
			return ownedTable{}, fmt.Errorf("%w: index %q: %w", errExtension, ix.IndexName(), err)
		default:
			desc.Indexes = append(desc.Indexes, id)
		}
		script, err := ix.BuildIndex(false)
		if err != nil {
			return ownedTable{}, fmt.Errorf("%w: index %q: %w", errExtension, ix.IndexName(), err)
		}
		desc.Settings = append(desc.Settings, ddl.ScriptSettings(d, script)...)
		carried = append(carried, ci)
	}
	return ownedTable{def: ct.Index(carried...), desc: desc}, nil
}

// extensionChecks adds x's checks to ct, the extension's CREATE TABLE
// builder, as the column clauses they are, so the column's ADD COLUMN writes
// each, and describes the table with them. A nil check, one written for another engine, and
// one on a column the extension does not declare are refused.
func extensionChecks[D render.Dialect](d D, ct *ddl.CreateTableReady[D], x TableExtension) (*ddl.CreateTableReady[D], schema.Table, error) {
	clauses := make([]ddl.TableClause[D], 0, len(x.Checks))
	for i, ck := range x.Checks {
		if isNil(ck) {
			return nil, schema.Table{}, fmt.Errorf("%w: check %d is nil", errExtension, i+1)
		}
		cc, ok := ck.(ddl.ColumnClause[D])
		if !ok {
			return nil, schema.Table{}, fmt.Errorf("%w: check %d is a %T, not a check written for %s", errExtension, i+1, ck, render.DialectName(d))
		}
		t := ck.Target()
		if t == nil || !slices.ContainsFunc(x.Columns, func(c ddl.ColumnSpec) bool { return c.ColumnName() == t.Name() }) {
			name := ""
			if t != nil {
				name = t.Name()
			}
			return nil, schema.Table{}, fmt.Errorf("%w: check %d is on column %q, which the extension does not declare; an extension checks its own columns", errExtension, i+1, name)
		}
		clauses = append(clauses, cc)
	}
	ct = ct.Clause(clauses...)
	cd, err := ct.Describe()
	if err != nil {
		return nil, schema.Table{}, fmt.Errorf("%w: %w", errExtension, err)
	}
	return ct, cd, nil
}

// extensionSettings is the settings cd, the extension's columns as a table of
// their own, has of its objects: the table's are its owner's.
func extensionSettings(cd schema.Table) []schema.Setting {
	return slices.DeleteFunc(cd.Settings, func(s schema.Setting) bool {
		return s.Of == schema.SettingOfTable || s.Of == schema.SettingOfPrimaryKey
	})
}

// extensionDescriptions describes every extension of c for d's engine, in
// the order written.
func extensionDescriptions(d render.Dialect, c Contribution) ([]ownedTable, error) {
	out := make([]ownedTable, 0, len(c.Extend))
	for _, x := range c.Extend {
		t, err := extensionTable(render.DialectName(d), x)
		if err != nil {
			return nil, fmt.Errorf("%s extends %s: %w", c.Owner, tablePath(schema.Table{Schema: x.Table.Schema, Name: x.Table.Name}), err)
		}
		out = append(out, t)
	}
	return out, nil
}

// hintTables is every table an owner's hints resolve against: the tables it
// declares and the tables it extends, each holding only its extension.
func (o owned) hintTables() []schema.Table {
	return append(descriptions(o.tables), descriptions(o.extends)...)
}

// objectClaim is one owner saying something about one name on one table.
type objectClaim struct {
	// owner is the owner's label.
	owner string
	// what says what the owner says of the name: "declares", "renames from",
	// "retires".
	what string
}

// tableClaims is every name on one table some owner says something about,
// by the kind's word ("column" or "index") and the name.
type tableClaims map[string]map[string]objectClaim

// claims is the run's tableClaims of every table an owner extends, by the
// table's catalogue key, and the extended tables' owners.
type claims struct {
	tables map[string]tableClaims
	// extendedBy is, for each owner, the keys of the tables it extends.
	extendedBy map[string]map[string]bool
}

// claimsOf gathers what every owner says about each name on a table any
// owner extends, and the refusals: two owners saying something about one
// name on one table. The first owner, in the order given, keeps the name.
func claimsOf(owners []owned) (claims, []refusal) {
	cl := claims{tables: map[string]tableClaims{}, extendedBy: map[string]map[string]bool{}}
	for _, o := range owners {
		for _, x := range o.extends {
			key := catalog.Key(x.desc.Schema, x.desc.Name)
			cl.tables[key] = tableClaims{"column": {}, "index": {}, "check": {}}
			if cl.extendedBy[o.c.Owner] == nil {
				cl.extendedBy[o.c.Owner] = map[string]bool{}
			}
			cl.extendedBy[o.c.Owner][key] = true
		}
	}
	var out []refusal
	claim := func(o owned, t sqlb.Table, kind, name, what string) {
		tc, ok := cl.tables[catalog.Key(t.Schema, t.Name)]
		if !ok || name == "" {
			return
		}
		path := tablePath(schema.Table{Schema: t.Schema, Name: t.Name}) + " " + kind + " " + quote(name)
		if prev, ok := tc[kind][name]; ok {
			// Two owners declaring one index name is checkNamesUnique's,
			// whatever the tables.
			bothDeclare := kind == "index" && what == "declares" && prev.what == "declares"
			if prev.owner != o.label && !bothDeclare {
				out = append(out, refusal{owner: o.label, object: path, reason: fmt.Sprintf("%s it, and %s %s it; a column, index or check on a table has one owner", what, prev.owner, prev.what)})
			}
			return
		}
		tc[kind][name] = objectClaim{owner: o.label, what: what}
	}
	for _, o := range owners {
		for _, t := range slices.Concat(o.tables, o.extends) {
			tr := tableRef(t.desc)
			for _, c := range t.desc.Columns {
				claim(o, tr, "column", c.Name, "declares")
			}
			for _, ix := range t.desc.Indexes {
				claim(o, tr, "index", ix.Name, "declares")
			}
			for _, ix := range t.desc.EngineIndexes {
				claim(o, tr, "index", ix.Name, "declares")
			}
			for _, c := range t.desc.Checks {
				claim(o, tr, "check", c.Name, "declares")
			}
		}
		for _, r := range o.c.Renames {
			switch r.kind {
			case kindColumn:
				claim(o, r.table, "column", r.from, "renames from")
			case kindIndex:
				claim(o, r.table, "index", r.from, "renames from")
			}
		}
		for _, r := range o.c.Retired {
			switch r.kind {
			case kindColumn:
				claim(o, r.table, "column", r.name, "retires")
			case kindIndex:
				claim(o, r.table, "index", r.name, "retires")
			}
		}
	}
	return cl, out
}

// ownedBy reports whether the claim on a name, if there is one, is owner's,
// and whether there is a claim at all. A temporary index name is claimed with
// the index it is built for.
func (tc tableClaims) ownedBy(kind, name, owner string) (mine, claimed bool) {
	c, ok := tc[kind][name]
	if !ok && kind == "index" {
		c, ok = tc[kind][strings.TrimSuffix(name, temporaryIndexSuffix)]
	}
	return ok && c.owner == owner, ok
}

// view is the snapshot live as owner o compares it: each table o declares
// without the columns, indexes and checks another owner extends it with, and
// each table o extends holding only the columns, indexes and checks o names,
// with no key, foreign key or comment, since those are the table owner's. A table
// o extends that the snapshot lacks, one its owner creates in the same run,
// is an empty table, so a plan made before it exists (PlanDB on a new
// database) adds every column and index the extension declares, as Auto will
// once the table's owner created it.
func (cl claims) view(o owned, live catalog.Snapshot) catalog.Snapshot {
	if len(cl.tables) == 0 {
		return live
	}
	out := live
	out.Tables = make(map[string]catalog.Table, len(live.Tables))
	for key, lt := range live.Tables {
		out.Tables[key] = lt
	}
	for _, t := range o.tables {
		key := catalog.Key(t.desc.Schema, t.desc.Name)
		lt, ok := out.Tables[key]
		tc, extended := cl.tables[key]
		if !ok || !extended {
			continue
		}
		out.Tables[key] = keepObjects(lt, func(kind, name string) bool {
			mine, claimed := tc.ownedBy(kind, name, o.label)
			return mine || !claimed
		})
	}
	for _, x := range o.extends {
		key := catalog.Key(x.desc.Schema, x.desc.Name)
		tc := cl.tables[key]
		lt, ok := out.Tables[key]
		if !ok {
			out.Tables[key] = catalog.Table{Schema: x.desc.Schema, Name: x.desc.Name}
			continue
		}
		lt = keepObjects(lt, func(kind, name string) bool {
			mine, _ := tc.ownedBy(kind, name, o.label)
			return mine
		})
		lt.Comment, lt.PrimaryKey, lt.PrimaryKeyName, lt.SettingsUnread = "", nil, "", ""
		lt.ForeignKeys, lt.Dependents = nil, nil
		out.Tables[key] = lt
	}
	return out
}

// keepObjects is lt with only the columns, indexes and checks keep is true
// for.
func keepObjects(lt catalog.Table, keep func(kind, name string) bool) catalog.Table {
	lt.Checks = slices.DeleteFunc(slices.Clone(lt.Checks), func(c schema.Check) bool { return !keep("check", c.Name) })
	lt.NotValid = slices.DeleteFunc(slices.Clone(lt.NotValid), func(n string) bool { return !keep("check", n) })
	lt.Columns = slices.DeleteFunc(slices.Clone(lt.Columns), func(c catalog.Column) bool { return !keep("column", c.Name) })
	lt.Indexes = slices.DeleteFunc(slices.Clone(lt.Indexes), func(ix schema.Index) bool { return !keep("index", ix.Name) })
	lt.UniqueConstraints = slices.DeleteFunc(slices.Clone(lt.UniqueConstraints), func(u catalog.UniqueConstraint) bool { return !keep("index", u.Name) })
	lt.EngineIndexes = slices.DeleteFunc(slices.Clone(lt.EngineIndexes), func(ix schema.EngineIndexRef) bool { return !keep("index", ix.Name) })
	lt.InvalidIndexes = slices.DeleteFunc(slices.Clone(lt.InvalidIndexes), func(ix catalog.InvalidIndex) bool { return !keep("index", ix.Name) })
	lt.Settings = keepSettings(lt, keep)
	return lt
}

// checkExtend refuses an extension the run cannot keep apart from its
// table's owner: one that does not describe for the run's engine
// (extensionTable, refused when the contribution is described); one of a
// table no contribution of the run declares, which leaves nobody whose
// declaration the extension's columns could be told apart from (a table only
// a hand-written migration or another application made included: declare it
// in its owner's Tables first); one of a table the owner declares itself,
// whose column belongs in the table; a second extension of one table by one
// owner; an index naming a column neither the extension nor the extended
// table declares; a rename of a table the owner only extends, and a rename
// or retirement of a constraint on it (a retired table the run still
// declares is checkRetired's, a retirement of an extended table included);
// and two owners saying something about one column or index of a table
// (claimsOf).
func checkExtend(v *validation) []refusal {
	var out []refusal
	declared := map[string]owned{}
	for _, o := range v.owners {
		for _, t := range o.tables {
			declared[ddl.RefTableName(t.desc.Schema, t.desc.Name)] = o
		}
	}
	extendedColumns := map[string][]string{}
	for _, o := range v.owners {
		for _, x := range o.extends {
			ref := ddl.RefTableName(x.desc.Schema, x.desc.Name)
			extendedColumns[ref] = append(extendedColumns[ref], columnNames(&x.desc)...)
		}
	}
	for _, o := range v.owners {
		seen := map[string]bool{}
		for i, x := range o.extends {
			ref := ddl.RefTableName(x.desc.Schema, x.desc.Name)
			tp := tablePath(x.desc)
			refuse := func(reason string) { out = append(out, refusal{owner: o.label, object: tp, reason: reason}) }
			if seen[ref] {
				refuse("extended twice; one owner extends a table once, with every column and index in one TableExtension")
				continue
			}
			seen[ref] = true
			owner, ok := declared[ref]
			switch {
			case !ok:
				refuse("extended, and no contribution of the run declares the table; an extension's columns are told apart from its owner's declaration, so declare the table in its owner's Tables (a table a hand-written migration made included) and contribute that owner")
				continue
			case owner.c.Owner == o.c.Owner:
				refuse("extended by the owner that declares it; declare the columns and indexes in the table itself")
				continue
			}
			var tableCols []string
			for _, t := range owner.tables {
				if ddl.RefTableName(t.desc.Schema, t.desc.Name) == ref {
					tableCols = columnNames(&t.desc)
				}
			}
			for _, ix := range o.c.Extend[i].Indexes {
				if isNil(ix) {
					continue
				}
				for _, c := range ix.NamedColumns() {
					if c == nil || slices.Contains(tableCols, c.Name()) || slices.Contains(extendedColumns[ref], c.Name()) {
						continue
					}
					out = append(out, refusal{owner: o.label, object: tp + " index " + quote(ix.IndexName()), reason: fmt.Sprintf("names column %q, which neither %s nor an extension of the table declares", c.Name(), owner.label)})
				}
			}
		}
		extended := func(t sqlb.Table) bool {
			return slices.ContainsFunc(o.extends, func(x ownedTable) bool { return refName(t) == ddl.RefTableName(x.desc.Schema, x.desc.Name) })
		}
		for _, r := range o.c.Renames {
			switch {
			case !extended(r.table):
			case r.kind == kindTable:
				out = append(out, refusal{owner: o.label, object: renamePath(r), reason: "renames a table the owner only extends; the table's owner renames it"})
			case r.kind == kindConstraint:
				out = append(out, refusal{owner: o.label, object: renamePath(r), reason: "renames a constraint of a table the owner only extends; an extension has columns and indexes, renamed with RenameColumn and RenameIndex"})
			}
		}
		for _, r := range o.c.Retired {
			switch {
			case !extended(r.table):
			case r.kind == kindConstraint:
				out = append(out, refusal{owner: o.label, object: retirementPath(r), reason: "retires a constraint of a table the owner only extends; an extension has columns and indexes, retired with RetireColumn and RetireIndex"})
			}
		}
	}
	_, conflicts := claimsOf(v.owners)
	return append(out, conflicts...)
}

// extensionDeps is the deps ownerOrder adds for extensions: each owner
// after the owner of every table it extends.
func extensionDeps(owners []owned, byTable map[string]int, i int) []int {
	var deps []int
	for _, x := range owners[i].extends {
		if j, ok := byTable[ddl.RefTableName(x.desc.Schema, x.desc.Name)]; ok && j != i {
			deps = append(deps, j)
		}
	}
	return deps
}

// installExtensions renders every extension of contribs for a new database,
// after its tables exist: each column as its engine's ADD COLUMN and each
// index as its own CREATE INDEX, owners sorted by name, tables in the order
// each owner wrote them. The engine is the extended table's, found in
// byKey; a table no contribution creates is refused, as a foreign key to one
// is.
func installExtensions(contribs []Contribution, byKey map[string]Table) (ddl.Script, error) {
	sorted := slices.Clone(contribs)
	slices.SortStableFunc(sorted, func(a, b Contribution) int { return cmp.Compare(a.Owner, b.Owner) })
	var out ddl.Script
	for _, c := range sorted {
		for _, x := range c.Extend {
			def, ok := byKey[refName(x.Table)]
			dn, named := def.(dialectNamer)
			if !ok || !named {
				return nil, fmt.Errorf("%w: %s extends table %q, which no contribution creates with a CREATE TABLE builder", schema.ErrMissingTable, c.Owner, refName(x.Table))
			}
			d := dn.Dialect()
			engine := render.DialectName(d)
			t, err := extensionTable(engine, x)
			if err != nil {
				return nil, fmt.Errorf("migrate: %s extends %q: %w", c.Owner, refName(x.Table), err)
			}
			add, ok := columnAdders[engine]
			if !ok {
				return nil, fmt.Errorf("%w: %s extends %q on %s", errExtension, c.Owner, refName(x.Table), engine)
			}
			for _, col := range t.desc.Columns {
				s, _, err := add(t.def, col, d)
				if err != nil {
					return nil, fmt.Errorf("migrate: %s extends %q with column %q: %w", c.Owner, refName(x.Table), col.Name, err)
				}
				out = append(out, s...)
			}
			for _, ix := range x.Indexes {
				s, err := ix.BuildIndex(false)
				if err != nil {
					return nil, fmt.Errorf("migrate: %s extends %q with index %q: %w", c.Owner, refName(x.Table), ix.IndexName(), err)
				}
				out = append(out, s...)
			}
		}
	}
	return out, nil
}
