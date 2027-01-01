package migrate

import (
	"context"
	"fmt"
	"slices"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// Some differences cannot be judged from text. Postgres reprints a predicate
// (x = 'a' comes back as (x = 'a'::text)), so a declared partial index or
// check and the live one may be the same while their texts differ; and
// whether adding a column with a default rewrites the table depends on the
// default's volatility, which only the server knows. Decision A8 puts these
// questions in a step of their own between reading the catalogue and the
// diff: canonicalise asks the engine, inside the transaction the plan reads
// the catalogue in, under a savepoint it always rolls back to, and hands the
// diff the answers, so the diff itself stays pure. One transaction is what
// works behind a transaction pooler, and a rollback is what lets a dry run
// ask too.

// canonical is what the engine answered for one owner's tables. Its zero
// value is no answer at all, which the diff reads as "not compared" for a
// predicate and "rewrites, not measured" for a default.
type canonical struct {
	// predicates is the engine's verdict on each pair of a declared and a
	// live predicate of one table whose texts differ.
	predicates map[predicatePair]predicateVerdict
	// rewrites is, for each column to add with a default, whether adding it
	// rewrites the table: measured on Postgres.
	rewrites map[columnKey]rewrite
	// folded is true when the catalogue is folded from files: what it says of
	// a table is what its owners' statements and definitions said.
	folded bool
	// byHand reports whether a setting of the table t the files hold is one
	// a hand-written migration set; nil unless folded.
	byHand func(t schema.Table, s schema.Setting) bool
}

// predicatePair is a declared and a live predicate of the table named by
// catalog.Key.
type predicatePair struct{ table, declared, live string }

// predicateVerdict is the engine's answer on one pair, with the reason when
// it could not compare them.
type predicateVerdict struct {
	match catalog.PredicateMatch
	why   string
}

// columnKey names a column of the table named by catalog.Key.
type columnKey struct{ table, column string }

// rewrite is whether adding one column rewrites its table, and why.
type rewrite struct {
	rewrites bool
	why      string
}

// predicate is the verdict on a declared and a live predicate of table t:
// the same when their normal forms are equal, else the engine's answer, and
// not compared when canonicalise did not ask.
func (c canonical) predicate(t schema.Table, declared, live string) (catalog.PredicateMatch, string) {
	if m, _ := catalog.PredicatesByText(t, declared, live); m == catalog.PredicateSame {
		return m, ""
	}
	if v, ok := c.predicates[predicatePair{table: catalog.Key(t.Schema, t.Name), declared: declared, live: live}]; ok {
		return v.match, v.why
	}
	return catalog.PredicateNotCompared, "the engine was not asked"
}

// The names canonicalise uses. They exist only inside the savepoint
// canonicalise rolls back to.
const (
	canonicaliseSavepoint = "sqlb_migrate_canonicalise"
	probeTable            = "sqlb_migrate_probe"
	probeColumn           = "sqlb_probe"
	probeSavepoint        = "sqlb_migrate_probe"
)

// canonicalise asks the engine d names what the diff cannot judge from text,
// for o's tables against live, on q. On Postgres q is the transaction the
// plan read live in (session.snapshot), and everything canonicalise does
// there is under a savepoint it always rolls back to and releases, so a
// probe that failed leaves the transaction usable for the next owner's plan
// and nothing it made outlives it: every pair of a declared and a live predicate on
// a table, partial-index predicates with each other and checks with each
// other, is compared by catalog.PredicatesOn, and every declared column the
// table lacks and would be added with a default is added to a temporary
// one-row table in a savepoint, its atthasmissing read and the savepoint
// rolled back: true is a default Postgres stores once, false one it computes
// for every row, a rewrite (measured on 17 and 18: random(),
// clock_timestamp() and gen_random_uuid() rewrite, now(), CURRENT_TIMESTAMP
// and literals do not). A probe that fails leaves that column not measured,
// which the diff flags as a rewrite. On SQLite and MySQL predicates are
// compared by their text and nothing else is asked. An error is a savepoint
// that could not be set or rolled back to.
func canonicalise(ctx context.Context, q execQuerier, d render.Dialect, o owned, live catalog.Snapshot) (_ canonical, err error) {
	out := canonical{predicates: map[predicatePair]predicateVerdict{}, rewrites: map[columnKey]rewrite{}}
	if render.DialectName(d) != render.DialectPostgres {
		comparePredicates(out, render.DialectName(d), catalog.PredicatesOn(ctx, q, d), o, live)
		return out, nil
	}
	if _, err := q.ExecContext(ctx, "SAVEPOINT "+canonicaliseSavepoint); err != nil {
		return canonical{}, fmt.Errorf("migrate: %s: asking the engine: %w", o.c.Owner, err)
	}
	defer func() {
		undo := execAll(ctx, q, "ROLLBACK TO SAVEPOINT "+canonicaliseSavepoint, "RELEASE SAVEPOINT "+canonicaliseSavepoint)
		if undo != nil && err == nil {
			err = fmt.Errorf("migrate: %s: asking the engine: %w", o.c.Owner, undo)
		}
	}()
	comparePredicates(out, render.DialectName(d), catalog.PredicatesOn(ctx, q, d), o, live)
	probeRewrites(ctx, q, d, out, columnsToAdd(o, live))
	return out, nil
}

// comparePredicates records cmp's verdict on every pair of a declared and a
// live predicate whose texts differ: each declared partial index's with each
// live one's, each declared check's with each live check's, each generated
// column's expression with the live one's (generatedPredicate), and each key and
// predicate of an index with an expression among its keys with the live one's
// of its name (enginePredicates), on every
// declared table the database has.
func comparePredicates(out canonical, engine string, cmp catalog.PredicateComparer, o owned, live catalog.Snapshot) {
	for _, t := range slices.Concat(o.tables, o.extends) {
		key := catalog.Key(t.desc.Schema, t.desc.Name)
		lt, ok := live.Tables[key]
		if !ok {
			continue
		}
		var declaredWhere, liveWhere, declaredChecks, liveChecks []string
		pairs := enginePredicates(engine, t.desc, lt)
		for _, ix := range t.desc.Indexes {
			if ix.Where != "" {
				declaredWhere = append(declaredWhere, ix.Where)
			}
		}
		for _, ix := range lt.Indexes {
			if ix.Where != "" {
				liveWhere = append(liveWhere, ix.Where)
			}
		}
		for _, c := range t.desc.Checks {
			declaredChecks = append(declaredChecks, c.Expr)
		}
		for _, c := range lt.Checks {
			liveChecks = append(liveChecks, c.Expr)
		}
		for _, c := range t.desc.Columns {
			for _, lc := range lt.Columns {
				if c.Name == lc.Name && c.Generated.Expr != "" && lc.Generated.Expr != "" {
					pairs = append(pairs, [2][]string{{generatedPredicate(c.Generated.Expr)}, {generatedPredicate(lc.Generated.Expr)}})
				}
			}
		}
		for _, pair := range append(pairs, [2][]string{declaredWhere, liveWhere}, [2][]string{declaredChecks, liveChecks}) {
			for _, dp := range pair[0] {
				for _, lp := range pair[1] {
					k := predicatePair{table: key, declared: dp, live: lp}
					if _, done := out.predicates[k]; done || dp == lp {
						continue
					}
					m, why := cmp(t.desc, dp, lp)
					out.predicates[k] = predicateVerdict{match: m, why: why}
				}
			}
		}
	}
}

// columnToAdd is a declared column the database's table lacks, which a plan
// would add with a default.
type columnToAdd struct {
	key columnKey
	col schema.Column
}

// columnsToAdd is every declared column with a default that a table the
// database has lacks, in the order declared.
func columnsToAdd(o owned, live catalog.Snapshot) []columnToAdd {
	var out []columnToAdd
	for _, t := range slices.Concat(o.tables, o.extends) {
		key := catalog.Key(t.desc.Schema, t.desc.Name)
		lt, ok := live.Tables[key]
		if !ok {
			continue
		}
		have := map[string]bool{}
		for _, c := range lt.Columns {
			have[c.Name] = true
		}
		for _, c := range t.desc.Columns {
			if !have[c.Name] && catalog.HasDefault(c.Default) {
				out = append(out, columnToAdd{key: columnKey{table: key, column: c.Name}, col: c})
			}
		}
	}
	return out
}

// probeRewrites measures, on tx, whether adding each column rewrites its
// table, recording the answer in out; see canonicalise. The probe table is
// temporary and lives only in canonicalise's savepoint, which it rolls back
// to.
func probeRewrites(ctx context.Context, tx execQuerier, d render.Dialect, out canonical, cols []columnToAdd) {
	if len(cols) == 0 {
		return
	}
	table := "pg_temp." + d.QuoteIdent(probeTable)
	if err := execAll(ctx, tx,
		"CREATE TEMPORARY TABLE "+d.QuoteIdent(probeTable)+" (sqlb_row integer)",
		"INSERT INTO "+table+" (sqlb_row) VALUES (1)"); err != nil {
		for _, c := range cols {
			out.rewrites[c.key] = rewrite{rewrites: true, why: "the default's volatility could not be measured: " + err.Error()}
		}
		return
	}
	for _, c := range cols {
		out.rewrites[c.key] = probeOne(ctx, tx, d, table, c.col)
	}
}

// probeOne adds c to the probe table in a savepoint and reads whether
// Postgres stored its default once, rolling back to the savepoint whatever
// happened so the next probe starts from the one-row table.
func probeOne(ctx context.Context, tx execQuerier, d render.Dialect, table string, c schema.Column) rewrite {
	typ := c.Raw
	if typ == "" {
		s, ok := schema.EngineType(render.DialectPostgres, c.Type)
		if !ok {
			return rewrite{rewrites: true, why: fmt.Sprintf("the default's volatility could not be measured: no Postgres spelling for type %q", c.Type)}
		}
		typ = s
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+probeSavepoint); err != nil {
		return rewrite{rewrites: true, why: "the default's volatility could not be measured: " + err.Error()}
	}
	var missing bool
	err := execAll(ctx, tx, "ALTER TABLE "+table+" ADD COLUMN "+d.QuoteIdent(probeColumn)+" "+typ+" DEFAULT "+c.Default)
	if err == nil {
		missing, err = returnsRow(ctx, tx, "SELECT 1 FROM pg_attribute WHERE attrelid = '"+table+"'::regclass AND attname = '"+probeColumn+"' AND atthasmissing")
	}
	if _, rerr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+probeSavepoint); rerr != nil && err == nil {
		err = rerr
	}
	switch {
	case err != nil:
		return rewrite{rewrites: true, why: "the default's volatility could not be measured: " + err.Error()}
	case missing:
		return rewrite{}
	}
	return rewrite{rewrites: true, why: "the default is volatile, so Postgres computes it for every row"}
}

// execAll runs each statement on tx in order, stopping at the first error.
func execAll(ctx context.Context, tx execQuerier, statements ...string) error {
	for _, s := range statements {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}
