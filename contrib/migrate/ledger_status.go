package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// Status is how a ledger stands against the migrations a program knows,
// read without changing anything. Each name is "owner/name".
//
// Why it exists: Apply and RefuseUnknown answer "bring the schema up" and
// "refuse a schema newer than me", but a program that is rolled back onto a
// database a newer release of itself migrated needs a third answer: whether
// it can live with that database as it is. That needs every part of the
// comparison at once (what the newer release added, whether anything this
// program needs is missing, whether anything it knows was changed), without
// taking the lock or creating the ledger table, so it can be asked by a
// health check, a version command or a start-up that has not decided yet
// whether to apply anything.
type Status struct {
	// Applied are the given migrations the ledger records with the same
	// checksum, in the order given.
	Applied []string
	// Pending are the given migrations the ledger does not record, in the
	// order given: what Apply would run.
	Pending []string
	// Changed are the given migrations the ledger records with another
	// checksum, in the order given: Apply would fail on the first with
	// ErrChecksumMismatch.
	Changed []string
	// Unknown are the ledger's rows under an owner that was given whose
	// name was not: migrations a newer release applied. Oldest first, as
	// Applied returns them. Rows of owners that were not given are not
	// judged, by the same rule as RefuseUnknown, because one ledger table
	// can serve several packages.
	Unknown []AppliedMigration
}

// Newer reports whether the ledger records a migration this program does
// not know: a newer release migrated the database.
func (s Status) Newer() bool { return len(s.Unknown) > 0 }

// Current reports whether every given migration is recorded unchanged and
// nothing unknown is: Apply would run nothing and refuse nothing.
func (s Status) Current() bool {
	return len(s.Pending) == 0 && len(s.Changed) == 0 && len(s.Unknown) == 0
}

// UnknownNames is Unknown as "owner/name", oldest first.
func (s Status) UnknownNames() []string {
	out := make([]string, 0, len(s.Unknown))
	for _, r := range s.Unknown {
		out = append(out, r.Owner+"/"+r.Name)
	}
	return out
}

// Status compares the ledger with ms without changing anything: it takes no
// lock and creates no table, so a database nobody has migrated yet reports
// every given migration as pending. Like Applied, it relies on a ledger row
// committing with its migration, so a concurrent Apply shows each migration
// as either recorded or not, never half. A decision taken on a Status may
// still race a concurrent deploy; Apply from a ledger made with
// RefuseUnknown repeats the unknown check under the lock.
//
// ms is validated as Apply validates it (ErrBadMigration).
func (l Ledger) Status(ctx context.Context, conn *sql.Conn, ms ...Migration) (Status, error) {
	if err := validate(ms); err != nil {
		return Status{}, err
	}
	recorded, err := l.Applied(ctx, conn)
	if err != nil {
		return Status{}, err
	}
	return compare(recorded, ms), nil
}

// StatusDB pins one connection from db and runs Status on it.
func (l Ledger) StatusDB(ctx context.Context, db *sql.DB, ms ...Migration) (Status, error) {
	if err := validate(ms); err != nil {
		return Status{}, err
	}
	if l.dialect == nil {
		return Status{}, fmt.Errorf("%w: a zero Ledger; use NewLedger", ErrNoLedgerDialect)
	}
	conn, err := l.pinConn(ctx, db)
	if err != nil {
		return Status{}, err
	}
	defer func() { _ = conn.Close() }()
	return l.Status(ctx, conn, ms...)
}

// compare sorts the given migrations into applied, pending and changed
// against the recorded rows, and collects the recorded rows unknown to ms
// under ms's owners. Every slice is non-nil, so a caller that encodes a
// Status gets empty lists rather than nulls.
func compare(recorded []AppliedMigration, ms []Migration) Status {
	sums := make(map[[2]string]string, len(recorded))
	for _, r := range recorded {
		sums[[2]string{r.Owner, r.Name}] = r.Checksum
	}
	out := Status{Applied: []string{}, Pending: []string{}, Changed: []string{}, Unknown: []AppliedMigration{}}
	for _, m := range ms {
		name := m.Owner + "/" + m.Name
		prev, ok := sums[[2]string{m.Owner, m.Name}]
		switch {
		case !ok:
			out.Pending = append(out.Pending, name)
		case prev != Checksum(m.Script):
			out.Changed = append(out.Changed, name)
		default:
			out.Applied = append(out.Applied, name)
		}
	}
	owners := map[string]bool{}
	given := map[[2]string]bool{}
	for _, m := range ms {
		owners[m.Owner] = true
		given[[2]string{m.Owner, m.Name}] = true
	}
	for _, r := range recorded {
		if owners[r.Owner] && !given[[2]string{r.Owner, r.Name}] {
			out.Unknown = append(out.Unknown, r)
		}
	}
	return out
}
