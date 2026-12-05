package catalog

import (
	"errors"
	"testing"
)

// TestNormalPredicate pins the normal form: it joins only spellings the
// engines ignore (space, case outside quotes, quotes an identifier does not
// need, wrapping parentheses) and keeps everything that changes meaning.
func TestNormalPredicate(t *testing.T) {
	same := [][2]string{
		{`"record_path" IS NULL`, `(record_path IS NULL)`},
		{`"record_path"   is   null`, `((record_path IS NULL))`},
		{`( "a" = 1 ) AND ( "b" = 2 )`, `(a = 1) AND (b = 2)`},
		{"`role` = 'owner'", `role = 'owner'`},
	}
	for _, c := range same {
		if a, b := normalPredicate(c[0]), normalPredicate(c[1]); a != b {
			t.Errorf("%q and %q: %q != %q", c[0], c[1], a, b)
		}
	}
	differ := [][2]string{
		{`role = 'Owner'`, `role = 'owner'`},        // a literal keeps its case
		{`"Role" = 1`, `role = 1`},                  // a quoted mixed-case name is another column
		{`(a = 1) AND (b = 2)`, `a = 1 AND b = 2)`}, // unbalanced, not stripped
		{`(a = 1) OR (b = 2)`, `(a = 1) AND (b = 2)`},
		{`status = 'open'`, `(status = 'open'::text)`}, // a cast is the engine's to judge
		{`a = 'it''s'`, `a = 'it'`},
	}
	for _, c := range differ {
		if normalPredicate(c[0]) == normalPredicate(c[1]) {
			t.Errorf("%q and %q joined: %q", c[0], c[1], normalPredicate(c[0]))
		}
	}
	if got := normalPredicate(`(a = 1) OR (b = 2)`); got != "(a = 1) or (b = 2)" {
		t.Errorf("two groups are not one wrapped group: %q", got)
	}
}

// TestSQLiteIndexPredicate pins reading the predicate out of the CREATE INDEX
// text SQLite stores: after the key list, past quoted names holding
// parentheses, and refused when there is none.
func TestSQLiteIndexPredicate(t *testing.T) {
	for in, want := range map[string]string{
		`CREATE INDEX i ON t (a) WHERE a IS NULL`:                            "a IS NULL",
		`CREATE INDEX "i(" ON "t)" ("a", b DESC) where (a > 1)`:              "(a > 1)",
		"CREATE UNIQUE INDEX [i] ON `t` (a COLLATE NOCASE)\n\tWHERE b = ')'": "b = ')'",
	} {
		got, err := sqliteIndexPredicate(in)
		if err != nil || got != want {
			t.Errorf("%s: %q, %v", in, got, err)
		}
	}
	for _, in := range []string{`CREATE INDEX i ON t (a)`, `CREATE INDEX i ON t (a`, `CREATE INDEX i ON t (a) WHEREVER`, `no parenthesis`} {
		if _, err := sqliteIndexPredicate(in); !errors.Is(err, errNoPredicate) {
			t.Errorf("%s: %v", in, err)
		}
	}
}
