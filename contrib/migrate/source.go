package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
)

// A plan reads eight things: the ledger's rows, an owner's recorded states
// (its last, and every state of the previous owner of a table that moved),
// the old ledgers Config.Legacy names, the catalogue of the tables it
// compares, who holds the names the owner may make a table or an index
// under, the tables that refer to a SQLite table it drops a key of, the
// owner's named enum types, and the engine's answers to what
// text alone cannot judge. Auto,
// PlanDB, Check and Inspect read them from the live database, inside the
// snapshot session.snapshot opens; a versioned directory's diff reads them
// from the state its files fold to (versioned.go), with no database at all.
// Both go through source, so there is one planner and the two modes cannot
// plan the same definitions differently.

// source is what a plan reads.
type source interface {
	// applied is every ledger row, oldest first.
	applied(ctx context.Context) ([]AppliedMigration, error)
	// lastState is the owner's last state row: its encoding and generation,
	// and whether there is one.
	lastState(ctx context.Context, owner string) (text string, generation int64, found bool, err error)
	// ownerStates is every state row of the owner, oldest first.
	ownerStates(ctx context.Context, owner string) ([]stateRecord, error)
	// readLegacy is the old ledgers' rows.
	readLegacy(ctx context.Context, legacy []LegacyLedger) ([]legacySource, error)
	// read is the catalogue of the named tables (catalog.Read's contract).
	read(ctx context.Context, names []string) (catalog.Snapshot, error)
	// relations is the object holding each of names where the engine keeps
	// tables and indexes in one namespace (catalog.Relations's contract);
	// nil on MySQL, whose index names are per table, and for no names.
	relations(ctx context.Context, names []string) (map[string]catalog.Relation, error)
	// referencing is every other table a foreign key of which refers to the
	// SQLite table named table, whoever made it: the catalogue is read by
	// name and SQLite's lists no dependents.
	referencing(ctx context.Context, table string) ([]string, error)
	// canonicalise is the engine's answers for o's tables against live.
	canonicalise(ctx context.Context, o owned, live catalog.Snapshot) (canonical, error)
	// enums is o's declared enum types as the database has them
	// (catalog.Enums's contract); nil for an owner that declares none.
	enums(ctx context.Context, o owned) (map[string]catalog.Enum, error)
}

// liveSource is a source reading the database through q, the run's
// snapshot.
type liveSource struct {
	s *session
	q execQuerier
}

// referencing reads the tables that refer to table from SQLite's schema.
func (l liveSource) referencing(ctx context.Context, table string) ([]string, error) {
	rows, err := l.q.QueryContext(ctx, `SELECT DISTINCT m.name FROM sqlite_master AS m, pragma_foreign_key_list(m.name) AS f
WHERE m.type = 'table' AND m.name <> ?1 AND f."table" = ?1 COLLATE NOCASE ORDER BY m.name`, table)
	if err != nil {
		return nil, fmt.Errorf("migrate: reading what refers to %s: %w", table, err)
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

// live is the source that reads the database through q.
func (s *session) live(q execQuerier) source { return liveSource{s: s, q: q} }

// applied reads the ledger's rows.
func (l liveSource) applied(ctx context.Context) ([]AppliedMigration, error) {
	return l.s.ledger.applied(ctx, l.q)
}

// lastState reads the owner's last state row.
func (l liveSource) lastState(ctx context.Context, owner string) (string, int64, bool, error) {
	return l.s.ledger.lastState(ctx, l.q, owner)
}

// ownerStates reads every state row of the owner.
func (l liveSource) ownerStates(ctx context.Context, owner string) ([]stateRecord, error) {
	return l.s.ledger.ownerStates(ctx, l.q, owner)
}

// readLegacy reads the old ledgers' rows.
func (l liveSource) readLegacy(ctx context.Context, legacy []LegacyLedger) ([]legacySource, error) {
	return l.s.ledger.readLegacy(ctx, l.q, legacy)
}

// read reads the catalogue.
func (l liveSource) read(ctx context.Context, names []string) (catalog.Snapshot, error) {
	return catalog.Read(ctx, l.q, l.s.cfg.Dialect, names)
}

// relations reads who holds each name, on an engine that keeps tables and
// indexes in one namespace.
func (l liveSource) relations(ctx context.Context, names []string) (map[string]catalog.Relation, error) {
	if len(names) == 0 || !sharesNamespace(render.DialectName(l.s.cfg.Dialect)) {
		return nil, nil
	}
	return catalog.Relations(ctx, l.q, l.s.cfg.Dialect, names)
}

// enums reads the owner's enum types.
func (l liveSource) enums(ctx context.Context, o owned) (map[string]catalog.Enum, error) {
	return readEnums(ctx, l.q, l.s.cfg.Dialect, o)
}

// canonicalise asks the engine.
func (l liveSource) canonicalise(ctx context.Context, o owned, live catalog.Snapshot) (canonical, error) {
	return canonicalise(ctx, l.q, l.s.cfg.Dialect, o, live)
}
