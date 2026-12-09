package enginetest

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"testing"

	"github.com/ubgo/sqlb/contrib/vet"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

type vMood string

// TestCheckEnums_Postgres creates two enums with pg.CreateEnum, checks them
// clean against their own descriptions, then drifts them with Postgres's own
// SQL and requires exactly one finding per drift: a label the database lacks,
// another order, a label only the database has (a warning), a domain under a
// declared enum's name, and a type the database lacks. Any engine but
// Postgres is refused before the database is touched.
func TestCheckEnums_Postgres(t *testing.T) {
	ctx := context.Background()
	if _, err := vet.CheckEnums(ctx, nil, render.DialectSQLite, nil); err == nil {
		t.Fatal("CheckEnums on sqlite did not refuse")
	}
	dsn := os.Getenv("SQLB_PG_DSN")
	if dsn == "" {
		t.Skip("SKIPPED, NOT PASSED: set SQLB_PG_DSN to run the Postgres enum check")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	drop := func() {
		_, _ = db.Exec(`DROP TYPE IF EXISTS v_mood, v_state; DROP DOMAIN IF EXISTS v_level; DROP SCHEMA IF EXISTS v_types CASCADE`)
	}
	drop()
	t.Cleanup(func() { drop(); _ = db.Close() })
	mood := pg.CreateEnum(pg.Enum[vMood]{Name: "v_mood"}, "calm", "busy")
	state := pg.CreateEnum(pg.Enum[vMood]{Schema: "v_types", Name: "v_state"}, "new", "paid")
	if _, err := db.Exec(`CREATE SCHEMA v_types`); err != nil {
		t.Fatal(err)
	}
	for _, b := range []interface{ Build() (ddl.Script, error) }{mood, state} {
		s, err := b.Build()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(s[0].SQL); err != nil {
			t.Fatal(err)
		}
	}
	var descs []schema.Enum
	for _, d := range []interface{ Describe() (schema.Enum, error) }{mood, state} {
		desc, err := d.Describe()
		if err != nil {
			t.Fatal(err)
		}
		descs = append(descs, desc)
	}
	if fs, err := vet.CheckEnums(ctx, db, render.DialectPostgres, descs); err != nil || len(fs) != 0 {
		t.Fatalf("clean: %v, %v", fs, err)
	}

	if _, err := db.Exec(`ALTER TYPE v_mood ADD VALUE 'angry'; CREATE DOMAIN v_level AS integer`); err != nil {
		t.Fatal(err)
	}
	drifted := []schema.Enum{
		{Name: "v_mood", Labels: []string{"busy", "calm", "sleepy"}},
		{Schema: "v_types", Name: "v_state", Labels: []string{"new", "paid"}},
		{Name: "v_level", Labels: []string{"low"}},
		{Name: "v_gone", Labels: []string{"x"}},
	}
	fs, err := vet.CheckEnums(ctx, db, render.DialectPostgres, drifted)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fs {
		w := "error"
		if f.Warning {
			w = "warning"
		}
		got = append(got, w+" "+f.Pos+": "+f.Message)
	}
	want := []string{
		`error v_mood: the database's type lacks the labels "sleepy"`,
		`error v_mood: the description orders the labels "busy", "calm", "sleepy" and the database "calm", "busy", "angry"`,
		`warning v_mood: the database's type has the labels "angry", which the description does not`,
		`error v_level: the database's "v_level" is a domain, not an enum`,
		`error v_gone: enum "v_gone" is not in the database`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("findings:\n%v\nwant:\n%v", got, want)
	}
}
