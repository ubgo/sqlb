package migrate

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/render"
)

// Statements and steps are what an owner runs besides its definitions: a
// backfill once the column it fills exists, a function kept equal to its
// definition, logic SQL cannot say. They run after the owner's tables, in the
// order written, each as a change of its own with its ledger row, so a fresh
// database and one a hundred releases old reach the same place by the same
// path. On a fresh database the tables are created empty, so a backfill finds
// no row to fill and is recorded as done; on an old one it fills the rows
// that need it. That is why there is no condition such as "after this column
// was added": one order is enough.
//
// A statement is text, rendered from a builder, never a string a caller
// formats: what runs is what the ledger checksums, Changes.SQL prints and a
// reviewer reads. A Go step is a function, for logic SQL cannot say; it runs
// in the change's transaction and may not change the schema.

// Statement is one statement or Go step of an owner, made by Once, OnChange
// or Step. Its fields are unexported so its kind and name always come from
// one of those constructors; the zero value names nothing and validation
// refuses it. A statement's name names its ledger row, statement/<name> or
// step/<name>/<version>, so it is unique within its owner and holds no "/".
type Statement struct {
	kind statementKind
	// name is the author's name for it, which names its ledger row.
	name string
	// scripts are a Once or OnChange statement's scripts, in order; for each
	// engine the statement runs those that apply to it.
	scripts []EngineScript
	// version is a Step's version, 1 or more.
	version int
	// step is a Step's function.
	step StepFunc
	// doneBy names the hand-written migrations, any one of which already
	// did a Once statement's work: set by DoneBy, nil otherwise.
	doneBy []string
	// idempotent is true when the author of a Once statement stated that
	// running it twice does no harm: set by Idempotent.
	idempotent bool
	// migration names the hand-written migration whose work a Once
	// statement is: set by IsMigration, one name per call, which validation
	// refuses more than one of.
	migration []string
	// formerly are the scripts a Once statement ran as before a change that
	// leaves its work the same, one alternative per Formerly call.
	formerly [][]EngineScript
}

// Formerly is the Once statement s with the scripts it ran as in an earlier
// release whose text differs only in what does not change its work: a table
// its text names that a RenameTable hint of the same release renames, say.
// A ledger row recorded with the checksum of those scripts, rendered for the
// run's engine, counts as this statement having run: it is not run again,
// and it is neither a finding nor an OwnerStatus.Changed entry, where without
// Formerly a Once whose text changed after it ran is both. The scripts are
// never run. Validation refuses Formerly on an OnChange statement or a step,
// and a call with no script. Formerly returns a derived statement and leaves
// s as it was; called again, it adds another alternative.
func (s Statement) Formerly(scripts ...EngineScript) Statement {
	s.formerly = append(slices.Clone(s.formerly), slices.Clone(scripts))
	return s
}

// statementKind is how a statement decides whether to run. Its zero value is
// no kind: a Statement not made by a constructor.
type statementKind uint8

const (
	// runOnce runs once per name, ever.
	runOnce statementKind = iota + 1
	// runOnChange runs again whenever its rendered text changes.
	runOnChange
	// runStep runs a Go function once per name and version.
	runStep
)

// Once is a statement that runs once per name, ever: a backfill, a one-time
// conversion, data an owner seeds. The ledger records the checksum of the
// text it ran. A later release whose text differs does not run it again and
// does not fail: Auto reports it as a finding ("changed after it ran; give it
// a new name to run it again"), because a sqlb release that renders a builder
// differently must not stop every application that ran one. To run changed
// work, give it a new name.
//
// On MySQL, which commits DDL implicitly, a script other than Write runs
// alone and its row is written after it, so a process that dies between the
// two runs the statement again on the next start. Validation therefore
// refuses a Once with such a script for an owner that runs on MySQL unless
// it is marked Idempotent.
func Once(name string, scripts ...EngineScript) Statement {
	return Statement{kind: runOnce, name: name, scripts: scripts}
}

// DoneBy is the Once statement s, counted as already done on a database
// whose ledger records any one of the owner's hand-written migrations named,
// as a migration row or as a baseline row adoption made: the work a numbered
// migration did and the module moved out of it when it switched. There the
// statement is not run; its row is recorded without running it, checksummed
// over the text it would have run, so status and the state agree and no
// later start runs it. On a database whose ledger records none of the
// owner's numbered migrations, a fresh one, it runs as a Once does. On one
// that records some but none of these, it is refused rather than run: the
// name is misspelt, or the database is older than that migration, and
// running a non-idempotent statement a migration already ran would do its
// work twice; IsMigration is how a statement that is that migration's work
// runs there instead. Validation refuses DoneBy on an OnChange statement or
// a step, and a name the owner cannot have had: none of its
// Contribution.Migrations, when Config.Legacy names no old ledger of the
// owner's, or, when its entries give LegacyLedger.Known, a name neither Known
// nor Contribution.Migrations lists. DoneBy returns a derived statement and
// leaves s as it was; called again, it adds the names.
func (s Statement) DoneBy(migration string, more ...string) Statement {
	names := make([]string, 0, len(s.doneBy)+1+len(more))
	s.doneBy = append(append(append(names, s.doneBy...), migration), more...)
	return s
}

// IsMigration is the Once statement s, its author stating that it is the
// work of the owner's hand-written migration m: the work m did, moved into a
// statement when the module switched. From that fact both halves follow. On a
// database whose ledger records m (as a migration or baseline row, or the
// rows adopting will make) the statement is recorded without running, as
// DoneBy(m) does. On a database whose ledger records some of the owner's
// numbered migrations but not m, and that is provably older than m, it runs,
// because m's work was never done there; DoneBy alone refuses that database,
// which then has to reach m with the last numbered release before it can
// switch. On a fresh database it runs, as any Once does.
//
// Provably older: when the owner's Config.Legacy entries give
// LegacyLedger.Known, m is in Known and the ledger does not record it.
// Without Known, every numbered migration the ledger records for the owner
// sorts before m, compared as bytes, so numbered names must sort in the order
// they ran (zero-padded: 0009 before 0010); a missing m with a later name
// recorded is a misspelt name, or names that do not sort, and is refused
// rather than run, since running it where m's work was done would do it
// twice. A statement can be the work of one migration only; DoneBy may still
// name others whose recording also counts it as done. Validation refuses
// IsMigration on an OnChange statement or a step, more than one call, and a
// name DoneBy would refuse. It returns a derived statement and leaves s as it
// was.
//
// It is a fact about the statement rather than a switch on the run, so the
// author can only say it where it is true: a statement that is not m's work
// must not run on a database older than m, and DoneBy alone stays the default.
func (s Statement) IsMigration(m string) Statement {
	s.migration = append(slices.Clip(s.migration), m)
	return s
}

// doneNames is every migration whose recording counts the statement as
// done: DoneBy's names, then IsMigration's when DoneBy does not name it.
func (s Statement) doneNames() []string {
	out := slices.Clone(s.doneBy)
	for _, m := range s.migration {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// Idempotent is the Once statement s, its author stating that running it a
// second time does no harm. That is what MySQL needs of a Once statement with
// any script but Write: it commits DDL, and runs Raw text, outside the
// change's transaction, writing the ledger row afterwards, so a crash between
// the two runs the statement again on the next start. A statement is
// repeatable when each part either finds its work done or does it again to
// the same end: CREATE ... IF NOT EXISTS, an IfNotExists builder (a SkipIf
// guard on MySQL), CREATE OR REPLACE, DROP ... IF EXISTS before a CREATE, an
// UPDATE whose WHERE finds only the rows still to change. Nothing in a script
// says this reliably: the guard is SQL text, and a Portable script shows it
// only in a MySQL rendering a run on another engine never makes. So the
// author says it, at the call site a reviewer reads, and validation takes it
// as said. It changes neither when the statement runs nor its text, so it is
// not part of the owner's state; on Postgres and SQLite, where the statement
// commits with its row, it changes nothing. Validation refuses it on an
// OnChange statement, which must be idempotent already, and on a step, which
// runs in one transaction with its row on every engine. It returns a derived
// statement and leaves s as it was.
func (s Statement) Idempotent() Statement {
	s.idempotent = true
	return s
}

// OnChange is a statement that runs again whenever its rendered text
// differs from the text the ledger recorded: a definition the database must
// keep equal to the code, CREATE OR REPLACE FUNCTION or VIEW. It must be
// idempotent, since a sqlb release that only renders it differently runs it
// again. A run again updates the statement's one ledger row, never adds a
// second, so it can change any number of times.
func OnChange(name string, scripts ...EngineScript) Statement {
	return Statement{kind: runOnChange, name: name, scripts: scripts}
}

// StepFunc is a Go step's work. tx is the change's transaction, holding the
// migration lock, so what the step writes commits with its ledger row or not
// at all; on MySQL too, where a step runs in one InnoDB transaction. A step
// may read and write rows; it may not change the schema, which only the
// definitions and statements do, and on MySQL a schema change would also
// commit the transaction before its row. An error rolls the step back, and
// the run stops with it.
type StepFunc func(ctx context.Context, tx sqlb.DBTX) error

// Step is a Go step, for work SQL cannot say. It runs once per name and
// version: its row is step/<name>/<version>, and raising version runs it
// again, which is how a step whose logic changed is run once more. It runs
// on every engine the owner runs on, so it is the step's own business to
// branch on the engine where it must.
func Step(name string, version int, fn StepFunc) Statement {
	return Statement{kind: runStep, name: name, version: version, step: fn}
}

// Builder is a statement builder that renders DDL for its own engine, such
// as pg.CreateFunction(...), pg.CreateView(...) or ddl.NewAlterTable(d, t):
// what Postgres, SQLite, MySQL and Portable take. Its Script carries the
// flags the runner honours, so a statement that cannot run in a transaction
// runs alone.
type Builder interface {
	// Build renders the statements, in the order they run.
	Build() (ddl.Script, error)
}

// WriteStatement is a core INSERT, UPDATE or DELETE ready to build:
// sqlb.InsertReady, sqlb.FilteredUpdate or sqlb.FilteredDelete, what Write
// takes. Build is in the interface because only a statement complete enough
// to build has it, so an UPDATE still waiting for its WHERE is not one;
// WriteSQL is how Write renders it with every value as a literal.
type WriteStatement interface {
	// Build renders the statement with its values bound.
	Build() (sqlb.Query, error)
	// WriteSQL renders the statement into b through args.
	WriteSQL(b *strings.Builder, args *render.Args)
}

// RawSQL is SQL text Raw runs as it is written. It is a named string type, not
// an alias, so a string variable cannot be passed to Raw without an explicit
// conversion: text assembled at run time has to say so at the call site, where
// a reviewer sees it. A constant converts by itself.
type RawSQL string

// EngineScript is one script of a statement: a builder's result, and the
// engines it is for. Make it with Postgres, SQLite, MySQL, Portable, Write or
// Raw; the zero value is for no engine, and validation refuses it. It is
// named for what tells it apart from the ddl.Script a Migration and a Change
// carry: a ddl.Script is statements already rendered, and an EngineScript is
// a builder rendered only for the engine a run is on.
type EngineScript struct {
	// engine is the one engine the script is for, when every is false.
	engine Engine
	// every is true for a script rendered in the run's dialect on every
	// engine: Portable and Write.
	every bool
	// build renders the script in the run's dialect; nil for the zero value.
	build func(d render.Dialect) (ddl.Script, error)
	// rows is true when the script writes rows only, which MySQL can roll
	// back: Write.
	rows bool
}

// Postgres is a script for Postgres only, built by b, a pg builder.
func Postgres(b Builder) EngineScript { return engineBuilder(EnginePostgres, b) }

// SQLite is a script for SQLite only, built by b, a sqlite builder.
func SQLite(b Builder) EngineScript { return engineBuilder(EngineSQLite, b) }

// MySQL is a script for MySQL only, built by b, a mysql builder.
func MySQL(b Builder) EngineScript { return engineBuilder(EngineMySQL, b) }

// Portable is a script for every engine, built by b, a core ddl builder the
// contribution made in the run's dialect, as it makes its tables.
func Portable(b Builder) EngineScript {
	s := engineBuilder("", b)
	s.every = s.build != nil
	return s
}

// engineBuilder is a script for engine e built by b; the zero script for a
// nil builder, which validation refuses.
func engineBuilder(e Engine, b Builder) EngineScript {
	if isNil(b) {
		return EngineScript{}
	}
	return EngineScript{engine: e, build: func(render.Dialect) (ddl.Script, error) { return b.Build() }}
}

// Write is a script for every engine that writes rows: a core INSERT, UPDATE
// or DELETE, rendered in the run's dialect with every value written as a
// literal, as DDL is. The statement is therefore whole text, checksummed and
// printed with its values, and a value the dialect cannot write faithfully
// stops validation rather than being guessed. An engine clause renders only
// under its own dialect, so a Postgres-only clause in a SQLite run is refused
// the same way. It is the backfill's script: an UPDATE whose WHERE finds the
// rows that need it, none on a fresh database.
func Write(w WriteStatement) EngineScript {
	if isNil(w) {
		return EngineScript{}
	}
	return EngineScript{every: true, rows: true, build: func(d render.Dialect) (ddl.Script, error) {
		args := render.NewInlineArgs(d)
		var b strings.Builder
		w.WriteSQL(&b, args)
		if err := args.Err(); err != nil {
			return nil, err
		}
		return ddl.Script{{SQL: b.String(), Transactional: true}}, nil
	}}
}

// Raw is the escape hatch: sql for engine e, run as written inside the
// change's transaction, except on MySQL, where the change runs alone with its
// row written after it, since text can hold DDL, which MySQL commits
// implicitly; a Once statement with a MySQL Raw script must therefore be
// Idempotent. It is for what no builder renders yet; prefer a builder, whose
// flags say when a statement cannot run in a transaction, and Write for rows.
// Empty sql makes the zero script, which validation refuses.
func Raw(e Engine, sql RawSQL) EngineScript {
	if sql == "" {
		return EngineScript{}
	}
	st := ddl.Statement{SQL: string(sql), Transactional: true}
	return EngineScript{engine: e, build: func(render.Dialect) (ddl.Script, error) { return ddl.Script{st}, nil }}
}

// applies reports whether the script runs on engine, a render.DialectName.
func (s EngineScript) applies(engine string) bool {
	return s.build != nil && (s.every || string(s.engine) == engine)
}

// aloneOnMySQL is the number, from 1, of the first of s's scripts that runs
// on MySQL and is not Write: one MySQL runs alone, its ledger row written
// after it. Zero when there is none, as for a step.
func (s Statement) aloneOnMySQL() int {
	for i, sc := range s.scripts {
		if sc.applies(string(EngineMySQL)) && !sc.rows {
			return i + 1
		}
	}
	return 0
}

// path names the statement in a finding, a refusal and a change, as the
// canonical encoding names it: statement "backfill_paid", step "index_labels".
func (s Statement) path() string {
	if s.kind == runStep {
		return "step " + quote(s.name)
	}
	return "statement " + quote(s.name)
}

// render is the statement's text on d's engine: every script that applies,
// in order. A Step has none. It also reports whether every script that
// applies only writes rows.
func (s Statement) render(d render.Dialect) (script ddl.Script, rows bool, err error) {
	engine := render.DialectName(d)
	rows = true
	for i, sc := range s.scripts {
		if !sc.applies(engine) {
			continue
		}
		part, err := sc.build(d)
		if err != nil {
			return nil, false, fmt.Errorf("script %d: %w", i+1, err)
		}
		script = append(script, part...)
		rows = rows && sc.rows
	}
	return script, rows, nil
}

// ownedStatement is a statement with its text rendered for the run's engine,
// as validation renders it before the run uses a connection.
type ownedStatement struct {
	s Statement
	// script is the statement's text on the run's engine; empty for a Step.
	script ddl.Script
	// former is the checksum of each of s's Formerly alternatives on the
	// run's engine.
	former []string
	// rows is true when the statement only writes rows: a Step, or a
	// statement whose every script is Write.
	rows bool
}

// statementChanges is what the owner's statements and steps need, given its
// ledger rows: each that must run, in the order written, as a change after
// the tables'; and for each Once whose text changed after it ran, its row's
// name for OwnerStatus.Changed and a finding, since it is not run again.
// numbered is the owner's hand-written migrations the ledger records, as
// migration or baseline rows, the rows adopting would make counted, and
// planned the plan's migrations that run before the statements, and known
// the checksums of the owner's LegacyLedger.Known by name, nil when its
// entries give none: what a Once with DoneBy or IsMigration is judged by
// (doneByChange).
func statementChanges(o owned, rows []AppliedMigration, numbered map[string]AppliedMigration, planned []change, known map[string]string) (changes []change, changed []string, findings []Finding) {
	ran := map[string]AppliedMigration{}
	for _, r := range rows {
		if r.Kind == RowStatement || r.Kind == RowStep {
			ran[r.Name] = r
		}
	}
	for _, st := range o.statements {
		s := st.s
		c := change{owner: o.c.Owner, kind: RowStatement, path: s.path(), generation: int64(o.c.Generation), name: s.name, script: st.script, rows: st.rows}
		if s.kind == runStep {
			if _, ok := ran[stepRowName(s.name, s.version)]; ok {
				continue
			}
			c.kind, c.version, c.step = RowStep, s.version, s.step
			c.detail = "Go step, version " + strconv.Itoa(s.version)
			changes = append(changes, c)
			continue
		}
		prev, ok := ran[statementRowName(s.name)]
		sum := Checksum(st.script)
		switch {
		case !ok && s.kind == runOnce && len(s.doneNames()) > 0:
			var refused *Finding
			if c, refused = doneByChange(c, s, st.script, numbered, planned, known); refused != nil {
				findings = append(findings, *refused)
				continue
			}
		case !ok && s.kind == runOnce:
			c.detail = "run once"
		case !ok:
			c.detail = "run on change, not run before"
		case prev.Checksum == sum:
			continue
		case s.kind == runOnce && slices.Contains(st.former, prev.Checksum):
			// It ran as one of its Formerly scripts: the same work.
			continue
		case s.kind == runOnce:
			changed = append(changed, prev.Name)
			findings = append(findings, Finding{Owner: o.c.Owner, Object: s.path(), Message: fmt.Sprintf(
				"changed after it ran: it ran with checksum %s and its text now has %s; left as it ran, not run again (a sqlb release that renders it differently is the likely cause; to run changed work, give it a new name)", prev.Checksum, sum)})
			continue
		default:
			c.detail, c.replaces = "run on change, its text changed since it ran", true
		}
		changes = append(changes, c)
	}
	return changes, changed, findings
}

// doneByChange is c, the change of a Once statement s with DoneBy or
// IsMigration that has no row, once judged against the owner's numbered
// migrations. When the ledger records one of the migrations named, or the
// plan runs one before the statements, c runs nothing and records the
// statement's row, checksummed over text, the statement's text on the run's
// engine. When the ledger records none of the owner's numbered migrations, a
// fresh database, c runs the statement. When it records some but none of
// these, c runs the statement if it is the work of a migration the database
// is provably older than (olderThan), and is refused otherwise: the name is
// misspelt or the database is older than that migration, and running it
// could do the migration's work twice.
func doneByChange(c change, s Statement, text ddl.Script, numbered map[string]AppliedMigration, planned []change, known map[string]string) (change, *Finding) {
	names := s.doneNames()
	for _, m := range names {
		_, recorded := numbered[m]
		if recorded || slices.ContainsFunc(planned, func(p change) bool { return p.name == m }) {
			c.doneBy, c.text, c.script, c.rows = m, text, nil, true
			c.detail = "done by migration " + quote(m) + ", recorded without running"
			return c, nil
		}
	}
	if len(numbered) == 0 {
		c.detail = "run once"
		return c, nil
	}
	if len(s.migration) > 0 {
		m := s.migration[0]
		later, older := olderThan(m, numbered, known)
		if older {
			c.detail = "run once: the work of migration " + quote(m) + ", which this database is older than"
			return c, nil
		}
		return c, &Finding{Owner: c.owner, Object: c.path, Refused: true, Message: fmt.Sprintf(
			"is the work of migration %s, which the ledger does not record for the owner, though it records %s, which sorts after it: the name is misspelt, or the owner's numbered names do not sort in the order they ran (zero-pad them, or give Config.Legacy's entries LegacyLedger.Known); run here, the statement could do that migration's work a second time",
			quote(m), strings.Join(quoteAll(later), ", "))}
	}
	return c, &Finding{Owner: c.owner, Object: c.path, Refused: true, Message: fmt.Sprintf(
		"done by %s, which the ledger does not record for the owner, though it records %d of the owner's numbered migrations: the name is misspelt, or the database is older than that migration, which DoneBy alone does not support; run here, the statement could do that migration's work a second time. Correct the name, mark the statement IsMigration when it is that migration's work, or bring the database to that migration with the release before the switch first",
		strings.Join(quoteAll(names), " or "), len(numbered))}
}

// olderThan reports whether a database whose ledger records numbered, the
// owner's numbered migrations, and not m is provably older than m: with
// known, the owner's LegacyLedger.Known, when Known lists m, since every row
// Known does not list is reported as newer; without, when every name
// recorded sorts before m as bytes. later is the names recorded that sort
// after m, sorted, which make the database not provably older.
func olderThan(m string, numbered map[string]AppliedMigration, known map[string]string) (later []string, older bool) {
	if known != nil {
		_, older = known[m]
		return nil, older
	}
	for name := range numbered {
		if name > m {
			later = append(later, name)
		}
	}
	slices.Sort(later)
	return later, len(later) == 0
}

// quoteAll is each name quoted, in order.
func quoteAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = quote(n)
	}
	return out
}
