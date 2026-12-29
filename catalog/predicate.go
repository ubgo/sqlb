package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ubgo/sqlb/exec"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The comparison of two partial-index predicates, the declared one and the one
// the database reports.
//
// The rule has two steps. First both texts are put in a normal form that only
// removes spelling the engines ignore: runs of white space become one space,
// everything outside a quoted literal or identifier is lower-cased, a quoted
// identifier that would read the same unquoted loses its quotes, no space is
// kept inside a parenthesis, and parentheses wrapping the whole predicate are
// dropped. Equal normal forms are the same predicate on every engine.
//
// When the normal forms differ the texts may still mean the same: Postgres
// re-prints a predicate, adding parentheses and casts (x = 'a' comes back as
// (x = 'a'::text)). So PredicatesOn asks the engine. On Postgres it creates a
// temporary view over the table for each predicate inside a savepoint of the
// caller's transaction, compares the two definitions pg_get_viewdef prints,
// which is the engine's own canonical text for both, and rolls back to the
// savepoint; equal is the same predicate. One printing is not always the
// engine's last word: col IN ('a', 'b') on a varchar prints as (col)::text =
// ANY ((ARRAY['a'::character varying, ...])::text[]), and that text, which is
// what the database reports for the live predicate, prints with the cast moved
// onto each value. The live text has then been read twice and the declared one
// once, so two that differ are compared again with the declared one's printing
// read a second time; still different is a difference.
// SQLite keeps the CREATE INDEX text as written and has no canonical form, so
// there unequal normal forms are a difference. Two spellings of one condition
// that the normal form does not join, a = 1 against 1 = a, are a difference
// on both engines: they are different definitions, even if equivalent.
//
// A predicate the rule cannot compare, because the engine refused the view
// (no TEMP privilege, a read-only transaction, no transaction at all, a
// predicate that does not parse) or because no database was asked, is
// PredicateNotCompared with the reason, and never the same.

// PredicateMatch is what comparing two partial-index predicates found.
type PredicateMatch int

// The answers a PredicateComparer gives.
const (
	// PredicateNotCompared: the texts differ and nothing could say whether
	// they mean the same. The comparer's second result says why. A caller
	// reports it for a person to look at and never treats it as the same.
	PredicateNotCompared PredicateMatch = iota
	// PredicateSame: the same predicate, by normal form or by the engine's
	// canonical text.
	PredicateSame
	// PredicateDifferent: different definitions.
	PredicateDifferent
)

// PredicateComparer compares a declared partial-index predicate with the one
// the database reports for an index on table t, saying why when the answer
// is PredicateNotCompared. t names the table the predicate is over; only its
// Schema and Name are read.
type PredicateComparer func(t schema.Table, declared, live string) (PredicateMatch, string)

// PredicatesByText compares two predicates with no database: equal normal
// forms are PredicateSame, anything else PredicateNotCompared, because
// without the engine a re-printed predicate cannot be told from a different
// one. It is a PredicateComparer.
func PredicatesByText(_ schema.Table, declared, live string) (PredicateMatch, string) {
	if normalPredicate(declared) == normalPredicate(live) {
		return PredicateSame, ""
	}
	return PredicateNotCompared, "the texts differ and no database was asked"
}

// PredicatesOn is the comparer for the engine d names, asking tx where the
// engine has a canonical form. On Postgres tx must be inside a transaction,
// a *sql.Tx or a *sql.Conn after BEGIN, because each comparison runs in a
// savepoint of it: the temporary views are created, read and rolled back to
// the savepoint, which also recovers the transaction when the engine refused
// a view, so the caller's transaction carries on as it was. That is what lets
// a migration compare predicates on the transaction its change runs in,
// behind a connection pooler and in a dry run. Given a handle with no
// transaction, the savepoint is refused and every unequal pair is
// PredicateNotCompared, saying so. On SQLite unequal normal forms are
// PredicateDifferent, because SQLite stores the text as written; on any other
// engine the comparer is PredicatesByText.
func PredicatesOn(ctx context.Context, tx exec.DBTX, d render.Dialect) PredicateComparer {
	switch render.DialectName(d) {
	case render.DialectPostgres:
		return pgPredicates(ctx, tx)
	case render.DialectSQLite:
		return textStrict
	}
	return PredicatesByText
}

// textStrict is SQLite's comparer: the database holds the text as written, so
// unequal normal forms are a different definition.
func textStrict(_ schema.Table, declared, live string) (PredicateMatch, string) {
	if normalPredicate(declared) == normalPredicate(live) {
		return PredicateSame, ""
	}
	return PredicateDifferent, ""
}

// The names pgSamePredicate uses. The views exist only inside a savepoint that is
// always rolled back to, so a name never outlives one comparison.
const (
	pgPredicateView      = "sqlb_catalog_predicate_"
	pgPredicateSavepoint = "sqlb_catalog_predicate"
)

// pgPredicates asks Postgres for its canonical text of both predicates.
func pgPredicates(ctx context.Context, tx exec.DBTX) PredicateComparer {
	return func(t schema.Table, declared, live string) (PredicateMatch, string) {
		if normalPredicate(declared) == normalPredicate(live) {
			return PredicateSame, ""
		}
		same, err := pgSamePredicate(ctx, tx, t, declared, live)
		switch {
		case err != nil:
			return PredicateNotCompared, err.Error()
		case same:
			return PredicateSame, ""
		}
		return PredicateDifferent, ""
	}
}

// pgSamePredicate reports whether Postgres prints the declared and the live
// predicate the same: pg_get_viewdef of SELECT 1 FROM t WHERE p for each, and
// when they differ, of a view made from the declared one's own definition,
// inside a savepoint of tx's transaction that it always rolls back to and
// releases. The predicate texts are the caller's own description and the
// database's catalogue, the same trust as the DDL. An error restoring the
// savepoint is returned with the comparison's, since the transaction may then
// be unusable.
func pgSamePredicate(ctx context.Context, tx exec.DBTX, t schema.Table, declared, live string) (_ bool, err error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+pgPredicateSavepoint); err != nil {
		return false, err
	}
	defer func() {
		_, undo := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+pgPredicateSavepoint)
		if undo == nil {
			_, undo = tx.ExecContext(ctx, "RELEASE SAVEPOINT "+pgPredicateSavepoint)
		}
		err = errors.Join(err, undo)
	}()
	views := 0
	printed := func(query string) (def string, err error) {
		view := fmt.Sprintf("%s%d", pgPredicateView, views)
		views++
		if _, err := tx.ExecContext(ctx, "CREATE TEMP VIEW "+view+" AS "+query); err != nil {
			return "", err
		}
		err = queryOne(ctx, tx, "SELECT pg_get_viewdef('"+view+"'::regclass)", nil, &def)
		return def, err
	}
	from := pgQuote(t.Name)
	if t.Schema != "" {
		from = pgQuote(t.Schema) + "." + from
	}
	selecting := func(p string) string { return "SELECT 1 AS one FROM " + from + " WHERE (" + p + ")" }
	d, err := printed(selecting(declared))
	if err != nil {
		return false, err
	}
	l, err := printed(selecting(live))
	if err != nil || d == l {
		return err == nil, err
	}
	d, err = printed(d)
	return err == nil && d == l, err
}

// pgQuote quotes a Postgres identifier.
func pgQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// normalPredicate is the normal form described above. It scans bytes: every
// delimiter it looks for is ASCII, so a multi-byte character is copied whole.
func normalPredicate(s string) string {
	var b strings.Builder
	space := false
	write := func(t string) {
		if space && b.Len() > 0 && b.String()[b.Len()-1] != '(' && t != ")" {
			b.WriteByte(' ')
		}
		space = false
		b.WriteString(t)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			space = true
		case '\'', '"', '`':
			j := closingQuote(s, i)
			lit := s[i : j+1]
			if c != '\'' {
				lit = unquotedIdent(lit)
			}
			write(lit)
			i = j
		default:
			write(strings.ToLower(string(c)))
		}
	}
	return stripOuterParens(b.String())
}

// closingQuote is the index of the quote closing the one at i, a doubled quote
// being an escaped one; the last index when it is never closed.
func closingQuote(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		if s[j] != q {
			continue
		}
		if j+1 < len(s) && s[j+1] == q {
			j++
			continue
		}
		return j
	}
	return len(s) - 1
}

// unquotedIdent drops the quotes from an identifier that reads the same
// without them: lower-case letters, digits and underscores, not starting with
// a digit. Any other quoted identifier is kept as written.
func unquotedIdent(q string) string {
	if len(q) < 3 || q[len(q)-1] != q[0] {
		return q
	}
	in := q[1 : len(q)-1]
	for i := 0; i < len(in); i++ {
		c := in[i]
		if c != '_' && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return q
		}
	}
	return in
}

// stripOuterParens drops parentheses that wrap the whole text, repeatedly.
func stripOuterParens(s string) string {
	for len(s) >= 2 && s[0] == '(' && closingParen(s, 0) == len(s)-1 {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// closingParen is the index of the parenthesis closing the one at i, skipping
// quoted text, or -1.
func closingParen(s string, i int) int {
	depth := 0
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '\'', '"', '`':
			j = closingQuote(s, j)
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return -1
}

// errNoPredicate is returned when a partial index's CREATE INDEX text has no
// WHERE after its key list where SQLite's grammar puts it.
var errNoPredicate = errors.New("sqlb/catalog: cannot find the predicate of a partial index")

// sqliteIndexPredicate returns the predicate of a CREATE INDEX statement as
// SQLite stores it: the text after WHERE, which follows the key list, the
// first parenthesis outside a quoted name.
func sqliteIndexPredicate(create string) (string, error) {
	for i := 0; i < len(create); i++ {
		switch create[i] {
		case '\'', '"', '`':
			i = closingQuote(create, i)
		case '[':
			if j := strings.IndexByte(create[i:], ']'); j >= 0 {
				i += j
			}
		case '(':
			end := closingParen(create, i)
			if end < 0 {
				return "", errNoPredicate
			}
			rest := strings.TrimSpace(create[end+1:])
			const kw = "WHERE"
			if len(rest) > len(kw) && strings.EqualFold(rest[:len(kw)], kw) {
				if next := rest[len(kw)]; next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == '(' {
					return strings.TrimSpace(rest[len(kw):]), nil
				}
			}
			return "", errNoPredicate
		}
	}
	return "", errNoPredicate
}
