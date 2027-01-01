package migrate

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/schema"
)

// The settings of a table's objects in a state, in the catalogue a rename hint
// is read against, and in the table another owner extends.

// writeSettings writes what t's definition says of the table and its objects
// that has no field of its own, one line each at the table's path, naming the
// object and the setting:
//
//	table "widgets" setting ["index" "widgets_name_idx" "storage parameter fillfactor" "70"]
//	table "widgets" setting ["column" "body" "storage" "EXTERNAL"]
//	table "widgets" setting ["" "" "persistence" "UNLOGGED"]
//
// A table that states none writes no such line, which is why comparing settings
// moved no encoding of one; one that says what the engine has anyway writes none
// for it (keptSettings).
func writeSettings(e *encoder, path, engine string, t schema.Table) {
	var lines []string
	for _, s := range keptSettings(engine, t.Settings) {
		if !s.Default {
			lines = append(lines, listText([]string{string(s.Of), s.Object, s.Name, s.Value}))
		}
	}
	slices.Sort(lines)
	for _, l := range slices.Compact(lines) {
		e.line(path, "setting", l)
	}
}

// decodeSetting reads the value of a setting line.
func decodeSetting(value string) (schema.Setting, error) {
	v, err := decodeList(value)
	if err == nil && len(v) != 4 {
		err = fmt.Errorf("a setting of %d parts: %q", len(v), value)
	}
	if err != nil {
		return schema.Setting{}, err
	}
	return schema.Setting{Of: schema.SettingOf(v[0]), Object: v[1], Name: v[2], Value: v[3]}, nil
}

// settingsPath is where a recorded state keeps the settings of an object of the
// table at tp.
func settingsPath(tp string, of schema.SettingOf, object string) string {
	switch of {
	case schema.SettingOfTable:
		return tp
	case schema.SettingOfPrimaryKey:
		return tp + " " + string(of)
	}
	return tp + " " + string(of) + " " + quote(object)
}

// hintWords are the words a rename hint's path may have for an object of a kind
// of setting.
var hintWords = map[schema.SettingOf][]string{
	schema.SettingOfColumn:     {"column"},
	schema.SettingOfIndex:      {"index", "engine_index"},
	schema.SettingOfConstraint: {"foreign_key", "check", "index"},
}

// addSetting records one setting of the table at tp.
func (r *recordedState) addSetting(tp string, s schema.Setting) {
	if r.settings == nil {
		r.settings = map[string]map[string]string{}
	}
	path := settingsPath(tp, s.Of, s.Object)
	if r.settings[path] == nil {
		r.settings[path] = map[string]string{}
	}
	r.settings[path][s.Name] = s.Value
	r.settingTables = append(r.settingTables, recordedSetting{table: tp, setting: s})
}

// recordedSetting is one setting line of a state, as it was read: what a rename
// and a move write again under another name.
type recordedSetting struct {
	table   string
	setting schema.Setting
}

// moveSettings is the settings of r read through h, as recordedState.renamed
// reads its other paths: each under the name its object has now, and a column
// its value names too. move is the renamed path of a path.
func (r recordedState) moveSettings(out *recordedState, h hints, move func(string) string) {
	for _, rs := range r.settingTables {
		tp, s := move(rs.table), rs.setting
		for _, word := range hintWords[s.Of] {
			to, ok := strings.CutPrefix(move(rs.table+" "+word+" "+quote(s.Object)), tp+" "+word+" ")
			if name, err := strconv.Unquote(to); ok && err == nil && name != s.Object {
				s.Object = name
				break
			}
		}
		for now, olds := range h.objectsFrom {
			to, ok := strings.CutPrefix(now, tp+" column ")
			if !ok {
				continue
			}
			to, err := strconv.Unquote(to)
			for _, old := range olds {
				if from, errOld := strconv.Unquote(strings.TrimPrefix(old, tp+" column ")); err == nil && errOld == nil {
					s.Value = renamedInSetting(s, from, to, quote(to))
				}
			}
		}
		out.addSetting(tp, s)
	}
}

// renamedInSetting is the value of s with column from named to, quoted in an
// expression as quoted.
func renamedInSetting(s schema.Setting, from, to, quoted string) string {
	switch settingKind(s.Name) {
	case schema.SettingKey:
		if s.Value == from {
			return to
		}
		return renameInCheck(s.Value, from, quoted)
	case schema.SettingPredicate, schema.SettingExclusion:
		return renameInCheck(s.Value, from, quoted)
	case schema.SettingPartitionBy:
		return renameInCheck(s.Value, from, to)
	case schema.SettingInclude, schema.SettingOnDeleteColumns:
		names := strings.Split(s.Value, ", ")
		renamed(names, from, to)
		return strings.Join(names, ", ")
	}
	return s.Value
}

// renameColumnInSettings renames column from to to, quoted as quoted, in
// settings, in place.
func renameColumnInSettings(settings []schema.Setting, from, to, quoted string) {
	for i, s := range settings {
		if s.Of == schema.SettingOfColumn && s.Object == from {
			settings[i].Object = to
		}
		settings[i].Value = renamedInSetting(s, from, to, quoted)
	}
}

// renameObjectInSettings renames an object of one of kinds in settings, in
// place.
func renameObjectInSettings(settings []schema.Setting, from, to string, kinds ...schema.SettingOf) {
	for i, s := range settings {
		if s.Object == from && slices.Contains(kinds, s.Of) {
			settings[i].Object = to
		}
	}
}

// keepSettings is the settings of lt of the objects keep is true for
// (keepObjects): one of the table or its primary key is its owner's, which
// keep answers for the kind "table".
func keepSettings(lt catalog.Table, keep func(kind, name string) bool) []schema.Setting {
	return slices.DeleteFunc(slices.Clone(lt.Settings), func(s schema.Setting) bool {
		switch s.Of {
		case schema.SettingOfColumn:
			return !keep("column", s.Object)
		case schema.SettingOfIndex:
			return !keep("index", s.Object)
		case schema.SettingOfConstraint:
			return !keep("check", s.Object)
		}
		return !keep("table", "")
	})
}
