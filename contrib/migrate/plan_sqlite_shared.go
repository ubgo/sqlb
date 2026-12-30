package migrate

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A SQLite rebuild of a table that more than one owner declares, a table and
// the columns and indexes other owners add to it (Contribution.Extend), makes
// the table from every owner's declaration of it, not from the rebuilding
// owner's alone: each owner's view of the table holds only its own objects
// (claims.view), so a rebuild from one view would create the table without
// the others' columns and drop them with their values, which the runner's
// check of the columns refuses (ErrRebuildLoses) on every start. Both
// directions arise: the table's owner changing a default of its own column,
// and an extension changing one of its columns, each a rebuild on SQLite.
//
// The rebuild is the table owner's CREATE TABLE, its keys, checks and
// indexes, with every extension's columns after its own, in the run's order,
// and the rebuilding owner's own checks and indexes. Another owner's column is carried
// as its owner declares it when the database has it as declared. One the
// database lacks is left out, for its owner to add later in the run, and one
// the database has otherwise is refused: carrying its declaration would make
// that owner's change under this owner's row, without its data checks, and
// carrying the live column would need a definition no owner wrote; each
// owner's change runs once the other's has, in a later start. Another owner's
// indexes are not declared by the rebuild: the runner keeps every index the
// declaration does not carry, saved from sqlite_master and created again.
// Another owner's checks are part of the table and nobody else makes them
// again, so the rebuild carries each as the live table has it, and so it does
// a column under the name another owner is about to rename it from
// (plan_sqlite_carry.go); a check that owner changed is still its own change.

// sharedTable is a table several owners of a SQLite run declare, the table's
// owner and the owners extending it, as one owner's rebuild of it needs it.
type sharedTable struct {
	// live is the whole live table, every owner's columns and indexes, as
	// the catalogue read it before the owner's view cut it.
	live catalog.Table
	// owner is the table's owner, table its declaration of it, with
	// tableFound false when no owner of the run declares the table.
	owner      string
	table      ownedTable
	tableFound bool
	// extensions is every extension of the table, in the run's order.
	extensions []sharedPart
	// carried is what a rebuild of the table under this owner carries
	// though the declaration it writes lacks it (carryLive): every column
	// and check an owner retired, and of the other owners, the columns they
	// rename from, which they rename later in the run, and the checks their
	// extensions declare.
	carried carriedNames
	// declaredChecks is the checks the other owners' extensions declare.
	declaredChecks []string
}

// sharedPart is one owner's extension of a shared table.
type sharedPart struct {
	owner string
	ext   ownedTable
}

// sharedTables is, for a SQLite run, every table o declares or extends that
// another owner of owners also declares or extends, by catalogue key, with
// its whole live table from live, the snapshot before o's view cut it; nil
// on another engine or when o shares no table.
func sharedTables(engine string, owners []owned, o owned, live catalog.Snapshot) map[string]sharedTable {
	if engine != render.DialectSQLite {
		return nil
	}
	keys := map[string]bool{}
	for _, t := range o.extends {
		keys[catalog.Key(t.desc.Schema, t.desc.Name)] = true
	}
	for _, other := range owners {
		for _, x := range other.extends {
			if other.label == o.label {
				continue
			}
			key := catalog.Key(x.desc.Schema, x.desc.Name)
			if slices.ContainsFunc(o.tables, func(t ownedTable) bool { return catalog.Key(t.desc.Schema, t.desc.Name) == key }) {
				keys[key] = true
			}
		}
	}
	out := map[string]sharedTable{}
	for key := range keys {
		lt, ok := live.Tables[key]
		if !ok {
			continue
		}
		st := sharedTable{live: lt}
		for _, other := range owners {
			for _, t := range other.tables {
				if catalog.Key(t.desc.Schema, t.desc.Name) == key {
					st.owner, st.table, st.tableFound = other.label, t, true
				}
			}
			for _, x := range other.extends {
				if catalog.Key(x.desc.Schema, x.desc.Name) != key {
					continue
				}
				st.extensions = append(st.extensions, sharedPart{owner: other.label, ext: x})
				if other.label == o.label {
					continue
				}
				for _, c := range x.desc.Checks {
					st.declaredChecks = append(st.declaredChecks, c.Name)
				}
			}
			st.carried = st.carried.and(other.retiredNames(key))
			for _, r := range other.c.Renames {
				if other.label != o.label && r.kind == kindColumn && catalog.Key(r.table.Schema, r.table.Name) == key {
					st.carried.columns = append(st.carried.columns, r.from)
				}
			}
		}
		st.carried.checks = append(st.carried.checks, st.declaredChecks...)
		out[key] = st
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// sharedRebuild is the rebuild of the shared table st, which the owner named
// label declares or extends, on dialect d, from every owner's declaration of
// it, as the top of this file says: the CREATE TABLE builder, its
// description, the live table to rebuild from, and the differences of other
// owners' columns it makes too; or a refusal naming what keeps it from
// carrying another owner's objects.
func sharedRebuild(st sharedTable, label string, d render.Dialect) (*ddl.CreateTableReady[sqliteddl.Dialect], schema.Table, catalog.Table, []rebuildDifference, string) {
	if !st.tableFound {
		return nil, schema.Table{}, catalog.Table{}, nil, "no owner of the run declares the table, so nothing declares the whole table a rebuild writes"
	}
	ct, ok := st.table.def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	if !ok {
		return nil, schema.Table{}, catalog.Table{}, nil, fmt.Sprintf("the table's owner %s declares it as a %T, and a rebuild needs sqlite.CreateTable's builder", st.owner, st.table.def)
	}
	live := map[string]catalog.Column{}
	for _, lc := range st.live.Columns {
		live[lc.Name] = lc
	}
	desc := st.table.desc
	desc.Columns = slices.Clone(desc.Columns)
	var refusals []string
	if st.owner != label {
		for _, c := range st.table.desc.Columns {
			if what := carriedDifference(st.table.desc, c, live); what != "" {
				refusals = append(refusals, fmt.Sprintf("%s's column %s %s, and the table's owner changes its own columns", st.owner, quote(c.Name), what))
			}
		}
	}
	var extra []rebuildDifference
	for _, part := range st.extensions {
		own := part.owner == label
		specs := extensionSpecs(part.ext)
		for i, c := range part.ext.desc.Columns {
			if !own {
				lc, ok := live[c.Name]
				if !ok {
					continue
				}
				diffs, why := carriedChange(st.table.desc, part.owner, c, lc, d)
				if why != "" {
					refusals = append(refusals, why)
				}
				extra = append(extra, diffs...)
			}
			if i < len(specs) {
				ct = ct.Column(specs[i])
			}
			desc.Columns = append(desc.Columns, c)
		}
		if own {
			if def, ok := part.ext.def.(*ddl.CreateTableReady[sqliteddl.Dialect]); ok {
				ct = ct.Clause(def.TableClauses()...).Index(def.CarriedIndexes()...)
				desc.Checks = slices.Concat(desc.Checks, part.ext.desc.Checks)
			}
		}
	}
	if len(refusals) > 0 {
		return nil, schema.Table{}, catalog.Table{}, nil, "the rebuild writes every owner's declaration of the table, and would change what another owner left as it is: " + strings.Join(refusals, "; ")
	}
	return ct, desc, st.live, extra, ""
}

// extensionSpecs is the column specs an extension's CREATE TABLE builder
// holds, in the order of its description's columns.
func extensionSpecs(x ownedTable) []ddl.ColumnSpec {
	def, ok := x.def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	if !ok {
		return nil
	}
	return def.ColumnSpecs()
}

// carriedDifference is how column c, as table declares it, differs from the
// live column of its name, empty when it does not: missing, or its type,
// nullability, default or generated expression.
func carriedDifference(table schema.Table, c schema.Column, live map[string]catalog.Column) string {
	lc, ok := live[c.Name]
	if !ok {
		return "is not in the database"
	}
	var what []string
	if catalog.CompareType(render.DialectSQLite, c, lc) != catalog.TypeSame {
		what = append(what, fmt.Sprintf("type: live %s, declared %s", liveType(lc), declaredType(render.DialectSQLite, c)))
	}
	if declaredNullable(render.DialectSQLite, table, c) != lc.Nullable {
		what = append(what, "nullability")
	}
	if catalog.CompareDefault(c, lc.Default) == catalog.DefaultsDiffer {
		what = append(what, "default")
	}
	if g, kind, stored := generatedDifference(c.Generated, lc.Generated); kind || stored || !sameGeneratedText(c.Generated.Expr, lc.Generated.Expr) {
		what = append(what, "generated: "+g)
	}
	if len(what) == 0 {
		return ""
	}
	return "differs from its declaration (" + strings.Join(what, ", ") + ")"
}

// carriedChange is what carrying column c of another owner, owner, which
// the database has as lc, into a rebuild of table on dialect d changes: its default and
// its nullability are brought to its declaration with the data check and the
// effect its own change would have, each a difference of the rebuild under
// the column's path naming the owner, so the owner, planned after, finds the
// column as it declares it. A type change is refused: it is made only under
// Config.AllowTypeChange with its own checks, by the owner's own rebuild.
func carriedChange(table schema.Table, owner string, c schema.Column, lc catalog.Column, d render.Dialect) ([]rebuildDifference, string) {
	cp := tablePath(table) + " column " + quote(c.Name)
	if catalog.CompareType(render.DialectSQLite, c, lc) != catalog.TypeSame {
		return nil, fmt.Sprintf("%s's column %s changes its type (live %s, declared %s), which its own rebuild makes", owner, quote(c.Name), liveType(lc), declaredType(render.DialectSQLite, c))
	}
	var out []rebuildDifference
	if nullable := declaredNullable(render.DialectSQLite, table, c); nullable != lc.Nullable {
		nd := rebuildDifference{kind: ChangeDropNotNull, path: cp, what: owner + "'s column, carried: nullability: live NOT NULL, declared NULL", effect: EffectAdditive}
		if !nullable {
			n := notNull{t: table, column: c.Name, check: notNullCheckName(table.Name, c.Name), d: d}
			nd = rebuildDifference{kind: ChangeSetNotNull, path: cp, what: owner + "'s column, carried: nullability: live NULL, declared NOT NULL", effect: EffectBreaking, check: n.nullsCheck()}
		}
		out = append(out, nd)
	}
	if catalog.CompareDefault(c, lc.Default) == catalog.DefaultsDiffer {
		k := ChangeSetDefault
		if !catalog.HasDefault(c.Default) {
			k = ChangeDropDefault
		}
		live := "none"
		if lc.Default != nil {
			live = defaultText(*lc.Default)
		}
		out = append(out, rebuildDifference{kind: k, path: cp, what: fmt.Sprintf("%s's column, carried: default: live %s, declared %s", owner, live, defaultText(c.Default)), effect: EffectAdditive})
	}
	return out, ""
}
