package enginetest

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// What becomes of a generated column from one release to the next, by Auto and
// by files: added, computed otherwise, retired, computed from a renamed
// column, and on a table another change rebuilds.

// readCode is column of row 1 of prefix_widgets.
func readCode(t *testing.T, db *sql.DB, prefix, column string) string {
	t.Helper()
	var got sql.NullString
	if err := db.QueryRow(fmt.Sprintf("SELECT %s FROM %s_widgets WHERE id = 1", column, prefix)).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got.String
}

// eachStorage runs fn with a generated column virtual and stored, once on
// Postgres, whose fixture stores it.
func eachStorage(t *testing.T, e autoEngine, fn func(t *testing.T, stored bool)) {
	for _, stored := range []bool{false, true} {
		if stored || e.name != render.DialectPostgres {
			t.Run(map[bool]string{false: "virtual", true: "stored"}[stored], func(t *testing.T) { fn(t, stored) })
		}
	}
}

// TestGenerated_Added adds a generated column to a filled table, computed
// from a column of the same release declared after it. On SQLite it was never
// added and nothing said so.
func TestGenerated_Added(t *testing.T) {
	eachAutoEngine(t, "gna", func(t *testing.T, e autoEngine, _ *sql.DB) {
		eachStorage(t, e, func(t *testing.T, stored bool) {
			second := releaseSpec{
				gen: []releaseGenerated{
					{"code", sqlb.Upper(nameCol("gna")), stored},
					{"label", sqlb.Lower(sqlb.Col[string](widgetsT("gna"), "size")), stored},
				},
				cols: []ddl.ColumnSpec{textCol(e, "gna", "size", "XL")},
			}
			db := takeReleases(t, e, "gna", releasesConfig{fill: fmt.Sprintf(fillTwo, "gna")},
				[]migrate.Contribution{gearAt(e, "gna", 1, releaseSpec{})}, []migrate.Contribution{gearAt(e, "gna", 2, second)})
			if a, b := readCode(t, db, "gna", "code"), readCode(t, db, "gna", "label"); a != "BOLT" || b != "xl" {
				t.Errorf("computed %q and %q, want BOLT and xl", a, b)
			}
		})
	})
}

// changeGenerated changes a generated column's expression, with an index on
// it, on the engine named. It was ignored without a word.
func changeGenerated(t *testing.T, engine, prefix string) {
	e := autoEngines()[engine]
	eachStorage(t, e, func(t *testing.T, stored bool) {
		at := func(gen int, expr sqlb.Expr[string]) []migrate.Contribution {
			return []migrate.Contribution{gearAt(e, prefix, gen, releaseSpec{
				gen: []releaseGenerated{{"code", expr, stored}}, keys: []releaseKey{{name: prefix + "_code", kind: uniqueIndex, cols: []string{"code"}}},
			})}
		}
		db := takeReleases(t, e, prefix, releasesConfig{fill: "INSERT INTO " + prefix + "_widgets (id, name) VALUES (1, 'Bolt'), (2, 'Nut')"},
			at(1, sqlb.Upper(nameCol(prefix))), at(2, sqlb.Lower(nameCol(prefix))), at(3, sqlb.Coalesce(nameCol(prefix), sqlb.Literal[string]("'none'"))))
		if got := readCode(t, db, prefix, "code"); got != "Bolt" {
			t.Errorf("computed %q, want Bolt", got)
		}
	})
}

func TestChangeAlterGenerated_Postgres(t *testing.T) {
	changeGenerated(t, render.DialectPostgres, "gnb")
}
func TestChangeAlterGenerated_SQLite(t *testing.T) { changeGenerated(t, render.DialectSQLite, "gnb") }
func TestChangeAlterGenerated_MySQL(t *testing.T)  { changeGenerated(t, render.DialectMySQL, "gnb") }

// TestGenerated_StorageChanges declares a virtual column stored and back:
// SQLite's rebuild makes it, and the others, which have no statement for it,
// are refused.
func TestGenerated_StorageChanges(t *testing.T) {
	eachAutoEngine(t, "gnc", func(t *testing.T, e autoEngine, _ *sql.DB) {
		if e.name == render.DialectPostgres {
			t.Skip("Postgres 17 has stored columns only")
		}
		at := func(gen int, stored bool) []migrate.Contribution {
			return []migrate.Contribution{gearAt(e, "gnc", gen, releaseSpec{gen: []releaseGenerated{{"code", sqlb.Upper(nameCol("gnc")), stored}}})}
		}
		rc := releasesConfig{fill: fmt.Sprintf(fillTwo, "gnc")}
		if e.name == render.DialectMySQL {
			refuseRelease(t, e, "gnc", rc, at(1, false), at(2, true), "code", "virtual", "stored", "dropped and added")
			return
		}
		db := takeReleases(t, e, "gnc", rc, at(1, false), at(2, true), at(3, false))
		if got := readCode(t, db, "gnc", "code"); got != "BOLT" {
			t.Errorf("computed %q, want BOLT", got)
		}
	})
}

// TestGenerated_AddedByHand is a stored column a person added to a filled
// SQLite table before the release that declares it, virtual, since ADD COLUMN
// takes no stored one: the release stores it, the rows as they were, and the
// next start finds nothing to do. One that computes something else is refused.
func TestGenerated_AddedByHand(t *testing.T) {
	ctx := t.Context()
	e := autoEngines()[render.DialectSQLite]
	for expr, refused := range map[string]bool{`upper("name")`: false, `UPPER(name)`: false, `(upper(name))`: false, `lower("name")`: true} {
		db := e.open(t)
		dropAutoTables(t, e, db, "gni")
		cfg := autoConfig(e, "gni")
		if _, err := migrate.Auto(ctx, db, cfg, gearAt(e, "gni", 1, releaseSpec{})); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, fmt.Sprintf(fillTwo, "gni"))
		mustExec(t, db, "ALTER TABLE gni_widgets ADD COLUMN code TEXT GENERATED ALWAYS AS ("+expr+") VIRTUAL")
		next := gearAt(e, "gni", 2, releaseSpec{gen: []releaseGenerated{{"code", sqlb.Upper(nameCol("gni")), true}}})
		before := readCode(t, db, "gni", "code")
		_, err := migrate.Auto(ctx, db, cfg, next)
		if refused {
			if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "adopting it") {
				t.Fatalf("%s: %v, want the adoption refused", expr, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var text string
		if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE name = 'gni_widgets'").Scan(&text); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "STORED") || readCode(t, db, "gni", "code") != before {
			t.Errorf("the column computes %q, was %q, in\n%s", readCode(t, db, "gni", "code"), before, text)
		}
		if res, err := migrate.Auto(ctx, db, cfg, next); err != nil || len(res.Applied) != 0 {
			t.Errorf("the next start: %v, applied\n%s", err, res.Applied.Text())
		}
	}
}

// TestGenerated_BecomesOrdinary refuses a generated column declared without
// its expression, and the other way round: neither keeps what the column
// means. SQLite passed both in silence.
func TestGenerated_BecomesOrdinary(t *testing.T) {
	eachAutoEngine(t, "gnd", func(t *testing.T, e autoEngine, _ *sql.DB) {
		plain := releaseSpec{cols: []ddl.ColumnSpec{shortText(e, ddl.Column(sqlb.Col[string](widgetsT("gnd"), "code"))).Nullable()}}
		computed := releaseSpec{gen: []releaseGenerated{{"code", sqlb.Upper(nameCol("gnd")), true}}}
		rc := releasesConfig{fill: fmt.Sprintf(fillTwo, "gnd")}
		for _, c := range [][2]releaseSpec{{plain, computed}, {computed, plain}} {
			refuseRelease(t, e, "gnd", rc, []migrate.Contribution{gearAt(e, "gnd", 1, c[0])}, []migrate.Contribution{gearAt(e, "gnd", 2, c[1])}, "code", "not generated", "dropped and added")
		}
	})
}

// TestGenerated_Retired retires a generated column, alone and with the column
// it is computed from, beside a check, which SQLite makes by a rebuild: kept,
// it goes on computing, and with AllowDrop it is dropped, before its source.
// On SQLite it stayed for ever and refused every later rebuild.
func TestGenerated_Retired(t *testing.T) {
	eachAutoEngine(t, "gne", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("gne")
		eachStorage(t, e, func(t *testing.T, stored bool) {
			size := textCol(e, "gne", "a_size", "XL")
			label := releaseGenerated{"label", sqlb.Lower(sqlb.Col[string](w, "a_size")), stored}
			first := []migrate.Contribution{gearAt(e, "gne", 1, releaseSpec{cols: []ddl.ColumnSpec{size}, gen: []releaseGenerated{label}})}
			check := []releaseCheck{{"gne_named", sqlb.NotEq(nameCol("gne"), "")}}
			alone := []migrate.Contribution{retire(gearAt(e, "gne", 2, releaseSpec{cols: []ddl.ColumnSpec{size}, checks: check}), migrate.RetireColumn(w, "label"))}
			both := []migrate.Contribution{retire(gearAt(e, "gne", 2, releaseSpec{checks: check}), migrate.RetireColumn(w, "a_size"), migrate.RetireColumn(w, "label"))}
			// The kept columns stand in the way of nothing later either.
			later := []migrate.Contribution{retire(gearAt(e, "gne", 3, releaseSpec{cols: []ddl.ColumnSpec{textCol(e, "gne", "shade", "red")}}),
				migrate.RetireColumn(w, "a_size"), migrate.RetireColumn(w, "label"), migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "gne_named"}))}
			fill := fmt.Sprintf(fillTwo, "gne")
			for name, second := range map[string][]migrate.Contribution{"alone": alone, "with its source": both} {
				t.Run(name+", kept", func(t *testing.T) {
					db := takeReleases(t, e, "gne", releasesConfig{fill: fill, keep: true}, first, second, later)
					if got := readCode(t, db, "gne", "label"); got != "xl" {
						t.Errorf("the kept column computes %q, want xl", got)
					}
					mustExec(t, db, "INSERT INTO gne_widgets (id, name) VALUES (3, 'pin')")
				})
				t.Run(name+", dropped", func(t *testing.T) {
					db := takeReleases(t, e, "gne", releasesConfig{fill: fill}, first, second, later)
					if text := tableText(t, e, db, "gne_widgets"); strings.Contains(text, `"label"`) {
						t.Errorf("the retired column is there:\n%s", text)
					}
				})
			}
		})
	})
}

// TestGenerated_SourceRetiredAlone retires a column a declared generated one
// is computed from: refused, on SQLite before anything runs.
func TestGenerated_SourceRetiredAlone(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	w := widgetsT("gnf")
	label := releaseGenerated{"label", sqlb.Lower(sqlb.Col[string](w, "size")), false}
	other := releaseGenerated{"label", sqlb.Lower(nameCol("gnf")), false}
	first := []migrate.Contribution{gearAt(e, "gnf", 1, releaseSpec{cols: []ddl.ColumnSpec{textCol(e, "gnf", "size", "XL")}, gen: []releaseGenerated{label}})}
	at := func(gen releaseGenerated) []migrate.Contribution {
		return []migrate.Contribution{retire(gearAt(e, "gnf", 2, releaseSpec{gen: []releaseGenerated{gen}}), migrate.RetireColumn(w, "size"))}
	}
	rc := releasesConfig{fill: fmt.Sprintf(fillTwo, "gnf")}
	refuseRelease(t, e, "gnf", rc, first, at(label), "size", `generated column "label"`)
	// Computed from another column in the same release, the source goes.
	db := takeReleases(t, e, "gnf", rc, first, at(other))
	if got := readCode(t, db, "gnf", "label"); got != "bolt" {
		t.Errorf("computed %q, want bolt", got)
	}
}

// TestGenerated_SourceRenamed renames the column a generated one is computed
// from: the engine rewrites the expression, and the renamed text is not read
// as another. MySQL refuses to rename it and the run stops there.
func TestGenerated_SourceRenamed(t *testing.T) {
	eachAutoEngine(t, "gng", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("gng")
		title := sqlb.Col[string](w, "title")
		first := []migrate.Contribution{gearAt(e, "gng", 1, releaseSpec{gen: []releaseGenerated{{"code", sqlb.Upper(nameCol("gng")), true}}})}
		at := func(gen int, expr sqlb.Expr[string]) []migrate.Contribution {
			c := gearAt(e, "gng", gen, releaseSpec{named: "title", gen: []releaseGenerated{{"code", expr, true}}})
			c.Renames = append(c.Renames, migrate.RenameColumn(title, "name"))
			return []migrate.Contribution{c}
		}
		if e.name == render.DialectMySQL {
			db := freshAutoDB(t, e, "gng")
			if _, err := migrate.Auto(t.Context(), db, autoConfig(e, "gng"), first...); err != nil {
				t.Fatal(err)
			}
			if _, err := migrate.Auto(t.Context(), db, autoConfig(e, "gng"), at(2, sqlb.Upper(title))...); err == nil || !strings.Contains(err.Error(), "generated column dependency") {
				t.Errorf("renaming the source: %v", err)
			}
			return
		}
		db := takeReleases(t, e, "gng", releasesConfig{fill: fmt.Sprintf(fillTwo, "gng")}, first, at(2, sqlb.Upper(title)), at(3, sqlb.Lower(title)))
		if got := readCode(t, db, "gng", "code"); got != "bolt" {
			t.Errorf("computed %q, want bolt", got)
		}
		// Renamed and computed otherwise in one release.
		db = takeReleases(t, e, "gng", releasesConfig{fill: fmt.Sprintf(fillTwo, "gng")}, first, at(2, sqlb.Lower(title)))
		if got := readCode(t, db, "gng", "code"); got != "bolt" {
			t.Errorf("renamed and changed at once, computed %q, want bolt", got)
		}
	})
}

// TestGenerated_BesideAnotherOwner rebuilds a SQLite table for a change of the
// column another owner adds to it: the table's own generated column is
// written as it is, and as declared when it changes in the same release.
func TestGenerated_BesideAnotherOwner(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	at := func(gen int, expr sqlb.Expr[string], grade string) []migrate.Contribution {
		return []migrate.Contribution{
			gearAt(e, "gnh", gen, releaseSpec{gen: []releaseGenerated{{"code", expr, false}}}),
			gradesAt(e, "gnh", gen, []ddl.ColumnSpec{textCol(e, "gnh", "grade", grade)}),
		}
	}
	upper, lower := sqlb.Upper(nameCol("gnh")), sqlb.Lower(nameCol("gnh"))
	db := takeReleases(t, e, "gnh", releasesConfig{fill: fmt.Sprintf(fillTwo, "gnh")}, at(1, upper, "a"), at(2, upper, "b"), at(3, lower, "c"), at(4, upper, "c"))
	if got := readCode(t, db, "gnh", "code"); got != "BOLT" {
		t.Errorf("computed %q, want BOLT", got)
	}
}

// TestGenerated_ChangedOutside changes a generated column's expression by
// hand: SQLite's next run puts the declared one back, Postgres reports it.
func TestGenerated_ChangedOutside(t *testing.T) {
	for engine, by := range map[string][]string{
		render.DialectPostgres: {"ALTER TABLE gni_widgets ALTER COLUMN code SET EXPRESSION AS (lower(name))"},
		render.DialectSQLite:   {"ALTER TABLE gni_widgets DROP COLUMN code", "ALTER TABLE gni_widgets ADD COLUMN code TEXT AS (lower(name))"},
	} {
		t.Run(engine, func(t *testing.T) {
			e := autoEngines()[engine]
			db := freshAutoDB(t, e, "gni")
			cs := gearAt(e, "gni", 1, releaseSpec{gen: []releaseGenerated{{"code", sqlb.Upper(nameCol("gni")), false}}})
			if _, err := migrate.Auto(t.Context(), db, autoConfig(e, "gni"), cs); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, fmt.Sprintf(fillTwo, "gni"))
			for _, q := range by {
				mustExec(t, db, q)
			}
			res, err := migrate.Auto(t.Context(), db, autoConfig(e, "gni"), cs)
			if err != nil {
				t.Fatal(err)
			}
			if engine == render.DialectSQLite {
				if got := readCode(t, db, "gni", "code"); got != "BOLT" || len(res.Applied) != 1 {
					t.Errorf("computed %q after %s, want BOLT", got, res.Applied.Text())
				}
				return
			}
			said := false
			for _, f := range res.Findings {
				said = said || strings.Contains(f.String(), "outside the definitions")
			}
			if !said || len(res.Applied) != 0 {
				t.Errorf("findings %v, applied %s", res.Findings, res.Applied.Text())
			}
		})
	}
}
