package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// A release may be refused for the rows the database holds: two share a new
// unique key, one is NULL in a column made NOT NULL, one breaks a new check.
// Each change is a transaction of its own, so a check asked only inside its
// change refuses a run that made every change before it, and the release from
// before, which goes on beside the refused one, reads what they left: a
// generated column computed anew, a column under another name, rows another
// owner's statement rewrote. So a run asks first. Before its first change it
// asks every check of the rows of every change of every owner, and a check
// that refuses ends it with nothing made. The check inside the change stays,
// since rows are written in between.
//
// A check is asked of the rows as the run will have left them when it comes to
// the change: where changes before it rename the table or a column, add a
// column with its default, change a generated column's expression or convert a
// column, the check reads a subquery that gives those values (aheadTable).
// What a run refuses without reading a row is asked with them
// (ahead_plan.go). What no query gives beforehand is asked in its change alone:
//
//   - a check of rows a hand-written migration, a statement or a step that runs
//     before it may write, since such code may be what mends them (writes). It
//     is asked as soon as that code ran;
//   - a check over a column whose collation the run changes, or that a sequence
//     or an identity fills, and on MySQL one whose type it converts;
//   - a check the database cannot answer yet, such as one naming an enum's label
//     or a function the run makes: an error that is no refusal is not one here.
//
// Nothing is locked while the run asks: each check is a read of its own, which
// on Postgres ends with its transaction and waits no longer than
// Config.LockTimeout for a lock. The checks of the run's first change are not
// asked twice, as nothing is made before them; so a plan of one change reads no
// table twice. A run with nothing to change asks nothing.

// rowCheckKinds says of each kind of data check whether it reads the table's
// rows, and so is asked before the run's first change of the rows as they will
// be. The others read the catalogue, and are asked while nothing before them in
// the run changes what they read.
var rowCheckKinds = map[CheckKind]bool{
	CheckDuplicates:          true,
	CheckOrphans:             true,
	CheckViolations:          true,
	CheckNulls:               true,
	CheckConvertsPostgres:    true,
	CheckConvertsMySQL:       true,
	CheckConvertsSQLite:      true,
	CheckCollationDuplicates: true,
	CheckCollationOrphans:    true,
	CheckNotReferenced:       false,
	CheckCollation:           false,
	CheckUnmodelled:          false,
	CheckCollationChange:     false,
}

// checkRefusals are the errors a check refuses a change with.
var checkRefusals = []error{ErrDuplicateKeys, ErrOrphanRows, ErrCheckViolated, ErrColumnHoldsNull, ErrValueDoesNotConvert, ErrColumnDrifted, ErrDropReferenced, ErrUnknownDataCheck}

// askedAhead is what a run asked before its changes.
type askedAhead struct {
	// due is true until the run asked, and again once code ran that a check
	// waited for.
	due bool
	// waiting is true when a check waits for such code.
	waiting bool
	// watch is what each refusal that reads no row is about that a change of
	// the run may still take away, and through what code writes others through.
	watch   []watched
	through []string
	// done is every check asked, by its text, so none is asked twice before
	// the changes.
	done map[string]bool
}

// makes reports whether c changes the database rather than the ledger alone.
func (c change) makes() bool { return c.kind != RowState && !c.recordOnly() }

// runsCode reports whether c runs what its author wrote.
func (c change) runsCode() bool {
	return c.kind == RowMigration || c.kind == RowStatement || c.kind == RowStep
}

// asking is one pass over the changes a run has still to make, in the order it
// makes them.
type asking struct {
	s      *session
	tables aheadTables
	// before is the code that runs before the change the pass is at, and
	// passed every change that does.
	before []writes
	passed []change
	// through are the names code can write other tables through (writtenThrough),
	// nil until code runs before a check, and cascades the tables whose rows
	// take rows of others with them.
	through, cascades []string
	// first is true while nothing runs before that change.
	first bool
}

// newAsking starts a pass and counts the run as having asked.
func newAsking(s *session) *asking {
	s.ahead.due, s.ahead.waiting, s.ahead.watch = false, false, nil
	if s.ahead.done == nil {
		s.ahead.done = map[string]bool{}
	}
	return &asking{s: s, tables: aheadTables{d: s.cfg.Dialect, byName: map[string]*aheadTable{}}, first: true}
}

// passes notes a change that runs before the ones to come.
func (a *asking) passes(c change) {
	a.first = false
	if !c.makes() {
		return
	}
	a.passed = append(a.passed, c)
	if c.runsCode() {
		a.before = append(a.before, writesOf(c))
	}
}

// ask asks the checks of the rows c holds, and then counts c as made.
func (a *asking) ask(ctx context.Context, c change) error {
	defer a.passes(c)
	if !c.makes() {
		return nil
	}
	for _, k := range c.check {
		if ofRows, known := rowCheckKinds[k.Kind]; known && !ofRows {
			if err := a.askCatalogue(ctx, c, k); err != nil {
				return err
			}
			continue
		}
		key := fmt.Sprintf("%#v", k)
		if a.s.ahead.done[key] {
			continue
		}
		if waits, err := a.waits(ctx, k); err != nil {
			return err
		} else if waits {
			a.s.ahead.waiting = true
			continue
		}
		rows, ok := a.tables.rows(k)
		if !ok {
			continue
		}
		a.s.ahead.done[key] = true
		if a.first {
			continue // asked in the change, before which nothing is made
		}
		if err := a.s.askAhead(ctx, k, rows); err != nil {
			return refusedAhead(c, err)
		}
	}
	return nil
}

// refusedAhead is err, what a check of c refuses it with before the run's first
// change.
func refusedAhead(c change, err error) error {
	return fmt.Errorf("migrate: %s: %s: refused before the run's first change, so nothing it would do from here on is made: %w", c.owner, c.path, err)
}

// waits reports whether code that runs before the check k may write the rows k
// reads.
func (a *asking) waits(ctx context.Context, k DataCheck) (bool, error) {
	if len(a.before) == 0 {
		return false, nil
	}
	if err := a.readThrough(ctx); err != nil {
		return false, err
	}
	tables, known := a.tables.reached(k)
	made := false
	for _, w := range a.before {
		made = made || w.makes
		if w.mayWrite(tables) || w.mayWrite(a.through) || w.dml && made || !known && w.mayWrite(a.cascades) {
			return true, nil
		}
	}
	return false, nil
}

// readThrough reads the names code can write other tables through, once.
func (a *asking) readThrough(ctx context.Context) error {
	if a.through != nil {
		return nil
	}
	through, cascades := writtenThrough(a.s.cfg.Dialect)
	var err error
	if a.cascades, err = readNames(ctx, a.s.conn, cascades); err == nil {
		a.through, err = readNames(ctx, a.s.conn, through)
	}
	if err != nil {
		return fmt.Errorf("migrate: reading what a statement can write other tables through: %w", err)
	}
	return nil
}

// writtenThrough reads the bare name of everything of d's database through which
// a statement can write a table it does not name: a table with a trigger, a rule
// or partitions, a view, a function that is not declared to write nothing. And
// cascades reads the tables a foreign key with an action references.
func writtenThrough(d render.Dialect) (through, cascades string) {
	through = "SELECT tbl_name FROM sqlite_master WHERE type = 'trigger' UNION SELECT name FROM sqlite_master WHERE type = 'view'"
	cascades = `SELECT f."table" FROM sqlite_master AS m, pragma_foreign_key_list(m.name) AS f
WHERE m.type = 'table' AND (f.on_delete NOT IN ('NO ACTION', 'RESTRICT') OR f.on_update NOT IN ('NO ACTION', 'RESTRICT'))`
	switch render.DialectName(d) {
	case render.DialectPostgres:
		through = `SELECT c.relname FROM pg_catalog.pg_trigger t JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid WHERE NOT t.tgisinternal
UNION SELECT c.relname FROM pg_catalog.pg_rewrite r JOIN pg_catalog.pg_class c ON c.oid = r.ev_class JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
UNION SELECT c.relname FROM pg_catalog.pg_inherits i JOIN pg_catalog.pg_class c ON c.oid = i.inhparent
UNION SELECT p.proname FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace WHERE p.provolatile = 'v' AND n.nspname NOT IN ('pg_catalog', 'information_schema')`
		cascades = "SELECT c.relname FROM pg_catalog.pg_constraint k JOIN pg_catalog.pg_class c ON c.oid = k.confrelid WHERE k.contype = 'f' AND (k.confdeltype IN ('c', 'n', 'd') OR k.confupdtype IN ('c', 'n', 'd'))"
	case render.DialectMySQL:
		through = `SELECT event_object_table FROM information_schema.triggers WHERE event_object_schema NOT IN ('mysql', 'sys', 'performance_schema', 'information_schema')
UNION SELECT table_name FROM information_schema.views WHERE table_schema NOT IN ('mysql', 'sys', 'performance_schema', 'information_schema')
UNION SELECT routine_name FROM information_schema.routines WHERE routine_schema NOT IN ('mysql', 'sys', 'performance_schema', 'information_schema')`
		cascades = "SELECT referenced_table_name FROM information_schema.referential_constraints WHERE delete_rule NOT IN ('NO ACTION', 'RESTRICT') OR update_rule NOT IN ('NO ACTION', 'RESTRICT')"
	}
	return through, cascades
}

// readNames is every name query reads, never nil.
func readNames(ctx context.Context, q execQuerier, query string) ([]string, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// askAhead runs k over rows, and returns its error when it refuses the rows or
// ctx ended. Another error leaves the question to the change: what the check
// names may not be there yet. The read has a transaction of its own, rolled
// back: on Postgres for the change's lock_timeout and so that it writes nothing,
// and on MySQL for READ COMMITTED, without which the conversion's INSERT ...
// SELECT locks the rows it reads.
func (s *session) askAhead(ctx context.Context, k DataCheck, rows checkRows) error {
	err := func() error {
		opts := &sql.TxOptions{}
		switch render.DialectName(s.cfg.Dialect) {
		case render.DialectPostgres:
			opts.ReadOnly = true
		case render.DialectMySQL:
			opts.Isolation = sql.LevelReadCommitted
		default:
			return k.runOver(ctx, s.cfg.Dialect, s.conn, rows)
		}
		tx, err := s.conn.BeginTx(ctx, opts)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if opts.ReadOnly {
			if err := s.runner.setLockTimeout(ctx, tx, true); err != nil {
				return err
			}
		}
		return k.runOver(ctx, s.cfg.Dialect, tx, rows)
	}()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if slices.ContainsFunc(checkRefusals, func(r error) bool { return errors.Is(err, r) }) {
		return err
	}
	return nil
}

// writes is what code a run has still to run may write: its text, or anything.
type writes struct {
	text string
	any  bool
	// rows is true when it writes rows and makes, changes and drops nothing, dml
	// when a statement of it writes rows, and makes when it makes something a
	// later statement may write other tables through.
	rows, dml, makes bool
}

// madeThrough are the words of a statement that makes what writtenThrough reads.
var madeThrough = []string{"trigger", "rule", "view", "function", "procedure", "partition", "inherits"}

// writesRows are the words of namesItsTables a statement that writes rows alone
// begins with.
var writesRows = []string{"INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE"}

// namesItsTables are the words a statement begins with that names the tables it
// writes. One that begins otherwise, a SELECT of a function, a CALL, a DO, may
// write any.
var namesItsTables = []string{"INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE", "TRUNCATE", "CREATE", "ALTER", "DROP", "RENAME", "COMMENT", "GRANT", "REVOKE", "ANALYZE"}

// writesOf is what c, an author's code, may write.
func writesOf(c change) writes {
	if c.step != nil || c.kind == RowStep {
		return writes{any: true}
	}
	return writesOfScript(c.script)
}

// writesOfScript is what script may write.
func writesOfScript(script ddl.Script) writes {
	w := writes{text: strings.Join(script.SQL(), ";\n")}
	w.rows = true
	w.makes = slices.ContainsFunc(madeThrough, func(word string) bool { return holdsWord(w.text, word) })
	for st := range strings.SplitSeq(w.text, ";") {
		words := strings.Fields(st)
		if len(words) == 0 {
			continue
		}
		first := strings.ToUpper(words[0])
		w.any = w.any || !slices.Contains(namesItsTables, first)
		writes := slices.Contains(writesRows, first)
		w.rows, w.dml = w.rows && writes, w.dml || writes
	}
	return w
}

// mayWrite reports whether the code may write the rows of one of tables, by
// their bare names.
func (w writes) mayWrite(tables []string) bool {
	return w.any || slices.ContainsFunc(tables, func(t string) bool { return holdsWord(w.text, t) })
}

// holdsWord reports whether text has word as a whole word, in any case and
// anywhere, a string and a comment included: a table named in vain makes a
// check wait, and one missed would refuse a run its own code puts right.
func holdsWord(text, word string) bool {
	text, word = strings.ToLower(text), strings.ToLower(word)
	inWord := func(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	for at := 0; word != ""; at++ {
		i := strings.Index(text[at:], word)
		if i < 0 {
			return false
		}
		at += i
		before, _ := utf8.DecodeLastRuneInString(text[:at])
		after, _ := utf8.DecodeRuneInString(text[at+len(word):])
		if !inWord(before) && !inWord(after) {
			return true
		}
	}
	return false
}

// aheadTables are the tables of a run as its changes will leave them, by every
// name a check's SQL has for one, collected owner by owner.
type aheadTables struct {
	d      render.Dialect
	byName map[string]*aheadTable
}

// aheadTable is one table the database has, or none yet.
type aheadTable struct {
	// there is false for a table no change made yet, which holds no rows.
	there bool
	// is is the table's name in SQL now, and alias its bare name to come; moved
	// is true when the two are not one table's name.
	is, alias string
	moved     bool
	// bare are the names it has and had, bare, and refs the tables its foreign
	// keys reference, by their names in SQL.
	bare, refs []string
	columns    []*aheadColumn
}

// aheadColumn is a column of an aheadTable under its name to come.
type aheadColumn struct {
	name string
	// expr is its value from the columns there now, and converted the same as
	// the run's conversion leaves it, empty for none.
	expr, converted string
	// generated is the new expression of a column computed from the others.
	generated string
	// unknown is true when no query gives its values beforehand.
	unknown bool
	// same is true for a column as the table has it.
	same bool
}

// column is the column of t named name, nil for none.
func (t *aheadTable) column(name string) *aheadColumn {
	for _, c := range t.columns {
		if c.name == name {
			return c
		}
	}
	return nil
}

// plan adds what p, the next owner's plan, leaves of its tables.
func (a *aheadTables) plan(p ownerPlan) {
	for _, t := range slices.Concat(p.o.tables, p.o.extends) {
		a.table(p, t)
	}
	for _, c := range p.changes {
		for _, k := range c.check {
			a.changes(k)
		}
	}
}

// names are the names a check's SQL may have for the table sch.name.
func (a *aheadTables) names(sch, name, defaultSchema string) []string {
	out := []string{tableRef(schema.Table{Schema: sch, Name: name}).Qualified(a.d)}
	switch sch {
	case "":
		out = append(out, tableRef(schema.Table{Schema: defaultSchema, Name: name}).Qualified(a.d))
	case defaultSchema:
		out = append(out, tableRef(schema.Table{Name: name}).Qualified(a.d))
	}
	return out
}

// table adds t as p leaves it.
func (a *aheadTables) table(p ownerPlan, t ownedTable) {
	tp := tablePath(t.desc)
	was := p.renamedFrom
	names := a.names(t.desc.Schema, t.desc.Name, p.live.DefaultSchema)
	at := a.byName[names[0]]
	if at == nil {
		at = &aheadTable{alias: t.desc.Name, bare: []string{t.desc.Name}}
		now := t.desc.Name
		if old := was[tp]; old != "" {
			now, at.moved = old, true
			at.bare = append(at.bare, old)
		}
		at.is = tableRef(schema.Table{Schema: t.desc.Schema, Name: now}).Qualified(a.d)
		if lt, ok := p.live.Tables[catalog.Key(t.desc.Schema, now)]; ok {
			at.there = true
			for _, c := range lt.Columns {
				at.columns = append(at.columns, &aheadColumn{name: c.Name, expr: a.d.QuoteIdent(c.Name), same: true})
			}
			for _, fk := range slices.Concat(lt.ForeignKeys, t.desc.ForeignKeys) {
				at.refs = append(at.refs, tableRef(keyTable(fk.RefTable)).Qualified(a.d))
			}
		}
		for _, n := range names {
			a.byName[n] = at
		}
	}
	if !at.there {
		return
	}
	for _, c := range t.desc.Columns {
		if old := was[tp+" column "+quote(c.Name)]; old != "" {
			if col := at.column(old); col != nil {
				col.name, col.same = c.Name, false
			}
		}
	}
	lt := p.live.Tables[catalog.Key(t.desc.Schema, t.desc.Name)]
	for _, c := range t.desc.Columns {
		col := at.column(c.Name)
		if col == nil {
			col = &aheadColumn{name: c.Name, expr: a.filled(c), generated: a.typed(c, c.Generated.Expr)}
			col.unknown = c.Identity != schema.IdentityNone
			at.columns = append(at.columns, col)
			continue
		}
		i := slices.IndexFunc(lt.Columns, func(l catalog.Column) bool { return l.Name == c.Name })
		if c.Generated.Expr != "" && (i < 0 || !sameGeneratedText(c.Generated.Expr, lt.Columns[i].Generated.Expr)) {
			col.generated, col.same = a.typed(c, c.Generated.Expr), false
		}
	}
}

// filled is what an added column c holds in the rows there are.
func (a *aheadTables) filled(c schema.Column) string {
	if catalog.HasDefault(c.Default) {
		return a.typed(c, c.Default)
	}
	return a.typed(c, "NULL")
}

// typed is expr as a value of column c's type, empty for none. Postgres has no
// type for a bare literal in a subquery; the other engines compare it as the
// literal it is.
func (a *aheadTables) typed(c schema.Column, expr string) string {
	switch {
	case expr == "":
		return ""
	case render.DialectName(a.d) == render.DialectPostgres:
		return "CAST((" + expr + ") AS " + declaredType(render.DialectPostgres, c) + ")"
	}
	return "(" + expr + ")"
}

// changes notes the conversion or the collation change the check k comes with.
func (a *aheadTables) changes(k DataCheck) {
	t := a.byName[k.Table]
	switch k.Kind {
	case CheckCollationChange:
		t = a.byName[tableRef(keyTable(k.Table)).Qualified(a.d)]
	case CheckConvertsPostgres, CheckConvertsMySQL, CheckConvertsSQLite:
	default:
		return
	}
	if t == nil {
		return
	}
	for _, c := range t.columns {
		if k.Column != c.name && k.Column != a.d.QuoteIdent(c.name) {
			continue
		}
		switch k.Kind {
		case CheckConvertsPostgres:
			c.converted = "CAST(CAST(" + c.expr + " AS text) AS " + k.Spelling + ")"
		case CheckConvertsSQLite:
			c.converted = "CAST(" + c.expr + " AS " + k.Affinity + ")"
		default:
			c.unknown = true
		}
	}
}

// reached are the bare names of the tables whose rows decide k: the checked
// one, the one a foreign key references, and every one those reference, since a
// delete there may take rows here with it. It is false when one of those is a
// table no owner of the run declares, or a file's, whose own keys are not read.
func (a *aheadTables) reached(k DataCheck) ([]string, bool) {
	todo := []string{k.Table}
	if a.byName[k.Table] == nil {
		todo[0] = tableRef(keyTable(k.Table)).Qualified(a.d)
	}
	if k.RefTable != "" {
		todo = append(todo, tableRef(keyTable(k.RefTable)).Qualified(a.d))
	}
	var out []string
	seen, known := map[string]bool{}, true
	for len(todo) > 0 {
		n := todo[0]
		todo = todo[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		if t := a.byName[n]; t != nil {
			out, todo = append(out, t.bare...), append(todo, t.refs...)
			continue
		}
		known = false
		for _, name := range sqliteNames(n) {
			out = append(out, name.text)
		}
	}
	return out, known
}

// rows is where k, a check of the rows, reads them before any change is made;
// false when nothing gives them yet.
func (a *aheadTables) rows(k DataCheck) (checkRows, bool) {
	out := checkRows{table: k.Table, ahead: true}
	if k.Kind == CheckCollationDuplicates || k.Kind == CheckCollationOrphans {
		// Read by the tables' own names, with the collation the run gives.
		return out, a.asItIs(a.byName[tableRef(keyTable(k.Table)).Qualified(a.d)], k) &&
			(k.RefTable == "" || a.asItIs(a.byName[tableRef(keyTable(k.RefTable)).Qualified(a.d)], DataCheck{Columns: k.RefColumns, Key: k.Key}))
	}
	if t := a.byName[k.Table]; t != nil {
		from, ok := a.from(t, k, k.Kind != CheckOrphans)
		if !ok {
			return out, false
		}
		out.table = from
	}
	if k.Kind == CheckOrphans {
		if t := a.byName[tableRef(keyTable(k.RefTable)).Qualified(a.d)]; t != nil {
			from, ok := a.from(t, DataCheck{Columns: k.RefColumns, Key: k.RefColumns}, false)
			if !ok {
				return out, false
			}
			out.ref = from
		}
	}
	return out, true
}

// asItIs reports whether k reads t as it is now, but for the column k itself
// is about.
func (a *aheadTables) asItIs(t *aheadTable, k DataCheck) bool {
	return t == nil || t.there && !t.moved && !slices.ContainsFunc(t.columns, func(c *aheadColumn) bool {
		return c.name != k.Column && !slices.Contains(k.Key, c.name) && readsColumn(a.d, k, c.name) && (!c.same || c.unknown || c.converted != "")
	})
}

// readsColumn reports whether k names column, in its lists or in its text.
func readsColumn(d render.Dialect, k DataCheck, column string) bool {
	return slices.Contains(k.Columns, column) || slices.Contains(k.Key, column) || k.Column == column || k.Column == d.QuoteIdent(column) ||
		slices.ContainsFunc(append(slices.Clone(k.Exprs), k.Where, k.Expr), func(text string) bool { return checkNames(text, column) })
}

// from is t for k's FROM, with an alias when named: the table itself where its
// name and what k reads are as they are now, else a subquery that gives them;
// false when k reads a column no query gives.
func (a *aheadTables) from(t *aheadTable, k DataCheck, named bool) (string, bool) {
	if !t.there {
		return "", false
	}
	converts := k.Kind == CheckConvertsPostgres || k.Kind == CheckConvertsMySQL || k.Kind == CheckConvertsSQLite
	as := !t.moved
	for _, c := range t.columns {
		if !readsColumn(a.d, k, c.name) {
			continue
		}
		if c.unknown && !converts {
			return "", false
		}
		as = as && c.same && (c.converted == "" || converts)
	}
	if as {
		return t.is, true
	}
	var inner, outer []string
	computed := false
	for _, c := range t.columns {
		name := a.d.QuoteIdent(c.name)
		if c.generated != "" {
			// Computed from the columns beside it, one computed anew too
			// being none of those.
			if readsColumn(a.d, k, c.name) && slices.ContainsFunc(t.columns, func(o *aheadColumn) bool {
				return o != c && (o.generated != "" || o.unknown) && checkNames(c.generated, o.name)
			}) {
				return "", false
			}
			if readsColumn(a.d, k, c.name) {
				outer, computed = append(outer, c.generated+" AS "+name), true
			}
			continue
		}
		if c.unknown && !converts {
			continue
		}
		expr := c.expr
		if c.converted != "" && !converts && a.needs(t, k, c.name) {
			expr = c.converted
		}
		inner, outer = append(inner, expr+" AS "+name), append(outer, name)
	}
	if id := physicalRowID(a.d); len(k.Key) == 0 && (k.Kind == CheckNulls || k.Kind == CheckViolations) && render.DialectName(a.d) != render.DialectMySQL {
		inner, outer = append(inner, id), append(outer, id)
	}
	alias := " AS " + a.d.QuoteIdent(t.alias)
	query := "(SELECT " + strings.Join(inner, ", ") + " FROM " + t.is + ")"
	if computed {
		query = "(SELECT " + strings.Join(outer, ", ") + " FROM " + query + alias + ")"
	}
	if named {
		query += alias
	}
	return query, true
}

// needs reports whether k reads column of t, itself or by a generated column it
// reads.
func (a *aheadTables) needs(t *aheadTable, k DataCheck, column string) bool {
	return readsColumn(a.d, k, column) || slices.ContainsFunc(t.columns, func(c *aheadColumn) bool {
		return c.generated != "" && readsColumn(a.d, k, c.name) && checkNames(c.generated, column)
	})
}
