package jsoncol_test

import (
	"go/build"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/internal/jsoncol"
)

// TestJSONCol_ImportsOnlyTheStandardLibrary pins that the shared decoder is a
// leaf: bind and scan both import it, so anything it imports becomes a
// dependency of both result strategies.
func TestJSONCol_ImportsOnlyTheStandardLibrary(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range pkg.Imports {
		if strings.Contains(imp, ".") {
			t.Errorf("jsoncol imports %q; it must import only the standard library", imp)
		}
	}
}

type doc struct {
	Name string            `json:"name"`
	Tags []string          `json:"tags"`
	Meta map[string]string `json:"meta"`
}

// TestDecode_AcceptsWhatDriversReturn covers the three shapes a driver hands
// back for a JSON column and the one no supported driver produces.
func TestDecode_AcceptsWhatDriversReturn(t *testing.T) {
	for _, src := range []any{[]byte(`{"name":"alice","tags":["a"]}`), `{"name":"alice","tags":["a"]}`} {
		var d doc
		if err := jsoncol.Decode(src, &d); err != nil || d.Name != "alice" || len(d.Tags) != 1 {
			t.Fatalf("%T: got %+v, %v", src, d, err)
		}
	}
	var n int
	if err := jsoncol.Decode(42, &n); err == nil || !strings.Contains(err.Error(), "int") {
		t.Fatalf("an int is not a JSON column; got %v", err)
	}
}

// TestDecode_NullIsTheZeroValue pins that SQL NULL leaves the destination at
// its zero value, whatever it held before, rather than an error: a nullable
// document column and a LEFT JOIN miss both read as "no document".
func TestDecode_NullIsTheZeroValue(t *testing.T) {
	d := doc{Name: "stale", Tags: []string{"x"}}
	if err := jsoncol.Decode(nil, &d); err != nil {
		t.Fatal(err)
	}
	if d.Name != "" || d.Tags != nil {
		t.Fatalf("NULL left %+v, want the zero value", d)
	}
}

// TestDecode_DoesNotInheritThePreviousRow pins the zeroing before unmarshal.
// Scanning several rows through one pointer is what Each does, and
// json.Unmarshal alone would keep a field or a map key the next row omits.
func TestDecode_DoesNotInheritThePreviousRow(t *testing.T) {
	var d doc
	if err := jsoncol.Decode(`{"name":"alice","meta":{"a":"1"}}`, &d); err != nil {
		t.Fatal(err)
	}
	if err := jsoncol.Decode(`{"meta":{"b":"2"}}`, &d); err != nil {
		t.Fatal(err)
	}
	if d.Name != "" || len(d.Meta) != 1 || d.Meta["b"] != "2" {
		t.Fatalf("second row inherited the first: %+v", d)
	}
}

// TestRaw_CopiesTheDriverBuffer pins the copy: a driver may overwrite the
// slice it handed over when it reads the next row.
func TestRaw_CopiesTheDriverBuffer(t *testing.T) {
	buf := []byte(`[1]`)
	raw, err := jsoncol.Raw(buf)
	if err != nil {
		t.Fatal(err)
	}
	copy(buf, `[2]`)
	if string(raw) != `[1]` {
		t.Fatalf("Raw kept the driver's buffer: %s", raw)
	}
}
