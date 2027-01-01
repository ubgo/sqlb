package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/render"
)

// Lint reads a plan for what a reviewer should know before it runs, under
// sqlb's own codes (spec 9.6), each a fixed number never reused for another
// meaning: SB1xx a change that removes something, SB2xx a change a row can
// refuse at start-up, SB3xx a change that breaks an older release, read from
// the ledger's effect and generation columns or, for an enum label, from the
// kind, and SB4xx a change that holds
// a table's lock for long. The codes are not Atlas's, whose numbers mean
// other things (its BC102 is a column rename).
//
// A kind of change raises its own codes (lintKinds, held to every kind by
// TestLint_EveryKindMapsToItsCodes); the SB3xx codes and SB401 follow a
// change's effect and Rewrites flag whatever its kind. A hand-written
// migration, a statement or a step raises nothing: its effect is the
// author's, which the plan cannot know.

// LintCode is one of the codes Lint reports, "SB101". The set is closed and
// each code keeps its meaning for ever; LintCodes lists them.
type LintCode string

// The lint codes. docs/migrate/lint.md shows each with an example.
const (
	// LintDropTable (SB101) is a table dropped, with its rows: a retired
	// table under Config.AllowDrop, or a pruned one.
	LintDropTable LintCode = "SB101"
	// LintDropColumn (SB102) is a column dropped, with its values.
	LintDropColumn LintCode = "SB102"
	// LintDropIndex (SB103) is an index dropped: no data is lost, but the
	// queries it served slow down.
	LintDropIndex LintCode = "SB103"
	// LintDropConstraint (SB104) is a foreign key, check or UNIQUE
	// constraint dropped: the rule it held no longer holds.
	LintDropConstraint LintCode = "SB104"
	// LintDropExtension (SB105) is an extension dropped by a prune.
	LintDropExtension LintCode = "SB105"
	// LintSetNotNull (SB201) is a column made NOT NULL: a NULL in it refuses
	// the change, and the owner's run stops at start-up.
	LintSetNotNull LintCode = "SB201"
	// LintAddForeignKey (SB202) is a foreign key added: an orphan row
	// refuses it.
	LintAddForeignKey LintCode = "SB202"
	// LintCheck (SB203) is a check added or changed: a row it fails refuses
	// it.
	LintCheck LintCode = "SB203"
	// LintValidateConstraint (SB204) is a constraint held NOT VALID being
	// validated: a row it fails refuses it.
	LintValidateConstraint LintCode = "SB204"
	// LintTypeChange (SB205) is a type change that is not a widening,
	// allowed by Config.AllowTypeChange: a value that does not convert
	// refuses it.
	LintTypeChange LintCode = "SB205"
	// LintUniqueIndex (SB206) is a unique index built: duplicate keys refuse
	// it.
	LintUniqueIndex LintCode = "SB206"
	// LintCollationChange (SB207) is a column's collation changed: every
	// comparison, sort, LIKE and key on the column changes meaning, and rows
	// a primary key or unique index holds apart that the new collation makes
	// equal refuse it. Raised by whatever change carries the collation
	// change, a MySQL MODIFY COLUMN or a SQLite rebuild folding it with
	// other differences included.
	LintCollationChange LintCode = "SB207"
	// LintOlderRefused (SB301) is a breaking change (a rename, a drop, a
	// narrowing): once it runs, a release of the owner below the change's
	// generation refuses to start under the default NewerRefuseBreaking.
	// The message names the oldest generation that may start before and
	// after, read from the ledger's breaking rows.
	LintOlderRefused LintCode = "SB301"
	// LintGenerationNotRaised (SB302) is a breaking change under a
	// generation the ledger's last state already records: a release at that
	// generation from before the change is not judged older, so it starts
	// and plans against the new shape. Raise the owner's Generation.
	LintGenerationNotRaised LintCode = "SB302"
	// LintOlderBreaks (SB303) is a breaking change under Config.Newer
	// NewerAllow: an older release starts anyway, and its queries fail on
	// the new shape.
	LintOlderBreaks LintCode = "SB303"
	// LintEnumLabel (SB304) is a label added to a native Postgres enum:
	// additive for the schema, but a release from before it that is still
	// running reads rows the new release writes with a label its code does
	// not know, and no run can take the label back, since Postgres cannot
	// drop one (the type is rebuilt by hand). The label is also a change
	// committed on its own, before any change that uses it: a script run by
	// hand in one transaction fails there.
	LintEnumLabel LintCode = "SB304"
	// LintRewrite (SB401) is a change the engine makes by rewriting the
	// whole table, holding its strongest lock throughout (Change.Rewrites).
	LintRewrite LintCode = "SB401"
	// LintPlainIndex (SB402) is an index built without CONCURRENTLY on a
	// Postgres table of LongLockRows estimated rows or more: writes to the
	// table wait for the whole build. Declare the index Concurrently(). MySQL
	// builds an InnoDB index online and SQLite has no other way, so neither
	// raises it.
	LintPlainIndex LintCode = "SB402"
)

// LongLockRows is the estimated row count from which a plain index build on
// Postgres is reported as a long lock (LintPlainIndex): a build over a
// million rows blocks writes for seconds on ordinary hardware. The estimate
// is the catalogue's (reltuples); a table never analysed has none and
// raises nothing.
const LongLockRows = 1_000_000

// lintCodeList is every code in order: what LintCodes returns.
var lintCodeList = []LintCode{
	LintDropTable, LintDropColumn, LintDropIndex, LintDropConstraint, LintDropExtension,
	LintSetNotNull, LintAddForeignKey, LintCheck, LintValidateConstraint, LintTypeChange, LintUniqueIndex, LintCollationChange,
	LintOlderRefused, LintGenerationNotRaised, LintOlderBreaks, LintEnumLabel,
	LintRewrite, LintPlainIndex,
	LintStaleHint,
}

// LintCodes is every code Lint can report, in order: what a command line
// checks an --ignore against.
func LintCodes() []LintCode { return slices.Clone(lintCodeList) }

// lintKinds is the codes each kind of change raises by itself, written out
// for every kind, an empty list for one that raises none: SB1xx, SB2xx,
// SB304 and SB402. Whether a listed code is raised may still depend on the change
// (lintChange); a code not listed for a kind is never raised by it.
var lintKinds = map[ChangeKind][]LintCode{
	ChangeCreateTable:        {},
	ChangeAddColumn:          {},
	ChangeAddIndex:           {LintUniqueIndex, LintPlainIndex},
	ChangeRebuildIndex:       {LintPlainIndex},
	ChangeReplaceIndex:       {LintUniqueIndex, LintPlainIndex},
	ChangeSetDefault:         {},
	ChangeDropDefault:        {},
	ChangeSetNotNull:         {LintSetNotNull},
	ChangeDropNotNull:        {},
	ChangeAlterType:          {LintTypeChange},
	ChangeAddForeignKey:      {LintAddForeignKey},
	ChangeAddCheck:           {LintCheck},
	ChangeReplaceCheck:       {LintCheck},
	ChangeValidateConstraint: {LintValidateConstraint},
	ChangeRenameTable:        {},
	ChangeRenameColumn:       {},
	ChangeRenameIndex:        {},
	ChangeRenameConstraint:   {},
	ChangeDropTable:          {LintDropTable},
	ChangeDropColumn:         {LintDropColumn},
	ChangeDropIndex:          {LintDropIndex},
	ChangeDropConstraint:     {LintDropConstraint},
	ChangeComment:            {},
	ChangeCreateExtension:    {},
	ChangeDropExtension:      {LintDropExtension},
	// CREATE TYPE locks no table, holds no row to check, and a release from
	// before it never meets the type: nothing to report.
	ChangeCreateEnum:   {},
	ChangeAddEnumValue: {LintEnumLabel},
	// A move runs no statement and changes nothing a release reads.
	ChangeMoveTable: {},
	// SB207 is any change's that carries a collation change, which a
	// MySQL MODIFY COLUMN or a SQLite rebuild may fold under another kind.
	ChangeAlterCollation: {},
	ChangeAlterGenerated: {},
	ChangeAlterSetting:   {},
}

// lintAnyKind is the codes any change may raise whatever its kind, from its
// effect, its Rewrites flag or, for SB207, a collation change it carries. A
// SQLite rebuild of any kind that leaves out a retired foreign key raises
// SB104 for that key too, under the key's own object.
var lintAnyKind = []LintCode{LintCollationChange, LintOlderRefused, LintGenerationNotRaised, LintOlderBreaks, LintRewrite}

// Diagnostic is one thing Lint reports about one change.
type Diagnostic struct {
	// Code is what kind of finding it is.
	Code LintCode
	// Owner is the change's owner, "app" for an extension.
	Owner string
	// Object is the change's object path, as Change.Object writes it.
	Object string
	// Kind is the change's kind.
	Kind ChangeKind
	// Message says what may happen and what to do, in one line.
	Message string
}

// String is the diagnostic on one line: code, owner, object and message.
func (d Diagnostic) String() string {
	return string(d.Code) + " " + d.Owner + ": " + d.Object + ": " + d.Message
}

// Lint is every Diagnostic the plan PlanDB would return raises, in plan
// order, each code at most once per object: read-only, like PlanDB, and
// made with the same Config, so a drop is linted only under AllowDrop, or
// where its retirement says Always, and a narrowing only under AllowTypeChange, as they would run. It returns
// PlanDB's error when the plan is refused.
func Lint(ctx context.Context, db *sql.DB, cfg Config, cs ...Contribution) ([]Diagnostic, error) {
	s, err := open(ctx, db, cfg, cs)
	if err != nil {
		return nil, err
	}
	defer s.close()
	rp, err := s.plans(ctx)
	if err != nil {
		return nil, err
	}
	var changes []change
	floors := map[string]lintFloor{}
	changes = append(changes, rp.extensions.changes...)
	for _, p := range rp.owners {
		floors[p.o.c.Owner] = floorOf(p.rows)
		for _, cs := range [][]change{p.migrations, p.renames, p.changes} {
			for _, c := range cs {
				if c.kind != RowState && !c.recordOnly() {
					changes = append(changes, c)
				}
			}
		}
	}
	changes = append(changes, rp.drops.changes...)
	rows, err := s.estimates(ctx, changes)
	if err != nil {
		return nil, err
	}
	return lint(changes, render.DialectName(cfg.Dialect), cfg.Newer, floors, rows), nil
}

// lintFloor is what the ledger says of one owner's generations before the
// plan runs.
type lintFloor struct {
	// breaking is the highest generation of a breaking change row: a
	// release below it already refuses to start. Zero for none.
	breaking int64
	// state is the generation of the owner's last state row, and hasState
	// whether there is one.
	state    int64
	hasState bool
}

// floorOf reads an owner's rows, oldest first.
func floorOf(rows []AppliedMigration) lintFloor {
	var f lintFloor
	for _, r := range rows {
		if r.breaking() {
			f.breaking = max(f.breaking, r.Generation)
		}
		if r.Kind == RowState {
			f.state, f.hasState = r.Generation, true
		}
	}
	return f
}

// estimates is the estimated rows of every table a plain index change of
// changes builds on, on Postgres, by catalogue name; nothing elsewhere.
func (s *session) estimates(ctx context.Context, changes []change) (map[string]int64, error) {
	if render.DialectName(s.cfg.Dialect) != render.DialectPostgres {
		return nil, nil
	}
	var keys []string
	for _, c := range changes {
		if k, ok := plainIndexTable(c); ok && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	out := map[string]int64{}
	err := s.snapshot(ctx, func(q execQuerier) error {
		live, err := catalog.Read(ctx, q, s.cfg.Dialect, keys)
		if err != nil {
			return fmt.Errorf("migrate: reading the tables' row estimates: %w", err)
		}
		for k, t := range live.Tables {
			out[k] = t.EstimatedRows
		}
		return nil
	})
	return out, err
}

// plainIndexTable is the catalogue name of the table c builds an index on
// in its own transaction, without CONCURRENTLY, and whether c is such a
// change.
func plainIndexTable(c change) (string, bool) {
	if !slices.Contains(lintKinds[c.changeKind], LintPlainIndex) || !c.script.Transactional() {
		return "", false
	}
	// splitPath reads a line, a path then a field and its value.
	prefixes, _, _, err := splitPath(c.path + " field value")
	if err != nil {
		return "", false
	}
	t, ok, err := tableOf(prefixes)
	if err != nil || !ok {
		return "", false
	}
	return t.key(), true
}

// lint is the diagnostics of changes, pure: engine is the run's, policy its
// Config.Newer, floors what the ledger says of each owner and rows the
// estimates of the tables plain indexes are built on.
func lint(changes []change, engine string, policy NewerPolicy, floors map[string]lintFloor, rows map[string]int64) []Diagnostic {
	var out []Diagnostic
	seen := map[string]bool{}
	for _, c := range changes {
		for _, d := range lintChange(c, engine, policy, floors[c.owner], rows) {
			key := string(d.Code) + "\x00" + d.Owner + "\x00" + d.Object
			if !seen[key] {
				seen[key] = true
				out = append(out, d)
			}
		}
	}
	return out
}

// lintChange is the diagnostics of one change.
func lintChange(c change, engine string, policy NewerPolicy, f lintFloor, rows map[string]int64) []Diagnostic {
	var out []Diagnostic
	add := func(code LintCode, format string, args ...any) {
		out = append(out, Diagnostic{Code: code, Owner: c.owner, Object: c.path, Kind: c.changeKind, Message: fmt.Sprintf(format, args...)})
	}
	for _, code := range lintKinds[c.changeKind] {
		switch code {
		case LintDropTable:
			add(code, "drops the table and every row it holds (%s)", c.detail)
		case LintDropColumn:
			add(code, "drops the column and every value it holds (%s)", c.detail)
		case LintDropIndex:
			add(code, "drops the index; no data is lost, the queries it served slow down")
		case LintDropConstraint:
			add(code, "drops the constraint; the rule it held no longer holds")
		case LintDropExtension:
			add(code, "drops the extension (%s); Postgres refuses while an object uses it", c.detail)
		case LintSetNotNull:
			add(code, "makes the column NOT NULL; a NULL in it refuses the change and stops the owner's run")
		case LintAddForeignKey:
			add(code, "adds a foreign key; a row with no parent refuses the change and stops the owner's run")
		case LintCheck:
			add(code, "adds or changes a check; a row it fails refuses the change and stops the owner's run")
		case LintValidateConstraint:
			add(code, "validates a constraint held NOT VALID; a row it fails refuses the change and stops the owner's run")
		case LintTypeChange:
			// A type change's collation and unmodelled checks guard the
			// restatement, not the values; only a conversion check means
			// the change is not a widening.
			if c.check.has(CheckConvertsPostgres, CheckConvertsMySQL, CheckConvertsSQLite) {
				add(code, "changes the type in a way that is not a widening; a value that does not convert refuses the change")
			}
		case LintUniqueIndex:
			if c.check.has(CheckDuplicates) {
				add(code, "builds a unique index; duplicate keys refuse the change and stop the owner's run")
			}
		case LintEnumLabel:
			add(code, "adds an enum label (%s): a release from before it that is still running reads rows with a label its code does not know, and no run can remove the label again (Postgres cannot drop one); it commits on its own, so a script run by hand in one transaction fails here", c.detail)
		case LintPlainIndex:
			if k, ok := plainIndexTable(c); ok && engine == render.DialectPostgres && rows[k] >= LongLockRows {
				add(code, "builds the index without CONCURRENTLY on a table of about %d rows, estimated; writes wait for the whole build. Declare it Concurrently()", rows[k])
			}
		}
	}
	if c.rebuild != nil {
		for _, path := range c.rebuild.drops {
			out = append(out, Diagnostic{Code: LintDropConstraint, Owner: c.owner, Object: path, Kind: c.changeKind, Message: "drops the foreign key, which is retired and which the rebuild of its table cannot keep; the rule it held no longer holds"})
		}
	}
	if c.check.has(CheckCollationChange) {
		add(LintCollationChange, "changes the column's collation: every comparison, sort, LIKE and key on it changes meaning, and rows a primary or unique key holds apart that the new collation makes equal refuse the change and stop the owner's run")
	}
	if c.effect == EffectBreaking && c.owner != appOwner {
		before := "every generation may start"
		if f.breaking > 0 {
			before = fmt.Sprintf("a release below generation %d already refuses", f.breaking)
		}
		add(LintOlderRefused, "breaking: once it runs, a release of %s below generation %d refuses to start (%s); ship the new shape in one release and its removal in the next", c.owner, max(c.generation, f.breaking), before)
		if f.hasState && f.state >= c.generation {
			add(LintGenerationNotRaised, "breaking under generation %d, which the ledger's last state already records: a release at that generation from before this change starts and plans against the new shape; raise %s's Generation", c.generation, c.owner)
		}
		if policy == NewerAllow {
			add(LintOlderBreaks, "breaking under NewerAllow: an older release starts anyway, and its queries fail on the new shape")
		}
	}
	if c.rewrites {
		why := c.detail
		if _, after, ok := strings.Cut(why, "rewrites the table"); ok {
			why = "rewrites the table" + after
		}
		add(LintRewrite, "the engine rewrites the whole table under its strongest lock (%s)", why)
	}
	return out
}
