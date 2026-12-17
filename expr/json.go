package expr

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/ubgo/sqlb/render"
)

// ErrJSONValue is recorded when a value given to JSONParam cannot be encoded
// as JSON: a channel, a function, a cyclic structure, a NaN float, or a
// MarshalJSON that failed. Build returns it joined with the encoder's error,
// so errors.As still finds a *json.UnsupportedTypeError.
var ErrJSONValue = errors.New("sqlb: value cannot be written as JSON")

// JSONParam binds v as its JSON text, for a column that stores a document.
//
// Every engine this module runs on accepts JSON text where a JSON column's
// value goes, with no cast and the same meaning: Postgres reads a text
// parameter into json or jsonb by the column's type, MySQL parses a string
// into a JSON column, and SQLite stores JSON as TEXT. That was measured on
// each, in the conformance case json_document. The parameter is therefore a
// plain string, which is also what every driver sends as text rather than as
// binary: MySQL refuses a JSON value from a binary string, so []byte would
// not do.
//
// A nil pointer, and a nil interface when T is an interface, binds SQL NULL,
// because a pointer is how a nullable column is spelled in this module
// (Col[*T]). Every other value is encoded by encoding/json, so a nil map or
// slice is the JSON text null, exactly as json.Marshal writes it; give the
// column a pointer type when absent should mean NULL.
//
// v is encoded when JSONParam is called, not when the statement is built, so a
// map the caller changes afterwards does not change a statement already
// holding it, and building one statement twice binds the same text twice. An
// encoding error is recorded at Build as ErrJSONValue.
//
// It is meant for where a value goes: an INSERT row, an UPDATE assignment
// (stmt.SetJSON), an engine's JSON operator that takes a document. Comparing
// a JSON column for equality is not universal and is not what this is for:
// Postgres has no equality operator for json, and MySQL compares a JSON
// column with a string parameter as a JSON string, not as a document.
func JSONParam[T any](v T) Expr[T] {
	text, err := jsonText(v)
	return New[T](func(a *render.Args) string {
		if err != nil {
			a.Fail(fmt.Errorf("%w: %w", ErrJSONValue, err))
			return ""
		}
		return a.Next(text)
	})
}

// jsonText is the bound value for v: nil for a nil pointer or interface, the
// JSON text as a string otherwise.
func jsonText(v any) (any, error) {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}
