package migrate

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// lintDoc is the public page that lists every code with an example.
const lintDoc = "../../docs/migrate/lint.md"

// lintCombos is a change of kind k in every shape lintChange tells apart: with
// no data check and with one of each kind, a rewrite, a breaking effect and a
// transactional script, each under a ledger that records a state at its
// generation, on Postgres, on a table of many rows, under NewerAllow.
func lintCombos(k ChangeKind) []change {
	var out []change
	// No check, then one of each kind: lint reads which kind a change
	// carries, not only whether it carries one.
	for check := CheckKind(0); check <= lastCheckKind; check++ {
		for _, rewrites := range []bool{false, true} {
			for _, effect := range []Effect{EffectAdditive, EffectBreaking} {
				for _, tx := range []bool{false, true} {
					c := change{owner: "acme/widgets", kind: RowChange, changeKind: k, path: `table "widgets" index "widgets_sku"`,
						effect: effect, generation: 2, detail: k.String(), rewrites: rewrites,
						script: ddl.Script{{SQL: "x", Transactional: tx}}}
					if check != 0 {
						c.check = checks{{Kind: check, Table: "t", Column: "c"}}
					}
					out = append(out, c)
				}
			}
		}
	}
	return out
}

// lintedCodes is the codes lintChange raises for c in the richest setting.
func lintedCodes(c change) []LintCode {
	var out []LintCode
	f := lintFloor{breaking: 1, state: 2, hasState: true}
	for _, d := range lintChange(c, render.DialectPostgres, NewerAllow, f, map[string]int64{"widgets": LongLockRows}) {
		out = append(out, d.Code)
	}
	return out
}

// TestLint_EveryKindMapsToItsCodes is the detector: every change kind has a
// line in lintKinds (an empty one when it raises nothing by itself), raises
// only its own codes and the codes any change may raise, and can raise each of
// its own; every code is some kind's or any change's, is numbered in its
// family, and has an example on the public page.
func TestLint_EveryKindMapsToItsCodes(t *testing.T) {
	kinds := allKinds()
	if len(lintKinds) != len(kinds) {
		t.Errorf("lintKinds has %d kinds and the set has %d", len(lintKinds), len(kinds))
	}
	raisedBy := map[LintCode]bool{}
	for _, k := range kinds {
		own, ok := lintKinds[k]
		if !ok {
			t.Errorf("%s has no line in lintKinds; write an empty list if it raises nothing", k)
			continue
		}
		raised := map[LintCode]bool{}
		for _, c := range lintCombos(k) {
			for _, code := range lintedCodes(c) {
				raised[code] = true
				if !slices.Contains(own, code) && !slices.Contains(lintAnyKind, code) {
					t.Errorf("%s raised %s, which is neither its own nor any change's", k, code)
				}
			}
		}
		for _, code := range own {
			if !raised[code] {
				t.Errorf("%s lists %s and no shape of the change raises it", k, code)
			}
			raisedBy[code] = true
		}
		for _, code := range lintAnyKind {
			if !raised[code] {
				t.Errorf("%s never raised %s, which any change may raise", k, code)
			}
		}
	}
	for _, code := range lintAnyKind {
		raisedBy[code] = true
	}
	// SB501 is about a hint, not a change: StaleHints raises it, and
	// TestStaleHints_* holds it there.
	raisedBy[LintStaleHint] = true
	doc, err := os.ReadFile(lintDoc)
	if err != nil {
		t.Fatal(err)
	}
	numbered := regexp.MustCompile(`^SB[1-5][0-9][0-9]$`)
	seen := map[LintCode]bool{}
	for _, code := range LintCodes() {
		if seen[code] {
			t.Errorf("%s twice", code)
		}
		seen[code] = true
		if !numbered.MatchString(string(code)) {
			t.Errorf("%s is not SB1xx to SB5xx", code)
		}
		if !raisedBy[code] {
			t.Errorf("%s is raised by no kind and by no change", code)
		}
		if !strings.Contains(string(doc), "### "+string(code)) {
			t.Errorf("%s has no section in %s", code, lintDoc)
		}
	}
	// A kind's own codes are its class's family: a drop's SB1xx, a data
	// check's or a type change's SB2xx; a safe kind raises only what an index
	// build may (a unique index's check, a plain index's lock) or what an
	// additive change still means to an older release (an enum label), and a
	// rename nothing of its own, its SB3xx being any change's.
	family := map[changeClass]byte{classDrop: '1', classDataChecked: '2', classTypeChange: '2'}
	for _, k := range kinds {
		for _, code := range lintKinds[k] {
			want, ok := family[changeClasses[k]]
			index := code == LintUniqueIndex || code == LintPlainIndex || code == LintEnumLabel
			if ok && code[2] != want || !ok && (changeClasses[k] != classSafe || !index) {
				t.Errorf("%s is class %d and lists %s, outside what its class may raise", k, changeClasses[k], code)
			}
		}
	}
}

// TestLint_RaisesOnlyWhatTheChangeSays pins the conditions: a type change and
// a unique index raise their data codes only with a data check, the plain
// index only on Postgres over LongLockRows in a transactional script, SB302
// only when the last state's generation is not below the change's, SB303 only
// under NewerAllow, and nothing for the application's own breaking change; a
// code is reported once per object.
func TestLint_RaisesOnlyWhatTheChangeSays(t *testing.T) {
	ix := change{owner: "acme/widgets", changeKind: ChangeAddIndex, path: `table "widgets" index "widgets_sku"`, script: ddl.Script{{SQL: "CREATE INDEX", Transactional: true}}}
	big := map[string]int64{"widgets": LongLockRows}
	codes := func(ds []Diagnostic) []LintCode {
		var out []LintCode
		for _, d := range ds {
			out = append(out, d.Code)
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		c      change
		engine string
		policy NewerPolicy
		f      lintFloor
		rows   map[string]int64
		want   []LintCode
	}{
		{"plain index, big table", ix, render.DialectPostgres, 0, lintFloor{}, big, []LintCode{LintPlainIndex}},
		{"plain index, small table", ix, render.DialectPostgres, 0, lintFloor{}, map[string]int64{"widgets": LongLockRows - 1}, nil},
		{"plain index, never analysed", ix, render.DialectPostgres, 0, lintFloor{}, map[string]int64{"widgets": -1}, nil},
		{"plain index on MySQL", ix, render.DialectMySQL, 0, lintFloor{}, big, nil},
		{"concurrent index", change{owner: "a", changeKind: ChangeAddIndex, path: ix.path, script: ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY"}}}, render.DialectPostgres, 0, lintFloor{}, big, nil},
		{"type change, widening", change{owner: "a", changeKind: ChangeAlterType, path: `table "w" column "n"`, rewrites: true, detail: "alter type, widens, rewrites the table: every row"}, render.DialectPostgres, 0, lintFloor{}, nil, []LintCode{LintRewrite}},
		{"type change, widening, its collation checked", change{owner: "a", changeKind: ChangeAlterType, path: `table "w" column "n"`, check: checks{collationCheck("w", "n", ""), unmodelledCheck("w", "n", nil)}}, render.DialectMySQL, 0, lintFloor{}, nil, nil},
		{"type change, converting", change{owner: "a", changeKind: ChangeAlterType, path: `table "w" column "n"`, check: checks{collationCheck("w", "n", ""), {Kind: CheckConvertsPostgres}}}, render.DialectPostgres, 0, lintFloor{}, nil, []LintCode{LintTypeChange}},
		{"unique index", change{owner: "a", changeKind: ChangeAddIndex, path: ix.path, script: ix.script, check: checks{{Kind: CheckDuplicates}}}, render.DialectMySQL, 0, lintFloor{}, nil, []LintCode{LintUniqueIndex}},
		{"rename, generation raised", change{owner: "a", changeKind: ChangeRenameColumn, path: `table "w" column "n"`, effect: EffectBreaking, generation: 3}, render.DialectPostgres, 0, lintFloor{state: 2, hasState: true}, nil, []LintCode{LintOlderRefused}},
		{"rename, generation not raised", change{owner: "a", changeKind: ChangeRenameColumn, path: `table "w" column "n"`, effect: EffectBreaking, generation: 2}, render.DialectPostgres, 0, lintFloor{state: 2, hasState: true}, nil, []LintCode{LintOlderRefused, LintGenerationNotRaised}},
		{"rename, first state", change{owner: "a", changeKind: ChangeRenameColumn, path: `table "w" column "n"`, effect: EffectBreaking, generation: 1}, render.DialectPostgres, 0, lintFloor{}, nil, []LintCode{LintOlderRefused}},
		{"rename under NewerAllow", change{owner: "a", changeKind: ChangeRenameColumn, path: `table "w" column "n"`, effect: EffectBreaking, generation: 3}, render.DialectPostgres, NewerAllow, lintFloor{}, nil, []LintCode{LintOlderRefused, LintOlderBreaks}},
		{"enum label", change{owner: "a", changeKind: ChangeAddEnumValue, path: `enum "status" label "c"`, effect: EffectAdditive, detail: "add enum value, after \"b\""}, render.DialectPostgres, 0, lintFloor{}, nil, []LintCode{LintEnumLabel}},
		{"create enum", change{owner: "a", changeKind: ChangeCreateEnum, path: `enum "status"`, effect: EffectAdditive}, render.DialectPostgres, 0, lintFloor{}, nil, nil},
		{"a rebuild that leaves out a retired foreign key", change{owner: "a", changeKind: ChangeSetDefault, path: `table "w"`, effect: EffectAdditive, rebuild: &rebuildSpec{table: "w", drops: []string{`table "w" foreign_key "w_v"`}}}, render.DialectSQLite, 0, lintFloor{}, nil, []LintCode{LintDropConstraint}},
		{"extension drop", change{owner: appOwner, changeKind: ChangeDropExtension, path: `extension "citext"`, effect: EffectBreaking}, render.DialectPostgres, 0, lintFloor{}, nil, []LintCode{LintDropExtension}},
	} {
		if got := codes(lint([]change{tc.c, tc.c}, tc.engine, tc.policy, map[string]lintFloor{tc.c.owner: tc.f}, tc.rows)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	d := lint([]change{{owner: "a", changeKind: ChangeRenameColumn, path: `table "w" column "n"`, effect: EffectBreaking, generation: 4}}, render.DialectPostgres, 0, map[string]lintFloor{"a": {breaking: 2}}, nil)
	if len(d) != 1 || !strings.Contains(d[0].Message, "below generation 4") || !strings.Contains(d[0].Message, "below generation 2 already refuses") {
		t.Errorf("the floor before and after: %v", d)
	}
	if s := d[0].String(); !strings.HasPrefix(s, `SB301 a: table "w" column "n": breaking`) {
		t.Errorf("String: %q", s)
	}
}

// TestLint_FloorOf reads the breaking floor and the last state's generation
// from an owner's rows.
func TestLint_FloorOf(t *testing.T) {
	f := floorOf([]AppliedMigration{
		{Kind: RowState, Generation: 1},
		{Kind: RowChange, Effect: EffectBreaking, Generation: 2},
		{Kind: RowChange, Effect: EffectAdditive, Generation: 5},
		{Kind: RowState, Generation: 3},
	})
	if f != (lintFloor{breaking: 2, state: 3, hasState: true}) {
		t.Errorf("%+v", f)
	}
}
