package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/ubgo/sqlb"
)

// Keeping a legacy ledger complete (LegacyLedger.Complete). A numbered
// release judges the database by its own ledger only. On a database the
// numbered releases made, that ledger is complete and stays so, since
// adoption only reads it; on one Auto made, it records nothing, and on one
// Auto brought forward from an earlier numbered release, not the later
// migrations. A numbered release started there afterwards runs what its
// ledger lacks over the tables Auto made. Completing writes those rows, as
// the numbered releases would have, once Auto has left the owner as its
// definitions declare, so every database reads to the numbered releases as
// the one the last of them left and the switch then adopted.
//
// What is written is a migration row of a kind every Ledger reads (the old
// table's own rows, or a baseline in the central ledger, which the bridge
// counts as applied and never judges), so no older release meets a row kind
// it judges and does not know (A10); it is written before the owner's state
// row, so the state row stays the owner's last (A5). A baseline row it wrote
// says the definitions made the migration, not that it ran, so it never
// counts for a statement's DoneBy or IsMigration (madeByMigration):
// completing changes nothing a statement does.

// madeByDefinitions is the detail of a baseline row completing writes: the
// migration's work is in the database because Auto made the definitions,
// not because the migration ran.
const madeByDefinitions = "made by the definitions; recorded for the numbered releases"

// madeByMigration is the owner's recorded migrations by name, as DoneBy
// and IsMigration judge them: every one but a baseline row completing
// wrote, which records that the definitions made the migration's work, not
// that the migration ran, so a statement marked as its work is judged as
// it would be had completing never written it.
func madeByMigration(recorded map[string]AppliedMigration) map[string]AppliedMigration {
	out := make(map[string]AppliedMigration, len(recorded))
	for name, r := range recorded {
		if r.Kind == RowBaseline && r.Detail == madeByDefinitions {
			continue
		}
		out[name] = r
	}
	return out
}

// completing is one row completion would write: the migration, and the
// LegacyLedger whose table (or, in place, the central ledger) records it.
type completing struct {
	f LegacyLedger
	m Migration
}

// export is c as a CompletedRow.
func (c completing) export() CompletedRow {
	return CompletedRow{Owner: c.f.Owner, Name: c.m.Name, Into: c.f.source()}
}

// exportCompleting is cs as CompletedRows, in order.
func exportCompleting(cs []completing) []CompletedRow {
	out := make([]CompletedRow, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.export())
	}
	return out
}

// completion is what completing sources would write, judged against rows,
// the central ledger's every row as it reads once adopted: for each source
// with Complete, in the order of sources, each migration of its Known, in
// Known's order, that the source does not record for its owner. A table
// records a migration when one of its rows adopts as the owner's row of that
// name (through Translate); in place the central ledger records it when it
// holds a row of the owner with that name. It reads nothing and writes
// nothing; its error is a row adoption refuses, which planning has already
// stopped on.
func completion(rows []AppliedMigration, sources []legacySource) ([]completing, error) {
	var out []completing
	for _, s := range sources {
		if s.f.Complete == nil {
			continue
		}
		has := map[string]bool{}
		if s.f.Table == "" {
			for _, r := range rows {
				if r.Owner == s.f.Owner {
					has[r.Name] = true
				}
			}
		}
		for _, row := range s.rows {
			a, ok, err := s.f.adoptable(row)
			if err != nil {
				return nil, err
			}
			if ok {
				has[a.Name] = true
			}
		}
		for _, m := range s.f.Known {
			if !has[m.Name] && (s.f.Complete.Made == nil || s.f.Complete.Made(m)) {
				out = append(out, completing{f: s.f, m: m})
			}
		}
	}
	return out, nil
}

// completeInTx writes what completion judges from, in one transaction on
// conn under the ledger's lock, at at: each table that is not there created
// (LegacyCompletion.Create, else as Ledger.Apply creates its ledger), each
// row LegacyCompletion.Row gives written into its table, and a baseline row
// in the central ledger for every migration it holds no row of. It is
// judged again under the lock against the ledgers as they are, and writes
// nothing while from still has rows to adopt: the next start adopts them
// first. Auto holds the legacy ledgers' locks for the whole run, so a
// numbered release that takes one reads its table before this or after it,
// never half of it. On MySQL a CREATE commits as it runs; the rows after it
// are judged again by the next start if the run stops between the two.
func (l Ledger) completeInTx(ctx context.Context, conn *sql.Conn, from []LegacyLedger, at time.Time, appliedBy string) ([]CompletedRow, error) {
	var done []completing
	err := l.inTxUnderLock(ctx, conn, func(tx txn) error {
		rows, err := l.rows(ctx, tx)
		if err != nil {
			return err
		}
		sources, err := l.readLegacy(ctx, tx, from)
		if err != nil {
			return err
		}
		adopted, _, err := adoption(rows, sources)
		if err != nil || len(adopted) > 0 {
			return err
		}
		cs, err := completion(rows, sources)
		if err != nil {
			return err
		}
		created := map[string]bool{}
		for _, s := range sources {
			if s.f.Table == "" || s.there || created[s.f.source()] || !into(cs, s.f) {
				continue
			}
			if err := l.createLegacy(ctx, tx, s.f); err != nil {
				return err
			}
			created[s.f.source()] = true
		}
		held := map[string]bool{}
		for _, r := range rows {
			held[r.Owner+"\x00"+r.Name] = true
		}
		seq := fingerprintOf(rows).seq
		for _, c := range cs {
			if c.f.Table != "" {
				if err := l.writeLegacyRow(ctx, tx, c, at); err != nil {
					return err
				}
			}
			k := c.f.Owner + "\x00" + c.m.Name
			if held[k] {
				continue
			}
			held[k] = true
			seq++
			if err := l.recordMadeBaseline(ctx, tx, c, at, seq, appliedBy); err != nil {
				return err
			}
		}
		done = cs
		return nil
	})
	if err != nil {
		return nil, err
	}
	return exportCompleting(done), nil
}

// into reports whether cs writes a row into f's table.
func into(cs []completing, f LegacyLedger) bool {
	for _, c := range cs {
		if c.f.source() == f.source() {
			return true
		}
	}
	return false
}

// createLegacy creates f's table in tx, to complete it or to split into it:
// LegacyCompletion.Create's statements, or the CREATE TABLE Ledger.Apply
// runs for its ledger when f has no Complete or Complete has no Create.
func (l Ledger) createLegacy(ctx context.Context, tx txn, f LegacyLedger) error {
	var stmts []string
	if f.Complete != nil {
		stmts = f.Complete.Create
	}
	if len(stmts) == 0 {
		script, err := Ledger{dialect: l.dialect, table: sqlb.Table{Schema: f.Schema, Name: f.Table}}.createTable()
		if err != nil {
			return err
		}
		for _, st := range script {
			stmts = append(stmts, st.SQL)
		}
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("migrate: creating the legacy ledger %s for %s: %w", f.source(), f.Owner, err)
		}
	}
	return nil
}

// writeLegacyRow writes c's row in its LegacyLedger's table in tx, through
// the four columns every legacy ledger has.
func (l Ledger) writeLegacyRow(ctx context.Context, tx txn, c completing, at time.Time) error {
	row, err := c.f.completionRow(c.m, at)
	if err == nil {
		err = l.insertLegacyRow(ctx, tx, c.f, row)
	}
	if err != nil {
		return fmt.Errorf("migrate: completing %s for %s/%s: %w", c.f.source(), c.f.Owner, c.m.Name, err)
	}
	return nil
}

// insertLegacyRow writes row in f's table in tx, through the four columns
// every legacy ledger has: what completing and splitting write.
func (l Ledger) insertLegacyRow(ctx context.Context, tx txn, f LegacyLedger, row LegacyRow) error {
	d := l.dialect
	cols := []string{colOwner, colName, colChecksum, colAppliedAt}
	quoted := make([]string, len(cols))
	marks := make([]string, len(cols))
	for i, col := range cols {
		quoted[i] = d.QuoteIdent(col)
		marks[i] = d.Placeholder(i + 1)
	}
	table := sqlb.Table{Schema: f.Schema, Name: f.Table}
	_, err := tx.ExecContext(ctx, "INSERT INTO "+table.Qualified(d)+" ("+strings.Join(quoted, ", ")+") VALUES ("+strings.Join(marks, ", ")+")",
		row.Owner, row.Name, row.Checksum, row.AppliedAt)
	return err
}

// recordMadeBaseline writes c's migration as a baseline row of the central
// ledger at seq: the checksum of its script, no generation, and
// madeByDefinitions as its detail.
func (l Ledger) recordMadeBaseline(ctx context.Context, tx txn, c completing, at time.Time, seq int64, appliedBy string) error {
	d := l.dialect
	cols := []string{colOwner, colName, colChecksum, colAppliedAt, colSeq, colKind, colDetail, colAppliedBy}
	quoted := make([]string, len(cols))
	marks := make([]string, len(cols))
	for i, col := range cols {
		quoted[i] = d.QuoteIdent(col)
		marks[i] = d.Placeholder(i + 1)
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO "+l.relation().Qualified(d)+" ("+strings.Join(quoted, ", ")+") VALUES ("+strings.Join(marks, ", ")+")",
		c.f.Owner, c.m.Name, Checksum(c.m.Script), at.UTC().Format(appliedAtLayout), seq, string(RowBaseline), madeByDefinitions, nullable(appliedBy))
	if err != nil {
		return fmt.Errorf("migrate: recording %s/%s in the ledger %s: %w", c.f.Owner, c.m.Name, l.label(), err)
	}
	return nil
}
