package migrate

import "testing"

// checkWidens judges only one column IN a list of literals, compared token
// for token, and says no to everything else.
func TestCheckWidens_OnlyAnInListThatGrows(t *testing.T) {
	for _, c := range []struct {
		recorded, declared string
		want               bool
	}{
		{`"unit" IN ('piece', 'kg')`, `"unit" IN ('piece', 'kg', 'box')`, true},
		{`("unit" IN ('piece', 'kg'))`, `"unit" IN ('kg', 'piece')`, true},
		{"`unit` IN ('a''b', 1, -2.5)", "`unit` IN ('a''b', 1, -2.5, 3)", true},
		{`"unit" IN ('piece'::text)`, `"unit" IN ('piece'::text, 'kg'::text)`, true},
		{`"unit" IN ('piece', 'kg')`, `"unit" IN ('piece')`, false},
		{`"unit" IN ('piece')`, `"other" IN ('piece', 'kg')`, false},
		{`"unit" IN ('piece')`, `"unit" NOT IN ('kg')`, false},
		{`"unit" IN ('piece')`, `"unit" IN ('piece') OR "unit" IS NULL`, false},
		{`"unit" IN ('a\b')`, `"unit" IN ('a\b', 'c')`, false},
		{`"qty" > 0`, `"qty" >= 0`, false},
		{``, `"unit" IN ('piece')`, false},
		{`"unit" IN ('piece', 'kg')`, `"unit" IN ('piece', 'kg'`, false},
	} {
		if got := checkWidens(c.recorded, c.declared); got != c.want {
			t.Errorf("checkWidens(%s, %s) = %v, want %v", c.recorded, c.declared, got, c.want)
		}
	}
}
