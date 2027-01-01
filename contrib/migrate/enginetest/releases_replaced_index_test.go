package enginetest

import (
	"database/sql"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// A release that gives an index another definition under another name retires
// the one and declares the other.

// TestKeys_EngineIndexRetired retires an index described by its name alone,
// one over an expression: by files as by Auto.
func TestKeys_EngineIndexRetired(t *testing.T) {
	eachAutoEngine(t, "ker", func(t *testing.T, e autoEngine, _ *sql.DB) {
		one := gearAt(e, "ker", 1, releaseSpec{keys: []releaseKey{{name: "ker_lower", kind: lowerIndex, cols: []string{"name"}}}})
		two := retire(gearAt(e, "ker", 2, releaseSpec{}), migrate.RetireIndex(widgetsT("ker"), "ker_lower"))
		db := takeReleases(t, e, "ker", releasesConfig{fill: "INSERT INTO ker_widgets (id, name) VALUES (1, 'bolt')"}, []migrate.Contribution{one}, []migrate.Contribution{two})
		mustExec(t, db, "INSERT INTO ker_widgets (id, name) VALUES (2, 'BOLT')")
	})
}

// TestKeys_RetiredForAnotherOfItsShape retires an index or a constraint and
// declares another index on the same columns in the same release: the retired
// one is not a copy nobody declares.
func TestKeys_RetiredForAnotherOfItsShape(t *testing.T) {
	eachAutoEngine(t, "krs", func(t *testing.T, e autoEngine, _ *sql.DB) {
		w := widgetsT("krs")
		for _, kind := range []keyKind{plainIndex, uniqueIndex, uniqueConstraint} {
			t.Run(keyKindNames[kind], func(t *testing.T) {
				next := kind
				gone := migrate.RetireIndex(w, "krs_old")
				if kind == uniqueConstraint {
					next = uniqueIndex
					gone = migrate.RetireConstraint(ddl.TableConstraint{Table: w, Name: "krs_old"})
				}
				key := func(name string, kind keyKind) releaseSpec {
					return releaseSpec{keys: []releaseKey{{name: name, kind: kind, cols: []string{"name"}}}}
				}
				one := []migrate.Contribution{gearAt(e, "krs", 1, key("krs_old", kind))}
				two := []migrate.Contribution{retire(gearAt(e, "krs", 2, key("krs_new", next)), gone)}
				fill := "INSERT INTO krs_widgets (id, name) VALUES (1, 'bolt')"
				takeReleases(t, e, "krs", releasesConfig{fill: fill}, one, two)
				// Kept, the two stand side by side until a run with AllowDrop.
				takeReleases(t, e, "krs", releasesConfig{fill: fill, keep: true}, one, two)
			})
		}
	})
}

// TestKeys_RetiredCoveringIndex_Postgres retires an index with an INCLUDE,
// which the catalogue lists by its key columns, for a plain one on them.
func TestKeys_RetiredCoveringIndex_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	openEnv(t, "pgx", "SQLB_PG_DSN")
	w := widgetsT("krc")
	name, size := sqlb.Col[string](w, "name"), ddl.Column(sqlb.Col[string](w, "size")).Nullable()
	covering := pg.CreateIndex(pg.Index{Name: "krc_covering"}, w).OnColumns(name).Include(sqlb.Col[string](w, "size"))
	plain := pg.CreateIndex(pg.Index{Name: "krc_plain"}, w).OnColumns(name)
	at := func(gen int, ix migrate.ExtensionIndex) migrate.Contribution {
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{widgetsWith(e, "krc", size, ix)}}
	}
	takeReleases(t, e, "krc", releasesConfig{}, []migrate.Contribution{at(1, covering)}, []migrate.Contribution{retire(at(2, plain), migrate.RetireIndex(w, "krc_covering"))})
}
