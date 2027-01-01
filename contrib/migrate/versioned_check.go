package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"
)

// ErrRendersDifferently is CheckFiles finding that the newest file's stored
// operations are not what Diff writes now from the same definitions: a sqlb
// upgrade renders them differently, or the file was written by hand. The
// stored SQL is still what Up runs; rebase the file, while it is applied
// nowhere, to store what renders now.
var ErrRendersDifferently = errors.New("migrate: the newest migration file is not what Diff writes now")

// CheckFiles is versioned mode's CI gate, read-only and with no database. It
// fails when:
//
//   - sum, the migrations.sum on disk, is not dir.Sum(): the binary was built
//     before the last change, a file was edited, or a merge kept both sides
//     (ErrBadDirectory); a nil sum is not compared;
//   - the directory is not as Diff writes one: versions unique and in index
//     order, every file for cfg's engine, every state op readable
//     (ErrBadDirectory);
//   - an operation names a Go step no contribution registers, or an
//     extension Config.Extensions does not declare;
//   - the definitions need something the files do not hold (ErrPending,
//     listing it): run Diff;
//   - the newest file is not what Diff writes now from the directory before
//     it (ErrRendersDifferently).
//
// Only the newest file is rendered again: every older one passed this gate
// when it was the newest, and a renderer change must not fail CI for ever
// over SQL every database already ran (V7).
func CheckFiles(ctx context.Context, cfg Config, dir Directory, sum []byte, cs ...Contribution) error {
	s, src, err := versionedSession(cfg, dir, cs)
	if err != nil {
		return err
	}
	if sum != nil && !bytes.Equal(sum, dir.Sum()) {
		return fmt.Errorf("%w: migrations.sum does not match the compiled files: the binary was built before the last change, a file was edited, or a merge kept both sides; rebuild, and run migrate rebase on a merged file", ErrBadDirectory)
	}
	for _, f := range dir.Files {
		for i, op := range f.Ops {
			if _, err := op.change(cfg, s.owners); err != nil {
				return fmt.Errorf("migrate: %s operation %d: %w", f.base(), i+1, err)
			}
		}
	}
	ops, err := s.diffOps(ctx, src)
	if err != nil {
		return err
	}
	if len(ops) > 0 {
		return fmt.Errorf("%w: the definitions need %d operations no migration file holds; run migrate diff:\n%s", ErrPending, len(ops), opsChanges(ops).Text())
	}
	n := len(dir.Files)
	if n == 0 {
		return nil
	}
	newest := dir.Files[n-1]
	s, src, err = versionedSession(cfg, Directory{Engine: dir.Engine, Files: dir.Files[:n-1]}, cs)
	if err != nil {
		return err
	}
	again, err := s.diffOps(ctx, src)
	if err != nil {
		return fmt.Errorf("%w: %s: planning it again: %w", ErrRendersDifferently, newest.base(), err)
	}
	for i := range min(len(again), len(newest.Ops)) {
		again[i] = asWrittenBefore(newest.Ops[i], again[i])
	}
	if i, ok := firstDifference(newest.Ops, again); ok {
		return fmt.Errorf("%w: %s operation %d:\nstored:\n%s\nnow:\n%s", ErrRendersDifferently, newest.base(), i+1, opText(newest.Ops, i), opText(again, i))
	}
	return nil
}

// asWrittenBefore is now, an operation planned again, without what this
// version checks beside the ones before it when stored, the file's own, has
// none of it: the duplicate check of a unique index over an expression, and
// the columns a rebuild adds before its checks; and without what a migration
// says it leaves (Migration.OnlyDrops), a word its library may add to one a
// file already holds. The statements are the same, and a file every database ran is not written again for them (V7).
func asWrittenBefore(stored, now Op) Op {
	byExpr := func(c DataCheck) bool { return len(c.Exprs) > 0 }
	if !slices.ContainsFunc(stored.Checks, byExpr) {
		now.Checks = slices.DeleteFunc(slices.Clone(now.Checks), byExpr)
	}
	if now.Rebuild != nil && stored.Rebuild != nil && len(stored.Rebuild.Adds) == 0 {
		r := *now.Rebuild
		r.Adds = nil
		now.Rebuild = &r
	}
	if !stored.LeavesTables {
		now.LeavesTables, now.Drops = false, nil
	}
	return now
}

// firstDifference is the index of the first operation where stored and now
// differ, and whether there is one.
func firstDifference(stored, now []Op) (int, bool) {
	for i := range max(len(stored), len(now)) {
		if i >= len(stored) || i >= len(now) || !reflect.DeepEqual(normalOp(stored[i]), normalOp(now[i])) {
			return i, true
		}
	}
	return 0, false
}

// normalOp is op with its empty slices nil, so a file's compiled value and a
// plan's compare by content.
func normalOp(op Op) Op {
	if len(op.SQL) == 0 {
		op.SQL = nil
	}
	if len(op.Text) == 0 {
		op.Text = nil
	}
	if len(op.Checks) == 0 {
		op.Checks = nil
	}
	if len(op.Drops) == 0 {
		op.Drops = nil
	}
	op.Checks = slices.Clone(op.Checks)
	for i, c := range op.Checks {
		if len(c.Columns) == 0 {
			c.Columns = nil
		}
		if len(c.RefColumns) == 0 {
			c.RefColumns = nil
		}
		if len(c.Key) == 0 {
			c.Key = nil
		}
		if len(c.Collations) == 0 {
			c.Collations = nil
		}
		if len(c.Exprs) == 0 {
			c.Exprs = nil
		}
		op.Checks[i] = c
	}
	if r := op.Rebuild; r != nil {
		rc := *r
		if len(rc.DeclaredIndexes) == 0 {
			rc.DeclaredIndexes = nil
		}
		if len(rc.Loses) == 0 {
			rc.Loses = nil
		}
		if len(rc.Drops) == 0 {
			rc.Drops = nil
		}
		if len(rc.Adds) == 0 {
			rc.Adds = nil
		}
		op.Rebuild = &rc
	}
	return op
}

// opText is operation i of ops for a message, or "none".
func opText(ops []Op, i int) string {
	if i >= len(ops) {
		return "  none\n"
	}
	return opsChanges(ops[i : i+1]).Text()
}

// opsChanges is ops as the changes a plan lists, state ops left out.
func opsChanges(ops []Op) Changes {
	var out Changes
	for _, op := range ops {
		if op.Row == RowState {
			continue
		}
		out = append(out, Change{Owner: op.Owner, Kind: op.Kind, Object: op.Object, Effect: op.Effect, Generation: op.Generation, Detail: op.Detail, Rewrites: op.Rewrites, Script: op.SQL})
	}
	return out
}

// Rebase writes again the file of version against the state every other
// file of dir reaches: the file a branch added, after a merge brought in
// files of the target branch, given a new version (opt.Now, newer than every
// file) and the same name unless opt.Name gives one. It returns the new
// file, with no operations when the other files already hold everything; the
// caller replaces the old file with it and writes index.go and
// migrations.sum again. Rebase a file only while no database has applied
// it.
func Rebase(ctx context.Context, cfg Config, dir Directory, version string, opt DiffOptions, cs ...Contribution) (File, error) {
	at := slices.IndexFunc(dir.Files, func(f File) bool { return f.Version == version })
	if at < 0 {
		return File{}, invalid(fmt.Sprintf("migrate: rebase: the directory has no file of version %q", version))
	}
	if opt.Name == "" {
		opt.Name = dir.Files[at].Name
	}
	if opt.Baseline {
		return File{}, invalid("migrate: rebase: a baseline file is never rebased")
	}
	// The new version is after every file's, the rebased one's included, so
	// a database that applied the old file sees a file it does not have.
	if opt.Now.IsZero() {
		opt.Now = time.Now()
	}
	if newest, err := time.Parse(versionLayout, dir.Files[len(dir.Files)-1].Version); err == nil && !opt.Now.UTC().Truncate(time.Second).After(newest) {
		opt.Now = newest.Add(time.Second)
	}
	rest := Directory{Engine: dir.Engine, Files: slices.Delete(slices.Clone(dir.Files), at, at+1)}
	return Diff(ctx, cfg, rest, opt, cs...)
}
