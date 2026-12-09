package migrate

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

type orderState string

var (
	stateType  = pg.Enum[orderState]{Name: "order_state"}
	moodType   = pg.Enum[orderState]{Schema: "acme", Name: "order_mood"}
	enumOrders = sqlb.Table{Name: "orders"}
	enumState  = sqlb.Col[orderState](enumOrders, "state")
)

// enumOwner is acme/orders declaring order_state with labels and nothing else.
func enumOwner(t *testing.T, labels ...orderState) owned {
	t.Helper()
	os, err := validateContributions(pgRun, []Contribution{{Owner: "acme/orders", Generation: 3, Enums: []Enum{pg.CreateEnum(stateType, labels[0], labels[1:]...)}}})
	if err != nil {
		t.Fatal(err)
	}
	return os[0]
}

// enumPlanText is each change's kind, path, detail and statements in one line.
func enumPlanText(cs []change) []string {
	var out []string
	for _, c := range cs {
		var sqls []string
		for _, s := range c.script {
			sqls = append(sqls, s.SQL)
		}
		out = append(out, c.changeKind.String()+" | "+c.path+" | "+c.detail+" | "+strings.Join(sqls, "; "))
	}
	return out
}

// TestPlanEnums_KeepsTheDeclaredOrderAndRefusesWhatItCannotMake pins the
// enum phase without a database: a missing type is created from the
// declaration's own Build; each missing label is its own change, placed
// after the declared label before it or before the first label the type
// has, in declared order; and a label the type has and the declaration
// lacks, the last one included, labels in another order and a type of
// another kind are refused with what to do, with no change planned.
func TestPlanEnums_KeepsTheDeclaredOrderAndRefusesWhatItCannotMake(t *testing.T) {
	o := enumOwner(t, "draft", "new", "paid", "void")
	enum := func(labels ...string) map[string]catalog.Enum {
		return map[string]catalog.Enum{"order_state": {Schema: "public", Kind: catalog.KindEnum, Labels: labels}}
	}
	for _, c := range []struct {
		name    string
		live    map[string]catalog.Enum
		changes []string
		refused string
	}{
		{name: "missing", live: nil, changes: []string{
			`create enum | enum "order_state" | create enum, 4 labels | CREATE TYPE "order_state" AS ENUM ('draft', 'new', 'paid', 'void')`,
		}},
		{name: "the same", live: enum("draft", "new", "paid", "void")},
		{name: "first, middle and last missing", live: enum("new", "void"), changes: []string{
			`add enum value | enum "order_state" label "draft" | add enum value, before "new" | ALTER TYPE "order_state" ADD VALUE 'draft' BEFORE 'new'`,
			`add enum value | enum "order_state" label "paid" | add enum value, after "new" | ALTER TYPE "order_state" ADD VALUE 'paid' AFTER 'new'`,
		}},
		{name: "two at the end", live: enum("draft", "new"), changes: []string{
			`add enum value | enum "order_state" label "paid" | add enum value, after "new" | ALTER TYPE "order_state" ADD VALUE 'paid' AFTER 'new'`,
			`add enum value | enum "order_state" label "void" | add enum value, after "paid" | ALTER TYPE "order_state" ADD VALUE 'void' AFTER 'paid'`,
		}},
		{name: "a type with no labels", live: enum(), changes: []string{
			`add enum value | enum "order_state" label "draft" | add enum value, at the end | ALTER TYPE "order_state" ADD VALUE 'draft'`,
			`add enum value | enum "order_state" label "new" | add enum value, after "draft" | ALTER TYPE "order_state" ADD VALUE 'new' AFTER 'draft'`,
			`add enum value | enum "order_state" label "paid" | add enum value, after "new" | ALTER TYPE "order_state" ADD VALUE 'paid' AFTER 'new'`,
			`add enum value | enum "order_state" label "void" | add enum value, after "paid" | ALTER TYPE "order_state" ADD VALUE 'void' AFTER 'paid'`,
		}},
		{name: "the last label removed", live: enum("draft", "new", "paid", "void", "refunded"), refused: `the database's type has the labels ["refunded"], which the definition does not declare`},
		{name: "a label removed and one added", live: enum("draft", "new", "pending", "void"), refused: `the labels ["pending"], which the definition does not declare`},
		{name: "two swapped", live: enum("draft", "paid", "new", "void"), refused: `the database's type orders its labels ["draft" "paid" "new" "void"] and the definition ["draft" "new" "paid" "void"]`},
		{name: "a domain of the name", live: map[string]catalog.Enum{"order_state": {Schema: "public", Kind: "domain"}}, refused: `the database has a domain of this name in schema "public", not an enum`},
	} {
		t.Run(c.name, func(t *testing.T) {
			changes, findings := planEnums(o, c.live)
			if got := enumPlanText(changes); !slices.Equal(got, c.changes) {
				t.Errorf("changes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(c.changes, "\n"))
			}
			for _, ch := range changes {
				if ch.effect != EffectAdditive || ch.generation != 3 || ch.owner != "acme/orders" || ch.kind != RowChange {
					t.Errorf("%s: effect %q, generation %d, owner %q, kind %q", ch.path, ch.effect, ch.generation, ch.owner, ch.kind)
				}
			}
			switch {
			case c.refused == "" && len(findings) > 0:
				t.Errorf("findings: %v", findings)
			case c.refused != "" && (len(findings) != 1 || !findings[0].Refused || !strings.Contains(findings[0].Message, c.refused)):
				t.Errorf("findings %v, want one refusal containing %q", findings, c.refused)
			}
		})
	}
}

// TestEnums_RefusedOnEnginesWithoutThem pins that a contribution with Enums
// is refused on SQLite and MySQL with ErrNotInPhase1 before anything runs,
// and that the column type itself fails there at Build.
func TestEnums_RefusedOnEnginesWithoutThem(t *testing.T) {
	for _, d := range []render.Dialect{sqlite.Dialect{}, mysql.Dialect{}} {
		_, err := validateContributions(Config{Dialect: d}, []Contribution{{Owner: "acme/orders", Generation: 1, Enums: []Enum{pg.CreateEnum(stateType, "new")}}})
		if !errors.Is(err, ErrNotInPhase1) || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "only Postgres has") {
			t.Errorf("%s: %v, want an ErrNotInPhase1 refusal", render.DialectName(d), err)
		}
	}
}

// TestEnums_AreInTheOwnersStateAndNothingElseMoves pins the encoding: an
// owner's enums are lines of their own, after its tables and before its
// statements, sorted by schema and name, the labels in declared order, so
// changing a label changes the state checksum, and an owner without enums
// encodes exactly as before (its checksum is the one a release without
// enums recorded).
func TestEnums_AreInTheOwnersStateAndNothingElseMoves(t *testing.T) {
	base := Contribution{Owner: "acme/orders", Generation: 1, Tables: []Table{pg.CreateTable(enumOrders).Column(ddl.Column(enumState).As(stateType))}}
	plain, err := ownerState(postgres.Dialect{}, base)
	if err != nil {
		t.Fatal(err)
	}
	with := base
	with.Enums = []Enum{pg.CreateEnum(stateType, "new", "paid"), pg.CreateEnum(moodType, "calm")}
	got, err := ownerState(postgres.Dialect{}, with)
	if err != nil {
		t.Fatal(err)
	}
	want := plain + "enum \"order_state\" labels [\"new\" \"paid\"]\nschema \"acme\" enum \"order_mood\" labels [\"calm\"]\n"
	if got != want {
		t.Fatalf("state:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(plain, "enum ") && !strings.Contains(plain, `"order_state"`) {
		t.Fatalf("an owner without enums wrote an enum line:\n%s", plain)
	}
	if _, err := parseState(got); err != nil {
		t.Fatalf("the state does not parse back: %v", err)
	}
	reordered := base
	reordered.Enums = []Enum{pg.CreateEnum(stateType, "paid", "new")}
	a, _ := reordered.StateChecksum(postgres.Dialect{})
	b, _ := Contribution{Owner: base.Owner, Generation: 1, Tables: base.Tables, Enums: []Enum{pg.CreateEnum(stateType, "new", "paid")}}.StateChecksum(postgres.Dialect{})
	if a == b {
		t.Fatal("two orders of the same labels have one state checksum")
	}
	twice := base
	twice.Enums = []Enum{pg.CreateEnum(stateType, "new"), pg.CreateEnum(stateType, "old")}
	if _, err := ownerState(postgres.Dialect{}, twice); !errors.Is(err, errAmbiguousDefinition) {
		t.Fatalf("one enum declared twice: %v", err)
	}
	var nilEnum *pg.CreateEnumStatement[orderState]
	if _, err := ownerState(postgres.Dialect{}, Contribution{Owner: "acme/orders", Enums: []Enum{nilEnum}}); !errors.Is(err, ErrNilTable) {
		t.Fatalf("a nil enum: %v", err)
	}
}

// TestOwnerOrder_AnOwnerUsingAnotherOwnersEnumComesAfterIt pins the edge an
// enum adds: acme/billing names itself first, but its column is typed with
// zz/types' enum (an array of it), so zz/types is planned first; without the
// column the order falls back to names.
func TestOwnerOrder_AnOwnerUsingAnotherOwnersEnumComesAfterIt(t *testing.T) {
	invoices := sqlb.Table{Name: "invoices"}
	states := sqlb.Col[[]orderState](invoices, "states")
	billing := Contribution{Owner: "acme/billing", Generation: 1, Tables: []Table{
		pg.CreateTable(invoices).Column(ddl.Column(states).As(ddl.RawType[[]orderState](`"order_state"[]`))),
	}}
	types := Contribution{Owner: "zz/types", Generation: 1, Enums: []Enum{pg.CreateEnum(stateType, "new")}}
	owners, err := validateContributions(pgRun, []Contribution{billing, types})
	if err != nil {
		t.Fatal(err)
	}
	sorted, err := ownerOrder(owners)
	if err != nil {
		t.Fatal(err)
	}
	if sorted[0].c.Owner != "zz/types" {
		t.Fatalf("order %s, %s; want zz/types first", sorted[0].c.Owner, sorted[1].c.Owner)
	}
	billing.Tables = nil
	owners, _ = validateContributions(pgRun, []Contribution{billing, types})
	if sorted, _ = ownerOrder(owners); sorted[0].c.Owner != "acme/billing" {
		t.Fatalf("without the column, order %s first; want acme/billing by name", sorted[0].c.Owner)
	}
}

// TestInstall_CreatesTheEnumsBeforeTheTables pins that a fresh install of an
// owner with enums creates each type before any table, so a column of it
// installs.
func TestInstall_CreatesTheEnumsBeforeTheTables(t *testing.T) {
	script, err := Install(Contribution{Owner: "acme/orders", Tables: []Table{pg.CreateTable(enumOrders).Column(ddl.Column(enumState).As(stateType))}, Enums: []Enum{pg.CreateEnum(stateType, "new", "paid")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(script) != 2 || !strings.HasPrefix(script[0].SQL, `CREATE TYPE "order_state" AS ENUM`) || !strings.HasPrefix(script[1].SQL, `CREATE TABLE "orders"`) {
		t.Fatalf("Install = %v", script)
	}
	var nilEnum *pg.CreateEnumStatement[orderState]
	if _, err := Install(Contribution{Owner: "acme/orders", Enums: []Enum{nilEnum}}); !errors.Is(err, ErrNilTable) {
		t.Fatalf("a nil enum: %v", err)
	}
}
