package migrate

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// What a definition says of a table or an object of it that schema's types have
// no field for, and what the database has of the same thing, are settings
// (schema.Setting), compared here by one rule for all of them: a setting the
// definition states and the database has otherwise is a difference, and so is one
// the database has that the definition stated before and no longer does. One the
// database has that no definition ever stated is an undeclared object's case: it
// is reported and left in place. What an index is, its keys and the rest of
// indexFact, is no such case, since an index that says nothing of its predicate
// is one with none: there the difference is judged both ways.
//
// A difference is a change where a plan can make it in place or by building the
// object again, and everything else is told: refused when the definition changed
// it since the owner's recorded state, or when the plan is made from files,
// where nobody reads a report; reported on each start otherwise, so a database
// an older release left different, which never compared it, still starts.
//
// Postgres and MySQL print an expression in their own words. Postgres is asked
// whether two are one, as for a partial index's predicate; where no engine can
// say, a definition that changed since the recorded state is the change, as for
// a check on MySQL.

// settingUnread is the setting of an object, in a catalogue folded from files,
// whose settings no file says: one a Go step made.
const settingUnread = ""

// indexFacts are the settings that say what an index is, without the number of
// the key each is about.
var indexFacts = []string{
	schema.SettingKey, schema.SettingKeyOrder, schema.SettingKeyCollation, schema.SettingKeyOpClass, schema.SettingKeyPrefix,
	schema.SettingKeyParameter, schema.SettingInclude, schema.SettingUnique, schema.SettingNullsNotDistinct,
	schema.SettingPredicate, schema.SettingKind, schema.SettingMethod,
}

// settingKind is a setting's name without what it is about: "operator class of
// key" of "operator class of key 2", "storage parameter" of "storage parameter
// fillfactor".
func settingKind(name string) string {
	for _, k := range []string{schema.SettingStorageParameter, schema.SettingKeyParameter, schema.SettingOption} {
		if strings.HasPrefix(name, k+" ") {
			return k
		}
	}
	if i := strings.LastIndexByte(name, ' '); i > 0 {
		if _, err := strconv.Atoi(name[i+1:]); err == nil {
			return name[:i]
		}
	}
	return name
}

// keptSettings is settings without the ones that say nothing of what the engine
// has: InnoDB makes a B-tree of any MySQL index, whatever method its statement
// names, and keeps an index's KEY_BLOCK_SIZE only in a compressed table.
func keptSettings(engine string, settings []schema.Setting) []schema.Setting {
	if engine != render.DialectMySQL || slices.ContainsFunc(settings, func(s schema.Setting) bool { return s.Name == schema.SettingEngine && !s.Default }) {
		return settings
	}
	compressed := slices.ContainsFunc(settings, func(s schema.Setting) bool {
		return s.Of == schema.SettingOfTable && (s.Name == schema.SettingRowFormat && s.Value == "COMPRESSED" || s.Name == schema.SettingOption+" key_block_size")
	})
	return slices.DeleteFunc(slices.Clone(settings), func(s schema.Setting) bool {
		return s.Name == schema.SettingMethod || s.Name == schema.SettingKeyBlockSize && !compressed
	})
}

// settingsOf is the settings of one object among settings, by name.
func settingsOf(settings []schema.Setting, of schema.SettingOf, object string) map[string]schema.Setting {
	out := map[string]schema.Setting{}
	for _, s := range settings {
		if s.Of == of && s.Object == object {
			out[s.Name] = s
		}
	}
	return out
}

// settingDifference is one setting a definition and the database have
// otherwise, an empty value being none.
type settingDifference struct {
	name           string
	declared, live string
	// changed is true when the definition changed it since the owner's
	// recorded state.
	changed bool
}

// String is d for a detail, a refusal or a report.
func (d settingDifference) String() string {
	return fmt.Sprintf("%s: live %s, declared %s", d.name, defaultText(d.live), defaultText(d.declared))
}

// settingTexts is every difference of ds, in order.
func settingTexts(ds []settingDifference) string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.String()
	}
	return strings.Join(out, "; ")
}

// objectSettings compares the settings of one object of the table being
// compared, its name in the database being live, and returns what differs, by
// name. path is the object's, for what is reported: what the database has and no
// definition states, and an expression nothing could compare.
func (p *planner) objectSettings(t schema.Table, lt catalog.Table, of schema.SettingOf, name, live, path string) []settingDifference {
	return p.compareSettings(t, lt, of, name, path, settingsOf(keptSettings(p.engine, lt.Settings), of, live))
}

// compareSettings is objectSettings with the database's settings given.
func (p *planner) compareSettings(t schema.Table, lt catalog.Table, of schema.SettingOf, name, path string, live map[string]schema.Setting) []settingDifference {
	declared := settingsOf(keptSettings(p.engine, t.Settings), of, name)
	recorded := p.prev.settings[settingsPath(tablePath(t), of, name)]
	names := slices.Sorted(maps.Keys(declared))
	if _, unread := live[settingUnread]; unread || lt.SettingsUnread != "" {
		// What the database has is not known, so the definition is compared
		// with the one recorded.
		return slices.DeleteFunc(p.sinceRecorded(names, declared, recorded), func(d settingDifference) bool { return !d.changed })
	}
	for n, s := range live {
		if _, ok := declared[n]; !ok && !s.Default {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	var out []settingDifference
	for _, n := range names {
		d, states := declared[n]
		l, has := live[n]
		was, recordedIt := recorded[n]
		diff := settingDifference{name: n, declared: d.Value, live: l.Value, changed: recordedIt && !(states && p.sameValue(n, was, d.Value))}
		switch {
		case states && has:
			if p.sameSetting(t, lt, path, n, d.Value, l.Value, was) {
				continue
			}
		case states:
			if d.Default {
				continue
			}
		case n == schema.SettingTablespace:
			// Where a table is kept is its operator's.
			continue
		case !recordedIt && !p.ofAPlan(t, l) && !slices.Contains(indexFacts, settingKind(n)):
			p.leftSetting(path, n, l.Value)
			continue
		}
		out = append(out, diff)
	}
	return out
}

// ofAPlan reports whether a definition is known to have stated the setting s
// the files hold of t: every one but what a hand-written migration set. Of a
// database only the recorded state says.
func (p *planner) ofAPlan(t schema.Table, s schema.Setting) bool {
	return p.canon.folded && !p.canon.byHand(t, s)
}

// sinceRecorded is the declared settings as differences from the recorded ones.
func (p *planner) sinceRecorded(names []string, declared map[string]schema.Setting, recorded map[string]string) []settingDifference {
	var out []settingDifference
	for _, n := range names {
		was, ok := recorded[n]
		out = append(out, settingDifference{name: n, declared: declared[n].Value, live: was, changed: ok && !p.sameValue(n, was, declared[n].Value)})
	}
	return out
}

// leftSetting reports a setting the database has and no definition states.
func (p *planner) leftSetting(path, name, value string) {
	why := "left in place"
	if p.engine == render.DialectSQLite {
		why += " until a change needs the table rebuilt, which leaves it out"
	}
	p.report(path, fmt.Sprintf("the database has the %s %s and no definition states one; %s", name, value, why))
}

// sameSetting reports whether a declared and a live value of setting name are
// one, was being the recorded one, empty for none.
func (p *planner) sameSetting(t schema.Table, lt catalog.Table, path, name, declared, live, was string) bool {
	if p.sameValue(name, declared, live) {
		return true
	}
	d, l, ok := p.comparableTexts(lt, name, declared, live)
	if !ok {
		return false
	}
	switch m, why := p.canon.predicate(t, d, l); {
	case m == catalog.PredicateSame:
		return true
	case m == catalog.PredicateDifferent || p.canon.folded:
		return false
	case was != "":
		return p.sameValue(name, was, declared)
	default:
		p.report(path, fmt.Sprintf("taken as it is without comparing its %s (%s): live %s, declared %s; check it by eye", name, why, live, declared))
		return true
	}
}

// comparableTexts is a declared and a live value of setting name as two
// predicates the engine compares, false for a setting that is no expression. A
// key is one under IS NOT NULL, as a generated column is, and a key that is a
// column is the column's name quoted.
func (p *planner) comparableTexts(lt catalog.Table, name, declared, live string) (d, l string, ok bool) {
	switch settingKind(name) {
	case schema.SettingPredicate, schema.SettingExclusion, schema.SettingPartitionBy:
		return declared, live, true
	case schema.SettingKey:
		return keyPredicate(p.engine, lt, declared), keyPredicate(p.engine, lt, live), true
	}
	return "", "", false
}

// keyPredicate is a key of an index on lt as a predicate.
func keyPredicate(engine string, lt catalog.Table, key string) string {
	if slices.ContainsFunc(lt.Columns, func(c catalog.Column) bool { return c.Name == key }) {
		key = quotedIn(engine, key)
	}
	return generatedPredicate(key)
}

// quotedIn is a name as engine's statements quote it.
func quotedIn(engine, name string) string {
	if engine == render.DialectMySQL {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// sameValue reports whether two values of setting name mean one thing to the
// engine, whatever their spelling.
func (p *planner) sameValue(name, a, b string) bool {
	if a == b {
		return true
	}
	switch settingKind(name) {
	case schema.SettingStorageParameter, schema.SettingKeyParameter:
		if x, ok := switchValue(a); ok {
			if y, ok := switchValue(b); ok {
				return x == y
			}
		}
		x, errA := strconv.ParseFloat(a, 64)
		y, errB := strconv.ParseFloat(b, 64)
		return errA == nil && errB == nil && x == y || strings.EqualFold(a, b)
	case schema.SettingCompression, schema.SettingParser:
		return strings.EqualFold(a, b)
	case schema.SettingOnUpdate:
		return currentTimestamp(a) == currentTimestamp(b)
	case schema.SettingInherits:
		return p.inDefaultSchema(a) == p.inDefaultSchema(b)
	case schema.SettingExclusion, schema.SettingPartitionBy:
		return bareText(a) == bareText(b)
	}
	return false
}

// switchValue is the value of a parameter that is on or off.
func switchValue(s string) (on, ok bool) {
	switch strings.ToLower(s) {
	case "on", "true", "yes":
		return true, true
	case "off", "false", "no":
		return false, true
	}
	return false, false
}

// currentTimestamp is the value of MySQL's ON UPDATE under one of the names it
// has for the time.
func currentTimestamp(s string) string {
	name, precision, _ := strings.Cut(s, "(")
	switch strings.TrimSpace(name) {
	case "NOW", "LOCALTIME", "LOCALTIMESTAMP":
		name = "CURRENT_TIMESTAMP"
	}
	return strings.TrimSpace(name) + strings.TrimSuffix(precision, ")")
}

// inDefaultSchema is a list of tables with the default schema's left bare.
func (p *planner) inDefaultSchema(list string) string {
	names := strings.Split(list, ", ")
	for i, n := range names {
		names[i] = strings.TrimPrefix(n, p.live.DefaultSchema+".")
	}
	return strings.Join(names, ", ")
}

// bareText is a clause without its quotes and spaces, and in one case: how two
// spellings of one exclusion or partitioning are told from two.
func bareText(s string) string {
	return strings.ToLower(strings.NewReplacer(`"`, "", "`", "", " ", "", "\n", "", "\t", "").Replace(s))
}

// tellSettings is the differences of object no plan changes, why: see the top
// of this file. object is what a recorded state declares, path what the finding
// names.
func (p *planner) tellSettings(object string, ds []settingDifference, why string) {
	if len(ds) == 0 {
		return
	}
	if !p.prev.declares(object) && !p.canon.folded {
		p.adopting(object, settingTexts(ds))
		return
	}
	if p.canon.folded || slices.ContainsFunc(ds, func(d settingDifference) bool { return d.changed }) {
		p.refuse(object, fmt.Sprintf("%s; %s: change the database by hand or in a hand-written migration, or declare what it has", settingTexts(ds), why), nil)
		return
	}
	p.report(object, fmt.Sprintf("%s; %s, so it is left as it is", settingTexts(ds), why))
}

// alterSettings plans ChangeAlterSetting of the object at path, by the
// statements build writes, or refuses it when they do not build.
func (p *planner) alterSettings(path string, table sqlb.Table, ds []settingDifference, effect Effect, check checks, build func() (ddl.Script, error)) {
	script, err := build()
	if err != nil {
		p.refuse(path, fmt.Sprintf("%s (%s) does not build: %v", ChangeAlterSetting, settingTexts(ds), err), nil)
		return
	}
	p.constraintChanges = append(p.constraintChanges, change{
		owner: p.o.c.Owner, kind: RowChange, changeKind: ChangeAlterSetting, path: path, table: table.Qualified(p.cfg.Dialect),
		effect: effect, generation: int64(p.o.c.Generation), detail: ChangeAlterSetting.String() + "; " + settingTexts(ds), script: script, check: check,
	})
}

// splitSettings is the differences of ds is holds for, and the others.
func splitSettings(ds []settingDifference, is func(settingDifference) bool) (these, others []settingDifference) {
	for _, d := range ds {
		if is(d) {
			these = append(these, d)
		} else {
			others = append(others, d)
		}
	}
	return these, others
}

// ofKind is a filter of splitSettings: the settings of one of kinds.
func ofKind(kinds ...string) func(settingDifference) bool {
	return func(d settingDifference) bool { return slices.Contains(kinds, settingKind(d.name)) }
}

// storageParameters is what a Postgres SET gives and a RESET takes away to make
// ds, each a storage parameter.
func storageParameters(ds []settingDifference) (set []pg.StorageParameter, reset []string) {
	for _, d := range ds {
		name := strings.TrimPrefix(d.name, schema.SettingStorageParameter+" ")
		if d.declared == "" {
			reset = append(reset, name)
		} else {
			set = append(set, pg.TextParameter(name, d.declared))
		}
	}
	return set, reset
}

// postgresIndexStorage is ALTER INDEX ... SET and RESET making ds.
func postgresIndexStorage(ix pg.Index, ds []settingDifference) (ddl.Script, error) {
	set, reset := storageParameters(ds)
	var out ddl.Script
	if len(set) > 0 {
		s, err := pg.AlterIndex(ix).SetStorage(set[0], set[1:]...).Build()
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	if len(reset) > 0 {
		s, err := pg.AlterIndex(ix).ResetStorage(reset[0], reset[1:]...).Build()
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	return out, nil
}

// compareTableSettings compares what the table itself and its primary key are.
func (p *planner) compareTableSettings(t ownedTable, lt catalog.Table) {
	tp, tr := tablePath(t.desc), tableRef(t.desc)
	if lt.SettingsUnread != "" && !p.canon.folded {
		p.report(tp, "what SHOW CREATE TABLE prints could not be read, so the table's options, its indexes' and its columns' are not compared: "+lt.SettingsUnread)
	}
	ds := p.objectSettings(t.desc, lt, schema.SettingOfTable, "", "", tp)
	key := p.objectSettings(t.desc, lt, schema.SettingOfPrimaryKey, "", "", tp)
	switch p.engine {
	case render.DialectSQLite:
		for _, d := range ds {
			effect := EffectAdditive
			if d.name == schema.SettingStrict && d.declared != "" {
				// A release from before it may write a value of another type.
				effect = EffectBreaking
			}
			p.rebuildSetting(tp, "", d, effect)
		}
		for _, d := range key {
			p.rebuildSetting(tp, "primary key ", d, EffectAdditive)
		}
		return
	case render.DialectPostgres:
		storage, others := splitSettings(ds, ofKind(schema.SettingStorageParameter))
		if ds = others; len(storage) > 0 {
			p.alterSettings(tp, tr, storage, EffectAdditive, nil, func() (ddl.Script, error) {
				clauses := make([]pg.AlterClause, len(storage))
				for i, d := range storage {
					clauses[i] = ddl.NewAlterClause[pg.Dialect](func(a *render.Args) string {
						name := a.Dialect().QuoteIdent(strings.TrimPrefix(d.name, schema.SettingStorageParameter+" "))
						if d.declared == "" {
							return "RESET (" + name + ")"
						}
						return "SET (" + name + " = " + a.Literal(d.declared) + ")"
					})
				}
				return pg.AlterTable(tr).Clause(clauses[0], clauses[1:]...).Build()
			})
		}
		storage, key = splitSettings(key, ofKind(schema.SettingStorageParameter))
		if len(storage) > 0 {
			name := lt.PrimaryKeyName
			if name == "" {
				name = derivedKeyName(t.desc.Name)
			}
			p.alterSettings(tp, tr, storage, EffectAdditive, nil, func() (ddl.Script, error) {
				return postgresIndexStorage(pg.Index{Schema: t.desc.Schema, Name: name}, storage)
			})
		}
	}
	for i := range key {
		key[i].name = "primary key " + key[i].name
	}
	p.tellSettings(tp, slices.Concat(ds, key), "what a table or its primary key is beside its columns is not changed by a plan")
	if p.engine == render.DialectPostgres {
		p.compareExclusions(t, lt)
	}
}

// rebuildSetting plans a difference SQLite makes by rebuilding the table, whose
// own statement says all it is.
func (p *planner) rebuildSetting(path, of string, d settingDifference, effect Effect) {
	if p.prev.declares(path) || p.canon.folded {
		p.needRebuild(ChangeAlterSetting, path, of+d.String(), effect, nil)
		return
	}
	p.adopting(path, of+d.String())
}

// exclusions is the names of the exclusion constraints t declares.
func exclusions(t schema.Table) []string {
	var out []string
	for _, s := range t.Settings {
		if s.Of == schema.SettingOfConstraint && s.Name == schema.SettingExclusion {
			out = append(out, s.Object)
		}
	}
	return out
}

// compareExclusions compares the declared exclusion constraints, which are in no
// list of a description, with the database's: told, since no plan adds one or
// changes one.
func (p *planner) compareExclusions(t ownedTable, lt catalog.Table) {
	tp := tablePath(t.desc)
	for _, name := range exclusions(t.desc) {
		ds := p.objectSettings(t.desc, lt, schema.SettingOfConstraint, name, name, tp)
		for i := range ds {
			ds[i].name = "constraint " + quote(name) + " " + ds[i].name
		}
		p.tellSettings(tp, ds, "an exclusion constraint is not added or changed by a plan")
	}
}

// compareColumnSettings compares the settings of column c, retyped being true
// when the plan changes its type, which on Postgres gives it the new type's
// storage and compression.
func (p *planner) compareColumnSettings(t ownedTable, lt catalog.Table, c schema.Column, cp string, retyped bool) {
	live := settingsOf(lt.Settings, schema.SettingOfColumn, c.Name)
	if retyped && p.engine == render.DialectPostgres {
		delete(live, schema.SettingStorage)
		delete(live, schema.SettingCompression)
	}
	ds := p.compareSettings(t.desc, lt, schema.SettingOfColumn, c.Name, cp, live)
	switch p.engine {
	case render.DialectSQLite:
		for _, d := range ds {
			p.rebuildSetting(cp, "", d, EffectAdditive)
		}
	case render.DialectMySQL:
		for _, d := range ds {
			p.needModify(columnDifference{kind: ChangeAlterSetting, what: d.String(), effect: EffectAdditive})
		}
	default:
		can, others := splitSettings(ds, ofKind(schema.SettingStorage, schema.SettingCompression))
		if len(can) > 0 {
			tr := tableRef(t.desc)
			p.alterSettings(cp, tr, can, EffectAdditive, nil, func() (ddl.Script, error) {
				var clauses []pg.AlterClause
				for _, d := range can {
					clauses = append(clauses, ddl.NewAlterClause[pg.Dialect](func(a *render.Args) string {
						value := "DEFAULT"
						switch {
						case d.declared != "" && d.name == schema.SettingCompression:
							value = a.Dialect().QuoteIdent(d.declared)
						case d.declared != "":
							value = d.declared
						}
						return "ALTER COLUMN " + a.Dialect().QuoteIdent(c.Name) + " SET " + strings.ToUpper(d.name) + " " + value
					}))
				}
				return pg.AlterTable(tr).Clause(clauses[0], clauses[1:]...).Build()
			})
		}
		p.tellSettings(cp, others, "it is not changed by a plan")
	}
}

// otherColumnSettings is the settings the live column lc of lt has beside the
// ones named stated: what a statement restating the column would drop, and
// nobody asked to. Where SHOW CREATE TABLE could not be read it is what the
// catalogue's own columns say.
func otherColumnSettings(lt catalog.Table, lc catalog.Column, stated []string) string {
	if lt.SettingsUnread != "" {
		return lc.Unmodelled
	}
	var out []string
	for _, s := range lt.Settings {
		if s.Of == schema.SettingOfColumn && s.Object == lc.Name && s.Name != settingUnread && !slices.Contains(stated, s.Name) {
			out = append(out, s.Name+" "+s.Value)
		}
	}
	return strings.Join(out, ", ")
}

// statedColumnSettings is the names of the settings a statement restating
// column from t's declaration states, and of the ones it takes away because the
// owner stated them before: in its recorded state, or in the files the database
// lt is folded from.
func (p *planner) statedColumnSettings(t schema.Table, lt catalog.Table, column string) []string {
	names := slices.Collect(maps.Keys(settingsOf(t.Settings, schema.SettingOfColumn, column)))
	names = slices.AppendSeq(names, maps.Keys(p.prev.settings[settingsPath(tablePath(t), schema.SettingOfColumn, column)]))
	if p.canon.folded {
		for name, s := range settingsOf(lt.Settings, schema.SettingOfColumn, column) {
			if p.ofAPlan(t, s) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// runtimeParameters are the storage parameters of a Postgres index that say how
// the server works on it from now on, and nothing of the pages it has: ALTER
// INDEX changes all there is to them. Any other, a fillfactor, is in the pages,
// so the index is built again.
var runtimeParameters = []string{"fastupdate", "gin_pending_list_limit", "autosummarize"}

// compareIndexSettings compares what a declared index is beside what
// schema.Index says, live being the database's, and plans what differs: c is
// the change that replaces the index, its why filled here.
func (p *planner) compareIndexSettings(t ownedTable, c indexChange, tp string, ds []settingDifference) {
	if len(ds) == 0 {
		return
	}
	tr := tableRef(t.desc)
	storage := ofKind(schema.SettingStorageParameter)
	declared := p.canon.folded || p.declaresIndex(tp, c.name, c.path)
	switch p.engine {
	case render.DialectPostgres:
		if c.held != nil {
			can, others := splitSettings(ds, storage)
			p.postgresIndexSettings(c.path, tr, c.name, can)
			p.tellIndexSettings(c, tp, others, "the database has it as a UNIQUE constraint, whose index is not replaced under its name")
			return
		}
		runtime := func(d settingDifference) bool {
			return storage(d) && slices.Contains(runtimeParameters, strings.TrimPrefix(d.name, schema.SettingStorageParameter+" "))
		}
		if _, others := splitSettings(ds, runtime); len(others) == 0 {
			p.postgresIndexSettings(c.path, tr, c.name, ds)
			return
		}
	case render.DialectMySQL:
		_, _, err := carriedIndex[mysql.Dialect](t.def, c.name, false)
		visibility, others := splitSettings(ds, ofKind(schema.SettingInvisible))
		if len(visibility) > 0 && (len(others) == 0 || err != nil) {
			name := c.live
			p.alterSettings(c.path, tr, visibility, EffectAdditive, nil, func() (ddl.Script, error) {
				clause := mysql.SetIndexVisible(mysql.Index{Name: name})
				if visibility[0].declared != "" {
					clause = mysql.SetIndexInvisible(mysql.Index{Name: name})
				}
				return mysql.AlterTable(tr).Clause(clause).Build()
			})
			ds = others
		}
		if err != nil {
			p.tellIndexSettings(c, tp, ds, "it is a key written inside CREATE TABLE, which cannot be built under a temporary name beside the old one")
			return
		}
	case render.DialectSQLite:
		if c.held != nil {
			for _, d := range ds {
				if !declared {
					p.adopting(c.path, d.String())
					continue
				}
				p.needRebuild(ChangeAlterSetting, c.path, d.String(), EffectBreaking, nil)
			}
			return
		}
	}
	switch {
	case len(ds) == 0:
	case !declared:
		p.adopting(c.path, settingTexts(ds))
	default:
		c.kind, c.why = ChangeReplaceIndex, settingTexts(ds)
		p.planIndex(c)
	}
}

// tellIndexSettings is tellSettings for an index, which a recorded state may
// declare under either word for one.
func (p *planner) tellIndexSettings(c indexChange, tp string, ds []settingDifference, why string) {
	for _, path := range []string{c.path, tp + " index " + quote(c.name), tp + " engine_index " + quote(c.name)} {
		if p.prev.declares(path) {
			p.tellSettings(path, ds, why)
			return
		}
	}
	p.tellSettings(c.path, ds, why)
}

// postgresIndexSettings plans ALTER INDEX ... SET and RESET of the index named
// name for ds, each a storage parameter.
func (p *planner) postgresIndexSettings(path string, table sqlb.Table, name string, ds []settingDifference) {
	if len(ds) == 0 {
		return
	}
	p.alterSettings(path, table, ds, EffectAdditive, nil, func() (ddl.Script, error) {
		return postgresIndexStorage(pg.Index{Schema: table.Schema, Name: name}, ds)
	})
}

// columnIndexFacts is the live index li, every key of it a column, as the
// settings an index with an expression key has: what an index declared with a
// column written as an expression, which the engine keeps as the column, is
// compared with.
func columnIndexFacts(engine string, lt catalog.Table, li schema.Index) map[string]schema.Setting {
	out := map[string]schema.Setting{}
	set := func(name, value string, is bool) {
		if value != "" {
			out[name] = schema.Setting{Of: schema.SettingOfIndex, Object: li.Name, Name: name, Value: value, Default: is}
		}
	}
	yes := func(b bool) string {
		if b {
			return "true"
		}
		return ""
	}
	for i, c := range li.Columns {
		n := " " + strconv.Itoa(i+1)
		set(schema.SettingKey+n, c, false)
		if i < len(li.Orders) {
			set(schema.SettingKeyOrder+n, schema.KeyOrderText(li.Orders[i]), false)
		}
		if i < len(li.Collations) {
			own := slices.ContainsFunc(lt.Columns, func(lc catalog.Column) bool { return lc.Name == c && strings.EqualFold(lc.Collation, li.Collations[i]) })
			set(schema.SettingKeyCollation+n, li.Collations[i], own)
		}
		oc := opClassAt(li, i)
		set(schema.SettingKeyOpClass+n, oc.Name, oc.Default)
	}
	set(schema.SettingInclude, strings.Join(li.Include, ", "), false)
	set(schema.SettingUnique, yes(li.Unique), false)
	set(schema.SettingNullsNotDistinct, yes(li.NullsNotDistinct), false)
	set(schema.SettingPredicate, li.Where, false)
	set(schema.SettingMethod, li.Method, li.Method == defaultMethod || engine != render.DialectPostgres)
	return out
}

// compareColumnKeys compares the index c names, declared with an expression
// among its keys, with the live li, whose keys are all columns: one the
// declaration writes in parentheses, with its collation there or after them, is
// the column with that collation.
func (p *planner) compareColumnKeys(t ownedTable, lt catalog.Table, li schema.Index, c indexChange, tp string) {
	desc := t.desc
	desc.Settings = slices.Clone(desc.Settings)
	for i, s := range desc.Settings {
		key, collation, ok := strings.Cut(s.Value, " COLLATE ")
		if s.Of != schema.SettingOfIndex || s.Object != c.name || settingKind(s.Name) != schema.SettingKey || !ok {
			continue
		}
		desc.Settings[i].Value = sqlUnquoted(key)
		s.Name = schema.SettingKeyCollation + strings.TrimPrefix(s.Name, schema.SettingKey)
		s.Value = sqlUnquoted(collation)
		desc.Settings = append(desc.Settings, s)
	}
	live := settingsOf(lt.Settings, schema.SettingOfIndex, c.name)
	maps.Copy(live, columnIndexFacts(p.engine, lt, li))
	p.compareIndexSettings(t, c, tp, p.compareSettings(desc, lt, schema.SettingOfIndex, c.name, c.path, live))
}

// compareConstraintSettings compares what a declared foreign key or check is
// beside what its description says, live being its name in the database.
func (p *planner) compareConstraintSettings(t ownedTable, lt catalog.Table, c constraintChange, live string) {
	ds := p.objectSettings(t.desc, lt, schema.SettingOfConstraint, c.name, live, c.path)
	if len(ds) == 0 {
		return
	}
	tr := tableRef(t.desc)
	switch {
	case p.engine == render.DialectSQLite:
		for _, d := range ds {
			effect := EffectAdditive
			if d.declared == "" && d.name == schema.SettingDeferrable {
				// A release from before it may write the rows in an order
				// only a deferred key allows.
				effect = EffectBreaking
			}
			p.rebuildSetting(c.path, "", d, effect)
		}
	case !p.prev.declares(c.path) && !p.canon.folded:
		p.adopting(c.path, settingTexts(ds))
	case p.engine == render.DialectMySQL && c.check != nil:
		// NOT ENFORCED is all a check there has.
		con, enforced := mysql.TableConstraint{Table: tr, Name: c.name}, ds[0].declared == ""
		effect, check, clause := EffectAdditive, checks(nil), mysql.SetCheckNotEnforced(con)
		if enforced {
			effect, check, clause = EffectBreaking, p.rowsCheck(c), mysql.SetCheckEnforced(con)
		}
		p.alterSettings(c.path, tr, ds, effect, check, func() (ddl.Script, error) { return mysql.AlterTable(tr).Clause(clause).Build() })
	case p.engine == render.DialectPostgres && c.check != nil:
		c.kind, c.why = ChangeReplaceCheck, settingTexts(ds)
		p.planConstraint(c)
	case p.engine == render.DialectPostgres:
		deferral, others := splitSettings(ds, ofKind(schema.SettingDeferrable))
		if len(deferral) > 0 {
			effect, clause := EffectBreaking, pg.AlterConstraint(pg.TableConstraint{Table: tr, Name: c.name}).NotDeferrable()
			switch deferral[0].declared {
			case "INITIALLY DEFERRED":
				effect, clause = EffectAdditive, clause.Deferrable(pg.InitiallyDeferred)
			case "INITIALLY IMMEDIATE":
				effect, clause = EffectAdditive, clause.Deferrable(pg.InitiallyImmediate)
			}
			p.alterSettings(c.path, tr, deferral, effect, nil, func() (ddl.Script, error) { return pg.AlterTable(tr).Clause(clause).Build() })
		}
		p.tellSettings(c.path, others, "a foreign key is not changed in place: declare the new one under a new name")
	default:
		p.tellSettings(c.path, ds, "a foreign key is not changed in place: declare the new one under a new name")
	}
}

// notEnforced reports whether t declares the check named name NOT ENFORCED.
func notEnforced(t schema.Table, name string) bool {
	_, ok := settingsOf(t.Settings, schema.SettingOfConstraint, name)[schema.SettingNotEnforced]
	return ok
}

// enginePredicates is, for each index t declares that schema.Index has no place
// for, the expressions of it and of the live index of its name that only the
// engine can compare, as pairs of predicates.
func enginePredicates(engine string, t schema.Table, lt catalog.Table) [][2][]string {
	var out [][2][]string
	for _, s := range t.Settings {
		kind := settingKind(s.Name)
		if s.Of != schema.SettingOfIndex || kind != schema.SettingKey && kind != schema.SettingPredicate {
			continue
		}
		live := settingsOf(lt.Settings, s.Of, s.Object)
		if i := slices.IndexFunc(lt.Indexes, func(ix schema.Index) bool { return ix.Name == s.Object }); i >= 0 {
			live = columnIndexFacts(engine, lt, lt.Indexes[i])
		}
		l, ok := live[s.Name]
		switch {
		case !ok || l.Value == s.Value:
		case kind == schema.SettingKey:
			out = append(out, [2][]string{{keyPredicate(engine, lt, s.Value)}, {keyPredicate(engine, lt, l.Value)}})
		default:
			out = append(out, [2][]string{{s.Value}, {l.Value}})
		}
	}
	return out
}
