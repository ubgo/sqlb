package vet

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// TableKeys is a table's keys as the database has them: its primary key, its
// indexes on plain columns, and its foreign keys. Each index carries every
// key's direction in Orders, with its NULLS placement on Postgres, and a
// partial index its predicate in Where, as the engine prints it. An expression
// index is left out, because schema.Index has no place for one and comparing
// its column list alone would call it something it is not. RefTable on a
// foreign key is always "schema.table".
//
// PrimaryKeyCollations and each index's Collations are the collations a key
// part states of its own, as catalog.Table reads them; Columns and
// VisibleCollations are what judging them needs, the live columns (a key
// stating none compares as its column) and the Postgres collations the
// search path finds by their bare names. A TableKeys built by hand without
// Columns has no key collation judged where the description states one and
// the database's key states none.
type TableKeys struct {
	PrimaryKey           []string
	PrimaryKeyCollations []string
	Indexes              []schema.Index
	ForeignKeys          []schema.ForeignKey
	Columns              []catalog.Column
	VisibleCollations    map[string]bool
}

// KeyCatalogue is every table's keys, keyed by CatalogueKey as Catalogue is,
// with the connection's default schema so a reference the DDL writes without
// one can be matched to the qualified name the database reports.
type KeyCatalogue struct {
	DefaultSchema string
	Tables        map[string]TableKeys
}

// ErrUnknownAction is returned when a catalogue reports a referential action
// the reader has no name for, rather than comparing it as something else. It
// is catalog.ErrUnknownAction, the error the reader returns, so errors.Is
// matches it by either name.
var ErrUnknownAction = catalog.ErrUnknownAction

// ReadKeys reads every user table's primary key, indexes and foreign keys, in
// every user schema: the tables catalog.Tables lists, read by catalog.Read.
// dialect is render.DialectPostgres, render.DialectSQLite or
// render.DialectMySQL. Every table read is in the result, a table without a
// key with an empty TableKeys.
func ReadKeys(ctx context.Context, db *sql.DB, dialect string) (KeyCatalogue, error) {
	snap, err := readEveryTable(ctx, db, dialect)
	if err != nil {
		return KeyCatalogue{}, err
	}
	return keyCatalogueOf(snap), nil
}

// keyCatalogueOf is a snapshot as a KeyCatalogue, keyed as catalogueOf keys a
// Catalogue.
func keyCatalogueOf(snap catalog.Snapshot) KeyCatalogue {
	keys := KeyCatalogue{DefaultSchema: snap.DefaultSchema, Tables: map[string]TableKeys{}}
	for _, t := range snap.Tables {
		tk := TableKeys{PrimaryKey: t.PrimaryKey, PrimaryKeyCollations: t.PrimaryKeyCollations, Indexes: t.Indexes, ForeignKeys: t.ForeignKeys,
			Columns: t.Columns, VisibleCollations: t.VisibleCollations}
		keys.Tables[CatalogueKey(t.Schema, t.Name)] = tk
		if t.Schema == snap.DefaultSchema {
			keys.Tables[t.Name] = tk
		}
	}
	return keys
}

// CompareKeys diffs the keys a library's DDL describes against the database:
//
//   - the primary key must be the same columns in the same order;
//   - every index the DDL declares must exist over the same columns in the
//     same order, and a unique one must be unique there;
//   - an index whose description states Orders must sort every key the same
//     way, FindingIndexOrder otherwise; an unstated direction is ascending,
//     and an unstated NULLS placement is the default for its direction, and
//     is judged only where the catalogue reports one (Postgres);
//   - every key of an index, and every part of the primary key, must
//     compare under the same collation of its own as the DDL states,
//     FindingKeyCollation otherwise (catalog.KeyCollationDifference): a key
//     stating none compares as its column does, so one stating its
//     column's own collation is the same;
//   - a unique index must count NULL as a value on both sides or on
//     neither (schema.Index.NullsNotDistinct, Postgres NULLS NOT
//     DISTINCT), FindingIndexNullsDistinct otherwise;
//   - an index the DDL declares partial must be partial in the database and
//     the reverse, and two predicates must be the same, FindingIndexPredicate
//     otherwise. CompareKeys has no database to ask, so predicates whose
//     normal forms differ are FindingIndexPredicateNotCompared, a warning;
//     CheckTables asks the engine and reports them as same or different (the
//     rule is in catalog/predicate.go and contrib/vet/README.md);
//   - every foreign key the DDL declares must exist over the same columns,
//     referencing the same table and columns, with the same ON DELETE and ON
//     UPDATE, an unstated action being NO ACTION as every engine reports it.
//
// Keys are matched by their columns, never by name: SQLite reports no foreign
// key names, and an unnamed key's generated name is the engine's. What the
// database has and the DDL does not is a warning for a unique index or a
// foreign key, which a later ALTER may have added, and nothing for a plain
// index, since MySQL creates one for every foreign key and CREATE INDEX is
// not part of a CREATE TABLE's description. A table missing from keys is
// CompareTables's finding and is skipped here.
func CompareKeys(tables []schema.Table, keys KeyCatalogue) []Finding {
	return compareKeys(tables, keys, catalog.PredicatesByText)
}

// compareKeys is CompareKeys with the predicate comparer chosen by the
// caller, which is how CheckTables lets the engine judge predicates.
func compareKeys(tables []schema.Table, keys KeyCatalogue, samePredicate catalog.PredicateComparer) []Finding {
	var out []Finding
	finding := func(pos, msg string, warn bool) {
		out = append(out, Finding{Pos: pos, Analyzer: schemaAnalyzer, Message: msg, Warning: warn})
	}
	typed := func(pos string, kind FindingKind, msg string, warn bool) {
		out = append(out, Finding{Pos: pos, Analyzer: schemaAnalyzer, Message: msg, Warning: warn, Kind: kind})
	}
	for _, t := range tables {
		pos := CatalogueKey(t.Schema, t.Name)
		got, ok := keys.Tables[pos]
		if !ok {
			continue
		}
		live := catalog.Table{Columns: got.Columns, VisibleCollations: got.VisibleCollations}
		if !slices.Equal(t.PrimaryKey, got.PrimaryKey) {
			finding(pos, fmt.Sprintf("the DDL's primary key is %s, the database's is %s", cols(t.PrimaryKey), cols(got.PrimaryKey)), false)
		} else if d, l := catalog.KeyCollationDifference(t.PrimaryKey, t.PrimaryKeyCollations, got.PrimaryKeyCollations, live); d != nil {
			typed(pos, FindingKeyCollation, fmt.Sprintf("the DDL's primary key is %s, the database's is %s", cols(d), cols(l)), false)
		}
		usedIdx := map[int]bool{}
		for _, want := range t.Indexes {
			i := matchIndex(want, got.Indexes, usedIdx)
			switch {
			case i < 0:
				finding(pos, fmt.Sprintf("the DDL's %s is not in the database", indexWord(want)), false)
			case want.Unique && !got.Indexes[i].Unique:
				finding(pos, fmt.Sprintf("the DDL's %s is not unique in the database", indexWord(want)), false)
				usedIdx[i] = true
			default:
				usedIdx[i] = true
			}
			if i >= 0 {
				g := got.Indexes[i]
				if msg, differ := orderDifference(want, g); differ {
					typed(pos, FindingIndexOrder, msg, false)
				}
				if d, l := catalog.KeyCollationDifference(want.Columns, want.Collations, g.Collations, live); d != nil {
					typed(pos, FindingKeyCollation, fmt.Sprintf("the DDL's %s has the keys %s, the database's %s", indexWord(want), strings.Join(d, ", "), strings.Join(l, ", ")), false)
				}
				if want.Unique && g.Unique && want.NullsNotDistinct != g.NullsNotDistinct {
					typed(pos, FindingIndexNullsDistinct, fmt.Sprintf("the DDL's %s is %s, the database's is %s", indexWord(want), nullsText(want.NullsNotDistinct), nullsText(g.NullsNotDistinct)), false)
				}
				switch {
				case want.Where != "" && g.Where == "":
					typed(pos, FindingIndexPredicate, fmt.Sprintf("the DDL's %s is partial (WHERE %s) and the database's is not", indexWord(want), want.Where), false)
				case want.Where == "" && g.Where != "":
					typed(pos, FindingIndexPredicate, fmt.Sprintf("the database's %s is partial (WHERE %s) and the DDL's is not", indexWord(want), g.Where), false)
				case want.Where != "":
					switch m, why := samePredicate(t, want.Where, g.Where); m {
					case catalog.PredicateDifferent:
						typed(pos, FindingIndexPredicate, fmt.Sprintf("the DDL's %s is WHERE %s, the database's is WHERE %s", indexWord(want), want.Where, g.Where), false)
					case catalog.PredicateNotCompared:
						typed(pos, FindingIndexPredicateNotCompared, fmt.Sprintf("the %s is partial on both sides, not compared (%s): the DDL's is WHERE %s, the database's is WHERE %s", indexWord(want), why, want.Where, g.Where), true)
					case catalog.PredicateSame:
					}
				}
			}
		}
		for i, g := range got.Indexes {
			if g.Unique && !usedIdx[i] && !slices.Equal(g.Columns, t.PrimaryKey) {
				finding(pos, fmt.Sprintf("the database has a unique index on %s the DDL does not create", cols(g.Columns)), true)
			}
		}
		usedFK := map[int]bool{}
		for _, want := range t.ForeignKeys {
			i := slices.IndexFunc(got.ForeignKeys, func(g schema.ForeignKey) bool { return slices.Equal(g.Columns, want.Columns) })
			if i < 0 {
				finding(pos, fmt.Sprintf("the DDL's foreign key on %s is not in the database", cols(want.Columns)), false)
				continue
			}
			usedFK[i] = true
			g := got.ForeignKeys[i]
			if !catalog.SameReference(want.RefTable, g.RefTable, keys.DefaultSchema) || !slices.Equal(want.RefColumns, g.RefColumns) {
				finding(pos, fmt.Sprintf("the foreign key on %s references %s%s in the DDL and %s%s in the database",
					cols(want.Columns), want.RefTable, cols(want.RefColumns), g.RefTable, cols(g.RefColumns)), false)
			}
			if catalog.NormalAction(want.OnDelete) != catalog.NormalAction(g.OnDelete) {
				finding(pos, fmt.Sprintf("the foreign key on %s is ON DELETE %s in the DDL and %s in the database", cols(want.Columns), catalog.NormalAction(want.OnDelete), catalog.NormalAction(g.OnDelete)), false)
			}
			if catalog.NormalAction(want.OnUpdate) != catalog.NormalAction(g.OnUpdate) {
				finding(pos, fmt.Sprintf("the foreign key on %s is ON UPDATE %s in the DDL and %s in the database", cols(want.Columns), catalog.NormalAction(want.OnUpdate), catalog.NormalAction(g.OnUpdate)), false)
			}
		}
		for i, g := range got.ForeignKeys {
			if !usedFK[i] {
				finding(pos, fmt.Sprintf("the database has a foreign key on %s the DDL does not create", cols(g.Columns)), true)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Pos < out[j].Pos })
	return out
}

// matchIndex finds the database index over the same columns. Several may
// share them, a partial index beside a full one, so it prefers, in order: one
// no earlier declaration matched; one whose uniqueness matches, since MySQL
// may hold a unique index and the plain one it made for a foreign key over the
// same columns; one with the declared name; one that is partial exactly when
// the declaration is.
func matchIndex(want schema.Index, got []schema.Index, used map[int]bool) int {
	found, best := -1, -1
	for i, g := range got {
		if !slices.Equal(g.Columns, want.Columns) {
			continue
		}
		score := 0
		if !used[i] {
			score += 8
		}
		if g.Unique == want.Unique {
			score += 4
		}
		if want.Name != "" && g.Name == want.Name {
			score += 2
		}
		if (g.Where == "") == (want.Where == "") {
			score++
		}
		if score > best {
			found, best = i, score
		}
	}
	return found
}

// orderDifference describes how the key orders of a declared index differ
// from the database's, through catalog.OrderDifference, when the declaration
// states them.
func orderDifference(want, got schema.Index) (string, bool) {
	ddlSide, dbSide := catalog.OrderDifference(want, got)
	if ddlSide == nil {
		return "", false
	}
	return fmt.Sprintf("the DDL's %s sorts %s, the database's sorts %s", indexWord(want), strings.Join(ddlSide, ", "), strings.Join(dbSide, ", ")), true
}

func cols(c []string) string { return "(" + strings.Join(c, ", ") + ")" }

func indexWord(ix schema.Index) string {
	if ix.Unique {
		return "unique index on " + cols(ix.Columns)
	}
	return "index on " + cols(ix.Columns)
}

// CheckTables is the boot check in one call: it reads the tables it is given,
// and only those, with catalog.Read, and returns CompareTables's findings
// followed by CompareKeys's, except that two partial-index predicates whose
// texts differ are judged by the engine (on Postgres by its canonical text,
// inside a transaction that is rolled back; on SQLite by the stored text)
// instead of left not compared, and then a table's default character set and
// collation (MySQL's DEFAULT CHARSET and COLLATE table options) where the
// DDL states them, which a Catalogue, keyed by column, has no place for.
func CheckTables(ctx context.Context, db *sql.DB, dialect string, tables []schema.Table) ([]Finding, error) {
	d, err := engineDialect(dialect)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = CatalogueKey(t.Schema, t.Name)
	}
	snap, err := catalog.Read(ctx, db, d, names)
	if err != nil {
		return nil, err
	}
	out := append(CompareTables(dialect, tables, catalogueOf(snap)), compareKeys(tables, keyCatalogueOf(snap), predicatesOn(ctx, db, d))...)
	return append(out, compareTableDefaults(tables, snap)...), nil
}

// compareTableDefaults reports a table whose default character set or
// collation, as the DDL states them, is not the database's, through
// catalog.SameCharset and catalog.SameTableCollation: an error, since every
// column added later, by a migration that states no collation, takes the
// database's default rather than the one the DDL means. A default the DDL
// does not state is not judged, and a table missing from the database is
// CompareTables's finding.
func compareTableDefaults(tables []schema.Table, snap catalog.Snapshot) []Finding {
	var out []Finding
	for _, t := range tables {
		pos := CatalogueKey(t.Schema, t.Name)
		got, ok := snap.Tables[pos]
		if !ok {
			continue
		}
		if !catalog.SameCharset(t.Charset, got) {
			out = append(out, Finding{Pos: pos, Analyzer: schemaAnalyzer, Message: fmt.Sprintf("the DDL's default charset is %s, the database's is %s", t.Charset, got.Charset)})
		}
		if !catalog.SameTableCollation(t.Collation, got) {
			out = append(out, Finding{Pos: pos, Analyzer: schemaAnalyzer, Message: fmt.Sprintf("the DDL's default collation is %s, the database's is %s", t.Collation, got.Collation)})
		}
	}
	return out
}

// predicatesOn is the predicate comparer CheckTables uses. On Postgres
// catalog.PredicatesOn compares in a savepoint of a transaction and
// CheckTables holds a pool, so each comparison whose normal forms differ runs
// in a transaction of its own that is always rolled back. A transaction that
// cannot begin or end is PredicateNotCompared with the reason, as a view the
// engine refused is, so the check reports it and never calls it the same.
func predicatesOn(ctx context.Context, db *sql.DB, d render.Dialect) catalog.PredicateComparer {
	if render.DialectName(d) != render.DialectPostgres {
		return catalog.PredicatesOn(ctx, db, d)
	}
	return func(t schema.Table, declared, live string) (catalog.PredicateMatch, string) {
		if m, _ := catalog.PredicatesByText(t, declared, live); m == catalog.PredicateSame {
			return m, ""
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return catalog.PredicateNotCompared, err.Error()
		}
		m, why := catalog.PredicatesOn(ctx, tx, d)(t, declared, live)
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			return catalog.PredicateNotCompared, err.Error()
		}
		return m, why
	}
}

// nullsText is how a unique index treats NULL keys, for a message.
func nullsText(notDistinct bool) string {
	if notDistinct {
		return "NULLS NOT DISTINCT (two NULL keys collide)"
	}
	return "NULLS DISTINCT (NULL keys never collide)"
}
