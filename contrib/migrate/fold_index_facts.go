package migrate

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// What a Postgres index is beside its keys, its access method, its INCLUDE
// columns and its operator classes, a state op says only when it is not what
// an index that names none has (writeIndex), and one written before
// contrib/migrate compared them never does. A state that says nothing is
// therefore read with the statements that made the index: what the last one
// since the index's state before says, or else what that state was read with.
// An index no statement of the files says anything of, one a Go step made, is
// left unstated, and a plan does not judge it (factsDifference).

// The parts of CREATE INDEX after its table, and of a UNIQUE constraint after
// that word: what comes before the keys, a key with the class it may name, and
// the word before the included columns.
var (
	sqlBeforeKeys = regexp.MustCompile(`(?i)^\s*(?:NULLS\s+(?:NOT\s+)?DISTINCT\s*)?(?:USING\s+` + sqlName + `\s*)?`)
	sqlKey        = regexp.MustCompile(`(?i)^\s*` + sqlName + `(?:\s+COLLATE\s+` + sqlTable + `)?(?:\s+` + sqlTable + `)?`)
	sqlInclude    = regexp.MustCompile(`(?i)^\s*INCLUDE\s*`)
	sqlOverlaps   = regexp.MustCompile(`(?i)\sWITHOUT\s+OVERLAPS\s*$`)
)

// noteFacts records what the statement that made the index named name of
// schema sch says of it beside its keys, rest being the statement after its
// table's name, or after a constraint's UNIQUE.
func (f *foldedSource) noteFacts(sch, name, rest string) {
	if f.engine != render.DialectPostgres {
		return
	}
	k := f.uniqueKey(sch, name)
	delete(f.built, k)
	m := sqlBeforeKeys.FindStringSubmatch(rest)
	keys, rest, ok := sqlList(rest[len(m[0]):])
	if !ok {
		return
	}
	ix := schema.Index{Method: cmp.Or(sqlFolded(m[1]), defaultMethod), OpClasses: make([]schema.OpClass, len(keys))}
	named := false
	for i, key := range keys {
		if sqlOverlaps.MatchString(key) {
			ix.Method = string(pg.GiST)
			continue
		}
		m := sqlKey.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		switch strings.ToUpper(m[5]) {
		case "", "ASC", "DESC", "NULLS":
		default:
			ix.OpClasses[i].Name, named = sqlFolded(m[5]), true
		}
	}
	if !named {
		ix.OpClasses = nil
	}
	if m := sqlInclude.FindString(rest); m != "" {
		columns, _, _ := sqlList(rest[len(m):])
		for _, c := range columns {
			ix.Include = append(ix.Include, sqlFolded(strings.TrimSpace(c)))
		}
	}
	f.built[k] = ix
}

// sqlFolded is a name as Postgres reads it: one without quotes in lower case.
func sqlFolded(name string) string {
	if strings.HasPrefix(name, `"`) {
		return sqlUnquoted(name)
	}
	return strings.ToLower(name)
}

// sqlList is the entries of the parenthesised list s starts with, and what
// follows it; false when it starts with none, or it has no end.
func sqlList(s string) (entries []string, rest string, ok bool) {
	if !strings.HasPrefix(s, "(") {
		return nil, s, false
	}
	depth, from, quoted := 0, 1, false
	for i := range len(s) {
		switch c := s[i]; {
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ',' && depth == 1:
			entries, from = append(entries, s[from:i]), i+1
		case c == ')':
			if depth--; depth == 0 {
				return append(entries, s[from:i]), s[i+1:], true
			}
		}
	}
	return nil, s, false
}

// withFacts is the one object of one, as a state describes it, with what it is
// beside its keys when it is an index whose state does not say: see the top of
// this file.
func (f *foldedSource) withFacts(one schema.Table) schema.Table {
	if f.engine != render.DialectPostgres || len(one.Indexes) == 0 {
		return one
	}
	ix := one.Indexes[0]
	k := f.uniqueKey(one.Schema, ix.Name)
	was, ok := f.built[k]
	delete(f.built, k)
	if ix.Method != "" {
		return one
	}
	if !ok {
		objects := f.tables[f.key(one.Schema, one.Name)].objects
		i := slices.IndexFunc(objects, func(o foldedObject) bool { return len(o.one.Indexes) > 0 && sameObject(o.one, one) })
		if i < 0 {
			return one
		}
		was = objects[i].one.Indexes[0]
	}
	ix.Method, ix.Include, ix.OpClasses = was.Method, was.Include, was.OpClasses
	one.Indexes = []schema.Index{ix}
	return one
}
