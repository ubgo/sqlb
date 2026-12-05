// Package search is the acme example's plugin: a Postgres-only table of the
// text a widget is found by, with a trigram index that needs the pg_trgm
// extension. The plugin only says it requires the extension; the
// application declares it once, in Config.Extensions, and the run creates it
// before any owner's tables.
package search

import (
	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/pg/trgm"

	"github.com/ubgo/sqlb/contrib/migrate/enginetest/acme/widgets"
)

// Owner is the name the ledger records the plugin's rows under.
const Owner = "acme/search"

// T is the table of searchable text, one row per widget.
var T = sqlb.Table{Name: "search_documents"}

// The columns, typed.
var (
	// WidgetID is the widget the text finds, and the key.
	WidgetID = sqlb.Col[int64](T, "widget_id")
	// Body is the text searched.
	Body = sqlb.Col[string](T, "body")
)

// WidgetFK makes every document a widget's, and goes with the widget: the
// plugin's table references the widgets module's, so the run creates it
// after widgets whichever order the application lists them in.
var WidgetFK = ddl.TableConstraint{Table: T, Name: "search_documents_widget_fk"}

// Contribution is the plugin. It runs on Postgres only, which Engines says
// once: a run on another engine that lists it is refused naming the owner,
// so the application leaves it out there.
func Contribution() migrate.Contribution {
	table := pg.CreateTable(T).Column(ddl.Column(WidgetID), ddl.Column(Body)).
		Clause(
			pg.PrimaryKey(WidgetID),
			pg.ForeignKey(WidgetFK, pg.RefPair(WidgetID, widgets.ID)).OnDelete(pg.RefCascade),
			pg.TableComment(T, "the text each widget is found by"),
		).
		Index(pg.CreateIndex(pg.Index{Name: "search_documents_body_trgm"}, T).Using(pg.GIN).
			On(pg.IndexKey(Body).Opclass(trgm.GinOps)))
	return migrate.Contribution{
		Owner:      Owner,
		Generation: 1,
		Engines:    []migrate.Engine{migrate.EnginePostgres},
		Requires:   []string{trgm.Extension.Name},
		Tables:     []migrate.Table{table},
	}
}
