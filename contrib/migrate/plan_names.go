package migrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// Postgres keeps the tables, indexes, sequences, views and the other
// relations of a schema in one namespace, and SQLite the tables, indexes and
// views of a database, comparing names without case; MySQL keeps index
// names per table (measured on Postgres 17 and 18, SQLite and MySQL 8.4,
// TestNamesUnique_AreTheEngines and TestIndexNameTaken_*). Validation
// refuses two declarations of one name among the contributions of a run
// (checkNamesUnique), but it cannot see an owner planned by another Auto
// call, or an object no owner declares, and a plan reads only its owner's
// tables. So an index another table's index already named was planned as
// "add index", its CREATE INDEX IF NOT EXISTS skipped by the engine without
// an error, the change recorded, and the same index planned again on every
// later run, while the table never had it; without IF NOT EXISTS the
// statement failed part-way through the owner's changes instead.
//
// The plan therefore asks the catalogue who holds each name the owner may
// make a table or an index under (source.relations, one read per owner) and
// refuses, naming the holder, every table it would create, index it would
// add and rename it would make onto a name another object holds. Holders on
// the tables the plan reads are taken from the snapshot instead, as the
// owner's renames leave it, so a name a rename frees or takes is judged as
// it will be.

// ErrNameTaken is a table or an index a plan would create, or rename an
// object to, under a name the engine keeps in one namespace with other
// objects and another object already holds: on Postgres any relation of
// the schema, on SQLite any table, index or view of the database. The
// refusal names the object that holds it. Rename one of the two; an index of
// another owner keeps its name, since its owner's ledger records it.
var ErrNameTaken = errors.New("migrate: the name is held by another object of the schema")

// namespace is who holds each name an owner's plan may make a table or an
// index under, on an engine that keeps them in one namespace: every object
// the catalogue reported outside the tables the plan reads, and every one
// of those tables with its indexes, as a snapshot has them. The zero value
// holds nothing, so a plan made without it (MySQL, or a test of the diff
// alone) refuses nothing.
type namespace struct {
	// engine is the run's engine, for the refusal's words.
	engine string
	// defaultSchema is the schema a table declared without one is in.
	defaultSchema string
	// held is each holder by nameKey.
	held map[string]nameHolder
}

// nameHolder is the object holding a name.
type nameHolder struct {
	kind catalog.RelationKind
	// schema and name are the object's; table is, for an index, the table it
	// is on.
	schema, name, table string
}

// sharesNamespace reports whether engine keeps index names in one namespace
// with every table's, which is when a plan must ask who holds a name.
func sharesNamespace(engine string) bool {
	return engine == render.DialectPostgres || engine == render.DialectSQLite
}

// nameKey is where name lives in schema sch on engine: lower-cased on
// SQLite, which compares names without case.
func nameKey(engine, sch, name string) string {
	k := sch + "\x00" + name
	if engine == render.DialectSQLite {
		k = strings.ToLower(k)
	}
	return k
}

// madeNames is every name o's plan may make an object under, as catalog.Key
// writes them: each table o declares, and each index o declares or extends
// a table with that the engine makes under the index's own name (madeNamed).
// Nil on an engine with a namespace per table.
func madeNames(engine string, o owned) []string {
	if !sharesNamespace(engine) {
		return nil
	}
	var out []string
	for i, t := range slices.Concat(o.tables, o.extends) {
		if i < len(o.tables) {
			out = append(out, catalog.Key(t.desc.Schema, t.desc.Name))
		}
		for _, n := range madeIndexNames(engine, t) {
			out = append(out, catalog.Key(t.desc.Schema, n))
		}
	}
	// A Postgres table rename also renames a primary key named after the
	// table (plan_rename.go), to the name derived from the declared one.
	if engine == render.DialectPostgres {
		for _, t := range o.tables {
			if len(t.desc.PrimaryKey) > 0 {
				out = append(out, catalog.Key(t.desc.Schema, derivedKeyName(t.desc.Name)))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// madeIndexNames is every index name of t that the engine makes an index
// under, in declared order: each named index and engine index on Postgres,
// a UNIQUE constraint's included, whose index has the constraint's name; on
// SQLite only what the CREATE TABLE carries as a CREATE INDEX, since SQLite
// names a UNIQUE constraint's index itself (sqlite_autoindex_<table>_<n>),
// and every declared name when the table is not sqlite.CreateTable, whose
// constraints cannot be told apart. Nil on MySQL, whose index names are per
// table.
func madeIndexNames(engine string, t ownedTable) []string {
	var out []string
	switch {
	case !sharesNamespace(engine):
		return nil
	case engine == render.DialectSQLite:
		if ct, ok := t.def.(*ddl.CreateTableReady[sqliteddl.Dialect]); ok {
			for _, ix := range ct.CarriedIndexes() {
				if ix != nil && ix.IndexName() != "" {
					out = append(out, ix.IndexName())
				}
			}
			return out
		}
	}
	for _, ix := range t.desc.Indexes {
		if ix.Name != "" {
			out = append(out, ix.Name)
		}
	}
	for _, ix := range t.desc.EngineIndexes {
		out = append(out, ix.Name)
	}
	return out
}

// outsideNamespace is the namespace of the relations the catalogue reported
// holding the names asked (source.relations), without those on a table of
// read, the snapshot the plan reads, which with adds as that snapshot has
// them.
func outsideNamespace(engine string, read catalog.Snapshot, rels map[string]catalog.Relation) namespace {
	ns := namespace{engine: engine, defaultSchema: read.DefaultSchema, held: map[string]nameHolder{}}
	if !sharesNamespace(engine) {
		return ns
	}
	readTables := map[string]bool{}
	for _, t := range read.Tables {
		readTables[nameKey(engine, ns.schemaOf(t.Schema), t.Name)] = true
	}
	for _, asked := range sortedKeys(rels) {
		r := rels[asked]
		on := r.Name
		if r.Kind == catalog.RelationIndex {
			on = r.Table
		}
		if readTables[nameKey(engine, r.Schema, on)] {
			continue
		}
		ns.held[nameKey(engine, r.Schema, r.Name)] = nameHolder{kind: r.Kind, schema: r.Schema, name: r.Name, table: r.Table}
	}
	return ns
}

// with is ns holding, besides, every table of snap under its name and every
// index of it under the index's, its primary key's included where the
// engine names one (Postgres).
func (ns namespace) with(snap catalog.Snapshot) namespace {
	out := ns
	out.held = map[string]nameHolder{}
	for k, h := range ns.held {
		out.held[k] = h
	}
	if !sharesNamespace(ns.engine) {
		return out
	}
	for _, key := range sortedKeys(snap.Tables) {
		t := snap.Tables[key]
		sch := ns.schemaOf(t.Schema)
		out.held[nameKey(ns.engine, sch, t.Name)] = nameHolder{kind: catalog.RelationTable, schema: sch, name: t.Name}
		index := func(name string) {
			if name != "" {
				out.held[nameKey(ns.engine, sch, name)] = nameHolder{kind: catalog.RelationIndex, schema: sch, name: name, table: t.Name}
			}
		}
		index(t.PrimaryKeyName)
		for _, ix := range t.Indexes {
			index(ix.Name)
		}
		for _, ix := range t.EngineIndexes {
			index(ix.Name)
		}
	}
	return out
}

// schemaOf is sch, or the default schema for a name declared without one.
func (ns namespace) schemaOf(sch string) string {
	if sch == "" {
		return ns.defaultSchema
	}
	return sch
}

// holder is the object holding name in schema sch, if one does.
func (ns namespace) holder(sch, name string) (nameHolder, bool) {
	h, ok := ns.held[nameKey(ns.engine, ns.schemaOf(sch), name)]
	return h, ok
}

// text names h for a message: its kind and its name, and an index's table,
// qualified on Postgres; SQLite has one schema.
func (ns namespace) text(h nameHolder) string {
	qualify := func(name string) string {
		if ns.engine == render.DialectSQLite {
			return quote(name)
		}
		return quote(h.schema + "." + name)
	}
	if h.kind == catalog.RelationIndex {
		return fmt.Sprintf("index %s on table %s", quote(h.name), qualify(h.table))
	}
	return fmt.Sprintf("%s %s", h.kind, qualify(h.name))
}

// sharing says what the engine keeps in one namespace.
func (ns namespace) sharing() string {
	if ns.engine == render.DialectSQLite {
		return "SQLite keeps the tables, indexes and views of a database in one namespace and compares their names without case"
	}
	return "Postgres keeps the tables, indexes, sequences and views of a schema in one namespace"
}

// nameTaken refuses at path what the plan would make under name in schema
// sch, the object being what (a table, an index, a rename) and failing how,
// when another object holds the name, and reports whether it did.
func (p *planner) nameTaken(path, what, sch, name, failing string) bool {
	h, ok := p.o.namespace.holder(sch, name)
	if !ok {
		return false
	}
	p.refuse(path, fmt.Sprintf("%s: the name %q is taken by %s; %s, so %s. Rename one of the two", what, name, p.o.namespace.text(h), p.o.namespace.sharing(), failing), ErrNameTaken)
	return true
}

// createdNamesTaken refuses creating table t when its name, or the name of
// an index its CREATE TABLE makes, is held by another object, and reports
// whether it did.
func (p *planner) createdNamesTaken(t ownedTable) bool {
	tp := tablePath(t.desc)
	what := ChangeCreateTable.String()
	taken := p.nameTaken(tp, what, t.desc.Schema, t.desc.Name, "CREATE TABLE would fail, or with IF NOT EXISTS be skipped and the table never created")
	for _, n := range madeIndexNames(p.engine, t) {
		ip := tp + " index " + quote(n)
		if slices.ContainsFunc(t.desc.EngineIndexes, func(ix schema.EngineIndexRef) bool { return ix.Name == n }) {
			ip = tp + " engine_index " + quote(n)
		}
		if p.nameTaken(ip, what, t.desc.Schema, n, "its CREATE INDEX would fail, or with IF NOT EXISTS be skipped and leave the table without the index") {
			taken = true
		}
	}
	return taken
}

// madeNamed reports whether the engine makes the index c adds under c's own
// name, which is when the name must be free: always on Postgres, on SQLite
// for an index the CREATE TABLE carries (madeIndexNames), never on MySQL.
func (p *planner) madeNamed(c indexChange) bool {
	return c.name != "" && slices.Contains(madeIndexNames(p.engine, c.t), c.name)
}
