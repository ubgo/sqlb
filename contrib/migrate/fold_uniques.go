package migrate

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// A state op describes a UNIQUE constraint and a CREATE UNIQUE INDEX alike,
// and the two are changed differently (plan_keys.go), so the fold reads which
// one a file made from the statements that made it: the last one that names
// it. A name no statement of the files says anything of, an index a Go step
// made, stays an index under its own name.

// sqlName is a name as a statement writes it, quoted in any engine's way or
// bare; sqlTable one with a schema before it, or without.
const (
	sqlName  = `("(?:[^"]|"")+"|` + "`(?:[^`]|``)+`" + `|\[[^\]]+\]|[\p{L}_][\p{L}\p{N}_$]*)`
	sqlTable = `(?:` + sqlName + `\s*\.\s*)?` + sqlName
)

// The forms of a statement's text that say of a name that it is a UNIQUE
// constraint's, is an index's, or is another's now, and what of a text says
// nothing: its strings and comments.
var (
	sqlSkipped      = regexp.MustCompile(`(?s)"(?:[^"]|"")*"|'(?:[^']|'')*'|--[^\n]*|/\*.*?\*/`)
	sqlOnTable      = regexp.MustCompile(`(?i)\b(?:CREATE\s+(?:\w+\s+)*?TABLE|ALTER\s+TABLE)\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?(?:ONLY\s+)?` + sqlTable)
	sqlConstraint   = regexp.MustCompile(`(?i)\bCONSTRAINT\s+` + sqlName + `\s+UNIQUE\b`)
	sqlRenamed      = regexp.MustCompile(`(?i)\bRENAME\s+CONSTRAINT\s+` + sqlName + `\s+TO\s+` + sqlName)
	sqlIndex        = regexp.MustCompile(`(?i)\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?` + sqlTable + `\s+ON\s+(?:ONLY\s+)?` + sqlTable)
	sqlIndexRenamed = regexp.MustCompile(`(?i)\bALTER\s+INDEX\s+(?:IF\s+EXISTS\s+)?` + sqlTable + `\s+RENAME\s+TO\s+` + sqlName)
)

// sqlUnquoted is a name as sqlName finds it, without its quotes.
func sqlUnquoted(name string) string {
	switch {
	case name == "":
		return ""
	case name[0] == '[':
		return name[1 : len(name)-1]
	case name[0] == '"' || name[0] == '`':
		q := name[:1]
		return strings.ReplaceAll(name[1:len(name)-1], q+q, q)
	}
	return name
}

// noteUniques records what the statements of script make of every unique key
// they name, a constraint or an index, and on Postgres of every index, what it
// is beside its keys (noteFacts).
func (f *foldedSource) noteUniques(script ddl.Script) {
	if !sharesNamespace(f.engine) {
		return
	}
	for _, st := range script {
		text := sqlSkipped.ReplaceAllStringFunc(st.SQL, func(s string) string {
			if s[0] == '"' {
				return s
			}
			return " "
		})
		on := ""
		if m := sqlOnTable.FindStringSubmatch(text); m != nil {
			on = sqlUnquoted(m[1])
		}
		for _, at := range sqlConstraint.FindAllStringSubmatchIndex(text, -1) {
			name := sqlUnquoted(text[at[2]:at[3]])
			f.setUnique(on, name, true)
			f.noteFacts(on, name, text[at[1]:])
		}
		for _, m := range sqlRenamed.FindAllStringSubmatch(text, -1) {
			f.renameUnique(on, sqlUnquoted(m[1]), sqlUnquoted(m[2]))
		}
		for _, at := range sqlIndex.FindAllStringSubmatchIndex(text, -1) {
			m := submatches(text, at)
			sch := sqlUnquoted(m[3])
			if m[1] != "" {
				sch = sqlUnquoted(m[1])
			}
			f.setUnique(sch, sqlUnquoted(m[2]), false)
			f.noteFacts(sch, sqlUnquoted(m[2]), text[at[1]:])
		}
		for _, m := range sqlIndexRenamed.FindAllStringSubmatch(text, -1) {
			f.renameUnique(sqlUnquoted(m[1]), sqlUnquoted(m[2]), sqlUnquoted(m[3]))
		}
	}
}

// submatches is the groups of a match in text, empty for one it has none of,
// from where FindAllStringSubmatchIndex found them.
func submatches(text string, at []int) []string {
	out := make([]string, len(at)/2)
	for i := range out {
		if at[2*i] >= 0 {
			out[i] = text[at[2*i]:at[2*i+1]]
		}
	}
	return out
}

// setUnique records that the key named name in schema sch is a UNIQUE
// constraint, or an index.
func (f *foldedSource) setUnique(sch, name string, constraint bool) {
	k := f.uniqueKey(sch, name)
	if constraint {
		f.uniques[k] = true
		return
	}
	delete(f.uniques, k)
}

// renameUnique moves what is recorded of from to to.
func (f *foldedSource) renameUnique(sch, from, to string) {
	was := f.uniques[f.uniqueKey(sch, from)]
	f.setUnique(sch, from, false)
	f.setUnique(sch, to, was)
	if ix, ok := f.built[f.uniqueKey(sch, from)]; ok {
		delete(f.built, f.uniqueKey(sch, from))
		f.built[f.uniqueKey(sch, to)] = ix
	}
}

// uniqueKey is where uniques holds the key named name of schema sch.
func (f *foldedSource) uniqueKey(sch, name string) string {
	if sch == "" {
		sch = f.defaultSchema
	}
	return nameKey(f.engine, sch, name)
}

// declareUniques records which of o's unique keys its definitions declare as
// a UNIQUE constraint, for the state declare takes to be the database's.
func (f *foldedSource) declareUniques(o owned) {
	if f.engine != render.DialectSQLite {
		return
	}
	for _, t := range o.tables {
		for _, ix := range t.desc.Indexes {
			f.setUnique(t.desc.Schema, ix.Name, declaresConstraint(t, ix.Name))
		}
	}
}

// withConstraints is the folded table lt with the UNIQUE constraints the
// files made of its indexes, as the engine's catalogue reads them
// (catalog.UniqueConstraint): on SQLite under an index of the engine's name,
// one for all the constraints on the same columns, and none for one on the
// primary key's.
func (f *foldedSource) withConstraints(lt catalog.Table) catalog.Table {
	kept := lt.Indexes[:0:0]
	n := 0
	for _, ix := range lt.Indexes {
		if !ix.Unique || ix.Where != "" || !f.uniques[f.uniqueKey(lt.Schema, ix.Name)] {
			kept = append(kept, ix)
			continue
		}
		u := catalog.UniqueConstraint{Name: ix.Name, Index: ix.Name, Columns: slices.Clone(ix.Columns)}
		if f.engine != render.DialectSQLite {
			lt.UniqueConstraints = append(lt.UniqueConstraints, u)
			kept = append(kept, ix)
			continue
		}
		sameAs := slices.IndexFunc(kept, func(k schema.Index) bool {
			return isSQLiteAutoIndex(k.Name) && slices.Equal(k.Columns, ix.Columns) && slices.Equal(k.Collations, ix.Collations)
		})
		switch {
		case sameAs >= 0:
			u.Index = kept[sameAs].Name
		case slices.Equal(lt.PrimaryKey, ix.Columns) && len(ix.Collations) == 0:
			u.Index = ""
		default:
			n++
			ix.Name = "sqlite_autoindex_" + lt.Name + "_" + strconv.Itoa(n)
			u.Index = ix.Name
			kept = append(kept, ix)
		}
		lt.UniqueConstraints = append(lt.UniqueConstraints, u)
	}
	lt.Indexes = kept
	return lt
}
