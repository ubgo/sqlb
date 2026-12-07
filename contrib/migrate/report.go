package migrate

import (
	"context"
	"log/slog"
)

// reporter writes Auto's lines to Config.Report: one per change applied or,
// under DryRun, planned, one per legacy row adopted or that would be, one
// per migration recorded in a legacy ledger or that would be, one per
// finding, one per owner the release is older for, and one at the end. Its zero value, a nil logger, writes nothing, so a
// run without a Report pays for no formatting.
type reporter struct{ log *slog.Logger }

// applied reports a change the run applied.
func (r reporter) applied(ctx context.Context, c Change) {
	if r.log != nil {
		r.log.InfoContext(ctx, "migrate: applied", "owner", c.Owner, "object", c.Object, "detail", c.Detail)
	}
}

// planned reports a change a dry run would apply.
func (r reporter) planned(ctx context.Context, c Change) {
	if r.log != nil {
		r.log.InfoContext(ctx, "migrate: would apply", "owner", c.Owner, "object", c.Object, "detail", c.Detail)
	}
}

// adopted reports a row the run adopted from a legacy ledger.
func (r reporter) adopted(ctx context.Context, a AdoptedRow) {
	if r.log != nil {
		r.log.InfoContext(ctx, "migrate: adopted", "owner", a.Owner, "name", a.Name, "from", adoptedFrom(a))
	}
}

// wouldAdopt reports a row a dry run would adopt from a legacy ledger.
func (r reporter) wouldAdopt(ctx context.Context, a AdoptedRow) {
	if r.log != nil {
		r.log.InfoContext(ctx, "migrate: would adopt", "owner", a.Owner, "name", a.Name, "from", adoptedFrom(a))
	}
}

// completed reports a migration the run recorded in a legacy ledger.
func (r reporter) completed(ctx context.Context, c CompletedRow) {
	if r.log != nil {
		r.log.InfoContext(ctx, "migrate: recorded for the numbered releases", "owner", c.Owner, "name", c.Name, "into", completedInto(c))
	}
}

// wouldComplete reports a migration a dry run would record in a legacy
// ledger.
func (r reporter) wouldComplete(ctx context.Context, c CompletedRow) {
	if r.log != nil {
		r.log.InfoContext(ctx, "migrate: would record for the numbered releases", "owner", c.Owner, "name", c.Name, "into", completedInto(c))
	}
}

// completedInto is where a completed row is written, as a report line says
// it.
func completedInto(c CompletedRow) string {
	if c.Into == "" {
		return "the ledger, in place"
	}
	return c.Into
}

// adoptedFrom is where an adopted row comes from, as a report line says it.
func adoptedFrom(a AdoptedRow) string {
	if a.From == "" {
		return "in place"
	}
	return a.From
}

// finding reports a finding: a refusal as a warning, anything left in place
// as information.
func (r reporter) finding(ctx context.Context, f Finding) {
	if r.log == nil {
		return
	}
	if f.Refused {
		r.log.WarnContext(ctx, "migrate: refused", "owner", f.Owner, "object", f.Object, "message", f.Message)
		return
	}
	r.log.InfoContext(ctx, "migrate: left in place", "owner", f.Owner, "object", f.Object, "message", f.Message)
}

// older reports an owner for which this release is older than the database.
func (r reporter) older(ctx context.Context, b OwnerBehind) {
	if r.log != nil {
		r.log.WarnContext(ctx, "migrate: this release is older than the database; nothing changed for the owner",
			"owner", b.Owner, "generation", b.Generation, "recorded", b.Recorded, "breaking", len(b.Breaking), "unknown", len(b.Unknown))
	}
}

// done reports how the run ended.
func (r reporter) done(ctx context.Context, res Result, err error) {
	if r.log == nil {
		return
	}
	if err != nil {
		r.log.ErrorContext(ctx, "migrate: stopped", "applied", len(res.Applied), "error", err)
		return
	}
	r.log.InfoContext(ctx, "migrate: done", "applied", len(res.Applied), "adopted", len(res.Adopted), "completed", len(res.Completed), "findings", len(res.Findings), "older", len(res.Older))
}
