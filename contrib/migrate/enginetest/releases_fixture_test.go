package enginetest

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A release table takes one filled database through releases twice, by Auto
// and by the files Diff writes for each release and Up applies, and requires
// both ways to end at the same tables, and each to come to rest: the release
// again changes nothing, and the next Diff writes nothing.

// keyKind is how a release declares a key of prefix_widgets.
type keyKind uint8

const (
	plainIndex keyKind = iota + 1
	uniqueIndex
	uniqueConstraint
	// lowerIndex is a unique index over lower(column), partialIndex a unique
	// one of the rows whose first column is not the key's not.
	lowerIndex
	partialIndex
)

// releaseKey is one key a release declares, under its whole name.
type releaseKey struct {
	name string
	kind keyKind
	cols []string
	// not is the value a partial index's rows do not have, 'none' when empty.
	not string
}

// releaseSpec is what a release declares on prefix_widgets beside its id and
// name: columns, keys and checks.
type releaseSpec struct {
	cols   []ddl.ColumnSpec
	keys   []releaseKey
	checks []releaseCheck
	gen    []releaseGenerated
	// named is what the release calls the name column, name when empty.
	named string
}

// releaseGenerated is a text column of a release computed by expr: stored on
// Postgres, whose 17 has no other, and elsewhere when stored says so.
type releaseGenerated struct {
	name   string
	expr   sqlb.Expr[string]
	stored bool
}

// releaseCheck is a named check of a release.
type releaseCheck struct {
	name string
	pred sqlb.Predicate
}

// textCol is a NOT NULL text column of prefix_widgets with default def, of a
// type every engine can put in a key.
func textCol(e autoEngine, prefix, name, def string) ddl.ColumnSpec {
	return shortText(e, ddl.Column(sqlb.Col[string](widgetsT(prefix), name))).Default(def)
}

// shortText is c as a text a key can hold: on MySQL a VARCHAR.
func shortText(e autoEngine, c ddl.ColumnDef[string]) ddl.ColumnDef[string] {
	if e.name == render.DialectMySQL {
		return c.As(ddl.RawType[string]("VARCHAR(100)"))
	}
	return c
}

// widgetsSpec is prefix_widgets on e as spec declares it.
func widgetsSpec(e autoEngine, prefix string, spec releaseSpec) migrate.Table {
	w := widgetsT(prefix)
	id := sqlb.Col[int64](w, "id")
	cols := []ddl.ColumnSpec{ddl.Column(id), shortText(e, ddl.Column(sqlb.Col[string](w, cmp.Or(spec.named, "name"))))}
	// Before the columns it may be computed from, which a plan orders.
	for _, g := range spec.gen {
		cols = append(cols, shortText(e, ddl.Column(sqlb.Col[string](w, g.name))).Nullable())
	}
	cols = append(cols, spec.cols...)
	col := func(n string) sqlb.Expr[string] { return sqlb.Col[string](w, n) }
	switch e.name {
	case render.DialectPostgres:
		ct := pg.CreateTable(w).Columns(cols).Clause(pg.PrimaryKey(id))
		for _, k := range spec.keys {
			if k.kind == uniqueConstraint {
				ct = ct.Clause(pg.Unique(pg.TableConstraint{Table: w, Name: k.name}, col(k.cols[0]), columnsOf(w, k.cols[1:])...))
				continue
			}
			ct = ct.Index(releaseIndex(e, prefix, k).(ddl.CarriedIndex[pg.Dialect]))
		}
		for _, c := range spec.checks {
			ct = ct.Constraint(ddl.Check(ddl.TableConstraint{Table: w, Name: c.name}, c.pred))
		}
		for _, g := range spec.gen {
			ct = ct.Clause(pg.GeneratedStored(col(g.name), g.expr))
		}
		return ct
	case render.DialectSQLite:
		ct := sqliteddl.CreateTable(w).Columns(cols).Clause(sqliteddl.PrimaryKey(id))
		for _, k := range spec.keys {
			if k.kind == uniqueConstraint {
				ct = ct.Clause(sqliteddl.Unique(col(k.cols[0]), columnsOf(w, k.cols[1:])...).Named(ddl.TableConstraint{Table: w, Name: k.name}))
				continue
			}
			ct = ct.Index(releaseIndex(e, prefix, k).(ddl.CarriedIndex[sqliteddl.Dialect]))
		}
		for _, c := range spec.checks {
			ct = ct.Constraint(ddl.Check(ddl.TableConstraint{Table: w, Name: c.name}, c.pred))
		}
		for _, g := range spec.gen {
			if g.stored {
				ct = ct.Clause(sqliteddl.GeneratedStored(col(g.name), g.expr))
				continue
			}
			ct = ct.Clause(sqliteddl.GeneratedVirtual(col(g.name), g.expr))
		}
		return ct
	}
	ct := mysql.CreateTable(w).Columns(cols).Clause(mysql.PrimaryKey(id))
	for _, k := range spec.keys {
		if k.kind == uniqueConstraint {
			ct = ct.Clause(mysql.Unique(mysql.TableConstraint{Table: w, Name: k.name}, col(k.cols[0]), columnsOf(w, k.cols[1:])...))
			continue
		}
		ct = ct.Index(releaseIndex(e, prefix, k).(ddl.CarriedIndex[mysql.Dialect]))
	}
	for _, c := range spec.checks {
		ct = ct.Constraint(ddl.Check(ddl.TableConstraint{Table: w, Name: c.name}, c.pred))
	}
	for _, g := range spec.gen {
		if g.stored {
			ct = ct.Clause(mysql.GeneratedStored(col(g.name), g.expr))
			continue
		}
		ct = ct.Clause(mysql.GeneratedVirtual(col(g.name), g.expr))
	}
	return ct
}

// columnsOf is the columns of w named names.
func columnsOf(w sqlb.Table, names []string) []ddl.ColumnRef {
	out := make([]ddl.ColumnRef, len(names))
	for i, n := range names {
		out[i] = sqlb.Col[string](w, n)
	}
	return out
}

// releaseIndex is k, an index and not a constraint, as e's CREATE INDEX.
func releaseIndex(e autoEngine, prefix string, k releaseKey) migrate.ExtensionIndex {
	w := widgetsT(prefix)
	first, rest := sqlb.Col[string](w, k.cols[0]), columnsOf(w, k.cols[1:])
	switch e.name {
	case render.DialectPostgres:
		ix := pg.CreateIndex(pg.Index{Name: k.name}, w)
		switch k.kind {
		case plainIndex:
			return ix.OnColumns(first, rest...)
		case lowerIndex:
			return ix.Unique().On(pg.IndexExpr(sqlb.Lower(first)))
		case partialIndex:
			return ix.Unique().OnColumns(first, rest...).Where(sqlb.NotEq(first, cmp.Or(k.not, "none")))
		}
		return ix.Unique().OnColumns(first, rest...)
	case render.DialectSQLite:
		ix := sqliteddl.CreateIndex(sqliteddl.Index{Name: k.name}, w)
		switch k.kind {
		case plainIndex:
			return ix.OnColumns(first, rest...)
		case lowerIndex:
			return ix.Unique().On(sqliteddl.IndexExpr(sqlb.Lower(first)))
		case partialIndex:
			return ix.Unique().OnColumns(first, rest...).Where(sqlb.NotEq(first, cmp.Or(k.not, "none")))
		}
		return ix.Unique().OnColumns(first, rest...)
	}
	ix := mysql.CreateIndex(mysql.Index{Name: k.name}, w)
	switch k.kind {
	case plainIndex:
		return ix.OnColumns(first, rest...)
	case lowerIndex:
		return ix.Unique().On(mysql.IndexExpr(sqlb.Lower(first)))
	}
	return ix.Unique().OnColumns(first, rest...)
}

// gearAt is the widgets owner at gen declaring spec.
func gearAt(e autoEngine, prefix string, gen int, spec releaseSpec) migrate.Contribution {
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{widgetsSpec(e, prefix, spec)}}
}

// gradesAt is a second owner at gen that extends prefix_widgets with cols
// and keys.
func gradesAt(e autoEngine, prefix string, gen int, cols []ddl.ColumnSpec, keys ...releaseKey) migrate.Contribution {
	x := migrate.TableExtension{Table: widgetsT(prefix), Columns: cols}
	for _, k := range keys {
		x.Indexes = append(x.Indexes, releaseIndex(e, prefix, k))
	}
	return migrate.Contribution{Owner: "acme/grades", Generation: gen, After: []string{"acme/widgets"}, Extend: []migrate.TableExtension{x}}
}

// releasesConfig is what takeReleases runs with.
type releasesConfig struct {
	// fill is run after the first release.
	fill string
	// keep is true for a run that drops nothing.
	keep bool
	// anyOrder is true when both ways may leave the columns and checks they
	// keep in an order of their own.
	anyOrder bool
	// autoOnly is true for a release files take elsewhere than Auto does.
	autoOnly bool
}

// takeReleases takes a fresh database of prefix through releases by Auto and
// another by files, as the top of this file says, and returns the second,
// which holds what fill put there.
func takeReleases(t *testing.T, e autoEngine, prefix string, rc releasesConfig, releases ...[]migrate.Contribution) *sql.DB {
	t.Helper()
	ctx := t.Context()
	cfg := autoConfig(e, prefix)
	cfg.AllowDrop = !rc.keep
	fill := func(db *sql.DB, i int) {
		if i == 0 && rc.fill != "" {
			mustExec(t, db, rc.fill)
		}
	}
	db := freshAutoDB(t, e, prefix)
	var want []string
	for i, cs := range releases {
		if _, err := migrate.Auto(ctx, db, cfg, cs...); err != nil {
			t.Fatalf("Auto, release %d: %v", i+1, err)
		}
		fill(db, i)
		if res, err := migrate.Auto(ctx, db, cfg, cs...); err != nil || len(res.Applied) != 0 {
			t.Fatalf("Auto, release %d again: %v\n%s", i+1, err, res.Applied.Text())
		}
		want = append(want, tableText(t, e, db, prefix+"_widgets"))
	}
	if rc.autoOnly {
		return db
	}
	db = freshAutoDB(t, e, prefix)
	dir := migrate.Directory{Engine: migrate.Engine(e.name)}
	for i, cs := range releases {
		f := diffRelease(t, cfg, dir, i, cs)
		if len(f.Ops) > 0 {
			dir.Files = append(slices.Clone(dir.Files), f)
		}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...); err != nil {
			t.Fatalf("Up, release %d: %v", i+1, err)
		}
		fill(db, i)
		if again := diffRelease(t, cfg, dir, i, cs); len(again.Ops) != 0 {
			t.Fatalf("Diff, release %d again, wrote %s", i+1, opsText(again))
		}
		got := tableText(t, e, db, prefix+"_widgets")
		if rc.anyOrder {
			got, want[i] = sortedLines(got), sortedLines(want[i])
		}
		if got != want[i] {
			t.Fatalf("release %d by files leaves\n%s\nand by Auto\n%s", i+1, got, want[i])
		}
	}
	return db
}

// sortedLines is s with its lines sorted, a comma at the end of one left out.
func sortedLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, ",")
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// diffRelease is Diff's file for release i of cs, which must end.
func diffRelease(t *testing.T, cfg migrate.Config, dir migrate.Directory, i int, cs []migrate.Contribution) migrate.File {
	t.Helper()
	type answer struct {
		f   migrate.File
		err error
	}
	done := make(chan answer, 1)
	go func() {
		f, err := migrate.Diff(context.Background(), cfg, dir, migrate.DiffOptions{Name: "release", Now: time.Date(2026, 1, 1, i, 0, 0, 0, time.UTC)}, cs...)
		done <- answer{f, err}
	}()
	select {
	case a := <-done:
		if a.err != nil {
			t.Fatalf("Diff, release %d: %v", i+1, a.err)
		}
		return a.f
	case <-time.After(10 * time.Second):
		t.Fatalf("Diff, release %d: %v", i+1, errors.New("it does not end"))
	}
	return migrate.File{}
}

// opsText is f's operations, one a line.
func opsText(f migrate.File) string {
	var b strings.Builder
	for _, op := range f.Ops {
		fmt.Fprintf(&b, "\n%s %s %s %s", op.Owner, op.Row, op.Object, op.Detail)
	}
	return b.String()
}

// tableText is table as the engine's catalogue reads it, its row estimate
// left out.
func tableText(t *testing.T, e autoEngine, db *sql.DB, table string) string {
	t.Helper()
	snap, err := catalog.Read(t.Context(), db, e.d, []string{table})
	if err != nil {
		t.Fatal(err)
	}
	lt := snap.Tables[table]
	lt.EstimatedRows = 0
	b, err := json.MarshalIndent(lt, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// refuseRelease takes a fresh database of prefix through the first release by
// Auto and requires the second to be refused by Auto, nothing changed, and by
// Diff, each saying every one of says.
func refuseRelease(t *testing.T, e autoEngine, prefix string, rc releasesConfig, first, second []migrate.Contribution, says ...string) {
	t.Helper()
	cfg := autoConfig(e, prefix)
	cfg.AllowDrop = !rc.keep
	db := freshAutoDB(t, e, prefix)
	if _, err := migrate.Auto(t.Context(), db, cfg, first...); err != nil {
		t.Fatal(err)
	}
	if rc.fill != "" {
		mustExec(t, db, rc.fill)
	}
	before := tableText(t, e, db, prefix+"_widgets")
	refused := func(by string, err error) {
		t.Helper()
		if !errors.Is(err, migrate.ErrRefused) {
			t.Fatalf("%s: %v, want ErrRefused", by, err)
		}
		for _, s := range says {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s does not say %q: %v", by, s, err)
			}
		}
	}
	_, err := migrate.Auto(t.Context(), db, cfg, second...)
	refused("Auto", err)
	if after := tableText(t, e, db, prefix+"_widgets"); after != before {
		t.Errorf("a refused release changed\n%s\nto\n%s", before, after)
	}
	dir := migrate.Directory{Engine: migrate.Engine(e.name)}
	dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, first)}
	_, err = migrate.Diff(t.Context(), cfg, dir, migrate.DiffOptions{Name: "refused"}, second...)
	refused("Diff", err)
}
