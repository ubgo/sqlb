package migrate

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
)

// Native enums are Postgres types an owner declares beside its tables
// (Contribution.Enums), each with pg.CreateEnum, the statement that creates
// it, so its labels are written once. A run makes every one true before the
// owner's table changes, since a table, a column or a default may use it:
//
//   - A type the database lacks is created, a change of its own
//     (ChangeCreateEnum).
//   - A declared label the type lacks is added with ALTER TYPE ... ADD
//     VALUE, AFTER the declared label before it, or BEFORE the first label the
//     type has when it is the first, so the type's order, which comparing two
//     of its values follows, is the declared one; one change per label
//     (ChangeAddEnumValue), each committed before the next change runs.
//     Postgres refuses a label in the transaction that added it ("unsafe use
//     of new value", measured on 17), and every change that could use it, a
//     table, a column, a default or a statement, comes later in its own
//     transaction.
//   - A label the type has that the declaration lacks, or labels in another
//     order, is refused: Postgres can neither remove a label nor move one, so
//     the run cannot make the declaration true, and dropping and remaking the
//     type would rewrite every column of it. The refusal says what to do by
//     hand. A type of another kind under the name is refused too.
//
// A type no definition declares is never read, and a run never drops a type.
// Postgres only: SQLite and MySQL have no named enum type, and a run there
// refuses a contribution with Enums (validation).

// Enum is a native Postgres enum type an owner declares: pg.CreateEnum(e,
// labels...), whose Build creates it and whose Describe is the type and its
// labels in order. It is the Table interface's counterpart for a type, so
// the labels are written once, in the statement a fresh database runs, and
// every comparison reads them from there. A column of the type is declared
// as before, ddl.Column(c).As(e).
type Enum interface {
	Build() (ddl.Script, error)
	Describe() (schema.Enum, error)
}

// ownedEnum is one declared enum with its description.
type ownedEnum struct {
	def  Enum
	desc schema.Enum
}

// enumLabelLimit is the longest label Postgres keeps, in bytes; a longer one
// is refused by the server ("Labels must be 63 bytes or less", measured on
// 17), so validation refuses it before anything runs.
const enumLabelLimit = 63

// enumPath is how an enum is named in a change, a finding and the encoding:
// enum "status", or schema "auth" enum "status".
func enumPath(e schema.Enum) string {
	if e.Schema == "" {
		return "enum " + quote(e.Name)
	}
	return "schema " + quote(e.Schema) + " enum " + quote(e.Name)
}

// enumSpelling is the type's name as a column definition of it writes it,
// pg.Enum's Spelling, which a column's Raw holds: what ownerOrder matches a
// column's type against.
func enumSpelling(e schema.Enum) string {
	d := pg.Dialect{}
	if e.Schema == "" {
		return d.QuoteIdent(e.Name)
	}
	return d.QuoteIdent(e.Schema) + "." + d.QuoteIdent(e.Name)
}

// checkEnums refuses a contribution with Enums on an engine with no named
// enum type, and on Postgres an enum's name that is not lower case (unless
// the owner runs on Postgres alone) or longer than the engine keeps, a label
// longer than Postgres keeps, and a label declared twice. Two owners
// declaring one type, or a type sharing a table's name, is checkNamesUnique's.
func checkEnums(v *validation) []refusal {
	var out []refusal
	for _, o := range v.owners {
		if len(o.enums) == 0 {
			continue
		}
		if v.engine != render.DialectPostgres {
			out = append(out, refusal{owner: o.label, reason: fmt.Sprintf("Contribution.Enums declares %d native enums, which only Postgres has, and this run is on %s; on %s declare the column's values as a CHECK (ddl.OneOf) and leave Enums empty", len(o.enums), v.engine, v.engine), cause: ErrNotInPhase1})
			continue
		}
		kept := quotedCaseKept(o.c.Engines)
		for _, e := range o.enums {
			path := enumPath(e.desc)
			for _, n := range []string{e.desc.Schema, e.desc.Name} {
				if !kept && n != strings.ToLower(n) {
					out = append(out, refusal{owner: o.label, object: path, reason: fmt.Sprintf("the name %q must be lower case: only an owner whose Engines lists postgres alone may use upper case", n)})
				}
			}
			if l := v.limit.length(e.desc.Name); v.limit.max > 0 && l > v.limit.max {
				out = append(out, refusal{owner: o.label, object: path, reason: fmt.Sprintf("the name %q is %d %s; %s keeps %d", e.desc.Name, l, v.limit.unit(), v.engine, v.limit.max)})
			}
			seen := map[string]bool{}
			for _, l := range e.desc.Labels {
				switch {
				case seen[l]:
					out = append(out, refusal{owner: o.label, object: path, reason: fmt.Sprintf("the label %q is declared twice; an enum's labels are distinct", l)})
				case len(l) > enumLabelLimit:
					out = append(out, refusal{owner: o.label, object: path, reason: fmt.Sprintf("the label %q is %d bytes; Postgres keeps %d", l, len(l), enumLabelLimit)})
				}
				seen[l] = true
			}
		}
	}
	return out
}

// enumDeps is every other owner whose enum a column of owner i's tables, or
// of the tables it extends, is typed with (an array of it included): the
// type must exist before the owner's tables are created or altered.
func enumDeps(owners []owned, i int) []int {
	byType := map[string]int{}
	for j, o := range owners {
		for _, e := range o.enums {
			byType[enumSpelling(e.desc)] = j
		}
	}
	var deps []int
	for _, t := range slices.Concat(owners[i].tables, owners[i].extends) {
		for _, c := range t.desc.Columns {
			raw := c.Raw
			for strings.HasSuffix(raw, "[]") {
				raw = strings.TrimSuffix(raw, "[]")
			}
			if j, ok := byType[raw]; ok && j != i {
				deps = append(deps, j)
			}
		}
	}
	return deps
}

// enumsEncoding is the lines of the declared enums, sorted by schema and
// name: each enum's labels in their order, which is meaning; empty for none,
// so an owner without enums encodes as before. Two enums of one name are
// errAmbiguousDefinition.
func enumsEncoding(es []schema.Enum) (string, error) {
	sorted := slices.Clone(es)
	slices.SortStableFunc(sorted, func(a, b schema.Enum) int {
		return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name))
	})
	var e encoder
	for i, en := range sorted {
		if i > 0 && en.Schema == sorted[i-1].Schema && en.Name == sorted[i-1].Name {
			return "", fmt.Errorf("%w: %s", errAmbiguousDefinition, enumPath(en))
		}
		e.line(enumPath(en), "labels", listText(en.Labels))
	}
	return e.b.String(), nil
}

// describeEnums describes c's enums in order; a nil one or one whose
// Describe fails is an error naming its position.
func describeEnums(c Contribution) ([]schema.Enum, error) {
	out := make([]schema.Enum, 0, len(c.Enums))
	for i, e := range c.Enums {
		if isNil(e) {
			return nil, fmt.Errorf("%w: %s, enum %d", ErrNilTable, c.Owner, i)
		}
		desc, err := e.Describe()
		if err != nil {
			return nil, fmt.Errorf("migrate: %s, enum %d: %w", c.Owner, i, err)
		}
		out = append(out, desc)
	}
	return out, nil
}

// enumKeys is each enum's name as catalog.Enums takes it.
func enumKeys(es []ownedEnum) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = catalog.Key(e.desc.Schema, e.desc.Name)
	}
	return out
}

// readEnums reads the owner's declared enums from the catalogue q sees, the
// plan's snapshot; nothing is read for an owner that declares none.
func readEnums(ctx context.Context, q execQuerier, d render.Dialect, o owned) (map[string]catalog.Enum, error) {
	if len(o.enums) == 0 {
		return nil, nil
	}
	live, err := catalog.Enums(ctx, q, d, enumKeys(o.enums))
	if err != nil {
		return nil, fmt.Errorf("migrate: %s: reading the enums: %w", o.c.Owner, err)
	}
	return live, nil
}

// planEnums is the owner's enum changes, pure: in the order declared, each
// type the database lacks created, then each label a type lacks added in
// declared order, and a refusal for a type of another kind, a label the type
// has and the declaration lacks, and labels in another order. live is
// catalog.Enums's answer for the owner's enums.
func planEnums(o owned, live map[string]catalog.Enum) ([]change, []Finding) {
	var changes []change
	var findings []Finding
	gen := int64(o.c.Generation)
	refuse := func(path, msg string) {
		findings = append(findings, Finding{Owner: o.c.Owner, Object: path, Refused: true, Message: msg})
	}
	for _, e := range o.enums {
		path := enumPath(e.desc)
		have, ok := live[catalog.Key(e.desc.Schema, e.desc.Name)]
		if !ok {
			script, err := e.def.Build()
			if err != nil {
				refuse(path, "the enum does not build: "+err.Error())
				continue
			}
			changes = append(changes, change{
				owner: o.c.Owner, kind: RowChange, changeKind: ChangeCreateEnum, path: path,
				effect: EffectAdditive, generation: gen, script: script,
				detail: fmt.Sprintf("%s, %d labels", ChangeCreateEnum, len(e.desc.Labels)),
			})
			continue
		}
		if have.Kind != catalog.KindEnum {
			refuse(path, fmt.Sprintf("the database has a %s of this name in schema %q, not an enum; a run never replaces a type, so rename one of them", have.Kind, have.Schema))
			continue
		}
		cmpd := catalog.CompareEnumLabels(e.desc.Labels, have.Labels)
		if len(cmpd.Undeclared) > 0 {
			refuse(path, fmt.Sprintf("the database's type has the labels %s, which the definition does not declare (it has %s, the definition %s); Postgres cannot drop an enum label, so a run never removes one: declare them again, or %s", listText(cmpd.Undeclared), listText(have.Labels), listText(e.desc.Labels), rebuildByHand))
			continue
		}
		if cmpd.Reordered {
			refuse(path, fmt.Sprintf("the database's type orders its labels %s and the definition %s; comparing two values follows the type's order and Postgres cannot move a label, so declare them in the database's order, or %s", listText(have.Labels), listText(e.desc.Labels), rebuildByHand))
			continue
		}
		for _, a := range cmpd.Added {
			c, err := addEnumValue(o, e.desc, a)
			if err != nil {
				refuse(path, "the label does not build: "+err.Error())
				break
			}
			changes = append(changes, c)
		}
	}
	return changes, findings
}

// rebuildByHand is what a refusal of a label removed or moved tells the
// operator to run, executed by TestEnum_PostgresRebuildByHandThenAdopted: a
// default of the old type cannot be cast, so it is dropped and set again.
const rebuildByHand = "rebuild the type by hand in one transaction: CREATE TYPE a new one with the declared labels; on every column of the old type DROP DEFAULT, ALTER COLUMN ... TYPE <new> USING <column>::text::<new> and SET DEFAULT again; DROP TYPE the old; ALTER TYPE the new RENAME TO the old name"

// addEnumValue is the change that adds one label to a declared enum, at the
// place a keeps the declared order with.
func addEnumValue(o owned, e schema.Enum, a catalog.EnumLabel) (change, error) {
	st := pg.AlterEnum(pg.Enum[string]{Schema: e.Schema, Name: e.Name}).AddValue(a.Label)
	where := "at the end"
	switch {
	case a.After != "":
		st, where = st.After(a.After), "after "+quote(a.After)
	case a.Before != "":
		st, where = st.Before(a.Before), "before "+quote(a.Before)
	}
	script, err := st.Build()
	if err != nil {
		return change{}, err
	}
	return change{
		owner: o.c.Owner, kind: RowChange, changeKind: ChangeAddEnumValue, path: enumPath(e) + " label " + quote(a.Label),
		effect: EffectAdditive, generation: int64(o.c.Generation), script: script,
		detail: fmt.Sprintf("%s, %s", ChangeAddEnumValue, where),
	}, nil
}

// installEnums is the CREATE TYPE of every contribution's enums, in the
// order given, which Install runs before any table.
func installEnums(contribs []Contribution) (ddl.Script, error) {
	var out ddl.Script
	for _, c := range contribs {
		for i, e := range c.Enums {
			if isNil(e) {
				return nil, fmt.Errorf("%w: %s, enum %d", ErrNilTable, c.Owner, i)
			}
			s, err := e.Build()
			if err != nil {
				return nil, fmt.Errorf("migrate: %s, enum %d: %w", c.Owner, i, err)
			}
			out = append(out, s...)
		}
	}
	return out, nil
}
