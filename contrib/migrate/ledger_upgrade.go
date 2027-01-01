package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/sqlite"
)

// Bringing the ledger table to its current shape. A database may have no
// ledger, a ledger an earlier release created with the original four
// columns, or one already upgraded, and every release must start on all
// three. So the ledger is never altered by comparing versions: the table is
// created with every column when it is missing, and each column added since
// is added by a statement of its own that the runner skips when the
// catalogue shows the column there. The same statements run on every start,
// which is what makes the upgrade safe to repeat and safe for two processes
// starting at once under the lock; and a start on a ledger already at its
// shape runs no ALTER TABLE at all, so it takes no lock on the table that
// would wait behind a reader.

// createLedger is the ledger table brought to its current shape, what Apply
// and Adopt run before they read it: createTable, then upgradeTable.
func (l Ledger) createLedger() (ddl.Script, error) {
	script, err := l.createTable()
	if err != nil {
		return nil, err
	}
	upgrade, err := l.upgradeTable()
	if err != nil {
		return nil, err
	}
	return append(script, upgrade...), nil
}

// createTable is CREATE TABLE IF NOT EXISTS with every column, the original
// four and every one added since: TableScript. It needs no guard beyond its
// own IF NOT EXISTS, so a script that starts with it runs as plain text on a
// database with no ledger. On a ledger an earlier release created it does
// nothing, and the next start's upgradeTable adds what is missing.
func (l Ledger) createTable() (ddl.Script, error) {
	owner := sqlb.Col[string](l.relation(), colOwner)
	name := sqlb.Col[string](l.relation(), colName)
	cols := append([]ddl.ColumnSpec{
		ddl.Column(owner),
		ddl.Column(name),
		ddl.Column(sqlb.Col[string](l.relation(), colChecksum)),
		ddl.Column(sqlb.Col[string](l.relation(), colAppliedAt)),
	}, l.addedColumns()...)
	switch render.DialectName(l.dialect) {
	case render.DialectPostgres:
		return pg.CreateTable(l.relation()).IfNotExists().Column(cols[0], cols[1:]...).Clause(pg.PrimaryKey(owner, name)).Build()
	case render.DialectMySQL:
		return mysql.CreateTable(l.relation()).IfNotExists().Column(cols[0], cols[1:]...).Clause(mysql.PrimaryKey(owner, name)).Build()
	default:
		return sqlite.CreateTable(l.relation()).IfNotExists().Column(cols[0], cols[1:]...).Clause(sqlite.PrimaryKey(owner, name)).Build()
	}
}

// upgradeTable is one guarded ADD COLUMN per column added since the first
// release, in the order they were added, each skipped where the column is
// there. The guard is a catalogue query as the statement's SkipIf on every
// engine, so the ALTER TABLE runs only when its column is missing; that is
// why it runs only where the ledger runs its own statements, which honour
// SkipIf, and is not part of TableScript, whose statements a person may run
// as plain text. Each column is a statement of its own because MySQL commits
// every ALTER TABLE on its own: a start that fails part-way leaves some
// columns added, and the next start adds the rest.
func (l Ledger) upgradeTable() (ddl.Script, error) {
	var script ddl.Script
	for _, c := range l.addedColumns() {
		add, err := l.addColumn(c)
		if err != nil {
			return nil, err
		}
		script = append(script, add...)
	}
	return script, nil
}

// addedColumns are the columns added to the ledger after its first release,
// in the order they were added, every one nullable so the rows written before
// it stay valid. MySQL's text spelling is VARCHAR(255), too short for a
// state's encoding or a change's description, so those two are MEDIUMTEXT
// there, which holds 16 MB; the other engines' text has no length.
func (l Ledger) addedColumns() []ddl.ColumnSpec {
	detail := ddl.Column(sqlb.Col[*string](l.relation(), colDetail))
	state := ddl.Column(sqlb.Col[*string](l.relation(), colState))
	if render.DialectName(l.dialect) == render.DialectMySQL {
		detail = detail.As(ddl.RawType[*string]("MEDIUMTEXT"))
		state = state.As(ddl.RawType[*string]("MEDIUMTEXT"))
	}
	return []ddl.ColumnSpec{
		ddl.Column(sqlb.Col[*int64](l.relation(), colSeq)),
		ddl.Column(sqlb.Col[*string](l.relation(), colKind)),
		ddl.Column(sqlb.Col[*int64](l.relation(), colGeneration)),
		ddl.Column(sqlb.Col[*string](l.relation(), colEffect)),
		detail,
		ddl.Column(sqlb.Col[*string](l.relation(), colAppliedBy)),
		state,
	}
}

// addColumn is the guarded statement that adds c to the ledger table unless
// the table has it: the ALTER TABLE, with a SkipIf query that finds c in the
// catalogue. On Postgres the guard is what keeps a start off the table's
// ACCESS EXCLUSIVE lock, which ADD COLUMN takes even when IF NOT EXISTS then
// finds the column, and which would wait behind any transaction still
// reading the ledger, a plan's snapshot among them; to_regclass takes no
// lock. The statement keeps IF NOT EXISTS there, which costs nothing and
// leaves no error for two processes that lock under different keys and both
// find the column missing.
func (l Ledger) addColumn(c ddl.ColumnSpec) (ddl.Script, error) {
	var script ddl.Script
	var err error
	a := sqlb.NewInlineArgs(l.dialect)
	var guard string
	switch render.DialectName(l.dialect) {
	case render.DialectPostgres:
		script, err = pg.AlterTable(l.relation()).Clause(pg.AddColumnIfNotExists(c)).Build()
		guard = "SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid = to_regclass(" + a.Literal(l.relation().Qualified(l.dialect)) + ") AND attname = " + a.Literal(c.ColumnName()) + " AND NOT attisdropped"
	case render.DialectMySQL:
		script, err = mysql.AlterTable(l.relation()).Action(ddl.AddColumn(c)).Build()
		db := "DATABASE()"
		if l.table.Schema != "" {
			db = a.Literal(l.table.Schema)
		}
		guard = "SELECT 1 FROM information_schema.columns WHERE table_schema = " + db + " AND table_name = " + a.Literal(l.table.Name) + " AND column_name = " + a.Literal(c.ColumnName())
	default:
		script, err = sqlite.AlterTable(l.relation()).Action(ddl.AddColumn(c)).Build()
		guard = "SELECT 1 FROM pragma_table_info(" + a.Literal(l.table.Name) + ") WHERE name = " + a.Literal(c.ColumnName())
	}
	if err = errors.Join(err, a.Err()); err != nil {
		return nil, fmt.Errorf("migrate: the ledger's column %s: %w", c.ColumnName(), err)
	}
	for i := range script {
		script[i].SkipIf = guard
	}
	return script, nil
}

// presentColumns reads from the catalogue which columns the ledger table has.
// A read selects a column added after the first release only where the table
// has it, because Applied and Status take no lock and change nothing, so they
// may meet a ledger an earlier release created that no newer release has
// upgraded yet; and on MySQL a start that failed part-way may have added only
// some. A table that is not there has no columns.
func (l Ledger) presentColumns(ctx context.Context, q execQuerier) (map[string]bool, error) {
	var query string
	var args []any
	switch render.DialectName(l.dialect) {
	case render.DialectPostgres:
		query = "SELECT attname FROM pg_catalog.pg_attribute WHERE attrelid = to_regclass($1) AND attnum > 0 AND NOT attisdropped"
		args = []any{l.relation().Qualified(l.dialect)}
	case render.DialectMySQL:
		query = "SELECT column_name FROM information_schema.columns WHERE table_schema = " + mysqlLedgerSchema + " AND table_name = ?"
		args = []any{l.table.Schema, l.table.Name}
	default:
		query = "SELECT name FROM pragma_table_info(?)"
		args = []any{l.table.Name}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("migrate: the ledger %s's columns: %w", l.label(), err)
	}
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, errors.Join(fmt.Errorf("migrate: the ledger %s's columns: %w", l.label(), err), rows.Close())
		}
		present[name] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("migrate: the ledger %s's columns: %w", l.label(), err)
	}
	return present, nil
}

// upgrade brings the ledger table to its current shape on conn, under the
// ledger's lock: a TxLocker's in a transaction of its own, which runs the
// statements and commits, and a plain Locker's held by the caller for the
// whole run, as Auto holds it. Running it every start is what makes a start
// after a release that added a column find the column there.
func (l Ledger) upgrade(ctx context.Context, conn *sql.Conn) error {
	create, err := l.createLedger()
	if err != nil {
		return err
	}
	if tl, ok := l.lock.(TxLocker); ok {
		err = l.inLockedTx(ctx, conn, tl, func(tx txn) error {
			for _, st := range create {
				if err := run(ctx, tx, st); err != nil {
					return err
				}
			}
			return nil
		})
	} else {
		err = execute(ctx, conn, create, l.beginner())
	}
	if err != nil {
		return fmt.Errorf("migrate: bringing the ledger %s to its current shape: %w", l.label(), err)
	}
	return nil
}
