package schema

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

// A CREATE TABLE and a CREATE INDEX say more than Column, Index, ForeignKey and
// Check have fields for: an index's storage parameters, how a foreign key is
// deferred, where a wide value is stored, whether a table is STRICT. Each such
// thing is a Setting, by one rule for all of them: whatever a statement says
// that no field holds is a setting, and a word this file does not know is one
// too (SettingOption), so nothing an engine package learns to write is passed
// over in silence by a tool that compares a definition with a database.
//
// The settings are read from the statement itself, one reader for the three
// engines, rather than described by each builder beside it: the text a
// definition builds, the text SQLite keeps in sqlite_schema, the one MySQL
// prints with SHOW CREATE TABLE and the one a migration file holds are then
// read the same way.

// SettingOf is the kind of object a Setting is of.
type SettingOf string

// The kinds of object. A UNIQUE constraint is an index, as Table.Indexes has
// it; a foreign key, a check and an exclusion constraint are constraints.
const (
	SettingOfTable      SettingOf = ""
	SettingOfPrimaryKey SettingOf = "primary_key"
	SettingOfColumn     SettingOf = "column"
	SettingOfIndex      SettingOf = "index"
	SettingOfConstraint SettingOf = "constraint"
)

// Setting is one thing a definition says of a table or an object of it that no
// other field of Table holds. A setting nobody states is absent: the object
// has whatever its engine gives it.
type Setting struct {
	// Of and Object are what the setting is of: the kind, and the object's
	// name, empty for the table, its primary key and an unnamed object.
	Of     SettingOf
	Object string
	// Name is the setting's: one of the SettingName constants, or one of
	// them with what it is about after a space, "storage parameter
	// fillfactor", "operator class of key 2".
	Name string
	// Value is its value as the statement writes it, a name or a string
	// without its quotes, and "true" for one that is only there or not.
	Value string
	// Default is set by a tool that reads a database: the value is what an
	// object that states none has, so a definition that says nothing of the
	// setting means it.
	Default bool
}

// The names of settings. The ones that end a sentence of their own are
// followed by what they are about.
const (
	SettingStorageParameter = "storage parameter" // ... <name>
	SettingInclude          = "included columns"
	SettingMethod           = "method" // on MySQL as written; InnoDB makes a BTREE of any
	SettingUnique           = "unique"
	SettingNullsNotDistinct = "nulls not distinct"
	SettingPredicate        = "predicate"
	SettingKind             = "kind"                     // FULLTEXT or SPATIAL
	SettingKey              = "key"                      // ... <n>
	SettingKeyOrder         = "order of key"             // ... <n>
	SettingKeyCollation     = "collation of key"         // ... <n>
	SettingKeyOpClass       = "operator class of key"    // ... <n>
	SettingKeyParameter     = "operator class parameter" // ... <name> of key <n>
	SettingKeyPrefix        = "prefix length of key"     // ... <n>
	SettingWithoutOverlaps  = "without overlaps"
	SettingComment          = "comment"
	SettingKeyBlockSize     = "key block size"
	SettingParser           = "parser"
	SettingInvisible        = "invisible"
	SettingConflict         = "on conflict"
	SettingNotNullConflict  = "not null on conflict"
	SettingAutoincrement    = "autoincrement"
	SettingStorage          = "storage"
	SettingCompression      = "compression"
	SettingOnUpdate         = "on update"
	SettingSRID             = "srid"
	SettingMatch            = "match"
	SettingDeferrable       = "deferrable" // INITIALLY IMMEDIATE or INITIALLY DEFERRED
	SettingNotEnforced      = "not enforced"
	SettingNoInherit        = "no inherit"
	SettingPeriod           = "period"
	SettingOnDeleteColumns  = "on delete columns"
	SettingExclusion        = "exclusion"
	SettingPersistence      = "persistence" // UNLOGGED or TEMPORARY
	SettingAccessMethod     = "access method"
	SettingPartitionBy      = "partition by"
	SettingInherits         = "inherits"
	SettingTablespace       = "tablespace"
	SettingEngine           = "engine"
	SettingRowFormat        = "row format"
	SettingStrict           = "strict"
	SettingWithoutRowID     = "without rowid"
	SettingOption           = "option" // ... <name>: one this package has no name for
)

// settingTrue is the value of a setting that is only there or not.
const settingTrue = "true"

// StatedObject is one object a statement makes or restates, and everything the
// statement says of it that is a Setting; none for one that says nothing.
//
// Alters is true for one the statement only changes, ALTER INDEX ... SET
// (fillfactor = 70): Clears are then the names of the settings it takes away,
// Settings the ones it gives after that, and it says nothing of any other.
type StatedObject struct {
	Of       SettingOf
	Name     string
	Settings []Setting
	Alters   bool
	Clears   []string
}

// Stated is what one statement says of a table: its name as written, and the
// objects the statement makes. Created is true for a CREATE TABLE, which says
// what the table itself is.
type Stated struct {
	Schema, Table string
	Created       bool
	Objects       []StatedObject
}

// Settings is every setting of the statement's objects, in order.
func (s Stated) Settings() []Setting {
	var out []Setting
	for _, o := range s.Objects {
		out = append(out, o.Settings...)
	}
	return out
}

// ReadStatement reads what a CREATE TABLE, a CREATE INDEX, an ALTER TABLE or an
// ALTER INDEX says of a table's objects, in the grammar of engine, one of the
// names render.DialectName gives ("postgres", "mysql", "sqlite"). An ALTER INDEX
// names no table. False for any other statement, for one that says nothing of a
// setting or an object, a rename or a drop, and for a CREATE TABLE with no
// element list.
func ReadStatement(engine, sql string) (Stated, bool) {
	r := reader{engine: engine, mysql: engine == engineMySQL}
	if r.mysql {
		sql = withoutVersionComments(sql)
	}
	t := r.tokens(sql)
	switch {
	case t.word(0, "CREATE"):
		return r.create(t[1:])
	case t.word(0, "ALTER") && t.word(1, "TABLE"):
		return r.alter(t[2:])
	case t.word(0, "ALTER") && t.word(1, "INDEX"):
		return r.alterIndex(t[2:])
	}
	return Stated{}, false
}

// The engines' names, as engineTypes has them.
const (
	engineMySQL    = "mysql"
	enginePostgres = "postgres"
	engineSQLite   = "sqlite"
)

// reader reads one statement of one engine.
type reader struct {
	engine string
	mysql  bool
	out    Stated
}

// token is one word, quoted name, string, parenthesised group with all inside
// it, or other character of a statement, and where it starts and ends.
type token struct {
	text     string
	from, to int
}

// tokens is a run of one statement's tokens, all of one source.
type tokens []token

// word reports whether token i is the bare word w.
func (t tokens) word(i int, w string) bool { return i < len(t) && strings.EqualFold(t[i].text, w) }

// words reports whether the tokens from i are the bare words of ws.
func (t tokens) words(i int, ws ...string) bool {
	for j, w := range ws {
		if !t.word(i+j, w) {
			return false
		}
	}
	return true
}

// group reports whether token i is a parenthesised group.
func (t tokens) group(i int) bool { return i < len(t) && strings.HasPrefix(t[i].text, "(") }

// at is token i's text, empty past the end.
func (t tokens) at(i int) string {
	if i < len(t) {
		return t[i].text
	}
	return ""
}

// split is t cut at its commas.
func (t tokens) split() []tokens {
	var out []tokens
	from := 0
	for i := range t {
		if t[i].text == "," {
			out, from = append(out, t[from:i]), i+1
		}
	}
	return append(out, t[from:])
}

// text is t as a statement writes it, one space where the source has any.
func (t tokens) text() string {
	var b strings.Builder
	for i, tk := range t {
		if i > 0 && tk.from > t[i-1].to {
			b.WriteByte(' ')
		}
		b.WriteString(tk.text)
	}
	return b.String()
}

// tokens splits s.
func (r *reader) tokens(s string) tokens {
	var out tokens
	add := func(from, to int) int { out = append(out, token{s[from:to], from, to}); return to }
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && strings.HasPrefix(s[i:], "--"), c == '/' && strings.HasPrefix(s[i:], "/*"):
			i = skipComment(s, i)
		case c == '\'' || c == '"' || c == '`' || c == '[' && r.engine == engineSQLite:
			i = add(i, r.quoteEnd(s, i))
		case c == '(':
			i = add(i, r.groupEnd(s, i))
		case wordByte(c):
			j := i
			for j < len(s) && wordByte(s[j]) {
				j++
			}
			if j < len(s) && s[j] == '\'' && j == i+1 && (c == 'E' || c == 'e') {
				j = r.quoteEnd(s, j)
			}
			i = add(i, j)
		default:
			i = add(i, i+1)
		}
	}
	return out
}

// skipComment is where the comment that starts at i ends.
func skipComment(s string, i int) int {
	end, n := "\n", 1
	if s[i] == '/' {
		end, n = "*/", 2
	}
	j := strings.Index(s[i+1:], end)
	if j < 0 {
		return len(s)
	}
	return i + 1 + j + n
}

// wordByte reports whether c may be in a bare word.
func wordByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// quoteEnd is where the quoted text that starts at i ends: at its closing
// quote, a doubled one being a quote inside it, as one after a backslash is in
// MySQL's strings and in Postgres's E'...'.
func (r *reader) quoteEnd(s string, i int) int {
	q := s[i]
	if q == '[' {
		q = ']'
	}
	slash := q == '\'' && (r.mysql || i > 0 && (s[i-1] == 'E' || s[i-1] == 'e'))
	for j := i + 1; j < len(s); j++ {
		switch {
		case slash && s[j] == '\\':
			j++
		case s[j] != q:
		case q != ']' && j+1 < len(s) && s[j+1] == q:
			j++
		default:
			return j + 1
		}
	}
	return len(s)
}

// groupEnd is where the parenthesised group that starts at i ends.
func (r *reader) groupEnd(s string, i int) int {
	depth := 0
	for j := i; j < len(s); {
		switch s[j] {
		case '\'', '"', '`':
			j = r.quoteEnd(s, j)
			continue
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return j + 1
			}
		}
		j++
	}
	return len(s)
}

// inside is the tokens of a group token.
func (r *reader) inside(t token) tokens {
	return r.tokens(strings.TrimSuffix(strings.TrimPrefix(t.text, "("), ")"))
}

// unquoted is a name or a string as the engine reads it: what its quotes hold,
// and on Postgres a bare name in lower case.
func (r *reader) unquoted(s string) string {
	if len(s) < 2 {
		return s
	}
	if (s[0] == 'E' || s[0] == 'e') && s[1] == '\'' {
		return strings.ReplaceAll(r.unquoted(s[1:]), `\\`, `\`)
	}
	switch q := s[:1]; q {
	case `"`, "`", "'":
		in := strings.ReplaceAll(s[1:len(s)-1], q+q, q)
		if r.mysql && q == "'" {
			in = strings.NewReplacer(`\\`, `\`, `\'`, `'`, `\"`, `"`, `\n`, "\n", `\r`, "\r", `\t`, "\t", `\0`, "\x00").Replace(in)
		}
		return in
	case "[":
		return s[1 : len(s)-1]
	}
	if r.engine == enginePostgres {
		return strings.ToLower(s)
	}
	return s
}

// withoutVersionComments is a MySQL statement with the text of its version
// comments, /*!80016 NOT ENFORCED */, as part of it.
func withoutVersionComments(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "/*!")
		if i < 0 {
			break
		}
		j := strings.Index(s[i:], "*/")
		if j < 0 {
			break
		}
		b.WriteString(s[:i])
		b.WriteString(strings.TrimLeft(s[i+3:i+j], "0123456789"))
		s = s[i+j+2:]
	}
	return b.String() + s
}

// name reads a name, qualified or not, and the tokens after it.
func (r *reader) name(t tokens) (sch, name string, rest tokens) {
	if len(t) == 0 {
		return "", "", nil
	}
	name = r.unquoted(t[0].text)
	if t.at(1) == "." && len(t) > 2 {
		return name, r.unquoted(t[2].text), t[3:]
	}
	return "", name, t[1:]
}

// past is t without the words of ws when it starts with them.
func past(t tokens, ws ...string) tokens {
	if t.words(0, ws...) {
		return t[len(ws):]
	}
	return t
}

// object adds an object to what the statement says.
func (r *reader) object(of SettingOf, name string) *StatedObject {
	r.out.Objects = append(r.out.Objects, StatedObject{Of: of, Name: name})
	return &r.out.Objects[len(r.out.Objects)-1]
}

// set adds a setting to o.
func (o *StatedObject) set(name, value string) {
	o.Settings = append(o.Settings, Setting{Of: o.Of, Object: o.Name, Name: name, Value: value})
}

// create reads a CREATE TABLE or CREATE INDEX after its first word.
func (r *reader) create(t tokens) (Stated, bool) {
	kind, unique, persistence := "", false, ""
	for ; len(t) > 0; t = t[1:] {
		switch w := strings.ToUpper(t[0].text); w {
		case "UNIQUE":
			unique = true
		case "FULLTEXT", "SPATIAL":
			kind = w
		case "TEMP", "TEMPORARY":
			persistence = "TEMPORARY"
		case "UNLOGGED":
			persistence = w
		case "GLOBAL", "LOCAL":
		case "INDEX":
			return r.createIndex(t[1:], kind, unique)
		case "TABLE":
			return r.createTable(t[1:], persistence)
		default:
			return Stated{}, false
		}
	}
	return Stated{}, false
}

// createTable reads a CREATE TABLE after that word.
func (r *reader) createTable(t tokens, persistence string) (Stated, bool) {
	r.out.Schema, r.out.Table, t = r.name(past(t, "IF", "NOT", "EXISTS"))
	if !t.group(0) {
		return Stated{}, false
	}
	r.out.Created = true
	table := StatedObject{}
	if persistence != "" {
		table.set(SettingPersistence, persistence)
	}
	r.tableOptions(&table, t[1:])
	r.out.Objects = append(r.out.Objects, table)
	for _, el := range r.inside(t[0]).split() {
		r.element(el)
	}
	return r.out, true
}

// alter reads the objects an ALTER TABLE adds, restates or changes.
func (r *reader) alter(t tokens) (Stated, bool) {
	r.out.Schema, r.out.Table, t = r.name(past(past(t, "IF", "EXISTS"), "ONLY"))
	var table StatedObject
	for _, a := range t.split() {
		switch {
		case a.word(0, "ADD") && !(a.word(1, "PARTITION") && r.mysql):
			r.element(past(past(a[1:], "COLUMN"), "IF", "NOT", "EXISTS"))
		case a.word(0, "MODIFY"):
			r.element(past(a[1:], "COLUMN"))
		case a.word(0, "CHANGE"):
			if a = past(a[1:], "COLUMN"); len(a) > 1 {
				r.element(a[1:])
			}
		case a.word(0, "ALTER"):
			r.alterObject(a[1:])
		case a.word(0, "SET"), a.word(0, "RESET"):
			r.alterStorage(&table, a)
		case r.mysql && (a.at(1) == "=" || a.word(0, "ENGINE") || a.word(0, "ROW_FORMAT") || a.words(0, "PARTITION", "BY")):
			r.tableOptions(&table, a)
		case r.mysql && a.words(0, "REMOVE", "PARTITIONING"):
			table.Clears = append(table.Clears, SettingPartitionBy)
		}
	}
	if len(table.Settings)+len(table.Clears) > 0 {
		table.Alters = true
		r.out.Objects = append(r.out.Objects, table)
	}
	return r.out, len(r.out.Objects) > 0
}

// alterIndex reads Postgres's ALTER INDEX after those words.
func (r *reader) alterIndex(t tokens) (Stated, bool) {
	var o StatedObject
	o.Of, o.Alters = SettingOfIndex, true
	r.out.Schema, o.Name, t = r.name(past(t, "IF", "EXISTS"))
	r.alterStorage(&o, t)
	if len(o.Settings)+len(o.Clears) == 0 {
		return Stated{}, false
	}
	r.out.Objects = append(r.out.Objects, o)
	return r.out, true
}

// alterStorage reads the SET and RESET of a Postgres table or index.
func (r *reader) alterStorage(o *StatedObject, t tokens) {
	switch {
	case t.word(0, "SET") && t.group(1):
		r.parameters(o, t[1], SettingStorageParameter, "")
	case t.word(0, "RESET") && t.group(1):
		for _, p := range r.inside(t[1]).split() {
			o.Clears = append(o.Clears, SettingStorageParameter+" "+r.parameterName(p))
		}
	case t.words(0, "SET", "TABLESPACE"):
		o.set(SettingTablespace, r.unquoted(t.at(2)))
	case t.words(0, "SET", "LOGGED"):
		o.Clears = append(o.Clears, SettingPersistence)
	case t.words(0, "SET", "UNLOGGED"):
		o.set(SettingPersistence, "UNLOGGED")
	case t.words(0, "SET", "ACCESS", "METHOD"):
		o.set(SettingAccessMethod, r.unquoted(t.at(3)))
	}
}

// alterObject reads what an ALTER TABLE changes of a column, a constraint or a
// MySQL index, after its ALTER.
func (r *reader) alterObject(t tokens) {
	o := StatedObject{Of: SettingOfColumn, Alters: true}
	switch {
	case t.word(0, "CONSTRAINT"), t.word(0, "CHECK"):
		o.Of, t = SettingOfConstraint, t[1:]
	case t.word(0, "INDEX") && r.mysql:
		o.Of, t = SettingOfIndex, t[1:]
	default:
		t = past(t, "COLUMN")
	}
	if len(t) < 2 {
		return
	}
	o.Name, t = r.unquoted(t[0].text), t[1:]
	clears := func(names ...string) { o.Clears = append(o.Clears, names...) }
	switch {
	case t.word(0, "SET") && t.word(1, "INVISIBLE"), t.word(0, "INVISIBLE"):
		o.set(SettingInvisible, settingTrue)
	case t.word(0, "SET") && t.word(1, "VISIBLE"), t.word(0, "VISIBLE"):
		clears(SettingInvisible)
	case t.words(0, "SET", "STORAGE"):
		clears(SettingStorage)
		if !t.word(2, "DEFAULT") {
			o.set(SettingStorage, strings.ToUpper(t.at(2)))
		}
	case t.words(0, "SET", "COMPRESSION"):
		clears(SettingCompression)
		if v := r.unquoted(t.at(2)); !strings.EqualFold(v, "default") {
			o.set(SettingCompression, v)
		}
	case t.word(0, "TYPE"), t.words(0, "SET", "DATA", "TYPE"):
		// Postgres gives the column the new type's storage and compression.
		clears(SettingStorage, SettingCompression)
	case o.Of == SettingOfConstraint:
		for i := range t {
			switch {
			case t.word(i, "DEFERRABLE"):
				clears(SettingDeferrable)
			case t.word(i, "ENFORCED"):
				clears(SettingNotEnforced)
			}
		}
		r.constraintTail(&o, t)
	}
	if len(o.Settings)+len(o.Clears) > 0 {
		r.out.Objects = append(r.out.Objects, o)
	}
}

// element reads one element of a table's list: a table constraint, a MySQL
// key, or a column.
func (r *reader) element(t tokens) {
	if len(t) == 0 {
		return
	}
	named, name := false, ""
	if t.word(0, "CONSTRAINT") && len(t) > 2 {
		named, name, t = true, r.unquoted(t[1].text), t[2:]
	}
	switch w := strings.ToUpper(t[0].text); {
	case w == "PRIMARY":
		r.key(r.object(SettingOfPrimaryKey, ""), past(t, "PRIMARY", "KEY"), true)
	case w == "UNIQUE":
		t = past(past(t[1:], "KEY"), "INDEX")
		if t = past(past(t, "NULLS", "NOT", "DISTINCT"), "NULLS", "DISTINCT"); !t.group(0) && !t.word(0, "USING") && len(t) > 0 {
			name, t = r.unquoted(t[0].text), t[1:]
		}
		r.key(r.object(SettingOfIndex, name), t, false)
	case w == "CHECK" && t.group(1):
		o := r.object(SettingOfConstraint, name)
		r.leftover(o, r.constraintTail(o, t[2:]))
	case w == "FOREIGN":
		r.foreignKey(r.object(SettingOfConstraint, name), past(t, "FOREIGN", "KEY"))
	case w == "EXCLUDE":
		r.object(SettingOfConstraint, name).set(SettingExclusion, t[1:].text())
	case r.mysql && !named && (w == "KEY" || w == "INDEX" || w == "FULLTEXT" || w == "SPATIAL"):
		kind := ""
		if w == "FULLTEXT" || w == "SPATIAL" {
			kind, t = w, t[1:]
		}
		t = past(past(t, "KEY"), "INDEX")
		if len(t) > 0 && !t.group(0) && !t.word(0, "USING") {
			name, t = r.unquoted(t[0].text), t[1:]
		}
		r.indexRest(r.object(SettingOfIndex, name), t, kind, false)
	default:
		r.column(t)
	}
}

// key reads a PRIMARY KEY or UNIQUE constraint from its columns on. What a
// unique one includes Index.Include holds.
func (r *reader) key(o *StatedObject, t tokens, primary bool) {
	if r.mysql {
		r.indexRest(o, t, "", !primary)
		return
	}
	if t.group(0) {
		for i, k := range r.inside(t[0]).split() {
			if len(k) > 2 && k.words(len(k)-2, "WITHOUT", "OVERLAPS") {
				o.set(SettingWithoutOverlaps, settingTrue)
			}
			if primary && len(k) > 1 && k.word(len(k)-1, string(Descending)) {
				o.set(numbered(SettingKeyOrder, i), string(Descending))
			}
		}
		t = t[1:]
	}
	if t.word(0, "INCLUDE") && t.group(1) {
		if primary {
			o.set(SettingInclude, r.names(t[1]))
		}
		t = t[2:]
	}
	r.leftover(o, r.constraintTail(o, t))
}

// leftover makes what a constraint says and this file has no case for an
// option of it.
func (r *reader) leftover(o *StatedObject, t tokens) {
	if len(t) > 0 {
		o.set(SettingOption+" "+strings.ToLower(t[0].text), t.text())
	}
}

// foreignKey reads a foreign key from its columns on.
func (r *reader) foreignKey(o *StatedObject, t tokens) {
	if t.group(0) {
		cols := r.inside(t[0]).split()
		if last := cols[len(cols)-1]; len(last) > 1 && last.word(0, "PERIOD") {
			o.set(SettingPeriod, settingTrue)
		}
		t = t[1:]
	}
	r.leftover(o, r.references(o, t))
}

// references reads a REFERENCES clause and what follows it, and returns what
// is not the constraint's.
func (r *reader) references(o *StatedObject, t tokens) tokens {
	_, _, t = r.name(past(t, "REFERENCES"))
	if t.group(0) {
		t = t[1:]
	}
	return r.constraintTail(o, t)
}

// constraintTail reads what may follow any constraint, and returns the rest:
// the next part of a column, or what a table constraint says that this file has
// no case for (leftover).
func (r *reader) constraintTail(o *StatedObject, t tokens) tokens {
	for len(t) > 0 {
		switch {
		case t.word(0, "MATCH"):
			if !t.word(1, "SIMPLE") {
				o.set(SettingMatch, strings.ToUpper(t.at(1)))
			}
			t = t[min(2, len(t)):]
		case t.words(0, "NOT", "DEFERRABLE"):
			t = t[2:]
			if t.word(0, "INITIALLY") {
				t = t[min(2, len(t)):]
			}
		case t.word(0, "DEFERRABLE"), t.word(0, "INITIALLY"):
			t = past(t, "DEFERRABLE")
			when := "INITIALLY IMMEDIATE"
			if t.word(0, "INITIALLY") {
				when, t = "INITIALLY "+strings.ToUpper(t.at(1)), t[min(2, len(t)):]
			}
			o.set(SettingDeferrable, when)
		case t.words(0, "NO", "INHERIT"):
			o.set(SettingNoInherit, settingTrue)
			t = t[2:]
		case t.words(0, "NOT", "ENFORCED"):
			o.set(SettingNotEnforced, settingTrue)
			t = t[2:]
		case t.words(0, "NOT", "VALID"):
			t = t[2:]
		case t.word(0, "ENFORCED"):
			t = t[1:]
		case t.words(0, "ON", "CONFLICT"):
			if !t.word(2, "ABORT") {
				o.set(SettingConflict, strings.ToUpper(t.at(2)))
			}
			t = t[min(3, len(t)):]
		case t.words(0, "ON", "DELETE"), t.words(0, "ON", "UPDATE"):
			deletes, n := t.word(1, "DELETE"), 3
			if t.word(2, "SET") || t.word(2, "NO") {
				n = 4
			}
			if t = t[min(n, len(t)):]; t.group(0) {
				if deletes {
					o.set(SettingOnDeleteColumns, r.names(t[0]))
				}
				t = t[1:]
			}
		case t.word(0, "WITH") && t.group(1):
			r.parameters(o, t[1], SettingStorageParameter, "")
			t = t[2:]
		case t.words(0, "USING", "INDEX", "TABLESPACE"):
			o.set(SettingTablespace, r.unquoted(t.at(3)))
			t = t[min(4, len(t)):]
		default:
			return t
		}
	}
	return nil
}

// column reads a column's definition: its own settings, and those of the
// constraints written inside it.
func (r *reader) column(t tokens) {
	name := r.unquoted(t[0].text)
	col := StatedObject{Of: SettingOfColumn, Name: name}
	named := ""
	for t = t[1:]; len(t) > 0; {
		con := named
		named = ""
		switch {
		case t.word(0, "CONSTRAINT") && len(t) > 1:
			named, t = r.unquoted(t[1].text), t[2:]
		case t.word(0, "STORAGE") && !r.mysql && len(t) > 1:
			col.set(SettingStorage, strings.ToUpper(t[1].text))
			t = t[2:]
		case t.word(0, "COMPRESSION") && len(t) > 1:
			if v := r.unquoted(t[1].text); !strings.EqualFold(v, "default") {
				col.set(SettingCompression, v)
			}
			t = t[2:]
		case t.word(0, "INVISIBLE") && r.mysql:
			col.set(SettingInvisible, settingTrue)
			t = t[1:]
		case t.word(0, "SRID") && r.mysql && len(t) > 1:
			col.set(SettingSRID, t[1].text)
			t = t[2:]
		case r.mysql && (t.word(0, "COLUMN_FORMAT") || t.word(0, "STORAGE") || t.word(0, "ENGINE_ATTRIBUTE") || t.word(0, "SECONDARY_ENGINE_ATTRIBUTE")):
			var opt, value string
			if opt, value, t = r.option(t); !strings.EqualFold(value, "default") {
				col.set(SettingOption+" "+opt, value)
			}
		case t.words(0, "ON", "UPDATE") && r.mysql && len(t) > 2:
			n := 3
			if t.group(3) {
				n = 4
			}
			col.set(SettingOnUpdate, strings.ToUpper(strings.ReplaceAll(t[2:n].text(), "()", "")))
			t = t[n:]
		case t.words(0, "NOT", "NULL"):
			if t = t[2:]; t.words(0, "ON", "CONFLICT") {
				if !t.word(2, "ABORT") {
					col.set(SettingNotNullConflict, strings.ToUpper(t.at(2)))
				}
				t = t[min(3, len(t)):]
			}
		case t.words(0, "PRIMARY", "KEY"):
			key := r.object(SettingOfPrimaryKey, "")
			if t = t[2:]; t.word(0, string(Descending)) {
				key.set(numbered(SettingKeyOrder, 0), string(Descending))
			}
			t = r.constraintTail(key, past(past(t, string(Descending)), string(Ascending)))
			if t.word(0, "AUTOINCREMENT") {
				key.set(SettingAutoincrement, settingTrue)
				t = t[1:]
			}
		case t.word(0, "UNIQUE"):
			t = r.constraintTail(r.object(SettingOfIndex, con), past(t[1:], "KEY"))
		case t.word(0, "CHECK") && t.group(1):
			t = r.constraintTail(r.object(SettingOfConstraint, con), t[2:])
		case t.word(0, "REFERENCES"):
			t = r.references(r.object(SettingOfConstraint, con), t)
		default:
			t = t[1:]
		}
	}
	r.out.Objects = append(r.out.Objects, col)
}

// createIndex reads a CREATE INDEX after that word.
func (r *reader) createIndex(t tokens, kind string, unique bool) (Stated, bool) {
	sch, name, t := r.name(past(past(t, "CONCURRENTLY"), "IF", "NOT", "EXISTS"))
	using := tokens(nil)
	if t.word(0, "USING") && len(t) > 1 {
		using, t = t[:2], t[2:]
	}
	if !t.word(0, "ON") {
		return Stated{}, false
	}
	r.out.Schema, r.out.Table, t = r.name(past(t[1:], "ONLY"))
	r.out.Schema = cmp.Or(r.out.Schema, sch)
	r.indexRest(r.object(SettingOfIndex, name), append(slices.Clone(using), t...), kind, unique)
	return r.out, true
}

// indexKey is one key of an index as its statement writes it.
type indexKey struct {
	// expr is what the key is of: a column's name, unquoted, or an
	// expression without the parentheses around it, and isExpr which.
	expr   string
	isExpr bool
	prefix string
	rest   tokens
}

// indexKeys reads the keys of an index.
func (r *reader) indexKeys(t token) []indexKey {
	var out []indexKey
	for _, k := range r.inside(t).split() {
		if len(k) == 0 {
			continue
		}
		n := 1
		if r.engine == engineSQLite {
			for n < len(k) && !k.word(n, "COLLATE") && !k.word(n, string(Ascending)) && !k.word(n, string(Descending)) {
				n++
			}
		} else if k.group(1) {
			n = 2
		}
		key := indexKey{rest: k[n:]}
		if r.mysql && n == 2 {
			key.expr, key.prefix = r.unquoted(k[0].text), strings.Trim(k[1].text, "() ")
		} else {
			key.expr, key.isExpr = r.keyExpr(k[:n])
		}
		out = append(out, key)
	}
	return out
}

// keyExpr is what a key is of, and whether that is more than a column: one
// written in parentheses, ("name"), is the column it is.
func (r *reader) keyExpr(t tokens) (string, bool) {
	wrapped := false
	for len(t) == 1 && t.group(0) {
		t, wrapped = r.inside(t[0]), true
	}
	if len(t) != 1 {
		return t.text(), true
	}
	s := t[0].text
	if s[0] == '\'' || s[0] >= '0' && s[0] <= '9' {
		return s, true
	}
	return r.unquoted(s), wrapped
}

// indexRest reads an index from its keys on. What Index has a field for is a
// setting only of an index Index cannot describe, one with a key written as an
// expression or of a MySQL kind of its own.
func (r *reader) indexRest(o *StatedObject, t tokens, kind string, unique bool) {
	method := ""
	if t.word(0, "USING") {
		method, t = r.unquoted(t.at(1)), t[min(2, len(t)):]
	}
	if !t.group(0) {
		return
	}
	keys := r.indexKeys(t[0])
	t = t[1:]
	if o.Name == "" && o.Of == SettingOfIndex && r.mysql && len(keys) > 0 {
		// The name the server gives it, _2 after one that is taken.
		o.Name = keys[0].expr
		for n := 2; slices.ContainsFunc(r.out.Objects[:len(r.out.Objects)-1], func(b StatedObject) bool { return b.Of == o.Of && b.Name == o.Name }); n++ {
			o.Name = keys[0].expr + "_" + strconv.Itoa(n)
		}
	}
	whole := kind != "" || slices.ContainsFunc(keys, func(k indexKey) bool { return k.isExpr })
	if whole {
		if kind != "" {
			o.set(SettingKind, kind)
		}
		if unique {
			o.set(SettingUnique, settingTrue)
		}
	}
	for i, k := range keys {
		r.indexKey(o, i, k, whole)
	}
	for len(t) > 0 {
		switch {
		case t.word(0, "USING"):
			method, t = r.unquoted(t.at(1)), t[min(2, len(t)):]
		case t.word(0, "INCLUDE") && t.group(1):
			if whole {
				o.set(SettingInclude, r.names(t[1]))
			}
			t = t[2:]
		case t.words(0, "NULLS", "NOT", "DISTINCT"):
			if whole {
				o.set(SettingNullsNotDistinct, settingTrue)
			}
			t = t[3:]
		case t.words(0, "NULLS", "DISTINCT"):
			t = t[2:]
		case t.word(0, "WITH") && t.word(1, "PARSER"):
			o.set(SettingParser, r.unquoted(t.at(2)))
			t = t[min(3, len(t)):]
		case t.word(0, "WITH") && t.group(1):
			r.parameters(o, t[1], SettingStorageParameter, "")
			t = t[2:]
		case t.word(0, "TABLESPACE"):
			o.set(SettingTablespace, r.unquoted(t.at(1)))
			t = t[min(2, len(t)):]
		case t.word(0, "WHERE"):
			if whole {
				o.set(SettingPredicate, r.bare(t[1:]))
			}
			t = nil
		case t.word(0, "VISIBLE"):
			t = t[1:]
		case t.word(0, "INVISIBLE"):
			o.set(SettingInvisible, settingTrue)
			t = t[1:]
		default:
			name, value, rest := r.option(t)
			t = rest
			switch name {
			case "comment":
				o.set(SettingComment, value)
			case "key_block_size":
				o.set(SettingKeyBlockSize, value)
			case "algorithm", "lock":
				// How the index is built, not what it is.
			default:
				o.set(SettingOption+" "+name, value)
			}
		}
	}
	switch {
	case r.mysql && method != "":
		o.set(SettingMethod, strings.ToUpper(method))
	case !r.mysql && whole && method != "" && method != "btree":
		o.set(SettingMethod, method)
	}
}

// indexKey reads key i of an index, whole when Index describes nothing of it.
func (r *reader) indexKey(o *StatedObject, i int, k indexKey, whole bool) {
	if k.prefix != "" {
		o.set(numbered(SettingKeyPrefix, i), k.prefix)
	}
	if whole {
		o.set(numbered(SettingKey, i), k.expr)
	}
	for t := k.rest; len(t) > 0; {
		switch {
		case t.word(0, "COLLATE"):
			sch, name, rest := r.name(t[1:])
			if whole {
				o.set(numbered(SettingKeyCollation, i), qualified(sch, name))
			}
			t = rest
		case t.word(0, string(Ascending)), t.word(0, string(Descending)), t.word(0, "NULLS"):
			dir := Ascending
			if t.word(0, string(Descending)) {
				dir = Descending
			}
			nulls := NullsLast
			if dir == Descending {
				nulls = NullsFirst
			}
			if t = past(past(t, string(Ascending)), string(Descending)); t.word(0, "NULLS") {
				nulls, t = NullsOrder("NULLS "+strings.ToUpper(t.at(1))), t[min(2, len(t)):]
			}
			if whole {
				if v := KeyOrderText(KeyOrder{Direction: dir, Nulls: nulls}); v != "" {
					o.set(numbered(SettingKeyOrder, i), v)
				}
			}
		case t.group(0):
			r.parameters(o, t[0], SettingKeyParameter, " of key "+strconv.Itoa(i+1))
			t = t[1:]
		default:
			_, name, rest := r.name(t)
			if whole {
				o.set(numbered(SettingKeyOpClass, i), name)
			}
			t = rest
		}
	}
}

// KeyOrderText is a key's order as the setting SettingKeyOrder has it: the
// direction when it is descending and the place of NULLs when it is not the
// direction's own, empty for the order of a key that states none.
func KeyOrderText(o KeyOrder) string {
	out := ""
	if o.Direction == Descending {
		out = string(Descending)
	}
	if o.Nulls == NullsFirst && out == "" || o.Nulls == NullsLast && out != "" {
		out = strings.TrimSpace(out + " " + string(o.Nulls))
	}
	return out
}

// option reads an option this package has no case for: NAME = value, NAME
// value, or the one token it is. Names of two words before an = are one.
func (r *reader) option(t tokens) (name, value string, rest tokens) {
	n := 1
	for n < len(t) && n < 3 && t[n].text != "=" {
		n++
	}
	if t.at(n) == "=" && n+1 < len(t) {
		return strings.ToLower(t[:n].text()), r.unquoted(t[n+1].text), t[n+2:]
	}
	if r.mysql && len(t) > 1 {
		return strings.ToLower(t[0].text), r.unquoted(t[1].text), t[2:]
	}
	return strings.ToLower(t[0].text), settingTrue, t[1:]
}

// tableOptions reads what follows a CREATE TABLE's list.
func (r *reader) tableOptions(o *StatedObject, t tokens) {
	for len(t) > 0 {
		switch {
		case t[0].text == "," || t[0].text == ";":
			t = t[1:]
		case t.words(0, "PARTITION", "BY"):
			n := len(t)
			if !r.mysql {
				n = min(4, n)
			}
			o.set(SettingPartitionBy, r.partition(t[2:n]))
			t = t[n:]
		case t.word(0, "USING"):
			o.set(SettingAccessMethod, r.unquoted(t.at(1)))
			t = t[min(2, len(t)):]
		case t.word(0, "WITH") && t.group(1):
			r.parameters(o, t[1], SettingStorageParameter, "")
			t = t[2:]
		case t.word(0, "INHERITS") && t.group(1):
			var parents []string
			for _, p := range r.inside(t[1]).split() {
				sch, name, _ := r.name(p)
				parents = append(parents, qualified(sch, name))
			}
			o.set(SettingInherits, strings.Join(parents, ", "))
			t = t[2:]
		case t.words(0, "ON", "COMMIT"):
			// A temporary table's, which belongs to one session.
			n := 2
			for n < len(t) && (t.word(n, "PRESERVE") || t.word(n, "DELETE") || t.word(n, "DROP") || t.word(n, "ROWS")) {
				n++
			}
			t = t[n:]
		case t.word(0, "TABLESPACE"):
			n := 1
			if t.at(1) == "=" {
				n = 2
			}
			o.set(SettingTablespace, r.unquoted(t.at(n)))
			t = t[min(n+1, len(t)):]
		case t.word(0, "STRICT"):
			o.set(SettingStrict, settingTrue)
			t = t[1:]
		case t.words(0, "WITHOUT", "ROWID"):
			o.set(SettingWithoutRowID, settingTrue)
			t = t[2:]
		default:
			name, value, rest := r.option(past(t, "DEFAULT"))
			if t.words(0, "CHARACTER", "SET") || t.words(1, "CHARACTER", "SET") {
				name = "charset"
				if rest = past(t, "DEFAULT")[2:]; rest.at(0) == "=" {
					rest = rest[1:]
				}
				rest = rest[min(1, len(rest)):]
			}
			t = rest
			switch name {
			case "charset", "collate", "comment", "auto_increment":
				// Table's own fields, and where a counter stands.
			case "engine":
				o.set(SettingEngine, strings.ToUpper(value))
				// InnoDB is what a table that names no engine has.
				o.Settings[len(o.Settings)-1].Default = strings.EqualFold(value, "innodb")
			case "row_format":
				if !strings.EqualFold(value, "default") {
					o.set(SettingRowFormat, strings.ToUpper(value))
				}
			default:
				o.set(SettingOption+" "+name, value)
			}
		}
	}
}

// partition is a table's partitioning: on Postgres the strategy and its
// columns, unquoted, as pg_get_partkeydef's are read; on MySQL as written.
func (r *reader) partition(t tokens) string {
	if r.mysql || len(t) != 2 || !t.group(1) {
		return t.text()
	}
	return strings.ToUpper(t[0].text) + " (" + r.names(t[1]) + ")"
}

// parameters reads the name = value pairs of a WITH ( ) or an operator class.
func (r *reader) parameters(o *StatedObject, t token, name, suffix string) {
	for _, p := range r.inside(t).split() {
		if len(p) == 0 {
			continue
		}
		value := settingTrue
		if i := slices.IndexFunc(p, func(tk token) bool { return tk.text == "=" }); i > 0 {
			p, value = p[:i], p[i+1:].text()
			if len(r.tokens(value)) == 1 {
				value = r.unquoted(value)
			}
		}
		o.set(name+" "+r.parameterName(p)+suffix, value)
	}
}

// parameterName is a parameter's name, toast.fillfactor for one of a table's
// TOAST table, unquoted.
func (r *reader) parameterName(t tokens) string {
	sch, name, _ := r.name(t)
	return qualified(sch, name)
}

// names is a group of names, unquoted.
func (r *reader) names(t token) string {
	var out []string
	for _, n := range r.inside(t).split() {
		if len(n) > 0 {
			out = append(out, r.unquoted(n[0].text))
		}
	}
	return strings.Join(out, ", ")
}

// bare is an expression without the parentheses around the whole of it.
func (r *reader) bare(t tokens) string {
	for len(t) == 1 && t.group(0) {
		t = r.inside(t[0])
	}
	return t.text()
}

// numbered is name of key i, counted from 1.
func numbered(name string, i int) string { return name + " " + strconv.Itoa(i+1) }

// qualified is name with its schema before it when it has one.
func qualified(sch, name string) string {
	if sch == "" {
		return name
	}
	return sch + "." + name
}
