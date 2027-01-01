package pg_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/schema"
)

// TestDescribe_PostgresKeysAndReferences pins what the Postgres clauses add to
// a description, and that two described tables order by their foreign key in
// a schema.Set, which is what a migration planner needs from them.
func TestDescribe_PostgresKeysAndReferences(t *testing.T) {
	users, err := pg.CreateTable(tUsers).Column(ddl.Column(tUserID), ddl.Column(tTenantID), ddl.Column(tEmail)).
		Clause(pg.Identity(tUserID, pg.Always), pg.PrimaryKey(tUserID), pg.Unique(pg.TableConstraint{Table: tEmail.Table(), Name: "users_email"}, tEmail), pg.Unlogged()).Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(users.PrimaryKey, []string{"id"}) ||
		!reflect.DeepEqual(users.Indexes, []schema.Index{{Name: "users_email", Columns: []string{"email"}, Unique: true, Method: "btree"}}) {
		t.Fatalf("users: %+v", users)
	}
	sessions, err := pg.CreateTable(tSessions).Column(ddl.Column(tSessID), ddl.Column(tSessUser)).
		Clause(pg.PrimaryKey(tSessID), pg.ForeignKey(pg.TableConstraint{Table: tSessUser.Table(), Name: "sessions_user_fk"}, pg.RefPair(tSessUser, tUserID)).OnDelete(pg.RefCascade)).Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.ForeignKey{{Name: "sessions_user_fk", Columns: []string{"user_id"}, RefTable: "auth.users", RefColumns: []string{"id"}, OnDelete: schema.Cascade}}
	if !reflect.DeepEqual(sessions.ForeignKeys, want) {
		t.Fatalf("sessions: %+v", sessions.ForeignKeys)
	}
	set, err := schema.New("app", sessions, users)
	if err != nil {
		t.Fatal(err)
	}
	sorted, err := set.Sorted()
	if err != nil {
		t.Fatal(err)
	}
	if sorted[0].Name != "users" || sorted[1].Name != "sessions" {
		t.Fatalf("order %s, %s", sorted[0].Name, sorted[1].Name)
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("the described set is invalid: %v", err)
	}
}

// TestDescribe_PostgresCreateIndex pins what a CREATE INDEX describes: its
// columns, uniqueness, every key's order as the builder was given it, and a
// partial index's predicate exactly as Build writes it; an expression key is
// refused rather than described as a column list, and a statement Build
// refuses is not described.
func TestDescribe_PostgresCreateIndex(t *testing.T) {
	stmt := pg.CreateIndex(pg.Index{Name: "users_recent"}, tUsers).Unique().
		On(pg.IndexKey(tTenantID), pg.IndexKey(tUserID).Desc().NullsLast(), pg.IndexKey(tEmail).Asc()).
		Where(sqlb.IsNull(tEmail))
	got, err := stmt.Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := schema.Index{
		Name: "users_recent", Columns: []string{"tenant_id", "id", "email"}, Unique: true,
		Orders: []schema.KeyOrder{{}, {Direction: schema.Descending, Nulls: schema.NullsLast}, {Direction: schema.Ascending}},
		Where:  `"email" IS NULL`,
		Method: "btree",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	s, err := stmt.Build()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(s[0].SQL, " WHERE "+want.Where) {
		t.Fatalf("the description's predicate is not the one Build writes: %s", s[0].SQL)
	}
	if err := (schema.Table{Name: "users", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}, {Name: "tenant_id", Type: schema.TypeBigInt}, {Name: "email", Type: schema.TypeText}}, Indexes: []schema.Index{got}}).Validate(); err != nil {
		t.Fatalf("a described index does not validate: %v", err)
	}
	plain, err := pg.CreateIndex(pg.Index{Name: "users_email"}, tUsers).On(pg.IndexKey(tEmail)).Describe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain, schema.Index{Name: "users_email", Columns: []string{"email"}, Orders: []schema.KeyOrder{{}}, Method: "btree"}) {
		t.Fatalf("plain: %+v", plain)
	}
	nnd, err := pg.CreateIndex(pg.Index{Name: "users_email_key"}, tUsers).Unique().On(pg.IndexKey(tEmail)).NullsNotDistinct().Describe()
	if err != nil || !nnd.NullsNotDistinct || !nnd.Unique {
		t.Fatalf("a NULLS NOT DISTINCT index describes %+v (%v)", nnd, err)
	}
	if plain.NullsNotDistinct || got.NullsNotDistinct {
		t.Fatal("an index not declared NULLS NOT DISTINCT describes it")
	}
	table, err := pg.CreateTable(tUsers).Column(ddl.Column(tUserID), ddl.Column(tEmail), ddl.Column(tNick)).Clause(
		pg.Unique(pg.TableConstraint{Table: tUsers, Name: "users_email_u"}, tEmail).NullsNotDistinct(),
		pg.Unique(pg.TableConstraint{Table: tUsers, Name: "users_nick_u"}, tNick),
	).Describe()
	if err != nil || len(table.Indexes) != 2 || !table.Indexes[0].NullsNotDistinct || table.Indexes[1].NullsNotDistinct {
		t.Fatalf("the UNIQUE constraints describe %+v (%v), want the first NULLS NOT DISTINCT only", table.Indexes, err)
	}
	if _, err := pg.CreateIndex(pg.Index{Name: "users_lower"}, tUsers).On(pg.IndexExpr(sqlb.Lower(tEmail))).Describe(); !errors.Is(err, ddl.ErrNotDescribable) {
		t.Fatalf("an expression key: %v", err)
	}
	if _, err := pg.CreateIndex(pg.Index{Name: "x"}, tUsers).On(pg.IndexKey(sqlb.Col[int64](tSessions, "id"))).Describe(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Fatalf("a statement Build refuses: %v", err)
	}
}

// TestDescribe_PostgresIndexFacts pins what an index says beside its keys: its
// method, btree when none is named, its INCLUDE columns and the operator class
// of each key that names one; a UNIQUE constraint's index says the same of
// itself, and one WITHOUT OVERLAPS that it is a GiST index.
func TestDescribe_PostgresIndexFacts(t *testing.T) {
	ix, err := pg.CreateIndex(pg.Index{Name: "users_email"}, tUsers).Using(pg.GiST).
		On(pg.IndexKey(tTenantID), pg.IndexKey(tEmail).Opclass(pg.NewOpClass[string]("gist_trgm_ops"))).Include(tUserID, tNick).Describe()
	if err != nil {
		t.Fatal(err)
	}
	if ix.Method != "gist" || !reflect.DeepEqual(ix.Include, []string{"id", "nick"}) || !reflect.DeepEqual(ix.OpClasses, []schema.OpClass{{}, {Name: "gist_trgm_ops"}}) {
		t.Errorf("described %+v", ix)
	}
	during := sqlb.Col[pg.Range[time.Time]](tUsers, "during")
	table, err := pg.CreateTable(tUsers).Column(ddl.Column(tUserID), ddl.Column(tEmail), ddl.Column(tNick), ddl.Column(during).As(ddl.RawType[pg.Range[time.Time]]("tstzrange"))).Clause(
		pg.Unique(pg.TableConstraint{Table: tUsers, Name: "users_email_u"}, tEmail).Include(tNick),
		pg.Unique(pg.TableConstraint{Table: tUsers, Name: "users_during_u"}, tUserID).WithoutOverlaps(pg.Period(during)),
	).Describe()
	if err != nil || len(table.Indexes) != 2 {
		t.Fatalf("described %+v (%v)", table.Indexes, err)
	}
	if u := table.Indexes[0]; u.Method != "btree" || !reflect.DeepEqual(u.Include, []string{"nick"}) || u.OpClasses != nil {
		t.Errorf("the constraint describes %+v", u)
	}
	if u := table.Indexes[1]; u.Method != "gist" || u.Include != nil {
		t.Errorf("the constraint WITHOUT OVERLAPS describes %+v", u)
	}
}

// TestUniqueKey_Postgres: the keys read as the index compares them, without
// their order, with the predicate and the NULL rule, and nothing is said of an
// index two rows may share a key of or whose operator class decides.
func TestUniqueKey_Postgres(t *testing.T) {
	lower := pg.IndexExpr(sqlb.Lower(tEmail))
	key, err := pg.CreateIndex(pg.Index{Name: "u"}, tUsers).Unique().
		On(pg.IndexKey(tEmail).Desc().Collate("C"), lower.Asc().NullsFirst()).Where(sqlb.IsNotNull(tNick)).NullsNotDistinct().UniqueKey()
	want := ddl.UniqueKey{Exprs: []string{`"email" COLLATE "C"`, `(lower("email"))`}, Where: `"nick" IS NOT NULL`, NullsNotDistinct: true}
	if err != nil || !reflect.DeepEqual(key, want) {
		t.Fatalf("%+v (%v), want %+v", key, err, want)
	}
	plain, err := pg.CreateIndex(pg.Index{Name: "u"}, tUsers).Unique().OnColumns(tUserID).UniqueKey()
	if err != nil || !reflect.DeepEqual(plain, ddl.UniqueKey{Exprs: []string{`"id"`}}) {
		t.Fatalf("a column alone: %+v (%v)", plain, err)
	}
	for name, ix := range map[string]*pg.CreateIndexReady{
		"not unique":        pg.CreateIndex(pg.Index{Name: "u"}, tUsers).On(lower),
		"an operator class": pg.CreateIndex(pg.Index{Name: "u"}, tUsers).Unique().On(lower.Opclass(pg.NewOpClass[string]("text_pattern_ops"))),
	} {
		if key, err := ix.UniqueKey(); !errors.Is(err, ddl.ErrNotDescribable) {
			t.Errorf("%s: %+v (%v)", name, key, err)
		}
	}
	if _, err := pg.CreateIndex(pg.Index{Name: "u"}, tUsers).Unique().OnColumns(sqlb.Col[int64](tSessions, "id")).UniqueKey(); !errors.Is(err, ddl.ErrForeignColumn) {
		t.Errorf("a statement Build refuses: %v", err)
	}
}
