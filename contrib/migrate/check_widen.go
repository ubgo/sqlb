package migrate

import (
	"slices"
	"strings"
)

// A replaced check is breaking because a check refuses the writes of a
// release that does not know it (Effect's own definition). A check that
// only widens refuses nothing the release before it wrote: adding a value
// to a choice, `"unit" IN ('piece', 'kg')` becoming `"unit" IN ('piece',
// 'kg', 'box')`, still accepts every value the older release writes, so the
// change is additive, and only its cost (on SQLite a rebuild) remains. The
// planner judges it from the text of the two definitions, the recorded one
// and the declared one, both written by this module's renderer, never from
// the engine's reprint of the live predicate: each must be one column IN a
// list of literals, the same column, with every recorded literal in the
// declared list, token for token. Anything else, a NOT IN, an OR, a literal
// spelled two ways, a string holding a backslash, is not judged and stays
// breaking. The change keeps its check of the rows either way, so a row
// that breaks the new predicate is still refused before any statement runs.

// checkWidens reports whether the check whose recorded predicate is
// recorded and whose declared one is declared accepts every value the
// recorded one accepts, by checkWidens' rule above.
func checkWidens(recorded, declared string) bool {
	oc, ov, ok := inList(recorded)
	if !ok {
		return false
	}
	nc, nv, ok := inList(declared)
	if !ok || oc != nc {
		return false
	}
	for _, v := range ov {
		if !slices.Contains(nv, v) {
			return false
		}
	}
	return true
}

// inList reads a predicate of the shape `col IN (lit, ...)`, optionally in
// one pair of parentheses, as its column token and its literal tokens, each
// as written; ok is false for any other text.
func inList(text string) (col string, values []string, ok bool) {
	s := strings.TrimSpace(text)
	if inner, wrapped := strings.CutPrefix(s, "("); wrapped {
		if inner, wrapped = strings.CutSuffix(inner, ")"); wrapped {
			if c, v, ok := inList(inner); ok {
				return c, v, true
			}
		}
	}
	col, rest, ok := identToken(s)
	if !ok {
		return "", nil, false
	}
	rest = strings.TrimLeft(rest, " ")
	if len(rest) < 2 || !strings.EqualFold(rest[:2], "IN") {
		return "", nil, false
	}
	rest = strings.TrimLeft(rest[2:], " ")
	rest, ok = strings.CutPrefix(rest, "(")
	if !ok {
		return "", nil, false
	}
	for {
		var lit string
		lit, rest, ok = literalToken(strings.TrimLeft(rest, " "))
		if !ok {
			return "", nil, false
		}
		values = append(values, lit)
		rest = strings.TrimLeft(rest, " ")
		switch {
		case strings.HasPrefix(rest, ","):
			rest = rest[1:]
		case strings.HasPrefix(rest, ")"):
			if strings.TrimSpace(rest[1:]) != "" {
				return "", nil, false
			}
			return col, values, true
		default:
			return "", nil, false
		}
	}
}

// identToken reads one identifier at the start of s: quoted with " or `,
// a doubled quote standing for itself, or bare letters, digits and
// underscores; it returns the token as written and what follows.
func identToken(s string) (tok, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if q := s[0]; q == '"' || q == '`' {
		end, ok := closingQuote(s, q)
		if !ok {
			return "", "", false
		}
		return s[:end+1], s[end+1:], true
	}
	i := 0
	for i < len(s) && (s[i] == '_' || s[i] >= 'a' && s[i] <= 'z' || s[i] >= 'A' && s[i] <= 'Z' || i > 0 && s[i] >= '0' && s[i] <= '9') {
		i++
	}
	if i == 0 {
		return "", "", false
	}
	return s[:i], s[i:], true
}

// literalToken reads one literal at the start of s: a string in single
// quotes with no backslash, a doubled quote standing for itself, or a
// number, either optionally followed by a ::name cast; it returns the token
// as written and what follows.
func literalToken(s string) (tok, rest string, ok bool) {
	i := 0
	switch {
	case strings.HasPrefix(s, "'"):
		end, ok := closingQuote(s, '\'')
		if !ok || strings.Contains(s[:end], `\`) {
			return "", "", false
		}
		i = end + 1
	default:
		if i < len(s) && s[i] == '-' {
			i++
		}
		digits := i
		for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
			i++
		}
		if i == digits {
			return "", "", false
		}
	}
	if strings.HasPrefix(s[i:], "::") {
		_, after, ok := identToken(s[i+2:])
		if !ok {
			return "", "", false
		}
		i = len(s) - len(after)
	}
	return s[:i], s[i:], true
}

// closingQuote is the index of the quote q closing the token s opens with
// it, a doubled q standing for itself.
func closingQuote(s string, q byte) (int, bool) {
	for i := 1; i < len(s); i++ {
		if s[i] != q {
			continue
		}
		if i+1 < len(s) && s[i+1] == q {
			i++
			continue
		}
		return i, true
	}
	return 0, false
}
