package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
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
	// Name is the index (empty for an unnamed key), Columns its key, Where a
	// partial index's predicate. ErrDuplicateKeys.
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
	// table, give a column that collation whatever it had, and a plan never
	// changes a collation, so Auto refuses or restates what it reads; a versioned
	// file, written without reading the database, has only this check
	// between it and a collation changed in silence. ErrColumnDrifted.
	CheckCollation
	// CheckUnmodelled refuses a MySQL MODIFY COLUMN of column Column of the
	// table Table names (as CheckCollation names it) while the live column
	// has an attribute no definition models (catalog.Column.Unmodelled: ON
	// UPDATE CURRENT_TIMESTAMP, INVISIBLE, an SRID), which the restatement
	// would drop. Auto refuses such a column when it plans; this is the
	// same refusal for a versioned file. ErrColumnDrifted.
	CheckUnmodelled
)

// lastCheckKind is the last kind above, which the tests that walk every kind
// (the generator's constants, lint's shapes) count to: a new kind moves it.
const lastCheckKind = CheckUnmodelled

// ErrColumnDrifted is a change refused because the live column is not the
// column it was planned against: restating it from its declaration would
// change its collation or drop an attribute no definition models, which no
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
	// Collation is the collation a CheckCollation's statement states, empty
	// when it states none.
	Collation string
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

// run runs every check on q in the dialect d and stops at the first that
// refuses.
func (cs checks) run(ctx context.Context, d render.Dialect, q sqlb.DBTX) error {
	for _, c := range cs {
		if err := c.run(ctx, d, q); err != nil {
			return err
		}
	}
	return nil
}

// run runs the check on q in the dialect d.
func (c DataCheck) run(ctx context.Context, d render.Dialect, q sqlb.DBTX) error {
	switch c.Kind {
	case CheckDuplicates:
		return runDuplicates(ctx, d, q, c)
	case CheckOrphans:
		return runOrphans(ctx, d, q, c)
	case CheckViolations:
		return runViolations(ctx, d, q, c)
	case CheckNulls:
		return runNulls(ctx, d, q, c)
	case CheckConvertsPostgres:
		return runConvertsPostgres(ctx, q, c)
	case CheckConvertsMySQL:
		return runConvertsMySQL(ctx, q, c)
	case CheckConvertsSQLite:
		return runConvertsSQLite(ctx, q, c)
	case CheckNotReferenced:
		return runNotReferenced(ctx, q, c)
	case CheckCollation, CheckUnmodelled:
		return runRestatement(ctx, d, q, c)
	}
	return fmt.Errorf("%w: %d", ErrUnknownDataCheck, c.Kind)
}

// duplicatesCheck is the data check of a change that builds the unique index
// ix on table: ErrDuplicateKeys naming one duplicated key and its count when
// the rows hold one, before any statement of the change runs.
func duplicatesCheck(table string, ix schema.Index) checks {
	return checks{{Kind: CheckDuplicates, Table: table, Name: ix.Name, Columns: ix.Columns, Where: ix.Where}}
}

// runDuplicates runs a CheckDuplicates.
func runDuplicates(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	ix := schema.Index{Name: c.Name, Columns: c.Columns, Where: c.Where}
	query := duplicatesQuery(d, c.Table, ix)
	// what names the index, or an unnamed key by its columns, which is all
	// it has until the engine names it.
	what := fmt.Sprintf("index %q", ix.Name)
	if ix.Name == "" {
		what = fmt.Sprintf("the unique key on (%s)", strings.Join(ix.Columns, ", "))
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("checking %s for duplicate keys of %s: %w", c.Table, what, err)
	}
	values := make([]string, len(ix.Columns))
	var count int64
	dest := make([]any, 0, len(values)+1)
	for i := range values {
		dest = append(dest, &values[i])
	}
	dest = append(dest, &count)
	found := rows.Next()
	if found {
		err = rows.Scan(dest...)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("checking %s for duplicate keys of %s: %w", c.Table, what, err)
	}
	if !found {
		return nil
	}
	return fmt.Errorf("%w: %s on %s: %d rows hold (%s) = (%s); remove or change the duplicates, then run again",
		ErrDuplicateKeys, what, c.Table, count, strings.Join(ix.Columns, ", "), quoteEach(values))
}

// orphansCheck is the check of a change that adds or validates the foreign
// key fk on table: ErrOrphanRows naming one row's key when a row references
// nothing.
func orphansCheck(table string, fk schema.ForeignKey) checks {
	return checks{{Kind: CheckOrphans, Table: table, Name: fk.Name, Columns: fk.Columns, RefTable: fk.RefTable, RefColumns: fk.RefColumns}}
}

// runOrphans runs a CheckOrphans.
func runOrphans(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	fk := schema.ForeignKey{Name: c.Name, Columns: c.Columns, RefTable: c.RefTable, RefColumns: c.RefColumns}
	values, found, err := firstRow(ctx, q, orphansQuery(d, c.Table, fk), len(fk.Columns))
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
func runViolations(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	check := schema.Check{Name: c.Name, Expr: c.Expr}
	values, found, err := firstRow(ctx, q, violationsQuery(d, c.Table, c.Key, check), 1)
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
func runNulls(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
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
	query := "SELECT " + strings.Join(texts, ", ") + " FROM " + c.Table + " WHERE " + d.QuoteIdent(c.Column) + " IS NULL LIMIT 1"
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
func runConvertsPostgres(ctx context.Context, q sqlb.DBTX, c DataCheck) error {
	if _, err := q.ExecContext(ctx, "LOCK TABLE "+c.Table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, "SELECT CAST("+c.Column+" AS text) FROM "+c.Table+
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

// runConvertsMySQL runs a CheckConvertsMySQL.
func runConvertsMySQL(ctx context.Context, q sqlb.DBTX, c DataCheck) (err error) {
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
	if _, err := q.ExecContext(ctx, "INSERT INTO "+tmp+" (v) SELECT "+c.Column+" FROM "+c.Table+" WHERE "+c.Column+" IS NOT NULL"); err != nil {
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
func runConvertsSQLite(ctx context.Context, q sqlb.DBTX, c DataCheck) error {
	query := "SELECT CAST(" + c.Column + " AS TEXT) FROM " + c.Table + " WHERE " + c.Column + " IS NOT NULL AND CAST(CAST(" + c.Column + " AS " + c.Affinity + ") AS TEXT) IS NOT CAST(" + c.Column + " AS TEXT) LIMIT 1"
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

// runNotReferenced runs a CheckNotReferenced.
func runNotReferenced(ctx context.Context, q sqlb.DBTX, c DataCheck) error {
	const query = `SELECT m.name FROM sqlite_master AS m, pragma_foreign_key_list(m.name) AS f
WHERE m.type = 'table' AND m.name <> ?1 AND f."table" = ?1 LIMIT 1`
	rows, err := q.QueryContext(ctx, query, c.Table)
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
// table named by key.
func unmodelledCheck(key, column string) DataCheck {
	return DataCheck{Kind: CheckUnmodelled, Table: key, Column: column}
}

// runRestatement runs a CheckCollation or a CheckUnmodelled: it reads the
// table through catalog.Read, the one reader of the live database, and
// compares the column as the planner compares it. A table or column the
// catalogue does not have passes, since the statement then fails on its
// own, naming it.
func runRestatement(ctx context.Context, d render.Dialect, q sqlb.DBTX, c DataCheck) error {
	snap, err := catalog.Read(ctx, q, d, []string{c.Table})
	if err != nil {
		return fmt.Errorf("reading %s column %q before restating it: %w", c.Table, c.Column, err)
	}
	lt, ok := snap.Tables[c.Table]
	if !ok {
		return nil
	}
	i := slices.IndexFunc(lt.Columns, func(lc catalog.Column) bool { return lc.Name == c.Column })
	if i < 0 {
		return nil
	}
	lc := lt.Columns[i]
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
			return fmt.Errorf("%w: %s column %q has the collation %s and the change restates it with %s, which would change it; a plan never changes a collation, and the column was changed after the plan was made (outside the files, for a versioned file): make its collation %s %s, then run again",
				ErrColumnDrifted, c.Table, c.Column, lc.Collation, c.Collation, c.Collation, how)
		case c.Collation == "" && catalog.HasStatedCollation(lc, lt):
			return fmt.Errorf("%w: %s column %q has the collation %s and the change restates it with none, which gives it the %s; a plan never changes a collation, and the column was changed after the plan was made (outside the files, for a versioned file): make its collation that default %s, then run again",
				ErrColumnDrifted, c.Table, c.Column, lc.Collation, restatedDefault(d, lt), how)
		}
	case CheckUnmodelled:
		if lc.Unmodelled != "" {
			return fmt.Errorf("%w: %s column %q has %s, which no definition models and MODIFY COLUMN, restating the column from its declaration, would drop; change the column by hand",
				ErrColumnDrifted, c.Table, c.Column, lc.Unmodelled)
		}
	}
	return nil
}

// restatedDefault names, for a message, the collation a restated column that
// states none takes: the table's default on MySQL, the database's on
// Postgres, BINARY on SQLite.
func restatedDefault(d render.Dialect, lt catalog.Table) string {
	return defaultCollationText(render.DialectName(d), lt)
}
