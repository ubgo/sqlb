package migrate

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/schema"
)

// A table moves between owners when the release that declared it in one
// contribution declares it in another, with its rows kept: a plugin's table
// the core takes over, a module split in two. Without a hint the new owner
// adopts the table when it is declared exactly as the database has it, and
// is refused on any difference, since its own recorded state never declared
// the table's objects (recorded.go). Contribution.Moves says where the table
// came from, and a plan then does three things (docsi spec
// MIGRATE_MOVEDFROM_SPEC):
//
//   - Inheritance: until the new owner's own state names the table, what the
//     newest state of the previous owner that declared it as its own
//     recorded for it counts as the new owner's recorded state, so a
//     difference on an object the previous owner declared is a change.
//   - The move row: one ChangeMoveTable change of the new owner that runs no
//     statement, record-only like a statement a migration already did, not
//     written twice.
//   - The previous owner's state: when that owner is not a contribution of
//     the run and its last state still declares the table, a state row of
//     it without the table, one generation above its highest, so an older
//     release that still has it is older for it and changes nothing there,
//     and the versioned fold no longer holds the table twice. An owner in
//     the run writes its own state row, as every owner does.
//
// Each is a change of its own with its own row (decision A); a run that stops
// between any two of them leaves the next to plan what is left. The source
// is the planner's, so versioned mode plans a move as Auto does.

// movePlan is what an owner's moves add to its plan.
type movePlan struct {
	// prev is the owner's recorded state with every inherited table's
	// objects added.
	prev recordedState
	// changes are the move rows, by table path, then the previous owners'
	// state rows, by owner.
	changes []change
	// findings are the refusals: a table the previous owner held that the
	// database no longer has.
	findings []Finding
}

// movedTable is one move of the owner, resolved against its tables.
type movedTable struct {
	from string
	// desc is the declared table.
	desc schema.Table
	// paths is the table's path under its declared name and then under
	// every old name its rename hints give, the names the previous owner
	// may have recorded it under.
	paths []string
	// names are the same names, bare, in the same order.
	names []string
}

// moves is o's moves resolved against its tables and hints h, sorted by the
// declared table's path. Validation refused a move whose table o does not
// declare, so every move resolves.
func (o owned) moves(h hints) []movedTable {
	var out []movedTable
	for _, m := range o.c.Moves {
		i := slices.IndexFunc(o.tables, func(t ownedTable) bool {
			return t.desc.Schema == m.table.Schema && t.desc.Name == m.table.Name
		})
		if i < 0 {
			continue
		}
		desc := o.tables[i].desc
		tp := tablePath(desc)
		mt := movedTable{from: m.from, desc: desc, paths: []string{tp}, names: []string{desc.Name}}
		for _, old := range h.renamedFrom[tp] {
			mt.paths = append(mt.paths, tablePath(schema.Table{Schema: desc.Schema, Name: old}))
			mt.names = append(mt.names, old)
		}
		out = append(out, mt)
	}
	slices.SortFunc(out, func(a, b movedTable) int { return strings.Compare(a.paths[0], b.paths[0]) })
	return out
}

// planMoves plans o's moves: prev is o's last recorded state, rows every
// ledger row and live the catalogue of o's tables under every name its
// hints give them, all read from src.
func (s *session) planMoves(ctx context.Context, src source, o owned, h hints, prev recordedState, rows []AppliedMigration, live catalog.Snapshot) (movePlan, error) {
	mp := movePlan{prev: prev}
	moves := o.moves(h)
	if len(moves) == 0 {
		return mp, nil
	}
	inRun := map[string]bool{}
	for _, other := range s.owners {
		inRun[other.c.Owner] = true
	}
	history := map[string][]stateRecord{}
	// leaving is, for each previous owner not in the run whose last state
	// still declares a moved table, the paths it declares them under.
	leaving := map[string][]string{}
	for _, m := range moves {
		states, ok := history[m.from]
		if !ok {
			var err error
			if states, err = src.ownerStates(ctx, m.from); err != nil {
				return movePlan{}, err
			}
			history[m.from] = states
		}
		if len(states) > 0 && !inRun[m.from] {
			if held, ok := heldUnder(states[len(states)-1].text, m.paths); ok {
				leaving[m.from] = append(leaving[m.from], held)
			}
		}
		if slices.ContainsFunc(m.paths, prev.declares) {
			// The owner's own state names the table: the move is done, or
			// was made by adoption before the hint was written, and only a
			// previous owner's stale state can be left (leaving).
			continue
		}
		base, held, found := newestHolding(states, m.paths)
		if !found {
			// The previous owner never held it here: a fresh database.
			continue
		}
		tp := m.paths[0]
		if !slices.ContainsFunc(m.names, func(n string) bool { _, ok := live.Tables[catalog.Key(m.desc.Schema, n)]; return ok }) {
			mp.findings = append(mp.findings, Finding{Owner: o.c.Owner, Object: tp, Refused: true, Message: fmt.Sprintf(
				"moved from owner %q, whose recorded state declares it as %s, and the database has no such table: its rows are gone; restore the table, or remove the MovedFrom hint to create it empty", m.from, held)})
			continue
		}
		mp.prev = mp.prev.inherit(base, held)
		detail := "moved from owner " + quote(m.from)
		if i := slices.Index(m.paths, held); i > 0 {
			detail += ", which held it as " + quote(m.names[i])
		}
		if moveRecorded(rows, o.c.Owner, tp, detail) {
			continue
		}
		mp.changes = append(mp.changes, change{
			owner: o.c.Owner, kind: RowChange, changeKind: ChangeMoveTable, path: tp, effect: EffectAdditive,
			generation: int64(o.c.Generation), detail: detail, rows: true,
		})
	}
	for _, from := range sortedKeys(leaving) {
		c, err := leftState(from, history[from][len(history[from])-1].text, leaving[from], o.c.Owner, rows)
		if err != nil {
			return movePlan{}, err
		}
		mp.changes = append(mp.changes, c)
	}
	return mp, nil
}

// heldUnder is the path of paths under which the encoding text declares a
// table as its owner's own, not one it only extends or retired, and whether
// it does.
func heldUnder(text string, paths []string) (string, bool) {
	r, err := parseState(text)
	if err != nil {
		return "", false
	}
	for _, p := range paths {
		if r.declares(p) && !strings.Contains("\n"+text, "\n"+p+" extends true\n") {
			return p, true
		}
	}
	return "", false
}

// newestHolding is the newest of states that declares the table at one of
// paths as its own, parsed, with the path it declares it under.
func newestHolding(states []stateRecord, paths []string) (recordedState, string, bool) {
	for i := len(states) - 1; i >= 0; i-- {
		if held, ok := heldUnder(states[i].text, paths); ok {
			r, err := parseState(states[i].text)
			if err != nil {
				return recordedState{}, "", false
			}
			return r, held, true
		}
	}
	return recordedState{}, "", false
}

// inherit is r with every object base recorded at the table path held, or
// inside it, added, under the path base wrote: the diff reads the result
// through the owner's rename hints (recordedState.renamed), which move a
// path recorded under an old name onto the declared one.
func (r recordedState) inherit(base recordedState, held string) recordedState {
	out := recordedState{declared: map[string]bool{}, defaults: map[string]string{}, checks: map[string]string{}, collations: map[string]string{}, keyCollations: map[string]string{}, generated: map[string]string{}, raws: map[string]string{}, comments: map[string]string{}, tableDefaults: map[string]string{}}
	for p := range r.declared {
		out.declared[p] = true
	}
	for p, d := range r.defaults {
		out.defaults[p] = d
	}
	for p, c := range r.checks {
		out.checks[p] = c
	}
	for p, c := range r.collations {
		out.collations[p] = c
	}
	for p, c := range r.keyCollations {
		out.keyCollations[p] = c
	}
	for p, e := range r.generated {
		out.generated[p] = e
	}
	inside := func(p string) bool { return p == held || strings.HasPrefix(p, held+" ") }
	for p := range base.declared {
		if inside(p) {
			out.declared[p] = true
		}
	}
	for p, d := range base.defaults {
		if inside(p) {
			out.defaults[p] = d
		}
	}
	for p, c := range base.checks {
		if inside(p) {
			out.checks[p] = c
		}
	}
	for p, c := range base.collations {
		if inside(p) {
			out.collations[p] = c
		}
	}
	for p, c := range base.keyCollations {
		if inside(p) {
			out.keyCollations[p] = c
		}
	}
	for p, e := range base.generated {
		if inside(p) {
			out.generated[p] = e
		}
	}
	for _, m := range []struct{ into, own, base map[string]string }{{out.raws, r.raws, base.raws}, {out.comments, r.comments, base.comments}, {out.tableDefaults, r.tableDefaults, base.tableDefaults}} {
		maps.Copy(m.into, m.own)
		for p, text := range m.base {
			if inside(p) {
				m.into[p] = text
			}
		}
	}
	for _, s := range r.settingTables {
		out.addSetting(s.table, s.setting)
	}
	for _, s := range base.settingTables {
		if inside(s.table) {
			out.addSetting(s.table, s.setting)
		}
	}
	return out
}

// moveRecorded reports whether rows hold owner's move row for the table at
// path with detail: a run that stopped after it and before the owner's state
// row named the table.
func moveRecorded(rows []AppliedMigration, owner, path, detail string) bool {
	return slices.ContainsFunc(rows, func(r AppliedMigration) bool {
		return r.Owner == owner && r.Kind == RowChange && r.Detail == path+": "+detail
	})
}

// leftState is the state row of owner from, whose last state is text, once
// the tables it declares at paths moved to owner to: every line under those
// paths removed, at one generation above the highest any of its rows
// records.
func leftState(from, text string, paths []string, to string, rows []AppliedMigration) (change, error) {
	kept := stripTables(text, paths)
	dec, err := decodeEncoding(kept)
	if err != nil {
		return change{}, fmt.Errorf("migrate: %s's state without the tables moved to %s: %w", from, to, err)
	}
	var gen int64
	for _, r := range rows {
		if r.Owner == from {
			gen = max(gen, r.Generation)
		}
	}
	slices.SortFunc(paths, cmp.Compare[string])
	return change{
		owner: from, kind: RowState, path: "state", generation: gen + 1, state: kept,
		detail: fmt.Sprintf("%d tables; %s moved to owner %s", len(dec.tables), strings.Join(paths, ", "), quote(to)),
	}, nil
}

// stripTables is the encoding text with every line under the table paths
// removed.
func stripTables(text string, paths []string) string {
	lines := strings.SplitAfter(text, "\n")
	out := lines[:0:0]
	for _, line := range lines {
		if slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(line, p+" ") }) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "")
}
