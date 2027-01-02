package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A data check is what a change reads before its statements run, in the
// change's own transaction, so what it read is what the statements change: a
// unique index refused while two rows share a key, a foreign key while a row
// references nothing, a type change while a value does not convert. Each is
// a value rather than a function, a kind and the names and expressions it
// reads, so that a versioned migration file can carry the checks of the
// changes it holds and Up runs them exactly as Auto does; a database's own
// refusal is not a substitute (MySQL outside strict mode truncates a value,
// SQLite drops a table another references).

// CheckKind is what a DataCheck reads. It is a closed set; the zero value is
// no kind, which a check run refuses rather than passes.
type CheckKind uint8

// The data check kinds.
const (
	// CheckDuplicates refuses a unique index while two rows hold one key:
	// Name is the index (empty for an unnamed key), Columns its key,
	// Collations the collation each key states of its own, Where a partial
	// index's predicate. A key is compared as the index will compare it:
	// under its own collation when it states one (Postgres
	// pg.IndexKey(...).Collate, SQLite's index key or UNIQUE part COLLATE),
	// else under its column's, and a NULL in it is a value only when
	// NullsNotDistinct, as the index counts it. Exprs is the key instead of
	// Columns for an index with an expression in it. ErrDuplicateKeys.
	CheckDuplicates CheckKind = iota + 1
	// CheckOrphans refuses a foreign key while a row references nothing:
	// Name is the key, Columns its columns, RefTable ("schema.table" or
	// "table") and RefColumns what they reference. ErrOrphanRows.
	CheckOrphans
	// CheckViolations refuses a check while a row breaks it: Name is the
	// check, Expr its predicate, Key the table's primary key, which names
	// the row in the error. ErrCheckViolated.
	CheckViolations
	// CheckNulls refuses SET NOT NULL while Column holds a NULL, naming the
	// row by Key, the primary key. ErrColumnHoldsNull.
	CheckNulls
	// CheckConvertsPostgres refuses a Postgres type change while a value of
	// Column (quoted) is not valid input for Spelling, asked of
	// pg_input_is_valid after locking the table. ErrValueDoesNotConvert.
	CheckConvertsPostgres
	// CheckConvertsMySQL refuses a MySQL type change while a value of Column
	// (quoted) does not fit Spelling, measured by copying it into a
	// temporary column of that type. ErrValueDoesNotConvert.
	CheckConvertsMySQL
	// CheckConvertsSQLite refuses a SQLite type change while a value of
	// Column (quoted) does not survive a round trip through Affinity;
	// Spelling names the declared type in the error. ErrValueDoesNotConvert.
	CheckConvertsSQLite
	// CheckNotReferenced refuses a SQLite drop of the table named Table
	// (bare) while another table's foreign key references it.
	// ErrDropReferenced.
	CheckNotReferenced
	// CheckCollation refuses a statement that restates column Column of the
	// table Table names ("schema.table" or "table", as catalog.Read takes
	// it) while the live column's collation is not the one the statement
	// gives it: Collation when it states one, else the one a column that
	// states none takes (the table's default on MySQL, the database's on
	// Postgres, BINARY on SQLite). MySQL MODIFY COLUMN, Postgres ALTER
	// COLUMN TYPE and a SQLite rebuild, which restates every column of the
	// table, give a column that collation whatever it had, and a plan changes
	// a collation only as a ChangeAlterCollation the definition asked for
	// (CheckCollationChange), so Auto refuses or restates what it reads; a versioned
	// file, written without reading the database, has only this check
	// between it and a collation changed in silence. ErrColumnDrifted.
	CheckCollation
	// CheckUnmodelled refuses a MySQL MODIFY COLUMN of column Column of the
	// table Table names (as CheckCollation names it) while the live column
	// has a setting beside the ones Settings names (ON UPDATE
	// CURRENT_TIMESTAMP, INVISIBLE, an SRID), which the restatement would
	// drop. Auto refuses such a column when it plans; this is the
	// same refusal for a versioned file. ErrColumnDrifted.
	CheckUnmodelled
	// CheckCollationChange is the check of a change that changes column
	// Column of the table Table names (as CheckCollation names it) from the
	// collation From to Collation, either empty for the one a column that
	// states none takes. The live column having From lets the change run;
	// having Collation already, which a versioned file meets when the
	// column was changed by hand and the definition then declared what it
	// had, makes a change of kind ChangeAlterCollation record its row and
	// run nothing; any other collation is drift no definition declared,
	// refused with ErrColumnDrifted.
	CheckCollationChange
	// CheckCollationDuplicates refuses a collation change while two rows
	// hold keys of a primary key or unique index that the new collation
	// makes equal ('Alice' and 'alice' under a case-insensitive one): Table
	// names the table (as CheckCollation names it), Name the index (empty
	// for the primary key or an unnamed key), Columns its key, Collations
	// the collation each other key states of its own, under which it is
	// compared, Where a partial index's predicate, Key the primary key's
	// columns when it is the primary key, Column the column whose collation
	// changes and Collation the new one, empty for the one a column that
	// states none takes. ErrDuplicateKeys, naming the values.
	CheckCollationDuplicates
	// CheckCollationOrphans refuses a collation change while a row of a
	// foreign key's table would reference nothing under the new collation
	// (a row holding 'ALICE' that found 'alice' under a case-insensitive
	// collation, once it is case-sensitive): Table names the referencing
	// table and RefTable the referenced one (as CheckCollation names a
	// table), Name the key, Columns and RefColumns its columns, Key the
	// referenced columns whose comparison changes, each pair compared under
	// Collation on both sides, empty for the one a column that states none
	// takes (the referenced table's default on MySQL); every other pair is
	// compared as it is. Every engine looks a referencing row up under the
	// referenced column's collation (MySQL needs both sides alike), and
	// none checks the rows again when that changes, Postgres 17, SQLite
	// outside a rebuild, and MySQL with foreign_key_checks off.
	// ErrOrphanRows, naming the row.
	CheckCollationOrphans
)

// lastCheckKind is the last kind above, which the tests that walk every kind
// (the generator's constants, lint's shapes) count to: a new kind moves it.
const lastCheckKind = CheckCollationOrphans

// ErrColumnDrifted is a change refused because the live column is not the
// column it was planned against: restating it from its declaration would
// change its collation or drop a setting no definition states, which no
// plan does. Auto reads the column, so it meets this only when the column
// changed between the plan and the change; a versioned file reads no
// database, so it meets it whenever the column was changed outside the
// files. The error names the owner's column, what it has and what the
// statement would give it; nothing of the change ran.
var ErrColumnDrifted = errors.New("migrate: the live column is not the one the change was planned against")

// DataCheck is one check a change runs before its statements, as data: what
// it reads and the names that read it. Table is the checked table as the
// check's SQL names it, quoted and qualified for the engine (bare for
// CheckNotReferenced); the other fields are read by the kinds CheckKind says.
// A versioned migration file stores it beside the statements of its change,
// and Up runs it as Auto does. A DataCheck not made by the planner, of an
// unknown kind, refuses the change with ErrUnknownDataCheck.
type DataCheck struct {
	// Kind is what the check reads.
	Kind CheckKind
	// Table is the checked table.
	Table string
	// Name is the index, foreign key or check the change makes.
	Name string
	// Column is the checked column, quoted for the converts kinds, bare for
	// CheckNulls.
	Column string
	// Columns are an index's or foreign key's columns, bare.
	Columns []string
	// Where is a partial index's predicate.
	Where string
	// Expr is a check's predicate.
	Expr string
	// RefTable is the table a foreign key references.
	RefTable string
	// RefColumns are the columns a foreign key references.
	RefColumns []string
	// Key is the table's primary key, bare, which names a refused row.
	Key []string
	// Spelling is the declared type of a type change.
	Spelling string
	// Affinity is a SQLite type change's declared affinity.
	Affinity string
	// Collation is the collation a CheckCollation's statement states, or
	// the one a CheckCollationChange or CheckCollationDuplicates changes the
	// column to, empty when it states none.
	Collation string
	// From is the collation a CheckCollationChange changes the column from,
	// empty for the one a column that states none takes.
	From string
	// Collations is the collation each key of Columns states of its own,
	// for CheckDuplicates and CheckCollationDuplicates, as the index's
	// description holds it (schema.Index.Collations): an empty entry for a
	// key that states none and compares as its column does, nil when no key
	// states one.
	Collations []string
	// Exprs are a CheckDuplicates' keys as SQL text, for a unique index with
	// an expression key, which Columns has no place for: one per key, a
	// column's or an expression's, under the collation the key states. Set,
	// Columns and Collations are not read.
	Exprs []string
	// NullsNotDistinct makes CheckDuplicates and CheckCollationDuplicates
	// count a NULL in the key as a value, as a Postgres unique index
	// declared NULLS NOT DISTINCT does (schema.Index.NullsNotDistinct): two
	// rows whose keys are equal with NULL in the same places are duplicates.
	// False leaves rows with a NULL in the key out, the rule of every other
	// unique index.
	NullsNotDistinct bool
	// Settings are, for a CheckUnmodelled, the names (schema.Setting.Name) of
	// the settings of the column that its statement states or takes away
	// because the definition did. One with none, as every file written before
	// the field existed has, refuses whatever catalog.Column.Unmodelled says.
	Settings []string
}

// ErrUnknownDataCheck is a DataCheck of no kind the planner makes, which a
// change refuses rather than run unchecked.
var ErrUnknownDataCheck = errors.New("migrate: a data check of an unknown kind")

// checks is a change's data checks, run in order; nil is none.
type checks []DataCheck

// has reports whether any check is of one of kinds.
func (cs checks) has(kinds ...CheckKind) bool {
	return slices.ContainsFunc(cs, func(c DataCheck) bool { return slices.Contains(kinds, c.Kind) })
}

// errAlreadyChanged is a CheckCollationChange that found the column already
// has the collation the change gives it. It never leaves the package:
// checks.run returns it only when every such check of a change found that,
// and change.runChecks turns it into "record only" or "run".
var errAlreadyChanged = errors.New("migrate: the column already has the collation the change gives it")

// run runs every check on q in the dialect d and stops at the first that
// refuses. A CheckCollationChange that finds its column already changed does
// not stop it; when every such check of cs found that, run returns
// errAlreadyChanged once the others passed.
func (cs checks) run(ctx context.Context, d render.Dialect, q sqlb.DBTX) error {
	changes, already := 0, 0
	for _, c := range cs {
		if c.Kind == CheckCollationChange {
			changes++
		}
		err := c.run(ctx, d, q)
		if errors.Is(err, errAlreadyChanged) {
			already++
			continue
		}
		if err != nil {
			return err
		}
	}
	if changes > 0 && already == changes {
		return errAlreadyChanged
	}
	return nil
}

// runChecks runs c's data checks on q, and reports whether they found the
// change's work already done, so it is recorded and nothing of it runs. Only
// a change of kind ChangeAlterCollation can be, every difference of which is
// a collation change (the planner gives a folded change another kind
// whenever it holds anything else): its checks found every column already
// has the collation it gives it. Any other change whose collation checks
// found that runs, since its statement restates the column with that
// collation anyway.
func (c change) runChecks(ctx context.Context, d render.Dialect, q sqlb.DBTX) (done bool, err error) {
	if c.check == nil {
		return false, nil
	}
	return checkOutcome(c.changeKind, c.check.run(ctx, d, q))
}

// checkOutcome is runChecks' decision from what the checks of a change of
// kind k returned: errAlreadyChanged makes a collation change alone done and
// lets any other change run; any other error refuses it.
func checkOutcome(k ChangeKind, err error) (done bool, _ error) {
	if errors.Is(err, errAlreadyChanged) {
		return k == ChangeAlterCollation, nil
	}
	return false, err
}

// run runs the check on q in the dialect d, over the rows as they are.
func (c DataCheck) run(ctx context.Context, d render.Dialect, q sqlb.DBTX) error {
	return c.runOver(ctx, d, q, checkRows{table: c.Table})
}

// checkRows is where a check of the rows reads them from, as its SQL writes it
// after FROM: the tables by their names, or, for a check asked before the run's
// first change, the rows as the changes before it will leave them (ahead.go).
type checkRows struct {
	// table is the checked table, and ref the one a foreign key references,
	// empty for the one the check names; a subquery has its alias, but for a
	// foreign key's two, which the query names itself.
	table, ref string
	// ahead is true before the run's first change: nothing is locked then, and
	// the check beside the change asks again.
	ahead bool
	// gone are the tables the run drops before, which reference nothing then.
	gone []string
}

// runOver is run over rows.
func (c DataCheck) runOver(ctx context.Context, d render.Dialect, q sqlb.DBTX, rows checkRows) error {
	switch c.Kind {
	case CheckDuplicates:
		return runDuplicates(ctx, d, q, c, rows.table)
	case CheckOrphans:
		return runOrphans(ctx, d, q, c, rows)
	case CheckViolations:
		return runViolations(ctx, d, q, c, rows.table)
	case CheckNulls:
		return runNulls(ctx, d, q, c, rows.table)
	case CheckConvertsPostgres:
		return runConvertsPostgres(ctx, q, c, rows)
	case CheckConvertsMySQL:
		return runConvertsMySQL(ctx, q, c, rows)
	case CheckConvertsSQLite:
		return runConvertsSQLite(ctx, q, c, rows.table)
	case CheckNotReferenced:
		return runNotReferenced(ctx, q, c, rows.gone)
	case CheckCollation, CheckUnmodelled:
		return runRestatement(ctx, d, q, c)
	case CheckCollationChange:
		return runCollationChange(ctx, d, q, c)
	case CheckCollationDuplicates:
		return runCollationDuplicates(ctx, d, q, c)
	case CheckCollationOrphans:
		return runCollationOrphans(ctx, d, q, c)
	}
	return fmt.Errorf("%w: %d", ErrUnknownDataCheck, c.Kind)
}

// duplicatesCheck is the data check of a change that builds the unique index
// ix on table: ErrDuplicateKeys naming one duplicated key and its count when
// the rows hold one, before any statement of the change runs.
func duplicatesCheck(table string, ix schema.Index) checks {
	return checks{{Kind: CheckDuplicates, Table: table, Name: ix.Name, Columns: ix.Columns, Where: ix.Where, Collations: statedCollations(ix.Collations),
		NullsNotDistinct: ix.NullsNotDistinct}}
}

// uniqueExprCheck is duplicatesCheck for the unique index named name of def's
// table that a description has no place for, one with an expression key, read
// from the CREATE INDEX def carries: nil for an index that is not unique, and
// for one whose keys no query can compare as the index does, which the engine
// then refuses in its own words.
func uniqueExprCheck(def Table, table, name string) checks {
	var key ddl.UniqueKey
	var err error
	switch ct := def.(type) {
	case *ddl.CreateTableReady[pg.Dialect]:
		key, err = carriedKey(ct.CarriedIndexes(), name)
	case *ddl.CreateTableReady[sqliteddl.Dialect]:
		key, err = carriedKey(ct.CarriedIndexes(), name)
	case *ddl.CreateTableReady[mysql.Dialect]:
		key, err = carriedKey(ct.CarriedIndexes(), name)
	}
	if err != nil || len(key.Exprs) == 0 {
		return nil
	}
	return checks{{Kind: CheckDuplicates, Table: table, Name: name, Exprs: key.Exprs, Where: key.Where, NullsNotDistinct: key.NullsNotDistinct}}
}

// carriedKey is the unique key of the index of ixs named name, its zero value
// when none has the name or it does not say its key.
func carriedKey[D render.Dialect](ixs []ddl.CarriedIndex[D], name string) (ddl.UniqueKey, error) {
	for _, ix := range ixs {
		if k, ok := ix.(interface {
			UniqueKey() (ddl.UniqueKey, error)
		}); ok && ix.IndexName() == name {
			return k.UniqueKey()
		}
	}
	return ddl.UniqueKey{}, nil
}

// statedCollations is collations, one per key, cloned, or nil when no key
// states one, so a check of an index with no key collation is the value it
// was before keys could state one, and a versioned file holding it keeps its
// hash.
func statedCollations(collations []string) []string {
	if !slices.ContainsFunc(collations, func(c string) bool { return c != "" }) {
		return nil
	}
	return slices.Clone(collations)
}

// runDuplicates runs a CheckDuplicates.
func runDuplicates(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck, from string) error {
	if len(c.Exprs) > 0 {
		return runExprDuplicates(ctx, d, q, c, from)
	}
	// what names the index, or an unnamed key by its columns, which is all
	// it has until the engine names it.
	what := fmt.Sprintf("index %q", c.Name)
	if c.Name == "" {
		what = fmt.Sprintf("the unique key on (%s)", strings.Join(c.Columns, ", "))
	}
	collated := make([]string, len(c.Columns))
	for i, k := range c.Columns {
		if i >= len(c.Collations) || c.Collations[i] == "" {
			continue
		}
		spelled, err := collationSQL(ctx, d, q, c.Collations[i])
		if err != nil {
			return fmt.Errorf("checking %s for duplicate keys of %s: %w", c.Table, what, err)
		}
		collated[i] = collateExpr(d, d.QuoteIdent(k), c.Collations[i], spelled)
	}
	query := keyGroupQuery(d, from, c.Columns, collated, c.Where, c.NullsNotDistinct)
	values, found, err := firstRow(ctx, q, query, keyGroupWidth(c.Columns, collated))
	if err != nil {
		return fmt.Errorf("checking %s for duplicate keys of %s: %w", c.Table, what, err)
	}
	if !found {
		return nil
	}
	low, high, count := keyGroupValues(values, collated)
	if !slices.ContainsFunc(collated, func(e string) bool { return e != "" }) {
		return fmt.Errorf("%w: %s on %s: %s rows hold (%s) = (%s); remove or change the duplicates, then run again",
			ErrDuplicateKeys, what, c.Table, count, strings.Join(c.Columns, ", "), quoteEach(low))
	}
	return fmt.Errorf("%w: %s on %s: %s rows hold (%s) values the index compares as one key, among them (%s) and (%s); remove or change the duplicates, then run again",
		ErrDuplicateKeys, what, c.Table, count, keysText(c.Columns, c.Collations), quoteEach(low), quoteEach(high))
}

// runExprDuplicates runs a CheckDuplicates whose keys are Exprs. The keys are
// read in a subquery and grouped by their names there, since an engine reads
// a constant in GROUP BY, the key of an index that lets a table hold one row,
// as a position or not at all.
func runExprDuplicates(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck, from string) error {
	keys, read, sel := make([]string, len(c.Exprs)), make([]string, len(c.Exprs)), make([]string, len(c.Exprs))
	var conds []string
	for i, e := range c.Exprs {
		keys[i] = d.QuoteIdent("sqlb_key" + strconv.Itoa(i+1))
		read[i] = e + " AS " + keys[i]
		sel[i] = "min(" + resultText(d, keys[i]) + ")"
		if !c.NullsNotDistinct {
			conds = append(conds, keys[i]+" IS NOT NULL")
		}
	}
	inner := "SELECT " + strings.Join(read, ", ") + " FROM " + from
	if c.Where != "" {
		inner += " WHERE (" + c.Where + ")"
	}
	query := "SELECT " + strings.Join(sel, ", ") + ", " + textOf(d, "count(*)") + " FROM (" + inner + ") AS " + d.QuoteIdent("sqlb_keys")
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	values, found, err := firstRow(ctx, q, query+" GROUP BY "+strings.Join(keys, ", ")+" HAVING count(*) > 1 LIMIT 1", len(keys)+1)
	switch {
	case err != nil:
		return fmt.Errorf("checking %s for duplicate keys of index %q: %w", c.Table, c.Name, err)
	case !found:
		return nil
	}
	return fmt.Errorf("%w: index %q on %s: %s rows hold (%s) = (%s); remove or change the duplicates, then run again",
		ErrDuplicateKeys, c.Name, c.Table, values[len(keys)], strings.Join(c.Exprs, ", "), quoteEach(values[:len(keys)]))
}

// keysText is an index's keys for a message, each with the collation it
// states of its own.
func keysText(columns, collations []string) string {
	out := make([]string, len(columns))
	for i, k := range columns {
		out[i] = k
		if i < len(collations) && collations[i] != "" {
			out[i] += " COLLATE " + collations[i]
		}
	}
	return strings.Join(out, ", ")
}

// keyGroupQuery is the query of both duplicate checks: one key of columns
// that more than one row of table (as SQL names it) holds. Rows with a NULL
// in the key are left out, as every engine leaves them out of a unique
// index, unless nullsNotDistinct, the key of a Postgres index declared
// NULLS NOT DISTINCT, under which GROUP BY's rule is the index's: NULLs in
// the same places are one key. A partial index's predicate where keeps only
// the rows it takes. A key with an entry in collated is grouped by that expression, the
// key under a collation (its own, or the one a collation change gives it),
// and selected as the smallest and the largest value its group holds as the
// column has them, which tell apart two values only the collation makes
// one; any other key is grouped as it is, under its column's collation,
// and selected once. Every value is text (resultText), the count last.
func keyGroupQuery(d render.Dialect, table string, columns, collated []string, where string, nullsNotDistinct bool) string {
	sel := make([]string, 0, keyGroupWidth(columns, collated))
	group := make([]string, len(columns))
	conds := make([]string, 0, len(columns)+1)
	for i, k := range columns {
		col := d.QuoteIdent(k)
		if !nullsNotDistinct {
			conds = append(conds, col+" IS NOT NULL")
		}
		if collated[i] != "" {
			sel = append(sel, resultText(d, "min("+col+")"), resultText(d, "max("+col+")"))
			group[i] = collated[i]
			continue
		}
		sel = append(sel, resultText(d, col))
		group[i] = col
	}
	if where != "" {
		conds = append(conds, "("+where+")")
	}
	filter := ""
	if len(conds) > 0 {
		filter = " WHERE " + strings.Join(conds, " AND ")
	}
	return "SELECT " + strings.Join(sel, ", ") + ", " + textOf(d, "count(*)") + " FROM " + table + filter +
		" GROUP BY " + strings.Join(group, ", ") + " HAVING count(*) > 1 LIMIT 1"
}

// keyGroupWidth is how many values a keyGroupQuery row holds.
func keyGroupWidth(columns, collated []string) int {
	n := len(columns) + 1
	for _, e := range collated {
		if e != "" {
			n++
		}
	}
	return n
}

// keyGroupValues splits a keyGroupQuery row: the key's values as the
// smallest of each collated key, as the largest, and the count.
func keyGroupValues(values, collated []string) (low, high []string, count string) {
	low, high = make([]string, 0, len(collated)), make([]string, 0, len(collated))
	j := 0
	for _, e := range collated {
		low, high = append(low, values[j]), append(high, values[j])
		if e != "" {
			j++
			high[len(high)-1] = values[j]
		}
		j++
	}
	return low, high, values[j]
}

// collateExpr is the column col (quoted) under the collation name, spelled
// as the check's SQL writes it. On MySQL the column is converted to the
// collation's character set first, since COLLATE takes only a collation of
// the value's own.
func collateExpr(d render.Dialect, col, name, spelled string) string {
	if render.DialectName(d) == render.DialectMySQL {
		charset, _, _ := strings.Cut(name, "_")
		return "CONVERT(" + col + " USING " + charset + ") COLLATE " + spelled
	}
	return col + " COLLATE " + spelled
}

// collationSQL is how a check's SQL names the collation name, as a
// description holds it. Every engine but Postgres names it by one
// identifier. On Postgres a key collation stated with
// pg.IndexKey(...).Collate is described by its name and one stated with
// Collation as schema.name, while a name can hold a dot of its own (the
// libc collation "en_US.utf8"), so the database is asked: the name as one
// identifier first, then split at its first dot, and the collation found is
// written as regcollation prints it, quoted, and qualified when the search
// path does not find it. A name it finds neither way is written as one
// identifier, so the check fails naming it, as the index's build would.
func collationSQL(ctx context.Context, d render.Dialect, q sqlb.DBTX, name string) (string, error) {
	if render.DialectName(d) != render.DialectPostgres {
		return d.QuoteIdent(name), nil
	}
	const query = `SELECT COALESCE(to_regcollation(quote_ident($1))::text, ` +
		`CASE WHEN strpos($1, '.') > 0 THEN to_regcollation(quote_ident(split_part($1, '.', 1)) || '.' || quote_ident(substr($1, strpos($1, '.') + 1)))::text END, '')`
	rows, err := q.QueryContext(ctx, query, name)
	if err != nil {
		return "", fmt.Errorf("finding the collation %s: %w", name, err)
	}
	var spelled string
	if rows.Next() {
		err = rows.Scan(&spelled)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return "", fmt.Errorf("finding the collation %s: %w", name, err)
	}
	if spelled == "" {
		return d.QuoteIdent(name), nil
	}
	return spelled, nil
}

// orphansCheck is the check of a change that adds or validates the foreign
// key fk on table: ErrOrphanRows naming one row's key when a row references
// nothing.
func orphansCheck(table string, fk schema.ForeignKey) checks {
	return checks{{Kind: CheckOrphans, Table: table, Name: fk.Name, Columns: fk.Columns, RefTable: fk.RefTable, RefColumns: fk.RefColumns}}
}

// runOrphans runs a CheckOrphans.
func runOrphans(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck, from checkRows) error {
	fk := schema.ForeignKey{Name: c.Name, Columns: c.Columns, RefTable: c.RefTable, RefColumns: c.RefColumns}
	values, found, err := firstRow(ctx, q, orphansQuery(d, from.table, from.ref, fk), len(fk.Columns))
	if err != nil {
		return fmt.Errorf("checking %s for rows foreign key %q refuses: %w", c.Table, fk.Name, err)
	}
	if !found {
		return nil
	}
	return fmt.Errorf("%w: foreign key %q on %s: a row holds (%s) = (%s), which %s%s does not have; delete or change such rows, or add the rows they reference, then run again",
		ErrOrphanRows, fk.Name, c.Table, strings.Join(fk.Columns, ", "), quoteEach(values), fk.RefTable, cols(fk.RefColumns))
}

// violationsCheck is the check of a change that adds or validates check on
// table, whose primary key is key: ErrCheckViolated naming one row the
// predicate is false for.
func violationsCheck(table string, key []string, check schema.Check) checks {
	return checks{{Kind: CheckViolations, Table: table, Name: check.Name, Expr: check.Expr, Key: key}}
}

// runViolations runs a CheckViolations.
func runViolations(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck, from string) error {
	check := schema.Check{Name: c.Name, Expr: c.Expr}
	values, found, err := firstRow(ctx, q, violationsQuery(d, from, c.Key, check), 1)
	if err != nil {
		return fmt.Errorf("checking %s for rows check %q refuses: %w", c.Table, check.Name, err)
	}
	if !found {
		return nil
	}
	row := "the row at " + physicalRowID(d) + " " + values[0]
	if len(c.Key) > 0 {
		row = "the row with " + cols(c.Key) + " = " + values[0]
	}
	return fmt.Errorf("%w: check %q on %s: %s breaks %s; change such rows, then run again", ErrCheckViolated, check.Name, c.Table, row, check.Expr)
}

// nullsCheck is the data check of SET NOT NULL, run in the change's
// transaction before its statements: it reads one row whose column is NULL,
// by its primary key, or by ctid or rowid when the table has none (on MySQL,
// which has neither, by nothing, so the row is not named), and refuses the
// change with ErrColumnHoldsNull naming it. It takes no lock beyond reading,
// so writes go on while it reads.
func (n notNull) nullsCheck() checks {
	return checks{{Kind: CheckNulls, Table: tableRef(n.t).Qualified(n.d), Column: n.column, Key: n.t.PrimaryKey}}
}

// runNulls runs a CheckNulls.
func runNulls(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck, from string) error {
	keys := c.Key
	if len(keys) == 0 {
		keys = []string{physicalRowID(d)}
	}
	texts := make([]string, len(keys))
	for i, k := range keys {
		texts[i] = textOf(d, k)
		if k != physicalRowID(d) {
			texts[i] = textOf(d, d.QuoteIdent(k))
		}
	}
	query := "SELECT " + strings.Join(texts, ", ") + " FROM " + from + " WHERE " + d.QuoteIdent(c.Column) + " IS NULL LIMIT 1"
	values, found, err := firstRow(ctx, q, query, len(keys))
	if err != nil {
		return fmt.Errorf("checking %s column %q for NULL: %w", c.Table, c.Column, err)
	}
	if !found {
		return nil
	}
	return fmt.Errorf("%w: %s column %q is NULL in the row (%s) = (%s); fill it, or keep the column nullable, then run again",
		ErrColumnHoldsNull, c.Table, c.Column, strings.Join(keys, ", "), quoteEach(values))
}

// valuesConvert is the check of a Postgres type change that is not a
// widening, run in the change's transaction before it: it locks the table,
// so no row is written between the check and the change, then reads one
// non-NULL value of the column whose text pg_input_is_valid (Postgres 16 and
// later) says the declared type does not take, and refuses the change naming
// it.
func valuesConvert(table, column, spelling string) checks {
	return checks{{Kind: CheckConvertsPostgres, Table: table, Column: column, Spelling: spelling}}
}

// runConvertsPostgres runs a CheckConvertsPostgres.
func runConvertsPostgres(ctx context.Context, q sqlb.DBTX, c DataCheck, from checkRows) error {
	if !from.ahead {
		if _, err := q.ExecContext(ctx, "LOCK TABLE "+c.Table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
	}
	rows, err := q.QueryContext(ctx, "SELECT CAST("+c.Column+" AS text) FROM "+from.table+
		" WHERE "+c.Column+" IS NOT NULL AND NOT pg_input_is_valid(CAST("+c.Column+" AS text), $1) LIMIT 1", c.Spelling)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return rows.Err()
	}
	var bad string
	if err := rows.Scan(&bad); err != nil {
		return err
	}
	return fmt.Errorf("%w: the column holds %q, which is not a %s", ErrValueDoesNotConvert, bad, c.Spelling)
}

// mysqlValuesConvert is the check of a MySQL type change that is not a
// widening: every non-NULL value of column is copied into a temporary column
// of the declared type, and a value MySQL refuses or warns about refuses the
// change with ErrValueDoesNotConvert naming why.
func mysqlValuesConvert(table, column, spelling string) checks {
	return checks{{Kind: CheckConvertsMySQL, Table: table, Column: column, Spelling: spelling}}
}

// runConvertsMySQL runs a CheckConvertsMySQL. Before the run's first change it
// copies no row first, so that an error which is no value's is not taken for one.
func runConvertsMySQL(ctx context.Context, q sqlb.DBTX, c DataCheck, from checkRows) (err error) {
	tmp := "`" + mysqlConvertTable + "`"
	if _, err := q.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS "+tmp); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, "CREATE TEMPORARY TABLE "+tmp+" (v "+c.Spelling+")"); err != nil {
		return fmt.Errorf("a temporary column of the declared type %s: %w", c.Spelling, err)
	}
	defer func() {
		if _, derr := q.ExecContext(context.WithoutCancel(ctx), "DROP TEMPORARY TABLE IF EXISTS "+tmp); derr != nil && err == nil {
			err = derr
		}
	}()
	fill := "INSERT INTO " + tmp + " (v) SELECT " + c.Column + " FROM " + from.table + " WHERE " + c.Column + " IS NOT NULL"
	if from.ahead {
		if _, err := q.ExecContext(ctx, fill+" AND FALSE"); err != nil {
			return err
		}
	}
	if _, err := q.ExecContext(ctx, fill); err != nil {
		return fmt.Errorf("%w: %s %s as a %s: %v", ErrValueDoesNotConvert, c.Table, c.Column, c.Spelling, err)
	}
	warning, found, err := firstRow(ctx, q, "SHOW WARNINGS LIMIT 1", 3)
	if err != nil || !found {
		return err
	}
	return fmt.Errorf("%w: %s %s as a %s: %s", ErrValueDoesNotConvert, c.Table, c.Column, c.Spelling, warning[2])
}

// sqliteValuesConvert is the check of a SQLite type change that is not a
// widening, run in the rebuild's transaction before it: one non-NULL value of
// the column that does not survive the round trip through the declared
// type's affinity, CAST to it and back to text, is refused with
// ErrValueDoesNotConvert naming it. SQLite never refuses a value its column's
// affinity cannot hold, it stores it as it is, so without this check text
// that is not a number would stay text in an INTEGER column.
func sqliteValuesConvert(table, column, affinity, spelling string) checks {
	return checks{{Kind: CheckConvertsSQLite, Table: table, Column: column, Affinity: affinity, Spelling: spelling}}
}

// runConvertsSQLite runs a CheckConvertsSQLite.
func runConvertsSQLite(ctx context.Context, q sqlb.DBTX, c DataCheck, from string) error {
	query := "SELECT CAST(" + c.Column + " AS TEXT) FROM " + from + " WHERE " + c.Column + " IS NOT NULL AND CAST(CAST(" + c.Column + " AS " + c.Affinity + ") AS TEXT) IS NOT CAST(" + c.Column + " AS TEXT) LIMIT 1"
	values, found, err := firstRow(ctx, q, query, 1)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	return fmt.Errorf("%w: the column holds %q, which is not a %s", ErrValueDoesNotConvert, values[0], c.Spelling)
}

// notReferenced is the check of a SQLite drop of table: ErrDropReferenced
// naming another table whose foreign key references it, which SQLite would
// otherwise let the drop break.
func notReferenced(table string) checks {
	return checks{{Kind: CheckNotReferenced, Table: table}}
}

// runNotReferenced runs a CheckNotReferenced; a table of gone is dropped before
// it and references nothing.
func runNotReferenced(ctx context.Context, q sqlb.DBTX, c DataCheck, gone []string) error {
	query := `SELECT m.name FROM sqlite_master AS m, pragma_foreign_key_list(m.name) AS f
WHERE m.type = 'table' AND m.name <> ?1 AND f."table" = ?1`
	args := []any{c.Table}
	for _, name := range gone {
		args = append(args, name)
		query += fmt.Sprintf(" AND m.name <> ?%d", len(args))
	}
	query += " LIMIT 1"
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("checking what references %s: %w", c.Table, err)
	}
	var other string
	found := rows.Next()
	if found {
		err = rows.Scan(&other)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("checking what references %s: %w", c.Table, err)
	}
	if found {
		return fmt.Errorf("%w: %s references %s; retire %s too, or drop its foreign key first", ErrDropReferenced, other, c.Table, other)
	}
	return nil
}

// collationCheck is the check of a statement that restates column of the
// table named by key (catalog.Key's form) and gives it collation, empty for
// the one a column that states none takes.
func collationCheck(key, column, collation string) DataCheck {
	return DataCheck{Kind: CheckCollation, Table: key, Column: column, Collation: collation}
}

// unmodelledCheck is the check of a MySQL MODIFY COLUMN of column of the
// table named by key, settings being the ones of the column the statement
// states or takes away.
func unmodelledCheck(key, column string, settings []string) DataCheck {
	return DataCheck{Kind: CheckUnmodelled, Table: key, Column: column, Settings: settings}
}

// runRestatement runs a CheckCollation or a CheckUnmodelled: it reads the
// table through catalog.Read, the one reader of the live database, and
// compares the column as the planner compares it. A table or column the
// catalogue does not have passes, since the statement then fails on its
// own, naming it.
func runRestatement(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	lt, lc, ok, err := readCheckedColumn(ctx, d, q, c, "before restating it")
	if err != nil || !ok {
		return err
	}
	switch c.Kind {
	case CheckCollation:
		// SQLite has no statement that changes a column's collation; only
		// a rebuild of the table does.
		how := "by hand"
		if render.DialectName(d) == render.DialectSQLite {
			how = "by hand, rebuilding the table (SQLite changes a collation no other way)"
		}
		switch {
		case c.Collation != "" && !catalog.SameCollation(c.Collation, lc):
			return fmt.Errorf("%w: %s column %q has the collation %s and the change restates it with %s, which would change it; no definition declared that collation, so the column was changed after the plan was made (outside the files, for a versioned file): make its collation %s %s, then run again",
				ErrColumnDrifted, c.Table, c.Column, lc.Collation, c.Collation, c.Collation, how)
		case c.Collation == "" && restatedChanges(lc, lt):
			return fmt.Errorf("%w: %s column %q has the collation %s and the change restates it with none, which gives it the %s; no definition declared that collation, so the column was changed after the plan was made (outside the files, for a versioned file): make its collation that default %s, then run again",
				ErrColumnDrifted, c.Table, c.Column, lc.Collation, restatedDefault(d, lt), how)
		}
	case CheckUnmodelled:
		others := lc.Unmodelled
		if len(c.Settings) > 0 {
			others = otherColumnSettings(lt, lc, c.Settings)
		}
		if others != "" {
			return fmt.Errorf("%w: %s column %q has %s, which no definition states and MODIFY COLUMN, restating the column from its declaration, would drop; declare it, or change the column by hand",
				ErrColumnDrifted, c.Table, c.Column, others)
		}
	}
	return nil
}

// restatedChanges reports whether restating the column lc of lt with no
// collation changes the collation it has: it has one a column that states
// none would not. On Postgres that is judged against the database's default
// and never against the collation the column's type brings
// (catalog.Column.TypeCollation), because the only Postgres statement that
// restates a column is a type change, SET DATA TYPE, which gives it the new
// type's collation: a column of a domain declared COLLATE "C" changed to
// text goes from "C" to the default, measured on Postgres 17 and 18.
func restatedChanges(lc catalog.Column, lt catalog.Table) bool {
	lc.TypeCollation = ""
	return catalog.HasStatedCollation(lc, lt)
}

// restatedDefault names, for a message, the collation a restated column that
// states none takes: the table's default on MySQL, the database's on
// Postgres, BINARY on SQLite.
func restatedDefault(d render.Dialect, lt catalog.Table) string {
	return defaultCollationText(render.DialectName(d), lt)
}

// readCheckedColumn reads the table c.Table names through catalog.Read, the
// one reader of the live database, and the column c.Column of it; ok is
// false when the catalogue has neither, since the change's statement then
// fails on its own, naming it. when says, for an error, why it was read.
func readCheckedColumn(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck, when string) (catalog.Table, catalog.Column, bool, error) {
	snap, err := catalog.Read(ctx, q, d, []string{c.Table})
	if err != nil {
		return catalog.Table{}, catalog.Column{}, false, fmt.Errorf("reading %s column %q %s: %w", c.Table, c.Column, when, err)
	}
	lt, ok := snap.Tables[c.Table]
	if !ok {
		return catalog.Table{}, catalog.Column{}, false, nil
	}
	i := slices.IndexFunc(lt.Columns, func(lc catalog.Column) bool { return lc.Name == c.Column })
	if i < 0 {
		return catalog.Table{}, catalog.Column{}, false, nil
	}
	return lt, lt.Columns[i], true, nil
}

// collationChangeCheck is the check of a change that changes column of the
// table named by key (catalog.Key's form) from the collation from to to,
// either empty for the one a column that states none takes.
func collationChangeCheck(key, column, from, to string) DataCheck {
	return DataCheck{Kind: CheckCollationChange, Table: key, Column: column, From: from, Collation: to}
}

// runCollationChange runs a CheckCollationChange.
func runCollationChange(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	lt, lc, ok, err := readCheckedColumn(ctx, d, q, c, "before changing its collation")
	if err != nil || !ok {
		return err
	}
	engine := render.DialectName(d)
	switch {
	case collationIs(c.Collation, lc, lt):
		return errAlreadyChanged
	case collationIs(c.From, lc, lt):
		return nil
	}
	return fmt.Errorf("%w: %s column %q has the collation %s, and the change changes it from %s to %s; no definition declared %s, so the column was changed after the plan was made (outside the files, for a versioned file): make its collation %s by hand, or declare the one it has, then run again",
		ErrColumnDrifted, c.Table, c.Column, lc.Collation, collationText(engine, c.From, lt), collationText(engine, c.Collation, lt), lc.Collation, collationText(engine, c.From, lt))
}

// collationIs reports whether the live column lc of lt has the collation
// want, empty for the one a column that states none takes:
// catalog.CollationIs, the comparer contrib/vet's CheckTables asks too, so a
// check, a plan and a vet run read a collation alike.
func collationIs(want string, lc catalog.Column, lt catalog.Table) bool {
	return catalog.CollationIs(want, lc, lt)
}

// collationText names a collation for a message, the default spelled out
// for empty.
func collationText(engine, name string, lt catalog.Table) string {
	if name == "" {
		return "the " + defaultCollationText(engine, lt)
	}
	return name
}

// collationDuplicatesCheck is the check of a collation change of column of
// the table named by key that key, the primary key when its name is empty or
// a unique index, holds: ErrDuplicateKeys when two rows hold keys collation
// makes equal.
func collationDuplicatesCheck(key, column, collation string, ix schema.Index) DataCheck {
	return DataCheck{Kind: CheckCollationDuplicates, Table: key, Name: ix.Name, Columns: ix.Columns, Where: ix.Where, Column: column, Collation: collation,
		Collations: statedCollations(ix.Collations), NullsNotDistinct: ix.NullsNotDistinct}
}

// runCollationDuplicates runs a CheckCollationDuplicates: it groups the rows
// by the key with the changing column under the new collation and every
// other key under the collation it states, if any (keyGroupQuery), and
// reads one group of more than one row, naming its values as the columns
// hold them now, the smallest and the largest, which differ.
func runCollationDuplicates(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	engine := render.DialectName(d)
	coll := c.Collation
	if coll == "" {
		switch engine {
		case render.DialectPostgres:
			coll = "default"
		case render.DialectSQLite:
			coll = catalog.SQLiteDefaultCollation
		default:
			lt, _, ok, err := readCheckedColumn(ctx, d, q, c, "for its table's default collation")
			if err != nil || !ok {
				return err
			}
			coll = lt.Collation
		}
	}
	what := fmt.Sprintf("index %q", c.Name)
	switch {
	case c.Name != "":
	case len(c.Key) > 0:
		what = "the primary key"
	default:
		what = fmt.Sprintf("the unique key on (%s)", strings.Join(c.Columns, ", "))
	}
	failed := func(err error) error {
		return fmt.Errorf("checking %s for keys of %s the collation %s makes equal: %w", c.Table, what, coll, err)
	}
	// The changing column is compared under the new collation, and any
	// other key that states a collation of its own under that one, as the
	// index compares it; a key stating one for the changing column keeps it,
	// so it has no check (collationKeyChecks).
	collated := make([]string, len(c.Columns))
	for i, k := range c.Columns {
		name := ""
		switch {
		case k == c.Column:
			name = coll
		case i < len(c.Collations):
			name = c.Collations[i]
		}
		if name == "" {
			continue
		}
		spelled, err := collationSQL(ctx, d, q, name)
		if err != nil {
			return failed(err)
		}
		collated[i] = collateExpr(d, d.QuoteIdent(k), name, spelled)
	}
	query := keyGroupQuery(d, tableRef(keyTable(c.Table)).Qualified(d), c.Columns, collated, c.Where, c.NullsNotDistinct)
	values, found, err := firstRow(ctx, q, query, keyGroupWidth(c.Columns, collated))
	if err != nil {
		return failed(err)
	}
	if !found {
		return nil
	}
	low, high, count := keyGroupValues(values, collated)
	return fmt.Errorf("%w: %s on %s: %s rows hold (%s) values the collation %s makes one key, among them (%s) and (%s); change or remove such rows, then run again",
		ErrDuplicateKeys, what, c.Table, count, strings.Join(c.Columns, ", "), coll, quoteEach(low), quoteEach(high))
}

// collationOrphansCheck is the check of a collation change of the columns
// collated of the table named ref (catalog.Key's form), which the foreign
// key fk of the table named child references: ErrOrphanRows naming a row of
// child that references nothing once they are under collation.
func collationOrphansCheck(child string, fk schema.ForeignKey, ref string, collated []string, collation string) DataCheck {
	return DataCheck{Kind: CheckCollationOrphans, Table: child, Name: fk.Name, Columns: slices.Clone(fk.Columns), RefTable: ref,
		RefColumns: slices.Clone(fk.RefColumns), Key: slices.Clone(collated), Collation: collation}
}

// runCollationOrphans runs a CheckCollationOrphans: one row of the
// referencing table, its key not NULL, that no row of the referenced table
// matches with the collated pairs compared under the new collation. The
// tables are read by the aliases orphanAliases gives, which a MySQL group's
// LOCK TABLES locks them by.
func runCollationOrphans(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	engine := render.DialectName(d)
	coll := c.Collation
	if coll == "" {
		switch engine {
		case render.DialectPostgres:
			coll = "default"
		case render.DialectSQLite:
			coll = catalog.SQLiteDefaultCollation
		default:
			ref := DataCheck{Table: c.RefTable, Column: c.RefColumns[0]}
			lt, _, ok, err := readCheckedColumn(ctx, d, q, ref, "for its table's default collation")
			if err != nil || !ok {
				return err
			}
			coll = lt.Collation
		}
	}
	// A Postgres collation in a schema of its own is described as
	// schema.name and is two identifiers; collationSQL asks the database
	// where its schema ends, as the duplicate checks do.
	spelled, err := collationSQL(ctx, d, q, coll)
	if err != nil {
		return fmt.Errorf("checking %s for rows foreign key %q leaves referencing nothing under the collation %s: %w", c.Table, c.Name, coll, err)
	}
	collate := func(col string) string { return collateExpr(d, col, coll, spelled) }
	ca, pa := orphanAliases(c.Name)
	child, parent := d.QuoteIdent(ca), d.QuoteIdent(pa)
	texts := make([]string, len(c.Columns))
	conds := make([]string, 0, len(c.Columns))
	match := make([]string, len(c.Columns))
	for i, col := range c.Columns {
		cc, pc := child+"."+d.QuoteIdent(col), parent+"."+d.QuoteIdent(c.RefColumns[i])
		texts[i] = resultText(d, cc)
		conds = append(conds, cc+" IS NOT NULL")
		if slices.Contains(c.Key, c.RefColumns[i]) {
			cc, pc = collate(cc), collate(pc)
		}
		match[i] = pc + " = " + cc
	}
	query := "SELECT " + strings.Join(texts, ", ") + " FROM " + tableRef(keyTable(c.Table)).Qualified(d) + " AS " + child +
		" WHERE " + strings.Join(conds, " AND ") +
		" AND NOT EXISTS (SELECT 1 FROM " + tableRef(keyTable(c.RefTable)).Qualified(d) + " AS " + parent + " WHERE " + strings.Join(match, " AND ") + ") LIMIT 1"
	values, found, err := firstRow(ctx, q, query, len(c.Columns))
	if err != nil {
		return fmt.Errorf("checking %s for rows foreign key %q leaves referencing nothing under the collation %s: %w", c.Table, c.Name, coll, err)
	}
	if !found {
		return nil
	}
	return fmt.Errorf("%w: foreign key %q on %s: a row holds (%s) = (%s), which %s%s has under the collation the column has now and not under %s; change or delete such rows, or the rows they reference, then run again",
		ErrOrphanRows, c.Name, c.Table, strings.Join(c.Columns, ", "), quoteEach(values), c.RefTable, cols(c.RefColumns), coll)
}

// resultText is expr as text for a collation check's result: on Postgres
// under "C", whatever collation the column has. pgx prepares a statement
// once per connection and its text, and Postgres refuses to run a prepared
// statement whose result columns changed type since, which takes in their
// collation (0A000, "cached plan must not change result type"); a check
// run again on one connection after the column's collation changed, the
// same text, would fail so. Measured on Postgres 17 and 18.
func resultText(d render.Dialect, expr string) string {
	if render.DialectName(d) == render.DialectPostgres {
		return textOf(d, expr) + ` COLLATE "C"`
	}
	return textOf(d, expr)
}

// keyTable is the table a catalog.Key names, "schema.table" or "table".
func keyTable(key string) schema.Table {
	if sch, name, ok := strings.Cut(key, "."); ok {
		return schema.Table{Schema: sch, Name: name}
	}
	return schema.Table{Name: key}
}
