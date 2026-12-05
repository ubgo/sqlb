package ddl_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TestDescribe_ColumnsComeFromTheDefinitions pins the column half of the
// description: an inferred type is portable, As with Portable is portable, a
// RawType is Raw, nullability follows the definition, and the default is the
// literal or expression the dialect writes.
func TestDescribe_ColumnsComeFromTheDefinitions(t *testing.T) {
	got, err := ddl.NewCreateTable(postgres.Dialect{}, users).Column(
		ddl.Column(id), ddl.Column(email).As(ddl.RawType[string]("citext")), ddl.Column(nick),
		ddl.Column(stat).Default("active"), ddl.Column(created).DefaultExpr(expr.Literal[time.Time]("now()")),
		ddl.Column(phone).As(ddl.Portable[*string](schema.TypeUUID)).NotNull(),
	).Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := schema.Table{Name: "users", Alias: "u", Columns: []schema.Column{
		{Name: "id", Type: schema.TypeBigInt},
		{Name: "email", Raw: "citext"},
		{Name: "nick", Type: schema.TypeText, Nullable: true},
		{Name: "status", Type: schema.TypeText, Default: "'active'"},
		{Name: "created_at", Type: schema.TypeTimestamp, Default: "(now())"},
		{Name: "phone", Type: schema.TypeUUID},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if err := func() error { s, err := schema.New("t", got); _ = s; return err }(); err != nil {
		t.Fatalf("the description is not a valid schema.Table: %v", err)
	}
}

// keyClause is an engine clause that describes a primary key, as pg's does.
type keyClause struct {
	ddl.TableClause[postgres.Dialect]
}

func (keyClause) DescribeInto(t *schema.Table) { t.PrimaryKey = []string{"id"} }

// TestDescribe_ClausesThatDescribeThemselves pins the clause half: a clause
// implementing Describer contributes, one that does not is left out.
func TestDescribe_ClausesThatDescribeThemselves(t *testing.T) {
	plain := ddl.NewTableClause[postgres.Dialect](ddl.PositionModifier, func(*render.Args) string { return "UNLOGGED" })
	pk := keyClause{ddl.NewTableClause[postgres.Dialect](ddl.PositionElement, func(*render.Args) string { return `PRIMARY KEY ("id")` })}
	got, err := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id)).Clause(plain, pk).Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.PrimaryKey, []string{"id"}) || len(got.Indexes) != 0 {
		t.Fatalf("got %+v", got)
	}
}

// TestDescribe_FailsWhereBuildWould pins that a column Build could not spell
// fails Describe too, so a description never exists for DDL that does not.
func TestDescribe_FailsWhereBuildWould(t *testing.T) {
	if _, err := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(profile)).Describe(); err == nil {
		t.Error("a json.RawMessage with no type was described")
	}
	if _, err := ddl.NewCreateTable(sqlite.Dialect{}, users).Column(ddl.Column(created).Default(time.Now())).Describe(); err == nil {
		t.Error("a SQLite time default was described")
	}
	// Every other reason Build refuses a statement refuses its description.
	undefined := ddl.NewTableClauseOn[postgres.Dialect](ddl.PositionElement, []ddl.ColumnRef{email}, func(*render.Args) string { return `UNIQUE ("email")` })
	for name, stmt := range map[string]*ddl.CreateTableReady[postgres.Dialect]{
		"a column of another table":    ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(sUserID)),
		"a column twice":               ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id), ddl.Column(id)),
		"a key on an undefined column": ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id)).Clause(undefined),
		"an unknown position": ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id)).
			Clause(ddl.NewTableClause[postgres.Dialect](ddl.Position(99), func(*render.Args) string { return "X" })),
		"a default on a generated column": ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(nick).Default(nil)).
			Clause(ddl.NewDescribedColumnClause[postgres.Dialect](0, nick, ddl.PartComputed,
				func(*render.Args) string { return `GENERATED ALWAYS AS ('x') STORED` },
				func(c *schema.Column, _ *render.Args) { c.Generated = schema.Generated{Expr: "'x'", Stored: true} })),
		"a check of another table": ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id)).
			Constraint(ddl.Check(ddl.TableConstraint{Table: sessions, Name: "sessions_ok"}, expr.Eq(sUserID, 1))),
	} {
		_, buildErr := stmt.Build()
		if buildErr == nil {
			t.Fatalf("%s: Build accepted it, so this case tests nothing", name)
		}
		if _, err := stmt.Describe(); !errors.Is(err, buildErr) && (err == nil || err.Error() != buildErr.Error()) {
			t.Errorf("%s: Describe returned %v, Build %v", name, err, buildErr)
		}
	}
}

// TestDescribe_ChecksAreWrittenAsTheStatementWritesThem pins that a ddl.Check
// is described by its name and its predicate, rendered in the statement's own
// dialect with columns bare: the same backslash is E'...' on Postgres and a
// plain literal on SQLite, exactly as each Build writes it.
func TestDescribe_ChecksAreWrittenAsTheStatementWritesThem(t *testing.T) {
	con := ddl.TableConstraint{Table: users, Name: "users_email_ok"}
	ck := ddl.Check(con, expr.Eq(email, `a\b`))
	for _, tc := range []struct {
		name string
		desc func() (schema.Table, error)
		sql  func() (ddl.Script, error)
		want string
	}{
		{"postgres", ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(email)).Constraint(ck).Describe,
			ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(email)).Constraint(ck).Build, `"email" = E'a\\b'`},
		{"sqlite", ddl.NewCreateTable(sqlite.Dialect{}, users).Column(ddl.Column(email)).Constraint(ck).Describe,
			ddl.NewCreateTable(sqlite.Dialect{}, users).Column(ddl.Column(email)).Constraint(ck).Build, `"email" = 'a\b'`},
	} {
		got, err := tc.desc()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(got.Checks, []schema.Check{{Name: "users_email_ok", Expr: tc.want}}) {
			t.Errorf("%s: checks %+v", tc.name, got.Checks)
		}
		s, err := tc.sql()
		if err != nil || !strings.Contains(s[0].SQL, "CHECK ("+tc.want+")") {
			t.Errorf("%s: the description is not the text Build wrote: %v %v", tc.name, s, err)
		}
		if err := got.Validate(); err != nil {
			t.Errorf("%s: the description is invalid: %v", tc.name, err)
		}
	}
}

// TestDescribe_ColumnClausesDescribeTheirColumn pins the routing of a
// ColumnClauseDescriber: the clause is handed the description of the column
// it names, with the statement's Args in bare mode, so an expression it
// writes there is unqualified even though its column carries an alias; a
// clause that does not describe changes nothing; and a computed column is
// described nullable, because the statement writes no NOT NULL on one.
func TestDescribe_ColumnClausesDescribeTheirColumn(t *testing.T) {
	gen := ddl.NewDescribedColumnClause[postgres.Dialect](0, nick, ddl.PartComputed,
		func(*render.Args) string { return `GENERATED ALWAYS AS (lower("email")) STORED` },
		func(c *schema.Column, a *render.Args) {
			c.Generated = schema.Generated{Expr: expr.Lower(email).SQL(a), Stored: true}
		})
	plain := ddl.NewColumnClause[postgres.Dialect](email, ddl.PartAfterType, func(*render.Args) string { return `COLLATE "C"` })
	stmt := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(email), ddl.Column(nick).NotNull()).Clause(plain, gen)
	got, err := stmt.Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Column{
		{Name: "email", Type: schema.TypeText},
		{Name: "nick", Type: schema.TypeText, Nullable: true, Generated: schema.Generated{Expr: `lower("email")`, Stored: true}},
	}
	if !reflect.DeepEqual(got.Columns, want) {
		t.Fatalf("got  %+v\nwant %+v", got.Columns, want)
	}
	s, err := stmt.Build()
	if err != nil || strings.Contains(s[0].SQL, `"nick" text NOT NULL`) {
		t.Fatalf("the statement wrote NOT NULL on the computed column, so the description is wrong: %v %v", s, err)
	}
}

// TestDescribe_DescribedColumnClauseKeepsItsRank pins that a described
// column clause made with a rank is still sorted by it: the description is
// added beside the clause, not by wrapping it in a value that hides its
// OptionRank, which would let a Postgres COLLATE render before STORAGE.
func TestDescribe_DescribedColumnClauseKeepsItsRank(t *testing.T) {
	first := ddl.NewRankedColumnClause[postgres.Dialect](1, email, ddl.PartAfterType, func(*render.Args) string { return "FIRST" })
	second := ddl.NewDescribedColumnClause[postgres.Dialect](2, email, ddl.PartAfterType,
		func(*render.Args) string { return "SECOND" }, func(c *schema.Column, _ *render.Args) { c.Collation = "C" })
	s, err := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(email)).Clause(second, first).Build()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s[0].SQL, "FIRST SECOND") {
		t.Fatalf("the ranked order was lost: %s", s[0].SQL)
	}
}

// TestDescribe_FailsWhenADescriberFails pins that an error a describer
// records on the Args fails Describe rather than leaving a hole in the
// description: a described column clause made with no describe function is
// refused with ErrZeroValue.
func TestDescribe_FailsWhenADescriberFails(t *testing.T) {
	broken := ddl.NewDescribedColumnClause[postgres.Dialect](0, email, ddl.PartAfterType, func(*render.Args) string { return `COLLATE "C"` }, nil)
	if _, err := ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(email)).Clause(broken).Describe(); !errors.Is(err, ddl.ErrZeroValue) {
		t.Fatalf("got %v, want ErrZeroValue", err)
	}
}

// TestConstraintRef_NamesAUniversalCheck reads back the TableConstraint a
// check was declared with, through Check and OneOf, and reports false for a
// constraint that failed when it was made and for nil, so a caller never
// takes one of those for a named check.
func TestConstraintRef_NamesAUniversalCheck(t *testing.T) {
	positive := ddl.TableConstraint{Table: users, Name: "users_id_positive"}
	known := ddl.TableConstraint{Table: users, Name: "users_email_known"}
	for name, c := range map[string]struct {
		con  ddl.Constraint
		want ddl.TableConstraint
	}{
		"Check": {ddl.Check(positive, expr.Greater(id, int64(0))), positive},
		"OneOf": {ddl.OneOf(known, email, "a@example.com"), known},
	} {
		got, ok := ddl.ConstraintRef(c.con)
		if !ok || got != c.want {
			t.Errorf("%s: got %+v, %t; want %+v", name, got, ok, c.want)
		}
	}
	for name, c := range map[string]ddl.Constraint{"empty OneOf": ddl.OneOf(known, email), "nil": nil} {
		if got, ok := ddl.ConstraintRef(c); ok || got != (ddl.TableConstraint{}) {
			t.Errorf("%s: got %+v, %t; want the zero value and false", name, got, ok)
		}
	}
}
