package migrate

import "errors"

// StatusOf folds what Inspect read, one OwnerStatus per owner, into the one
// Status a start-up version gate reads, so a gate written for Ledger.Status
// judges an auto-mode database by the same three questions: is the database
// newer than this release, what is pending, and what changed.
//
// Why it exists: Inspect answers per owner, in auto mode's terms
// (generations, change rows, adoption), and every application that gates its
// start on a version had to fold that into one answer itself, deciding each
// time which rows a newer release wrote and making the same two mistakes: a
// newer migration counted twice, and a newer database missed when its only
// row was a state row. The fold belongs beside the rules it reads.
//
// What stays true, for every owner in order:
//
//   - Unknown is what a newer release recorded: every hand-written migration
//     the owner's contribution does not list (OwnerStatus.Unknown), and every
//     row recorded under a higher generation than this release's, oldest
//     first, each row once. A newer release that added a column or a table is
//     ahead the same way one that added a numbered migration is, so an
//     additive change counts, unlike Ledger.Status's bridge rule, which
//     judges only breaking rows because a release without generations cannot
//     tell. The owner's state row of a higher generation is counted only when
//     nothing else of the owner is unknown, so a newer database is never
//     missed and one change is not reported twice. So Status.Newer() is true
//     exactly when some OwnerStatus.Newer is.
//   - Applied is every other row of the owner as "owner/name", and every row
//     Config.Legacy would copy from another table (OwnerStatus.Adopting with
//     a From), which the status already counts as a baseline row. A row
//     converted in place is in Applied once, as the ledger holds it.
//   - Pending is what Auto would apply, as "owner: object", in its order:
//     OwnerStatus.Pending, so neither a row to adopt nor a statement Auto
//     would record without running (OwnerStatus.Recording) is pending, and a
//     gate on Status.Current passes before the first Auto on the database the
//     last numbered release migrated.
//   - Changed is every changed migration and Once statement as
//     "owner/name" (a statement as "owner/statement/<name>").
//
// Every slice is non-nil, as Ledger.Status's are. StatusOf fails with the
// first OwnerStatus.Refusal that is not about a newer database
// (ErrNewerDatabase, ErrUnknownMigration): Auto would stop on it for another
// reason (ErrRefused, ErrChecksumMismatch from an adoption), so the start
// stops on it as Auto would. A newer database is never an error here; the
// gate decides on Unknown.
func StatusOf(sts []OwnerStatus) (Status, error) {
	out := Status{Applied: []string{}, Pending: []string{}, Changed: []string{}, Unknown: []AppliedMigration{}}
	for _, st := range sts {
		if st.Refusal != nil && !errors.Is(st.Refusal, ErrNewerDatabase) && !errors.Is(st.Refusal, ErrUnknownMigration) {
			return Status{}, st.Refusal
		}
		newer, applied := splitNewer(st)
		out.Unknown = append(out.Unknown, newer...)
		out.Applied = append(out.Applied, rowNames(applied)...)
		for _, a := range st.Adopting {
			if a.From != "" {
				out.Applied = append(out.Applied, a.Owner+"/"+a.Name)
			}
		}
		for _, c := range st.Pending {
			out.Pending = append(out.Pending, c.Owner+": "+c.Object)
		}
		for _, name := range st.Changed {
			out.Changed = append(out.Changed, st.Owner+"/"+name)
		}
	}
	return out, nil
}

// splitNewer splits one owner's rows into what a newer release recorded and
// the rest, each in the ledger's order. Newer is every hand-written migration
// the contribution does not list and every row of a higher generation, a
// state row among them only when it is the only one; a state row left out so
// is in neither list. A listed migration Applied does not hold (both come
// from one read, so it always does) is still newer, so a gate never misses
// it.
func splitNewer(st OwnerStatus) (newer, applied []AppliedMigration) {
	type key struct {
		kind RowKind
		name string
	}
	unlisted := map[key]bool{}
	for _, r := range st.Unknown {
		unlisted[key{r.Kind, r.Name}] = true
	}
	gen := int64(st.Generation)
	var states []AppliedMigration
	for _, r := range st.Applied {
		k := key{r.Kind, r.Name}
		switch {
		case unlisted[k]:
			delete(unlisted, k)
			newer = append(newer, r)
		case r.Generation <= gen:
			applied = append(applied, r)
		case r.Kind == RowState:
			states = append(states, r)
		default:
			newer = append(newer, r)
		}
	}
	for _, r := range st.Unknown {
		if unlisted[key{r.Kind, r.Name}] {
			newer = append(newer, r)
		}
	}
	if len(newer) == 0 {
		newer = states
	}
	return newer, applied
}
