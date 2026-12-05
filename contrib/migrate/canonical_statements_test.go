package migrate

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/schema"
)

// An owner's statements and steps are part of its state, so their lines are
// pinned byte for byte like the tables' (v1-statements.txt): what decides
// whether each runs, after the tables, sorted by name. Their order in the
// contribution does not matter, an owner with none writes none, and a Once
// whose text changed moves nothing, since its text no longer decides
// anything.

// checksumStatements is v1-statements.txt's checksum.
const checksumStatements = "d1:698fe93d256d7ca6cdf617a519a363550f062d9555528ca201c29eeab64bfcfc"

// statementsOfEveryKind is a Once of a Write and one of Raw text, an OnChange
// with a script per engine, and a step, written out of name order.
func statementsOfEveryKind() []Statement {
	return []Statement{
		Step("index_labels", 2, noStep),
		OnChange("orders_total_fn", Postgres(sqlText("CREATE OR REPLACE FUNCTION orders_total() RETURNS bigint LANGUAGE sql AS 'SELECT 1'")), SQLite(sqlText("CREATE VIEW orders_total AS SELECT 1"))),
		Once("backfill_titles", backfillTitles()),
		Once("a_seed", Raw(EnginePostgres, "INSERT INTO widgets (id) VALUES (1)")),
	}
}

// stateWith is acme/widgets' state in Postgres with ss.
func stateWith(t *testing.T, ss ...Statement) string {
	t.Helper()
	state, err := ownerState(postgres.Dialect{}, Contribution{Owner: "acme/widgets", Generation: 1, Tables: []Table{widgetsDef()}, Statements: ss})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestCanonicalEncoding_StatementsFollowTheTables(t *testing.T) {
	got := stateWith(t, statementsOfEveryKind()...)
	if want := readFixture(t, "v1-statements"); got != want {
		t.Fatalf("encoding differs from testdata/canonical/v1-statements.txt\n--- got\n%s--- want\n%s", got, want)
	}
	if sum := checksumD1(got); sum != checksumStatements {
		t.Fatalf("checksum = %s, want %s", sum, checksumStatements)
	}
	tables := stateWith(t)
	if !strings.HasPrefix(got, tables) {
		t.Errorf("the statements' lines do not follow the tables' unchanged:\n%s", got)
	}
	if tables != mustEncode(t, postgres.Dialect{}, []schema.Table{widgetsDef().t}) {
		t.Error("an owner with no statements wrote a line for them")
	}
	reversed := statementsOfEveryKind()
	slices.Reverse(reversed)
	if stateWith(t, reversed...) != got {
		t.Error("the statements' order moved the encoding")
	}
	if _, err := parseState(got); err != nil {
		t.Errorf("a state with statements does not read back: %v", err)
	}
}

func TestCanonicalEncoding_WhatDecidesARunMovesIt(t *testing.T) {
	base := stateWith(t, statementsOfEveryKind()...)
	edit := func(i int, s Statement) string {
		ss := statementsOfEveryKind()
		ss[i] = s
		return stateWith(t, ss...)
	}
	if edit(2, Once("backfill_titles", Raw(EnginePostgres, "UPDATE widgets SET title = 'x'"))) != base {
		t.Error("a Once whose text changed moved the state; its text decides nothing once it ran")
	}
	if edit(1, OnChange("orders_total_fn", Postgres(sqlText("CREATE OR REPLACE FUNCTION v2")), SQLite(sqlText("CREATE VIEW orders_total AS SELECT 1")))) == base {
		t.Error("an OnChange whose text changed did not move the state")
	}
	if edit(1, OnChange("orders_total_fn", Postgres(sqlText("CREATE OR REPLACE FUNCTION orders_total() RETURNS bigint LANGUAGE sql AS 'SELECT 1'")), SQLite(sqlText("CREATE VIEW v2")))) != base {
		t.Error("another engine's text moved the Postgres state")
	}
	if edit(0, Step("index_labels", 3, noStep)) == base {
		t.Error("a raised step version did not move the state")
	}
	if edit(3, OnChange("a_seed", Raw(EnginePostgres, "INSERT INTO widgets (id) VALUES (1)"))) == base {
		t.Error("a Once turned OnChange did not move the state")
	}
}

func TestCanonicalEncoding_RefusesStatementsItCannotTellApart(t *testing.T) {
	c := Contribution{Owner: "acme/widgets", Generation: 1, Tables: []Table{widgetsDef()}}
	for name, c2 := range map[string]struct {
		ss   []Statement
		want error
	}{
		"two of one name":                  {[]Statement{Once("a", Raw(EnginePostgres, "A")), Step("a", 1, noStep)}, errAmbiguousDefinition},
		"a zero statement":                 {[]Statement{{}}, errNotAStatement},
		"an OnChange that does not render": {[]Statement{OnChange("f", Postgres(failingBuilder{}))}, errBoom},
	} {
		c.Statements = c2.ss
		if _, err := c.StateChecksum(postgres.Dialect{}); !errors.Is(err, c2.want) {
			t.Errorf("%s: %v, want %v", name, err, c2.want)
		}
	}
}
