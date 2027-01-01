package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// The SQLite queries. SQLite has no information_schema; each question is a
// pragma table-valued function over one table, so a table is read by name and
// a name it does not have reads nothing. Only main is read: sqlb writes no
// attached database, and the internal sqlite_ tables are never anybody's.
const (
	// sqliteMainSchema is the schema name of SQLite's own database file.
	sqliteMainSchema = "main"
	// sqliteNoEstimate is EstimatedRows on SQLite, which keeps no estimate
	// of a table's rows short of counting them.
	sqliteNoEstimate = -1
	// SQLiteDefaultCollation is the collation a SQLite column has when its
	// definition states none: SQLite has no table or database default, so
	// it is every table's Collation and every such column's.
	SQLiteDefaultCollation = "BINARY"
	// sqliteVirtualColumn and sqliteStoredColumn are pragma_table_xinfo's
	// hidden for the two kinds of generated column.
	sqliteVirtualColumn = 2
	sqliteStoredColumn  = 3
	// sqliteAllTablesQuery is Tables on SQLite.
	sqliteAllTablesQuery = `SELECT schema, name FROM pragma_table_list
		WHERE schema = 'main' AND type = 'table' AND name NOT LIKE 'sqlite_%'
		ORDER BY name`
	// sqliteTableQuery reads strict and wr (WITHOUT ROWID) from
	// pragma_table_list, SQLite 3.37 or later, because both decide whether a
	// primary-key column may hold NULL.
	sqliteTableQuery = `SELECT "strict", wr FROM pragma_table_list
		WHERE schema = 'main' AND type = 'table' AND name NOT LIKE 'sqlite_%' AND name = ?`
	// sqliteColumnsQuery reads the columns in the table's order; pk is the
	// column's position in the primary key, 0 for none. pragma_table_xinfo
	// lists the generated columns pragma_table_info leaves out, hidden 2 for
	// a virtual one and 3 for a stored one; 1 is a virtual table's hidden
	// column, which is not the table's.
	sqliteColumnsQuery = `SELECT name, lower(type), "notnull", pk, dflt_value, hidden FROM pragma_table_xinfo(?) WHERE hidden <> 1 ORDER BY cid`
	// sqlitePKIndexQuery names the index SQLite made for a primary key, if
	// any. A rowid table's key has one unless the key is the rowid itself,
	// which is the one case SQLite enforces NOT NULL without being told; its
	// keys are where a primary key part's own collation is reported.
	sqlitePKIndexQuery = `SELECT name FROM pragma_index_list(?) WHERE origin = 'pk'`
	// sqlitePKQuery reads a table's key columns in key order, for a foreign
	// key that references a table Read was not asked for.
	sqlitePKQuery = `SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`
	// sqliteIndexListQuery skips the primary key's own index, which is the
	// primary key.
	sqliteIndexListQuery = `SELECT name, "unique", partial FROM pragma_index_list(?) WHERE origin <> 'pk' ORDER BY name`
	// sqliteIndexInfoQuery reads the key columns with their direction and
	// the collation each compares under, its column's unless the key states
	// another (measured on 3.50.3: coll is the name as the key or the column
	// wrote it, BINARY for neither); key = 0 rows are the rowid and other
	// auxiliary columns, not keys.
	sqliteIndexInfoQuery = `SELECT name, "desc", coll FROM pragma_index_xinfo(?) WHERE key = 1 ORDER BY seqno`
	// sqliteIndexSQLQuery reads a CREATE INDEX as written, which is the only
	// place SQLite keeps a partial index's predicate and an expression key.
	sqliteIndexSQLQuery   = `SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`
	sqliteForeignKeyQuery = `SELECT id, "table", "from", "to", on_delete, on_update FROM pragma_foreign_key_list(?) ORDER BY id, seq`
	// sqliteTableSQLQuery reads a table's CREATE TABLE as written, the only
	// place SQLite keeps its CHECK constraints and its columns' collations.
	sqliteTableSQLQuery = `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`
)

// readSQLite is Read on SQLite: each named table in main, one at a time.
func readSQLite(ctx context.Context, q Querier, names []string) (Snapshot, error) {
	ts, asked := resolve(names, sqliteMainSchema)
	b := newSnapshotBuilder()
	for _, t := range ts {
		if t.schema != sqliteMainSchema {
			continue
		}
		if err := readSQLiteTable(ctx, q, t.name, b); err != nil {
			return Snapshot{}, err
		}
	}
	// A foreign key written REFERENCES t with no column list names t's
	// primary key, and SQLite reports the referenced column as NULL.
	for _, tbl := range b.tables {
		for i := range tbl.ForeignKeys {
			f := &tbl.ForeignKeys[i]
			if !slices.Contains(f.RefColumns, "") {
				continue
			}
			key, err := sqliteKeyOf(ctx, q, b, f.RefTable[len(sqliteMainSchema)+1:])
			if err != nil {
				return Snapshot{}, err
			}
			f.RefColumns = key
		}
	}
	return b.snapshot(sqliteMainSchema, asked), nil
}

// sqliteKeyOf is a table's primary key: from the snapshot when it read the
// table, from the catalogue otherwise.
func sqliteKeyOf(ctx context.Context, q Querier, b *snapshotBuilder, table string) ([]string, error) {
	if t, ok := b.tables[target{schema: sqliteMainSchema, name: table}]; ok {
		return t.PrimaryKey, nil
	}
	var key []string
	err := eachRow(ctx, q, sqlitePKQuery, []any{table}, func(rows *sql.Rows) error {
		var c string
		if err := rows.Scan(&c); err != nil {
			return err
		}
		key = append(key, c)
		return nil
	})
	return key, err
}

// readSQLiteTable reads one table into b; a table main does not have adds
// nothing.
func readSQLiteTable(ctx context.Context, q Querier, name string, b *snapshotBuilder) error {
	var strict, wr, found bool
	err := eachRow(ctx, q, sqliteTableQuery, []any{name}, func(rows *sql.Rows) error {
		found = true
		return rows.Scan(&strict, &wr)
	})
	if err != nil || !found {
		return err
	}
	var pkIndex string
	if err := eachRow(ctx, q, sqlitePKIndexQuery, []any{name}, func(rows *sql.Rows) error {
		return rows.Scan(&pkIndex)
	}); err != nil {
		return err
	}
	keyEnforced := strict || wr || pkIndex == ""
	var create sql.NullString
	if err := queryOne(ctx, q, sqliteTableSQLQuery, []any{name}, &create); err != nil {
		return err
	}
	collations, generated := sqliteCollations(create.String), sqliteGenerated(create.String)
	t := b.table(sqliteMainSchema, name)
	t.EstimatedRows = sqliteNoEstimate
	t.Settings = statedSettings(render.DialectSQLite, create.String)
	t.Collation = SQLiteDefaultCollation
	type keyed struct {
		pos  int
		name string
	}
	var key []keyed
	err = eachRow(ctx, q, sqliteColumnsQuery, []any{name}, func(rows *sql.Rows) error {
		var c, typ string
		var notnull, pk, hidden int
		var dflt sql.NullString
		if err := rows.Scan(&c, &typ, &notnull, &pk, &dflt, &hidden); err != nil {
			return err
		}
		col := Column{Name: c, Type: typ, Nullable: notnull == 0 && (pk == 0 || !keyEnforced), Collation: SQLiteDefaultCollation}
		if coll, ok := collations[sqliteFold(c)]; ok {
			col.Collation = coll
		}
		if hidden >= sqliteVirtualColumn {
			col.Generated = schema.Generated{Expr: generated[sqliteFold(c)], Stored: hidden == sqliteStoredColumn}
		}
		if dflt.Valid {
			v := dflt.String
			col.Default = &v
		}
		t.Columns = append(t.Columns, col)
		if pk > 0 {
			key = append(key, keyed{pk, c})
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(key, func(i, j int) bool { return key[i].pos < key[j].pos })
	for _, k := range key {
		t.PrimaryKey = append(t.PrimaryKey, k.name)
	}
	if err := readSQLiteIndexes(ctx, q, t, pkIndex); err != nil {
		return err
	}
	t.Checks = sqliteChecks(create.String)
	t.UniqueConstraints = sqliteUniques(create.String)
	for i, u := range t.UniqueConstraints {
		for _, ix := range t.Indexes {
			if strings.HasPrefix(ix.Name, sqliteAutoIndexPrefix) && slices.EqualFunc(ix.Columns, u.Columns, func(a, b string) bool { return sqliteFold(a) == sqliteFold(b) }) {
				t.UniqueConstraints[i].Index, t.UniqueConstraints[i].Columns = ix.Name, slices.Clone(ix.Columns)
				break
			}
		}
	}
	if err := readSQLiteForeignKeys(ctx, q, t); err != nil {
		return err
	}
	if names := sqliteForeignKeyNames(create.String); len(names) == len(t.ForeignKeys) {
		// The pragma lists the keys from the last written to the first.
		for i := range t.ForeignKeys {
			t.ForeignKeys[i].Name = names[len(names)-1-i]
		}
	}
	return nil
}

// sqliteChecks is every CHECK constraint of a CREATE TABLE as SQLite stores
// its text, table constraints and column constraints alike, in the order
// written: the name a CONSTRAINT before it gives, unquoted, or empty for an
// unnamed one, and the predicate between its parentheses, exactly as written,
// which for a table sqlb created is the text Describe gives. Only the
// statement's own element list is read, so a quoted name or a string holding
// the word CHECK, or a parenthesis inside a default or a predicate, is never
// taken for one.
func sqliteChecks(create string) []schema.Check {
	toks := sqliteBody(create)
	var out []schema.Check
	for i, tk := range toks {
		if !strings.EqualFold(tk, "CHECK") || i+1 >= len(toks) || !strings.HasPrefix(toks[i+1], "(") {
			continue
		}
		name := ""
		if i >= 2 && strings.EqualFold(toks[i-2], "CONSTRAINT") {
			name = sqliteUnquote(toks[i-1])
		}
		p := toks[i+1]
		out = append(out, schema.Check{Name: name, Expr: strings.TrimSpace(p[1 : len(p)-1])})
	}
	return out
}

// sqliteAutoIndexPrefix starts the name of an index SQLite made for a key of
// a CREATE TABLE.
const sqliteAutoIndexPrefix = "sqlite_autoindex_"

// sqliteUniques is every UNIQUE constraint of a CREATE TABLE as SQLite stores
// its text, a table's and a column's alike, in the order written: the name a
// CONSTRAINT before it gives, its columns, for a column's the column alone,
// and its ON CONFLICT action. A key part's COLLATE and direction are its
// index's to say. As with the checks, only bare words of the statement's own
// list are read, never a name, a string or a group.
func sqliteUniques(create string) []UniqueConstraint {
	toks := sqliteBody(create)
	var out []UniqueConstraint
	column := ""
	for i, tk := range toks {
		if i == 0 || toks[i-1] == "," {
			column = ""
			if !sqliteTableConstraint(tk) {
				column = sqliteUnquote(tk)
				continue
			}
		}
		if !strings.EqualFold(tk, "UNIQUE") {
			continue
		}
		u := UniqueConstraint{Columns: []string{column}}
		if i >= 2 && strings.EqualFold(toks[i-2], "CONSTRAINT") {
			u.Name = sqliteUnquote(toks[i-1])
		}
		after := toks[i+1:]
		if len(after) > 0 && strings.HasPrefix(after[0], "(") {
			u.Columns = nil
			parts := sqliteTokens(after[0][1 : len(after[0])-1])
			for j, p := range parts {
				if j == 0 || parts[j-1] == "," {
					u.Columns = append(u.Columns, sqliteUnquote(p))
				}
			}
			after = after[1:]
		}
		if len(after) >= 3 && strings.EqualFold(after[0], "ON") && strings.EqualFold(after[1], "CONFLICT") {
			u.Conflict = strings.ToUpper(after[2])
		}
		out = append(out, u)
	}
	return out
}

// sqliteForeignKeyNames is the name of every foreign key of a CREATE TABLE as
// SQLite stores its text, a table's and a column's alike, in the order
// written, empty for one given none: the pragma reports no names.
func sqliteForeignKeyNames(create string) []string {
	toks := sqliteBody(create)
	var out []string
	for i, tk := range toks {
		if !strings.EqualFold(tk, "REFERENCES") {
			continue
		}
		head := i
		if i >= 3 && strings.EqualFold(toks[i-3], "FOREIGN") && strings.EqualFold(toks[i-2], "KEY") {
			head = i - 3
		}
		name := ""
		if head >= 2 && strings.EqualFold(toks[head-2], "CONSTRAINT") {
			name = sqliteUnquote(toks[head-1])
		}
		out = append(out, name)
	}
	return out
}

// sqliteColumnDefs calls fn with every column definition of a CREATE TABLE as
// SQLite stores it: the column's name folded as SQLite folds a name
// (sqliteFold), and the definition's tokens, its name first. A definition is
// an element of the statement's list that does not open with a table
// constraint's keyword.
func sqliteColumnDefs(create string, fn func(name string, toks []string)) {
	toks := sqliteBody(create)
	start := 0
	for i := 0; i <= len(toks); i++ {
		if i < len(toks) && toks[i] != "," {
			continue
		}
		el := toks[start:i]
		start = i + 1
		if len(el) > 0 && !sqliteTableConstraint(el[0]) {
			fn(sqliteFold(sqliteUnquote(el[0])), el)
		}
	}
}

// sqliteCollations is the collation every column of a CREATE TABLE states,
// by the column's folded name; a column that states none is absent. SQLite
// keeps a column's collation only in this text (no pragma reports it), which
// ALTER TABLE ... ADD COLUMN and RENAME COLUMN keep current. Its COLLATE is
// the keyword outside every parenthesis, so a COLLATE inside a CHECK, a
// DEFAULT or a generated expression is never read as the column's. When a
// definition states two, the last is the one SQLite applies, measured. The
// name is the one written, unquoted, with SQLite's built-in collations
// spelled as sqlite.ColumnCollate describes them, BINARY, NOCASE and RTRIM,
// since SQLite reads a collation's name without case.
func sqliteCollations(create string) map[string]string {
	out := map[string]string{}
	sqliteColumnDefs(create, func(name string, def []string) {
		for j := 1; j+1 < len(def); j++ {
			if strings.EqualFold(def[j], "COLLATE") {
				out[name] = sqliteCollationName(sqliteUnquote(def[j+1]))
			}
		}
	})
	return out
}

// sqliteGenerated is the expression of every generated column of a CREATE
// TABLE, by the column's folded name, as written between the parentheses
// after its AS; pragma_table_xinfo says a column is generated and not from
// what.
func sqliteGenerated(create string) map[string]string {
	out := map[string]string{}
	sqliteColumnDefs(create, func(name string, def []string) {
		for j := 1; j+1 < len(def); j++ {
			if e := def[j+1]; strings.EqualFold(def[j], "AS") && strings.HasPrefix(e, "(") {
				out[name] = strings.TrimSpace(e[1 : len(e)-1])
			}
		}
	})
	return out
}

// sqliteTableConstraint reports whether an element of a CREATE TABLE's list
// whose first token is first is a table constraint rather than a column
// definition: it opens with one of the keywords a table constraint opens
// with, unquoted, since a quoted one is a column's name.
func sqliteTableConstraint(first string) bool {
	for _, kw := range []string{"CONSTRAINT", "PRIMARY", "UNIQUE", "CHECK", "FOREIGN"} {
		if strings.EqualFold(first, kw) {
			return true
		}
	}
	return false
}

// sqliteCollationName is a collation's name as written, with SQLite's
// built-in collations upper-cased.
func sqliteCollationName(name string) string {
	switch upper := strings.ToUpper(name); upper {
	case "BINARY", "NOCASE", "RTRIM":
		return upper
	}
	return name
}

// sqliteFold is a name folded the way SQLite compares names: ASCII letters
// without case, every other character as it is.
func sqliteFold(name string) string {
	b := []byte(name)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// sqliteBody is the tokens (sqliteTokens) between the outer parentheses of a
// CREATE TABLE as SQLite stores it, its element list; nil when it has none.
func sqliteBody(create string) []string {
	open := -1
	for i := 0; i < len(create) && open < 0; i++ {
		switch create[i] {
		case '\'', '"', '`':
			i = closingQuote(create, i)
		case '[':
			if j := strings.IndexByte(create[i:], ']'); j >= 0 {
				i += j
			}
		case '(':
			open = i
		}
	}
	if open < 0 {
		return nil
	}
	end := closingParen(create, open)
	if end < 0 {
		return nil
	}
	return sqliteTokens(create[open+1 : end])
}

// sqliteTokens splits the text between a CREATE TABLE's parentheses into the
// tokens CHECK is found among: a word, a quoted name or string, a
// parenthesised group with everything inside it, or one other character,
// spaces and comments dropped.
func sqliteTokens(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
				i += j
			} else {
				i = len(s)
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			if j := strings.Index(s[i+2:], "*/"); j >= 0 {
				i += j + 3
			} else {
				i = len(s)
			}
		case c == '\'' || c == '"' || c == '`':
			j := closingQuote(s, i)
			out = append(out, s[i:j+1])
			i = j
		case c == '[':
			j := strings.IndexByte(s[i:], ']')
			if j < 0 {
				j = len(s) - 1 - i
			}
			out = append(out, s[i:i+j+1])
			i += j
		case c == '(':
			j := closingParen(s, i)
			if j < 0 {
				j = len(s) - 1
			}
			out = append(out, s[i:j+1])
			i = j
		case c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9':
			j := i
			for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			out = append(out, s[i:j])
			i = j - 1
		default:
			out = append(out, s[i:i+1])
		}
	}
	return out
}

// sqliteUnquote is a name as SQLite reads it: the text inside its quotes,
// with a doubled quote read as one, or the bare word.
func sqliteUnquote(tok string) string {
	if len(tok) < 2 {
		return tok
	}
	switch q := tok[0]; q {
	case '"', '`', '\'':
		return strings.ReplaceAll(tok[1:len(tok)-1], string(q)+string(q), string(q))
	case '[':
		return tok[1 : len(tok)-1]
	}
	return tok
}

// sqliteIndexKeys is one index's keys as pragma_index_xinfo reports them:
// each key column, its order, and the collation it states of its own (see
// Table), and whether a key is an expression.
type sqliteIndexKeys struct {
	cols       []string
	orders     []schema.KeyOrder
	collations []string
	expr       bool
}

// readSQLiteIndexKeys reads the keys of the index named index on t, whose
// columns are already read: a key's collation is its own when it is not its
// column's, compared without case as SQLite compares a collation's name.
func readSQLiteIndexKeys(ctx context.Context, q Querier, t *Table, index string) (sqliteIndexKeys, error) {
	var k sqliteIndexKeys
	var colls []string
	err := eachRow(ctx, q, sqliteIndexInfoQuery, []any{index}, func(rows *sql.Rows) error {
		var c, coll sql.NullString
		var desc bool
		if err := rows.Scan(&c, &desc, &coll); err != nil {
			return err
		}
		if !c.Valid {
			k.expr = true
		}
		k.cols = append(k.cols, c.String)
		o := schema.KeyOrder{Direction: schema.Ascending}
		if desc {
			o.Direction = schema.Descending
		}
		k.orders = append(k.orders, o)
		own := ""
		if i := slices.IndexFunc(t.Columns, func(lc Column) bool { return sqliteFold(lc.Name) == sqliteFold(c.String) }); c.Valid && i >= 0 && coll.Valid &&
			!strings.EqualFold(coll.String, t.Columns[i].Collation) {
			own = sqliteCollationName(coll.String)
		}
		colls = append(colls, own)
		return nil
	})
	if slices.ContainsFunc(colls, func(c string) bool { return c != "" }) {
		k.collations = colls
	}
	return k, err
}

// readSQLiteIndexes reads t's indexes, and the key collations of its primary
// key's index, pkIndex, empty for a rowid key, which has none.
func readSQLiteIndexes(ctx context.Context, q Querier, t *Table, pkIndex string) error {
	if pkIndex != "" {
		k, err := readSQLiteIndexKeys(ctx, q, t, pkIndex)
		if err != nil {
			return err
		}
		t.PrimaryKeyCollations = k.collations
	}
	type listed struct {
		name            string
		unique, partial bool
	}
	var idxs []listed
	if err := eachRow(ctx, q, sqliteIndexListQuery, []any{t.Name}, func(rows *sql.Rows) error {
		var l listed
		if err := rows.Scan(&l.name, &l.unique, &l.partial); err != nil {
			return err
		}
		idxs = append(idxs, l)
		return nil
	}); err != nil {
		return err
	}
	for _, l := range idxs {
		k, err := readSQLiteIndexKeys(ctx, q, t, l.name)
		if err != nil {
			return err
		}
		if k.expr {
			var create sql.NullString
			if err := queryOne(ctx, q, sqliteIndexSQLQuery, []any{l.name}, &create); err != nil {
				return err
			}
			t.EngineIndexes = append(t.EngineIndexes, schema.EngineIndexRef{Name: l.name})
			t.Settings = append(t.Settings, statedSettings(render.DialectSQLite, create.String)...)
			continue
		}
		ix := schema.Index{Name: l.name, Columns: k.cols, Unique: l.unique, Orders: k.orders, Collations: k.collations}
		if l.partial {
			var create sql.NullString
			if err := queryOne(ctx, q, sqliteIndexSQLQuery, []any{l.name}, &create); err != nil {
				return err
			}
			where, err := sqliteIndexPredicate(create.String)
			if err != nil {
				return fmt.Errorf("%w: %s", err, l.name)
			}
			ix.Where = where
		}
		t.Indexes = append(t.Indexes, ix)
	}
	return nil
}

func readSQLiteForeignKeys(ctx context.Context, q Querier, t *Table) error {
	byID := map[int]*schema.ForeignKey{}
	var ids []int
	if err := eachRow(ctx, q, sqliteForeignKeyQuery, []any{t.Name}, func(rows *sql.Rows) error {
		var id int
		var ref, from, del, upd string
		var to sql.NullString
		if err := rows.Scan(&id, &ref, &from, &to, &del, &upd); err != nil {
			return err
		}
		f, ok := byID[id]
		if !ok {
			f = &schema.ForeignKey{RefTable: Key(sqliteMainSchema, ref), OnDelete: schema.Action(del), OnUpdate: schema.Action(upd)}
			byID[id] = f
			ids = append(ids, id)
		}
		f.Columns = append(f.Columns, from)
		f.RefColumns = append(f.RefColumns, to.String)
		return nil
	}); err != nil {
		return err
	}
	sort.Ints(ids)
	for _, id := range ids {
		t.ForeignKeys = append(t.ForeignKeys, *byID[id])
	}
	return nil
}
