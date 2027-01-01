package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ubgo/sqlb/render"
)

// DiffOptions is what Diff writes besides the operations.
type DiffOptions struct {
	// Name is the file's name, [a-z0-9_]+; required.
	Name string
	// Now is the file's time of generation, which its version is read from
	// in UTC; zero is time.Now. A time not after the newest file's version
	// is moved to one second after it, so the new file sorts last.
	Now time.Time
	// Baseline writes the file a directory starts with for databases Auto
	// already brought to these definitions (File.Baseline): the directory
	// must be empty.
	Baseline bool
}

// errDiffBaseline is a baseline asked of a directory that has files.
var errDiffBaseline = errors.New("migrate: a baseline file is the first file of a directory")

// errVersionedLegacy is versioned mode given Config.Legacy, which it never
// adopts (V9).
var errVersionedLegacy error = invalid("migrate: versioned mode does not adopt legacy ledgers; adopt them with Auto or AdoptLedger once, then switch")

// errRenamedTwice is a diff that planned a rename again after recording it,
// which would never end: a fault of the fold, said instead of looping.
var errRenamedTwice = errors.New("migrate: a rename was planned again after it was written into the file")

// Diff plans every contribution against the state dir's files reach and
// returns the next file: every change, hand-written migration, statement,
// step and extension Auto would apply to a database at that state, each with
// its SQL rendered now for cfg's dialect, in the order Auto runs them, each
// owner's state op after its last change. A library's hand-written
// migrations the files do not record are copied with their owner and name,
// so their rows are the rows Auto writes; their effect on the tables is
// taken to be the owner's definitions, which Up verifies once every file has
// run (V4), unless every one the file copies for the owner says what it
// drops (Migration.OnlyDrops), when the owner's other changes are planned
// beside them. No database is read. A file with no operations means the
// directory already holds every change.
//
// It returns ErrInvalid for a contribution, Config or option it refuses,
// ErrBadDirectory for a directory that is not as Diff writes one, ErrRefused
// for a plan Auto would refuse, and ErrNewerDatabase when the files hold a
// newer generation of an owner than the code.
func Diff(ctx context.Context, cfg Config, dir Directory, opt DiffOptions, cs ...Contribution) (File, error) {
	if !fileName.MatchString(opt.Name) {
		return File{}, invalid(fmt.Sprintf("migrate: the file name %q is not [a-z0-9_]+", opt.Name))
	}
	if opt.Baseline && len(dir.Files) > 0 {
		return File{}, fmt.Errorf("%w; the directory has %d", errDiffBaseline, len(dir.Files))
	}
	s, src, err := versionedSession(cfg, dir, cs)
	if err != nil {
		return File{}, err
	}
	ops, err := s.diffOps(ctx, src)
	if err != nil {
		return File{}, err
	}
	now := opt.Now
	if now.IsZero() {
		now = time.Now()
	}
	if n := len(dir.Files); n > 0 {
		// A file generated in the same second as the newest, or on a clock
		// behind the one that wrote it, still sorts after it.
		if newest, err := time.Parse(versionLayout, dir.Files[n-1].Version); err == nil && !now.UTC().Truncate(time.Second).After(newest) {
			now = newest.Add(time.Second)
		}
	}
	return File{Version: now.UTC().Format(versionLayout), Name: opt.Name, Engine: Engine(engineOf(cfg)), Baseline: opt.Baseline, Ops: ops}, nil
}

// versionLayout is File.Version's layout.
const versionLayout = "20060102150405"

// engineOf is the run's engine name, as render.DialectName reports it.
func engineOf(cfg Config) string { return render.DialectName(cfg.Dialect) }

// versionedSession is the session and the folded source every versioned
// call plans with: cfg and cs validated as Auto validates them, Legacy
// refused, the directory's shape checked and folded.
func versionedSession(cfg Config, dir Directory, cs []Contribution) (*session, *foldedSource, error) {
	if len(cfg.Legacy) > 0 {
		return nil, nil, errVersionedLegacy
	}
	s, err := prepare(cfg, cs)
	if err != nil {
		return nil, nil, err
	}
	if err := dir.valid(cfg.Dialect); err != nil {
		return nil, nil, err
	}
	st, err := Fold(dir)
	if err != nil {
		return nil, nil, err
	}
	return s, newFoldedSource(cfg, st, s.owners), nil
}

// diffOps plans, from src, what Auto would apply and returns it as
// operations, updating src as each would leave it: the extensions, then
// owner by owner its hand-written migrations, its renames and its changes,
// each owner planned again after its migrations and after its renames as
// Auto plans it again, then the drops.
func (s *session) diffOps(ctx context.Context, src *foldedSource) ([]Op, error) {
	var ops []Op
	var addErr error
	add := func(cs []change) {
		for _, c := range cs {
			op := opOf(c)
			ops = append(ops, op)
			if err := src.add(op); err != nil && addErr == nil {
				addErr = err
			}
		}
	}
	ep, err := s.extensionPlan(ctx, src)
	if err != nil {
		return nil, err
	}
	if ep.stop != nil {
		return nil, ep.stop
	}
	add(ep.changes)
	var dropping []owned
	for _, o := range s.owners {
		renamed := map[string]bool{}
		for {
			p, err := s.plan(ctx, src, o)
			if err != nil {
				return nil, err
			}
			if p.stop != nil {
				return nil, p.stop
			}
			if p.older {
				return nil, fmt.Errorf("%w: %s: the migration files hold generation %d and the code generation %d; the code is older than the directory", ErrNewerDatabase, o.c.Owner, p.judged.recorded, o.c.Generation)
			}
			switch {
			case len(p.migrations) > 0:
				add(p.migrations)
				// What a hand-written migration makes cannot be known
				// without running it; it is taken to be the definitions
				// (V4), and Up verifies it, unless each said that it makes
				// none of them (Migration.OnlyDrops).
				if slices.ContainsFunc(p.migrations, func(c change) bool { return !c.leavesTables }) {
					src.declare(o)
				}
				if addErr != nil {
					return nil, addErr
				}
				continue
			case len(p.renames) > 0:
				for _, c := range p.renames {
					if renamed[c.path] {
						return nil, fmt.Errorf("%w: %s: %s", errRenamedTwice, o.c.Owner, c.path)
					}
					renamed[c.path] = true
				}
				add(p.renames)
				if addErr != nil {
					return nil, addErr
				}
				continue
			}
			add(p.changes)
			if addErr != nil {
				return nil, addErr
			}
			dropping = append(dropping, o)
			break
		}
	}
	dp, err := s.dropPlan(ctx, src, dropping)
	if err != nil {
		return nil, err
	}
	if dp.stop != nil {
		return nil, dp.stop
	}
	add(dp.changes)
	return ops, addErr
}

// declare records that o's tables are now its definitions: what applying
// its plan leaves, the planner's own contract, and the effect V4 gives its
// hand-written migrations.
func (f *foldedSource) declare(o owned) {
	next := f.owned[o.c.Owner]
	next.tables, next.extends, next.enums = nil, nil, nil
	for _, e := range o.enums {
		next.enums = append(next.enums, e.desc)
	}
	for _, t := range o.tables {
		next.tables = append(next.tables, t.desc)
	}
	for _, t := range o.extends {
		next.extends = append(next.extends, t.desc)
	}
	f.settle(o.c.Owner, next, stateHints{}, doubtMigrated)
	f.settleSettings(f.owned[o.c.Owner], next, true)
	f.declareUniques(o)
	f.owned[o.c.Owner] = next
}
