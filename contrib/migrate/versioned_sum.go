package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/ubgo/sqlb/ddl"
)

// A file's hash is SHA-256 over a hand-written encoding of the compiled File,
// every field of every operation, statement, check and rebuild written as
// one line, so an edit to any of them moves it (V6). It is the value, not the
// file's bytes, that is hashed: the command line runs from the application's
// compiled binary, which has the value, and gofmt cannot move a hash.
// TestFileHash_CoversEveryField fails on a field the encoding leaves out.
//
// migrations.sum is a total line, then one line per file in version order:
//
//	h1:<total>
//	20261209100000_initial.go h1:<hash>
//
// Two branches that each add a file both change the total line, so git
// stops their merge at it, which is what sends the second branch to rebase.

// hashPrefix marks a file hash and the sum's total, version 1 of the
// encoding.
const hashPrefix = "h1:"

// Hash is the file's hash, "h1:" and the hex SHA-256 of its encoding: what
// migrations.sum lists for it and what its ledger row records.
func (f File) Hash() string {
	var b strings.Builder
	line := func(field string, v string) {
		b.WriteString(field)
		b.WriteByte(' ')
		b.WriteString(v)
		b.WriteByte('\n')
	}
	line("file", "1")
	line("version", quote(f.Version))
	line("name", quote(f.Name))
	line("engine", quote(string(f.Engine)))
	line("baseline", strconv.FormatBool(f.Baseline))
	for _, op := range f.Ops {
		line("op", quote(op.Owner))
		line(" row", quote(string(op.Row)))
		line(" kind", strconv.Itoa(int(op.Kind)))
		line(" object", quote(op.Object))
		line(" table", quote(op.Table))
		line(" effect", quote(string(op.Effect)))
		line(" generation", strconv.Itoa(op.Generation))
		line(" detail", quote(op.Detail))
		line(" rewrites", strconv.FormatBool(op.Rewrites))
		line(" name", quote(op.Name))
		// LeavesTables and Drops came after the first files were written, so
		// an operation with neither keeps the hash it was recorded under.
		if op.LeavesTables {
			line(" leaves_tables", "true")
		}
		if len(op.Drops) > 0 {
			line(" drops", listText(op.Drops))
		}
		line(" version", strconv.Itoa(op.Version))
		line(" replaces", strconv.FormatBool(op.Replaces))
		line(" done_by", quote(op.DoneBy))
		hashScript(line, " text", op.Text)
		line(" rows", strconv.FormatBool(op.Rows))
		line(" check_views", strconv.FormatBool(op.CheckViews))
		hashScript(line, " sql", op.SQL)
		for _, c := range op.Checks {
			line(" check", strconv.Itoa(int(c.Kind)))
			line("  table", quote(c.Table))
			line("  name", quote(c.Name))
			line("  column", quote(c.Column))
			line("  columns", listText(c.Columns))
			line("  where", quote(c.Where))
			line("  expr", quote(c.Expr))
			line("  ref_table", quote(c.RefTable))
			line("  ref_columns", listText(c.RefColumns))
			line("  key", listText(c.Key))
			line("  spelling", quote(c.Spelling))
			line("  affinity", quote(c.Affinity))
			// Collation came after the first files were written, so it is
			// hashed only when set: a file with none keeps the hash it was
			// recorded under.
			if c.Collation != "" {
				line("  collation", quote(c.Collation))
			}
			// From came later still, under the same rule.
			if c.From != "" {
				line("  from", quote(c.From))
			}
			// Collations came after both, under the same rule.
			if len(c.Collations) > 0 {
				line("  collations", listText(c.Collations))
			}
			// Exprs came later still, under the same rule.
			if len(c.Exprs) > 0 {
				line("  exprs", listText(c.Exprs))
			}
			// NullsNotDistinct came before Exprs, under the same rule.
			if c.NullsNotDistinct {
				line("  nulls_not_distinct", "true")
			}
			// Settings came last, under the same rule.
			if len(c.Settings) > 0 {
				line("  settings", listText(c.Settings))
			}
		}
		if r := op.Rebuild; r != nil {
			line(" rebuild", quote(r.Table))
			line("  declared_indexes", listText(r.DeclaredIndexes))
			line("  loses", listText(r.Loses))
			// Drops and Adds came after the first files were written, so a file with
			// none keeps the hash it was recorded under.
			if len(r.Drops) > 0 {
				line("  drops", listText(r.Drops))
			}
			for _, c := range r.Adds {
				line("  adds", listText([]string{c.Name, c.Definition, c.Default}))
			}
		}
		line(" state", quote(op.State))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hashPrefix + hex.EncodeToString(sum[:])
}

// hashScript writes a script's statements, each with its flags.
func hashScript(line func(string, string), field string, s ddl.Script) {
	for _, st := range s {
		line(field, quote(st.SQL))
		line(field+"_flags", strconv.FormatBool(st.Transactional)+" "+strconv.FormatBool(st.OutsideTransaction)+" "+strconv.FormatBool(st.MustReturnNoRows)+" "+quote(st.SkipIf))
	}
}

// Sum is the directory's migrations.sum: the total line, then each file's
// name on disk and hash, in version order.
func (dir Directory) Sum() []byte {
	var files strings.Builder
	for _, f := range dir.Files {
		files.WriteString(f.base() + ".go " + f.Hash() + "\n")
	}
	total := sha256.Sum256([]byte(files.String()))
	return []byte(hashPrefix + hex.EncodeToString(total[:]) + "\n" + files.String())
}
