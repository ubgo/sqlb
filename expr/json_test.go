package expr_test

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/render"
)

type jsonDoc struct {
	Name string            `json:"name"`
	Tags []string          `json:"tags"`
	Meta map[string]string `json:"meta"`
}

// renderJSON renders e alone and returns its SQL, its one bound value and the
// recorded error.
func renderJSON[T any](t *testing.T, e expr.Expr[T]) (string, []any, error) {
	t.Helper()
	a := render.NewArgs(postgres.Dialect{})
	sql := e.SQL(a)
	return sql, a.Values(), a.Err()
}

// TestJSONParam_BindsTheJSONTextAsAString pins the bound value: the JSON text
// as a string, which every driver sends as text. A []byte would reach MySQL as
// a binary string, which a JSON column refuses.
func TestJSONParam_BindsTheJSONTextAsAString(t *testing.T) {
	sql, args, err := renderJSON(t, expr.JSONParam(jsonDoc{Name: "alice", Tags: []string{"a"}}))
	if err != nil || sql != "$1" || len(args) != 1 {
		t.Fatalf("got %q %v %v", sql, args, err)
	}
	if s, ok := args[0].(string); !ok || s != `{"name":"alice","tags":["a"],"meta":null}` {
		t.Fatalf("bound %#v, want the JSON text as a string", args[0])
	}
}

// TestJSONParam_NilPointerIsSQLNull and the next test pin the one decision a
// caller must know: a nil pointer is SQL NULL, a nil map or slice is the JSON
// text null, exactly as json.Marshal writes it.
func TestJSONParam_NilPointerIsSQLNull(t *testing.T) {
	if _, args, err := renderJSON(t, expr.JSONParam[any](nil)); err != nil || args[0] != nil {
		t.Errorf("nil interface: bound %#v, %v; want nil (SQL NULL)", args, err)
	}
	if _, args, err := renderJSON(t, expr.JSONParam((*jsonDoc)(nil))); err != nil || args[0] != nil {
		t.Errorf("nil pointer: bound %#v, %v; want nil (SQL NULL)", args, err)
	}
}

func TestJSONParam_NilMapOrSliceIsJSONNull(t *testing.T) {
	if _, args, _ := renderJSON(t, expr.JSONParam(map[string]any(nil))); args[0] != "null" {
		t.Errorf("nil map: bound %#v, want the JSON text null", args[0])
	}
	if _, args, _ := renderJSON(t, expr.JSONParam([]int(nil))); args[0] != "null" {
		t.Errorf("nil slice: bound %#v, want the JSON text null", args[0])
	}
}

// TestJSONParam_EncodesWhenCalled pins the third of the three questions: the
// value is encoded once, when JSONParam is called, so a map the caller changes
// afterwards does not change an expression already holding it, and rendering
// it twice binds the same text twice.
func TestJSONParam_EncodesWhenCalled(t *testing.T) {
	m := map[string]int{"a": 1}
	e := expr.JSONParam(m)
	m["b"] = 2
	for range 2 {
		if _, args, _ := renderJSON(t, e); args[0] != `{"a":1}` {
			t.Fatalf("bound %#v, want the text at the time of the call", args[0])
		}
	}
}

// TestJSONParam_UnencodableFailsBuild pins that an encoding error reaches
// Build as ErrJSONValue, with the encoder's own error still reachable.
func TestJSONParam_UnencodableFailsBuild(t *testing.T) {
	_, _, err := renderJSON(t, expr.JSONParam(math.NaN()))
	if !errors.Is(err, expr.ErrJSONValue) {
		t.Fatalf("got %v, want ErrJSONValue", err)
	}
	var unsupported *json.UnsupportedValueError
	if !errors.As(err, &unsupported) {
		t.Fatalf("the encoder's error is not reachable: %v", err)
	}
	_, _, err = renderJSON(t, expr.JSONParam(make(chan int)))
	if !errors.Is(err, expr.ErrJSONValue) {
		t.Fatalf("a channel: got %v, want ErrJSONValue", err)
	}
}

// TestJSONParam_InlineIsALiteral pins the inline mode DDL renders in: the JSON
// text is written as a quoted literal through the dialect, never spliced.
func TestJSONParam_InlineIsALiteral(t *testing.T) {
	a := render.NewInlineArgs(postgres.Dialect{})
	if got := expr.JSONParam(map[string]string{"q": "it's"}).SQL(a); got != `'{"q":"it''s"}'` || a.Err() != nil {
		t.Fatalf("got %q, %v", got, a.Err())
	}
}
