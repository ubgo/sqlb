package cli

import (
	"slices"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
)

// The JSON forms. Each is the migrate type it mirrors, with snake_case names,
// kinds as their names rather than numbers, errors as their text and every
// list present (empty rather than null), so a script reads one shape whatever
// the database holds. A field is added, never renamed or removed.

// jsonChange is a migrate.Change.
type jsonChange struct {
	Owner      string          `json:"owner"`
	Kind       string          `json:"kind,omitempty"`
	Object     string          `json:"object"`
	Effect     string          `json:"effect,omitempty"`
	Generation int             `json:"generation"`
	Detail     string          `json:"detail,omitempty"`
	Rewrites   bool            `json:"rewrites,omitempty"`
	Statements []jsonStatement `json:"statements"`
}

// jsonStatement is a ddl.Statement: its SQL and the flags a runner honours.
type jsonStatement struct {
	SQL                string `json:"sql"`
	Transactional      bool   `json:"transactional"`
	OutsideTransaction bool   `json:"outside_transaction,omitempty"`
	MustReturnNoRows   bool   `json:"must_return_no_rows,omitempty"`
	SkipIf             string `json:"skip_if,omitempty"`
}

// jsonFinding is a migrate.Finding.
type jsonFinding struct {
	Owner   string `json:"owner"`
	Object  string `json:"object,omitempty"`
	Refused bool   `json:"refused"`
	Message string `json:"message"`
}

// jsonRow is a migrate.AppliedMigration, a ledger row.
type jsonRow struct {
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	Seq        int64     `json:"seq"`
	Generation int64     `json:"generation"`
	Effect     string    `json:"effect,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	Checksum   string    `json:"checksum"`
	AppliedAt  time.Time `json:"applied_at"`
}

// jsonAdoptedRow is a migrate.AdoptedRow; From is empty for a row adopted in
// place.
type jsonAdoptedRow struct {
	Owner     string    `json:"owner"`
	Name      string    `json:"name"`
	Checksum  string    `json:"checksum"`
	AppliedAt time.Time `json:"applied_at"`
	From      string    `json:"from"`
}

// jsonStatus is a migrate.OwnerStatus; Refusal is the error's text, empty
// when apply would run.
type jsonStatus struct {
	Owner      string             `json:"owner"`
	Generation int                `json:"generation"`
	Recorded   int64              `json:"recorded"`
	Newer      bool               `json:"newer"`
	Breaking   []jsonRow          `json:"breaking"`
	Unknown    []jsonRow          `json:"unknown"`
	Applied    []jsonRow          `json:"applied"`
	Adopting   []jsonAdoptedRow   `json:"adopting"`
	Completing []jsonCompletedRow `json:"completing"`
	Changed    []string           `json:"changed"`
	Recording  []jsonChange       `json:"recording"`
	Pending    []jsonChange       `json:"pending"`
	Findings   []jsonFinding      `json:"findings"`
	Refusal    string             `json:"refusal,omitempty"`
}

// jsonBehind is a migrate.OwnerBehind.
type jsonBehind struct {
	Owner      string    `json:"owner"`
	Generation int       `json:"generation"`
	Recorded   int64     `json:"recorded"`
	Breaking   []jsonRow `json:"breaking"`
	Unknown    []jsonRow `json:"unknown"`
}

// jsonCompletedRow is a migrate.CompletedRow; Into is empty for a row of a
// legacy ledger in place, a baseline row of the ledger itself.
type jsonCompletedRow struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	Into  string `json:"into"`
}

// jsonResult is a migrate.Result. The error Auto stopped with is not in it:
// it goes to Stderr, and the exit code says what kind it was.
type jsonResult struct {
	Applied   []jsonChange       `json:"applied"`
	Adopted   []jsonAdoptedRow   `json:"adopted"`
	Completed []jsonCompletedRow `json:"completed"`
	Findings  []jsonFinding      `json:"findings"`
	Older     []jsonBehind       `json:"older"`
}

// jsonChanges is changes in their JSON form.
func jsonChanges(changes migrate.Changes) []jsonChange {
	out := make([]jsonChange, 0, len(changes))
	for _, c := range changes {
		jc := jsonChange{
			Owner: c.Owner, Object: c.Object, Effect: string(c.Effect), Generation: c.Generation,
			Detail: c.Detail, Rewrites: c.Rewrites, Statements: make([]jsonStatement, 0, len(c.Script)),
		}
		if c.Kind != 0 {
			jc.Kind = c.Kind.String()
		}
		for _, st := range c.Script {
			jc.Statements = append(jc.Statements, jsonStatement{
				SQL: st.SQL, Transactional: st.Transactional, OutsideTransaction: st.OutsideTransaction,
				MustReturnNoRows: st.MustReturnNoRows, SkipIf: st.SkipIf,
			})
		}
		out = append(out, jc)
	}
	return out
}

// jsonFindings is findings in their JSON form.
func jsonFindings(findings []migrate.Finding) []jsonFinding {
	out := make([]jsonFinding, 0, len(findings))
	for _, f := range findings {
		out = append(out, jsonFinding{Owner: f.Owner, Object: f.Object, Refused: f.Refused, Message: f.Message})
	}
	return out
}

// jsonRows is ledger rows in their JSON form.
func jsonRows(rows []migrate.AppliedMigration) []jsonRow {
	out := make([]jsonRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, jsonRow{
			Name: r.Name, Kind: string(r.Kind), Seq: r.Seq, Generation: r.Generation,
			Effect: string(r.Effect), Detail: r.Detail, Checksum: r.Checksum, AppliedAt: r.AppliedAt,
		})
	}
	return out
}

// jsonCompleted is completed rows in their JSON form.
func jsonCompleted(rows []migrate.CompletedRow) []jsonCompletedRow {
	out := make([]jsonCompletedRow, 0, len(rows))
	for _, c := range rows {
		out = append(out, jsonCompletedRow{Owner: c.Owner, Name: c.Name, Into: c.Into})
	}
	return out
}

// jsonAdopted is adopted rows in their JSON form.
func jsonAdopted(rows []migrate.AdoptedRow) []jsonAdoptedRow {
	out := make([]jsonAdoptedRow, 0, len(rows))
	for _, a := range rows {
		out = append(out, jsonAdoptedRow{Owner: a.Owner, Name: a.Name, Checksum: a.Checksum, AppliedAt: a.AppliedAt, From: a.From})
	}
	return out
}

// jsonStatuses is statuses in their JSON form.
func jsonStatuses(statuses []migrate.OwnerStatus) []jsonStatus {
	out := make([]jsonStatus, 0, len(statuses))
	for _, st := range statuses {
		js := jsonStatus{
			Owner: st.Owner, Generation: st.Generation, Recorded: st.Recorded, Newer: st.Newer,
			Breaking: jsonRows(st.Breaking), Unknown: jsonRows(st.Unknown), Applied: jsonRows(st.Applied),
			Adopting: jsonAdopted(st.Adopting), Completing: jsonCompleted(st.Completing), Changed: append([]string{}, st.Changed...),
			Recording: jsonChanges(st.Recording), Pending: jsonChanges(st.Pending), Findings: jsonFindings(st.Findings),
		}
		if st.Refusal != nil {
			js.Refusal = st.Refusal.Error()
		}
		out = append(out, js)
	}
	return out
}

// jsonOlder is the owners a run is older for, in their JSON form.
func jsonOlder(older []migrate.OwnerBehind) []jsonBehind {
	out := make([]jsonBehind, 0, len(older))
	for _, o := range older {
		out = append(out, jsonBehind{Owner: o.Owner, Generation: o.Generation, Recorded: o.Recorded, Breaking: jsonRows(o.Breaking), Unknown: jsonRows(o.Unknown)})
	}
	return out
}

// jsonDiagnostic is a migrate.Diagnostic, with whether --ignore names its
// code.
type jsonDiagnostic struct {
	Code    string `json:"code"`
	Owner   string `json:"owner"`
	Object  string `json:"object"`
	Kind    string `json:"kind,omitempty"`
	Message string `json:"message"`
	Ignored bool   `json:"ignored"`
}

// jsonDiagnostics is diagnostics in their JSON form.
func jsonDiagnostics(diags []migrate.Diagnostic, ignore []migrate.LintCode) []jsonDiagnostic {
	out := make([]jsonDiagnostic, 0, len(diags))
	for _, d := range diags {
		jd := jsonDiagnostic{Code: string(d.Code), Owner: d.Owner, Object: d.Object, Message: d.Message, Ignored: slices.Contains(ignore, d.Code)}
		if d.Kind != 0 {
			jd.Kind = d.Kind.String()
		}
		out = append(out, jd)
	}
	return out
}
