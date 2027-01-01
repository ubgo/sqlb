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
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Moving onto the central ledger. An application whose tables were made by
// numbered migrations has their rows in a ledger already: in the central
// table itself, written by Ledger.Apply under the owner, or in a table of a
// library's own. Once the application declares its tables and stops listing
// the migrations, Auto would judge every one of those rows a migration a
// newer release ran and refuse to start (ErrUnknownMigration). Adopting turns
// them into baseline rows, which record that the migration ran and are never
// judged unknown, so the definitions take over from the history without
// anything running again (spec 10.6, decision A9).
//
// The application names its old ledgers once, in Config.Legacy, and every
// call reads them there. Planning (PlanDB, Check, Inspect, a dry run) counts
// the rows they would adopt as baseline already and writes nothing, so a
// status gate run before the first migration passes on the database the
// numbered migrations made; Inspect lists those rows, which is the
// adoption's dry run. Auto adopts them, owner by owner, before it changes
// anything else for the owner. AdoptLedger is the same adoption alone.

// LegacyLedger is one old ledger whose rows are adopted, and the owner they
// are recorded under: an entry of Config.Legacy.
type LegacyLedger struct {
	// Table is the ledger table the rows are read from, a table
	// Ledger.Apply wrote or one with the same four columns, owner, name,
	// checksum and applied_at. It is only read, never written or dropped,
	// so an older release that still reads it finds it complete up to the
	// day of the move. A table that is not there has nothing to adopt,
	// which is a fresh install. Empty means the central ledger itself: the
	// owner's migration rows there are converted to baseline rows in place.
	Table string
	// Schema is the schema Table is in: on Postgres a schema, on MySQL a
	// database. Empty is where an unqualified name resolves, the search path
	// on Postgres and the connection's database on MySQL. It is how an old
	// ledger kept beside a library's tables in a schema of their own is
	// adopted by a central ledger anywhere, LedgerConfig.Schema's included.
	// Only with a Table, since in place the rows are the central ledger's,
	// and refused on SQLite, which has no schemas. The same schema and table
	// as the central ledger is refused as the ledger itself; an unqualified
	// Table beside a ledger in a schema is taken as another table, which it
	// is unless the search path leads to that schema.
	Schema string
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
	// Known is the numbered migrations this release knows the old ledger
	// may hold, each with its script as it ran: the list the module deleted
	// from Contribution.Migrations when it switched. Optional; empty adopts
	// every row of Owner, as without it.
	//
	// Given, only rows named in Known are adopted, and each one's checksum
	// is compared with Checksum(m.Script) when it is adopted, once: a row
	// recorded with another checksum is ErrChecksumMismatch, and nothing of
	// the owner is adopted. Any other migration row of Owner is not adopted
	// but reported as a migration a newer release ran, as Auto reports one
	// the release does not list (OwnerStatus.Unknown, ErrUnknownMigration):
	// a numbered migration from a release newer than the switch is seen, not
	// silently turned into history. In place such a row stays a migration
	// row, judged as one; from a Table it is reported the same way, and one
	// Contribution.Migrations lists is refused, since the central ledger
	// does not record it and Auto would run it again: add it to Known.
	//
	// Known also tells DoneBy and IsMigration which names the owner had, so
	// a misspelt name is refused at validation, before any read, and an
	// IsMigration database missing the migration is known to be older than
	// it. Every LegacyLedger of one owner gives Known or none does, and a
	// name two of them list has one script. A Migration's Owner is empty or
	// Owner.
	Known []Migration
	// Lock is the lock the releases that wrote this ledger took around
	// their migrations, when it is not the central ledger's own: a module's
	// numbered releases locked under a name of their own, and one of them
	// starting beside the first release that runs Auto would otherwise
	// migrate the same tables at the same moment (on MySQL, whose DDL
	// commits as it runs, one of the two then fails on a table the other
	// just made). Every run that takes the ledger's lock (Auto, AdoptLedger)
	// also takes this one, after the ledger's and in the order of
	// Config.Legacy, and holds it as long, so the two releases exclude each
	// other; taking it costs one lock per run, so keep it while a release
	// that takes it may still start. NewLock builds it from the engine as
	// for the ledger: on Postgres Name's advisory key, on MySQL GET_LOCK's
	// Name, on SQLite the table Name + "_lock"; a Locker of the
	// application's own takes a lock no Name spells (a MySQL name derived
	// from DATABASE(), say). A zero Wait takes the ledger lock's Wait. The
	// zero LockConfig, and LockNone, take no lock; one that builds the same
	// lock as the ledger's, or as an earlier entry's, is taken once (on
	// Postgres one advisory key, whatever its kind). On MySQL the ledger's
	// default lock is its database's own, so a Name equal to the ledger
	// table's is another lock, the server-wide one releases before v0.1.15
	// took, and is taken. With a lock that is
	// not a TxLocker beside a ledger lock that is one, the run holds both
	// for the whole run on its connection, as under LockSession.
	Lock LockConfig
	// Complete keeps this ledger complete for the numbered releases that
	// still read it, so one of them started after Auto finds every
	// migration of Known done and runs none again. Without it, on an
	// install Auto made (or one Auto brought forward from an earlier
	// numbered release) the old ledger records nothing (or not the later
	// migrations), and a numbered release started afterwards, a rollback
	// or a replica still on it, runs those migrations over the tables
	// Auto made: a plain ADD COLUMN fails on the column already there.
	//
	// With it, every run of Auto that leaves the owner as its definitions
	// declare records, before the owner's state row, each migration of
	// Known this ledger does not hold for Owner: in Table, created when it
	// is not there, as the numbered releases wrote it (LegacyCompletion),
	// with a baseline row in the central ledger when that holds none of
	// the name, so the next adoption finds the row recorded and changes
	// nothing; in place, as a baseline row of the central ledger, which
	// the bridge Ledger counts as applied. It is ledger bookkeeping, never
	// pending: OwnerStatus.Completing lists it, Result.Completed what was
	// written, and Check passes without it. AdoptLedger does not complete,
	// since only Auto knows the tables are as declared.
	//
	// Opt in only when the contribution makes everything Known did: its
	// definitions as the last numbered release left the tables (or later),
	// its data work as Once statements marked IsMigration. It needs Known,
	// and a database whose ledger was complete already is left as it is.
	Complete *LegacyCompletion
}

// LegacyCompletion is how Auto writes into a legacy ledger table the rows
// the numbered releases would have written (LegacyLedger.Complete): the row
// for a migration, and the table when it is not there. Its zero value is
// right for a table Ledger.Apply wrote under Owner with no Translate, and
// for a LegacyLedger in place, which writes only central ledger rows.
type LegacyCompletion struct {
	// Row is the row a numbered release wrote in Table for m, had m run at
	// at: the owner those releases recorded, their checksum of m's script
	// and applied_at in their layout. LegacyLedger.Translate must turn it
	// back into the row Owner, m.Name, Checksum(m.Script) at the same
	// second, which validation checks for every migration of Known before
	// a connection is used, so a Row that is not Translate's inverse is
	// refused rather than written. Nil writes the row Ledger.Apply writes,
	// Owner and Checksum(m.Script) at at in RFC 3339, which is the inverse
	// only with no Translate: a LegacyLedger with a Translate and no Row
	// is refused. Only for a Table.
	Row func(m Migration, at time.Time) (LegacyRow, error)
	// Create is the statements that create Table as the numbered releases
	// created it, run in order, under the lock, when Table is not there.
	// Empty creates it as Ledger.Apply creates its ledger, which a release
	// whose own runner created the table may not read. Only for a Table.
	Create []string
	// Made reports whether the contribution, as this application configures
	// it, makes what migration m made; a migration it does not make is
	// never recorded. It is for a migration only some configurations ran
	// (one a plugin option added): recorded where the option is off, it
	// would tell a numbered release with the option off of a migration it
	// does not list (which RefuseUnknown refuses), though a database that
	// release made would not hold it. Nil makes every migration of Known.
	Made func(m Migration) bool
}

// CompletedRow is one migration row written into a legacy ledger so the
// numbered releases that read it find the migration done: by Auto, keeping
// the ledger complete (LegacyLedger.Complete), or by SplitLedger, writing it
// back from the central ledger. The owner and name, and the table the row
// was written into.
type CompletedRow struct {
	Owner, Name string
	// Into is the table the row was written into, schema-qualified when
	// its LegacyLedger names a schema; empty for a LegacyLedger in place,
	// whose row is a baseline row of the central ledger.
	Into string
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
	// From is the table the row was copied from, schema-qualified when its
	// LegacyLedger names a schema, empty for a row converted in place.
	From string
}

// errBadLegacyLedger is a LegacyLedger AdoptLedger cannot act on: no owner, a
// schema with no table or on SQLite, a Translate with nothing to translate,
// or the central ledger named as a table to copy from.
var errBadLegacyLedger error = invalid("migrate: a LegacyLedger that cannot be adopted")

// The detail a baseline row records: where it came from.
const (
	adoptedInPlace   = "adopted in place"
	adoptedFromTable = "adopted from "
)

// AdoptLedger records the migrations the old ledgers in cfg.Legacy say ran as
// baseline rows of the central ledger cfg names, the adoption Auto makes
// owner by owner before it changes anything, made here alone and for every
// LegacyLedger at once: for a release job that adopts as a step of its own,
// or a test that adopts before it compares. A baseline row counts as applied
// for a migration of the same name and is never judged unknown, by Auto or
// by a Ledger made with RefuseUnknown. It returns every row it recorded, in
// the order of cfg.Legacy, and an empty list when there was nothing left to
// adopt, so calling it again is harmless.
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
func AdoptLedger(ctx context.Context, db *sql.DB, cfg Config) ([]AdoptedRow, error) {
	if db == nil {
		return nil, errNoDatabase
	}
	l, err := cfg.ledger()
	if err != nil {
		return nil, err
	}
	if err := validLegacyLedgers(cfg.Legacy, l); err != nil {
		return nil, err
	}
	l, conn, err := l.runConn(ctx, db)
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
		adopted, err = l.adoptInTx(ctx, conn, cfg.Legacy, r.appliedBy)
		return err
	})
	if err != nil {
		return nil, err
	}
	return adopted, nil
}

// adoptInTx records what from would adopt, judged against the ledger as it is
// under the lock, in one transaction on conn: what AdoptLedger does for every
// LegacyLedger and Auto for one owner's. The ledger table must already have
// its current shape.
func (l Ledger) adoptInTx(ctx context.Context, conn *sql.Conn, from []LegacyLedger, appliedBy string) ([]AdoptedRow, error) {
	adopted := []AdoptedRow{}
	err := l.inTxUnderLock(ctx, conn, func(tx txn) error {
		rows, err := l.rows(ctx, tx)
		if err != nil {
			return err
		}
		sources, err := l.readLegacy(ctx, tx, from)
		if err != nil {
			return err
		}
		if adopted, _, err = adoption(rows, sources); err != nil {
			return err
		}
		return l.recordAdoption(ctx, tx, rows, adopted, appliedBy)
	})
	if err != nil {
		return nil, err
	}
	return adopted, nil
}

// source is the table f copies from in a message or an AdoptedRow,
// schema-qualified when f names a schema; empty in place.
func (f LegacyLedger) source() string { return ddl.RefTableName(f.Schema, f.Table) }

// valid refuses a LegacyLedger with no owner, one that names a schema but no
// table (in place has no schema of its own) or a schema on SQLite, one that
// translates rows in place, where there are none to translate, and one that
// names the central ledger as its table, in the same schema, which is almost
// always meant as in place and would skip every row without converting any.
func (f LegacyLedger) valid(ledger Ledger) error {
	switch {
	case f.Owner == "":
		return fmt.Errorf("%w: table %q names no Owner", errBadLegacyLedger, f.source())
	case f.Table == "" && f.Schema != "":
		return fmt.Errorf("%w: %s: Schema %q names no Table; in place the rows are the central ledger's own, wherever it is", errBadLegacyLedger, f.Owner, f.Schema)
	case f.Schema != "" && ledger.isSQLite():
		return fmt.Errorf("%w: %s: Schema %q: SQLite has no schemas, so leave it empty there", errBadLegacyLedger, f.Owner, f.Schema)
	case f.Table == "" && f.Translate != nil:
		return fmt.Errorf("%w: %s: Translate is for rows copied from another table; in place the rows are already the ledger's own", errBadLegacyLedger, f.Owner)
	case f.Schema == ledger.table.Schema && f.Table == ledger.table.Name:
		return fmt.Errorf("%w: %s: %q is the ledger itself; leave Table empty to adopt the owner's rows in place", errBadLegacyLedger, f.Owner, f.source())
	}
	seen := map[string]bool{}
	for _, m := range f.Known {
		switch {
		case m.Name == "" || len(m.Script) == 0:
			return fmt.Errorf("%w: %s: Known holds migration %q with no name or no script, which no row can be checked against", errBadLegacyLedger, f.Owner, m.Name)
		case m.Owner != "" && m.Owner != f.Owner:
			return fmt.Errorf("%w: %s: Known holds %s/%s, a migration of another owner", errBadLegacyLedger, f.Owner, m.Owner, m.Name)
		case seen[m.Name]:
			return fmt.Errorf("%w: %s: Known lists migration %q twice", errBadLegacyLedger, f.Owner, m.Name)
		}
		seen[m.Name] = true
	}
	return f.validCompletion()
}

// completionCheckAt is the instant validation hands LegacyCompletion.Row for
// every migration of Known, whole seconds so a layout without a fraction
// keeps it.
var completionCheckAt = time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)

// validCompletion refuses a Complete that cannot keep the ledger complete:
// one with no Known (no names to record), a Row or Create in place (there is
// no table to write), a Translate with no Row (the row to write is unknown),
// and a Row whose row Translate does not turn back into the central ledger's
// row for the migration at the same instant, checked for every migration of
// Known, so the next adoption of a written row would be refused or would
// record something else.
func (f LegacyLedger) validCompletion() error {
	c := f.Complete
	switch {
	case c == nil:
		return nil
	case len(f.Known) == 0:
		return fmt.Errorf("%w: %s: Complete needs Known, the numbered migrations to record", errBadLegacyLedger, f.Owner)
	case f.Table == "" && (c.Row != nil || len(c.Create) > 0):
		return fmt.Errorf("%w: %s: Complete's Row and Create are for a Table; in place the rows are the central ledger's own", errBadLegacyLedger, f.Owner)
	case f.Table != "" && c.Row == nil && f.Translate != nil:
		return fmt.Errorf("%w: %s: Complete for %s needs a Row: Translate rewrites that table's rows, so the row to write there is not the central ledger's", errBadLegacyLedger, f.Owner, f.source())
	case f.Table == "":
		return nil
	}
	for _, m := range f.Known {
		row, err := f.completionRow(m, completionCheckAt)
		if err != nil {
			return fmt.Errorf("%w: %s: Complete's Row for %q: %v", errBadLegacyLedger, f.Owner, m.Name, err)
		}
		a, ok, err := f.adoptable(row)
		switch {
		case err != nil:
			return fmt.Errorf("%w: %s: Complete's Row for %q is refused by its own adoption: %v", errBadLegacyLedger, f.Owner, m.Name, err)
		case !ok || a.Name != m.Name || a.Checksum != Checksum(m.Script) || !a.AppliedAt.Equal(completionCheckAt):
			return fmt.Errorf("%w: %s: Complete's Row for %q gives %+v, which adopts as %s/%s with checksum %s at %s, not %s/%s with checksum %s at %s: Row must be Translate's inverse",
				errBadLegacyLedger, f.Owner, m.Name, row, a.Owner, a.Name, a.Checksum, a.AppliedAt.Format(time.RFC3339), f.Owner, m.Name, Checksum(m.Script), completionCheckAt.Format(time.RFC3339))
		}
	}
	return nil
}

// completionRow is the row f.Complete writes in f.Table for m at at:
// LegacyCompletion.Row's, or the row Ledger.Apply writes.
func (f LegacyLedger) completionRow(m Migration, at time.Time) (LegacyRow, error) {
	if f.Complete.Row != nil {
		return f.Complete.Row(m, at)
	}
	return LegacyRow{Owner: f.Owner, Name: m.Name, Checksum: Checksum(m.Script), AppliedAt: at.UTC().Format(appliedAtLayout)}, nil
}

// validLegacyLedgers refuses what each LegacyLedger refuses (valid), and
// owners whose entries disagree on Known: one gives Known and another does
// not, which would leave the owner's history half known, or two give one
// name different scripts. Every caller that reads Config.Legacy runs it
// before a connection is used.
func validLegacyLedgers(legacy []LegacyLedger, ledger Ledger) error {
	for _, f := range legacy {
		if err := f.valid(ledger); err != nil {
			return err
		}
	}
	giving := map[string]int{}
	entries := map[string]int{}
	sums := map[[2]string]string{}
	for _, f := range legacy {
		entries[f.Owner]++
		if len(f.Known) > 0 {
			giving[f.Owner]++
		}
		for _, m := range f.Known {
			k, sum := [2]string{f.Owner, m.Name}, Checksum(m.Script)
			if prev, ok := sums[k]; ok && prev != sum {
				return fmt.Errorf("%w: %s: two entries of Config.Legacy list migration %q in Known with different scripts", errBadLegacyLedger, f.Owner, m.Name)
			}
			sums[k] = sum
		}
	}
	for _, f := range legacy {
		if n := giving[f.Owner]; n > 0 && n != entries[f.Owner] {
			return fmt.Errorf("%w: %s: one entry of Config.Legacy gives Known and another does not; give every entry of the owner the same Known, or none", errBadLegacyLedger, f.Owner)
		}
	}
	return nil
}

// knownOf is the checksum of every migration the LegacyLedgers in legacy
// list in Known, by owner and name; an owner whose entries give no Known has
// no entry. validLegacyLedgers has refused a name with two scripts.
func knownOf(legacy []LegacyLedger) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, f := range legacy {
		for _, m := range f.Known {
			if out[f.Owner] == nil {
				out[f.Owner] = map[string]string{}
			}
			out[f.Owner][m.Name] = Checksum(m.Script)
		}
	}
	return out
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

// legacySource is one LegacyLedger with the rows its Table held when it was
// read: none in place, where the rows are the central ledger's own, and none
// for a table that is not there, which there says.
type legacySource struct {
	f    LegacyLedger
	rows []LegacyRow
	// there is whether Table is there; false in place.
	there bool
}

// readLegacy reads the rows of each LegacyLedger's Table on q, in the order
// of from: everything adoption needs from the database besides the central
// ledger, read in the caller's transaction so the two are one moment.
func (l Ledger) readLegacy(ctx context.Context, q execQuerier, from []LegacyLedger) ([]legacySource, error) {
	out := make([]legacySource, 0, len(from))
	for _, f := range from {
		s := legacySource{f: f}
		if f.Table != "" {
			source := Ledger{dialect: l.dialect, table: sqlb.Table{Schema: f.Schema, Name: f.Table}}
			there, err := source.exists(ctx, q)
			if err != nil {
				return nil, err
			}
			s.there = there
			if there {
				if s.rows, err = source.legacyRows(ctx, q); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// adoption is what adopting sources would record, judged against rows, the
// central ledger's every row, in the order of sources: each in-place source's
// owner's migration rows, oldest first, and each table's rows of its owner,
// by when they ran. A row converted or copied joins what the ledger holds, so
// a row two sources both hold is judged against the first one's. It reads
// nothing and writes nothing: planning calls it to count the rows as baseline
// before they are, and adoptInTx to know what to record. Its error is a
// refusal of the adoption, ErrChecksumMismatch, a Translate's error or a row
// the ledger cannot hold, and nothing of it may be recorded.
//
// An owner whose entries give Known has only the rows Known names adopted,
// each checked against Known's checksum as it is adopted; a row the ledger
// already holds was adopted before and is not checked again. newer is every
// row of a source Table that Known does not name and the ledger does not
// hold, as a migration row: what a newer release ran, which the plan
// reports. A row in place that Known does not name is not in newer: it stays
// a migration row of the ledger, and the plan judges it as one.
func adoption(rows []AppliedMigration, sources []legacySource) (adopted []AdoptedRow, newer []AppliedMigration, err error) {
	held := make(map[[2]string]AppliedMigration, len(rows))
	for _, r := range rows {
		held[[2]string{r.Owner, r.Name}] = r
	}
	var legacy []LegacyLedger
	for _, s := range sources {
		legacy = append(legacy, s.f)
	}
	known := knownOf(legacy)
	// mismatch is ErrChecksumMismatch for a row recorded with sum whose
	// migration Known lists with another script.
	mismatch := func(owner, name, where, sum string) error {
		return fmt.Errorf("%w: %s/%s: %s records checksum %s and LegacyLedger.Known's script has %s; nothing was adopted",
			ErrChecksumMismatch, owner, name, where, sum, known[owner][name])
	}
	out := []AdoptedRow{}
	reported := map[[2]string]bool{}
	for _, s := range sources {
		ks := known[s.f.Owner]
		if s.f.Table == "" {
			for _, r := range rows {
				k := [2]string{r.Owner, r.Name}
				if r.Owner != s.f.Owner || held[k].Kind != RowMigration {
					continue
				}
				if ks != nil {
					sum, ok := ks[r.Name]
					if !ok {
						continue
					}
					if sum != r.Checksum {
						return nil, nil, mismatch(r.Owner, r.Name, "the central ledger", r.Checksum)
					}
				}
				r.Kind = RowBaseline
				held[k] = r
				out = append(out, AdoptedRow{Owner: r.Owner, Name: r.Name, Checksum: r.Checksum, AppliedAt: r.AppliedAt})
			}
			continue
		}
		var copied []AdoptedRow
		for _, row := range s.rows {
			a, ok, err := s.f.adoptable(row)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				continue
			}
			k := [2]string{a.Owner, a.Name}
			if prev, there := held[k]; there {
				if prev.Checksum != a.Checksum {
					return nil, nil, fmt.Errorf("%w: %s/%s: the central ledger records checksum %s and %s holds %s; nothing was adopted",
						ErrChecksumMismatch, a.Owner, a.Name, prev.Checksum, s.f.source(), a.Checksum)
				}
				continue
			}
			if ks != nil {
				sum, ok := ks[a.Name]
				if !ok {
					if !reported[k] {
						reported[k] = true
						newer = append(newer, AppliedMigration{Owner: a.Owner, Name: a.Name, Checksum: a.Checksum, AppliedAt: a.AppliedAt, Kind: RowMigration,
							Detail: "in " + s.f.source() + ", not adopted: LegacyLedger.Known does not list it"})
					}
					continue
				}
				if sum != a.Checksum {
					return nil, nil, mismatch(a.Owner, a.Name, s.f.source(), a.Checksum)
				}
			}
			held[k] = AppliedMigration{Owner: a.Owner, Name: a.Name, Checksum: a.Checksum, AppliedAt: a.AppliedAt, Kind: RowBaseline}
			copied = append(copied, a)
		}
		slices.SortStableFunc(copied, func(x, y AdoptedRow) int {
			if c := x.AppliedAt.Compare(y.AppliedAt); c != 0 {
				return c
			}
			return strings.Compare(x.Name, y.Name)
		})
		out = append(out, copied...)
	}
	return out, newer, nil
}

// asAdopted is rows as they read once adopted is recorded: each row converted
// in place a baseline, and each copied row a baseline row after them. What a
// plan judges the owner's history by while the adoption is still to be made.
func asAdopted(rows []AppliedMigration, adopted []AdoptedRow) []AppliedMigration {
	inPlace := map[[2]string]bool{}
	out := slices.Clone(rows)
	for _, a := range adopted {
		if a.From == "" {
			inPlace[[2]string{a.Owner, a.Name}] = true
			continue
		}
		out = append(out, AppliedMigration{Owner: a.Owner, Name: a.Name, Checksum: a.Checksum, AppliedAt: a.AppliedAt, Kind: RowBaseline, Detail: adoptedFromTable + a.From})
	}
	for i := range out[:len(rows)] {
		if inPlace[[2]string{out[i].Owner, out[i].Name}] {
			out[i].Kind, out[i].Detail = RowBaseline, adoptedInPlace
		}
	}
	return out
}

// recordAdoption writes adopted, as adoption judged it against rows, in tx:
// a row converted in place changes only its kind and detail, so its name,
// checksum, applied_at, seq and generation stay and the ledger's order and
// every reader of the four original columns are unaffected; a copied row is
// inserted at the next sequence number.
func (l Ledger) recordAdoption(ctx context.Context, tx txn, rows []AppliedMigration, adopted []AdoptedRow, appliedBy string) error {
	d := l.dialect
	update := "UPDATE " + l.relation().Qualified(d) + " SET " + d.QuoteIdent(colKind) + " = " + d.Placeholder(1) + ", " + d.QuoteIdent(colDetail) + " = " + d.Placeholder(2) +
		" WHERE " + d.QuoteIdent(colOwner) + " = " + d.Placeholder(3) + " AND " + d.QuoteIdent(colName) + " = " + d.Placeholder(4)
	seq := fingerprintOf(rows).seq
	for _, a := range adopted {
		if a.From != "" {
			seq++
			if err := l.recordBaseline(ctx, tx, a, seq, appliedBy); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, update, string(RowBaseline), adoptedInPlace, a.Owner, a.Name); err != nil {
			return fmt.Errorf("migrate: adopting %s/%s in place in the ledger %s: %w", a.Owner, a.Name, l.label(), err)
		}
	}
	return nil
}

// adoptable is row as f records it, and whether f records it at all: through
// Translate when there is one, kept only when its owner is f.Owner, and
// refused when it is not a row the central ledger can hold.
func (f LegacyLedger) adoptable(row LegacyRow) (AdoptedRow, bool, error) {
	if f.Translate != nil {
		t, err := f.Translate(row)
		if err != nil {
			return AdoptedRow{}, false, fmt.Errorf("migrate: adopting %s: translating %s/%s: %w", f.source(), row.Owner, row.Name, err)
		}
		row = t
	}
	if row.Owner != f.Owner {
		return AdoptedRow{}, false, nil
	}
	if row.Name == "" || row.Checksum == "" {
		return AdoptedRow{}, false, fmt.Errorf("%w: adopting %s: a row of %s with name %q and checksum %q", ErrBadMigration, f.source(), row.Owner, row.Name, row.Checksum)
	}
	at, err := time.Parse(time.RFC3339Nano, row.AppliedAt)
	if err != nil {
		return AdoptedRow{}, false, fmt.Errorf("migrate: adopting %s: %s/%s: applied_at %q is not RFC 3339; a ledger that writes another layout needs a Translate: %w", f.source(), row.Owner, row.Name, row.AppliedAt, err)
	}
	return AdoptedRow{Owner: row.Owner, Name: row.Name, Checksum: row.Checksum, AppliedAt: at.UTC(), From: f.source()}, true, nil
}

// legacyRows reads every row of the ledger table l names through its four
// original columns, as text, in no particular order. On SQLite it first
// checks the table has the four and refuses one that lacks any, naming them:
// SQLite takes a double-quoted name that is no column as a string literal, so
// SELECT "owner" from a table with no owner column returns the text owner on
// every row instead of failing, and the rows would be adopted under an owner
// called owner. Postgres and MySQL refuse an unknown column themselves.
func (l Ledger) legacyRows(ctx context.Context, q execQuerier) ([]LegacyRow, error) {
	d := l.dialect
	if render.DialectName(d) == render.DialectSQLite {
		present, err := l.presentColumns(ctx, q)
		if err != nil {
			return nil, err
		}
		// SQLite matches a column name in any case, so the check does too.
		folded := map[string]bool{}
		for c := range present {
			folded[strings.ToLower(c)] = true
		}
		var missing []string
		for _, c := range []string{colOwner, colName, colChecksum, colAppliedAt} {
			if !folded[c] {
				missing = append(missing, c)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("migrate: reading the ledger %s: it has no column %s; a legacy ledger has the four columns owner, name, checksum and applied_at", l.label(), strings.Join(missing, ", "))
		}
	}
	rows, err := q.QueryContext(ctx, "SELECT "+strings.Join([]string{d.QuoteIdent(colOwner), d.QuoteIdent(colName), d.QuoteIdent(colChecksum), d.QuoteIdent(colAppliedAt)}, ", ")+
		" FROM "+l.relation().Qualified(d))
	if err != nil {
		return nil, fmt.Errorf("migrate: reading the ledger %s: %w", l.label(), err)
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
		return nil, fmt.Errorf("migrate: reading the ledger %s: %w", l.label(), err)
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
	_, err := tx.ExecContext(ctx, "INSERT INTO "+l.relation().Qualified(d)+" ("+strings.Join(quoted, ", ")+") VALUES ("+strings.Join(marks, ", ")+")",
		a.Owner, a.Name, a.Checksum, a.AppliedAt.Format(appliedAtLayout), seq, string(RowBaseline), adoptedFromTable+a.From, nullable(appliedBy))
	if err != nil {
		return fmt.Errorf("migrate: adopting %s/%s from %s into the ledger %s: %w", a.Owner, a.Name, a.From, l.label(), err)
	}
	return nil
}
