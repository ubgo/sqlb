package ddl_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/schema"
)

// fakeIndex is a ddl.CarriedIndex for Postgres made here, so ddl's own tests
// carry an index without importing an engine package. pg, sqlite and mysql's
// real CreateIndexReady are tested in their packages.
type fakeIndex struct {
	name     string
	table    expr.Table
	cols     []ddl.ColumnRef
	buildErr error
	descErr  error
}

func (fakeIndex) CarriedIndexOf(postgres.Dialect) {}
func (f fakeIndex) IndexName() string             { return f.name }
func (f fakeIndex) ClauseTable() expr.Table       { return f.table }
func (f fakeIndex) NamedColumns() []ddl.ColumnRef {
	return f.cols
}
func (f fakeIndex) BuildIndex(ifNotExists bool) (ddl.Script, error) {
	if f.buildErr != nil {
		return nil, f.buildErr
	}
	ine := ""
	if ifNotExists {
		ine = " IF NOT EXISTS"
	}
	return ddl.Script{{SQL: "CREATE INDEX" + ine + " " + f.name, Transactional: true}}, nil
}
func (f fakeIndex) Describe() (schema.Index, error) {
	if f.descErr != nil {
		return schema.Index{}, f.descErr
	}
	names := make([]string, len(f.cols))
	for i, c := range f.cols {
		names[i] = c.Name()
	}
	return schema.Index{Name: f.name, Columns: names}, nil
}

func ixOn(name string, cols ...ddl.ColumnRef) fakeIndex {
	return fakeIndex{name: name, table: users, cols: cols}
}

// TestCreateTable_ColumnsTakesASlice pins fix one: a slice of definitions is
// passed as it is, renders exactly what Column(defs[0], defs[1:]...) renders,
// and an empty one is refused at Build and Describe with ErrNoColumns rather
// than rendering a table with no column.
func TestCreateTable_ColumnsTakesASlice(t *testing.T) {
	defs := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(email)}
	got := one(t)(ddl.NewCreateTable(postgres.Dialect{}, users).Columns(defs).Build())
	want := one(t)(ddl.NewCreateTable(postgres.Dialect{}, users).Column(defs[0], defs[1:]...).Build())
	if got != want {
		t.Fatalf("Columns and Column differ:\n%s\n%s", got, want)
	}
	for _, empty := range [][]ddl.ColumnSpec{nil, {}} {
		q := ddl.NewCreateTable(postgres.Dialect{}, users).Columns(empty)
		if _, err := q.Build(); !errors.Is(err, ddl.ErrNoColumns) {
			t.Fatalf("an empty list built: %v", err)
		}
		if _, err := q.Describe(); !errors.Is(err, ddl.ErrNoColumns) {
			t.Fatalf("an empty list described: %v", err)
		}
		// A column added afterwards completes it, as on any Ready form.
		one(t)(q.Column(ddl.Column(id)).Build())
	}
}

// TestCreateTable_CarriesItsIndexes pins fix three at the ddl level: the
// CREATE TABLE comes first and its indexes follow in the order given, from
// either form, and Describe lists them after the keys written inside it.
func TestCreateTable_CarriesItsIndexes(t *testing.T) {
	q := ddl.NewCreateTable(postgres.Dialect{}, users).Index(ixOn("users_email", email)).
		Column(ddl.Column(id), ddl.Column(email), ddl.Column(stat)).Index(ixOn("users_status", stat))
	s, err := q.Build()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(s.SQL(), ";\n")
	want := `CREATE TABLE "users" ("id" BIGINT NOT NULL, "email" TEXT NOT NULL, "status" TEXT NOT NULL);
CREATE INDEX users_email;
CREATE INDEX users_status`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	d, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	wantIx := []schema.Index{{Name: "users_email", Columns: []string{"email"}}, {Name: "users_status", Columns: []string{"status"}}}
	if !reflect.DeepEqual(d.Indexes, wantIx) {
		t.Fatalf("described %+v", d.Indexes)
	}
}

// TestCreateTable_IfNotExistsReachesItsIndexes pins the coherence rule: a
// repeatable table makes every index it carries repeatable, since a second
// run skips the table and would fail on the first plain index; an index that
// asked for IF NOT EXISTS on a table that did not keeps it, which the real
// engines' tests show.
func TestCreateTable_IfNotExistsReachesItsIndexes(t *testing.T) {
	base := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id)).Index(ixOn("users_id", id))
	plain, err := base.Build()
	if err != nil {
		t.Fatal(err)
	}
	if plain[1].SQL != "CREATE INDEX users_id" {
		t.Fatalf("plain: %s", plain[1].SQL)
	}
	for name, q := range map[string]interface {
		Build() (ddl.Script, error)
	}{
		"Ready.IfNotExists": base.IfNotExists(),
		"Query.IfNotExists": ddl.NewCreateTable(postgres.Dialect{}, users).IfNotExists().Column(ddl.Column(id)).Index(ixOn("users_id", id)),
	} {
		s, err := q.Build()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(s[0].SQL, "CREATE TABLE IF NOT EXISTS") || s[1].SQL != "CREATE INDEX IF NOT EXISTS users_id" {
			t.Errorf("%s: %v", name, s.SQL())
		}
	}
}

// TestCreateTable_RefusesAnIndexThatIsNotItsOwn pins every refusal: an index
// on another table (ErrForeignColumn, as a constraint of another table is), on
// a column this statement does not define (ErrUnknownColumn), two of one name
// (ErrDuplicateIndex), a nil index (ErrZeroValue), and an index whose own
// Build fails. Describe fails wherever Build does.
func TestCreateTable_RefusesAnIndexThatIsNotItsOwn(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		ix   []ddl.CarriedIndex[postgres.Dialect]
		want error
	}{
		"another table":        {[]ddl.CarriedIndex[postgres.Dialect]{fakeIndex{name: "s_user", table: sessions, cols: []ddl.ColumnRef{sUserID}}}, ddl.ErrForeignColumn},
		"another schema":       {[]ddl.CarriedIndex[postgres.Dialect]{fakeIndex{name: "x", table: expr.Table{Schema: "other", Name: "users"}}}, ddl.ErrForeignColumn},
		"undefined column":     {[]ddl.CarriedIndex[postgres.Dialect]{ixOn("users_email", email)}, ddl.ErrUnknownColumn},
		"duplicate name":       {[]ddl.CarriedIndex[postgres.Dialect]{ixOn("users_id", id), ixOn("users_id", id)}, ddl.ErrDuplicateIndex},
		"nil":                  {[]ddl.CarriedIndex[postgres.Dialect]{nil}, ddl.ErrZeroValue},
		"the index's build":    {[]ddl.CarriedIndex[postgres.Dialect]{fakeIndex{name: "x", table: users, buildErr: boom}}, boom},
		"the index's describe": {[]ddl.CarriedIndex[postgres.Dialect]{fakeIndex{name: "x", table: users, descErr: boom}}, boom},
	} {
		t.Run(name, func(t *testing.T) {
			q := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id)).Index(tc.ix...)
			_, berr := q.Build()
			_, derr := q.Describe()
			if name == "the index's describe" {
				// Build does not describe an index unless a TableChecker asks.
				if berr != nil {
					t.Fatalf("build: %v", berr)
				}
			} else if !errors.Is(berr, tc.want) {
				t.Fatalf("build: %v, want %v", berr, tc.want)
			}
			if !errors.Is(derr, tc.want) {
				t.Fatalf("describe: %v, want %v", derr, tc.want)
			}
		})
	}
}

// TestCreateTable_NamesAnIndexItCannotDescribe pins that an index whose
// Describe reports ErrNotDescribable, an expression key, is left out of the
// table's Indexes and named in its EngineIndexes, so a tool comparing the
// table with a database still knows it was declared, and is still built.
func TestCreateTable_NamesAnIndexItCannotDescribe(t *testing.T) {
	q := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id)).
		Index(fakeIndex{name: "users_expr", table: users, descErr: ddl.ErrNotDescribable}, ixOn("users_id", id))
	s, err := q.Build()
	if err != nil || len(s) != 3 {
		t.Fatalf("%v %v", s.SQL(), err)
	}
	d, err := q.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Indexes, []schema.Index{{Name: "users_id", Columns: []string{"id"}}}) {
		t.Fatalf("described %+v", d.Indexes)
	}
	if !reflect.DeepEqual(d.EngineIndexes, []schema.EngineIndexRef{{Name: "users_expr"}}) {
		t.Fatalf("engine indexes %+v", d.EngineIndexes)
	}
}
