package migrate

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// Extensions, judged without a database: an extending owner is planned after
// the table's owner whatever their names, each owner compares only its own
// columns and indexes of the shared table, the extension is in the extending
// owner's state and in no other's, and a fresh install adds it.

// The extension the cases use: acme/reviews adds a rating to acme/widgets'
// table, with an index on it and the table's own name column.
var (
	wRating       = sqlb.Col[int64](widgetsT, "rating")
	byRating      = "widgets_by_rating"
	reviewsOwner  = "acme/reviews"
	coreOwner     = "acme/widgets"
	ratingIndexPG = func() ExtensionIndex {
		return pg.CreateIndex(pg.Index{Name: byRating}, widgetsT).OnColumns(wRating, wName)
	}
)

// ratingExtension is acme/reviews' extension of widgets, on Postgres.
func ratingExtension() TableExtension {
	return TableExtension{Table: widgetsT, Columns: []ddl.ColumnSpec{ddl.Column(wRating).Default(0)}, Indexes: []ExtensionIndex{ratingIndexPG()}}
}

// extendedSet is acme/widgets' table and acme/reviews' extension of it, on
// Postgres. The plugin's name sorts before the core's, so only the
// extension orders it after.
func extendedSet() []Contribution {
	return []Contribution{
		{Owner: reviewsOwner, Generation: 1, Extend: []TableExtension{ratingExtension()}},
		{Owner: coreOwner, Generation: 1, Tables: []Table{fixtures[0].widgets(nil)}},
	}
}

// planOwners plans every owner of cs against live as a run does, without a
// database: validated, ordered, cut to each owner's view, renames planned,
// then diffed, with no recorded state and no engine answers.
func planOwners(t *testing.T, cfg Config, cs []Contribution, live catalog.Snapshot) map[string][]change {
	t.Helper()
	owners, err := validateContributions(cfg, cs)
	if err != nil {
		t.Fatal(err)
	}
	if owners, err = ownerOrder(owners); err != nil {
		t.Fatal(err)
	}
	cl, _ := claimsOf(owners)
	out := map[string][]change{}
	for _, o := range owners {
		h, err := newHints(o.hintTables(), o.c.Renames, o.c.Retired)
		if err != nil {
			t.Fatal(err)
		}
		renames := planRenames(o, live, h, referencesOf(owners), cfg)
		changes, findings := diff(o, cl.view(o, renames.after), canonical{}, recordedState{}, cfg)
		for _, f := range findings {
			t.Errorf("%s: unexpected finding: %s", o.c.Owner, f)
		}
		out[o.c.Owner] = append(renames.changes, changes...)
	}
	return out
}

// widgetsLive is widgets as the core's declaration creates it on Postgres,
// with extra live columns and indexes.
func widgetsLive(t *testing.T, cols []catalog.Column, ixs []schema.Index) catalog.Snapshot {
	t.Helper()
	lt := liveOf(t, fixtures[0], fixtures[0].widgets(nil))
	lt.Columns = append(lt.Columns, cols...)
	lt.Indexes = append(lt.Indexes, ixs...)
	return catalog.Snapshot{DefaultSchema: "public", Tables: map[string]catalog.Table{"widgets": lt}}
}

// ratingLive is the rating column and its index as the extension makes them.
func ratingLive() ([]catalog.Column, []schema.Index) {
	def := "0"
	return []catalog.Column{{Name: "rating", Type: "bigint", Default: &def}},
		[]schema.Index{{Name: byRating, Columns: []string{"rating", "name"}}}
}

func TestExtend_OrderPutsTheExtenderAfterTheTablesOwner(t *testing.T) {
	owners, err := validateContributions(pgRun, extendedSet())
	if err != nil {
		t.Fatal(err)
	}
	ordered, err := ownerOrder(owners)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range ordered {
		got = append(got, o.c.Owner)
	}
	if want := []string{coreOwner, reviewsOwner}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v: the extension must run after the table exists", got, want)
	}
}

func TestExtend_AFreshTableGetsTheExtensionFromItsOwner(t *testing.T) {
	plans := planOwners(t, pgRun, extendedSet(), catalog.Snapshot{DefaultSchema: "public", Tables: map[string]catalog.Table{}})
	if cs := plans[coreOwner]; len(cs) != 1 || cs[0].changeKind != ChangeCreateTable {
		t.Fatalf("the core's plan is %v, want one create table", kinds(cs))
	}
	if strings.Contains(scriptText(plans[coreOwner]), "rating") {
		t.Errorf("the core's CREATE TABLE holds the plugin's column:\n%s", scriptText(plans[coreOwner]))
	}
	cs := plans[reviewsOwner]
	if got, want := kinds(cs), []ChangeKind{ChangeAddColumn, ChangeAddIndex}; !slices.Equal(got, want) {
		t.Fatalf("the plugin's plan is %v, want %v", got, want)
	}
	for _, c := range cs {
		if c.owner != reviewsOwner || c.generation != 1 {
			t.Errorf("%s is recorded under %s generation %d, want the extending owner's", c.path, c.owner, c.generation)
		}
	}
	if want := `ALTER TABLE "widgets" ADD COLUMN "rating" BIGINT NOT NULL DEFAULT 0`; !strings.Contains(scriptText(cs), want) {
		t.Errorf("the plugin's plan does not add the column:\n%s", scriptText(cs))
	}
	if want := `CREATE INDEX "widgets_by_rating" ON "widgets" ("rating", "name")`; !strings.Contains(scriptText(cs), want) {
		t.Errorf("the plugin's plan does not build the index:\n%s", scriptText(cs))
	}
}

func TestExtend_EachOwnerIsSilentAboutTheOther(t *testing.T) {
	cols, ixs := ratingLive()
	plans := planOwners(t, pgRun, extendedSet(), widgetsLive(t, cols, ixs))
	for owner, cs := range plans {
		if len(cs) > 0 {
			t.Errorf("%s plans %v on a database that has everything", owner, kinds(cs))
		}
	}
	// Without the plugin the core reports its column and index, and changes
	// nothing.
	owners, err := validateContributions(pgRun, extendedSet()[1:])
	if err != nil {
		t.Fatal(err)
	}
	changes, findings := diff(owners[0], widgetsLive(t, cols, ixs), canonical{}, recordedState{}, pgRun)
	if len(changes) != 0 || len(findings) != 2 {
		t.Fatalf("the core alone: changes %v, findings %v; want the plugin's column and index reported", kinds(changes), findings)
	}
}

func TestExtend_AnExtensionAddedLaterOnlyAddsItsOwn(t *testing.T) {
	plans := planOwners(t, pgRun, extendedSet(), widgetsLive(t, nil, nil))
	if len(plans[coreOwner]) != 0 {
		t.Errorf("the core plans %v", kinds(plans[coreOwner]))
	}
	if got, want := kinds(plans[reviewsOwner]), []ChangeKind{ChangeAddColumn, ChangeAddIndex}; !slices.Equal(got, want) {
		t.Fatalf("the plugin plans %v, want %v", got, want)
	}
}

func TestExtend_TheExtendersColumnsChangeLikeItsOwn(t *testing.T) {
	cols, ixs := ratingLive()
	cols[0].Default = nil
	owners, err := validateContributions(pgRun, extendedSet())
	if err != nil {
		t.Fatal(err)
	}
	owners, _ = ownerOrder(owners)
	cl, _ := claimsOf(owners)
	plugin := owners[1]
	prev, err := parseState(mustState(t, plugin.c))
	if err != nil {
		t.Fatal(err)
	}
	changes, findings := diff(plugin, cl.view(plugin, widgetsLive(t, cols, ixs)), canonical{}, prev, pgRun)
	if len(findings) != 0 || len(changes) != 1 || changes[0].changeKind != ChangeSetDefault || changes[0].owner != reviewsOwner {
		t.Fatalf("a default the plugin declared and the database lacks: changes %v, findings %v; want the plugin's set default", kinds(changes), findings)
	}
	// Declared for the first time, the same difference is adopting another
	// shape, refused, as for an owned column.
	_, findings = diff(plugin, cl.view(plugin, widgetsLive(t, cols, ixs)), canonical{}, recordedState{}, pgRun)
	if len(findings) != 1 || !findings[0].Refused || findings[0].Owner != reviewsOwner {
		t.Fatalf("adopting the plugin's column with another default: %v", findings)
	}
}

func TestExtend_ARetiredExtensionColumnIsTheExtenders(t *testing.T) {
	cols, _ := ratingLive()
	cs := extendedSet()
	cs[0].Extend = []TableExtension{{Table: widgetsT}}
	cs[0].Generation = 2
	cs[0].Retired = []Retirement{RetireColumn(widgetsT, "rating")}
	owners, err := validateContributions(pgRun, cs)
	if err != nil {
		t.Fatal(err)
	}
	owners, _ = ownerOrder(owners)
	cl, _ := claimsOf(owners)
	for _, o := range owners {
		_, findings := diff(o, cl.view(o, widgetsLive(t, cols, nil)), canonical{}, recordedState{}, pgRun)
		switch o.c.Owner {
		case coreOwner:
			if len(findings) != 0 {
				t.Errorf("the core reports the plugin's retired column: %v", findings)
			}
		case reviewsOwner:
			if len(findings) != 1 || findings[0].Refused || !strings.Contains(findings[0].Message, "retired; left in place") {
				t.Errorf("the plugin's retired column without AllowDrop: %v", findings)
			}
		}
	}
	targets := retiredTargets(owners)
	if len(targets) != 1 || targets[0].owner != reviewsOwner || targets[0].kind != ChangeDropColumn {
		t.Fatalf("drop targets %+v, want the plugin's column", targets)
	}
}

func TestExtend_StateIsTheExtenders(t *testing.T) {
	cs := extendedSet()
	plugin := mustState(t, cs[0])
	want := "sqlb-def 1\nengine \"postgres\"\n" +
		"table \"widgets\" extends true\n" +
		"table \"widgets\" column \"rating\" type \"bigint\"\n" +
		"table \"widgets\" column \"rating\" default \"0\"\n" +
		"table \"widgets\" index \"widgets_by_rating\" columns [\"rating\" \"name\"]\n" +
		"table \"widgets\" index \"widgets_by_rating\" orders [{} {}]\n"
	if plugin != want {
		t.Errorf("the plugin's state:\n%s\nwant:\n%s", plugin, want)
	}
	core := mustState(t, cs[1])
	if strings.Contains(core, "rating") || strings.Contains(core, "extends") {
		t.Errorf("the core's state holds the extension:\n%s", core)
	}
	// No extension writes nothing: nil and empty encode as before.
	noExt := cs[1]
	noExt.Extend = []TableExtension{}
	if mustState(t, noExt) != core {
		t.Error("an empty Extend moved the encoding")
	}
	// A changed extension moves the plugin's checksum only.
	changed := extendedSet()
	changed[0].Extend[0].Columns = []ddl.ColumnSpec{ddl.Column(wRating).Default(5)}
	if mustState(t, changed[0]) == plugin {
		t.Error("a changed default did not move the plugin's state")
	}
	if mustState(t, changed[1]) != core {
		t.Error("the plugin's change moved the core's state")
	}
}

func TestExtend_DescribeRefusesWhatIsNotAnExtension(t *testing.T) {
	other := sqlb.Table{Name: "orders"}
	cases := []struct {
		name string
		x    TableExtension
		want string
	}{
		{"an index of another engine", TableExtension{Table: widgetsT, Indexes: []ExtensionIndex{sqliteddl.CreateIndex(sqliteddl.Index{Name: byRating}, widgetsT).OnColumns(wName)}}, "not an index written for postgres"},
		{"an index on another table", TableExtension{Table: widgetsT, Indexes: []ExtensionIndex{pg.CreateIndex(pg.Index{Name: "orders_by_id"}, other).OnColumns(sqlb.Col[int64](other, "id"))}}, `is on table "orders", not the extended table "widgets"`},
		{"a column of another table", TableExtension{Table: widgetsT, Columns: []ddl.ColumnSpec{ddl.Column(sqlb.Col[int64](other, "rating"))}}, "orders"},
		{"a nil index", TableExtension{Table: widgetsT, Indexes: []ExtensionIndex{nil}}, "index 1 is nil"},
		{"no table", TableExtension{Columns: []ddl.ColumnSpec{ddl.Column(wRating)}}, "names no table"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cs := extendedSet()
			cs[0].Extend = []TableExtension{c.x}
			_, err := validateContributions(pgRun, cs)
			if !errors.Is(err, errInvalidContribution) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), reviewsOwner) {
				t.Fatalf("got %v, want a refusal of %s saying %q", err, reviewsOwner, c.want)
			}
		})
	}
}

func TestExtend_InstallAddsTheExtensionAfterTheTables(t *testing.T) {
	script, err := Install(extendedSet()...)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, st := range script {
		lines = append(lines, st.SQL)
	}
	text := strings.Join(lines, "\n")
	create := strings.Index(text, `CREATE TABLE "widgets"`)
	add := strings.Index(text, `ALTER TABLE "widgets" ADD COLUMN "rating"`)
	index := strings.Index(text, `CREATE INDEX "widgets_by_rating"`)
	if create < 0 || add < create || index < add {
		t.Fatalf("Install does not create the table, then add the column, then its index:\n%s", text)
	}
	if _, err := Install(extendedSet()[0]); !errors.Is(err, schema.ErrMissingTable) {
		t.Fatalf("an extension of a table no contribution creates: %v, want schema.ErrMissingTable", err)
	}
}

func TestExtend_SQLiteAddsTheColumnAndTheIndex(t *testing.T) {
	f := fixtures[1]
	if f.engine != render.DialectSQLite {
		t.Fatalf("fixture 1 is %s", f.engine)
	}
	cs := []Contribution{
		{Owner: reviewsOwner, Generation: 1, Extend: []TableExtension{{Table: widgetsT, Columns: []ddl.ColumnSpec{ddl.Column(wRating).Default(0)},
			Indexes: []ExtensionIndex{sqliteddl.CreateIndex(sqliteddl.Index{Name: byRating}, widgetsT).OnColumns(wRating)}}}},
		{Owner: coreOwner, Generation: 1, Tables: []Table{f.widgets(nil)}},
	}
	cfg := Config{Dialect: f.d}
	owners, err := validateContributions(cfg, cs)
	if err != nil {
		t.Fatal(err)
	}
	owners, _ = ownerOrder(owners)
	cl, _ := claimsOf(owners)
	lt := liveOf(t, f, f.widgets(nil))
	live := catalog.Snapshot{DefaultSchema: "main", Tables: map[string]catalog.Table{"widgets": lt}}
	changes, findings := diff(owners[1], cl.view(owners[1], live), canonical{}, recordedState{}, cfg)
	if got := kinds(changes); !slices.Equal(got, []ChangeKind{ChangeAddColumn, ChangeAddIndex}) {
		t.Errorf("sqlite plans %v, want the column added, then the plugin's index", got)
	}
	if len(changes) == 2 && (changes[1].owner != reviewsOwner || len(changes[1].script) != 1 || !strings.HasPrefix(changes[1].script[0].SQL, `CREATE INDEX "`+byRating+`" ON "widgets"`)) {
		t.Errorf("the plugin's index: owner %s, script %v", changes[1].owner, changes[1].script)
	}
	if len(findings) != 0 {
		t.Errorf("sqlite's extension: findings %v, want none", findings)
	}
}

// kinds is the change kind of each change.
func kinds(cs []change) []ChangeKind {
	out := make([]ChangeKind, len(cs))
	for i, c := range cs {
		out[i] = c.changeKind
	}
	return out
}

// scriptText is every statement of cs, one per line.
func scriptText(cs []change) string {
	var lines []string
	for _, c := range cs {
		for _, st := range c.script {
			lines = append(lines, st.SQL)
		}
	}
	return strings.Join(lines, "\n")
}

// mustState is c's state on Postgres.
func mustState(t *testing.T, c Contribution) string {
	t.Helper()
	s, err := ownerState(pg.Dialect{}, c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
