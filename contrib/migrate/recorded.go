package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// What the owner declared when it last recorded a state is what tells a
// declared object the run must adopt from one it owns. The first time an
// object is declared and the database already has it with another shape (a
// column made by hand as integer, now declared text), the plan refuses rather
// than converting something no definition owned (spec 7.3); once the object
// is in a recorded state it is the owner's, and a difference is a change to
// plan. The previous release's definitions are not in memory, only in the
// state row it wrote, so that row's canonical encoding is read back here.

// recordedState is what an owner's last state row declared: the set of
// object paths, in the canonical encoding's path form (table "widgets" column
// "sku"), and each column's default as its definition wrote it. Its zero
// value is an owner with no state recorded, which declared nothing: every
// object is declared for the first time.
type recordedState struct {
	declared map[string]bool
	// defaults is each recorded column's default text, by the column's path;
	// a column recorded with no default is absent.
	defaults map[string]string
}

// declares reports whether the recorded state declared the object at path.
func (r recordedState) declares(path string) bool { return r.declared[path] }

// defaultOf is the default the recorded state declared for the column at
// path, as Describe gave it to the encoding, and empty for none. It is what
// tells an expression default the definition changed from one the catalogue
// only prints otherwise (decision A5): the two texts are the definition's own,
// in the contribution's dialect, so they are compared exactly.
func (r recordedState) defaultOf(path string) string { return r.defaults[path] }

// renamed is r read through the rename hints of h: every path recorded
// under a name a table or an object had is the path it has now, a table's
// objects moving with it, and a column's recorded default with its column.
// A state written before a rename ran declares the object under its old
// name; without this, the renamed object would read as declared for the
// first time, and any change made in the same generation as the rename
// would be refused as adopting it. Validation refuses an owner that still
// declares an old name, so no recorded path is moved onto one the owner
// declares under its own name.
func (r recordedState) renamed(h hints) recordedState {
	if len(h.tablesFrom) == 0 && len(h.objectsFrom) == 0 {
		return r
	}
	move := func(path string) string {
		for _, renames := range []map[string][]string{h.tablesFrom, h.objectsFrom} {
			for now, olds := range renames {
				for _, old := range olds {
					if path == old || strings.HasPrefix(path, old+" ") {
						path = now + path[len(old):]
					}
				}
			}
		}
		return path
	}
	out := recordedState{declared: make(map[string]bool, len(r.declared)), defaults: make(map[string]string, len(r.defaults))}
	for p := range r.declared {
		out.declared[move(p)] = true
	}
	for p, d := range r.defaults {
		out.defaults[move(p)] = d
	}
	return out
}

// errBadState reports a state row whose text is not a canonical encoding this
// release can read: written by a later format, or damaged.
var errBadState = errors.New("migrate: the recorded state is not a version 1 canonical encoding")

// pathWords are the kind words a path segment starts with. A field word is
// never one of them, which is what lets a line be split into its path and its
// field without knowing the field.
var pathWords = map[string]bool{
	"schema": true, "table": true, "column": true, "index": true, "foreign_key": true,
	"check": true, "constraint": true, "engine_index": true, "statement": true, "step": true,
}

// parseState reads the paths a state row's encoding declares, and the value
// of every column's default line. Every path a line names is declared, and so
// is every path that path is inside, except the path of a `retired true`
// line: a retired object is one the owner no longer declared. An empty text
// is no state recorded.
func parseState(text string) (recordedState, error) {
	r := recordedState{declared: map[string]bool{}, defaults: map[string]string{}}
	if text == "" {
		return r, nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 2 || lines[0] != canonicalHeader || !strings.HasPrefix(lines[1], "engine ") {
		return recordedState{}, fmt.Errorf("%w: it starts %q", errBadState, firstLine(text))
	}
	for i, line := range lines[2:] {
		prefixes, field, value, err := splitPath(line)
		if err != nil {
			return recordedState{}, fmt.Errorf("%w: line %d: %w", errBadState, i+3, err)
		}
		if field == "default" {
			// Only a column writes a default line (writeColumn).
			def, err := strconv.Unquote(value)
			if err != nil {
				return recordedState{}, fmt.Errorf("%w: line %d: a default that is not quoted: %q", errBadState, i+3, value)
			}
			r.defaults[prefixes[len(prefixes)-1]] = def
		}
		if field == "columns" && len(prefixes) > 1 && strings.HasPrefix(lastSegment(prefixes), "index #") {
			// An unnamed index is also known by its columns (keyPath),
			// because its number moves when another one is declared.
			r.declared[prefixes[len(prefixes)-2]+" key "+value] = true
		}
		last := len(prefixes)
		if field == "retired" {
			last--
		}
		for _, p := range prefixes[:last] {
			r.declared[p] = true
		}
	}
	return r, nil
}

// lastSegment is the last segment of the innermost of prefixes, its kind
// word and name.
func lastSegment(prefixes []string) string {
	inner, outer := prefixes[len(prefixes)-1], prefixes[len(prefixes)-2]
	return strings.TrimPrefix(inner, outer+" ")
}

// keyPath is the path an unnamed key is known by outside the encoding: its
// table's path, the word key, and its columns as the encoding lists them.
// The encoding numbers unnamed indexes (index #1) in the order of their
// lines, so a key's number moves when another is declared before it; its
// columns do not, and on SQLite, the one engine where an unnamed key is
// declared (checkNamed), they are its identity. parseState records the path
// for every unnamed index of a state, so a key declared before is found by
// its columns.
func keyPath(table string, columns []string) string { return table + " key " + listText(columns) }

// firstLine is a text's first line, for a message.
func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

// splitPath splits a line into its paths, the path of each segment from the
// first to the object's own, the field word after them and the field's
// value, the rest of the line.
func splitPath(line string) (prefixes []string, field, value string, err error) {
	rest := line
	var path string
	for {
		word, after, ok := strings.Cut(rest, " ")
		if !ok {
			return nil, "", "", errors.New("a line without a field")
		}
		if !pathWords[word] {
			if path == "" {
				return nil, "", "", fmt.Errorf("a line without a path: %q", line)
			}
			return prefixes, word, after, nil
		}
		name, after2, err := segmentName(after)
		if err != nil {
			return nil, "", "", err
		}
		if path != "" {
			path += " "
		}
		path += word + " " + name
		prefixes = append(prefixes, path)
		rest = after2
	}
}

// segmentName reads a segment's name, quoted or a number for an unnamed
// object (#1), and the text after it and its space.
func segmentName(s string) (name, rest string, err error) {
	if strings.HasPrefix(s, "#") {
		n, after, _ := strings.Cut(s, " ")
		return n, after, nil
	}
	q, err := strconv.QuotedPrefix(s)
	if err != nil {
		return "", "", fmt.Errorf("a segment name that is not quoted: %q", s)
	}
	return q, strings.TrimPrefix(s[len(q):], " "), nil
}

// lastState is the owner's state row with the highest seq: the encoding it
// holds and the generation it was written under, and whether there is one. A
// ledger with no table, or one no release has upgraded yet and so with no
// state column, has none; reading it changes nothing, so a dry run reads it
// as it finds it. q is the transaction the plan reads in, or a connection.
func (l Ledger) lastState(ctx context.Context, q execQuerier, owner string) (text string, generation int64, found bool, err error) {
	exists, err := l.exists(ctx, q)
	if err != nil || !exists {
		return "", 0, false, err
	}
	present, err := l.presentColumns(ctx, q)
	if err != nil || !present[colState] {
		return "", 0, false, err
	}
	d := l.dialect
	query := "SELECT " + d.QuoteIdent(colGeneration) + ", " + d.QuoteIdent(colState) +
		" FROM " + l.table.Qualified(d) +
		" WHERE " + d.QuoteIdent(colOwner) + " = " + d.Placeholder(1) + " AND " + d.QuoteIdent(colKind) + " = " + d.Placeholder(2) +
		" ORDER BY " + d.QuoteIdent(colSeq) + " DESC LIMIT 1"
	var gen sql.NullInt64
	var state sql.NullString
	rows, err := q.QueryContext(ctx, query, owner, string(RowState))
	if err == nil {
		if found = rows.Next(); found {
			err = rows.Scan(&gen, &state)
		}
		err = errors.Join(err, rows.Err(), rows.Close())
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("migrate: reading %s's last state from the ledger %s: %w", owner, l.table.Name, err)
	}
	return state.String, gen.Int64, found, nil
}
