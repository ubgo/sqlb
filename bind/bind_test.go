package bind_test

import (
	"database/sql"
	"fmt"
	"go/build"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/bind"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/stmt"
)

// allowed is what this layer may import. It is a result strategy, so it needs
// the statement layer's Binding interface and the expression layer's typed
// columns. It must not import the other strategy, scan, because the two are
// peers.
var allowed = map[string]bool{
	"github.com/ubgo/sqlb/expr":   true,
	"github.com/ubgo/sqlb/render": true,
	"github.com/ubgo/sqlb/stmt":   true,
	// The JSON column rule shared with scan, a standard-library leaf.
	"github.com/ubgo/sqlb/internal/jsoncol": true,
}

// TestBind_ImportsOnlyTheLayersBelow pins that bind stays a peer of scan.
func TestBind_ImportsOnlyTheLayersBelow(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range pkg.Imports {
		if strings.Contains(imp, ".") && !allowed[imp] {
			t.Errorf("bind imports %q, which is not one of the layers below it", imp)
		}
	}
}

var (
	users = expr.Table{Name: "app_user", Alias: "u"}
	id    = expr.Col[string](users, "id")
	email = expr.Col[string](users, "email")
)

// TestStmt_DoesNotKnowTheTargetIsAPointer is what moving this layer out bought.
//
// The statement layer sees only stmt.Binding, an interface whose Target is an
// opaque any. Nothing in stmt can dereference it, retain it, or reason about
// aliasing, which is why a second result strategy does not have to fight a
// statement that already took an opinion about Go memory.
func TestStmt_DoesNotKnowTheTargetIsAPointer(t *testing.T) {
	var dst string
	// Bind's declared result is the interface, so the statement layer can only
	// ever see these three methods. Target is an opaque any: nothing in stmt
	// can dereference it, retain it, or reason about aliasing.
	b := bind.Bind(email, &dst)

	if got := b.Target(); got != any(&dst) {
		t.Fatalf("Target did not round-trip the destination")
	}
	if got := b.ColumnName(); got != "email" {
		t.Fatalf("ColumnName = %q, want %q", got, "email")
	}
}

// TestBindings_ComposeAcrossPackages pins the property the library exists for:
// one query scanning into structs owned by several packages that do not import
// each other. The slice is []stmt.Binding, so a package contributing its own
// group never names a concrete type from here.
func TestBindings_ComposeAcrossPackages(t *testing.T) {
	var gotID, gotEmail string
	libraryGroup := []stmt.Binding{bind.Bind(id, &gotID)}
	appGroup := []stmt.Binding{bind.Bind(email, &gotEmail)}

	all := bind.Bindings(libraryGroup, appGroup)
	if len(all) != 2 {
		t.Fatalf("got %d bindings, want 2", len(all))
	}

	q, err := stmt.NewSelect(postgres.Dialect{}).Columns(all...).From(users).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `SELECT "u"."id", "u"."email" FROM "app_user" AS "u"`; q.SQL != want {
		t.Fatalf("got  %q\nwant %q", q.SQL, want)
	}

	// The column list and the scan targets come from one slice, in one order.
	// That they cannot drift is the whole idea, so it is asserted rather than
	// assumed.
	if len(q.Targets) != 2 || q.Targets[0] != any(&gotID) || q.Targets[1] != any(&gotEmail) {
		t.Fatal("targets are not in select-list order")
	}
}

// TestTargets_EmptyIsNil pins a detail One and Each depend on: a nil Targets is
// what makes ErrNoTargets reachable, and an empty non-nil slice would pass that
// check while scanning nothing.
func TestTargets_EmptyIsNil(t *testing.T) {
	if bind.Targets(nil) != nil {
		t.Fatal("Targets of an empty list must be nil")
	}
}

type profile struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

var doc = expr.Col[*profile](users, "profile")

// TestJSON_RendersTheColumnAndDecodesWhatDriversReturn pins both halves:
// the select list is the column, exactly as Bind renders it, and the scan
// target decodes each shape a driver returns for a JSON column into dst.
func TestJSON_RendersTheColumnAndDecodesWhatDriversReturn(t *testing.T) {
	var dst *profile
	b := bind.JSON(doc, &dst)
	q, err := stmt.NewSelect(postgres.Dialect{}).Columns(b).From(users).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `SELECT "u"."profile" FROM "app_user" AS "u"`; q.SQL != want || b.ColumnName() != "profile" {
		t.Fatalf("got %q, column %q", q.SQL, b.ColumnName())
	}
	s, ok := b.Target().(sql.Scanner)
	if !ok {
		t.Fatalf("the target is %T, not a sql.Scanner", b.Target())
	}
	for _, src := range []any{[]byte(`{"name":"alice","tags":["a"]}`), `{"name":"alice","tags":["a"]}`} {
		dst = nil
		if err := s.Scan(src); err != nil || dst == nil || dst.Name != "alice" || len(dst.Tags) != 1 {
			t.Fatalf("%T: got %+v, %v", src, dst, err)
		}
	}
	// SQL NULL is the zero value, here a nil pointer, whatever dst held.
	if err := s.Scan(nil); err != nil || dst != nil {
		t.Fatalf("NULL: got %+v, %v; want nil", dst, err)
	}
	// A value no driver returns for a JSON column is a named error.
	if err := s.Scan(42); err == nil || !strings.Contains(err.Error(), "int") {
		t.Fatalf("an int: got %v, want an error naming the type", err)
	}
	// Malformed JSON is the decoder's error, not a silent zero.
	if err := s.Scan(`{"name":`); err == nil {
		t.Fatal("malformed JSON was accepted")
	}
}

// TestJSON_TheDocumentedRoundTrip pins the snippet on the bind page: the
// INSERT that writes a document with SetJSON and the SELECT that reads it.
func TestJSON_TheDocumentedRoundTrip(t *testing.T) {
	type Profile struct {
		Name   string            `json:"name"`
		Tags   []string          `json:"tags"`
		Labels map[string]string `json:"labels"`
	}
	userProfile := expr.Col[*Profile](users, "profile")
	d := postgres.Dialect{}
	ins, err := stmt.NewInsert(d).Into(users).Row(
		stmt.Set(id, "u1"),
		stmt.SetJSON(userProfile, &Profile{Name: "alice", Tags: []string{"admin"}}),
	).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `INSERT INTO "app_user" AS "u" ("id", "profile") VALUES ($1, $2)`; ins.SQL != want {
		t.Fatalf("got  %q\nwant %q", ins.SQL, want)
	}
	if got := fmt.Sprint(ins.Args); got != `[u1 {"name":"alice","tags":["admin"],"labels":null}]` {
		t.Fatalf("args %s", got)
	}
	var libProfile *Profile
	q, err := stmt.NewSelect(d).Columns(bind.JSON(userProfile, &libProfile)).
		From(users).Where(expr.Eq(id, "u1")).Build()
	if err != nil {
		t.Fatal(err)
	}
	if want := `SELECT "u"."profile" FROM "app_user" AS "u" WHERE ("u"."id" = $1)`; q.SQL != want {
		t.Fatalf("got  %q\nwant %q", q.SQL, want)
	}
}
