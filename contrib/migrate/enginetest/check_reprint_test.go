package enginetest

import (
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// TestAuto_ChecksOnVarcharSettle is a table whose checked columns are of
// every string type Postgres has, with a set of values, one value, and a
// partial index on a set. Postgres reprints col IN ('a', 'b') on a varchar
// as (col)::text = ANY ((ARRAY[...])::text[]), and prints that text again
// otherwise, so the check read back never matched the declared one and was
// dropped and added, under a lock and with a read of every row, on every
// start. A second start applies nothing, on the table made new and on the
// column added later; and a set that did change is still replaced.
func TestAuto_ChecksOnVarcharSettle(t *testing.T) {
	e, ok := autoEngines()[render.DialectPostgres]
	if !ok {
		t.Fatal("no Postgres engine")
	}
	db := freshAutoDB(t, e, "vc")
	cfg := autoConfig(e, "vc")
	w := widgetsT("vc")
	id := sqlb.Col[int64](w, "id")
	at := func(gen int, types []string, words ...string) migrate.Contribution {
		ct := pg.CreateTable(w).Column(ddl.Column(id)).Clause(pg.PrimaryKey(id))
		for _, typ := range types {
			c := sqlb.Col[string](w, "c_"+typ[:4])
			ct = ct.Column(ddl.Column(c).As(ddl.RawType[string](typ)).Default("a")).
				Constraint(ddl.OneOf(ddl.TableConstraint{Table: w, Name: "vc_known_" + typ[:4]}, c, words...),
					ddl.Check(ddl.TableConstraint{Table: w, Name: "vc_one_" + typ[:4]}, sqlb.NotEq(c, "z"))).
				Index(pg.CreateIndex(pg.Index{Name: "vc_partial_" + typ[:4]}, w).OnColumns(id).Where(sqlb.In(c, words...)))
		}
		return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{ct}}
	}
	all := []string{"text", "varchar(80)", "char(8)", "bpchar"}
	for _, step := range []struct {
		name string
		c    migrate.Contribution
	}{
		{"a new table", at(1, all[:2], "a", "b")},
		{"columns added later", at(2, all, "a", "b")},
		{"a value added", at(3, all, "a", "b", "c")},
	} {
		res, err := migrate.Auto(t.Context(), db, cfg, step.c)
		if err != nil || len(res.Applied) == 0 {
			t.Fatalf("%s: applied\n%s%v", step.name, res.Applied.Text(), err)
		}
		if res, err = migrate.Auto(t.Context(), db, cfg, step.c); err != nil || len(res.Applied) != 0 {
			t.Errorf("%s: a second start applied\n%s%v", step.name, res.Applied.Text(), err)
		}
	}
	mustExec(t, db, "INSERT INTO vc_widgets (id, c_varc) VALUES (1, 'c')")
	if _, err := db.Exec("INSERT INTO vc_widgets (id, c_varc) VALUES (2, 'd')"); err == nil {
		t.Error("a value outside the set was stored")
	}
}
