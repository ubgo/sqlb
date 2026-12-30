package enginetest

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// What two owners of one table say of one object, by files: the fold holds
// each object once, whoever speaks of it.

const fillTwo = "INSERT INTO %s_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut')"

// TestVersioned_ExtensionRenames renames a column, an index and, where the
// engine has a statement for it, a check an extension declares: Diff planned
// each rename again for ever.
func TestVersioned_ExtensionRenames(t *testing.T) {
	eachAutoEngine(t, "vsa", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("vsa")
		gear := gearAt(e, "vsa", 1, releaseSpec{})
		one := gradesAt(e, "vsa", 1, []ddl.ColumnSpec{textCol(e, "vsa", "grade", "g")}, releaseKey{name: "vsa_by_grade", kind: plainIndex, cols: []string{"grade", "name"}})
		two := gradesAt(e, "vsa", 2, []ddl.ColumnSpec{textCol(e, "vsa", "level", "g")}, releaseKey{name: "vsa_by_level", kind: plainIndex, cols: []string{"level", "name"}})
		two.Renames = []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](w, "level"), "grade"), migrate.RenameIndex(releaseIndex(e, "vsa", releaseKey{name: "vsa_by_level", kind: plainIndex, cols: []string{"level", "name"}}), "vsa_by_grade")}
		three := gradesAt(e, "vsa", 3, []ddl.ColumnSpec{textCol(e, "vsa", "level", "h")}, releaseKey{name: "vsa_by_level", kind: plainIndex, cols: []string{"level"}})
		takeReleases(t, e, "vsa", releasesConfig{fill: fmt.Sprintf(fillTwo, "vsa")}, []migrate.Contribution{gear, one}, []migrate.Contribution{gear, two}, []migrate.Contribution{gear, three})
	})
}

// TestVersioned_OwnerRenamesUnderAnExtension renames the table and the
// column an extension's index is on, both the table owner's.
func TestVersioned_OwnerRenamesUnderAnExtension(t *testing.T) {
	eachAutoEngine(t, "vsb", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("vsb")
		level := func(name string) []releaseKey {
			return []releaseKey{{name: "vsb_by_size", kind: plainIndex, cols: []string{name}}}
		}
		one := []migrate.Contribution{gearAt(e, "vsb", 1, releaseSpec{cols: []ddl.ColumnSpec{textCol(e, "vsb", "size", "s")}}), gradesAt(e, "vsb", 1, nil, level("size")...)}
		two := []migrate.Contribution{gearAt(e, "vsb", 2, releaseSpec{cols: []ddl.ColumnSpec{textCol(e, "vsb", "width", "s")}}), gradesAt(e, "vsb", 2, nil, level("width")...)}
		two[0].Renames = []migrate.Rename{migrate.RenameColumn(sqlb.Col[string](w, "width"), "size")}
		takeReleases(t, e, "vsb", releasesConfig{fill: fmt.Sprintf(fillTwo, "vsb")}, one, two, two)
	})
}

// TestVersioned_OwnerRetiresAGoneExtensions has the table's owner retire
// what an extension no longer in the run had: its column with the index on
// it, or the index alone. The next file dropped each again.
func TestVersioned_OwnerRetiresAGoneExtensions(t *testing.T) {
	eachAutoEngine(t, "vsc", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("vsc")
		grade := []ddl.ColumnSpec{textCol(e, "vsc", "grade", "g")}
		kinds := map[string]releaseKey{
			"plain": {name: "vsc_by_grade", kind: plainIndex, cols: []string{"grade"}}, "unique": {name: "vsc_by_grade", kind: uniqueIndex, cols: []string{"grade", "name"}},
			"lower": {name: "vsc_by_grade", kind: lowerIndex, cols: []string{"name"}},
		}
		for name, key := range kinds {
			for _, column := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s index, column %t", name, column), func(t *testing.T) {
					rs := []migrate.Retirement{migrate.RetireIndex(w, key.name)}
					after := releaseSpec{}
					if column {
						rs = append(rs, migrate.RetireColumn(w, "grade"))
					} else {
						after.cols = grade
					}
					takeReleases(t, e, "vsc", releasesConfig{fill: fmt.Sprintf(fillTwo, "vsc")},
						[]migrate.Contribution{gearAt(e, "vsc", 1, releaseSpec{}), gradesAt(e, "vsc", 1, grade, key)},
						[]migrate.Contribution{retire(gearAt(e, "vsc", 2, after), rs...)},
						[]migrate.Contribution{gearAt(e, "vsc", 3, after)})
				})
			}
		}
	})
}

// TestVersioned_OwnerRetiresAnExtensionsKey has the table's owner retire a
// key the extension, still there, no longer has.
func TestVersioned_OwnerRetiresAnExtensionsKey(t *testing.T) {
	eachAutoEngine(t, "vsd", func(t *testing.T, e autoEngine, _ *sql.DB) {
		grade := []ddl.ColumnSpec{textCol(e, "vsd", "grade", "g")}
		takeReleases(t, e, "vsd", releasesConfig{fill: fmt.Sprintf(fillTwo, "vsd")},
			[]migrate.Contribution{gearAt(e, "vsd", 1, releaseSpec{}), gradesAt(e, "vsd", 1, grade, releaseKey{name: "vsd_by_grade", kind: plainIndex, cols: []string{"grade"}})},
			[]migrate.Contribution{retire(gearAt(e, "vsd", 2, releaseSpec{}), migrate.RetireIndex(widgetsT("vsd"), "vsd_by_grade")), gradesAt(e, "vsd", 2, grade)})
	})
}

// TestVersioned_ColumnChangesHands gives a column of the table to an
// extension and takes it back: the file added a column that is there.
func TestVersioned_ColumnChangesHands(t *testing.T) {
	eachAutoEngine(t, "vse", func(t *testing.T, e autoEngine, _ *sql.DB) {
		grade := []ddl.ColumnSpec{textCol(e, "vse", "grade", "g")}
		key := releaseKey{name: "vse_by_grade", kind: plainIndex, cols: []string{"grade"}}
		with, without := releaseSpec{cols: grade, keys: []releaseKey{key}}, releaseSpec{}
		db := takeReleases(t, e, "vse", releasesConfig{fill: "INSERT INTO vse_widgets (id, name, grade) VALUES (1, 'bolt', 'top')"},
			[]migrate.Contribution{gearAt(e, "vse", 1, with), gradesAt(e, "vse", 1, nil)},
			[]migrate.Contribution{gearAt(e, "vse", 2, without), gradesAt(e, "vse", 2, grade, key)},
			[]migrate.Contribution{gearAt(e, "vse", 3, with), gradesAt(e, "vse", 3, nil)})
		if got := scalarOf(t, db, "SELECT grade FROM vse_widgets"); got != "top" {
			t.Errorf("the column given away and taken back holds %q, want top", got)
		}
	})
}

// TestVersioned_ExpressionIndexRetired retires a unique index over an
// expression as the owner declares a key of another name: no file dropped
// an index the definitions cannot describe.
func TestVersioned_ExpressionIndexRetired(t *testing.T) {
	eachAutoEngine(t, "vsf", func(t *testing.T, e autoEngine, _ *sql.DB) {
		takeReleases(t, e, "vsf", releasesConfig{fill: fmt.Sprintf(fillTwo, "vsf")},
			[]migrate.Contribution{gearAt(e, "vsf", 1, releaseSpec{keys: []releaseKey{{name: "vsf_a", kind: lowerIndex, cols: []string{"name"}}}})},
			[]migrate.Contribution{retire(gearAt(e, "vsf", 2, releaseSpec{keys: []releaseKey{{name: "vsf_b", kind: uniqueConstraint, cols: []string{"name"}}}}), migrate.RetireIndex(widgetsT("vsf"), "vsf_a"))})
	})
}

// TestVersioned_ChangedConditions changes a check's condition and, where the
// engine has one, a partial index's: a file writes both.
func TestVersioned_ChangedConditions(t *testing.T) {
	eachAutoEngine(t, "vsg", func(t *testing.T, e autoEngine, _ *sql.DB) {
		spec := func(not string) releaseSpec {
			s := releaseSpec{checks: []releaseCheck{{"vsg_name", sqlb.NotEq(nameCol("vsg"), not)}}}
			if e.name != render.DialectMySQL {
				s.keys = []releaseKey{{name: "vsg_part", kind: partialIndex, cols: []string{"name"}, not: not}}
			}
			return s
		}
		takeReleases(t, e, "vsg", releasesConfig{fill: fmt.Sprintf(fillTwo, "vsg")},
			[]migrate.Contribution{gearAt(e, "vsg", 1, spec("x"))}, []migrate.Contribution{gearAt(e, "vsg", 2, spec("y"))})
	})
}
