package migrate

import (
	"fmt"
	"slices"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A unique key is one of two things in a database, a CREATE UNIQUE INDEX or a
// UNIQUE constraint, and a description says the columns of both the same way.
// Which one the database has decides how it is changed. Postgres refuses DROP
// INDEX on a constraint's index and builds a constraint under no other name
// than its own, so a constraint is not replaced under its name there: the
// change is refused before anything runs, and a new name takes it. SQLite has
// a constraint only inside the CREATE TABLE, so one is added, renamed,
// replaced by or into an index, and dropped by the table's rebuild, and it
// names the constraint's index itself, one for all the constraints on the
// same columns, so a constraint is found by its name in
// catalog.Table.UniqueConstraints and never among the indexes. MySQL knows no
// difference between the two.
//
// The two are taken for one another where they enforce the same: a declared
// index the database holds as a constraint of the same columns, or the
// reverse, is there, as it was before the catalogue told them apart.

// uniqueNamed is lt's UNIQUE constraint named name, nil for none.
func uniqueNamed(lt catalog.Table, name string) *catalog.UniqueConstraint {
	if name == "" {
		return nil
	}
	i := slices.IndexFunc(lt.UniqueConstraints, func(u catalog.UniqueConstraint) bool { return u.Name == name })
	if i < 0 {
		return nil
	}
	return &lt.UniqueConstraints[i]
}

// uniquesOn is lt's UNIQUE constraints whose index is the one named index.
func uniquesOn(lt catalog.Table, index string) []catalog.UniqueConstraint {
	var out []catalog.UniqueConstraint
	for _, u := range lt.UniqueConstraints {
		if index != "" && u.Index == index {
			out = append(out, u)
		}
	}
	return out
}

// keyOf is constraint u of lt as an index: the one the engine made for it, or
// for a constraint on the primary key's columns, which SQLite makes none for,
// one described by its columns.
func keyOf(lt catalog.Table, u catalog.UniqueConstraint) schema.Index {
	for _, ix := range lt.Indexes {
		if ix.Name == u.Index {
			return ix
		}
	}
	return schema.Index{Name: u.Name, Columns: u.Columns, Unique: true}
}

// declaresConstraint reports whether t, built by sqlite.CreateTable, declares
// its index named name as a UNIQUE constraint, a part of the CREATE TABLE,
// and not as a CREATE INDEX it carries.
func declaresConstraint(t ownedTable, name string) bool {
	ct, ok := t.def.(*ddl.CreateTableReady[sqliteddl.Dialect])
	return ok && slices.ContainsFunc(t.desc.Indexes, func(ix schema.Index) bool { return ix.Name == name }) &&
		!slices.ContainsFunc(ct.CarriedIndexes(), func(ix ddl.CarriedIndex[sqliteddl.Dialect]) bool { return ix != nil && ix.IndexName() == name })
}

// sqliteKey is what the database has of a declared SQLite key.
type sqliteKey struct {
	// index is it as an index, with found false when there is none.
	index schema.Index
	found bool
	// constraint is the UNIQUE constraint it is, nil for a CREATE INDEX.
	constraint *catalog.UniqueConstraint
	// renamedFrom is the name a rename hint says it had and it still has.
	renamedFrom string
	// refused is true when the rename was refused already.
	refused bool
}

// findSQLiteKey is the live key of lt the declared ix of t, at path, is: of
// its own name; of a name a rename hint gives it; or, for a unique one, the
// constraint on its columns that no other declared key names (claimed) and
// none was matched to yet, since a database an older release made may not
// have the name. Such a one that differs in anything but its columns is taken
// for it only when it has no name to say otherwise.
func (p *planner) findSQLiteKey(t ownedTable, lt catalog.Table, ix schema.Index, path string, matched, claimed map[string]bool) sqliteKey {
	constraint := declaresConstraint(t, ix.Name)
	plain := func(name string) (schema.Index, bool) {
		i := slices.IndexFunc(lt.Indexes, func(li schema.Index) bool { return li.Name == name })
		if i < 0 {
			return schema.Index{}, false
		}
		return lt.Indexes[i], true
	}
	named := func(name string) sqliteKey {
		li, isIndex := plain(name)
		u := uniqueNamed(lt, name)
		switch {
		case u != nil && (constraint || !isIndex):
			return sqliteKey{index: keyOf(lt, *u), found: true, constraint: u}
		case isIndex:
			return sqliteKey{index: li, found: true}
		}
		return sqliteKey{}
	}
	if len(p.h.renamedFrom[path]) > 0 {
		refusals := len(p.findings)
		old, ok := p.oldName(path, "unique key", ix.Name, func(n string) bool { return named(n).found })
		if len(p.findings) > refusals {
			return sqliteKey{refused: true}
		}
		if ok {
			k := named(old)
			k.renamedFrom = old
			return k
		}
	}
	if k := named(ix.Name); k.found || !ix.Unique {
		return k
	}
	var unnamed *sqliteKey
	for _, li := range lt.Indexes {
		if !isSQLiteAutoIndex(li.Name) || matched[li.Name] || claimed[li.Name] || !slices.Equal(li.Columns, ix.Columns) {
			continue
		}
		us := uniquesOn(lt, li.Name)
		k := sqliteKey{index: li, found: true}
		if len(us) > 0 {
			k.constraint = &us[0]
		}
		if _, differs := p.indexDifference(t.desc, lt, ix, li, ""); !differs {
			return k
		}
		if !slices.ContainsFunc(us, func(u catalog.UniqueConstraint) bool { return u.Name != "" }) {
			unnamed = &k
		}
	}
	if unnamed != nil {
		return *unnamed
	}
	return sqliteKey{}
}

// claimedKeys is the index of every UNIQUE constraint of lt that t declares a
// key of the name of.
func claimedKeys(t schema.Table, lt catalog.Table) map[string]bool {
	out := map[string]bool{}
	for _, ix := range t.Indexes {
		if u := uniqueNamed(lt, ix.Name); u != nil && u.Index != "" {
			out[u.Index] = true
		}
	}
	return out
}

// renameSQLiteKey plans the rename of the live key k to the declared one at
// path: the table's rebuild writes it under its new name, and leaves the old
// one out.
func (p *planner) renameSQLiteKey(k sqliteKey, path string) {
	p.replacedKeys = append(p.replacedKeys, k.renamedFrom)
	p.needRebuild(ChangeRenameConstraint, path, fmt.Sprintf("from %q; breaking: a release from before it still uses %q", k.renamedFrom, k.renamedFrom), EffectBreaking, nil)
}

// declaresIndex reports whether the recorded state declared an index named as
// ix is on the table at tp, at path or, for one that has had an expression
// among its keys, or has one now, under the other word for it.
func (p *planner) declaresIndex(tp, name, path string) bool {
	return p.prev.declares(path) || name != "" && (p.prev.declares(tp+" index "+quote(name)) || p.prev.declares(tp+" engine_index "+quote(name)))
}

// refuseHeldConstraint refuses c when the live object it would replace is a
// Postgres UNIQUE constraint, and reports whether it did.
func (p *planner) refuseHeldConstraint(c indexChange) bool {
	if p.engine != render.DialectPostgres || c.held == nil || c.kind != ChangeReplaceIndex {
		return false
	}
	p.refuse(c.path, fmt.Sprintf("%s (%s): the database has it as a UNIQUE constraint, whose index Postgres neither drops nor replaces by itself; retire the constraint (RetireConstraint) and declare the key under a new name", c.kind, c.why), nil)
	return true
}
