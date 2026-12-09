package cli

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/render"
)

// The versioned commands. diff and rebase write the next files to disk from
// the directory the binary compiled, so they first require that directory to
// be the one on disk: migrations.sum there must be the compiled directory's
// sum, or the binary was built before the last diff, a file was edited, or a
// merge kept both sides of the sum.

// sumFile is the name of the directory's sum file.
const sumFile = "migrations.sum"

// errSumMismatch is a binary whose compiled directory is not the one on
// disk.
var errSumMismatch = errors.New("migrate: the compiled migration directory is not the one on disk")

// diskSum reads dir's migrations.sum: nil and no error when there is none
// and the compiled directory has no file either.
func (inv invocation) diskSum() ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(inv.dir, sumFile))
	switch {
	case errors.Is(err, fs.ErrNotExist) && len(inv.cfg.Migrations.Files) == 0:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("migrate: reading %s: %w", filepath.Join(inv.dir, sumFile), err)
	}
	return b, nil
}

// sameAsDisk refuses a compiled directory that is not the one on disk.
func (inv invocation) sameAsDisk() error {
	sum, err := inv.diskSum()
	if err != nil {
		return err
	}
	if want := inv.cfg.Migrations.Sum(); sum != nil && !bytes.Equal(sum, want) || sum == nil && len(inv.cfg.Migrations.Files) > 0 {
		return fmt.Errorf("%w: %s does not match the compiled files; build the binary again, or, after a merge, resolve index.go and run rebase on the merged file", errSumMismatch, filepath.Join(inv.dir, sumFile))
	}
	return nil
}

// packageName is the package the directory's files are in: index.go's
// package clause, or the directory's base name for a first file.
func (inv invocation) packageName() string {
	f, err := os.Open(filepath.Join(inv.dir, "index.go"))
	if err == nil {
		defer func() { _ = f.Close() }()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if name, ok := strings.CutPrefix(sc.Text(), "package "); ok {
				return strings.TrimSpace(name)
			}
		}
	}
	return strings.ReplaceAll(filepath.Base(filepath.Clean(inv.dir)), "-", "_")
}

// write writes dir to disk: every file of add, index.go and migrations.sum,
// and removes the file of the version remove, when it is not empty.
func (inv invocation) write(dir migrate.Directory, add migrate.File, remove migrate.File) error {
	pkg := inv.packageName()
	if err := os.MkdirAll(inv.dir, 0o755); err != nil {
		return err
	}
	if remove.Version != "" {
		if err := os.Remove(filepath.Join(inv.dir, remove.Version+"_"+remove.Name+".go")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if len(add.Ops) > 0 {
		src, err := migrate.GenerateFile(add, pkg)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(inv.dir, add.Version+"_"+add.Name+".go"), src, 0o644); err != nil {
			return err
		}
	}
	idx, err := migrate.GenerateIndex(dir, pkg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(inv.dir, "index.go"), idx, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(inv.dir, sumFile), dir.Sum(), 0o644)
}

// engineOf is the directory's engine: the compiled directory's, or the
// run's for a first file.
func (inv invocation) engineOf() migrate.Engine {
	if e := inv.cfg.Migrations.Engine; e != "" {
		return e
	}
	return migrate.Engine(render.DialectName(inv.runConfig.Dialect))
}

// runDiff writes the next file, index.go and migrations.sum, and prints the
// file's operations, or that there is nothing to write.
func runDiff(ctx context.Context, _ *sql.DB, inv invocation, out io.Writer) (int, error) {
	if err := inv.sameAsDisk(); err != nil {
		return 0, err
	}
	f, err := migrate.Diff(ctx, inv.runConfig, *inv.cfg.Migrations, migrate.DiffOptions{Name: inv.arg, Baseline: inv.baseline}, inv.cfg.Contributions...)
	if err != nil {
		return 0, err
	}
	if len(f.Ops) == 0 {
		_, err := io.WriteString(out, "nothing to write: the migration files hold every change\n")
		return ExitOK, err
	}
	dir := migrate.Directory{Engine: inv.engineOf(), Files: append(slices.Clone(inv.cfg.Migrations.Files), f)}
	if err := inv.write(dir, f, migrate.File{}); err != nil {
		return 0, err
	}
	_, err = fmt.Fprintf(out, "wrote %s (%d operations); build the binary again before the next command\n%s",
		filepath.Join(inv.dir, f.Version+"_"+f.Name+".go"), len(f.Ops), opsText(f))
	return ExitOK, err
}

// opsText is a file's operations as a plan prints changes.
func opsText(f migrate.File) string {
	var cs migrate.Changes
	for _, op := range f.Ops {
		if op.Row != migrate.RowState {
			cs = append(cs, migrate.Change{Owner: op.Owner, Kind: op.Kind, Object: op.Object, Effect: op.Effect, Generation: op.Generation, Detail: op.Detail, Rewrites: op.Rewrites, Script: op.SQL})
		}
	}
	return cs.Text()
}

// runCheck is the CI gate.
func runCheck(ctx context.Context, _ *sql.DB, inv invocation, out io.Writer) (int, error) {
	sum, err := inv.diskSum()
	if err != nil {
		return 0, err
	}
	if sum == nil && len(inv.cfg.Migrations.Files) > 0 {
		return 0, fmt.Errorf("%w: %s is missing", errSumMismatch, filepath.Join(inv.dir, sumFile))
	}
	if err := migrate.CheckFiles(ctx, inv.runConfig, *inv.cfg.Migrations, sum, inv.cfg.Contributions...); err != nil {
		return 0, err
	}
	_, err = fmt.Fprintf(out, "ok: %d migration files, nothing to diff\n", len(inv.cfg.Migrations.Files))
	return ExitOK, err
}

// runUp applies the pending files and prints each file applied or recorded.
func runUp(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	res, err := migrate.Up(ctx, db, inv.runConfig, *inv.cfg.Migrations, migrate.UpOptions{AllowOutOfOrder: inv.outOfOrder, Baseline: inv.baselineVersion}, inv.cfg.Contributions...)
	var b strings.Builder
	for _, f := range res.Recorded {
		fmt.Fprintf(&b, "recorded %s without running it\n", f)
	}
	for _, f := range res.Applied {
		fmt.Fprintf(&b, "applied %s\n", f)
	}
	if err == nil && len(res.Recorded)+len(res.Applied) == 0 {
		b.WriteString("nothing to apply\n")
	}
	if _, werr := io.WriteString(out, b.String()); werr != nil && err == nil {
		err = werr
	}
	return ExitOK, err
}

// runRebase writes the file of the given version again after every other
// file, removes the old one and writes index.go and migrations.sum again.
func runRebase(ctx context.Context, _ *sql.DB, inv invocation, out io.Writer) (int, error) {
	if err := inv.sameAsDisk(); err != nil {
		return 0, err
	}
	dir := *inv.cfg.Migrations
	at := slices.IndexFunc(dir.Files, func(f migrate.File) bool { return f.Version == inv.arg })
	if at < 0 {
		return 0, fmt.Errorf("%w: rebase: the directory has no file of version %q", migrate.ErrInvalid, inv.arg)
	}
	old := dir.Files[at]
	f, err := migrate.Rebase(ctx, inv.runConfig, dir, inv.arg, migrate.DiffOptions{}, inv.cfg.Contributions...)
	if err != nil {
		return 0, err
	}
	files := slices.Delete(slices.Clone(dir.Files), at, at+1)
	if len(f.Ops) > 0 {
		files = append(files, f)
	}
	if err := inv.write(migrate.Directory{Engine: inv.engineOf(), Files: files}, f, old); err != nil {
		return 0, err
	}
	if len(f.Ops) == 0 {
		_, err = fmt.Fprintf(out, "removed %s: the other files hold every change it made; build the binary again\n", old.Version+"_"+old.Name+".go")
		return ExitOK, err
	}
	_, err = fmt.Fprintf(out, "rebased %s as %s (%d operations); build the binary again before the next command\n%s",
		old.Version+"_"+old.Name+".go", f.Version+"_"+f.Name+".go", len(f.Ops), opsText(f))
	return ExitOK, err
}
