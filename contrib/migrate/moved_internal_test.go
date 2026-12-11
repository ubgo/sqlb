package migrate

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/dialect/postgres"
)

// The pure half of a move (moved.go): which state holds a table, what the
// new owner inherits from it, and the previous owner's state without it.

// pluginState is a state of acme/plugin holding widgets, with a default, a
// check and an index, and gadgets beside it.
const pluginState = `sqlb-def 1
engine "postgres"
table "gadgets" column "id" type "bigint"
table "widgets" primary_key ["id"]
table "widgets" column "color" type "text"
table "widgets" column "color" default "'red'"
table "widgets" column "id" type "bigint"
table "widgets" index "widgets_by_color" columns ["color"]
table "widgets" check "widgets_color_ck" expr "color <> ''"
`

// TestHeldUnder_OnlyATableOfTheOwnersOwn finds a table the state declares
// under any of the names given, and not one it only extends or retired,
// which another owner holds or nobody does.
func TestHeldUnder_OnlyATableOfTheOwnersOwn(t *testing.T) {
	if p, ok := heldUnder(pluginState, []string{`table "things"`, `table "widgets"`}); !ok || p != `table "widgets"` {
		t.Errorf("held under %q, %v", p, ok)
	}
	extended := "sqlb-def 1\nengine \"postgres\"\ntable \"widgets\" extends true\ntable \"widgets\" column \"flag\" type \"bool\"\n"
	if _, ok := heldUnder(extended, []string{`table "widgets"`}); ok {
		t.Error("an extended table read as the owner's own")
	}
	retired := "sqlb-def 1\nengine \"postgres\"\ntable \"widgets\" retired true\n"
	if _, ok := heldUnder(retired, []string{`table "widgets"`}); ok {
		t.Error("a retired table read as held")
	}
	if _, ok := heldUnder("", []string{`table "widgets"`}); ok {
		t.Error("no state holds a table")
	}
}

// TestNewestHolding_SkipsALaterStateWithoutTheTable reads the newest state
// that declares the table: a previous owner still in the run may already
// have written a state without it.
func TestNewestHolding_SkipsALaterStateWithoutTheTable(t *testing.T) {
	later := "sqlb-def 1\nengine \"postgres\"\ntable \"gadgets\" column \"id\" type \"bigint\"\n"
	r, held, ok := newestHolding([]stateRecord{{text: pluginState, generation: 1}, {text: later, generation: 2}}, []string{`table "widgets"`})
	if !ok || held != `table "widgets"` || r.defaultOf(`table "widgets" column "color"`) != "'red'" {
		t.Fatalf("held %q, %v, default %q", held, ok, r.defaultOf(`table "widgets" column "color"`))
	}
	if _, _, ok := newestHolding([]stateRecord{{text: later}}, []string{`table "widgets"`}); ok {
		t.Error("found a table no state declares")
	}
}

// TestInherit_TakesOnlyTheMovedTable adds the moved table's objects, its
// defaults and checks with their text, and nothing of the previous owner's
// other tables; the owner's own record is kept.
func TestInherit_TakesOnlyTheMovedTable(t *testing.T) {
	base, err := parseState(pluginState)
	if err != nil {
		t.Fatal(err)
	}
	own, err := parseState("sqlb-def 1\nengine \"postgres\"\ntable \"orders\" column \"id\" type \"bigint\"\n")
	if err != nil {
		t.Fatal(err)
	}
	got := own.inherit(base, `table "widgets"`)
	for _, p := range []string{`table "orders" column "id"`, `table "widgets"`, `table "widgets" column "color"`, `table "widgets" index "widgets_by_color"`, `table "widgets" check "widgets_color_ck"`} {
		if !got.declares(p) {
			t.Errorf("does not declare %s", p)
		}
	}
	if got.declares(`table "gadgets"`) || got.declares(`table "gadgets" column "id"`) {
		t.Error("inherited a table that did not move")
	}
	if got.defaultOf(`table "widgets" column "color"`) != "'red'" || got.checkOf(`table "widgets" check "widgets_color_ck"`) != "color <> ''" {
		t.Errorf("default %q, check %q", got.defaultOf(`table "widgets" column "color"`), got.checkOf(`table "widgets" check "widgets_color_ck"`))
	}
	if own.declares(`table "widgets"`) {
		t.Error("inherit wrote to its receiver")
	}
}

// TestInherit_ReadsThroughARename inherits a table the previous owner held
// under its old name: the rename hints move every path onto the declared
// name, as they move the owner's own record.
func TestInherit_ReadsThroughARename(t *testing.T) {
	base, err := parseState(pluginState)
	if err != nil {
		t.Fatal(err)
	}
	h := hints{tablesFrom: map[string][]string{`table "things"`: {`table "widgets"`}}, objectsFrom: map[string][]string{}}
	got := recordedState{}.inherit(base, `table "widgets"`).renamed(h)
	if !got.declares(`table "things" column "color"`) || got.defaultOf(`table "things" column "color"`) != "'red'" || got.declares(`table "widgets" column "color"`) {
		t.Errorf("not read through the rename: %v", got.declared)
	}
}

// TestLeftState_IsTheStateWithoutTheTableOneGenerationUp writes every line
// of the other tables, none of the moved one, a state that decodes, at one
// above the owner's highest generation, its detail naming where it went.
func TestLeftState_IsTheStateWithoutTheTableOneGenerationUp(t *testing.T) {
	rows := []AppliedMigration{{Owner: "acme/plugin", Generation: 3}, {Owner: "acme/core", Generation: 9}, {Owner: "acme/plugin", Kind: RowState, Generation: 4}}
	c, err := leftState("acme/plugin", pluginState, []string{`table "widgets"`}, "acme/core", rows)
	if err != nil {
		t.Fatal(err)
	}
	want := "sqlb-def 1\nengine \"postgres\"\ntable \"gadgets\" column \"id\" type \"bigint\"\n"
	if c.state != want || c.owner != "acme/plugin" || c.kind != RowState || c.generation != 5 {
		t.Fatalf("state %q owner %s kind %s generation %d", c.state, c.owner, c.kind, c.generation)
	}
	if c.rowDetail() != `state: 1 tables; table "widgets" moved to owner "acme/core"` {
		t.Errorf("detail %q", c.rowDetail())
	}
	// A table whose name starts like the moved one's stays.
	twin := pluginState + "table \"widgets_archive\" column \"id\" type \"bigint\"\n"
	if got := stripTables(twin, []string{`table "widgets"`}); !strings.Contains(got, `table "widgets_archive"`) || strings.Contains(got, `table "widgets" `) {
		t.Errorf("stripped %q", got)
	}
}

// TestMoveRecorded_MatchesTheOwnersRowOnly finds the move row by its owner,
// kind and detail, so a run that stopped after it does not write it again,
// and another owner's or another table's row is not it.
func TestMoveRecorded_MatchesTheOwnersRowOnly(t *testing.T) {
	rows := []AppliedMigration{{Owner: "acme/core", Kind: RowChange, Detail: `table "widgets": moved from owner "acme/plugin"`}}
	if !moveRecorded(rows, "acme/core", `table "widgets"`, `moved from owner "acme/plugin"`) {
		t.Error("the row is not found")
	}
	for _, c := range [][3]string{{"acme/other", `table "widgets"`, `moved from owner "acme/plugin"`}, {"acme/core", `table "gadgets"`, `moved from owner "acme/plugin"`}, {"acme/core", `table "widgets"`, `moved from owner "acme/x"`}} {
		if moveRecorded(rows, c[0], c[1], c[2]) {
			t.Errorf("%v matched", c)
		}
	}
}

// TestValidate_APreviousOwnerStillDeclaringTheTableIsRefused pins that the
// rules already there refuse a move whose previous owner, in the run, still
// declares the table: under its name by "names unique", under the old name
// of a rename by "renamed". checkMoved does not repeat them.
func TestValidate_APreviousOwnerStillDeclaringTheTableIsRefused(t *testing.T) {
	cs := validSet()
	cs = append(cs, Contribution{Owner: "acme/legacy", Generation: 1, Tables: []Table{widgetsDef()}})
	_, err := validateContributions(Config{Dialect: postgres.Dialect{}}, cs)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `the name "widgets" is also table "widgets"`) {
		t.Errorf("still declared under its name: %v", err)
	}
	cs = validSet()
	old := widgetsDef()
	old.t.Name = "gadgets"
	cs = append(cs, Contribution{Owner: "acme/legacy", Generation: 1, Tables: []Table{old}})
	_, err = validateContributions(Config{Dialect: postgres.Dialect{}}, cs)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `renamed from "gadgets", which acme/legacy still declares`) {
		t.Errorf("still declared under the old name: %v", err)
	}
}

// TestMoves_ResolveAgainstTheOwnersTables sorts the moves by table and
// gives each the names its rename hints say it had.
func TestMoves_ResolveAgainstTheOwnersTables(t *testing.T) {
	cs := validSet()
	owners, err := validateContributions(Config{Dialect: postgres.Dialect{}}, cs)
	if err != nil {
		t.Fatal(err)
	}
	h, err := newHints(owners[0].hintTables(), owners[0].c.Renames, owners[0].c.Retired)
	if err != nil {
		t.Fatal(err)
	}
	m := owners[0].moves(h)
	if len(m) != 1 || m[0].from != "acme/legacy" || !slices.Equal(m[0].paths, []string{`table "widgets"`, `table "gadgets"`}) || !slices.Equal(m[0].names, []string{"widgets", "gadgets"}) {
		t.Fatalf("%+v", m)
	}
}
