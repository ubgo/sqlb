package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// Validation checks every contribution before a run uses a connection, so a
// definition the run could not apply faithfully stops the start with the
// owner and the object named, instead of failing half-way through a plan or,
// worse, applying something other than what was written.
//
// It is a list of rules, each looking at every contribution, and every
// refusal of every rule is reported at once, so a developer fixes them in one
// pass. The list is the source of truth: the test that every rule is reached
// walks it, so a rule added without a refusal case fails the build.

// errInvalidContribution is what every refusal wraps.
var errInvalidContribution error = invalid("migrate: a contribution was refused")

// refusal is one thing validation refuses: which rule, which owner, which
// object, and why.
type refusal struct {
	// rule is the name of the rule that refused, as in rules.
	rule string
	// owner names the contribution: its Owner, or its position when it has
	// none.
	owner string
	// object is the path of the object refused, in the canonical encoding's
	// form (table "widgets" index "by_name"); empty when it is the
	// contribution itself.
	object string
	// reason says what is wrong and, where there is one, what to do.
	reason string
	// cause is the error reason was written from, when a builder refused
	// (a table's Describe or Build, a statement's render): the refusal
	// wraps it, so errors.Is finds the builder's own sentinel
	// (ddl.ErrForeignColumn, say) from Auto as it does from Install.
	cause error
}

// Error names the owner and the object, then the reason.
func (r refusal) Error() string {
	if r.object == "" {
		return "migrate: refused " + r.owner + ": " + r.reason
	}
	return "migrate: refused " + r.owner + ": " + r.object + ": " + r.reason
}

// Unwrap makes every refusal an errInvalidContribution, and also the error
// it was written from when it has one.
func (r refusal) Unwrap() []error {
	if r.cause == nil {
		return []error{errInvalidContribution}
	}
	return []error{errInvalidContribution, r.cause}
}

// refusedBy is the refusal of object for the builder error err: its reason is
// err's text, and it wraps err.
func refusedBy(rule, owner, object string, err error) refusal {
	return refusal{rule: rule, owner: owner, object: object, reason: err.Error(), cause: err}
}

// identifierLimit is the longest name an engine keeps, decision A17: Postgres
// 63 bytes, MySQL 64 characters, SQLite none. Postgres truncates a longer name
// with only a notice, and the next run's IF NOT EXISTS then finds the
// truncated object under another name, so a long name would be planned again
// on every run.
type identifierLimit struct {
	// max is the limit, zero for none.
	max int
	// chars counts characters rather than bytes.
	chars bool
}

// identifierLimits is the limit of each engine the ledger runs on; an engine
// missing from it has no ledger.
var identifierLimits = map[string]identifierLimit{
	render.DialectPostgres: {max: 63},
	render.DialectMySQL:    {max: 64, chars: true},
	render.DialectSQLite:   {},
}

// length is n's length as the limit counts it.
func (l identifierLimit) length(n string) int {
	if l.chars {
		return utf8.RuneCountInString(n)
	}
	return len(n)
}

// unit names what the limit counts.
func (l identifierLimit) unit() string {
	if l.chars {
		return "characters"
	}
	return "bytes"
}

// temporaryIndexSuffix ends an index's temporary name: a changed index is
// built under it, the old one dropped and the new one renamed into place.
const temporaryIndexSuffix = "_sqlb_new"

// temporaryIndexHash is how many hex digits of SHA-256 of an index's name its
// temporary name keeps when the name is cut: 32 bits, so two long names of one
// table meet only by a collision, which validation refuses (checkNamesUnique).
const temporaryIndexHash = 8

// temporaryIndexName is the name a changed index named n is built under on an
// engine limited by l: n and temporaryIndexSuffix when that fits l, and
// otherwise n cut at a character boundary, "_", the first temporaryIndexHash
// hex digits of SHA-256(n) and the suffix, which fits l whatever n's length,
// so an index whose own name fits can always be changed. A name that fitted
// with the suffix keeps the temporary name every earlier release gave it, so
// the leftover of a replace an earlier release left is still found. The hash
// is of the whole name, so two names that share the part kept still differ.
func (l identifierLimit) temporaryIndexName(n string) string {
	if l.max == 0 || l.length(n+temporaryIndexSuffix) <= l.max {
		return n + temporaryIndexSuffix
	}
	sum := sha256.Sum256([]byte(n))
	tail := "_" + hex.EncodeToString(sum[:])[:temporaryIndexHash] + temporaryIndexSuffix
	prefix := n
	for prefix != "" && l.length(prefix+tail) > l.max {
		_, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
	}
	return prefix + tail
}

// buildsUnderTemporaryName reports whether a changed index is built under its
// temporary name on the engine: Postgres and MySQL; SQLite drops the index and
// builds it again under its own name.
func buildsUnderTemporaryName(engine string) bool {
	return engine == render.DialectPostgres || engine == render.DialectMySQL
}

// owned is one contribution with its tables described.
type owned struct {
	c Contribution
	// label names the contribution in a refusal.
	label  string
	tables []ownedTable
	// enums are the contribution's native enums, described, in the order
	// written.
	enums []ownedEnum
	// extends are the tables the contribution extends, each described as
	// holding only the extension's columns and indexes (extensionTable), in
	// the order written.
	extends []ownedTable
	// statements are the contribution's statements, rendered for the run's
	// engine, in the order written.
	statements []ownedStatement
	// shared is, while the owner is planned on SQLite, every table it
	// declares or extends that another owner of the run extends or
	// declares, which a rebuild makes from every owner's declaration
	// (plan_sqlite_shared.go).
	shared map[string]sharedTable
	// namespace is, while the owner is planned, who holds each name its
	// plan may make a table or an index under (plan_names.go).
	namespace namespace
	// run is, while the owner is planned, every owner of the run, whose
	// declarations a collation change of a column a foreign key joins reads
	// (plan_collation_fk.go); nil plans with the owner's own alone.
	run []owned
	// readMore reads, while the owner is planned, tables beyond its own from
	// the plan's source and snapshot: the ones a foreign key joins to a
	// column whose collation changes. Nil reads nothing more.
	readMore func(names []string) (catalog.Snapshot, error)
}

// ownedTable is one table with its description.
type ownedTable struct {
	def  Table
	desc schema.Table
}

// validation is what every rule reads.
type validation struct {
	// engine is the run's engine, as render.DialectName reports it.
	engine string
	limit  identifierLimit
	// noHistory is Config.NoHistory: a DoneBy or IsMigration name is not
	// held to an old ledger.
	noHistory bool
	owners    []owned
	// legacy is every owner Config.Legacy names an old ledger of, whose
	// hand-written migrations are in the database rather than in its code.
	legacy map[string]bool
	// known is the checksum of every migration an owner's Config.Legacy
	// entries list in LegacyLedger.Known, by owner and name; an owner whose
	// entries give none has no entry.
	known map[string]map[string]string
	// declared is every extension Config.Extensions declares, by name.
	declared map[string]bool
}

// rules are validation's rules, in the order their refusals are reported.
var rules = []struct {
	name  string
	check func(v *validation) []refusal
}{
	{"owner name", checkOwnerName},
	{"owner unique", checkOwnerUnique},
	{"generation", checkGeneration},
	{"engines", checkEngines},
	{"table dialect", checkTableDialect},
	{"lower case", checkLowerCase},
	{"name length", checkNameLength},
	{"enums", checkEnums},
	{"named", checkNamed},
	{"names unique", checkNamesUnique},
	{"retired", checkRetired},
	{"renamed", checkRenamed},
	{"moved", checkMoved},
	{"extend", checkExtend},
	{"migration owner", checkMigrationOwner},
	{"concurrent if not exists", checkConcurrentIfNotExists},
	{"statements", checkStatements},
	{"statement engines", checkStatementEngines},
	{"done by", checkDoneBy},
	{"idempotent", checkIdempotent},
	{"formerly", checkFormerly},
	{"requires", checkRequires},
	{"after", checkAfter},
}

// validateContributions checks contributions for a run against cfg.Dialect, returning
// each contribution with its tables described and its statements rendered,
// in the order given, or every refusal joined, each wrapping
// errInvalidContribution. A dialect with no ledger is refused first, and a
// table that is nil or does not describe itself, or a statement that does not
// render, stops validation there, since the rules read what they made.
func validateContributions(cfg Config, cs []Contribution) ([]owned, error) {
	engine := render.DialectName(cfg.Dialect)
	limit, ok := identifierLimits[engine]
	if !ok {
		return nil, fmt.Errorf("%w: Config.Dialect is %s; migrate runs on postgres, sqlite and mysql", errInvalidContribution, engine)
	}
	v := &validation{engine: engine, limit: limit, noHistory: cfg.NoHistory, legacy: map[string]bool{}, declared: map[string]bool{}}
	for _, f := range cfg.Legacy {
		v.legacy[f.Owner] = true
	}
	v.known = knownOf(cfg.Legacy)
	for _, x := range cfg.Extensions {
		v.declared[x.Name] = true
	}
	var errs []error
	for i, c := range cs {
		o := owned{c: c, label: c.Owner}
		if o.label == "" {
			o.label = fmt.Sprintf("contribution %d (no owner)", i+1)
		}
		for j, t := range c.Tables {
			if isNil(t) {
				errs = append(errs, refusal{rule: "describes", owner: o.label, object: fmt.Sprintf("table %d", j), reason: "a nil table"})
				continue
			}
			desc, err := t.Describe()
			if err != nil {
				errs = append(errs, refusedBy("describes", o.label, fmt.Sprintf("table %d", j), err))
				continue
			}
			o.tables = append(o.tables, ownedTable{def: t, desc: desc})
		}
		for j, e := range c.Enums {
			if isNil(e) {
				errs = append(errs, refusal{rule: "describes", owner: o.label, object: fmt.Sprintf("enum %d", j), reason: "a nil enum"})
				continue
			}
			desc, err := e.Describe()
			if err != nil {
				errs = append(errs, refusedBy("describes", o.label, fmt.Sprintf("enum %d", j), err))
				continue
			}
			o.enums = append(o.enums, ownedEnum{def: e, desc: desc})
		}
		for _, x := range c.Extend {
			t, err := extensionTable(engine, x)
			if err != nil {
				errs = append(errs, refusedBy("describes", o.label, tablePath(schema.Table{Schema: x.Table.Schema, Name: x.Table.Name}), err))
				continue
			}
			o.extends = append(o.extends, t)
		}
		for _, st := range c.Statements {
			script, rows, err := st.render(cfg.Dialect)
			if err != nil {
				errs = append(errs, refusedBy("renders", o.label, st.path(), err))
				continue
			}
			var former []string
			for i, alt := range st.formerly {
				old, _, err := Statement{kind: st.kind, name: st.name, scripts: alt}.render(cfg.Dialect)
				if err != nil {
					errs = append(errs, refusedBy("renders", o.label, st.path(), fmt.Errorf("Formerly %d: %w", i+1, err)))
					continue
				}
				former = append(former, Checksum(old))
			}
			o.statements = append(o.statements, ownedStatement{s: st, script: script, rows: rows, former: former})
		}
		v.owners = append(v.owners, o)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	for _, r := range rules {
		for _, f := range r.check(v) {
			f.rule = r.name
			errs = append(errs, f)
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return v.owners, nil
}

// checkOwnerName refuses an empty owner, which would record rows under no
// name, and the owner "app", which the run writes the application's own rows
// under, its extensions (decision A19).
func checkOwnerName(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		switch o.c.Owner {
		case "":
			out = append(out, refusal{owner: o.label, reason: "a contribution needs an owner, the name its ledger rows are recorded under"})
		case appOwner:
			out = append(out, refusal{owner: o.label, reason: `the owner "app" is reserved for the rows the run writes for the application itself, its extensions`})
		}
	}
	return out
}

// checkOwnerUnique refuses an owner two contributions share: one owner's rows
// would be judged against two sets of definitions.
func checkOwnerUnique(v *validation) []refusal {
	var out []refusal
	first := map[string]int{}
	for i, o := range v.owners {
		if o.c.Owner == "" {
			continue
		}
		if j, ok := first[o.c.Owner]; ok {
			out = append(out, refusal{owner: o.label, reason: fmt.Sprintf("contribution %d has the same owner; an owner is one contribution", j+1)})
			continue
		}
		first[o.c.Owner] = i
	}
	return out
}

// checkGeneration refuses a generation below 1: generations start at 1, and
// zero is what a contribution that never set one holds.
func checkGeneration(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		if o.c.Generation < 1 {
			out = append(out, refusal{owner: o.label, reason: fmt.Sprintf("generation %d; generations start at 1 and are raised whenever the owner's definitions change", o.c.Generation)})
		}
	}
	return out
}

// checkEngines refuses an engine outside the closed set, and a run against an
// engine a contribution's non-empty list leaves out.
func checkEngines(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		listed := false
		for _, e := range o.c.Engines {
			if !e.known() {
				out = append(out, refusal{owner: o.label, reason: fmt.Sprintf("engine %q is not one of postgres, sqlite and mysql", string(e))})
			}
			listed = listed || string(e) == v.engine
		}
		if len(o.c.Engines) > 0 && !listed {
			out = append(out, refusal{owner: o.label, reason: fmt.Sprintf("its tables are written for %s only, and this database is %s", joinEngines(o.c.Engines), v.engine)})
		}
	}
	return out
}

// joinEngines is a list of engines for a message.
func joinEngines(es []Engine) string {
	s := make([]string, len(es))
	for i, e := range es {
		s[i] = string(e)
	}
	return strings.Join(s, ", ")
}

// dialectNamer is a table that says which dialect it is written for, as
// every CREATE TABLE builder does through ddl.CreateTableReady.Dialect.
type dialectNamer interface {
	Dialect() render.Dialect
}

// checkTableDialect refuses a table written for another engine than the run's,
// and one that cannot say which engine it is written for. A table's defaults,
// predicates and generated expressions are text in its own dialect, and the
// state records them under the run's engine, so a SQLite table in a Postgres
// run would be compared and recorded as something it is not.
func checkTableDialect(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		for _, t := range o.tables {
			dn, ok := t.def.(dialectNamer)
			if !ok {
				out = append(out, refusal{owner: o.label, object: tablePath(t.desc), reason: "the table cannot say which dialect it is written for; give it a Dialect() render.Dialect method, which every CREATE TABLE builder has"})
				continue
			}
			if got := render.DialectName(dn.Dialect()); got != v.engine {
				out = append(out, refusal{owner: o.label, object: tablePath(t.desc), reason: fmt.Sprintf("written for %s, and this database is %s", got, v.engine)})
			}
		}
	}
	return out
}

// declaredName is one name a table's description declares, with the path a
// refusal names it by.
type declaredName struct {
	path, name string
}

// declaredNames is every name a table declares: its schema and name, its
// columns, and its named indexes, foreign keys, checks and engine indexes.
// Unnamed objects are checkNamed's.
func declaredNames(t schema.Table) []declaredName {
	tp := tablePath(t)
	var out []declaredName
	if t.Schema != "" {
		out = append(out, declaredName{path: tp, name: t.Schema})
	}
	out = append(out, declaredName{path: tp, name: t.Name})
	for _, c := range t.Columns {
		out = append(out, declaredName{path: tp + " column " + quote(c.Name), name: c.Name})
	}
	for _, ix := range t.Indexes {
		if ix.Name != "" {
			out = append(out, declaredName{path: tp + " index " + quote(ix.Name), name: ix.Name})
		}
	}
	for _, fk := range t.ForeignKeys {
		if fk.Name != "" {
			out = append(out, declaredName{path: tp + " foreign_key " + quote(fk.Name), name: fk.Name})
		}
	}
	for _, c := range t.Checks {
		out = append(out, declaredName{path: tp + " check " + quote(c.Name), name: c.Name})
	}
	for _, ix := range t.EngineIndexes {
		out = append(out, declaredName{path: tp + " engine_index " + quote(ix.Name), name: ix.Name})
	}
	return out
}

// checkLowerCase refuses a declared name with an upper-case letter, unless
// every engine the owner lists keeps a quoted name's case (quotedCaseKept),
// which is Postgres alone; and refuses, for such an owner, two of its names
// that differ only in case. Engines fold names differently: Postgres folds
// an unquoted name to lower case and keeps a quoted one as written, while
// SQLite matches every name regardless of case (a table "Leases" is the table
// leases, and sqlite_master holds it as Leases, so a catalogue read by name
// misses it) and MySQL does so for every column and index and, by
// lower_case_table_names, for tables on some platforms (all measured: SQLite
// 3.50, MySQL 8.4). This module quotes every name it writes, so on Postgres a
// mixed-case name is one object, spelled one way; elsewhere two names
// differing only in case are one object on one database and two on another,
// and lower case is the one spelling every engine keeps. Two names of one
// owner differing only in case are refused even on Postgres, where they are
// two objects: the owner can never also run on another engine, and a reader
// cannot tell them apart.
func checkLowerCase(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		kept := quotedCaseKept(o.c.Engines)
		// spelled is the first spelling of each name the owner declares, by
		// its lower case.
		spelled := map[string]declaredName{}
		for _, t := range slices.Concat(o.tables, o.extends) {
			for _, n := range declaredNames(t.desc) {
				lower := strings.ToLower(n.name)
				if !kept {
					if n.name != lower {
						out = append(out, refusal{owner: o.label, object: n.path, reason: fmt.Sprintf("the name %q must be lower case: SQLite and MySQL match names regardless of case, so only an owner whose Engines lists postgres alone may use upper case", n.name)})
					}
					continue
				}
				first, seen := spelled[lower]
				switch {
				case !seen:
					spelled[lower] = n
				case first.name != n.name:
					out = append(out, refusal{owner: o.label, object: n.path, reason: fmt.Sprintf("the name %q differs only in case from %q (%s)", n.name, first.name, first.path)})
				}
			}
		}
	}
	return out
}

// quotedCaseKept reports whether every engine in es keeps a quoted name's
// case and tells two names apart by it, so an owner listing them may declare
// upper case: Postgres only, and never an empty list, which means every
// engine.
func quotedCaseKept(es []Engine) bool {
	if len(es) == 0 {
		return false
	}
	for _, e := range es {
		if e != EnginePostgres {
			return false
		}
	}
	return true
}

// checkNameLength refuses a declared name longer than the engine keeps
// (identifierLimits). An index's temporary name is not checked: it is cut to
// fit (temporaryIndexName), so a table an earlier release made with index
// names up to the limit is adopted and its indexes can still change.
func checkNameLength(v *validation) []refusal {
	if v.limit.max == 0 {
		return nil
	}
	var out []refusal
	for _, o := range v.owners {
		for _, t := range slices.Concat(o.tables, o.extends) {
			for _, n := range declaredNames(t.desc) {
				if l := v.limit.length(n.name); l > v.limit.max {
					out = append(out, refusal{owner: o.label, object: n.path, reason: fmt.Sprintf("the name %q is %d %s; %s keeps %d", n.name, l, v.limit.unit(), v.engine, v.limit.max)})
				}
			}
		}
	}
	return out
}

// checkNamed refuses an unnamed index or foreign key. A plan matches indexes
// and constraints by name, and the encoding numbers unnamed ones in sorted
// order, which shifts when one is added, so an unnamed object has no
// identity to match against the database.
//
// The one exception is an unnamed key on MySQL (mysql.UnnamedUnique, and
// what an inline UNIQUE column made): MySQL names it after its first column,
// and when that is taken, the first column with _2, _3 (measured on 8.4), so
// which name a key has depends on the order an install's statements ran,
// and the key's identity is its columns (isUnnamedKey). Two such keys on the
// same columns would be one identity, and are refused. Elsewhere an unnamed
// key is refused with what to declare: on SQLite a named one, which the plan
// matches to the sqlite_autoindex_<table>_<n> SQLite builds for it by its
// columns, whatever the name; on Postgres the name Postgres gives it,
// <table>_<columns>_key (measured on 17), which every later change addresses
// it by.
func checkNamed(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		for _, t := range slices.Concat(o.tables, o.extends) {
			tp := tablePath(t.desc)
			keys := map[string]bool{}
			for _, ix := range t.desc.Indexes {
				switch {
				case ix.Name != "":
				case v.engine == render.DialectMySQL && isUnnamedKey(ix):
					if k := listText(ix.Columns); keys[k] {
						out = append(out, refusal{owner: o.label, object: keyPath(tp, ix.Columns), reason: "the table declares this unique key twice"})
					} else {
						keys[k] = true
					}
				case isUnnamedKey(ix) && v.engine == render.DialectSQLite:
					out = append(out, refusal{owner: o.label, object: tp, reason: fmt.Sprintf("a unique key on %v has no name; name it (sqlite.Unique(...).Named(...)): the plan matches a named unique key to the index sqlite_autoindex_%s_<n> SQLite builds for it by its columns, so any name adopts the table as it is", ix.Columns, t.desc.Name)})
				case isUnnamedKey(ix):
					out = append(out, refusal{owner: o.label, object: tp, reason: fmt.Sprintf("a unique key on %v has no name; name it as %s names an unnamed UNIQUE (%s)", ix.Columns, v.engine, postgresKeyName(t.desc.Name, ix.Columns))})
				default:
					out = append(out, refusal{owner: o.label, object: tp, reason: fmt.Sprintf("an index on %v has no name; name every index", ix.Columns)})
				}
			}
			for _, fk := range t.desc.ForeignKeys {
				if fk.Name == "" {
					out = append(out, refusal{owner: o.label, object: tp, reason: fmt.Sprintf("a foreign key on %v to %s has no name; name every foreign key", fk.Columns, fk.RefTable)})
				}
			}
		}
	}
	return out
}

// isUnnamedKey reports whether ix is an unnamed UNIQUE constraint: unique,
// no name and no predicate. Only CREATE UNIQUE INDEX writes a predicate, and
// it always names its index.
func isUnnamedKey(ix schema.Index) bool { return ix.Name == "" && ix.Unique && ix.Where == "" }

// checkNamesUnique refuses a table or index name another table or index
// already has where the engine keeps them in one namespace, in this
// contribution or another. Postgres and SQLite keep tables and indexes in one
// namespace per schema, so an index cannot share a table's name either.
// MySQL keeps index names per table, apart from table names, so two tables
// may each have an index of one name (an unnamed UNIQUE on a column of that
// name gives each one), and an index may share a table's name; measured on
// Postgres 17, SQLite and MySQL 8.4 (TestNamesUnique_AreTheEngines). The
// refusal names both objects.
func checkNamesUnique(v *validation) []refusal {
	type holder struct{ owner, path string }
	seen := map[string]holder{}
	// refused are the paths whose own name was refused, whose temporary
	// name is then not judged, since it would only repeat that refusal.
	refused := map[string]bool{}
	var out []refusal
	claim := func(o owned, key, name, path string) {
		if h, ok := seen[key]; ok {
			out = append(out, refusal{owner: o.label, object: path, reason: fmt.Sprintf("the name %q is also %s of %s", name, h.path, h.owner)})
			refused[path] = true
			return
		}
		seen[key] = holder{owner: o.label, path: path}
	}
	// indexKey is where an index name must be unique: its schema, and on
	// MySQL its table, in a namespace apart from the tables'.
	indexKey := func(t schema.Table, name string) string {
		if v.engine == render.DialectMySQL {
			return "index\x00" + t.Schema + "\x00" + t.Name + "\x00" + name
		}
		return t.Schema + "\x00" + name
	}
	for _, o := range v.owners {
		for i, t := range slices.Concat(o.tables, o.extends) {
			tp := tablePath(t.desc)
			if i < len(o.tables) {
				// An extended table's name is its owner's to claim.
				claim(o, t.desc.Schema+"\x00"+t.desc.Name, t.desc.Name, tp)
			}
			for _, ix := range t.desc.Indexes {
				if ix.Name != "" {
					claim(o, indexKey(t.desc, ix.Name), ix.Name, tp+" index "+quote(ix.Name))
				}
			}
			for _, ix := range t.desc.EngineIndexes {
				claim(o, indexKey(t.desc, ix.Name), ix.Name, tp+" engine_index "+quote(ix.Name))
			}
		}
		// A Postgres type shares its schema's namespace with the tables,
		// each of which has a row type of its name, and with the other
		// types, so an enum claims its name where a table does.
		for _, e := range o.enums {
			claim(o, e.desc.Schema+"\x00"+e.desc.Name, e.desc.Name, enumPath(e.desc))
		}
	}
	if !buildsUnderTemporaryName(v.engine) {
		return out
	}
	// The temporary name a changed index is built under is claimed after
	// every declared name, in the same namespace: one that is another
	// index's temporary name, or a name declared, would make a replace
	// build over that object, and the plan take it for a leftover and drop
	// it.
	for _, o := range v.owners {
		for _, t := range slices.Concat(o.tables, o.extends) {
			tp := tablePath(t.desc)
			for _, ix := range t.desc.Indexes {
				if ix.Name == "" || refused[tp+" index "+quote(ix.Name)] {
					continue
				}
				tmp := v.limit.temporaryIndexName(ix.Name)
				key := indexKey(t.desc, tmp)
				if h, ok := seen[key]; ok {
					out = append(out, refusal{owner: o.label, object: tp + " index " + quote(ix.Name), reason: fmt.Sprintf("its temporary name %q, which a changed index is built under, is also %s of %s; rename one of them", tmp, h.path, h.owner)})
					continue
				}
				seen[key] = holder{owner: o.label, path: fmt.Sprintf("the temporary name of %s index %q", tp, ix.Name)}
			}
		}
	}
	return out
}

// checkRetired refuses a retirement that does not resolve against the owner's
// tables (resolveRetirement), a retired table any owner still declares, and a
// foreign key of any owner that references a retired table, which a drop
// would leave pointing at nothing.
func checkRetired(v *validation) []refusal {
	var out []refusal
	declared := map[string]string{}
	for _, o := range v.owners {
		for _, t := range o.tables {
			declared[ddl.RefTableName(t.desc.Schema, t.desc.Name)] = o.label
		}
	}
	retiredBy := map[string]string{}
	for _, o := range v.owners {
		byName := ownerTables(o.hintTables())
		for _, r := range o.c.Retired {
			if _, problem := resolveRetirement(byName, r); problem != "" {
				out = append(out, refusal{owner: o.label, object: retirementPath(r), reason: problem})
				continue
			}
			if r.kind != kindTable {
				continue
			}
			ref := refName(r.table)
			retiredBy[ref] = o.label
			if by, ok := declared[ref]; ok {
				out = append(out, refusal{owner: o.label, object: retirementPath(r), reason: "retired, but " + by + " still declares it"})
			}
		}
	}
	for _, o := range v.owners {
		for _, t := range o.tables {
			for _, fk := range t.desc.ForeignKeys {
				if by, ok := retiredBy[fk.RefTable]; ok {
					out = append(out, refusal{owner: o.label, object: tablePath(t.desc), reason: fmt.Sprintf("a foreign key on %v references table %q, which %s retired", fk.Columns, fk.RefTable, by)})
				}
			}
		}
	}
	return out
}

// retirementPath names a retirement in a refusal: its table, then the object.
func retirementPath(r Retirement) string {
	tp := tablePath(schema.Table{Schema: r.table.Schema, Name: r.table.Name})
	if r.kind == kindTable || r.kind == 0 {
		return tp
	}
	return tp + " " + r.kind.word() + " " + quote(r.name)
}

// checkRenamed refuses a rename that does not resolve against the owner's
// tables (resolveRename: its new name not declared, its old one still
// declared), and a table renamed from a name another owner declares.
func checkRenamed(v *validation) []refusal {
	var out []refusal
	declared := map[string]string{}
	for _, o := range v.owners {
		for _, t := range o.tables {
			declared[ddl.RefTableName(t.desc.Schema, t.desc.Name)] = o.label
		}
	}
	for _, o := range v.owners {
		byName := ownerTables(o.hintTables())
		for _, r := range o.c.Renames {
			if _, problem := resolveRename(byName, r); problem != "" {
				out = append(out, refusal{owner: o.label, object: renamePath(r), reason: problem})
				continue
			}
			if r.kind != kindTable {
				continue
			}
			if by, ok := declared[ddl.RefTableName(r.table.Schema, r.from)]; ok {
				out = append(out, refusal{owner: o.label, object: renamePath(r), reason: fmt.Sprintf("renamed from %q, which %s still declares", r.from, by)})
			}
		}
	}
	return out
}

// checkMoved refuses a move (Contribution.Moves) that says nothing a run can
// follow: the zero Move, one from no owner, from the owner itself or from
// the application's owner "app", one of a table the owner does not declare
// (a table it only extends included) and two moves of one table. A previous
// owner of the run that still declares the table is refused by the rules
// already there: under the declared name by "names unique", under an old
// name a rename hint gives it by "renamed".
func checkMoved(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		seen := map[string]bool{}
		for _, m := range o.c.Moves {
			tp := tablePath(schema.Table{Schema: m.table.Schema, Name: m.table.Name})
			refuse := func(reason string) { out = append(out, refusal{owner: o.label, object: tp, reason: reason}) }
			switch {
			case m.table.Name == "" || m.from == "":
				refuse("a move names no table or no owner; make it with MovedFrom(<the declared table>, <the owner that held it>)")
				continue
			case m.from == o.c.Owner:
				refuse("moved from the owner itself; name the owner that declared the table before")
				continue
			case m.from == appOwner:
				refuse(fmt.Sprintf("moved from %q, the owner a run records the application's extensions under, which holds no table", appOwner))
				continue
			case !slices.ContainsFunc(o.tables, func(t ownedTable) bool { return t.desc.Schema == m.table.Schema && t.desc.Name == m.table.Name }):
				refuse("moved, but the owner does not declare the table in Tables; a move is of a table the owner now declares")
				continue
			case seen[tp]:
				refuse("moved twice; a table has one previous owner")
				continue
			}
			seen[tp] = true
		}
	}
	return out
}

// renamePath names a rename in a refusal: its table, then the object by its
// new name.
func renamePath(r Rename) string {
	tp := tablePath(schema.Table{Schema: r.table.Schema, Name: r.table.Name})
	if r.kind == kindTable || r.kind == 0 {
		return tp
	}
	return tp + " " + r.kind.word() + " " + quote(r.to)
}

// descriptions is the descriptions of an owner's tables.
func descriptions(ts []ownedTable) []schema.Table {
	out := make([]schema.Table, len(ts))
	for i, t := range ts {
		out[i] = t.desc
	}
	return out
}

// checkMigrationOwner refuses a hand-written migration recorded under another
// owner than its contribution's (decision A20); an empty Owner means the
// contribution's.
func checkMigrationOwner(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		for _, m := range o.c.Migrations {
			if m.Owner != "" && m.Owner != o.c.Owner {
				out = append(out, refusal{owner: o.label, object: "migration " + quote(m.Name), reason: fmt.Sprintf("its Owner is %q; a contribution's migrations are its own, so leave Owner empty", m.Owner)})
			}
		}
	}
	return out
}

// checkConcurrentIfNotExists refuses a table whose statements build an index
// CONCURRENTLY with IF NOT EXISTS. A concurrent build that fails leaves an
// invalid index of that name behind, which IF NOT EXISTS then finds and skips
// on every later run without a word (measured on Postgres 17), so the table
// would never get a working index. It reads the statements the table builds,
// which are exactly what a run executes, so it holds for any Table, not only
// the engines' builders.
func checkConcurrentIfNotExists(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		for _, t := range o.tables {
			script, err := t.def.Build()
			if err != nil {
				out = append(out, refusedBy("", o.label, tablePath(t.desc), err))
				continue
			}
			for _, st := range script {
				if concurrentIfNotExists(st.SQL) {
					out = append(out, refusal{owner: o.label, object: tablePath(t.desc), reason: "builds an index CONCURRENTLY with IF NOT EXISTS, which skips the invalid index a failed build leaves: " + st.SQL})
				}
			}
		}
		for i, x := range o.extends {
			for _, ix := range o.c.Extend[i].Indexes {
				ip := tablePath(x.desc) + " index " + quote(ix.IndexName())
				script, err := ix.BuildIndex(false)
				if err != nil {
					out = append(out, refusedBy("", o.label, ip, err))
					continue
				}
				for _, st := range script {
					if concurrentIfNotExists(st.SQL) {
						out = append(out, refusal{owner: o.label, object: ip, reason: "builds an index CONCURRENTLY with IF NOT EXISTS, which skips the invalid index a failed build leaves: " + st.SQL})
					}
				}
			}
		}
	}
	return out
}

// concurrentIfNotExists reports whether a statement starts CREATE [UNIQUE]
// INDEX CONCURRENTLY IF NOT EXISTS, in any case and spacing. Postgres fixes
// that order of the words, so no other spelling of the pair exists.
func concurrentIfNotExists(sql string) bool {
	w := strings.Fields(strings.ToUpper(sql))
	if len(w) > 1 && w[1] == "UNIQUE" {
		w = slices.Delete(slices.Clone(w), 1, 2)
	}
	want := []string{"CREATE", "INDEX", "CONCURRENTLY", "IF", "NOT", "EXISTS"}
	return len(w) >= len(want) && slices.Equal(w[:len(want)], want)
}

// checkStatements refuses a statement its ledger row could not name or run:
// one not made by Once, OnChange or Step; an empty name, or one holding "/",
// which separates the parts of a row's name; a name another statement of the
// owner has, since its row is named by it; a Once or OnChange statement with
// no script, or with a script not made by its constructor (a nil builder,
// empty Raw text); a Step with a version below 1 or no function.
func checkStatements(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		seen := map[string]bool{}
		for _, st := range o.statements {
			s := st.s
			refuse := func(reason string) { out = append(out, refusal{owner: o.label, object: s.path(), reason: reason}) }
			switch {
			case s.kind == 0:
				refuse("a Statement not made by Once, OnChange or Step names nothing to run")
				continue
			case s.name == "":
				refuse("a statement needs a name, which its ledger row is named by")
			case strings.Contains(s.name, "/"):
				refuse(`its name holds "/", which separates the parts of a ledger row's name`)
			case seen[s.name]:
				refuse("another statement or step of the owner has this name, and each one's ledger row is named by it")
			}
			seen[s.name] = true
			if s.kind == runStep {
				if s.version < 1 {
					refuse(fmt.Sprintf("its version is %d; a step's version is 1 or more, and raising it runs the step again", s.version))
				}
				if s.step == nil {
					refuse("a Step with no function has nothing to run")
				}
				continue
			}
			if len(s.scripts) == 0 {
				refuse("it has no script to run")
			}
			for i, sc := range s.scripts {
				if sc.build == nil {
					refuse(fmt.Sprintf("script %d was not made by Postgres, SQLite, MySQL, Portable, Write or Raw, or was made from a nil builder or empty Raw text", i+1))
				}
			}
		}
	}
	return out
}

// checkStatementEngines refuses a Raw script for an engine outside the closed
// set, and a Once or OnChange statement with no script for an engine the
// owner runs on: every engine its Engines lists, or all three when it lists
// none. The statement would otherwise run nothing there and be recorded as
// run. Every engine is checked, not only the run's, so a contribution tested
// on one engine is refused there for the others too. A statement checkStatements
// refuses for its shape is left to it.
func checkStatementEngines(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		engines := o.c.Engines
		if len(engines) == 0 {
			engines = []Engine{EnginePostgres, EngineSQLite, EngineMySQL}
		}
	statements:
		for _, st := range o.statements {
			s := st.s
			if s.kind != runOnce && s.kind != runOnChange || len(s.scripts) == 0 {
				continue
			}
			for _, sc := range s.scripts {
				if sc.build == nil {
					continue statements
				}
			}
			for i, sc := range s.scripts {
				if !sc.every && !sc.engine.known() {
					out = append(out, refusal{owner: o.label, object: s.path(), reason: fmt.Sprintf("script %d is for engine %q, which is not one of postgres, sqlite and mysql", i+1, string(sc.engine))})
				}
			}
			for _, e := range engines {
				covered := false
				for _, sc := range s.scripts {
					covered = covered || sc.applies(string(e))
				}
				if !covered && e.known() {
					out = append(out, refusal{owner: o.label, object: s.path(), reason: fmt.Sprintf("it has no script for %s, which the owner runs on; give it one, or list the engines the owner runs on in Contribution.Engines", e)})
				}
			}
		}
	}
	return out
}

// checkDoneBy refuses a DoneBy or IsMigration that could never tell a done
// statement from one to run: on an OnChange statement or a step, which run
// again by design, so no migration can have done their work for good; an
// empty migration name, or one DoneBy names twice; IsMigration called more
// than once, since a statement is the work of one migration; and a name the
// owner cannot have had. When the owner's Config.Legacy entries give
// LegacyLedger.Known, a name must be in Known or Contribution.Migrations, so
// a misspelt one is refused here, before any read; without Known, it must be
// listed, or the owner must have an old ledger at all, the only places its
// hand-written migrations can be, and a name in an old ledger cannot be
// checked before the database is read: the plan refuses one the ledger does
// not record when it records others (doneByChange). A statement not made by
// a constructor is left to checkStatements.
func checkDoneBy(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		listed := map[string]bool{}
		for _, m := range o.c.Migrations {
			listed[m.Name] = true
		}
		known := v.known[o.c.Owner]
		// unowned is why the owner cannot have had migration m, "" when it
		// can have.
		unowned := func(m string) string {
			switch {
			case listed[m], v.noHistory:
				return ""
			case known != nil:
				if _, ok := known[m]; ok {
					return ""
				}
				return "which neither Contribution.Migrations nor the owner's LegacyLedger.Known lists: the name is misspelt, or Known is incomplete"
			case v.legacy[o.c.Owner]:
				return ""
			}
			return "which the owner never had: Contribution.Migrations lists none of that name and Config.Legacy names no old ledger of the owner's"
		}
		for _, st := range o.statements {
			s := st.s
			if (len(s.doneBy) == 0 && len(s.migration) == 0) || s.kind == 0 {
				continue
			}
			refuse := func(reason string) { out = append(out, refusal{owner: o.label, object: s.path(), reason: reason}) }
			if s.kind != runOnce {
				method := "DoneBy"
				if len(s.doneBy) == 0 {
					method = "IsMigration"
				}
				refuse(method + " is for a Once statement: an OnChange statement runs again when its text changes and a step when its version is raised, so no migration can have done their work for good")
				continue
			}
			seen := map[string]bool{}
			for _, m := range s.doneBy {
				switch why := unowned(m); {
				case m == "":
					refuse("DoneBy names a migration with no name")
				case seen[m]:
					refuse(fmt.Sprintf("DoneBy names migration %q twice", m))
				case why != "":
					refuse(fmt.Sprintf("DoneBy names migration %q, %s", m, why))
				}
				seen[m] = true
			}
			if len(s.migration) > 1 {
				refuse(fmt.Sprintf("IsMigration names %s: a statement is the work of one migration; name the others with DoneBy", strings.Join(quoteAll(s.migration), " and ")))
				continue
			}
			for _, m := range s.migration {
				switch why := unowned(m); {
				case m == "":
					refuse("IsMigration names a migration with no name")
				case why != "":
					refuse(fmt.Sprintf("IsMigration names migration %q, %s", m, why))
				}
			}
		}
	}
	return out
}

// checkIdempotent refuses, for an owner that runs on MySQL, a Once statement
// with a script MySQL runs alone, any but Write, that its author did not mark
// Idempotent; and Idempotent on an OnChange statement or a step. MySQL
// commits DDL implicitly, so such a script runs outside the change's
// transaction and its ledger row is written after it (runner.go): a process
// that dies between the two leaves the work done and no row, and the next
// start runs the statement again, which a statement that cannot run twice
// fails, or does its work twice. The rule reads which scripts apply to MySQL,
// never their text, so it gives the same answer whatever engine the run is
// on, and a library tested on Postgres or SQLite finds out there, as
// checkStatementEngines does. A statement checkStatements refuses for its
// shape is left to it.
func checkIdempotent(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		onMySQL := len(o.c.Engines) == 0 || slices.Contains(o.c.Engines, EngineMySQL)
		for _, st := range o.statements {
			s := st.s
			refuse := func(reason string) { out = append(out, refusal{owner: o.label, object: s.path(), reason: reason}) }
			switch {
			case s.kind == 0:
				// Not made by a constructor: checkStatements refuses it.
			case s.idempotent && s.kind != runOnce:
				refuse("Idempotent is for a Once statement: an OnChange statement must be idempotent already, since it runs again whenever its text changes, and a step runs in one transaction with its ledger row on every engine")
			case s.kind == runOnce && onMySQL && !s.idempotent:
				if i := s.aloneOnMySQL(); i > 0 {
					refuse(fmt.Sprintf("on MySQL, which commits DDL implicitly, its script %d runs outside the change's transaction with the ledger row written after it, so a process that dies between the two runs the statement again on the next start; make it safe to run twice (IF NOT EXISTS, OR REPLACE, a SkipIf guard, a WHERE that finds only the rows still to change) and mark it Idempotent(), or change rows with Write, which MySQL commits with its row", i))
				}
			}
		}
	}
	return out
}

// checkFormerly refuses Formerly on a statement that is not a Once, and a
// Formerly call that names no script: only a Once is judged by the text it
// ran, an OnChange statement runs again whenever its text changes, which is
// what it is for, and a step is judged by its version.
func checkFormerly(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		for _, st := range o.statements {
			s := st.s
			switch {
			case len(s.formerly) == 0 || s.kind == 0:
			case s.kind != runOnce:
				out = append(out, refusal{owner: o.label, object: s.path(), reason: "Formerly is for a Once statement: an OnChange statement runs again whenever its text changes, and a step is judged by its version"})
			case slices.ContainsFunc(s.formerly, func(alt []EngineScript) bool { return len(alt) == 0 }):
				out = append(out, refusal{owner: o.label, object: s.path(), reason: "Formerly names no script"})
			}
		}
	}
	return out
}

// checkRequires refuses an extension a contribution requires that the
// application does not declare in Config.Extensions. The application declares
// each extension once, with its schema and version, so two libraries can
// never ask for one extension in two places, and a library never creates one
// itself; a requirement nobody declared would otherwise surface later, as a
// type or function missing from the first table that uses it.
func checkRequires(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		for _, name := range o.c.Requires {
			if !v.declared[name] {
				out = append(out, refusal{owner: o.label, object: extensionPath(name), reason: "required, and the application does not declare it in Config.Extensions; declare it there once, with its schema and version, for every library that requires it"})
			}
		}
	}
	return out
}

// checkAfter refuses a Contribution.After name that orders nothing: empty,
// the owner itself, or an owner no contribution of the run has. A misspelt
// owner would otherwise leave the run ordering by name, and the statement
// that needs the other owner's table would fail, or, where the table
// happened to exist, read it before that owner's changes.
func checkAfter(v *validation) []refusal {
	owners := map[string]bool{}
	for _, o := range v.owners {
		owners[o.c.Owner] = true
	}
	var out []refusal
	for _, o := range v.owners {
		for _, name := range o.c.After {
			switch {
			case name == "":
				out = append(out, refusal{owner: o.label, reason: "After names an empty owner; name the owner whose tables this owner's statements read or write"})
			case name == o.c.Owner:
				out = append(out, refusal{owner: o.label, reason: "After names the owner itself; an owner's statements already run after its own tables"})
			case !owners[name]:
				out = append(out, refusal{owner: o.label, reason: fmt.Sprintf("After names %q, which no contribution of the run has; pass that owner's contribution in the same run, or drop the name", name)})
			}
		}
	}
	return out
}
