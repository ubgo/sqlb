// Package app is the acme example's one list of everything the database
// needs and the one migrate.Config every call takes: the start before it
// serves (migrate.Auto), a server that only checks (migrate.Check) and the
// command line in cmd/migrate all read them here, so they plan alike.
package app

import (
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/pg/trgm"
	"github.com/ubgo/sqlb/render"

	"github.com/ubgo/sqlb/contrib/migrate/enginetest/acme/orders"
	"github.com/ubgo/sqlb/contrib/migrate/enginetest/acme/search"
	"github.com/ubgo/sqlb/contrib/migrate/enginetest/acme/widgets"
)

// Config is how every call reaches the database of dialect d. Legacy names
// the ledger rows the orders module's numbered migrations wrote, in the
// central ledger itself, so every call counts them as history and Auto
// adopts them; keep it while any database may still hold rows it has not
// adopted. On Postgres the application declares pg_trgm, which the search
// plugin requires, once, here; SQLite has no extensions.
func Config(d render.Dialect) migrate.Config {
	cfg := migrate.Config{
		Dialect: d,
		Legacy:  []migrate.LegacyLedger{{Owner: orders.Owner}},
	}
	if postgres(d) {
		cfg.Extensions = []migrate.Extension{{Name: trgm.Extension.Name}}
	}
	return cfg
}

// Release1 is every contribution of the first release on dialect d, the
// release that switches orders from numbered migrations.
func Release1(d render.Dialect) []migrate.Contribution {
	return contributions(d, widgets.Release1(d))
}

// Release2 is every contribution of the second release on dialect d, whose
// widgets add a column.
func Release2(d render.Dialect) []migrate.Contribution {
	return contributions(d, widgets.Release2(d))
}

// contributions is the list of one release: its widgets, orders, and the
// search plugin where it runs. Removing a line removes a module from what
// the run compares; nothing of it is dropped.
func contributions(d render.Dialect, w migrate.Contribution) []migrate.Contribution {
	cs := []migrate.Contribution{w, orders.Contribution(d)}
	if postgres(d) {
		cs = append(cs, search.Contribution())
	}
	return cs
}

// postgres reports whether d is Postgres, the one engine the search plugin
// and extensions run on.
func postgres(d render.Dialect) bool {
	return render.DialectName(d) == render.DialectPostgres
}
