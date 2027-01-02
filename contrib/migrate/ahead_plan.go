package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// What a run refuses without reading a row, refused before its first change
// too: a later owner's plan (ErrRefused, ErrNewerDatabase, ErrUnknownMigration,
// a legacy ledger that cannot be adopted), a refused drop, a change that needs
// Config.Direct. The plans say it already, made from the database as it is
// before the run, and the error is the one the run would stop with.
//
// A plan made this early may refuse what the run itself clears: an earlier
// owner renames an index whose name this one takes, a hand-written migration
// drops the view that stands on a column. A release that would pass is never
// refused, so a refusal counts only while no change before it can touch what it
// is about (keeps): a change of another table, of a kind that frees no name, a
// write of other rows. Else the run goes on, and plans again right after each
// change that could (ran).

// keepingKinds are the changes that take nothing away another owner's plan
// could be refused for, on a table that plan does not read: they free no name
// and drop no object something depends on.
var keepingKinds = map[ChangeKind]bool{
	ChangeCreateTable:        true,
	ChangeAddColumn:          true,
	ChangeAddIndex:           true,
	ChangeRebuildIndex:       true,
	ChangeReplaceIndex:       true,
	ChangeSetDefault:         true,
	ChangeDropDefault:        true,
	ChangeSetNotNull:         true,
	ChangeDropNotNull:        true,
	ChangeAlterType:          true,
	ChangeAddForeignKey:      true,
	ChangeAddCheck:           true,
	ChangeReplaceCheck:       true,
	ChangeValidateConstraint: true,
	ChangeComment:            true,
	ChangeAlterCollation:     true,
	ChangeAlterGenerated:     true,
	ChangeAlterSetting:       true,
	// A name given up, an object gone, a type or an extension come.
	ChangeRenameTable:      false,
	ChangeRenameColumn:     false,
	ChangeRenameIndex:      false,
	ChangeRenameConstraint: false,
	ChangeDropTable:        false,
	ChangeDropColumn:       false,
	ChangeDropIndex:        false,
	ChangeDropConstraint:   false,
	ChangeCreateExtension:  false,
	ChangeCreateEnum:       false,
	ChangeAddEnumValue:     false,
	ChangeDropExtension:    false,
	// It writes the ledger for a table another owner had.
	ChangeMoveTable: false,
}

// watched is what a refusal that reads no row is about.
type watched struct {
	// tables are the bare names of the tables it is about: one of the same name
	// in another schema is taken for it.
	tables []string
	// ledger is true for a refusal the ledger alone decides, which a change of
	// a table leaves as it is.
	ledger bool
}

// keeps reports whether c, which runs first, leaves a refusal about w as it is.
// through are the names code can write other tables through.
func (w watched) keeps(c change, through []string) bool {
	switch {
	case c.changeKind == ChangeMoveTable:
		return false
	case !c.makes():
		return true
	case c.kind == RowMigration || c.kind == RowStatement:
		code := writesOf(c)
		return code.rows && !code.mayWrite(w.tables) && !code.mayWrite(through)
	case c.runsCode():
		return false
	case w.ledger:
		return true
	case c.rebuild != nil && len(c.rebuild.drops) > 0:
		// It leaves foreign keys out, which another table may wait for.
		return false
	}
	return keepingKinds[c.changeKind] && c.table != "" && !slices.Contains(w.tables, bareName(c.table))
}

// bareName is the table's own name in ref, a qualified and quoted one.
func bareName(ref string) string {
	names := sqliteNames(ref)
	if len(names) == 0 {
		return ref
	}
	return names[len(names)-1].text
}

// settled reports whether every change that runs before the pass's place leaves
// a refusal about w as it is, and has the run ask again after one that may not.
func (a *asking) settled(ctx context.Context, w watched) (bool, error) {
	if len(a.before) > 0 {
		if err := a.readThrough(ctx); err != nil {
			return false, err
		}
	}
	if slices.ContainsFunc(a.passed, func(c change) bool { return !w.keeps(c, a.through) }) {
		a.watch(w)
		return false, nil
	}
	return true, nil
}

// watch has the run ask again after a change that may take away what w is about.
func (a *asking) watch(w watched) {
	a.s.ahead.watch, a.s.ahead.through = append(a.s.ahead.watch, w), a.through
}

// ran has the run ask again before its next change when c, which ran, is what a
// check or a refusal waited for.
func (a *askedAhead) ran(c change) {
	if a.waiting && c.runsCode() || slices.ContainsFunc(a.watch, func(w watched) bool { return !w.keeps(c, a.through) }) {
		a.due = true
	}
}

// restPlan is the rest of a run planned from one snapshot, as the run would go
// on from where it is.
type restPlan struct {
	// owners are the plans up to the one that stops, that one included.
	owners []ownerPlan
	// stop is the error the run would stop with at the last of owners, or
	// planning the one after them failed with, and about what it is of.
	stop  error
	about watched
	drops dropPhase
}

// planRest plans s.owners[from:], and the drops when no owner stops.
func (s *session) planRest(ctx context.Context, from int) (restPlan, error) {
	var out restPlan
	err := s.snapshot(ctx, func(q execQuerier) error {
		for _, o := range s.owners[from:] {
			p, err := s.plan(ctx, s.live(q), o)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				out.stop, out.about = err, s.aboutOwner(ownerPlan{o: o})
				return nil
			}
			out.owners = append(out.owners, p)
			if p.stop != nil {
				out.stop, out.about = p.stop, s.aboutOwner(p)
				return nil
			}
		}
		drops, err := s.dropPlan(ctx, s.live(q), append(slices.Clone(s.dropping), current(out.owners)...))
		if err != nil {
			// Left to the drop phase, which reads what the run made.
			return ctx.Err()
		}
		out.drops = drops
		return nil
	})
	return out, err
}

// aboutOwner is what a stop at p's owner is about: the tables its plan reads
// for a plan that is refused, and the ledgers for one that judged those alone.
func (s *session) aboutOwner(p ownerPlan) watched {
	var w watched
	var refused refusedPlan
	if p.stop != nil && !errors.As(p.stop, &refused) {
		w.ledger, w.tables = true, []string{s.ledger.table.Name}
		for _, f := range s.legacy(p.o) {
			w.tables = append(w.tables, f.Table)
		}
		return w
	}
	for _, t := range slices.Concat(p.o.tables, p.o.extends) {
		w.tables = append(w.tables, t.desc.Name)
		for _, fk := range t.desc.ForeignKeys {
			w.tables = append(w.tables, keyTable(fk.RefTable).Name)
		}
	}
	for _, t := range p.live.Tables {
		w.tables = append(w.tables, t.Name)
	}
	return w
}

// beforeChange asks what may refuse the run from s.owners[from] on, when c,
// which is about to run, is the first change since the run has to ask. A change
// of the ledger alone counts: a generation recorded is one the release before
// finds newer than itself. A zero c is the adoption of a legacy ledger.
func (s *session) beforeChange(ctx context.Context, res *Result, from int, c change) error {
	if !s.ahead.due {
		return nil
	}
	rest, err := s.planRest(ctx, from)
	if err != nil {
		return err
	}
	a := newAsking(s)
	a.first = c.kind != ""
	if c.kind == RowExtension {
		a.passes(c)
	}
	for i, p := range rest.owners {
		if p.stop != nil || p.older {
			continue
		}
		if err := a.owner(ctx, p); err != nil {
			s.keepAll(ctx, res, rest.owners[:i])
			return err
		}
	}
	if rest.stop != nil {
		ok, err := a.settled(ctx, rest.about)
		if err != nil || !ok {
			return err
		}
		s.keepAll(ctx, res, rest.owners)
		return rest.stop
	}
	return a.drops(ctx, res, rest)
}

// keepAll keeps what the plans found, of owners the run does not come to.
func (s *session) keepAll(ctx context.Context, res *Result, plans []ownerPlan) {
	for _, p := range plans {
		s.keep(ctx, res, p)
	}
}

// owner asks what p's changes may be refused for, in the order they run.
func (a *asking) owner(ctx context.Context, p ownerPlan) error {
	for _, m := range p.migrations {
		if len(a.s.withoutDirect([]change{m})) > 0 {
			return fmt.Errorf("migrate: %s: %s: %w", m.owner, m.path, ErrPoolerNeedsDirect)
		}
		a.passes(m)
	}
	for _, r := range p.renames {
		a.passes(r)
	}
	a.tables.plan(p)
	for _, c := range p.changes {
		if err := a.ask(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// drops asks what the drops at the end of the run may be refused for.
func (a *asking) drops(ctx context.Context, res *Result, rest restPlan) error {
	if rest.drops.stop == nil {
		for _, c := range rest.drops.changes {
			if err := a.ask(ctx, c); err != nil {
				a.s.keepAll(ctx, res, rest.owners)
				return err
			}
		}
		return nil
	}
	var w watched
	for _, t := range a.s.toDrop(append(slices.Clone(a.s.dropping), current(rest.owners)...)) {
		w.tables = append(w.tables, t.table.Name)
	}
	ok, err := a.settled(ctx, w)
	if err != nil || !ok {
		return err
	}
	a.s.keepAll(ctx, res, rest.owners)
	a.s.found(ctx, res, rest.drops.findings)
	return rest.drops.stop
}

// askCatalogue asks k, a check of c that reads the catalogue, while every
// change before it leaves what it reads as it is. A table another drop of the
// run takes away first references nothing.
func (a *asking) askCatalogue(ctx context.Context, c change, k DataCheck) error {
	if a.first {
		return nil
	}
	w := watched{tables: []string{keyTable(k.Table).Name}}
	rows := checkRows{table: k.Table, ahead: true}
	if len(a.before) > 0 {
		if err := a.readThrough(ctx); err != nil {
			return err
		}
	}
	for _, p := range a.passed {
		if k.Kind == CheckNotReferenced && p.changeKind == ChangeDropTable {
			rows.gone = append(rows.gone, bareName(p.table))
			continue
		}
		kept := w.keeps(p, a.through)
		if p.kind == RowChange && k.Kind != CheckNotReferenced {
			// Of one column: only what makes, names or types it counts.
			kept = bareName(p.table) != w.tables[0] || !opOf(p).decides(k, a.s.cfg.Dialect)
		}
		if !kept {
			a.watch(w)
			return nil
		}
	}
	if err := a.s.askAhead(ctx, k, rows); err != nil {
		return refusedAhead(c, err)
	}
	return nil
}

// beforeFiles asks what may refuse the operations the files next still have to
// run, when one is about to run and Up has to ask.
// A file holds no description of its tables, so a check that reads what an
// earlier pending operation makes, renames or rewrites is asked in its
// operation alone, as one waiting for an author's code is.
func (s *session) beforeFiles(ctx context.Context, next []pendingFile, rows []AppliedMigration) error {
	if !s.ahead.due {
		return nil
	}
	a := newAsking(s)
	var made []Op
	for _, p := range next {
		if p.record {
			continue
		}
		for i := p.from; i < len(p.file.Ops); i++ {
			if err := a.operation(ctx, p.file, i, rows, &made); err != nil {
				return fmt.Errorf("migrate: %s operation %d: %w", p.file.base(), i+1, err)
			}
		}
	}
	return nil
}

// operation asks what may refuse operation i of f, made being the ones that run
// before it, and adds it to them.
func (a *asking) operation(ctx context.Context, f File, i int, rows []AppliedMigration, made *[]Op) error {
	op := f.Ops[i]
	// An operation before it may write the row it would be judged by.
	again := op.Row != RowChange && op.Row != RowState && slices.ContainsFunc(*made, func(m Op) bool {
		return m.Row == op.Row && m.Owner == op.Owner && m.Name == op.Name
	})
	if !again {
		if done, err := alreadyDone(f, i, rows, lastFileRow(rows)); err != nil || done {
			return err
		}
	}
	c, err := op.change(a.s.cfg, a.s.owners)
	if err != nil {
		return err
	}
	if len(a.s.withoutDirect([]change{c})) > 0 {
		return fmt.Errorf("migrate: %s: %s: %w", c.owner, c.path, ErrPoolerNeedsDirect)
	}
	c.check = slices.DeleteFunc(slices.Clone(c.check), func(k DataCheck) bool {
		return op.givesColumn(k) || rowCheckKinds[k.Kind] && slices.ContainsFunc(*made, func(m Op) bool { return m.decides(k, a.s.cfg.Dialect) })
	})
	if err := a.ask(ctx, c); err != nil {
		return err
	}
	*made = append(*made, op)
	return nil
}

// givesColumn reports whether the operation's own rebuild gives its table a column k
// reads, which the rows do not have before it.
func (op Op) givesColumn(k DataCheck) bool {
	return op.Rebuild != nil && slices.ContainsFunc(op.Rebuild.Adds, func(c RebuildColumn) bool {
		return readsColumn(sqliteddl.Dialect{}, k, c.Name)
	})
}

// decides reports whether what the operation makes of a table is what k reads
// of it: a column added, renamed or given other values, or the table made or
// rebuilt.
func (op Op) decides(k DataCheck, d render.Dialect) bool {
	if op.Row != RowChange {
		return false
	}
	on := func(name string) bool { return name != "" && op.Table == tableRef(keyTable(name)).Qualified(d) }
	checked, referenced := op.Table == k.Table || on(k.Table), on(k.RefTable)
	if !checked && !referenced {
		return false
	}
	switch op.Kind {
	case ChangeCreateTable, ChangeRenameTable:
		return true
	case ChangeAddColumn, ChangeRenameColumn, ChangeAlterType, ChangeAlterCollation, ChangeAlterGenerated:
	default:
		return op.Rebuild != nil
	}
	_, quoted, ok := strings.Cut(op.Object, " column ")
	column, err := strconv.Unquote(quoted)
	if op.Rebuild != nil || !ok || err != nil {
		return true
	}
	return checked && readsColumn(d, k, column) || referenced && slices.Contains(k.RefColumns, column)
}
