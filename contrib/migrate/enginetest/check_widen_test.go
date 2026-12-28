package enginetest

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// withNameIn is widgets at generation gen with the check that name is one of
// names.
func withNameIn(e autoEngine, prefix string, gen int, names ...string) migrate.Contribution {
	c := widgetsAt(e, prefix, gen)
	w := widgetsT(prefix)
	check := ddl.OneOf(ddl.TableConstraint{Table: w, Name: prefix + "_widgets_name_in"}, sqlb.Col[string](w, "name"), names...)
	switch t := c.Tables[0].(type) {
	case *ddl.CreateTableReady[pg.Dialect]:
		c.Tables[0] = t.Constraint(check)
	case *ddl.CreateTableReady[sqliteddl.Dialect]:
		c.Tables[0] = t.Constraint(check)
	case *ddl.CreateTableReady[mysql.Dialect]:
		c.Tables[0] = t.Constraint(check)
	}
	return c
}

// effects is the effect of every change res applied.
func effects(res migrate.Result) []migrate.Effect {
	var out []migrate.Effect
	for _, a := range res.Applied {
		out = append(out, a.Effect)
	}
	return out
}

// TestChangeReplaceCheck_WideningIsAdditive adds a value to a choice on a
// table holding rows: the check is replaced as before, and every change is
// additive, since an older release writes only values the wider check
// accepts. Taking a value away again is breaking, and a row holding it
// still refuses the narrower check.
func TestChangeReplaceCheck_WideningIsAdditive(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "cw", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "cw")
		if _, err := migrate.Auto(ctx, db, cfg, withNameIn(e, "cw", 1, "bolt", "nut")); err != nil {
			t.Fatal(err)
		}
		q := e.d.QuoteIdent
		mustExec(t, db, "INSERT INTO "+q("cw_widgets")+" ("+q("id")+", "+q("name")+") VALUES (1, 'bolt')")
		wider := withNameIn(e, "cw", 2, "bolt", "nut", "gear")
		res, err := migrate.Auto(ctx, db, cfg, wider)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Applied) == 0 || slices.ContainsFunc(effects(res), func(x migrate.Effect) bool { return x != migrate.EffectAdditive }) {
			t.Fatalf("adding a value: applied %v, effects %v; want every change additive", appliedKinds(res), effects(res))
		}
		mustExec(t, db, "INSERT INTO "+q("cw_widgets")+" ("+q("id")+", "+q("name")+") VALUES (2, 'gear')")
		emptyPlan(t, db, cfg, wider)
		res, err = migrate.Auto(ctx, db, cfg, withNameIn(e, "cw", 3, "bolt", "gear"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(effects(res), migrate.EffectBreaking) {
			t.Errorf("taking a value away: effects %v, want a breaking change", effects(res))
		}
		if _, err := migrate.Auto(ctx, db, cfg, withNameIn(e, "cw", 4, "bolt")); err == nil {
			t.Error("a narrower check that a row breaks was applied")
		}
	})
}
