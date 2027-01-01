package migrate

import (
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The folded tables are what the files leave in the database, held once per
// table and not once per owner: a column, an index or a constraint is one
// object with one owner, whoever declares, renames, retires or drops it. A
// state op replaces what its owner declares and leaves the rest where it is,
// a rename moves the object, a drop takes it away. Held per owner, an object
// two owners speak of, a column the table's owner retires that an extension
// no longer in the run had added, was dropped for one of them and stayed for
// the other, so the next file dropped it again; and one an owner gave to an
// extension was gone from the first before the second said it had it, so the
// next file added a column that is there.

// foldedDoubt is how sure the fold is that an object no owner declares any
// more is still in the database.
type foldedDoubt uint8

const (
	// doubtNone is an object that is there: declared, or retired and not
	// yet dropped.
	doubtNone foldedDoubt = iota
	// doubtUndeclared is one its owner stopped declaring without retiring
	// it. No file dropped it, but a statement or a step may have, which the
	// fold does not read; it counts as there when a contribution of the run
	// says anything about it, and otherwise is left out, as nothing would
	// be planned for it.
	doubtUndeclared
	// doubtMigrated is one that went from its owner's definitions with a
	// hand-written migration, whose effect is taken to be those definitions
	// (V4): it counts as there only when another owner declares it now.
	doubtMigrated
)

// foldedObject is one column, index, foreign key or check of a folded
// table.
type foldedObject struct {
	// one is the table's name and schema with the one object.
	one schema.Table
	// owner declares it; empty once nobody does, was being the last that
	// did.
	owner, was string
	doubt      foldedDoubt
	// left marks an object its owner's new state is being compared with.
	left bool
}

// foldedTable is one table the files leave, with every object of it.
type foldedTable struct {
	// base is the table without its objects: its name, schema, key and
	// options.
	base       schema.Table
	owner, was string
	doubt      foldedDoubt
	left       bool
	objects    []foldedObject
}

// foldedClaim is what one contribution of the run says of a path.
type foldedClaim struct {
	owner string
	// declares is true for a declared object, false for one retired or
	// renamed from.
	declares bool
}

// foldedClaims is every path the contributions of a run say anything about.
type foldedClaims map[string][]foldedClaim

// foldedClaimsOf is owners' claims.
func foldedClaimsOf(owners []owned) foldedClaims {
	out := foldedClaims{}
	for _, o := range owners {
		claim := func(path string, declares bool) {
			out[path] = append(out[path], foldedClaim{owner: o.c.Owner, declares: declares})
		}
		for _, t := range o.tables {
			claim(tablePath(t.desc), true)
		}
		for _, t := range slices.Concat(o.tables, o.extends) {
			for _, one := range splitObjects(t.desc) {
				for _, p := range objectPaths(one) {
					claim(p, true)
				}
			}
		}
		for _, r := range o.c.Renames {
			tp := tablePath(schema.Table{Schema: r.table.Schema, Name: r.table.Name})
			if r.kind == kindTable {
				tp = tablePath(schema.Table{Schema: r.table.Schema, Name: r.from})
				claim(tp, false)
				continue
			}
			claim(tp+" "+r.kind.word()+" "+quote(r.from), false)
		}
		for _, r := range o.c.Retired {
			claim(retirementPath(r), false)
		}
	}
	return out
}

// there reports whether an object at one of paths, last declared by was, is
// taken to be in the database under doubt.
func (c foldedClaims) there(paths []string, was string, doubt foldedDoubt) bool {
	if doubt == doubtNone {
		return true
	}
	return slices.ContainsFunc(paths, func(p string) bool {
		return slices.ContainsFunc(c[p], func(fc foldedClaim) bool {
			return doubt == doubtUndeclared || fc.declares && fc.owner != was
		})
	})
}

// splitObjects is each object of t alone, in a table of t's name and schema:
// its columns, indexes, engine indexes, foreign keys and checks.
func splitObjects(t schema.Table) []schema.Table {
	var out []schema.Table
	one := func() *schema.Table {
		out = append(out, schema.Table{Schema: t.Schema, Name: t.Name})
		return &out[len(out)-1]
	}
	for _, c := range t.Columns {
		one().Columns = []schema.Column{c}
	}
	for _, ix := range t.Indexes {
		one().Indexes = []schema.Index{ix}
	}
	for _, ix := range t.EngineIndexes {
		one().EngineIndexes = []schema.EngineIndexRef{ix}
	}
	for _, fk := range t.ForeignKeys {
		one().ForeignKeys = []schema.ForeignKey{fk}
	}
	for _, c := range t.Checks {
		one().Checks = []schema.Check{c}
	}
	return out
}

// objectPaths is every path the one object of one is named by: under its own
// kind, as a plan names it, and as a retirement does, where an index is an
// index of either list and a UNIQUE constraint, a foreign key and a check
// are constraints.
func objectPaths(one schema.Table) []string {
	tp := tablePath(one)
	switch {
	case len(one.Columns) > 0:
		return []string{tp + " column " + quote(one.Columns[0].Name)}
	case len(one.Indexes) > 0 && one.Indexes[0].Name == "":
		return []string{keyPath(tp, one.Indexes[0].Columns)}
	case len(one.Indexes) > 0:
		n := quote(one.Indexes[0].Name)
		return []string{tp + " index " + n, tp + " constraint " + n}
	case len(one.EngineIndexes) > 0:
		n := quote(one.EngineIndexes[0].Name)
		return []string{tp + " engine_index " + n, tp + " index " + n}
	case len(one.ForeignKeys) > 0:
		n := quote(one.ForeignKeys[0].Name)
		return []string{tp + " foreign_key " + n, tp + " constraint " + n}
	case len(one.Checks) > 0:
		n := quote(one.Checks[0].Name)
		return []string{tp + " check " + n, tp + " constraint " + n}
	}
	return nil
}

// sameObject reports whether a and b, one object each of one table, are the
// same object: of one kind, plain and engine indexes being one, and one
// name. An unnamed key, which only MySQL has, is the key on its columns,
// under the name MySQL gives it when it no longer is unnamed.
func sameObject(a, b schema.Table) bool {
	name := func(t schema.Table) (string, bool) {
		switch {
		case len(t.Indexes) > 0:
			return t.Indexes[0].Name, true
		case len(t.EngineIndexes) > 0:
			return t.EngineIndexes[0].Name, true
		}
		return "", false
	}
	an, aIndex := name(a)
	bn, bIndex := name(b)
	switch {
	case aIndex || bIndex:
		if !aIndex || !bIndex {
			return false
		}
		if an != "" && bn != "" {
			return an == bn
		}
		if len(a.Indexes) == 0 || len(b.Indexes) == 0 {
			return false
		}
		x, y := a.Indexes[0], b.Indexes[0]
		given := an + bn
		return x.Unique == y.Unique && slices.Equal(x.Columns, y.Columns) && (given == "" || len(x.Columns) > 0 && isMySQLKeyName(given, x.Columns[0]))
	case len(a.Columns) > 0:
		return len(b.Columns) > 0 && a.Columns[0].Name == b.Columns[0].Name
	case len(a.ForeignKeys) > 0:
		return len(b.ForeignKeys) > 0 && a.ForeignKeys[0].Name == b.ForeignKeys[0].Name
	case len(a.Checks) > 0:
		return len(b.Checks) > 0 && a.Checks[0].Name == b.Checks[0].Name
	}
	return false
}

// usesColumn reports whether the one object of one, not a column itself,
// is on the column named name or names it in its text.
func usesColumn(one schema.Table, name string) bool {
	switch {
	case len(one.Indexes) > 0:
		ix := one.Indexes[0]
		return slices.Contains(ix.Columns, name) || slices.Contains(ix.Include, name) || checkNames(ix.Where, name)
	case len(one.ForeignKeys) > 0:
		return slices.Contains(one.ForeignKeys[0].Columns, name)
	case len(one.Checks) > 0:
		return checkNames(one.Checks[0].Expr, name)
	}
	return false
}

// stateHints is what an encoding says beside its definitions: every path it
// retires, and every path an object it declares had under an earlier name.
type stateHints struct {
	retired, renamedFrom map[string]bool
}

// hintsOf reads the hints of an encoding.
func hintsOf(text string) (stateHints, error) {
	h := stateHints{retired: map[string]bool{}, renamedFrom: map[string]bool{}}
	for _, line := range strings.Split(text, "\n") {
		if p, ok := strings.CutSuffix(line, " retired true"); ok {
			h.retired[p] = true
			continue
		}
		if !strings.Contains(line, " renamed_from [") {
			continue
		}
		segs, field, value, err := segments(line)
		if err != nil {
			return stateHints{}, err
		}
		if field != "renamed_from" {
			continue
		}
		olds, err := decodeList(value)
		if err != nil {
			return stateHints{}, err
		}
		path := strings.TrimSuffix(line, " renamed_from "+value)
		stem := strings.TrimSuffix(path, segs[len(segs)-1].raw)
		for _, old := range olds {
			h.renamedFrom[stem+quote(old)] = true
		}
	}
	return h, nil
}

// settle records that owner's definitions are now next: what they declare is
// as they declare it and theirs, whoever had it, and what they declared and
// no longer do is left with nobody: gone when next holds it under a new name,
// there when it is retired or on a retired column, which it stands or goes
// with, and in the given doubt otherwise.
func (f *foldedSource) settle(owner string, next ownedState, h stateHints, doubt foldedDoubt) {
	for key, ft := range f.tables {
		ft.left = ft.owner == owner
		ft.objects = slices.Clone(ft.objects)
		for i := range ft.objects {
			ft.objects[i].left = ft.objects[i].owner == owner
		}
		f.tables[key] = ft
	}
	for _, t := range next.tables {
		key := f.key(t.Schema, t.Name)
		now := foldedTable{base: t, owner: owner}
		now.base.Columns, now.base.Indexes, now.base.EngineIndexes, now.base.ForeignKeys, now.base.Checks = nil, nil, nil, nil, nil
		for _, one := range splitObjects(t) {
			now.objects = append(now.objects, foldedObject{one: f.withFacts(one), owner: owner})
		}
		declared := len(now.objects)
		for _, o := range f.tables[key].objects {
			if !slices.ContainsFunc(now.objects[:declared], func(d foldedObject) bool { return sameObject(d.one, o.one) }) {
				now.objects = append(now.objects, o)
			}
		}
		f.tables[key] = now
	}
	for _, t := range next.extends {
		key := f.key(t.Schema, t.Name)
		ft, ok := f.tables[key]
		if !ok {
			continue
		}
		for _, one := range splitObjects(t) {
			o := foldedObject{one: f.withFacts(one), owner: owner}
			if i := slices.IndexFunc(ft.objects, func(have foldedObject) bool { return sameObject(have.one, one) }); i >= 0 {
				ft.objects[i] = o
				continue
			}
			ft.objects = append(ft.objects, o)
		}
		f.tables[key] = ft
	}
	for _, key := range sortedKeys(f.tables) {
		if ft, there := f.leave(f.tables[key], h, doubt); there {
			f.tables[key] = ft
		} else {
			delete(f.tables, key)
		}
	}
}

// leave is ft with what its owner left, itself or an object, belonging to
// nobody, as settle says, and whether the table is still there.
func (f *foldedSource) leave(ft foldedTable, h stateHints, doubt foldedDoubt) (foldedTable, bool) {
	judge := func(paths []string) (foldedDoubt, bool) {
		switch {
		case slices.ContainsFunc(paths, func(p string) bool { return h.renamedFrom[p] }):
			return doubtNone, false
		case slices.ContainsFunc(paths, func(p string) bool { return h.retired[p] }):
			return doubtNone, true
		}
		return doubt, true
	}
	if ft.left {
		d, there := judge([]string{tablePath(ft.base)})
		if !there {
			return ft, false
		}
		ft.owner, ft.was, ft.doubt, ft.left = "", ft.owner, d, false
	}
	named := namedIndexes(f.engine, ft.whole(func(foldedObject) bool { return true }))
	at := 0
	var kept []foldedObject
	for _, o := range ft.objects {
		if len(o.one.Indexes) > 0 {
			if o.left {
				// A key left with nobody is known by the name the engine
				// gave it, which is what a retirement of it says.
				o.one.Indexes = []schema.Index{named[at]}
			}
			at++
		}
		if o.left {
			d, there := judge(objectPaths(o.one))
			if !there {
				continue
			}
			o.owner, o.was, o.doubt = "", o.owner, d
		}
		kept = append(kept, o)
	}
	for i, o := range kept {
		if !o.left || o.doubt == doubtNone {
			kept[i].left = false
			continue
		}
		kept[i].left = false
		if slices.ContainsFunc(kept, func(c foldedObject) bool {
			return c.owner == "" && c.doubt == doubtNone && len(c.one.Columns) > 0 && usesColumn(o.one, c.one.Columns[0].Name)
		}) {
			kept[i].doubt = doubtNone
		}
	}
	ft.objects = kept
	return ft, true
}

// whole is the table with every object there says it has, as a description.
func (ft foldedTable) whole(there func(foldedObject) bool) schema.Table {
	t := ft.base
	for _, o := range ft.objects {
		if !there(o) {
			continue
		}
		t.Columns = append(t.Columns, o.one.Columns...)
		t.Indexes = append(t.Indexes, o.one.Indexes...)
		t.EngineIndexes = append(t.EngineIndexes, o.one.EngineIndexes...)
		t.ForeignKeys = append(t.ForeignKeys, o.one.ForeignKeys...)
		t.Checks = append(t.Checks, o.one.Checks...)
	}
	return t
}

// renameKinds are the change kinds that rename an object by a statement of
// its own. A SQLite rebuild that renames a check is of the rebuild's kind,
// and the owner's next state says the name it had.
var renameKinds = map[ChangeKind]bool{ChangeRenameTable: true, ChangeRenameColumn: true, ChangeRenameIndex: true, ChangeRenameConstraint: true}

// renamedFromOf is the old name a rename's operation says it had, from its
// detail (planner.renameChange), and whether it says one.
func renamedFromOf(op Op) (string, bool) {
	rest, ok := strings.CutPrefix(op.Detail, op.Kind.String()+" from ")
	if !ok {
		return "", false
	}
	q, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return "", false
	}
	from, err := strconv.Unquote(q)
	return from, err == nil
}

// objectAt is the table and the object a path names: the schema, the table's
// name, and the kind word and name of the object, empty for the table itself.
func objectAt(path string) (sch, table, word, name string, ok bool) {
	segs, _, _, err := segments(path + " at path")
	if err != nil {
		return "", "", "", "", false
	}
	if segs[0].kind == "schema" {
		sch, segs = segs[0].name, segs[1:]
	}
	if len(segs) == 0 || segs[0].kind != "table" {
		return "", "", "", "", false
	}
	table = segs[0].name
	if len(segs) > 1 {
		word, name = segs[1].kind, segs[1].name
	}
	return sch, table, word, name, true
}

// rename moves what op, a rename, renames to its new name, everywhere the
// folded tables name it: whoever's object it is, and in every other owner's
// index, check or foreign key that names it, as the engine renames it there.
// A detail that says no old name leaves the tables as they are, and the
// owner's next state says what it had.
func (f *foldedSource) rename(op Op) {
	from, said := renamedFromOf(op)
	sch, table, word, to, ok := objectAt(op.Object)
	if !said || !ok {
		return
	}
	key := f.key(sch, table)
	if word == "" {
		oldKey := f.key(sch, from)
		ft, ok := f.tables[oldKey]
		if !ok {
			return
		}
		delete(f.tables, oldKey)
		ft.base.Name = table
		ft.objects = slices.Clone(ft.objects)
		for i := range ft.objects {
			ft.objects[i].one.Name = table
		}
		f.tables[key] = ft
		f.eachReference(oldKey, func(fk *schema.ForeignKey) {
			fk.RefTable = strings.TrimSuffix(fk.RefTable, from) + table
		})
		return
	}
	ft, ok := f.tables[key]
	if !ok {
		return
	}
	ft.objects = slices.Clone(ft.objects)
	if word == "column" {
		quoted := `"` + strings.ReplaceAll(to, `"`, `""`) + `"`
		if f.engine == render.DialectMySQL {
			quoted = "`" + strings.ReplaceAll(to, "`", "``") + "`"
		}
		ft.base.PrimaryKey = slices.Clone(ft.base.PrimaryKey)
		renamed(ft.base.PrimaryKey, from, to)
		for i := range ft.objects {
			ft.objects[i].one = columnRenamedIn(ft.objects[i].one, from, to, quoted)
		}
		f.tables[key] = ft
		f.eachReference(key, func(fk *schema.ForeignKey) { renamed(fk.RefColumns, from, to) })
		return
	}
	for i, o := range ft.objects {
		old := tablePath(ft.base) + " " + word + " " + quote(from)
		if !slices.Contains(objectPaths(o.one), old) {
			continue
		}
		one := o.one
		switch {
		case len(one.Indexes) > 0:
			one.Indexes = slices.Clone(one.Indexes)
			one.Indexes[0].Name = to
		case len(one.EngineIndexes) > 0:
			one.EngineIndexes = []schema.EngineIndexRef{{Name: to}}
		case len(one.ForeignKeys) > 0:
			one.ForeignKeys = slices.Clone(one.ForeignKeys)
			one.ForeignKeys[0].Name = to
		case len(one.Checks) > 0:
			one.Checks = slices.Clone(one.Checks)
			one.Checks[0].Name = to
		}
		ft.objects[i].one = one
	}
	f.tables[key] = ft
}

// eachReference calls fn with every foreign key that references the table
// with key key, a copy of its own the call may change.
func (f *foldedSource) eachReference(key string, fn func(*schema.ForeignKey)) {
	for k, ft := range f.tables {
		ft.objects = slices.Clone(ft.objects)
		for i, o := range ft.objects {
			if len(o.one.ForeignKeys) == 0 {
				continue
			}
			fk := o.one.ForeignKeys[0]
			sch, name, ok := strings.Cut(fk.RefTable, ".")
			if !ok {
				sch, name = "", fk.RefTable
			}
			if f.key(sch, name) != key {
				continue
			}
			fk.RefColumns = slices.Clone(fk.RefColumns)
			fn(&fk)
			ft.objects[i].one.ForeignKeys = []schema.ForeignKey{fk}
		}
		f.tables[k] = ft
	}
}

// columnRenamedIn is the one object of one with column from named to, quoted
// in a text as quoted.
func columnRenamedIn(one schema.Table, from, to, quoted string) schema.Table {
	switch {
	case len(one.Columns) > 0:
		c := one.Columns[0]
		if c.Name == from {
			c.Name = to
		}
		c.Generated.Expr = renameInCheck(c.Generated.Expr, from, quoted)
		one.Columns = []schema.Column{c}
	case len(one.Indexes) > 0:
		ix := one.Indexes[0]
		ix.Columns = slices.Clone(ix.Columns)
		renamed(ix.Columns, from, to)
		ix.Include = slices.Clone(ix.Include)
		renamed(ix.Include, from, to)
		ix.Where = renameInCheck(ix.Where, from, quoted)
		one.Indexes = []schema.Index{ix}
	case len(one.ForeignKeys) > 0:
		fk := one.ForeignKeys[0]
		fk.Columns = slices.Clone(fk.Columns)
		renamed(fk.Columns, from, to)
		one.ForeignKeys = []schema.ForeignKey{fk}
	case len(one.Checks) > 0:
		c := one.Checks[0]
		c.Expr = renameInCheck(c.Expr, from, quoted)
		one.Checks = []schema.Check{c}
	}
	return one
}

// drop takes away the retired object at path, whoever
// declared it last: a table with all of it, and with a column every index,
// foreign key and check on it, but for a MySQL index, which keeps its other
// columns.
func (f *foldedSource) drop(path string) {
	sch, table, word, name, ok := objectAt(path)
	if !ok {
		return
	}
	key := f.key(sch, table)
	if word == "" {
		delete(f.tables, key)
		return
	}
	ft, ok := f.tables[key]
	if !ok {
		return
	}
	var kept []foldedObject
	for _, o := range ft.objects {
		if slices.Contains(objectPaths(o.one), path) {
			continue
		}
		if word == "column" && usesColumn(o.one, name) {
			if f.engine != render.DialectMySQL || len(o.one.Indexes) == 0 || len(o.one.Indexes[0].Columns) < 2 {
				continue
			}
			ix := o.one.Indexes[0]
			ix.Columns = slices.DeleteFunc(slices.Clone(ix.Columns), func(c string) bool { return c == name })
			o.one.Indexes = []schema.Index{ix}
		}
		kept = append(kept, o)
	}
	ft.objects = kept
	f.tables[key] = ft
}

// relax records what a change of owner leaves of the columns it retired,
// retired being their paths (plan_retired.go): a drop not null of one makes
// it nullable, and a SQLite rebuild of its table carries every retired
// column it keeps, made nullable when it refuses an insert that leaves it
// out (carryLive), so after either the folded column is nullable, as the
// database's is, and the plan does not make the change again.
func (f *foldedSource) relax(op Op, retired map[string]bool) {
	for key, ft := range f.tables {
		ft.objects = slices.Clone(ft.objects)
		for i, o := range ft.objects {
			if o.owner != "" || len(o.one.Columns) == 0 || !foldedRefusesOmission(o.one.Columns[0]) {
				continue
			}
			path := objectPaths(o.one)[0]
			c := o.one.Columns[0]
			if path != op.Object && (op.Rebuild == nil || op.Rebuild.Table != ft.base.Name || slices.Contains(op.Rebuild.Loses, c.Name)) || !retired[path] {
				continue
			}
			c.Nullable = true
			ft.objects[i].one.Columns = []schema.Column{c}
		}
		f.tables[key] = ft
	}
}

// foldedRefusesOmission is needsRelaxing for a column folded from files.
func foldedRefusesOmission(c schema.Column) bool {
	return refusesOmission(c.Nullable, c.Default != "", c.Identity, c.Generated)
}

// catalogue is every folded table there is, described as the engine's
// catalogue reads it, with the dependents of every table. An object no owner
// declares is in it as foldedDoubt says, and with a table no owner declares
// every object of it.
func (f *foldedSource) catalogue() map[string]catalog.Table {
	out := map[string]catalog.Table{}
	for key, ft := range f.tables {
		if !f.claims.there([]string{tablePath(ft.base)}, ft.was, ft.doubt) {
			continue
		}
		out[key] = describedTable(f.engine, f.defaultSchema, ft.whole(func(o foldedObject) bool {
			return ft.owner == "" || f.claims.there(objectPaths(o.one), o.was, o.doubt)
		}))
	}
	for key, lt := range out {
		out[key] = f.withConstraints(lt)
	}
	addDependents(f.engine, out)
	return out
}
