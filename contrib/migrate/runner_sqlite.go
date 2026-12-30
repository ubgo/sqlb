package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/ddl"
)

// A SQLite table rebuild runs as one change, on the run's pinned connection,
// in the order spec 7.5 gives:
//
//  1. PRAGMA foreign_keys = OFF, before BEGIN: inside a transaction it is a
//     silent no-op, and DROP TABLE on a parent then deletes, or cascades
//     into, its children's rows (measured). It is turned on again when the
//     change ends, whether it applied, failed or was planned again, so the
//     connection never goes on without enforcement.
//  2. BEGIN IMMEDIATE, the ledger read (a moved ledger plans the owner
//     again), the change's data checks. A check of the rows may name a
//     column the rebuild adds, so the old table is given those columns
//     first, filled with their defaults (addForChecks); step 3's save and
//     drop of the triggers then goes before it, so none fires.
//  3. What the rebuild would lose is saved from sqlite_master: every view
//     and trigger, which are dropped (a view naming the table makes the
//     final RENAME fail, a trigger goes with the table), and every index of
//     the table the declaration does not carry; the table's columns and
//     PRAGMA foreign_key_check are read.
//  4. The rebuild's statements: the declared table under a temporary name,
//     the rows copied, the old table dropped, the new one renamed, its
//     declared indexes built; then the saved indexes, views and triggers
//     created again, in the order the schema held them.
//  5. A column the old table had and the new one lacks, other than one the
//     change drops on purpose, fails the change; so does a foreign-key
//     violation PRAGMA foreign_key_check did not report before: an old
//     database may hold an orphan, which is not this change's to refuse.
//  6. The ledger row, COMMIT.
//
// Any failure rolls the whole change back, its row with it, so the table is
// as it was.

// ErrRebuildLoses is a SQLite rebuild that would end with fewer columns than
// the table had, a column no definition declares that a versioned file, which
// is written without reading the database, could not name: the change is
// rolled back.
var ErrRebuildLoses = errors.New("migrate: a SQLite rebuild would drop a column no definition declares")

// ErrForeignKeyViolation is a SQLite rebuild after which PRAGMA
// foreign_key_check reports a row it did not report before: the rebuilt
// table's rows, or a table referencing it, would break a foreign key. The
// change is rolled back; the error names the table and the table it
// references.
var ErrForeignKeyViolation = errors.New("migrate: a SQLite rebuild leaves a row breaking a foreign key")

// applyRebuild applies the SQLite rebuild c as the top of this file says.
func (r runner) applyRebuild(ctx context.Context, c change, planned fingerprint) (out outcome, err error) {
	var before, body, after ddl.Script
	for i, st := range c.script {
		switch {
		case st.OutsideTransaction && len(body) == 0 && i == len(before):
			before = append(before, st)
		case st.OutsideTransaction:
			after = append(after, st)
		case st.MustReturnNoRows:
			// The rebuild's own foreign-key check refuses every violation;
			// step 5 refuses only a new one.
		default:
			body = append(body, st)
		}
	}
	for _, st := range before {
		if err := run(ctx, r.conn, st); err != nil {
			return 0, r.failed(ctx, r.conn, c, err)
		}
	}
	defer func() {
		for _, st := range after {
			if aerr := run(context.WithoutCancel(ctx), r.conn, st); aerr != nil && err == nil {
				err = r.failed(ctx, r.conn, c, aerr)
			}
		}
	}()
	tx, err := r.ledger.beginner()(ctx, r.conn)
	if err != nil {
		return 0, fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, err)
	}
	out, err = r.rebuildInTx(ctx, tx, c, body, planned)
	if err != nil {
		_ = tx.Rollback()
		return 0, r.failed(ctx, r.conn, c, err)
	}
	if out == replan {
		if err := tx.Rollback(); err != nil {
			return 0, fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, err)
		}
		return replan, nil
	}
	if err := tx.Commit(); err != nil {
		return 0, r.failed(ctx, r.conn, c, err)
	}
	return applied, nil
}

// rebuildInTx is a rebuild's steps 2 to 6 inside its transaction.
func (r runner) rebuildInTx(ctx context.Context, tx txn, c change, body ddl.Script, planned fingerprint) (outcome, error) {
	now, err := r.fingerprint(ctx, tx)
	if err != nil {
		return 0, err
	}
	if now != planned {
		return replan, nil
	}
	columns, err := tableColumns(ctx, tx, c.rebuild.table)
	if err != nil {
		return 0, err
	}
	saved, err := savedObjects(ctx, tx, c.rebuild)
	if err != nil {
		return 0, err
	}
	adds := slices.DeleteFunc(slices.Clone(c.rebuild.adds), func(a RebuildColumn) bool { return slices.Contains(columns, a.Name) })
	if len(adds) > 0 {
		if err := dropSaved(ctx, tx, saved); err != nil {
			return 0, err
		}
		if err := addForChecks(ctx, tx, c.rebuild.table, adds); err != nil {
			return 0, err
		}
	}
	done, err := c.runChecks(ctx, r.ledger.dialect, tx)
	if err != nil {
		return 0, err
	}
	if len(adds) == 0 {
		if done {
			// Every column the rebuild changes the collation of has it
			// already: the rebuild would write the table it is.
			return applied, r.record(ctx, tx, c, now.seq+1)
		}
		if err := dropSaved(ctx, tx, saved); err != nil {
			return 0, err
		}
	}
	violations, err := foreignKeyViolations(ctx, tx)
	if err != nil {
		return 0, err
	}
	for _, st := range body {
		if err := run(ctx, tx, st); err != nil {
			return 0, err
		}
	}
	for _, o := range saved {
		if _, err := tx.ExecContext(ctx, o.sql); err != nil {
			return 0, fmt.Errorf("migrate: creating %s %q again after the rebuild: %w", o.kind, o.name, err)
		}
	}
	kept, err := tableColumns(ctx, tx, c.rebuild.table)
	if err != nil {
		return 0, err
	}
	for _, col := range columns {
		if !slices.Contains(kept, col) && !slices.Contains(c.rebuild.loses, col) {
			return 0, fmt.Errorf("%w: %s column %q", ErrRebuildLoses, c.rebuild.table, col)
		}
	}
	now2, err := foreignKeyViolations(ctx, tx)
	if err != nil {
		return 0, err
	}
	for key, n := range now2 {
		if n > violations[key] {
			child, parent, _ := strings.Cut(key, "\x00")
			return 0, fmt.Errorf("%w: %d rows of %s reference no row of %s (%d before the rebuild)", ErrForeignKeyViolation, n, child, parent, violations[key])
		}
	}
	return applied, r.record(ctx, tx, c, now.seq+1)
}

// addForChecks gives table, which the rebuild is about to drop, the columns
// adds the rebuild adds, each filled as the declaration fills it, so the
// data checks read the rows with the values they will have. SQLite reads a
// quoted name that is no column as a string, so without the column a check
// over it compares its name and refuses every row. The default is set by an
// UPDATE, since ADD COLUMN takes only a constant one on a table with rows;
// the rebuild copies none of these values and fills the new table itself.
func addForChecks(ctx context.Context, q execQuerier, table string, adds []RebuildColumn) error {
	for _, a := range adds {
		statements := []string{"ALTER TABLE " + quoteSQLite(table) + " ADD COLUMN " + quoteSQLite(a.Name) + " " + a.Definition}
		if a.Default != "" {
			statements = append(statements, "UPDATE "+quoteSQLite(table)+" SET "+quoteSQLite(a.Name)+" = ("+a.Default+")")
		}
		if err := execAll(ctx, q, statements...); err != nil {
			return fmt.Errorf("migrate: adding column %q to %s for the data checks: %w", a.Name, table, err)
		}
	}
	return nil
}

// dropSaved drops the views and triggers among saved, which the rebuild
// creates again at its end.
func dropSaved(ctx context.Context, q execQuerier, saved []schemaObject) error {
	for _, o := range saved {
		if o.kind == "index" {
			continue
		}
		if _, err := q.ExecContext(ctx, "DROP "+strings.ToUpper(o.kind)+" "+quoteSQLite(o.name)); err != nil {
			return fmt.Errorf("migrate: dropping %s %q for the rebuild: %w", o.kind, o.name, err)
		}
	}
	return nil
}

// schemaObject is one object saved from sqlite_master to create again after
// a rebuild: its kind (index, trigger or view), name and CREATE statement.
type schemaObject struct {
	kind, name, sql string
}

// savedObjectsQuery lists, in the order the schema holds them, every view
// and trigger, and every index of table ?1 with a CREATE statement of its own
// (an index SQLite makes for a key has none).
const savedObjectsQuery = `SELECT type, name, sql FROM sqlite_master
WHERE sql IS NOT NULL AND (type IN ('view', 'trigger') OR type = 'index' AND tbl_name = ?)
ORDER BY rowid`

// savedObjects is what rebuild spec s keeps through the rebuild: every view
// and trigger, and every index of the table its declaration does not carry.
func savedObjects(ctx context.Context, q execQuerier, s *rebuildSpec) ([]schemaObject, error) {
	rows, err := q.QueryContext(ctx, savedObjectsQuery, s.table)
	if err != nil {
		return nil, fmt.Errorf("migrate: reading what the rebuild of %s keeps: %w", s.table, err)
	}
	var out []schemaObject
	for rows.Next() {
		var o schemaObject
		if err := rows.Scan(&o.kind, &o.name, &o.sql); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if o.kind == "index" && slices.Contains(s.declaredIndexes, o.name) {
			continue
		}
		out = append(out, o)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("migrate: reading what the rebuild of %s keeps: %w", s.table, err)
	}
	return out, nil
}

// tableColumns is every column of table, hidden and generated ones included.
func tableColumns(ctx context.Context, q execQuerier, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT name FROM pragma_table_xinfo(?)", table)
	if err != nil {
		return nil, fmt.Errorf("migrate: reading the columns of %s: %w", table, err)
	}
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, n)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// foreignKeyViolations counts the rows PRAGMA foreign_key_check reports, by
// the table holding them and the table they reference. A row is not named by
// its rowid, which a rebuild may renumber, so a rebuild is judged by whether
// it added to a count.
func foreignKeyViolations(ctx context.Context, q execQuerier) (map[string]int, error) {
	rows, err := q.QueryContext(ctx, "SELECT \"table\", parent FROM pragma_foreign_key_check")
	if err != nil {
		return nil, fmt.Errorf("migrate: PRAGMA foreign_key_check: %w", err)
	}
	out := map[string]int{}
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out[child+"\x00"+parent]++
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// quoteSQLite is a name as SQLite reads it, in double quotes.
func quoteSQLite(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
