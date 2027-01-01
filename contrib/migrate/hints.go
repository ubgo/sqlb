package migrate

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
)

// An owner's rename and retirement hints are resolved once against the
// owner's own tables: each rename to the path of the declared object it
// renames, each retirement to the place its retired name is written. The
// encoder writes them there, and validation reports what does not resolve,
// so the two can never disagree about which hint is about which object.

// hints are an owner's hints, resolved against its tables.
type hints struct {
	// renamedFrom is the old names of each renamed object, by the object's
	// path, sorted and without repeats.
	renamedFrom map[string][]string
	// tablesFrom and objectsFrom are the paths each renamed table, and each
	// renamed object of a table, had under its old names, by its path now;
	// an object's old path is under its table's path now. They are what a
	// recorded state written before a rename is read through
	// (recordedState.renamed).
	tablesFrom, objectsFrom map[string][]string
	// retired is the retired names of one kind on one table, by the table's
	// path, a space and the kind's word, sorted and without repeats.
	retired map[string][]string
	// always is the paths, as a retirement's (retirementPath), of what is
	// dropped without Config.AllowDrop (Retirement.Always).
	always map[string]bool
	// retiredTables is the retired tables, sorted by schema and name,
	// without repeats.
	retiredTables []sqlb.Table
}

// ownerTables indexes an owner's described tables by their reference name,
// the form a foreign key's RefTable takes ("app.orders", or "widgets" in the
// default schema).
func ownerTables(tables []schema.Table) map[string]*schema.Table {
	byName := make(map[string]*schema.Table, len(tables))
	for i := range tables {
		// The first of two tables of one name is kept: an owner's own
		// table before an extension of it, which validation refuses.
		if k := ddl.RefTableName(tables[i].Schema, tables[i].Name); byName[k] == nil {
			byName[k] = &tables[i]
		}
	}
	return byName
}

// refName is a table's reference name, the key of ownerTables.
func refName(t sqlb.Table) string { return ddl.RefTableName(t.Schema, t.Name) }

// newHints resolves an owner's hints against its tables, failing with
// errBadHint on the first that does not resolve.
func newHints(tables []schema.Table, renames []Rename, retired []Retirement) (hints, error) {
	byName := ownerTables(tables)
	h := hints{renamedFrom: map[string][]string{}, retired: map[string][]string{}, always: map[string]bool{}, tablesFrom: map[string][]string{}, objectsFrom: map[string][]string{}}
	for _, r := range renames {
		path, problem := resolveRename(byName, r)
		if problem != "" {
			return hints{}, fmt.Errorf("%w: %s", errBadHint, problem)
		}
		h.renamedFrom[path] = append(h.renamedFrom[path], r.from)
		// The path ends in the declared name, quoted; the old path is the
		// same with the old name.
		old := strings.TrimSuffix(path, quote(r.to)) + quote(r.from)
		if r.kind == kindTable {
			h.tablesFrom[path] = append(h.tablesFrom[path], old)
		} else {
			h.objectsFrom[path] = append(h.objectsFrom[path], old)
		}
	}
	for _, r := range retired {
		key, problem := resolveRetirement(byName, r)
		if problem != "" {
			return hints{}, fmt.Errorf("%w: %s", errBadHint, problem)
		}
		if r.kind == kindTable {
			h.retiredTables = append(h.retiredTables, sqlb.Table{Schema: r.table.Schema, Name: r.table.Name})
			continue
		}
		h.retired[key] = append(h.retired[key], r.name)
		if r.always {
			h.always[retirementPath(r)] = true
		}
	}
	for k, v := range h.renamedFrom {
		slices.Sort(v)
		h.renamedFrom[k] = slices.Compact(v)
	}
	for k, v := range h.retired {
		slices.Sort(v)
		h.retired[k] = slices.Compact(v)
	}
	slices.SortFunc(h.retiredTables, func(a, b sqlb.Table) int {
		return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name))
	})
	h.retiredTables = slices.Compact(h.retiredTables)
	return h, nil
}

// resolveRename is the path of the declared object r renames, or why it has
// none: r was not made by a constructor, it lacks a name or renames an
// object to its own name, the owner does not declare the table or the object
// it names, or the owner still declares the old name, which would make the
// hint describe two objects rather than one renamed.
func resolveRename(byName map[string]*schema.Table, r Rename) (path, problem string) {
	if r.kind == 0 {
		return "", "a Rename not made by RenameTable, RenameColumn, RenameIndex or RenameConstraint"
	}
	if r.to == "" || r.from == "" {
		return "", fmt.Sprintf("the %s rename needs both the new name and the old one (new %q, old %q)", r.kind.word(), r.to, r.from)
	}
	if r.to == r.from {
		return "", fmt.Sprintf("renames %s %q to its own name", r.kind.word(), r.to)
	}
	t := byName[refName(r.table)]
	if t == nil && r.kind == kindTable {
		return "", fmt.Sprintf("renames to table %q, which the owner does not declare", refName(r.table))
	}
	if t == nil {
		return "", fmt.Sprintf("renames %s %q of table %q, which the owner does not declare", r.kind.word(), r.to, refName(r.table))
	}
	tp := tablePath(*t)
	switch r.kind {
	case kindTable:
		if byName[ddl.RefTableName(r.table.Schema, r.from)] != nil {
			return "", fmt.Sprintf("renames table %q from %q, which the owner still declares", refName(r.table), r.from)
		}
		return tp, ""
	case kindColumn:
		return objectPath(tp, "column", r.to, r.from, columnNames(t))
	case kindIndex:
		// An index the table cannot describe, one with an expression key,
		// is planned under its own word, so its hint is found there.
		names := append(indexNames(t), engineIndexNames(t)...)
		path, problem := objectPath(tp, "index", r.to, r.from, names)
		if problem == "" && slices.Contains(engineIndexNames(t), r.to) {
			path = tp + " engine_index " + quote(r.to)
		}
		return path, problem
	}
	// A constraint is found by name among the kinds a constraint is
	// described as: a foreign key, a check, or a unique index.
	for _, k := range constraintKinds(t) {
		if slices.Contains(k.names, r.from) {
			return "", fmt.Sprintf("renames constraint %q from %q, which %s still declares", r.to, r.from, tp)
		}
	}
	for _, k := range constraintKinds(t) {
		if slices.Contains(k.names, r.to) {
			return tp + " " + k.word + " " + quote(r.to), ""
		}
	}
	return "", fmt.Sprintf("renames constraint %q, which %s does not declare as a check, foreign key or unique constraint", r.to, tp)
}

// objectPath is the path of the object named to among names on the table at
// tp, or why there is none: to is not declared, or from still is.
func objectPath(tp, word, to, from string, names []string) (path, problem string) {
	if slices.Contains(names, from) {
		return "", fmt.Sprintf("renames %s %q from %q, which %s still declares", word, to, from, tp)
	}
	if !slices.Contains(names, to) {
		return "", fmt.Sprintf("renames %s %q, which %s does not declare", word, to, tp)
	}
	return tp + " " + word + " " + quote(to), ""
}

// resolveRetirement is where r's retired name is written, the table's path, a
// space and the kind's word, or why it has no place: r was not made by a
// constructor, names nothing, is concurrent and not an index's or Always and
// holds data, or, for
// anything but a table, the owner does not declare its table or still
// declares the object. A retired table that is still declared is the encoder's two tables of one name, and one another
// owner declares is validation's to find; for a table the key is empty.
func resolveRetirement(byName map[string]*schema.Table, r Retirement) (key, problem string) {
	if r.kind == 0 {
		return "", "a Retirement not made by RetireTable, RetireColumn, RetireIndex or RetireConstraint"
	}
	if r.name == "" || r.table.Name == "" {
		return "", fmt.Sprintf("the %s retirement names no %s", r.kind.word(), r.kind.word())
	}
	if r.concurrently && r.kind != kindIndex {
		return "", fmt.Sprintf("retires %s %q concurrently, which only an index's drop can be", r.kind.word(), r.name)
	}
	if r.always && !r.holdsNoData() {
		return "", fmt.Sprintf("retires %s %q with Always, which only an index or a constraint can be: a %s is dropped with its data, which Config.AllowDrop allows", r.kind.word(), r.name, r.kind.word())
	}
	if r.kind == kindTable {
		return "", ""
	}
	t := byName[refName(r.table)]
	if t == nil {
		return "", fmt.Sprintf("retires %s %q of table %q, which the owner does not declare", r.kind.word(), r.name, refName(r.table))
	}
	tp := tablePath(*t)
	var declared []string
	switch r.kind {
	case kindColumn:
		declared = columnNames(t)
	case kindIndex:
		declared = append(indexNames(t), engineIndexNames(t)...)
	case kindConstraint:
		for _, k := range constraintKinds(t) {
			declared = append(declared, k.names...)
		}
	}
	if slices.Contains(declared, r.name) {
		return "", fmt.Sprintf("retires %s %q, which %s still declares", r.kind.word(), r.name, tp)
	}
	return tp + " " + r.kind.word(), ""
}

// holdsNoData reports whether dropping what r retires loses no data, which is
// what Always may allow.
func (r Retirement) holdsNoData() bool { return r.kind == kindIndex || r.kind == kindConstraint }

// columnNames is the names of a table's columns.
func columnNames(t *schema.Table) []string {
	out := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		out[i] = c.Name
	}
	return out
}

// indexNames is the names of a table's named indexes, unique ones included.
func indexNames(t *schema.Table) []string {
	var out []string
	for _, ix := range t.Indexes {
		if ix.Name != "" {
			out = append(out, ix.Name)
		}
	}
	return out
}

// engineIndexNames is the names of the indexes a table names but cannot
// describe in full.
func engineIndexNames(t *schema.Table) []string {
	out := make([]string, len(t.EngineIndexes))
	for i, ix := range t.EngineIndexes {
		out[i] = ix.Name
	}
	return out
}

// constraintKind is the named objects of one kind a constraint is described
// as, with the kind's word in the encoding.
type constraintKind struct {
	word  string
	names []string
}

// constraintKinds is a table's named constraints, by the kind each is
// described as: unique indexes, foreign keys and checks, in the order the
// encoding writes the kinds.
func constraintKinds(t *schema.Table) []constraintKind {
	var unique, fks, checks []string
	for _, ix := range t.Indexes {
		if ix.Unique && ix.Name != "" {
			unique = append(unique, ix.Name)
		}
	}
	for _, fk := range t.ForeignKeys {
		if fk.Name != "" {
			fks = append(fks, fk.Name)
		}
	}
	for _, c := range t.Checks {
		checks = append(checks, c.Name)
	}
	return []constraintKind{{"index", unique}, {"foreign_key", fks}, {"check", checks}}
}
