package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ubgo/sqlb"
)

// Moving onto the central ledger. An application whose tables were made by
// numbered migrations has their rows in a ledger already: in the central
// table itself, written by Ledger.Apply under the owner, or in a table of a
// library's own. Once the application declares its tables and stops listing
// the migrations, Auto would judge every one of those rows a migration a
// newer release ran and refuse to start (ErrUnknownMigration). AdoptLedger
// turns them into baseline rows, which record that the migration ran and are
// never judged unknown, so the definitions take over from the history
// without anything running again (spec 10.6, decision A9).

// LegacyLedger is one ledger AdoptLedger takes rows from, and the owner it
// records them under.
type LegacyLedger struct {
	// Table is the ledger table the rows are read from, a table
	// Ledger.Apply wrote or one with the same four columns, owner, name,
	// checksum and applied_at. It is only read, never written or dropped,
	// so an older release that still reads it finds it complete up to the
	// day of the move. A table that is not there has nothing to adopt,
	// which is a fresh install. Empty means the central ledger itself: the
	// owner's migration rows there are converted to baseline rows in place.
	Table string
	// Owner is the owner the adopted rows are recorded under, the owner of
	// the contribution that now declares the tables; in place, the owner
	// whose rows are converted. Required.
	Owner string
	// Translate turns a row of Table into the row the central ledger
	// records, for a ledger whose rows are not what Ledger.Apply writes: an
	// owner named otherwise, a checksum of another algorithm, applied_at in
	// another layout. It returns the row with the owner the contribution
	// has, the checksum Checksum gives the migration's script and applied_at
	// in RFC 3339, and should verify the old checksum against the old
	// algorithm while the old scripts still exist, since after the adoption
	// a baseline row is never verified again. A row it gives another owner
	// is not adopted under this LegacyLedger, which is how one table that
	// holds several owners' rows is adopted by one LegacyLedger per owner.
	// An error stops the adoption, and nothing is recorded. Nil takes every
	// row of Owner as it is. It applies only to a Table; in place the rows
	// are already the central ledger's own.
	Translate func(LegacyRow) (LegacyRow, error)
}

// LegacyRow is one row of a legacy ledger, the four columns every ledger
// table has, as text: what Translate is handed and returns.
type LegacyRow struct {
	Owner, Name, Checksum string
	// AppliedAt is the applied_at text. Handed to Translate it is as the
	// source table holds it; returned, and for a row taken as it is, it must
	// be RFC 3339, the layout the central ledger writes.
	AppliedAt string
}

// AdoptedRow is one row AdoptLedger recorded as a baseline: the migration's
// owner, name and checksum, when it ran, and where the row came from.
type AdoptedRow struct {
	Owner, Name, Checksum string
	// AppliedAt is when the migration ran, as its ledger recorded it.
	AppliedAt time.Time
	// From is the table the row was copied from, empty for a row converted
	// in place.
	From string
}

// errBadLegacyLedger is a LegacyLedger AdoptLedger cannot act on: no owner, a
// Translate with nothing to translate, or the central ledger named as a
// table to copy from.
var errBadLegacyLedger = errors.New("migrate: a LegacyLedger that cannot be adopted")

// The detail a baseline row records: where it came from.
const (
	adoptedInPlace   = "adopted in place"
	adoptedFromTable = "adopted from "
)

// AdoptLedger records the migrations an application's old ledgers say ran as
// baseline rows of the central ledger cfg names, so that a release which
// declares its tables and no longer lists those migrations starts on the
// database: a baseline row counts as applied for a migration of the same name
// and is never judged unknown, by Auto or by a Ledger made with
// RefuseUnknown. It returns every row it recorded, in the order of from,
// and an empty list when there was nothing left to adopt, so the
// application's start path calls it on every start, before Auto.
//
// A LegacyLedger with a Table copies that table's rows, each through
// Translate, with their owner, name, checksum and applied_at, as baseline
// rows numbered by the ledger's sequence; the source is only read. A row the
// central ledger already holds with the same checksum is skipped; another
// checksum is ErrChecksumMismatch, and nothing at all is recorded. A
// LegacyLedger with no Table converts the owner's migration rows already in
// the central ledger to baseline rows in place, changing their kind and
// detail and nothing else, so a release that reads the four original columns
// sees the same rows, and the bridge Ledger, which judges only migration rows,
// no longer judges them.
//
// Everything is done under the ledger's lock, in one transaction after the
// ledger is brought to its current shape, so two processes adopting at once
// record each row once, and a run of Auto never sees half an adoption. Each
// LegacyLedger is validated before a connection is used.
func AdoptLedger(ctx context.Context, db *sql.DB, cfg Config, from ...LegacyLedger) ([]AdoptedRow, error) {
	if db == nil {
		return nil, errNoDatabase
	}
	l, err := cfg.ledger()
	if err != nil {
		return nil, err
	}
	for _, f := range from {
		if err := f.valid(l.table.Name); err != nil {
			return nil, err
		}
	}
	conn, err := l.pinConn(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("migrate: a connection for the adoption: %w", err)
	}
	defer func() { _ = conn.Close() }()
	r := newRunner(l, conn, cfg)
	adopted := []AdoptedRow{}
	err = r.hold(ctx, func() error {
		if err := l.upgrade(ctx, conn); err != nil {
			return err
		}
		return l.inTxUnderLock(ctx, conn, func(tx txn) error {
			var err error
			adopted, err = l.adoptLegacy(ctx, tx, from, r.appliedBy)
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	return adopted, nil
}

// valid refuses a LegacyLedger with no owner, one that translates rows in
// place, where there are none to translate, and one that names the central
// ledger as its table, which is almost always meant as in place and would
// skip every row without converting any.
func (f LegacyLedger) valid(ledger string) error {
	switch {
	case f.Owner == "":
		return fmt.Errorf("%w: table %q names no Owner", errBadLegacyLedger, f.Table)
	case f.Table == "" && f.Translate != nil:
		return fmt.Errorf("%w: %s: Translate is for rows copied from another table; in place the rows are already the ledger's own", errBadLegacyLedger, f.Owner)
	case f.Table == ledger:
		return fmt.Errorf("%w: %s: %q is the ledger itself; leave Table empty to adopt the owner's rows in place", errBadLegacyLedger, f.Owner, f.Table)
	}
	return nil
}

// inTxUnderLock runs fn in one transaction on conn under the ledger's lock: a
// TxLocker's is taken as the transaction's first statement, and a plain
// Locker's is already held on conn by the caller, as Auto holds it for a run.
func (l Ledger) inTxUnderLock(ctx context.Context, conn *sql.Conn, fn func(tx txn) error) error {
	if tl, ok := l.lock.(TxLocker); ok {
		return l.inLockedTx(ctx, conn, tl, fn)
	}
	tx, err := l.beginner()(ctx, conn)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// adoptLegacy is AdoptLedger's work inside its transaction: the central ledger
// read once, then each LegacyLedger in order, every row recorded or
// converted judged against what the ledger holds by then.
func (l Ledger) adoptLegacy(ctx context.Context, tx txn, from []LegacyLedger, appliedBy string) ([]AdoptedRow, error) {
	rows, err := l.rows(ctx, tx)
	if err != nil {
		return nil, err
	}
	held := make(map[[2]string]AppliedMigration, len(rows))
	seq := int64(0)
	for _, r := range rows {
		held[[2]string{r.Owner, r.Name}] = r
		seq = max(seq, r.Seq)
	}
	out := []AdoptedRow{}
	for _, f := range from {
		var got []AdoptedRow
		if f.Table == "" {
			got, err = l.convertInPlace(ctx, tx, f.Owner, rows)
		} else {
			got, err = l.copyFrom(ctx, tx, f, held, &seq, appliedBy)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	return out, nil
}

// convertInPlace turns owner's migration rows in rows, the central ledger as
// the transaction read it, into baseline rows, oldest first. Only the kind
// and the detail change: the name, checksum, applied_at, seq and generation
// stay, so the ledger's order and every reader of the four original columns
// are unaffected. A row that is already a baseline is left as it is.
func (l Ledger) convertInPlace(ctx context.Context, tx txn, owner string, rows []AppliedMigration) ([]AdoptedRow, error) {
	d := l.dialect
	update := "UPDATE " + l.table.Qualified(d) + " SET " + d.QuoteIdent(colKind) + " = " + d.Placeholder(1) + ", " + d.QuoteIdent(colDetail) + " = " + d.Placeholder(2) +
		" WHERE " + d.QuoteIdent(colOwner) + " = " + d.Placeholder(3) + " AND " + d.QuoteIdent(colName) + " = " + d.Placeholder(4)
	var out []AdoptedRow
	for _, r := range rows {
		if r.Owner != owner || r.Kind != RowMigration {
			continue
		}
		if _, err := tx.ExecContext(ctx, update, string(RowBaseline), adoptedInPlace, r.Owner, r.Name); err != nil {
			return nil, fmt.Errorf("migrate: adopting %s/%s in place in the ledger %s: %w", r.Owner, r.Name, l.table.Name, err)
		}
		out = append(out, AdoptedRow{Owner: r.Owner, Name: r.Name, Checksum: r.Checksum, AppliedAt: r.AppliedAt})
	}
	return out, nil
}

// copyFrom records f.Table's rows of f.Owner, through f.Translate, as
// baseline rows at the sequence numbers after *seq, oldest first, and moves
// *seq on. held is every row the central ledger holds, which the copied rows
// join, so a row two sources both hold is judged against the first one's.
func (l Ledger) copyFrom(ctx context.Context, tx txn, f LegacyLedger, held map[[2]string]AppliedMigration, seq *int64, appliedBy string) ([]AdoptedRow, error) {
	source := Ledger{dialect: l.dialect, table: sqlb.Table{Name: f.Table}}
	there, err := source.exists(ctx, tx)
	if err != nil || !there {
		return nil, err
	}
	legacy, err := source.legacyRows(ctx, tx)
	if err != nil {
		return nil, err
	}
	var out []AdoptedRow
	for _, row := range legacy {
		a, ok, err := f.adoptable(row)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		k := [2]string{a.Owner, a.Name}
		if prev, there := held[k]; there {
			if prev.Checksum != a.Checksum {
				return nil, fmt.Errorf("%w: %s/%s: the ledger %s records checksum %s and %s holds %s; nothing was adopted",
					ErrChecksumMismatch, a.Owner, a.Name, l.table.Name, prev.Checksum, f.Table, a.Checksum)
			}
			continue
		}
		held[k] = AppliedMigration{Owner: a.Owner, Name: a.Name, Checksum: a.Checksum, AppliedAt: a.AppliedAt, Kind: RowBaseline}
		out = append(out, a)
	}
	slices.SortStableFunc(out, func(x, y AdoptedRow) int {
		if c := x.AppliedAt.Compare(y.AppliedAt); c != 0 {
			return c
		}
		return strings.Compare(x.Name, y.Name)
	})
	for _, a := range out {
		*seq++
		if err := l.recordBaseline(ctx, tx, a, *seq, appliedBy); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// adoptable is row as f records it, and whether f records it at all: through
// Translate when there is one, kept only when its owner is f.Owner, and
// refused when it is not a row the central ledger can hold.
func (f LegacyLedger) adoptable(row LegacyRow) (AdoptedRow, bool, error) {
	if f.Translate != nil {
		t, err := f.Translate(row)
		if err != nil {
			return AdoptedRow{}, false, fmt.Errorf("migrate: adopting %s: translating %s/%s: %w", f.Table, row.Owner, row.Name, err)
		}
		row = t
	}
	if row.Owner != f.Owner {
		return AdoptedRow{}, false, nil
	}
	if row.Name == "" || row.Checksum == "" {
		return AdoptedRow{}, false, fmt.Errorf("%w: adopting %s: a row of %s with name %q and checksum %q", ErrBadMigration, f.Table, row.Owner, row.Name, row.Checksum)
	}
	at, err := time.Parse(time.RFC3339Nano, row.AppliedAt)
	if err != nil {
		return AdoptedRow{}, false, fmt.Errorf("migrate: adopting %s: %s/%s: applied_at %q is not RFC 3339; a ledger that writes another layout needs a Translate: %w", f.Table, row.Owner, row.Name, row.AppliedAt, err)
	}
	return AdoptedRow{Owner: row.Owner, Name: row.Name, Checksum: row.Checksum, AppliedAt: at.UTC(), From: f.Table}, true, nil
}

// legacyRows reads every row of the ledger table l names through its four
// original columns, as text, in no particular order.
func (l Ledger) legacyRows(ctx context.Context, q execQuerier) ([]LegacyRow, error) {
	d := l.dialect
	rows, err := q.QueryContext(ctx, "SELECT "+strings.Join([]string{d.QuoteIdent(colOwner), d.QuoteIdent(colName), d.QuoteIdent(colChecksum), d.QuoteIdent(colAppliedAt)}, ", ")+
		" FROM "+l.table.Qualified(d))
	if err != nil {
		return nil, fmt.Errorf("migrate: reading the ledger %s: %w", l.table.Name, err)
	}
	var out []LegacyRow
	for rows.Next() {
		var r LegacyRow
		if err = rows.Scan(&r.Owner, &r.Name, &r.Checksum, &r.AppliedAt); err != nil {
			break
		}
		out = append(out, r)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("migrate: reading the ledger %s: %w", l.table.Name, err)
	}
	return out, nil
}

// recordBaseline writes a as a baseline row at seq: no generation, since the
// row was not written under one, and the table it came from as its detail.
func (l Ledger) recordBaseline(ctx context.Context, tx txn, a AdoptedRow, seq int64, appliedBy string) error {
	d := l.dialect
	cols := []string{colOwner, colName, colChecksum, colAppliedAt, colSeq, colKind, colDetail, colAppliedBy}
	quoted := make([]string, len(cols))
	marks := make([]string, len(cols))
	for i, col := range cols {
		quoted[i] = d.QuoteIdent(col)
		marks[i] = d.Placeholder(i + 1)
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO "+l.table.Qualified(d)+" ("+strings.Join(quoted, ", ")+") VALUES ("+strings.Join(marks, ", ")+")",
		a.Owner, a.Name, a.Checksum, a.AppliedAt.Format(appliedAtLayout), seq, string(RowBaseline), adoptedFromTable+a.From, nullable(appliedBy))
	if err != nil {
		return fmt.Errorf("migrate: adopting %s/%s from %s into the ledger %s: %w", a.Owner, a.Name, a.From, l.table.Name, err)
	}
	return nil
}
