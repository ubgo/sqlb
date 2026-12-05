package migrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The generation rule, judged without a database: every policy over every
// shape of ledger an owner can meet. The engine tests in enginetest judge
// rows read back from real ledgers; these hold the rule itself.

// genRow is a ledger row of owner widgets, or of the owner named, at seq.
func genRow(seq int64, kind RowKind, gen int64, effect Effect, detail string) AppliedMigration {
	name := changeRowName(seq)
	if kind == RowState {
		name = stateRowName(seq)
	}
	return AppliedMigration{Owner: "acme/widgets", Name: name, Kind: kind, Seq: seq, Generation: gen, Effect: effect, Detail: detail}
}

// otherOwner is r under another owner.
func otherOwner(r AppliedMigration) AppliedMigration {
	r.Owner = "acme/orders"
	return r
}

// The ledgers the cases judge.
var (
	// noRows is a database nobody migrated.
	noRows = []AppliedMigration{}
	// handWritten is an owner with only hand-written migrations and an
	// adopted one, written without a generation.
	handWritten = []AppliedMigration{
		{Owner: "acme/widgets", Name: "0001_tables", Kind: RowMigration},
		{Owner: "acme/widgets", Name: "0002_index", Kind: RowBaseline},
	}
	// atTwo is an owner whose generation 2 added a column.
	atTwo = []AppliedMigration{
		genRow(1, RowState, 1, "", "1 tables"),
		genRow(2, RowChange, 2, EffectAdditive, `table "widgets" column "color": add column`),
		genRow(3, RowState, 2, "", "1 tables"),
	}
	// renamedAtTwo is an owner whose generation 2 renamed a column.
	renamedAtTwo = []AppliedMigration{
		genRow(1, RowState, 1, "", "1 tables"),
		genRow(2, RowChange, 2, EffectBreaking, `table "widgets" column "name": rename to title`),
		genRow(3, RowState, 2, "", "1 tables"),
	}
	// breakingAtTwoAdditiveAtThree is an owner whose generation 2 renamed a
	// column and whose generation 3 added one.
	breakingAtTwoAdditiveAtThree = []AppliedMigration{
		genRow(1, RowState, 1, "", "1 tables"),
		genRow(2, RowChange, 2, EffectBreaking, `table "widgets" column "name": rename to title`),
		genRow(3, RowState, 2, "", "1 tables"),
		genRow(4, RowChange, 3, EffectAdditive, `table "widgets" column "color": add column`),
		genRow(5, RowState, 3, "", "1 tables"),
	}
	// stoppedBeforeState is a run of generation 3 that applied its change
	// and stopped before writing its state row: the change still records
	// generation 3.
	stoppedBeforeState = []AppliedMigration{
		genRow(1, RowState, 2, "", "1 tables"),
		genRow(2, RowChange, 3, EffectAdditive, `table "widgets" column "color": add column`),
	}
	// aToBToA is an owner that dropped a column at generation 2 and added it
	// back at generation 3, so its state at 3 is its state at 1.
	aToBToA = []AppliedMigration{
		genRow(1, RowState, 1, "", "1 tables"),
		genRow(2, RowChange, 2, EffectBreaking, `table "widgets" column "note": drop column`),
		genRow(3, RowState, 2, "", "1 tables"),
		genRow(4, RowChange, 3, EffectAdditive, `table "widgets" column "note": add column`),
		genRow(5, RowState, 3, "", "1 tables"),
	}
	// othersNewer is an owner at generation 1 beside another owner at
	// generation 9 with a breaking change.
	othersNewer = []AppliedMigration{
		genRow(1, RowState, 1, "", "1 tables"),
		otherOwner(genRow(2, RowChange, 9, EffectBreaking, `table "orders" column "total": drop column`)),
		otherOwner(genRow(3, RowState, 9, "", "1 tables")),
	}
)

// TestJudgeOwner_EveryPolicyOverEveryEdge judges each ledger under each
// policy. A case's breaking lists the seqs it must report; refused means
// ErrNewerDatabase, whose text must name every breaking change's detail.
func TestJudgeOwner_EveryPolicyOverEveryEdge(t *testing.T) {
	all := []NewerPolicy{NewerRefuseBreaking, NewerRefuse, NewerAllow}
	type want struct {
		verdict  ownerVerdict
		recorded int64
		breaking []int64
		refused  bool
	}
	// same is one want under every policy.
	same := func(w want) map[NewerPolicy]want {
		return map[NewerPolicy]want{NewerRefuseBreaking: w, NewerRefuse: w, NewerAllow: w}
	}
	cases := []struct {
		name        string
		rows        []AppliedMigration
		contributed int
		want        map[NewerPolicy]want
	}{
		{"no rows", noRows, 1, same(want{verdict: ownerNew})},
		{"only rows without a generation", handWritten, 1, same(want{verdict: ownerNew})},
		{"equal", atTwo, 2, same(want{verdict: ownerSame, recorded: 2})},
		{"higher", atTwo, 3, same(want{verdict: ownerNew, recorded: 2})},
		{"lower with additive rows", atTwo, 1, map[NewerPolicy]want{
			NewerRefuseBreaking: {verdict: ownerOlder, recorded: 2},
			NewerRefuse:         {verdict: ownerOlder, recorded: 2, refused: true},
			NewerAllow:          {verdict: ownerOlder, recorded: 2},
		}},
		{"lower with breaking rows", renamedAtTwo, 1, map[NewerPolicy]want{
			NewerRefuseBreaking: {verdict: ownerOlder, recorded: 2, breaking: []int64{2}, refused: true},
			NewerRefuse:         {verdict: ownerOlder, recorded: 2, breaking: []int64{2}, refused: true},
			NewerAllow:          {verdict: ownerOlder, recorded: 2, breaking: []int64{2}},
		}},
		// A breaking change under this release's own generation is one this
		// release knows: only what came after it counts.
		{"lower, breaking only at its own generation", breakingAtTwoAdditiveAtThree, 2, map[NewerPolicy]want{
			NewerRefuseBreaking: {verdict: ownerOlder, recorded: 3},
			NewerRefuse:         {verdict: ownerOlder, recorded: 3, refused: true},
			NewerAllow:          {verdict: ownerOlder, recorded: 3},
		}},
		{"lower, breaking two generations back", breakingAtTwoAdditiveAtThree, 1, map[NewerPolicy]want{
			NewerRefuseBreaking: {verdict: ownerOlder, recorded: 3, breaking: []int64{2}, refused: true},
			NewerRefuse:         {verdict: ownerOlder, recorded: 3, breaking: []int64{2}, refused: true},
			NewerAllow:          {verdict: ownerOlder, recorded: 3, breaking: []int64{2}},
		}},
		// The highest generation is read over every row (decision A5): the
		// state row at 2 is not the last word when a change recorded 3.
		{"stopped before its state row, same release", stoppedBeforeState, 3, same(want{verdict: ownerSame, recorded: 3})},
		{"stopped before its state row, older release", stoppedBeforeState, 2, map[NewerPolicy]want{
			NewerRefuseBreaking: {verdict: ownerOlder, recorded: 3},
			NewerRefuse:         {verdict: ownerOlder, recorded: 3, refused: true},
			NewerAllow:          {verdict: ownerOlder, recorded: 3},
		}},
		{"another owner's newer rows", othersNewer, 1, same(want{verdict: ownerSame, recorded: 1})},
		// A to B to A: the return to A is generation 3, so the release that
		// made it is the database's, the next is new, and the release of
		// generation 1 is older even though its tables are the database's
		// again: a breaking change was recorded after it, and the rule reads
		// the record, not the shapes.
		{"A to B to A, the release that returned", aToBToA, 3, same(want{verdict: ownerSame, recorded: 3})},
		{"A to B to A, the next release", aToBToA, 4, same(want{verdict: ownerNew, recorded: 3})},
		{"A to B to A, the release of B", aToBToA, 2, map[NewerPolicy]want{
			NewerRefuseBreaking: {verdict: ownerOlder, recorded: 3},
			NewerRefuse:         {verdict: ownerOlder, recorded: 3, refused: true},
			NewerAllow:          {verdict: ownerOlder, recorded: 3},
		}},
		{"A to B to A, the first release of A", aToBToA, 1, map[NewerPolicy]want{
			NewerRefuseBreaking: {verdict: ownerOlder, recorded: 3, breaking: []int64{2}, refused: true},
			NewerRefuse:         {verdict: ownerOlder, recorded: 3, breaking: []int64{2}, refused: true},
			NewerAllow:          {verdict: ownerOlder, recorded: 3, breaking: []int64{2}},
		}},
	}
	for _, tc := range cases {
		for _, p := range all {
			w, ok := tc.want[p]
			if !ok {
				t.Fatalf("%s: no want for policy %d", tc.name, p)
			}
			t.Run(fmt.Sprintf("%s/policy %d", tc.name, p), func(t *testing.T) {
				j, err := judgeOwner("acme/widgets", tc.rows, tc.contributed, p)
				var seqs []int64
				for _, r := range j.breaking {
					seqs = append(seqs, r.Seq)
				}
				if j.verdict != w.verdict || j.recorded != w.recorded || !slices.Equal(seqs, w.breaking) {
					t.Errorf("judged %d, recorded %d, breaking %v; want %d, %d, %v", j.verdict, j.recorded, seqs, w.verdict, w.recorded, w.breaking)
				}
				if got := errors.Is(err, ErrNewerDatabase); got != w.refused || (!w.refused && err != nil) {
					t.Fatalf("error %v; want refused = %v", err, w.refused)
				}
				if err == nil {
					return
				}
				msg := err.Error()
				for _, part := range []string{"acme/widgets", fmt.Sprintf("generation %d", tc.contributed), fmt.Sprintf("generation %d", w.recorded)} {
					if !strings.Contains(msg, part) {
						t.Errorf("the refusal %q does not say %q", msg, part)
					}
				}
				for _, r := range j.breaking {
					if !strings.Contains(msg, r.Name+" "+r.Detail+" (breaking)") {
						t.Errorf("the refusal %q does not name %s %s", msg, r.Name, r.Detail)
					}
				}
			})
		}
	}
}

// TestJudgeOwner_BehindIsTheOlderVerdictOnly turns judgements into the
// OwnerBehind a run reports: filled for an older release, zero otherwise.
func TestJudgeOwner_BehindIsTheOlderVerdictOnly(t *testing.T) {
	j, err := judgeOwner("acme/widgets", renamedAtTwo, 1, NewerAllow)
	if err != nil {
		t.Fatal(err)
	}
	b := j.behind("acme/widgets", 1)
	if b.Owner != "acme/widgets" || b.Generation != 1 || b.Recorded != 2 || len(b.Breaking) != 1 || b.Breaking[0].Detail != renamedAtTwo[1].Detail {
		t.Fatalf("behind = %+v", b)
	}
	j, err = judgeOwner("acme/widgets", renamedAtTwo, 2, NewerAllow)
	if err != nil {
		t.Fatal(err)
	}
	if b := j.behind("acme/widgets", 2); b.Owner != "" || b.Recorded != 0 || b.Breaking != nil {
		t.Fatalf("a release at the database's generation is behind: %+v", b)
	}
}

// TestJudgeOwner_RefusesAPolicyOutsideTheSet holds the closed set at its use:
// a policy that is none of the three fails, whatever the ledger holds,
// rather than starting by a default nobody chose.
func TestJudgeOwner_RefusesAPolicyOutsideTheSet(t *testing.T) {
	for _, rows := range [][]AppliedMigration{noRows, renamedAtTwo} {
		_, err := judgeOwner("acme/widgets", rows, 1, NewerAllow+1)
		if !errors.Is(err, errUnknownNewerPolicy) || errors.Is(err, ErrNewerDatabase) {
			t.Fatalf("policy %d: %v", NewerAllow+1, err)
		}
	}
}

// TestNewerPolicy_ZeroValueIsTheDefault pins the spec's default: a Config
// that says nothing about newer databases refuses only a breaking one.
func TestNewerPolicy_ZeroValueIsTheDefault(t *testing.T) {
	var p NewerPolicy
	if p != NewerRefuseBreaking {
		t.Fatalf("the zero NewerPolicy is %d, want NewerRefuseBreaking", p)
	}
}

// described is a Table whose description is given, for the state tests.
type described struct {
	t   schema.Table
	err error
}

func (d described) Build() (ddl.Script, error)      { return nil, nil }
func (d described) Describe() (schema.Table, error) { return d.t, d.err }

// stateTables is two tables of one owner.
func stateTables() []Table {
	id := schema.Column{Name: "id", Type: schema.TypeBigInt}
	return []Table{
		described{t: schema.Table{Name: "widgets", Columns: []schema.Column{id}, PrimaryKey: []string{"id"}}},
		described{t: schema.Table{Name: "orders", Columns: []schema.Column{id, {Name: "widget_id", Type: schema.TypeBigInt}}}},
	}
}

// TestStateChecksum_IsTheCanonicalChecksumOfTheDescriptions holds the
// state's checksum to the encoding the canonical tests pin: d1 of every
// table's description in the dialect's engine, the same in any order, and
// different per engine, because the engine is in the encoding's header.
func TestStateChecksum_IsTheCanonicalChecksumOfTheDescriptions(t *testing.T) {
	ts := stateTables()
	c := Contribution{Owner: "acme/widgets", Generation: 1, Tables: ts}
	var descs []schema.Table
	for _, tb := range ts {
		d, _ := tb.Describe()
		descs = append(descs, d)
	}
	enc, err := canonicalEncoding(postgres.Dialect{}, descs, hints{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.StateChecksum(postgres.Dialect{})
	if err != nil || got != checksumD1(enc) {
		t.Fatalf("StateChecksum = %q, %v; want %q", got, err, checksumD1(enc))
	}
	reversed := c
	reversed.Tables = []Table{ts[1], ts[0]}
	if again, err := reversed.StateChecksum(postgres.Dialect{}); err != nil || again != got {
		t.Fatalf("the tables in another order give %q, %v; want %q", again, err, got)
	}
	if other, err := c.StateChecksum(sqlite.Dialect{}); err != nil || other == got {
		t.Fatalf("SQLite gives %q, %v; want a checksum of its own", other, err)
	}
	changed := c
	changed.Tables = ts[:1]
	if less, err := changed.StateChecksum(postgres.Dialect{}); err != nil || less == got {
		t.Fatalf("one table fewer gives %q, %v; want another checksum", less, err)
	}
}

// TestStateChecksum_Refusals names what has no state.
func TestStateChecksum_Refusals(t *testing.T) {
	boom := errors.New("widgets cannot be described")
	dup := stateTables()[0]
	cases := []struct {
		name   string
		d      render.Dialect
		tables []Table
		want   error
	}{
		{"a nil table", postgres.Dialect{}, []Table{nil}, ErrNilTable},
		{"a failing Describe", postgres.Dialect{}, []Table{described{err: boom}}, boom},
		{"two tables of one name", postgres.Dialect{}, []Table{dup, dup}, errAmbiguousDefinition},
		{"a dialect naming no engine", unnamedDialect{}, stateTables(), errNoEngineName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Contribution{Owner: "acme/widgets", Tables: tc.tables}.StateChecksum(tc.d)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "acme/widgets") {
				t.Fatalf("got %v, want %v naming the owner", err, tc.want)
			}
		})
	}
}

// TestStateChange_IsARowWithNoStatements is the change a run applies to
// record an owner's state: a state row under the contribution's generation,
// carrying the encoding, with nothing to execute and so transactional on
// every engine.
func TestStateChange_IsARowWithNoStatements(t *testing.T) {
	c := Contribution{Owner: "acme/widgets", Generation: 4, Tables: stateTables()}
	ch, err := stateChange(postgres.Dialect{}, c)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ownerState(postgres.Dialect{}, c)
	if ch.owner != "acme/widgets" || ch.kind != RowState || ch.generation != 4 || ch.state != want || len(ch.script) != 0 || ch.check != nil || ch.effect != "" {
		t.Fatalf("state change = %+v", ch)
	}
	if !ch.script.Transactional() || ch.rowDetail() != "state: 2 tables" {
		t.Fatalf("transactional %v, detail %q", ch.script.Transactional(), ch.rowDetail())
	}
	if _, err := stateChange(postgres.Dialect{}, Contribution{Owner: "acme/widgets", Tables: []Table{nil}}); !errors.Is(err, ErrNilTable) {
		t.Fatalf("a nil table: %v", err)
	}
}
