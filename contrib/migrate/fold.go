package migrate

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// Folding a directory computes, in memory, what applying its files leaves:
// the ledger rows they write and, per owner, the tables its last state op
// describes. There is no shadow database: a state op is the planner's own
// end state for its owner, written by the diff that planned the changes
// before it, so the fold is exact by construction. The folded catalogue is
// those tables as an engine's catalogue reads back what their descriptions
// created, so the planner compares the definitions with it as it compares
// them with a live database, and the same definitions plan the same changes
// in both modes (TestVersioned_PlansAsAuto, on every engine).

// State is what a versioned directory reaches: each owner's last recorded
// state, as Fold reads it from the files.
type State struct {
	// Owners is every owner a state op recorded, by owner name.
	Owners []FoldedOwner
	// Files is how many files were folded.
	Files int
	// rows is every ledger row the files write, in order, file rows left
	// out: what a plan reads as the ledger.
	rows []AppliedMigration
	// history is every state op of each owner, oldest first, by owner: what
	// a move reads the previous owner's record of its table from.
	history map[string][]stateRecord
	// tables is what the files leave in the database, by table
	// (fold_tables.go).
	tables map[string]foldedTable
	// uniques is every unique key the files made as a UNIQUE constraint
	// (fold_uniques.go).
	uniques map[string]bool
	// built is foldedSource.built.
	built map[string]schema.Index
	// said and byHand are foldedSource's.
	said, byHand saidSettings
}

// FoldedOwner is one owner as the files leave it.
type FoldedOwner struct {
	// Owner is the owner's name.
	Owner string
	// Generation is the generation its last state op was written under.
	Generation int
	// Tables are the tables it declares, as its last state op describes
	// them.
	Tables []schema.Table
	// Extends are the tables of other owners it extends, holding only its
	// columns and indexes.
	Extends []schema.Table
	// Encoding is its last state op's canonical encoding, what Auto writes
	// into its state row.
	Encoding string
	// enums are its named enum types.
	enums []schema.Enum
	// hints is what its last state op retires and renames.
	hints stateHints
}

// Fold reads what dir's files reach, in version order, without a database.
// It fails with ErrBadDirectory on a state op it cannot read.
func Fold(dir Directory) (State, error) {
	f := &foldedSource{
		engine: string(dir.Engine), defaultSchema: defaultSchemas[string(dir.Engine)],
		states: map[string]foldedState{}, history: map[string][]stateRecord{}, owned: map[string]ownedState{}, tables: map[string]foldedTable{}, uniques: map[string]bool{}, built: map[string]schema.Index{}, said: saidSettings{}, byHand: saidSettings{},
	}
	for _, file := range dir.Files {
		for i, op := range file.Ops {
			if err := f.add(op); err != nil {
				return State{}, fmt.Errorf("%w: %s operation %d (%s): %w", ErrBadDirectory, file.base(), i+1, op.Owner, err)
			}
		}
	}
	st := State{Files: len(dir.Files), rows: f.rows, history: f.history, tables: f.tables, uniques: f.uniques, built: f.built, said: f.said, byHand: f.byHand}
	for _, owner := range sortedKeys(f.states) {
		s, o := f.states[owner], f.owned[owner]
		st.Owners = append(st.Owners, FoldedOwner{Owner: owner, Generation: int(s.generation), Tables: o.tables, Extends: o.extends, Encoding: s.text, enums: o.enums, hints: o.hints})
	}
	return st, nil
}

// recordRow adds r to rows as the ledger would hold it: a row of a name the
// owner already has replaces it (an OnChange statement run again, an
// extension created again), any other is appended.
func recordRow(rows []AppliedMigration, r AppliedMigration) []AppliedMigration {
	for i, have := range rows {
		if have.Owner == r.Owner && have.Name == r.Name {
			rows[i] = r
			return rows
		}
	}
	return append(rows, r)
}

// rowOf is the ledger row op writes at seq, named and checksummed as
// runner.record names and checksums it. An extension's checksum is the
// version the database has, which only applying it reads; folded, it is
// empty.
func rowOf(op Op, seq int64) AppliedMigration {
	r := AppliedMigration{
		Owner: op.Owner, Name: changeRowName(seq), Checksum: Checksum(op.SQL), Kind: op.Row, Seq: seq,
		Generation: int64(op.Generation), Effect: op.Effect, Detail: op.Object,
	}
	if op.Detail != "" {
		r.Detail += ": " + op.Detail
	}
	switch op.Row {
	case RowState:
		r.Name, r.Checksum = stateRowName(seq), checksumD1(op.State)
	case RowMigration:
		r.Name, r.Detail = op.Name, ""
	case RowStatement:
		r.Name = statementRowName(op.Name)
		if op.DoneBy != "" {
			r.Checksum = Checksum(op.Text)
		}
	case RowStep:
		r.Name, r.Checksum = stepRowName(op.Name, op.Version), strconv.Itoa(op.Version)
	case RowExtension:
		r.Name, r.Checksum, r.Generation = extensionRowName(op.Name), "", 0
	}
	return r
}

// foldedSource is a source reading a folded directory: the rows its files
// write, each owner's last state, and the catalogue described from the
// tables those states hold. A diff updates it as it plans, owner by owner,
// so a later owner reads what the earlier ones' operations leave.
type foldedSource struct {
	engine        string
	defaultSchema string
	rows          []AppliedMigration
	seq           int64
	// states is each owner's last state: its encoding and generation.
	states map[string]foldedState
	// history is every state of each owner, oldest first.
	history map[string][]stateRecord
	// owned is each owner's tables and extensions, as its last state or
	// this diff leaves them.
	owned map[string]ownedState
	// tables is every table the files leave, by key, whoever owns it or an
	// object of it (fold_tables.go).
	tables map[string]foldedTable
	// uniques is every unique key the files made as a UNIQUE constraint, by
	// schema and name (fold_uniques.go).
	uniques map[string]bool
	// built is what the statements since an index's last state op made it
	// beside its keys, by schema and name (fold_index_facts.go).
	built map[string]schema.Index
	// said is what the files say of every table's objects that no field of
	// schema's types holds, and byHand the part of it a hand-written
	// migration said (fold_settings.go).
	said, byHand saidSettings
	// claims is what the run's contributions say of each path, which decides
	// whether an object nobody declares any more counts as there.
	claims foldedClaims
	// extensions is the extensions the rows record, as Config.Extensions
	// declares them.
	extensions map[string]catalog.Extension
}

// foldedState is an owner's last state row.
type foldedState struct {
	text       string
	generation int64
}

// ownedState is an owner's tables, the tables it extends and its enums, and
// what its last state says beside them.
type ownedState struct {
	tables, extends []schema.Table
	enums           []schema.Enum
	hints           stateHints
	// migrated is true once a hand-written migration of the owner ran since
	// its last state op, whose effect is the definitions of the next (V4);
	// one that leaves the tables (Op.LeavesTables) is not counted.
	migrated bool
	// relaxing are the changes since the last state op that make a column
	// nullable or rebuild a table (relax): a column the next state op
	// retires is made nullable by them too, since a plan writes its
	// changes before its state row.
	relaxing []Op
}

// defaultSchemas is the schema a folded catalogue says a table written
// without one is in, per engine: Postgres's usual current_schema(),
// SQLite's main, and for MySQL, whose default is the connection's database,
// a name of its own that no definition uses. Only its consistency matters:
// every name the planner compares is resolved against it.
var defaultSchemas = map[string]string{
	render.DialectPostgres: "public",
	render.DialectSQLite:   "main",
	render.DialectMySQL:    "sqlb_default_database",
}

// newFoldedSource is the source reading st, for a run of owners on cfg.
func newFoldedSource(cfg Config, st State, owners []owned) *foldedSource {
	engine := render.DialectName(cfg.Dialect)
	f := &foldedSource{
		engine: engine, defaultSchema: defaultSchemas[engine], rows: slices.Clone(st.rows),
		states: map[string]foldedState{}, history: map[string][]stateRecord{}, owned: map[string]ownedState{}, tables: maps.Clone(st.tables), uniques: maps.Clone(st.uniques), built: maps.Clone(st.built), said: st.said.clone(), byHand: st.byHand.clone(),
		claims: foldedClaimsOf(owners), extensions: map[string]catalog.Extension{},
	}
	for owner, h := range st.history {
		f.history[owner] = slices.Clone(h)
	}
	for _, r := range f.rows {
		f.seq = max(f.seq, r.Seq)
	}
	for _, o := range st.Owners {
		f.states[o.Owner] = foldedState{text: o.Encoding, generation: int64(o.Generation)}
		f.owned[o.Owner] = ownedState{tables: o.Tables, extends: o.Extends, enums: o.enums, hints: o.hints}
	}
	f.recordExtensions(cfg)
	return f
}

// recordExtensions describes, for every extension the rows record, the
// extension Config.Extensions declares: in its schema, at its lowest
// version, which is what a run that created it leaves.
func (f *foldedSource) recordExtensions(cfg Config) {
	for _, r := range f.rows {
		if r.Kind != RowExtension {
			continue
		}
		for _, x := range cfg.Extensions {
			if extensionRowName(x.Name) == r.Name {
				f.extensions[x.Name] = catalog.Extension{Schema: x.Schema, Version: x.AtLeast}
			}
		}
	}
}

// add records op's row, as the runner would write it, and what it leaves:
// for a state op, the owner's tables as it describes them (settle), for a
// rename and a drop the object under its new name and gone.
func (f *foldedSource) add(op Op) error {
	f.seq++
	f.rows = recordRow(f.rows, rowOf(op, f.seq))
	f.noteUniques(op.SQL)
	f.noteSettings(op.SQL, op.Row != RowChange)
	if op.Rebuild != nil {
		for _, path := range op.Rebuild.Drops {
			f.drop(path)
		}
	}
	o := f.owned[op.Owner]
	switch {
	case op.Row == RowState:
		dec, err := decodeEncoding(op.State)
		if err != nil {
			return err
		}
		h, err := hintsOf(op.State)
		if err != nil {
			return err
		}
		f.states[op.Owner] = foldedState{text: op.State, generation: int64(op.Generation)}
		f.history[op.Owner] = append(f.history[op.Owner], stateRecord{text: op.State, generation: int64(op.Generation)})
		next := ownedState{tables: dec.tables, extends: dec.extends, enums: dec.enums, hints: h}
		doubt := doubtUndeclared
		if o.migrated {
			doubt = doubtMigrated
		}
		f.settle(op.Owner, next, h, doubt)
		f.settleSettings(o, next, false)
		f.owned[op.Owner] = next
		for _, r := range o.relaxing {
			f.relax(r, h.retired)
		}
	case op.Row == RowMigration && op.LeavesTables:
		for _, path := range op.Drops {
			f.drop(path)
		}
	case op.Row == RowMigration:
		o.migrated = true
		f.owned[op.Owner] = o
	case op.Row != RowChange:
	case dropChangeKinds[op.Kind]:
		f.drop(op.Object)
	case renameKinds[op.Kind] && op.Rebuild == nil:
		f.rename(op)
	case op.Kind == ChangeDropNotNull || op.Rebuild != nil:
		f.relax(op, o.hints.retired)
		o.relaxing = append(slices.Clone(o.relaxing), op)
		f.owned[op.Owner] = o
	}
	return nil
}

// dropChangeKinds are the change kinds that drop a retired object.
var dropChangeKinds = map[ChangeKind]bool{ChangeDropTable: true, ChangeDropColumn: true, ChangeDropIndex: true, ChangeDropConstraint: true}

// applied is the rows.
func (f *foldedSource) applied(context.Context) ([]AppliedMigration, error) {
	return slices.Clone(f.rows), nil
}

// lastState is the owner's last state.
func (f *foldedSource) lastState(_ context.Context, owner string) (string, int64, bool, error) {
	s, ok := f.states[owner]
	return s.text, s.generation, ok, nil
}

// ownerStates is every state op of the owner, oldest first.
func (f *foldedSource) ownerStates(_ context.Context, owner string) ([]stateRecord, error) {
	return slices.Clone(f.history[owner]), nil
}

// enums is o's declared enum types as the folded owners hold them, keyed
// as catalog.Enums keys them: the name as given, its schema resolved.
func (f *foldedSource) enums(_ context.Context, o owned) (map[string]catalog.Enum, error) {
	if len(o.enums) == 0 {
		return nil, nil
	}
	held := map[string]schema.Enum{}
	for _, owner := range sortedKeys(f.owned) {
		for _, e := range f.owned[owner].enums {
			held[f.key(e.Schema, e.Name)] = e
		}
	}
	out := map[string]catalog.Enum{}
	for _, name := range enumKeys(o.enums) {
		sch, n, ok := strings.Cut(name, ".")
		if !ok {
			sch, n = "", name
		}
		if e, ok := held[f.key(sch, n)]; ok {
			resolved := e.Schema
			if resolved == "" {
				resolved = f.defaultSchema
			}
			out[name] = catalog.Enum{Schema: resolved, Kind: catalog.KindEnum, Labels: slices.Clone(e.Labels)}
		}
	}
	return out, nil
}

// readLegacy has no old ledgers to read: versioned mode refuses
// Config.Legacy before it plans (V9).
func (f *foldedSource) readLegacy(context.Context, []LegacyLedger) ([]legacySource, error) {
	return nil, nil
}

// canonicalise has no engine to ask, and for a predicate needs none: the
// folded text is what a definition rendered, as the declared one is, never
// what an engine reprinted, so two that differ are two definitions. A
// default's rewrite is not measured (V10).
func (f *foldedSource) canonicalise(_ context.Context, o owned, live catalog.Snapshot) (canonical, error) {
	out := canonical{predicates: map[predicatePair]predicateVerdict{}, folded: true, byHand: func(t schema.Table, s schema.Setting) bool {
		return f.setByHand(f.key(t.Schema, t.Name), saidObject{s.Of, s.Object}, s.Name)
	}}
	comparePredicates(out, f.engine, func(t schema.Table, declared, folded string) (catalog.PredicateMatch, string) {
		if m, _ := catalog.PredicatesByText(t, declared, folded); m == catalog.PredicateSame {
			return m, ""
		}
		return catalog.PredicateDifferent, ""
	}, o, live)
	return out, nil
}

// read is the catalogue of the named tables, as catalog.Read returns it: a
// name given bare is in the default schema and reads back qualified; a
// table no owner's tables hold is absent.
func (f *foldedSource) read(_ context.Context, names []string) (catalog.Snapshot, error) {
	all := f.catalogue()
	snap := catalog.Snapshot{DefaultSchema: f.defaultSchema, Tables: map[string]catalog.Table{}}
	if f.engine == render.DialectPostgres {
		snap.Extensions = map[string]catalog.Extension{}
		for n, x := range f.extensions {
			snap.Extensions[n] = x
		}
	}
	for _, n := range names {
		sch, name, ok := strings.Cut(n, ".")
		if !ok {
			sch, name = "", n
		}
		if t, ok := all[f.key(sch, name)]; ok {
			snap.Tables[n] = t
		}
	}
	return snap, nil
}

// referencing is every other table the files hold a foreign key of to table.
func (f *foldedSource) referencing(_ context.Context, table string) ([]string, error) {
	var out []string
	for _, t := range f.catalogue() {
		if !strings.EqualFold(t.Name, table) && slices.ContainsFunc(t.ForeignKeys, func(fk schema.ForeignKey) bool { return refersTo(fk, table) }) {
			out = append(out, t.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// relations is who holds each of names in the folded catalogue, keyed as
// catalog.Relations keys them: a table under its name, and an index, its
// key's on Postgres included, under its own. Nil on MySQL, whose index
// names are per table.
func (f *foldedSource) relations(_ context.Context, names []string) (map[string]catalog.Relation, error) {
	if len(names) == 0 || !sharesNamespace(f.engine) {
		return nil, nil
	}
	all := catalog.Snapshot{DefaultSchema: f.defaultSchema, Tables: f.catalogue()}
	ns := namespace{engine: f.engine, defaultSchema: f.defaultSchema}.with(all)
	out := map[string]catalog.Relation{}
	for _, n := range names {
		sch, name, ok := strings.Cut(n, ".")
		if !ok {
			sch, name = "", n
		}
		if h, ok := ns.holder(sch, name); ok {
			out[n] = catalog.Relation{Schema: h.schema, Name: h.name, Kind: h.kind, Table: h.table}
		}
	}
	return out, nil
}

// key is a table's key in the folded catalogue, its schema resolved.
func (f *foldedSource) key(sch, name string) string {
	if sch == "" {
		sch = f.defaultSchema
	}
	return sch + "." + name
}

// sortedKeys is m's keys, sorted.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// describedTable is t as the engine's catalogue reads back the table its
// description created, in the form the planner's comparers read it, so a
// description compared with its own reading differs in nothing.
func describedTable(engine, defaultSchema string, t schema.Table) catalog.Table {
	sch := t.Schema
	if sch == "" {
		sch = defaultSchema
	}
	reads := catalogReads[engine]
	lt := catalog.Table{
		Schema: sch, Name: t.Name, Charset: t.Charset, Collation: t.Collation, EstimatedRows: estimateNotRead,
		PrimaryKey: slices.Clone(t.PrimaryKey), PrimaryKeyCollations: slices.Clone(t.PrimaryKeyCollations),
		Indexes: namedIndexes(engine, t), EngineIndexes: slices.Clone(t.EngineIndexes),
		Checks: slices.Clone(t.Checks),
	}
	if reads.comments {
		lt.Comment = t.Comment
	}
	if engine == render.DialectSQLite {
		lt.Collation = catalog.SQLiteDefaultCollation
	}
	if engine == render.DialectPostgres && len(t.PrimaryKey) > 0 {
		lt.PrimaryKeyName = derivedKeyName(t.Name)
	}
	for _, c := range t.Columns {
		lt.Columns = append(lt.Columns, describedColumn(engine, defaultSchema, t, c))
	}
	for _, fk := range t.ForeignKeys {
		fk.Columns, fk.RefColumns = slices.Clone(fk.Columns), slices.Clone(fk.RefColumns)
		if !strings.Contains(fk.RefTable, ".") {
			fk.RefTable = defaultSchema + "." + fk.RefTable
		}
		fk.OnDelete, fk.OnUpdate = catalog.NormalAction(fk.OnDelete), catalog.NormalAction(fk.OnUpdate)
		lt.ForeignKeys = append(lt.ForeignKeys, fk)
	}
	return lt
}

// describedColumn is column c of t as the engine's catalogue reads it.
func describedColumn(engine, defaultSchema string, t schema.Table, c schema.Column) catalog.Column {
	spelling := declaredType(engine, c)
	lc := catalog.Column{Name: c.Name, Type: spelling, ColumnType: spelling, Nullable: declaredNullable(engine, t, c)}
	switch engine {
	case render.DialectMySQL:
		if strings.EqualFold(spelling, "boolean") {
			lc.ColumnType = "tinyint(1)"
		}
		lc.Type, _, _ = strings.Cut(lc.ColumnType, "(")
	case render.DialectSQLite:
		lc.ColumnType = ""
	}
	reads := catalogReads[engine]
	if c.Default != "" && c.Identity == schema.IdentityNone && c.Generated.Expr == "" {
		d := c.Default
		lc.Default = &d
	}
	if reads.comments {
		lc.Comment = c.Comment
	}
	if reads.generated {
		lc.Generated = c.Generated
	}
	if reads.identity {
		lc.Identity = c.Identity
		if c.Identity != schema.IdentityNone && engine == render.DialectPostgres {
			lc.Nullable = false
		}
	}
	if reads.collations {
		lc.Collation = c.Collation
		if engine == render.DialectSQLite && lc.Collation == "" {
			lc.Collation = catalog.SQLiteDefaultCollation
		}
		lc.CollationVisible = collationVisible(engine, defaultSchema, c)
	}
	return lc
}

// namedIndexes is t's indexes with the name the engine gives an unnamed one,
// which on MySQL, the one engine a run accepts one on (checkNamed), is its
// first column's, numbered from _2 when that is taken on the table.
func namedIndexes(engine string, t schema.Table) []schema.Index {
	out := make([]schema.Index, len(t.Indexes))
	taken := map[string]bool{}
	for _, ix := range t.Indexes {
		taken[ix.Name] = true
	}
	for i, ix := range t.Indexes {
		ix.Columns, ix.Orders, ix.Collations = slices.Clone(ix.Columns), slices.Clone(ix.Orders), slices.Clone(ix.Collations)
		ix.Include = slices.Clone(ix.Include)
		if ix.Name == "" && engine == render.DialectMySQL && len(ix.Columns) > 0 {
			name := ix.Columns[0]
			for n := 2; taken[name]; n++ {
				name = ix.Columns[0] + "_" + strconv.Itoa(n)
			}
			ix.Name, taken[name] = name, true
		}
		out[i] = ix
	}
	return out
}

// addDependents fills every table's dependents from the folded tables: its
// indexes, its key's index on Postgres, its checks by the columns their
// predicates name, its own foreign keys, and every foreign key of another
// table referencing it, ordered as catalog.Read orders them.
func addDependents(engine string, tables map[string]catalog.Table) {
	for k, t := range tables {
		var deps []catalog.Dependent
		for _, ix := range t.Indexes {
			if engine == render.DialectSQLite && isSQLiteAutoIndex(ix.Name) {
				// A constraint's, which goes with its column there.
				continue
			}
			for _, c := range slices.Concat(ix.Columns, ix.Include) {
				deps = append(deps, catalog.Dependent{Column: c, Kind: catalog.DependentIndex, Table: k, Name: ix.Name})
			}
		}
		for _, ix := range t.EngineIndexes {
			deps = append(deps, catalog.Dependent{Kind: catalog.DependentIndex, Table: k, Name: ix.Name})
		}
		if t.PrimaryKeyName != "" {
			for _, c := range t.PrimaryKey {
				deps = append(deps, catalog.Dependent{Column: c, Kind: catalog.DependentIndex, Table: k, Name: t.PrimaryKeyName})
			}
		}
		for _, ch := range t.Checks {
			if engine == render.DialectSQLite {
				// SQLite's catalogue reads none, and a check goes with
				// its column there (dropTarget.sqliteRebuild).
				break
			}
			for _, c := range t.Columns {
				if namesColumn(ch.Expr, c.Name) {
					deps = append(deps, catalog.Dependent{Column: c.Name, Kind: catalog.DependentCheck, Table: k, Name: ch.Name})
				}
			}
		}
		for _, fk := range t.ForeignKeys {
			if engine == render.DialectSQLite {
				// As a check does.
				break
			}
			for _, c := range fk.Columns {
				deps = append(deps, catalog.Dependent{Column: c, Kind: catalog.DependentForeignKey, Table: k, Name: fk.Name})
			}
		}
		for ok, other := range tables {
			for _, fk := range other.ForeignKeys {
				if fk.RefTable != k || ok == k {
					continue
				}
				for _, c := range fk.RefColumns {
					deps = append(deps, catalog.Dependent{Column: c, Kind: catalog.DependentForeignKey, Table: ok, Name: fk.Name})
				}
			}
		}
		slices.SortFunc(deps, func(a, b catalog.Dependent) int {
			return cmp.Or(strings.Compare(a.Column, b.Column), strings.Compare(string(a.Kind), string(b.Kind)), strings.Compare(a.Table, b.Table), strings.Compare(a.Name, b.Name))
		})
		t.Dependents = slices.Compact(deps)
		tables[k] = t
	}
}

// namesColumn reports whether expr names the column name, quoted or as a
// whole word: how a folded check is found to depend on a column, where a
// catalogue reads the dependency.
func namesColumn(expr, name string) bool {
	return regexp.MustCompile(`(^|[^A-Za-z0-9_])` + regexp.QuoteMeta(name) + `($|[^A-Za-z0-9_])`).MatchString(expr)
}
