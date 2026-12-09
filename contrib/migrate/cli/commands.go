package cli

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/contrib/migrate"
)

// The commands. Each makes one migrate call with every contribution and the
// invocation's migrate.Config, keeps the owners --owner names, and prints
// what it found; a migrate error is returned for Main to print and turn into
// an exit code.

// runPlan prints the changes migrate.Auto would apply, as Changes.Text
// prints them or as JSON.
func runPlan(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	changes, err := migrate.PlanDB(ctx, db, inv.runConfig, inv.cfg.Contributions...)
	if err != nil {
		return 0, err
	}
	changes = inv.keepChanges(changes)
	if inv.json {
		return ExitOK, writeJSON(out, struct {
			Changes []jsonChange `json:"changes"`
		}{jsonChanges(changes)})
	}
	_, err = io.WriteString(out, changes.Text())
	return ExitOK, err
}

// runSQL prints the plan as SQL: each change under a comment naming its
// owner, object and detail, each statement ended by a semicolon, and a
// comment before a statement the runner treats specially, since plain SQL
// cannot carry its flags.
func runSQL(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	changes, err := migrate.PlanDB(ctx, db, inv.runConfig, inv.cfg.Contributions...)
	if err != nil {
		return 0, err
	}
	_, err = io.WriteString(out, planSQL(inv.keepChanges(changes)))
	return ExitOK, err
}

// planSQL is changes as a SQL script a person can read or run. Each change
// is a transaction of its own when migrate.Auto runs it; the script says so
// once, at the top, rather than writing BEGIN and COMMIT a person may not
// want.
func planSQL(changes migrate.Changes) string {
	if len(changes) == 0 {
		return "-- nothing to apply\n"
	}
	var b strings.Builder
	b.WriteString("-- migrate.Auto runs each change below in a transaction of its own, with its ledger row.\n")
	for _, c := range changes {
		b.WriteString("\n-- ")
		b.WriteString(c.Owner)
		if c.Owner != "app" {
			fmt.Fprintf(&b, " generation %d", c.Generation)
		}
		b.WriteString(": ")
		b.WriteString(c.Object)
		if c.Detail != "" {
			b.WriteString(": ")
			b.WriteString(c.Detail)
		}
		b.WriteString("\n")
		if len(c.Script) == 0 {
			b.WriteString("-- no SQL: the application runs this step in Go\n")
		}
		for _, st := range c.Script {
			switch {
			case st.OutsideTransaction:
				b.WriteString("-- run before any transaction is opened\n")
			case !st.Transactional:
				b.WriteString("-- cannot run inside a transaction\n")
			}
			if st.SkipIf != "" {
				fmt.Fprintf(&b, "-- skipped when this returns a row: %s\n", st.SkipIf)
			}
			if st.MustReturnNoRows {
				b.WriteString("-- a check: any row it returns is a failure\n")
			}
			b.WriteString(st.SQL)
			b.WriteString(";\n")
		}
	}
	return b.String()
}

// runStatus prints how each owner stands. It returns ExitOK whenever it
// could read the database; under --strict, ExitRefused when migrate.Auto
// would refuse at an owner and ExitDifference when an owner has a pending
// change or the database is newer than this release for it. A legacy row to
// adopt and a statement to record without running are printed and do not
// fail it: apply writes only their ledger rows, and --strict is a start-up
// gate that answers as migrate.Check does.
func runStatus(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	all, err := migrate.Inspect(ctx, db, inv.runConfig, inv.cfg.Contributions...)
	if err != nil {
		return 0, err
	}
	statuses := inv.keepStatuses(all)
	if inv.json {
		err = writeJSON(out, struct {
			Owners []jsonStatus `json:"owners"`
		}{jsonStatuses(statuses)})
	} else {
		_, err = io.WriteString(out, statusText(statuses))
	}
	if err != nil || !inv.strict {
		return ExitOK, err
	}
	return strictCode(statuses), nil
}

// strictCode is status --strict's exit code for statuses: ExitRefused when
// migrate.Auto would refuse at an owner, ExitDifference when an owner has a
// pending change or the database is newer than this release for it, and
// ExitOK otherwise, whatever rows there are to adopt (Adopting), to record
// in legacy ledgers (Completing) or statements to record without running
// (Recording): apply writes only their ledger rows, so the database is not
// behind, as migrate.Check judges it.
func strictCode(statuses []migrate.OwnerStatus) int {
	code := ExitOK
	for _, st := range statuses {
		switch {
		case st.Refusal != nil:
			return ExitRefused
		case st.Newer || len(st.Pending) > 0:
			code = ExitDifference
		}
	}
	return code
}

// statusText is each owner's status as a person reads it: a line with its
// generations, then one line per thing that is not plain history.
//
//	acme/widgets generation 2, recorded 1
//	  applied: 3 rows
//	  pending: table "widgets" column "color": add column, nullable
func statusText(statuses []migrate.OwnerStatus) string {
	if len(statuses) == 0 {
		return "no owners\n"
	}
	var b strings.Builder
	for _, st := range statuses {
		b.WriteString(st.Owner)
		if st.Owner != "app" {
			fmt.Fprintf(&b, " generation %d, recorded %d", st.Generation, st.Recorded)
		}
		if st.Newer {
			b.WriteString(", the database is newer than this release")
		}
		b.WriteString("\n")
		fmt.Fprintf(&b, "  applied: %d rows\n", len(st.Applied))
		for _, a := range st.Adopting {
			fmt.Fprintf(&b, "  adopting: %s from %s\n", a.Name, adoptedFrom(a))
		}
		for _, c := range st.Completing {
			fmt.Fprintf(&b, "  completing: %s into %s\n", c.Name, completedInto(c))
		}
		for _, r := range st.Unknown {
			fmt.Fprintf(&b, "  unknown: migration %q, which this release does not list\n", r.Name)
		}
		for _, r := range st.Breaking {
			fmt.Fprintf(&b, "  breaking, generation %d: %s\n", r.Generation, r.Detail)
		}
		for _, name := range st.Changed {
			fmt.Fprintf(&b, "  changed since it ran: %s\n", name)
		}
		for _, c := range st.Recording {
			fmt.Fprintf(&b, "  recording: %s\n", changeLine(c))
		}
		for _, c := range st.Pending {
			fmt.Fprintf(&b, "  pending: %s\n", changeLine(c))
		}
		for _, f := range st.Findings {
			fmt.Fprintf(&b, "  %s\n", findingLine(f))
		}
		if st.Refusal != nil {
			fmt.Fprintf(&b, "  apply would stop here: %s\n", firstLine(st.Refusal.Error()))
		}
	}
	return b.String()
}

// runDrift prints what the database has that no definition declares, or has
// otherwise: the changes the definitions would make (not the hand-written
// migrations, statements and steps still to run, which are the ledger's
// business, not the catalogue's) and every finding. It returns
// ExitDifference when it printed any, ExitRefused when migrate.Auto would
// refuse at an owner, and ExitOK for none.
func runDrift(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	all, err := migrate.Inspect(ctx, db, inv.runConfig, inv.cfg.Contributions...)
	if err != nil {
		return 0, err
	}
	changes, findings, code := driftOf(inv.keepStatuses(all))
	if inv.json {
		return code, writeJSON(out, struct {
			Changes  []jsonChange  `json:"changes"`
			Findings []jsonFinding `json:"findings"`
		}{jsonChanges(changes), jsonFindings(findings)})
	}
	if len(changes)+len(findings) == 0 {
		_, err = io.WriteString(out, "no drift\n")
		return code, err
	}
	var b strings.Builder
	for _, c := range changes {
		fmt.Fprintf(&b, "%s: differs: %s\n", c.Owner, changeLine(c))
	}
	for _, f := range findings {
		fmt.Fprintf(&b, "%s: %s\n", f.Owner, findingLine(f))
	}
	_, err = io.WriteString(out, b.String())
	return code, err
}

// driftOf is the drift in statuses: every pending change that alters the
// schema (a change with a Kind; a hand-written migration, statement or step
// has none, and is the ledger's business), every finding, and the exit code:
// ExitRefused when an owner would refuse, ExitDifference when there is any
// drift, ExitOK for none.
func driftOf(statuses []migrate.OwnerStatus) (migrate.Changes, []migrate.Finding, int) {
	var changes migrate.Changes
	var findings []migrate.Finding
	code := ExitOK
	for _, st := range statuses {
		for _, c := range st.Pending {
			if c.Kind != 0 {
				changes = append(changes, c)
			}
		}
		findings = append(findings, st.Findings...)
		if st.Refusal != nil {
			code = ExitRefused
		}
	}
	if code == ExitOK && len(changes)+len(findings) > 0 {
		code = ExitDifference
	}
	return changes, findings, code
}

// runApply runs migrate.Auto and prints what it did: the rows it adopted,
// the changes it applied, what it left in place and every owner it is older
// for. When Auto stops, what it did before is printed first and the error is
// returned for Main.
func runApply(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	res, runErr := migrate.Auto(ctx, db, inv.runConfig, inv.cfg.Contributions...)
	var err error
	if inv.json {
		err = writeJSON(out, jsonResult{
			Applied: jsonChanges(res.Applied), Adopted: jsonAdopted(res.Adopted), Completed: jsonCompleted(res.Completed),
			Findings: jsonFindings(res.Findings), Older: jsonOlder(res.Older),
		})
	} else {
		_, err = io.WriteString(out, resultText(res))
	}
	if runErr != nil {
		return 0, runErr
	}
	return ExitOK, err
}

// resultText is what a run did, as a person reads it: the adopted rows, the
// applied changes as Changes.Text prints them, then what was left in place
// and the owners this release is older for.
func resultText(res migrate.Result) string {
	var b strings.Builder
	for _, a := range res.Adopted {
		fmt.Fprintf(&b, "adopted %s %s from %s\n", a.Owner, a.Name, adoptedFrom(a))
	}
	for _, c := range res.Completed {
		fmt.Fprintf(&b, "recorded %s %s into %s for the numbered releases\n", c.Owner, c.Name, completedInto(c))
	}
	if len(res.Applied) == 0 {
		b.WriteString("applied nothing\n")
	} else {
		fmt.Fprintf(&b, "applied %d changes:\n", len(res.Applied))
		b.WriteString(res.Applied.Text())
	}
	for _, f := range res.Findings {
		fmt.Fprintf(&b, "%s: %s\n", f.Owner, findingLine(f))
	}
	for _, o := range res.Older {
		fmt.Fprintf(&b, "%s: this release has generation %d, the database %d; nothing changed for it\n", o.Owner, o.Generation, o.Recorded)
	}
	return b.String()
}

// keepChanges is the changes of the owners --owner names, all without it.
func (inv invocation) keepChanges(changes migrate.Changes) migrate.Changes {
	if len(inv.owners) == 0 {
		return changes
	}
	out := migrate.Changes{}
	for _, c := range changes {
		if slices.Contains(inv.owners, c.Owner) {
			out = append(out, c)
		}
	}
	return out
}

// keepStatuses is the statuses of the owners --owner names, all without it.
func (inv invocation) keepStatuses(statuses []migrate.OwnerStatus) []migrate.OwnerStatus {
	if len(inv.owners) == 0 {
		return statuses
	}
	var out []migrate.OwnerStatus
	for _, st := range statuses {
		if slices.Contains(inv.owners, st.Owner) {
			out = append(out, st)
		}
	}
	return out
}

// changeLine is a change in one line: its object and detail.
func changeLine(c migrate.Change) string {
	if c.Detail == "" {
		return c.Object
	}
	return c.Object + ": " + c.Detail
}

// findingLine is a finding in one line without its owner: "left in place"
// or "refused", then its object and message.
func findingLine(f migrate.Finding) string {
	head := "left in place: "
	if f.Refused {
		head = "refused: "
	}
	if f.Object == "" {
		return head + f.Message
	}
	return head + f.Object + ": " + f.Message
}

// completedInto is where a completed row is written: its legacy table, or
// the ledger itself for a legacy ledger in place.
func completedInto(c migrate.CompletedRow) string {
	if c.Into == "" {
		return "the ledger, in place"
	}
	return c.Into
}

// adoptedFrom is where an adopted row comes from: its table, or "in place"
// for a row of the ledger itself.
func adoptedFrom(a migrate.AdoptedRow) string {
	if a.From == "" {
		return "in place"
	}
	return a.From
}

// firstLine is s up to its first line break, without the colon that
// introduced the lines after it: an error that lists every refusal on lines
// of its own, whose refusals the status already printed as findings.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSuffix(s[:i], ":")
	}
	return s
}

// writeJSON writes v as indented JSON and a newline.
func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// runSplit runs migrate.SplitLedger over the --from tables (every legacy
// ledger table without one) and prints each row it wrote, or would write
// under --dry-run, into which table.
func runSplit(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	rows, err := migrate.SplitLedger(ctx, db, inv.runConfig, inv.from...)
	if err != nil {
		return 0, err
	}
	if inv.json {
		return ExitOK, writeJSON(out, struct {
			DryRun bool               `json:"dry_run"`
			Split  []jsonCompletedRow `json:"split"`
		}{inv.dryRun, jsonCompleted(rows)})
	}
	if len(rows) == 0 {
		_, err = io.WriteString(out, "nothing to split: every legacy ledger table records what the ledger holds for it\n")
		return ExitOK, err
	}
	verb := "wrote"
	if inv.dryRun {
		verb = "would write"
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%s %s %s into %s\n", verb, r.Owner, r.Name, r.Into)
	}
	_, err = io.WriteString(out, b.String())
	return ExitOK, err
}

// runDropSource runs migrate.DropLedgerSource on the one --from table and
// prints what it found and did: nothing for a table that is not there, the
// rows it held otherwise, every one recorded in the ledger.
func runDropSource(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	found, err := migrate.DropLedgerSource(ctx, db, inv.runConfig, inv.from[0])
	if err != nil {
		return 0, err
	}
	if inv.json {
		return ExitOK, writeJSON(out, struct {
			Table   string `json:"table"`
			There   bool   `json:"there"`
			Rows    int    `json:"rows"`
			Dropped bool   `json:"dropped"`
		}{found.Table, found.There, found.Rows, found.There && !inv.dryRun})
	}
	var line string
	switch {
	case !found.There:
		line = fmt.Sprintf("%s is not there: nothing to drop\n", found.Table)
	case inv.dryRun:
		line = fmt.Sprintf("would drop %s: %d rows, every one recorded in the ledger\n", found.Table, found.Rows)
	default:
		line = fmt.Sprintf("dropped %s: %d rows, every one recorded in the ledger\n", found.Table, found.Rows)
	}
	_, err = io.WriteString(out, line)
	return ExitOK, err
}

// runLint prints the plan's safety findings, migrate.Lint's diagnostics of
// the owners --owner names, as one line each or as JSON, and returns
// ExitDifference when one has a code not passed to --ignore. An ignored code
// is still printed, so the output says what was accepted.
func runLint(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	var all []migrate.Diagnostic
	var err error
	if inv.files {
		all, err = migrate.LintFiles(ctx, inv.runConfig, *inv.cfg.Migrations, inv.fileVersions...)
	} else {
		all, err = migrate.Lint(ctx, db, inv.runConfig, inv.cfg.Contributions...)
	}
	if err != nil {
		return 0, err
	}
	if inv.staleHints {
		var stale []migrate.Diagnostic
		if inv.files {
			stale, err = migrate.StaleHintsFiles(ctx, inv.runConfig, *inv.cfg.Migrations, inv.cfg.Contributions...)
		} else {
			stale, err = migrate.StaleHints(ctx, db, inv.runConfig, inv.cfg.Contributions...)
		}
		if err != nil {
			return 0, err
		}
		all = append(all, stale...)
	}
	var diags []migrate.Diagnostic
	for _, d := range all {
		if len(inv.owners) == 0 || slices.Contains(inv.owners, d.Owner) {
			diags = append(diags, d)
		}
	}
	code := ExitOK
	for _, d := range diags {
		if !slices.Contains(inv.ignore, d.Code) {
			code = ExitDifference
		}
	}
	if inv.json {
		return code, writeJSON(out, struct {
			Diagnostics []jsonDiagnostic `json:"diagnostics"`
		}{jsonDiagnostics(diags, inv.ignore)})
	}
	_, err = io.WriteString(out, lintText(diags, inv.ignore))
	return code, err
}

// lintText is the diagnostics one per line, each ignored one marked, or
// "no findings".
func lintText(diags []migrate.Diagnostic, ignore []migrate.LintCode) string {
	if len(diags) == 0 {
		return "no findings\n"
	}
	var b strings.Builder
	for _, d := range diags {
		b.WriteString(d.String())
		if slices.Contains(ignore, d.Code) {
			b.WriteString(" (ignored)")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// runPrune prints what migrate.PlanPrune would drop for the one --owner,
// with each table's estimated rows and what it keeps and why, then reads a
// line from Stdin and drops only when the line is the owner's name, through
// migrate.Prune with the list printed, so what is dropped is what was read.
// Any other answer drops nothing and returns ExitRefused; nothing to drop
// returns ExitOK without asking.
func runPrune(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error) {
	p := migrate.Pruning{Owner: inv.owners[0], DropExtensions: inv.dropExtensions}
	plan, err := migrate.PlanPrune(ctx, db, inv.runConfig, p, inv.cfg.Contributions...)
	var b strings.Builder
	for _, f := range plan.Kept {
		b.WriteString(findingLine(f))
		b.WriteString("\n")
	}
	if err != nil {
		_, werr := io.WriteString(out, b.String())
		return 0, errors.Join(err, werr)
	}
	if len(plan.Drops) == 0 {
		b.WriteString("nothing to prune for " + p.Owner + "\n")
		_, err = io.WriteString(out, b.String())
		return ExitOK, err
	}
	b.WriteString("will drop:\n")
	b.WriteString(plan.Drops.Text())
	fmt.Fprintf(&b, "Type %s to drop the above; anything else drops nothing: ", p.Owner)
	if _, err := io.WriteString(out, b.String()); err != nil {
		return 0, err
	}
	in := inv.cfg.Stdin
	if in == nil {
		in = os.Stdin
	}
	line, rerr := bufio.NewReader(in).ReadString('\n')
	if strings.TrimSpace(line) != p.Owner {
		_, err := io.WriteString(out, "\nnothing dropped\n")
		if rerr != nil && rerr != io.EOF {
			err = errors.Join(err, fmt.Errorf("reading the confirmation: %w", rerr))
		}
		return ExitRefused, err
	}
	dropped, err := migrate.Prune(ctx, db, inv.runConfig, p, plan.Drops, inv.cfg.Contributions...)
	var done strings.Builder
	done.WriteString("\n")
	for _, c := range dropped {
		done.WriteString("dropped " + c.Owner + ": " + changeLine(c) + "\n")
	}
	if _, werr := io.WriteString(out, done.String()); werr != nil && err == nil {
		err = werr
	}
	return ExitOK, err
}
