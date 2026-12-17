package stmt_test

import (
	"errors"
	"testing"

	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/stmt"
)

type settings struct {
	Theme string   `json:"theme"`
	Tabs  []string `json:"tabs"`
}

var (
	accounts = expr.Table{Name: "account", Alias: "a"}
	accID    = expr.Col[int64](accounts, "id")
	accPrefs = expr.Col[*settings](accounts, "prefs")
)

// TestSetJSON_WritesTheJSONTextInInsertAndUpdate pins SetJSON in both write
// statements: the column is assigned one placeholder bound to the JSON text,
// and a nil pointer binds SQL NULL.
func TestSetJSON_WritesTheJSONTextInInsertAndUpdate(t *testing.T) {
	ins, err := pgInsert().Into(accounts).Row(
		stmt.Set(accID, 1), stmt.SetJSON(accPrefs, &settings{Theme: "dark", Tabs: []string{"a"}})).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `INSERT INTO "account" AS "a" ("id", "prefs") VALUES ($1, $2)`; ins.SQL != want {
		t.Fatalf("got  %q\nwant %q", ins.SQL, want)
	}
	if ins.Args[1] != `{"theme":"dark","tabs":["a"]}` {
		t.Fatalf("bound %#v, want the JSON text", ins.Args[1])
	}

	upd, err := pgUpdate().Table(accounts).Set(stmt.SetJSON(accPrefs, nil)).Where(expr.Eq(accID, 1)).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `UPDATE "account" AS "a" SET "prefs" = $1 WHERE ("a"."id" = $2)`; upd.SQL != want {
		t.Fatalf("got  %q\nwant %q", upd.SQL, want)
	}
	if upd.Args[0] != nil {
		t.Fatalf("a nil pointer bound %#v, want nil (SQL NULL)", upd.Args[0])
	}
}

// TestSetJSON_AnUnencodableValueFailsBuild pins that the encoder's refusal
// reaches Build rather than the database.
func TestSetJSON_AnUnencodableValueFailsBuild(t *testing.T) {
	raw := expr.Col[map[string]any](accounts, "prefs")
	_, err := pgUpdate().Table(accounts).
		Set(stmt.SetJSON(raw, map[string]any{"f": func() {}})).Where(expr.Eq(accID, 1)).Build()
	if !errors.Is(err, expr.ErrJSONValue) {
		t.Fatalf("got %v, want ErrJSONValue", err)
	}
}
