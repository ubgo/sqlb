package migrate

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/schema"
)

// What the files say of a table and its objects that no field of schema's types
// holds (schema.Setting) is read from their statements, which is what the
// database has whether contrib/migrate compared settings when a file was
// written or not: a CREATE says all an object has, an ALTER what it changes. A
// state op says what its owner's definitions state, so a setting line of it is
// taken over a statement the fold cannot read, a Go step or a DO block, and one
// its owner's state before had and it does not is gone. An object no file says
// anything of, one a Go step made, is unread (settingUnread), and a plan
// compares its definition with the recorded one.
//
// What a hand-written migration sets is nobody's definition's, so it is kept
// apart (byHand): a plan leaves it in place when no definition states it, as
// Auto leaves what was set on a database by hand.

// saidObject is a table, its primary key or an object of it.
type saidObject struct {
	of   schema.SettingOf
	name string
}

// saidSettings is what the files say of each object of each table, by the
// table's key (foldedSource.key); an object with no settings is one that
// states none.
type saidSettings map[string]map[saidObject][]schema.Setting

// clone is s as its own.
func (s saidSettings) clone() saidSettings {
	out := maps.Clone(s)
	for k, objects := range out {
		out[k] = maps.Clone(objects)
	}
	return out
}

// set records all an object has.
func (s saidSettings) set(key string, o saidObject, settings []schema.Setting) {
	if s[key] == nil {
		s[key] = map[saidObject][]schema.Setting{}
	}
	s[key][o] = slices.Clone(settings)
}

// change takes the settings named gone from an object, and gives it settings.
func (s saidSettings) change(key string, o saidObject, gone []string, settings []schema.Setting) {
	now := slices.DeleteFunc(slices.Clone(s[key][o]), func(have schema.Setting) bool {
		return slices.Contains(gone, have.Name) || slices.ContainsFunc(settings, func(x schema.Setting) bool { return x.Name == have.Name })
	})
	s.set(key, o, append(now, settings...))
}

// rename moves what is said of an object of the table at key to its new name.
func (s saidSettings) rename(key, from, to string, kinds ...schema.SettingOf) {
	for _, of := range kinds {
		settings, ok := s[key][saidObject{of, from}]
		if !ok {
			continue
		}
		settings = slices.Clone(settings)
		renameObjectInSettings(settings, from, to, of)
		delete(s[key], saidObject{of, from})
		s[key][saidObject{of, to}] = settings
	}
}

// The statements that rename a table or an object, or drop a table, which
// schema.ReadStatement leaves to their reader.
var (
	sqlTableRenamed  = regexp.MustCompile(`(?i)^\s*(?:ALTER\s+TABLE|RENAME\s+TABLE)\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?` + sqlTable + `\s+(?:RENAME\s+)?TO\s+` + sqlTable)
	sqlTableDropped  = regexp.MustCompile(`(?i)^\s*DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?` + sqlTable)
	sqlObjectRenamed = regexp.MustCompile(`(?i)\bRENAME\s+(INDEX\s+|KEY\s+|CONSTRAINT\s+|COLUMN\s+)?` + sqlName + `\s+TO\s+` + sqlName)
)

// both calls do with what the files say, and with the part of it said by hand.
func (f *foldedSource) both(do func(s saidSettings)) {
	do(f.said)
	do(f.byHand)
}

// setByHand reports whether the setting named name of an object of the table
// at key is one a hand-written migration set.
func (f *foldedSource) setByHand(key string, o saidObject, name string) bool {
	return slices.ContainsFunc(f.byHand[key][o], func(s schema.Setting) bool { return s.Name == name })
}

// noteSettings records what the statements of script say of the tables'
// objects, byHand when they are not a plan's.
func (f *foldedSource) noteSettings(script ddl.Script, byHand bool) {
	for _, st := range script {
		if s, ok := schema.ReadStatement(f.engine, st.SQL); ok {
			f.noteStated(s, byHand)
		}
		text := sqlSkipped.ReplaceAllStringFunc(st.SQL, func(s string) string {
			if s[0] == '"' {
				return s
			}
			return " "
		})
		if m := sqlTableDropped.FindStringSubmatch(text); m != nil {
			f.both(func(s saidSettings) { delete(s, f.key(sqlUnquoted(m[1]), sqlUnquoted(m[2]))) })
		}
		if m := sqlTableRenamed.FindStringSubmatch(text); m != nil {
			sch := sqlUnquoted(m[1])
			from := f.key(sch, sqlUnquoted(m[2]))
			if m[3] != "" {
				sch = sqlUnquoted(m[3])
			}
			f.both(func(s saidSettings) {
				if objects, ok := s[from]; ok {
					delete(s, from)
					s[f.key(sch, sqlUnquoted(m[4]))] = objects
				}
			})
			continue
		}
		if m := sqlIndexRenamed.FindStringSubmatch(text); m != nil {
			if key, ok := f.saidIndex(sqlUnquoted(m[1]), sqlUnquoted(m[2])); ok {
				f.both(func(s saidSettings) { s.rename(key, sqlUnquoted(m[2]), sqlUnquoted(m[3]), schema.SettingOfIndex) })
			}
			continue
		}
		on := sqlOnTable.FindStringSubmatch(text)
		if on == nil {
			continue
		}
		key := f.key(sqlUnquoted(on[1]), sqlUnquoted(on[2]))
		for _, m := range sqlObjectRenamed.FindAllStringSubmatch(text, -1) {
			from, to := sqlUnquoted(m[2]), sqlUnquoted(m[3])
			switch word := strings.ToUpper(strings.TrimSpace(m[1])); word {
			case "INDEX", "KEY":
				f.both(func(s saidSettings) { s.rename(key, from, to, schema.SettingOfIndex) })
			case "CONSTRAINT":
				f.both(func(s saidSettings) { s.rename(key, from, to, schema.SettingOfConstraint, schema.SettingOfIndex) })
			default:
				f.both(func(s saidSettings) {
					for o, settings := range s[key] {
						settings = slices.Clone(settings)
						renameColumnInSettings(settings, from, to, quotedIn(f.engine, to))
						s[key][o] = settings
					}
					s.rename(key, from, to, schema.SettingOfColumn)
				})
			}
		}
	}
}

// noteStated records what one statement says, byHand or not.
func (f *foldedSource) noteStated(s schema.Stated, byHand bool) {
	key := f.key(s.Schema, s.Table)
	if s.Created {
		f.both(func(said saidSettings) { delete(said, key) })
	}
	for _, o := range s.Objects {
		at := key
		if s.Table == "" {
			found := false
			if at, found = f.saidIndex(s.Schema, o.Name); !found {
				continue
			}
		}
		object := saidObject{o.Of, o.Name}
		f.both(func(said saidSettings) {
			if !o.Alters {
				said.set(at, object, o.Settings)
			} else {
				said.change(at, object, o.Clears, o.Settings)
			}
		})
		if !byHand {
			f.byHand.change(at, object, settingNames(o.Settings), nil)
		}
	}
}

// settingNames is the names of settings.
func settingNames(settings []schema.Setting) []string {
	out := make([]string, len(settings))
	for i, s := range settings {
		out[i] = s.Name
	}
	return out
}

// saidIndex is the key of the table whose index, in schema sch, is named name.
func (f *foldedSource) saidIndex(sch, name string) (string, bool) {
	prefix := f.key(sch, "")
	for key, objects := range f.said {
		if _, ok := objects[saidObject{schema.SettingOfIndex, name}]; ok && strings.HasPrefix(key, prefix) {
			return key, true
		}
	}
	return "", false
}

// settleSettings records what an owner's state op, next after was, says of its
// tables' objects. With whole, next is its definitions, taken to be what the
// database has.
func (f *foldedSource) settleSettings(was, next ownedState, whole bool) {
	type stated struct {
		key string
		o   saidObject
	}
	lines := func(st ownedState) map[stated][]schema.Setting {
		out := map[stated][]schema.Setting{}
		for _, t := range slices.Concat(st.tables, st.extends) {
			for _, s := range t.Settings {
				k := stated{f.key(t.Schema, t.Name), saidObject{s.Of, s.Object}}
				out[k] = append(out[k], s)
			}
		}
		return out
	}
	now := lines(next)
	for k, settings := range lines(was) {
		if _, ok := f.said[k.key][k.o]; ok {
			f.said.change(k.key, k.o, settingNames(settings), nil)
		}
	}
	if whole {
		for i, ts := range [][]schema.Table{next.tables, next.extends} {
			for _, t := range ts {
				for _, o := range saidObjects(f.engine, t, i == 1) {
					f.both(func(s saidSettings) { s.set(f.key(t.Schema, t.Name), o, nil) })
				}
			}
		}
	}
	for k, settings := range now {
		f.said.change(k.key, k.o, nil, settings)
		f.byHand.change(k.key, k.o, settingNames(settings), nil)
	}
}

// saidObjects is every object of t a setting may be of, t holding only an
// extension's when extends.
func saidObjects(engine string, t schema.Table, extends bool) []saidObject {
	var out []saidObject
	if !extends {
		out = append(out, saidObject{}, saidObject{of: schema.SettingOfPrimaryKey})
	}
	for _, c := range t.Columns {
		out = append(out, saidObject{schema.SettingOfColumn, c.Name})
	}
	for _, ix := range namedIndexes(engine, t) {
		out = append(out, saidObject{schema.SettingOfIndex, ix.Name})
	}
	for _, ix := range t.EngineIndexes {
		out = append(out, saidObject{schema.SettingOfIndex, ix.Name})
	}
	for _, fk := range t.ForeignKeys {
		out = append(out, saidObject{schema.SettingOfConstraint, fk.Name})
	}
	for _, c := range t.Checks {
		out = append(out, saidObject{schema.SettingOfConstraint, c.Name})
	}
	for _, name := range exclusions(t) {
		out = append(out, saidObject{schema.SettingOfConstraint, name})
	}
	return out
}

// settingsOf is the settings of the folded table lt at key as its catalogue
// reads them, and for an object no file says anything of that it is unread.
func (f *foldedSource) settingsOf(key string, lt catalog.Table) []schema.Setting {
	said := f.said[key]
	var out []schema.Setting
	for _, settings := range said {
		out = append(out, settings...)
	}
	t := schema.Table{Name: lt.Name, Indexes: lt.Indexes, EngineIndexes: lt.EngineIndexes, ForeignKeys: lt.ForeignKeys, Checks: lt.Checks}
	for _, c := range lt.Columns {
		t.Columns = append(t.Columns, schema.Column{Name: c.Name})
	}
	for _, o := range saidObjects(f.engine, t, false) {
		if _, ok := said[o]; !ok {
			out = append(out, schema.Setting{Of: o.of, Object: o.name, Name: settingUnread})
		}
	}
	return out
}
