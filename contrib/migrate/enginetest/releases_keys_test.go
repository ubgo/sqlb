package enginetest

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// What becomes of a key from one release to the next, by Auto and by files:
// changed under its own name, renamed, retired, said twice, and on a retired
// column.

// keyKindNames names each kind for a subtest.
var keyKindNames = map[keyKind]string{plainIndex: "index", uniqueIndex: "unique index", uniqueConstraint: "UNIQUE constraint", lowerIndex: "unique index over lower()", partialIndex: "partial unique index"}

// TestKeys_ChangeUnderTheirOwnName declares every kind of key on one column
// as every other kind in the next release, under the same name. Either the
// database ends with the key declared, which what it then refuses shows, or
// both ways refuse the release and say to give the key a new name: a
// constraint's index cannot be swapped where the engine has no statement for
// it. It was passed in silence, made anew on every start, refused as another
// owner's, or failed while it ran.
func TestKeys_ChangeUnderTheirOwnName(t *testing.T) {
	kinds := []keyKind{plainIndex, uniqueIndex, uniqueConstraint, lowerIndex, partialIndex}
	eachAutoEngine(t, "ksa", func(t *testing.T, e autoEngine, _ *sql.DB) {
		for _, from := range kinds {
			for _, to := range kinds {
				if from == to || e.name == render.DialectMySQL && (from == partialIndex || to == partialIndex) {
					continue
				}
				t.Run(keyKindNames[from]+" to "+keyKindNames[to], func(t *testing.T) {
					at := func(gen int, k keyKind) []migrate.Contribution {
						return []migrate.Contribution{gearAt(e, "ksa", gen, releaseSpec{keys: []releaseKey{{name: "ksa_name", kind: k, cols: []string{"name"}}}})}
					}
					rc := releasesConfig{fill: fmt.Sprintf(fillTwo, "ksa")}
					same := from+to == uniqueIndex+uniqueConstraint && from != plainIndex && from != lowerIndex && from != partialIndex
					refused := !same && (e.name == render.DialectPostgres && (from == uniqueConstraint || to == uniqueConstraint) || e.name == render.DialectMySQL && to == uniqueConstraint)
					if refused {
						refuseRelease(t, e, "ksa", rc, at(1, from), at(2, to), "ksa_name", "under a new name")
						return
					}
					db := takeReleases(t, e, "ksa", rc, at(1, from), at(2, to), at(3, to))
					takes := func(id int, name string) bool {
						_, err := db.Exec(fmt.Sprintf("INSERT INTO ksa_widgets (id, name) VALUES (%d, '%s')", id, name))
						return err == nil
					}
					if got, want := takes(3, "bolt"), to == plainIndex; got != want {
						t.Errorf("a second bolt is taken %t, want %t", got, want)
					}
					if e.name != render.DialectMySQL { // whose default collation compares without case
						if got, want := takes(4, "BOLT"), to != lowerIndex; got != want {
							t.Errorf("BOLT beside bolt is taken %t, want %t", got, want)
						}
					}
					if got, want := takes(5, "none") && takes(6, "none"), to == plainIndex || to == partialIndex; got != want {
						t.Errorf("two of none are taken %t, want %t", got, want)
					}
				})
			}
		}
	})
}

// TestKeys_ConstraintChangesColumns changes a UNIQUE constraint's columns
// under its own name: made on SQLite and refused before anything runs on the
// others.
func TestKeys_ConstraintChangesColumns(t *testing.T) {
	eachAutoEngine(t, "ksb", func(t *testing.T, e autoEngine, _ *sql.DB) {
		at := func(gen int, cols ...string) []migrate.Contribution {
			return []migrate.Contribution{gearAt(e, "ksb", gen, releaseSpec{cols: []ddl.ColumnSpec{textCol(e, "ksb", "size", "s")}, keys: []releaseKey{{name: "ksb_key", kind: uniqueConstraint, cols: cols}}})}
		}
		rc := releasesConfig{fill: fmt.Sprintf(fillTwo, "ksb")}
		if e.name != render.DialectSQLite {
			refuseRelease(t, e, "ksb", rc, at(1, "name"), at(2, "name", "size"), "ksb_key", "under a new name")
			return
		}
		db := takeReleases(t, e, "ksb", rc, at(1, "name"), at(2, "name", "size"), at(3, "name", "size"))
		mustExec(t, db, "INSERT INTO ksb_widgets (id, name, size) VALUES (3, 'bolt', 'l')")
	})
}

// constraintText is the CREATE TABLE of prefix_widgets on SQLite, which alone
// says a constraint's name.
func constraintText(t *testing.T, db *sql.DB, prefix string) string {
	t.Helper()
	return scalarOf(t, db, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = '"+prefix+"_widgets'")
}

// TestKeys_ConstraintRenamed renames a UNIQUE constraint with a hint. No file
// could on SQLite, and Auto left the old name in the table without a word.
func TestKeys_ConstraintRenamed(t *testing.T) {
	eachAutoEngine(t, "ksc", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("ksc")
		at := func(gen int, name string) migrate.Contribution {
			return gearAt(e, "ksc", gen, releaseSpec{keys: []releaseKey{{name: name, kind: uniqueConstraint, cols: []string{"name"}}}})
		}
		two := at(2, "ksc_b")
		two.Renames = []migrate.Rename{migrate.RenameConstraint(ddl.TableConstraint{Table: w, Name: "ksc_b"}, "ksc_a")}
		db := takeReleases(t, e, "ksc", releasesConfig{fill: fmt.Sprintf(fillTwo, "ksc")}, []migrate.Contribution{at(1, "ksc_a")}, []migrate.Contribution{two}, []migrate.Contribution{at(3, "ksc_b")})
		if e.name == render.DialectSQLite {
			if text := constraintText(t, db, "ksc"); !strings.Contains(text, `CONSTRAINT "ksc_b" UNIQUE`) || strings.Contains(text, "ksc_a") {
				t.Errorf("the table keeps the old name: %s", text)
			}
		}
	})
}

// TestKeys_ConstraintRetired retires a UNIQUE constraint. With AllowDrop it
// goes, and the rows it refused are taken; SQLite kept it and said nothing.
// Without, it stays, through a rebuild too, and is reported.
func TestKeys_ConstraintRetired(t *testing.T) {
	eachAutoEngine(t, "ksd", func(t *testing.T, e autoEngine, _ *sql.DB) {
		con := ddl.TableConstraint{Table: widgetsT("ksd"), Name: "ksd_key"}
		one := gearAt(e, "ksd", 1, releaseSpec{keys: []releaseKey{{name: "ksd_key", kind: uniqueConstraint, cols: []string{"name"}}}})
		check := releaseSpec{checks: []releaseCheck{{"ksd_name", sqlb.NotEq(nameCol("ksd"), "")}}}
		two := retire(gearAt(e, "ksd", 2, check), migrate.RetireConstraint(con))
		again := "INSERT INTO ksd_widgets (id, name) VALUES (3, 'bolt')"
		db := takeReleases(t, e, "ksd", releasesConfig{fill: fmt.Sprintf(fillTwo, "ksd")}, []migrate.Contribution{one}, []migrate.Contribution{two})
		mustExec(t, db, again)
		db = takeReleases(t, e, "ksd", releasesConfig{fill: fmt.Sprintf(fillTwo, "ksd"), keep: true}, []migrate.Contribution{one}, []migrate.Contribution{two})
		if _, err := db.Exec(again); err == nil {
			t.Error("a run that drops nothing dropped the retired constraint")
		}
		res, err := migrate.Auto(t.Context(), db, autoConfig(e, "ksd"), two)
		if err != nil || !slices.ContainsFunc(res.Findings, func(f migrate.Finding) bool {
			return strings.Contains(f.Object, "ksd_key") && strings.Contains(f.Message, "retired; left in place")
		}) {
			t.Errorf("nothing says the retired constraint is there: %v, %v", res.Findings, err)
		}
	})
}

// TestKeys_ForeignKeyRetired retires a foreign key, whose name SQLite's
// pragmas do not report either.
func TestKeys_ForeignKeyRetired(t *testing.T) {
	eachAutoEngine(t, "kse", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := allowDrop(autoConfig(e, "kse"))
		orders := func(gen int, fk bool) migrate.Contribution {
			o := ordersT("kse")
			id, widget := sqlb.Col[int64](o, "id"), sqlb.Col[int64](o, "widget_id")
			cols := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(widget)}
			if e.name != render.DialectSQLite {
				t.Skip("covered by TestChangeDrop_*: the engine reports the name")
			}
			ct := sqliteddl.CreateTable(o).Columns(cols).Clause(sqliteddl.PrimaryKey(id))
			if fk {
				ct = ct.Clause(sqliteddl.ForeignKey(ddl.TableConstraint{Table: o, Name: "kse_orders_widget"}, sqliteddl.RefPair(widget, sqlb.Col[int64](widgetsT("kse"), "id"))))
			}
			c := migrate.Contribution{Owner: "acme/orders", Generation: gen, After: []string{"acme/widgets"}, Tables: []migrate.Table{ct}}
			if !fk {
				c.Retired = []migrate.Retirement{migrate.RetireConstraint(ddl.TableConstraint{Table: o, Name: "kse_orders_widget"})}
			}
			return c
		}
		widgets := gearAt(e, "kse", 1, releaseSpec{})
		if _, err := migrate.Auto(t.Context(), db, cfg, widgets, orders(1, true)); err != nil {
			t.Fatal(err)
		}
		if _, err := migrate.Auto(t.Context(), db, cfg, widgets, orders(2, false)); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, "INSERT INTO kse_orders (id, widget_id) VALUES (1, 99)")
		emptyPlan(t, db, cfg, widgets, orders(2, false))
	})
}

// TestKeys_SaidTwice declares two UNIQUE constraints on the same columns, one
// of them added later, and one on the primary key's own. SQLite makes one
// index of the two, so every start found the second missing and made the
// table anew.
func TestKeys_SaidTwice(t *testing.T) {
	eachAutoEngine(t, "ksf", func(t *testing.T, e autoEngine, _ *sql.DB) {
		key := func(name string, cols ...string) releaseKey {
			return releaseKey{name: name, kind: uniqueConstraint, cols: cols}
		}
		db := takeReleases(t, e, "ksf", releasesConfig{fill: fmt.Sprintf(fillTwo, "ksf")},
			[]migrate.Contribution{gearAt(e, "ksf", 1, releaseSpec{keys: []releaseKey{key("ksf_a", "name"), key("ksf_b", "name")}})},
			[]migrate.Contribution{gearAt(e, "ksf", 2, releaseSpec{keys: []releaseKey{key("ksf_a", "name"), key("ksf_b", "name"), key("ksf_c", "name")}})})
		if e.name == render.DialectSQLite {
			for _, n := range []string{"ksf_a", "ksf_b", "ksf_c"} {
				if text := constraintText(t, db, "ksf"); !strings.Contains(text, n) {
					t.Errorf("the table has no constraint %s: %s", n, text)
				}
			}
		}
	})
}

// TestKeys_OnARetiredColumn retires a NOT NULL column that a UNIQUE
// constraint is on, which no definition can declare any more: with an index
// added in the same release and nothing dropped, the key stays with its
// column, and with AllowDrop a check retired beside it goes, then the column
// with the key. SQLite refused both releases.
func TestKeys_OnARetiredColumn(t *testing.T) {
	eachAutoEngine(t, "ksg", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("ksg")
		size := shortText(e, ddl.Column(sqlb.Col[string](w, "size")))
		first := releaseSpec{
			cols: []ddl.ColumnSpec{size}, keys: []releaseKey{{name: "ksg_place", kind: uniqueConstraint, cols: []string{"name", "size"}}},
			checks: []releaseCheck{{"ksg_name", sqlb.NotEq(nameCol("ksg"), "")}},
		}
		fill := "INSERT INTO ksg_widgets (id, name, size) VALUES (1, 'bolt', 's'), (2, 'bolt', 'm')"
		index := releaseSpec{keys: []releaseKey{{name: "ksg_by_name", kind: plainIndex, cols: []string{"name"}}}, checks: first.checks}
		t.Run("kept", func(t *testing.T) {
			db := takeReleases(t, e, "ksg", releasesConfig{fill: fill, keep: true}, []migrate.Contribution{gearAt(e, "ksg", 1, first)},
				[]migrate.Contribution{retire(gearAt(e, "ksg", 2, index), migrate.RetireColumn(w, "size"))})
			mustExec(t, db, "INSERT INTO ksg_widgets (id, name) VALUES (3, 'bolt')")
			if _, err := db.Exec("INSERT INTO ksg_widgets (id, name, size) VALUES (4, 'bolt', 'm')"); err == nil {
				t.Error("the key on the kept column is gone")
			}
		})
		t.Run("dropped", func(t *testing.T) {
			con := ddl.TableConstraint{Table: w, Name: "ksg_place"}
			rs := []migrate.Retirement{migrate.RetireColumn(w, "size"), migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "ksg_name"})}
			if e.name != render.DialectSQLite {
				// A drop never cascades there: the key is retired with its
				// column.
				rs = append(rs, migrate.RetireConstraint(con))
			}
			db := takeReleases(t, e, "ksg", releasesConfig{fill: fill}, []migrate.Contribution{gearAt(e, "ksg", 1, first)},
				[]migrate.Contribution{retire(gearAt(e, "ksg", 2, releaseSpec{}), rs...)})
			mustExec(t, db, "INSERT INTO ksg_widgets (id, name) VALUES (3, '')")
		})
	})
}

// TestKeys_FilesNameTheRowsInTheWay applies a file whose key or check the
// rows are against: Up refuses it before anything is changed and names what
// is in the way, as Auto does, a SQLite rebuild too, where the engine's own
// refusal says neither. A key over an expression was refused in the engine's
// words alone.
func TestKeys_FilesNameTheRowsInTheWay(t *testing.T) {
	eachAutoEngine(t, "ksh", func(t *testing.T, e autoEngine, _ *sql.DB) {
		check := func(not string) releaseSpec {
			return releaseSpec{checks: []releaseCheck{{"ksh_ok", sqlb.NotEq(nameCol("ksh"), not)}}}
		}
		for _, c := range []struct {
			name          string
			first, second releaseSpec
			is            error
			says          string
		}{
			{"a new check", releaseSpec{}, check("bolt"), migrate.ErrCheckViolated, "(1)"},
			{"a changed check", check(""), check("bolt"), migrate.ErrCheckViolated, "(1)"},
			{"a UNIQUE constraint", releaseSpec{}, releaseSpec{keys: []releaseKey{{name: "ksh_key", kind: uniqueConstraint, cols: []string{"name"}}}}, migrate.ErrDuplicateKeys, `"nut"`},
			{"a unique index", releaseSpec{}, releaseSpec{keys: []releaseKey{{name: "ksh_key", kind: uniqueIndex, cols: []string{"name"}}}}, migrate.ErrDuplicateKeys, `"nut"`},
			{"a unique index over an expression", releaseSpec{}, releaseSpec{keys: []releaseKey{{name: "ksh_key", kind: lowerIndex, cols: []string{"name"}}}}, migrate.ErrDuplicateKeys, `"nut"`},
			{"an index made a unique one over an expression", releaseSpec{keys: []releaseKey{{name: "ksh_key", kind: plainIndex, cols: []string{"name"}}}}, releaseSpec{keys: []releaseKey{{name: "ksh_key", kind: lowerIndex, cols: []string{"name"}}}}, migrate.ErrDuplicateKeys, `"nut"`},
		} {
			t.Run(c.name, func(t *testing.T) {
				cfg := autoConfig(e, "ksh")
				db := freshAutoDB(t, e, "ksh")
				first, second := []migrate.Contribution{gearAt(e, "ksh", 1, c.first)}, []migrate.Contribution{gearAt(e, "ksh", 2, c.second)}
				dir := migrate.Directory{Engine: migrate.Engine(e.name)}
				dir.Files = append(dir.Files, diffRelease(t, cfg, dir, 0, first))
				if _, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, first...); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, "INSERT INTO ksh_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut'), (3, 'nut')")
				before := tableText(t, e, db, "ksh_widgets")
				dir.Files = append(dir.Files, diffRelease(t, cfg, dir, 1, second))
				_, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, second...)
				if !errors.Is(err, c.is) || !strings.Contains(err.Error(), c.says) {
					t.Errorf("Up: %v, want %v naming %s", err, c.is, c.says)
				}
				if after := tableText(t, e, db, "ksh_widgets"); after != before {
					t.Errorf("a refused file changed\n%s\nto\n%s", before, after)
				}
				db = freshAutoDB(t, e, "ksh")
				if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
					t.Fatal(err)
				}
				mustExec(t, db, "INSERT INTO ksh_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut'), (3, 'nut')")
				if _, err = migrate.Auto(t.Context(), db, cfg, second...); !errors.Is(err, c.is) || !strings.Contains(err.Error(), c.says) {
					t.Errorf("Auto: %v, want %v naming %s", err, c.is, c.says)
				}
			})
		}
	})
}

// liteWidgets is prefix_widgets in SQLite's own terms, with the clauses given
// beside its key.
func liteWidgets(prefix string, gen int, cols []ddl.ColumnSpec, clauses ...ddl.TableClause[sqliteddl.Dialect]) migrate.Contribution {
	w := widgetsT(prefix)
	id := sqlb.Col[int64](w, "id")
	ct := sqliteddl.CreateTable(w).Columns(append([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(nameCol(prefix))}, cols...)).
		Clause(append([]ddl.TableClause[sqliteddl.Dialect]{sqliteddl.PrimaryKey(id)}, clauses...)...)
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{ct}}
}

// TestKeys_SQLiteCarriesAConstraintAsItIs rebuilds a table with a retired
// UNIQUE constraint: it is carried with the collation, the order and the
// conflict action it has, none of which the description of a key says in
// full.
func TestKeys_SQLiteCarriesAConstraintAsItIs(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "ksi")
	cfg := autoConfig(e, "ksi")
	w := widgetsT("ksi")
	size := ddl.Column(sqlb.Col[*string](w, "size"))
	key := sqliteddl.UniqueOn(sqliteddl.Key(nameCol("ksi")).Collate(sqliteddl.NoCase).Desc(), sqliteddl.Key(sqlb.Col[*string](w, "size"))).
		Named(ddl.TableConstraint{Table: w, Name: "ksi_key"}).OnConflict(sqliteddl.OrIgnore)
	if _, err := migrate.Auto(t.Context(), db, cfg, liteWidgets("ksi", 1, []ddl.ColumnSpec{size}, key)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO ksi_widgets (id, name, size) VALUES (1, 'bolt', 's')")
	next := liteWidgets("ksi", 2, []ddl.ColumnSpec{ddl.Column(sqlb.Col[*string](w, "size")).Default(new(string))})
	next.Retired = []migrate.Retirement{migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "ksi_key"})}
	if _, err := migrate.Auto(t.Context(), db, cfg, next); err != nil {
		t.Fatal(err)
	}
	const want = `CONSTRAINT "ksi_key" UNIQUE ("name" COLLATE NOCASE DESC, "size") ON CONFLICT IGNORE`
	if text := constraintText(t, db, "ksi"); !strings.Contains(text, want) {
		t.Errorf("the table holds\n%s\nand not %s", text, want)
	}
	mustExec(t, db, "INSERT INTO ksi_widgets (id, name, size) VALUES (2, 'BOLT', 's')")
	if n := scalarOf(t, db, "SELECT count(*) FROM ksi_widgets"); n != "1" {
		t.Errorf("%s rows: the conflict action is gone", n)
	}
	emptyPlan(t, db, cfg, next)
}

// TestKeys_SQLiteReferencedKeyStays drops a UNIQUE constraint another table
// references, which would leave that table's every write failing with a
// foreign key mismatch: refused, and the key is still there.
func TestKeys_SQLiteReferencedKeyStays(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "ksj")
	cfg := allowDrop(autoConfig(e, "ksj"))
	w := widgetsT("ksj")
	con := ddl.TableConstraint{Table: w, Name: "ksj_key"}
	if _, err := migrate.Auto(t.Context(), db, cfg, liteWidgets("ksj", 1, nil, sqliteddl.Unique(nameCol("ksj")).Named(con))); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TABLE ksj_uses (name TEXT REFERENCES ksj_widgets (name))")
	next := liteWidgets("ksj", 2, nil)
	next.Retired = []migrate.Retirement{migrate.RetireConstraint(con)}
	if _, err := migrate.Auto(t.Context(), db, cfg, next); err == nil {
		t.Error("a key another table references was dropped")
	} else {
		t.Log(err)
	}
	if text := constraintText(t, db, "ksj"); !strings.Contains(text, "ksj_key") {
		t.Errorf("the key is gone: %s", text)
	}
}

// TestKeys_SQLiteForeignKeyRenamed renames a foreign key with a hint.
func TestKeys_SQLiteForeignKeyRenamed(t *testing.T) {
	e := autoEngines()[render.DialectSQLite]
	db := freshAutoDB(t, e, "ksk")
	cfg := autoConfig(e, "ksk")
	w := widgetsT("ksk")
	parent := sqlb.Col[*int64](w, "parent_id")
	at := func(gen int, name string) migrate.Contribution {
		return liteWidgets("ksk", gen, []ddl.ColumnSpec{ddl.Column(parent)},
			sqliteddl.ForeignKey(ddl.TableConstraint{Table: w, Name: name}, sqliteddl.RefPair(parent, sqlb.Nullable(sqlb.Col[int64](w, "id")))))
	}
	if _, err := migrate.Auto(t.Context(), db, cfg, at(1, "ksk_a")); err != nil {
		t.Fatal(err)
	}
	two := at(2, "ksk_b")
	two.Renames = []migrate.Rename{migrate.RenameConstraint(ddl.TableConstraint{Table: w, Name: "ksk_b"}, "ksk_a")}
	if _, err := migrate.Auto(t.Context(), db, cfg, two); err != nil {
		t.Fatal(err)
	}
	if text := constraintText(t, db, "ksk"); !strings.Contains(text, "ksk_b") || strings.Contains(text, "ksk_a") {
		t.Errorf("the table keeps the old name: %s", text)
	}
	emptyPlan(t, db, cfg, two)
}

// TestKeys_RetiredByTheOtherWord retires a UNIQUE constraint as an index and
// a unique index as a constraint, which one description of both invites.
func TestKeys_RetiredByTheOtherWord(t *testing.T) {
	eachAutoEngine(t, "ksl", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("ksl")
		for _, kind := range []keyKind{uniqueConstraint, uniqueIndex} {
			if kind == uniqueIndex && e.name == render.DialectPostgres {
				// The server refuses it: there is no constraint of the name.
				continue
			}
			t.Run(keyKindNames[kind], func(t *testing.T) {
				one := gearAt(e, "ksl", 1, releaseSpec{keys: []releaseKey{{name: "ksl_key", kind: kind, cols: []string{"name"}}}})
				gone := migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "ksl_key"})
				if kind == uniqueConstraint {
					gone = migrate.RetireIndex(w, "ksl_key")
				}
				db := takeReleases(t, e, "ksl", releasesConfig{fill: fmt.Sprintf(fillTwo, "ksl")}, []migrate.Contribution{one}, []migrate.Contribution{retire(gearAt(e, "ksl", 2, releaseSpec{}), gone)})
				mustExec(t, db, "INSERT INTO ksl_widgets (id, name) VALUES (3, 'bolt')")
			})
		}
	})
}
