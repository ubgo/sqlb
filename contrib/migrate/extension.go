package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
)

// Extensions are the database's, not a library's: one extension has one
// schema and one version in a database, so two libraries asking for it in two
// schemas could never both be right. The application therefore declares each
// extension once, in Config.Extensions, and a contribution only names the
// extensions it needs (Contribution.Requires), which validation checks
// against that declaration. A run then makes them true before any owner's
// tables, which may use their types (spec 8.2, run order step 3):
//
//   - An extension the database lacks is created, CREATE EXTENSION IF NOT
//     EXISTS, in the declared schema when one is declared, a change of its
//     own recorded under the ledger owner "app" as extension/<name>, its
//     checksum the version the database installed. A version below AtLeast
//     rolls the creation back and stops the run.
//   - An extension the database has in another schema than declared, or
//     below AtLeast, is refused with what the operator runs to fix it: the
//     run never moves or updates an extension, since either may need a
//     superuser and rewrites objects other code uses.
//   - A role that may not create the extension stops the run, before any
//     owner, with ErrExtensionPrivilege and the statement a superuser runs
//     (decision 9): starting without the extension would fail later, at the
//     first table that uses it, further from the cause.
//
// A run never drops an extension. Postgres only: SQLite and MySQL have none,
// and a run there refuses Config.Extensions with ErrNotInPhase1.

// Extension is one extension the application's database needs, declared once
// in Config.Extensions. The run creates it when the database lacks it and
// refuses to start when the database has it somewhere else or older than
// declared, so every library requiring it finds it where and as it expects.
type Extension struct {
	// Name is the extension's name as CREATE EXTENSION takes it, "vector" or
	// "pg_trgm"; a library's extension package often exports it
	// (vector.Extension.Name).
	Name string
	// Schema is the schema the extension's objects live in. Empty creates it
	// where Postgres puts it by default, the first schema of the search_path,
	// and accepts it in whichever schema the database has it.
	Schema string
	// AtLeast is the lowest version the application accepts, dotted numbers
	// such as "0.7" or "1.6.2", compared number by number; empty accepts any.
	AtLeast string
}

// appOwner is the ledger owner of the rows a run writes for the application
// itself, its extensions; validation reserves it (decision A19).
const appOwner = "app"

// ErrExtensionPrivilege is a run stopped because the role it connects as may
// not create an extension the application declares. Nothing else ran: the
// extensions come before every owner. The error names the statement to run
// as a role that may (a superuser, or for a trusted extension the database's
// owner), after which the next start finds it present.
var ErrExtensionPrivilege = errors.New("migrate: the role may not create a declared extension")

// errBadExtension is a Config.Extensions entry a run cannot use.
var errBadExtension error = invalid("migrate: Config.Extensions holds an extension a run cannot use")

// validExtensions refuses Config.Extensions on an engine with no extensions,
// and an entry with no name, a name declared twice or an AtLeast that is not
// dotted numbers, all at once.
func validExtensions(d render.Dialect, xs []Extension) error {
	if len(xs) == 0 {
		return nil
	}
	if engine := render.DialectName(d); engine != render.DialectPostgres {
		return fmt.Errorf("%w: Config.Extensions declares %d extensions, and %s has none; declare them only for a Postgres run", ErrNotInPhase1, len(xs), engine)
	}
	var errs []error
	seen := map[string]bool{}
	for i, x := range xs {
		switch {
		case x.Name == "":
			errs = append(errs, fmt.Errorf("%w: extension %d has no name", errBadExtension, i+1))
			continue
		case seen[x.Name]:
			errs = append(errs, fmt.Errorf("%w: extension %q is declared twice; declare each once, with one schema and one version", errBadExtension, x.Name))
		}
		seen[x.Name] = true
		if _, ok := parseVersion(x.AtLeast); x.AtLeast != "" && !ok {
			errs = append(errs, fmt.Errorf("%w: extension %q: AtLeast %q is not dotted numbers such as 0.7 or 1.6.2", errBadExtension, x.Name, x.AtLeast))
		}
	}
	return errors.Join(errs...)
}

// parseVersion is a version of dotted numbers as its numbers, and false for
// anything else, an empty string included.
func parseVersion(v string) ([]int, bool) {
	if v == "" {
		return nil, false
	}
	parts := strings.Split(v, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p != strconv.Itoa(n) {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

// below reports whether installed is below atLeast, number by number, a
// missing number counting as zero (1.6 is 1.6.0); ok is false when installed
// is not dotted numbers and cannot be compared. atLeast was validated.
func below(installed, atLeast string) (isBelow, ok bool) {
	have, ok := parseVersion(installed)
	if !ok {
		return false, false
	}
	want, _ := parseVersion(atLeast)
	for i := range max(len(have), len(want)) {
		h, w := at(have, i), at(want, i)
		if h != w {
			return h < w, true
		}
	}
	return false, true
}

// at is ns[i], or zero past its end.
func at(ns []int, i int) int {
	if i < len(ns) {
		return ns[i]
	}
	return 0
}

// extensionPath is how an extension is named in a change, a finding and its
// ledger row's detail: extension "vector".
func extensionPath(name string) string { return "extension " + quote(name) }

// planExtensions is the extension phase, pure: the change that creates each
// declared extension the database lacks, in the order declared, and a
// refusal for each it has in another schema than declared or below AtLeast.
// rows is the app's ledger rows; an extension a row already records was
// created by an earlier run and dropped since, and its row is updated rather
// than a second one inserted.
func planExtensions(declared []Extension, live map[string]catalog.Extension, rows []AppliedMigration) ([]change, []Finding, error) {
	recorded := map[string]bool{}
	for _, r := range rows {
		if r.Kind == RowExtension {
			recorded[r.Name] = true
		}
	}
	var changes []change
	var findings []Finding
	for _, x := range declared {
		path := extensionPath(x.Name)
		have, ok := live[x.Name]
		if !ok {
			c, err := createExtension(x, recorded[extensionRowName(x.Name)])
			if err != nil {
				return nil, nil, err
			}
			changes = append(changes, c)
			continue
		}
		refuse := func(msg string) {
			findings = append(findings, Finding{Owner: appOwner, Object: path, Refused: true, Message: msg})
		}
		if x.Schema != "" && have.Schema != x.Schema {
			refuse(fmt.Sprintf("the database has it in schema %q and Config.Extensions declares schema %q; a run never moves an extension, so move it (ALTER EXTENSION %s SET SCHEMA %s) or declare the schema it is in", have.Schema, x.Schema, pgIdent(x.Name), pgIdent(x.Schema)))
		}
		if x.AtLeast == "" {
			continue
		}
		switch isBelow, ok := below(have.Version, x.AtLeast); {
		case !ok:
			refuse(fmt.Sprintf("the database has version %q, which cannot be compared with AtLeast %q; check it by hand and declare no AtLeast, or one it can be compared with", have.Version, x.AtLeast))
		case isBelow:
			refuse(fmt.Sprintf("the database has version %s, below the %s Config.Extensions needs; a run never updates an extension, so update it (ALTER EXTENSION %s UPDATE) as a role that may, and start again", have.Version, x.AtLeast, pgIdent(x.Name)))
		}
	}
	return changes, findings, nil
}

// pgIdent is name quoted as a Postgres identifier, for a statement a message
// tells the operator to run.
func pgIdent(name string) string { return pg.Dialect{}.QuoteIdent(name) }

// createExtension is the change that creates x: CREATE EXTENSION IF NOT
// EXISTS, in x's schema when it names one, then a check that the version
// installed is not below AtLeast. recorded is true when the app's ledger
// already holds the extension's row.
func createExtension(x Extension, recorded bool) (change, error) {
	st := pg.CreateExtension(pg.Extension{Name: x.Name}).IfNotExists()
	detail := ChangeCreateExtension.String()
	if x.Schema != "" {
		st = st.Schema(pg.Schema{Name: x.Schema})
		detail += ", in schema " + quote(x.Schema)
	}
	if x.AtLeast != "" {
		detail += ", version " + x.AtLeast + " or later"
	}
	script, err := st.Build()
	if err != nil {
		return change{}, fmt.Errorf("migrate: %s: %w", extensionPath(x.Name), err)
	}
	return change{
		owner: appOwner, kind: RowExtension, changeKind: ChangeCreateExtension, path: extensionPath(x.Name),
		detail: detail, script: script, name: x.Name, replaces: recorded, step: x.notBelow,
		moved: extensionIs(x.Name, true),
	}, nil
}

// extensionIs reports whether the database has extension name, when there is
// true, or lacks it, when there is false: whether a change that creates or
// drops it was overtaken by a run on another ledger (change.moved).
func extensionIs(name string, there bool) func(context.Context, sqlb.DBTX) (bool, error) {
	return func(ctx context.Context, q sqlb.DBTX) (bool, error) {
		rows, err := q.QueryContext(ctx, "SELECT 1 FROM pg_catalog.pg_extension WHERE extname = $1", name)
		if err != nil {
			return false, fmt.Errorf("looking for extension %q: %w", name, err)
		}
		found := rows.Next()
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return false, fmt.Errorf("looking for extension %q: %w", name, err)
		}
		return found == there, nil
	}
}

// notBelow fails when the extension the change just created is below
// AtLeast, the server's own version of it being too old, so the creation
// rolls back with the change and the run stops with what to install.
func (x Extension) notBelow(ctx context.Context, q sqlb.DBTX) error {
	if x.AtLeast == "" {
		return nil
	}
	v, err := extensionVersion(ctx, q, x.Name)
	if err != nil {
		return err
	}
	switch isBelow, ok := below(v, x.AtLeast); {
	case !ok:
		return fmt.Errorf("the server installed version %q, which cannot be compared with AtLeast %q; nothing was created", v, x.AtLeast)
	case isBelow:
		return fmt.Errorf("the server installed version %s, below the %s Config.Extensions needs, so nothing was created; install a newer package of the extension on the server and start again", v, x.AtLeast)
	}
	return nil
}

// extensionVersion is the version of extension name the database has, read
// where the change that created it runs: what its ledger row records.
func extensionVersion(ctx context.Context, q sqlb.DBTX, name string) (string, error) {
	rows, err := q.QueryContext(ctx, "SELECT extversion FROM pg_catalog.pg_extension WHERE extname = $1", name)
	if err != nil {
		return "", fmt.Errorf("reading extension %q's version: %w", name, err)
	}
	var v string
	found := rows.Next()
	if found {
		err = rows.Scan(&v)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return "", fmt.Errorf("reading extension %q's version: %w", name, err)
	}
	if !found {
		return "", fmt.Errorf("extension %q is not in pg_extension after it was created", name)
	}
	return v, nil
}

// extensionPhase is the extension phase planned from one snapshot.
type extensionPhase struct {
	// at is where the ledger stood when the phase was planned.
	at fingerprint
	// rows is the app's ledger rows, oldest first.
	rows []AppliedMigration
	// changes create the extensions the database lacks, in the order
	// declared.
	changes []change
	// findings are the phase's refusals.
	findings []Finding
	// stop is the error the run stops with, nil when the changes may run.
	stop error
}

// extensionPlan plans the extension phase from what q sees: nothing, and no
// read, when the application declares no extension.
func (s *session) extensionPlan(ctx context.Context, src source) (extensionPhase, error) {
	if len(s.cfg.Extensions) == 0 {
		return extensionPhase{}, nil
	}
	rows, err := src.applied(ctx)
	if err != nil {
		return extensionPhase{}, err
	}
	p := extensionPhase{at: fingerprintOf(rows)}
	for _, r := range rows {
		if r.Owner == appOwner {
			p.rows = append(p.rows, r)
		}
	}
	live, err := src.read(ctx, nil)
	if err != nil {
		return extensionPhase{}, fmt.Errorf("migrate: reading the extensions: %w", err)
	}
	if p.changes, p.findings, err = planExtensions(s.cfg.Extensions, live.Extensions, p.rows); err != nil {
		return extensionPhase{}, err
	}
	if len(p.findings) > 0 {
		p.stop = refusedPlan{owner: appOwner, findings: p.findings}
	}
	return p, nil
}

// applyExtensions is the extension phase of a run under the lock, before any
// owner: planned, then each creation applied as a change of its own, and
// planned again when the ledger moved since the plan. A refusal stops the run
// before any creation; a role that may not create one stops it with
// ErrExtensionPrivilege.
func (s *session) applyExtensions(ctx context.Context, res *Result) error {
	if len(s.cfg.Extensions) == 0 {
		return nil
	}
	again := s.runner.replans()
planning:
	for {
		var p extensionPhase
		err := s.snapshot(ctx, func(q execQuerier) (err error) {
			p, err = s.extensionPlan(ctx, s.live(q))
			return err
		})
		if err != nil {
			return err
		}
		if p.stop != nil {
			s.found(ctx, res, p.findings)
			return p.stop
		}
		at := p.at
		for _, c := range p.changes {
			if err := s.beforeChange(ctx, res, 0, c); err != nil {
				return err
			}
			out, err := s.runner.apply(ctx, c, at)
			if err != nil {
				return privilegeError(c, err)
			}
			if out == replan {
				if err := again.count(at, c); err != nil {
					return err
				}
				continue planning
			}
			at = at.after(c)
			s.ahead.ran(c)
			applied := c.export()
			res.Applied = append(res.Applied, applied)
			s.report.applied(ctx, applied)
		}
		return nil
	}
}

// sqlStateInsufficientPrivilege is Postgres's insufficient_privilege, what
// CREATE EXTENSION fails with for a role that may not create the extension.
const sqlStateInsufficientPrivilege = "42501"

// privilegeError is err, the error creating an extension failed with, as
// ErrExtensionPrivilege with the statement to run when Postgres refused the
// role the privilege, and err unchanged otherwise.
func privilegeError(c change, err error) error {
	var coded interface{ SQLState() string }
	if !errors.As(err, &coded) || coded.SQLState() != sqlStateInsufficientPrivilege {
		return err
	}
	return extensionPrivilegeError{name: c.name, statement: c.script[0].SQL, err: err}
}

// extensionPrivilegeError is ErrExtensionPrivilege for one extension: the
// spec 3.3 sentence, with the statement a role that may create it runs.
type extensionPrivilegeError struct {
	name, statement string
	err             error
}

// Error says which extension the role may not create and what to run.
func (e extensionPrivilegeError) Error() string {
	return fmt.Sprintf("migrate: extension %s: the role this run connects as may not create it (%v). Ask a superuser, or for a trusted extension the database's owner, to run %s and start again", quote(e.name), e.err, e.statement)
}

// Unwrap makes the error ErrExtensionPrivilege and the database's error.
func (e extensionPrivilegeError) Unwrap() []error { return []error{ErrExtensionPrivilege, e.err} }

// status is the extension phase as Inspect reports it, under the owner "app".
func (p extensionPhase) status() OwnerStatus {
	st := OwnerStatus{Owner: appOwner, Applied: p.rows, Findings: p.findings, Refusal: p.stop}
	for _, c := range p.changes {
		st.Pending = append(st.Pending, c.export())
	}
	return st
}

// nullGeneration is the generation column's value for a row of kind k: NULL
// for the app's rows, which belong to no contribution and so to no
// generation, and gen for every other.
func nullGeneration(k RowKind, gen int64) sql.NullInt64 {
	return sql.NullInt64{Int64: gen, Valid: k != RowExtension && k != RowFile}
}
