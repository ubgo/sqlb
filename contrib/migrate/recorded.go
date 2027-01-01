package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/schema"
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
// "sku"), each column's default as its definition wrote it, and each check's
// predicate as its definition wrote it. Its zero
// value is an owner with no state recorded, which declared nothing: every
// object is declared for the first time.
type recordedState struct {
	declared map[string]bool
	// defaults is each recorded column's default text, by the column's path;
	// a column recorded with no default is absent.
	defaults map[string]string
	// checks is each recorded check's predicate text, by the check's path.
	checks map[string]string
	// collations is each recorded column's collation as its definition
	// stated it, by the column's path; a column that stated none is absent.
	collations map[string]string
	// keyCollations is each recorded index's key collations as its
	// definition stated them, by the index's path, in the encoding's list
	// form; an index whose keys stated none is absent.
	keyCollations map[string]string
	// generated is each recorded generated column's expression as its
	// definition wrote it, by the column's path; a column that is not
	// generated is absent.
	generated map[string]string
	// raws is each recorded column's raw type as its definition spelled it,
	// by the column's path; a column of a portable type is absent.
	raws map[string]string
	// comments is each recorded table's and column's comment, by its path;
	// one that declared none is absent.
	comments map[string]string
	// tableDefaults is each recorded table's default charset and collation as
	// its definition stated them, by its path and the field's word.
	tableDefaults map[string]string
	// settings is what each recorded object's definition said of it that has
	// no field of its own, by the object's path (settingsPath) and the
	// setting's name, and settingTables the same as the state has it
	// (settings_state.go).
	settings      map[string]map[string]string
	settingTables []recordedSetting
}

// declares reports whether the recorded state declared the object at path.
func (r recordedState) declares(path string) bool { return r.declared[path] }

// defaultOf is the default the recorded state declared for the column at
// path, as Describe gave it to the encoding, and empty for none. It is what
// tells an expression default the definition changed from one the catalogue
// only prints otherwise (decision A5): the two texts are the definition's own,
// in the contribution's dialect, so they are compared exactly.
func (r recordedState) defaultOf(path string) string { return r.defaults[path] }

// checkOf is the predicate the recorded state declared for the check at path,
// as Describe gave it to the encoding, and empty for none. It tells a check
// whose definition changed from one MySQL only reprints, the way defaultOf
// does for an expression default (decision A5).
func (r recordedState) checkOf(path string) string { return r.checks[path] }

// collationOf is the collation the recorded state declared for the column at
// path, as its definition stated it, and empty for none. A declared
// collation that differs from it is the definition changing the column's
// collation, which a plan makes; one equal to it while the live column has
// another is drift, which a plan refuses.
func (r recordedState) collationOf(path string) string { return r.collations[path] }

// keyCollationsOf is the key collations the recorded state declared for the
// index at path, in the encoding's list form (listText), and empty for none.
// A declared index whose keys state the same is unchanged in its collations,
// so a live index that differs from it there was changed outside the
// definitions, which a plan refuses rather than undoes.
func (r recordedState) keyCollationsOf(path string) string { return r.keyCollations[path] }

// generatedOf is the expression the recorded state declared for the generated
// column at path, as Describe gave it to the encoding, and empty for none. It
// tells an expression the definition changed from one the engine only prints
// otherwise, the way defaultOf does for a default.
func (r recordedState) generatedOf(path string) string { return r.generated[path] }

// renamed is r read through the rename hints of h: every path recorded
// under a name a table or an object had is the path it has now, a table's
// objects moving with it, and a column's recorded default with its column. A
// generated column's expression names the columns it is computed from as they
// are now, since a rename rewrites it in the database and in the definition.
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
	out := recordedState{declared: make(map[string]bool, len(r.declared)), defaults: make(map[string]string, len(r.defaults)), checks: make(map[string]string, len(r.checks)), collations: make(map[string]string, len(r.collations)), keyCollations: make(map[string]string, len(r.keyCollations)), generated: make(map[string]string, len(r.generated)), raws: make(map[string]string, len(r.raws)), comments: make(map[string]string, len(r.comments)), tableDefaults: make(map[string]string, len(r.tableDefaults))}
	for p := range r.declared {
		out.declared[move(p)] = true
	}
	for p, d := range r.defaults {
		out.defaults[move(p)] = d
	}
	for p, c := range r.checks {
		out.checks[move(p)] = c
	}
	for p, c := range r.collations {
		out.collations[move(p)] = c
	}
	for p, c := range r.keyCollations {
		out.keyCollations[move(p)] = c
	}
	for p, raw := range r.raws {
		out.raws[move(p)] = raw
	}
	for p, c := range r.comments {
		out.comments[move(p)] = c
	}
	for p, d := range r.tableDefaults {
		i := strings.LastIndexByte(p, ' ')
		out.tableDefaults[move(p[:i])+p[i:]] = d
	}
	r.moveSettings(&out, h, move)
	for p, expr := range r.generated {
		p = move(p)
		table, _, _ := strings.Cut(p, " column ")
		for now, olds := range h.objectsFrom {
			for _, old := range olds {
				to, isColumn := strings.CutPrefix(now, table+" column ")
				from, same := strings.CutPrefix(old, table+" column ")
				if !isColumn || !same {
					continue
				}
				from, err := strconv.Unquote(from)
				if err == nil {
					expr = renameInCheck(expr, from, to)
				}
			}
		}
		out.generated[p] = expr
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
	"enum": true,
}

// parseState reads the paths a state row's encoding declares, and the value
// of every column's default line and every check's expr line. Every path a line names is declared, and so
// is every path that path is inside, except the path of a `retired true`
// line: a retired object is one the owner no longer declared. An empty text
// is no state recorded.
func parseState(text string) (recordedState, error) {
	r := recordedState{declared: map[string]bool{}, defaults: map[string]string{}, checks: map[string]string{}, collations: map[string]string{}, keyCollations: map[string]string{}, generated: map[string]string{}, raws: map[string]string{}, comments: map[string]string{}, tableDefaults: map[string]string{}}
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
		if field == "expr" && strings.Contains(prefixes[len(prefixes)-1], " check ") {
			// A check writes its predicate on its expr line (writeCheck).
			expr, err := strconv.Unquote(value)
			if err != nil {
				return recordedState{}, fmt.Errorf("%w: line %d: a check predicate that is not quoted: %q", errBadState, i+3, value)
			}
			r.checks[prefixes[len(prefixes)-1]] = expr
		}
		if field == "collation" && strings.Contains(prefixes[len(prefixes)-1], " column ") {
			// A column writes its collation on its collation line
			// (writeColumn); a table's line is its default collation.
			coll, err := strconv.Unquote(value)
			if err != nil {
				return recordedState{}, fmt.Errorf("%w: line %d: a collation that is not quoted: %q", errBadState, i+3, value)
			}
			r.collations[prefixes[len(prefixes)-1]] = coll
		}
		if field == "collations" && strings.Contains(prefixes[len(prefixes)-1], " index ") {
			// An index writes its keys' own collations on its collations
			// line (writeIndex), only when one states one.
			r.keyCollations[prefixes[len(prefixes)-1]] = value
		}
		if path := prefixes[len(prefixes)-1]; field == "raw" || field == "comment" || field == "charset" || field == "collation" && !strings.Contains(path, " column ") {
			// A column writes its raw type, a table its defaults, and both
			// a comment (writeColumn, writeTable).
			text, err := strconv.Unquote(value)
			if err != nil {
				return recordedState{}, fmt.Errorf("%w: line %d: a %s that is not quoted: %q", errBadState, i+3, field, value)
			}
			switch field {
			case "raw":
				r.raws[path] = text
			case "comment":
				r.comments[path] = text
			default:
				r.tableDefaults[path+" "+field] = text
			}
		}
		if field == "setting" {
			// Only a table writes setting lines (writeSettings).
			s, err := decodeSetting(value)
			if err != nil {
				return recordedState{}, fmt.Errorf("%w: line %d: %w", errBadState, i+3, err)
			}
			r.addSetting(prefixes[len(prefixes)-1], s)
		}
		if field == "generated" {
			// Only a column writes a generated line (writeColumn).
			var c schema.Column
			if err := columnField(&c, field, value); err != nil {
				return recordedState{}, fmt.Errorf("%w: line %d: a generated expression that does not read: %q", errBadState, i+3, value)
			}
			r.generated[prefixes[len(prefixes)-1]] = c.Generated.Expr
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
		" FROM " + l.relation().Qualified(d) +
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
		return "", 0, false, fmt.Errorf("migrate: reading %s's last state from the ledger %s: %w", owner, l.label(), err)
	}
	return state.String, gen.Int64, found, nil
}

// stateRecord is one state row of an owner: the encoding it holds and the
// generation it was written under.
type stateRecord struct {
	text       string
	generation int64
}

// ownerStates is every state row of the owner, oldest first, read as
// lastState reads the last: none for a ledger with no table or no state
// column. A move (Contribution.Moves) reads the newest of them that declares
// the table, which is not always the last: the previous owner may have
// written a state without it before the new owner was planned.
func (l Ledger) ownerStates(ctx context.Context, q execQuerier, owner string) ([]stateRecord, error) {
	exists, err := l.exists(ctx, q)
	if err != nil || !exists {
		return nil, err
	}
	present, err := l.presentColumns(ctx, q)
	if err != nil || !present[colState] {
		return nil, err
	}
	d := l.dialect
	query := "SELECT " + d.QuoteIdent(colGeneration) + ", " + d.QuoteIdent(colState) +
		" FROM " + l.relation().Qualified(d) +
		" WHERE " + d.QuoteIdent(colOwner) + " = " + d.Placeholder(1) + " AND " + d.QuoteIdent(colKind) + " = " + d.Placeholder(2) +
		" ORDER BY " + d.QuoteIdent(colSeq)
	rows, err := q.QueryContext(ctx, query, owner, string(RowState))
	if err != nil {
		return nil, fmt.Errorf("migrate: reading %s's states from the ledger %s: %w", owner, l.label(), err)
	}
	var out []stateRecord
	for rows.Next() {
		var gen sql.NullInt64
		var state sql.NullString
		if err := rows.Scan(&gen, &state); err != nil {
			return nil, errors.Join(fmt.Errorf("migrate: reading %s's states from the ledger %s: %w", owner, l.label(), err), rows.Close())
		}
		out = append(out, stateRecord{text: state.String, generation: gen.Int64})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("migrate: reading %s's states from the ledger %s: %w", owner, l.label(), err)
	}
	return out, nil
}
