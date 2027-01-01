// Package schema describes what tables exist, so that two packages which do not
// know about each other can still be migrated together.
//
// The query layers already solve half of this. A library exports typed columns
// and an application joins across the boundary, because both sides speak one
// vocabulary: expr.Table and expr.Col. Without a shared vocabulary for the
// schema itself, every generator and migration tool built on sqlb invents its
// own description, and the moment a library declares its tables in one format
// and the application uses another, a migration runner holds two incompatible
// accounts of the same database and can order neither.
//
// So this package is not a migration engine and never renders DDL. It is the
// noun those tools agree on. A migration engine, a code generator and an
// introspector all live above it, in contrib or in somebody else's module, and
// none of them has to agree with the others about anything but this.
//
// It imports expr, so a declared table can hand back the expr.Table and typed
// columns the query builder needs, and a caller never maintains the same table
// in two places.
package schema

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ubgo/sqlb/expr"
)

// Type is a logical column type, not a SQL one.
//
// Deliberately logical: "the smallest integer that holds a user id" is a
// portable idea, whereas INTEGER, INT4 and Int32 are three engines disagreeing
// about how to spell it. Mapping a Type to an engine's spelling is the job of
// whatever renders DDL, which is a layer above this one and knows which engine
// it is targeting. Keeping the mapping out of here is what lets one declaration
// serve Postgres and SQLite without a conditional in the declaration.
type Type string

// The portable column types. This is a closed set on purpose: every entry has
// to mean the same thing on Postgres, MySQL, SQLite and ClickHouse, which is
// the same universality rule the core builder follows. An engine-specific type
// belongs in a Raw column, where it is visibly engine-specific.
const (
	TypeText      Type = "text"
	TypeInt       Type = "int"
	TypeBigInt    Type = "bigint"
	TypeBool      Type = "bool"
	TypeFloat     Type = "float"
	TypeBytes     Type = "bytes"
	TypeTimestamp Type = "timestamp"
	TypeDate      Type = "date"
	TypeUUID      Type = "uuid"
	TypeJSON      Type = "json"
	TypeDecimal   Type = "decimal"
)

// TypeValues is the canonical iteration order over the portable types, so a
// DDL renderer walks the same list this package defines rather than drifting
// into its own copy and silently omitting one.
var TypeValues = []Type{
	TypeText, TypeInt, TypeBigInt, TypeBool, TypeFloat, TypeBytes,
	TypeTimestamp, TypeDate, TypeUUID, TypeJSON, TypeDecimal,
}

// Action is what a foreign key does when the referenced row goes away.
type Action string

// The referential actions every engine here implements with the same meaning.
const (
	NoAction   Action = "NO ACTION"
	Restrict   Action = "RESTRICT"
	Cascade    Action = "CASCADE"
	SetNull    Action = "SET NULL"
	SetDefault Action = "SET DEFAULT"
)

// Column is one column's declaration.
//
// Raw is the single documented escape hatch, and it is per column rather than
// per table so that reaching for an engine-specific type costs one field and is
// visible in a diff. When Raw is set, Type is ignored by anything rendering
// DDL; the pair is checked by Validate so the contradiction cannot ship.
type Column struct {
	Name     string
	Type     Type
	Nullable bool
	// Default is rendered verbatim by a DDL renderer. It is a string rather
	// than a value because a default is frequently an expression, and quoting
	// rules belong to the engine, not here.
	Default string
	// Raw overrides Type with an engine's own spelling, for the case this
	// package's portable set cannot express.
	Raw string
	// Comment is carried through to DDL by renderers that support it.
	Comment string
	// Identity says whether the engine draws the column's value from a
	// sequence it owns, a Postgres identity or a MySQL AUTO_INCREMENT. The
	// zero value, IdentityNone, is a column whose value the application
	// writes, which is what every column meant before the field existed.
	Identity IdentityKind
	// Generated is the expression a generated column is computed from. The
	// zero value is a column that is not generated.
	Generated Generated
	// Collation is the collation the column's definition states, as the
	// engine names it, qualified as schema.name when it was declared with a
	// schema. Empty means the definition states none and the column takes
	// the table's or the database's default, so a comparison does not judge
	// it, which is how a column declared before this field existed keeps
	// its meaning.
	Collation string
	// CollationSchema is the schema Collation is qualified by when the
	// definition named the collation with one (pg.ColumnCollation):
	// Collation is then "schema.name", and this says where the schema ends,
	// which the text alone cannot, since a collation's own name may hold a
	// dot (the libc "en_US.utf8"). A statement written from a description,
	// contrib/migrate's change of a column's collation or type, writes such
	// a collation as two identifiers, "schema"."name", the only spelling
	// Postgres finds it by. Empty for a collation named bare, which the
	// search path finds. Comparisons read Collation alone.
	CollationSchema string
}

// IdentityKind is whether, and how, the engine supplies a column's value.
type IdentityKind string

// The identity kinds. ByDefault takes an explicit value when an INSERT gives
// one, as a Postgres BY DEFAULT identity and a MySQL AUTO_INCREMENT do;
// Always refuses one unless the INSERT overrides it, which only Postgres
// offers. Serial is a Postgres serial or bigserial column: an integer whose
// default draws from a sequence the column owns, which also takes an explicit
// value, and which is not an identity to Postgres, so changing between the
// two is a new column. The empty IdentityKind is IdentityNone.
const (
	IdentityNone      IdentityKind = ""
	IdentityByDefault IdentityKind = "BY DEFAULT"
	IdentityAlways    IdentityKind = "ALWAYS"
	IdentitySerial    IdentityKind = "SERIAL"
)

// Generated is a generated column's expression and whether it is stored.
//
// Expr is the engine's SQL with columns bare, a string for the reason
// Column.Default is one: its spelling belongs to the engine. Stored is false
// for a virtual column, computed when it is read; a description says which
// because the two take different statements to change and only a stored one
// can be indexed everywhere. The zero value, an empty Expr, is a column that
// is not generated.
type Generated struct {
	Expr   string
	Stored bool
}

// Check is a named CHECK constraint of the table.
//
// Expr is the predicate inside CHECK ( ), written as the engine's SQL with
// columns bare, a string for the reason Index.Where is one. Whether the engine
// enforces it (Postgres 18 and MySQL can declare a check NOT ENFORCED) and
// whether a Postgres child table inherits it are in Table.Settings.
type Check struct {
	Name string
	Expr string
}

// EngineIndexRef names an index of the table that schema.Index cannot
// describe, one with an expression key or of a MySQL FULLTEXT kind.
//
// It holds the name only, on purpose: the index's definition is the engine's,
// and describing it partly would be describing something it is not. A tool
// comparing a declaration with a live database matches it by name, or it would
// judge every such index undeclared, and finds what its statement says, its
// keys, method, included columns and the rest, in Table.Settings.
type EngineIndexRef struct {
	Name string
}

// Index is a secondary index declaration. The primary key is on Table, because
// every engine treats it specially.
//
// Every field after Unique is optional, and an index that sets none means what
// it always meant: its columns, in order, and whether it is unique.
type Index struct {
	Name    string
	Columns []string
	Unique  bool
	// Orders is the sort order of each key, one per entry of Columns. Nil
	// means the order was not stated, and a comparison does not judge it,
	// which is how an index declared before this field existed keeps its
	// meaning; a description made by an engine's CREATE INDEX builder states
	// it for every key.
	Orders []KeyOrder
	// Collations is the collation each key states of its own, one per entry
	// of Columns, empty for a key that states none and so compares as its
	// column does. Nil states none for any key. A key's own collation does
	// not follow its column's: a change of the column's collation leaves
	// such a key, and the uniqueness it enforces, as it was (measured on
	// Postgres 17 and 18 and SQLite 3.50), which is why a collation change's
	// duplicate check passes it by, and a new unique index's duplicate check
	// compares the key under it. Postgres's and SQLite's builders describe
	// it (MySQL's keys take none), and catalog reads it back where a key's
	// collation differs from its column's.
	Collations []string
	// Where is a partial index's predicate, written as the engine's SQL with
	// columns bare. Empty means the index is not partial. It is a string for
	// the reason Column.Default is: the expression's spelling belongs to the
	// engine, and comparing two spellings is the job of whatever reads the
	// database, which can ask the engine.
	Where string
	// NullsNotDistinct is a unique key that counts NULL as a value, Postgres
	// 15's NULLS NOT DISTINCT: two rows whose keys are equal with NULL in
	// the same places are duplicates, so a nullable column holds at most one
	// NULL. False is the rule of every engine without it, under which a row
	// with a NULL in its key never collides, and what an index described
	// before this field existed means. Postgres's builders describe it
	// (pg.CreateIndex and pg.Unique, NullsNotDistinct) and catalog reads it
	// back; a duplicate check counts NULL keys for such an index, since the
	// build refuses them.
	NullsNotDistinct bool
	// Method is the index's access method as Postgres names it: btree, gin,
	// or an extension's. Empty means that neither it nor Include nor
	// OpClasses was stated, and a comparison judges none of the three, which
	// is how an index described before these fields existed keeps its
	// meaning. Set, it states all three, so an empty Include is an index
	// with no included column. Postgres's builders describe it, btree for an
	// index that names none, and catalog reads it back; MySQL and SQLite
	// never set it.
	Method string
	// Include is the columns the index holds beside its key, Postgres's
	// INCLUDE, in order.
	Include []string
	// OpClasses is the operator class of each key, one per entry of Columns.
	// Nil beside a Method is the default one for every key, which is what an
	// index that names none has; catalog reads the class of every key.
	OpClasses []OpClass
}

// OpClass is the operator class of one index key: which operators the index
// serves the key for. The zero value is a key that names none and so has the
// default for its column's type.
type OpClass struct {
	// Name is the class's name without its schema. A description has it as
	// the definition names it, and catalog as the database has it.
	Name string
	// Default is set by catalog alone: the class is the one a key of this
	// type has when it names none. A definition may name the default one too,
	// so the two are the same when the names are, or when the definition
	// names none and the database's is the default.
	Default bool
}

// Direction is the sort order of one index key.
type Direction string

// The two directions. The empty Direction is ascending, the default every
// engine applies when an index key states none.
const (
	Ascending  Direction = "ASC"
	Descending Direction = "DESC"
)

// NullsOrder is where an index key sorts NULLs.
type NullsOrder string

// The two placements. The empty NullsOrder is the engine's default for the
// key's direction: on Postgres NULLs sort last ascending and first
// descending. Only Postgres lets an index state it.
const (
	NullsFirst NullsOrder = "NULLS FIRST"
	NullsLast  NullsOrder = "NULLS LAST"
)

// KeyOrder is how one index key is sorted.
type KeyOrder struct {
	Direction Direction
	Nulls     NullsOrder
}

// ForeignKey is a reference from this table to another.
//
// Table is named by string rather than by a Table value on purpose: the
// referenced table is frequently owned by a different package, and taking a
// value here would force that package to be imported, which is exactly the
// coupling this package exists to avoid. A Set resolves the names.
type ForeignKey struct {
	Name       string
	Columns    []string
	RefTable   string
	RefColumns []string
	OnDelete   Action
	OnUpdate   Action
}

// Table is one table's declaration.
//
// Alias is here so that the schema and the query builder cannot disagree. A
// caller declares the table once and calls Ref to get the expr.Table the
// builder wants, rather than writing the name and alias out a second time where
// a typo is a runtime surprise rather than a compile error.
type Table struct {
	Name       string
	Schema     string
	Alias      string
	Columns    []Column
	PrimaryKey []string
	// PrimaryKeyCollations is the collation each primary-key column states
	// of its own in the key, as Index.Collations is an index's: one per
	// entry of PrimaryKey, empty for none, nil for none at all.
	PrimaryKeyCollations []string
	Indexes              []Index
	ForeignKeys          []ForeignKey
	Comment              string
	// Charset and Collation are the table's default character set and
	// collation as its definition states them, MySQL's DEFAULT CHARSET and
	// COLLATE table options: what a column that states no collation of its
	// own takes. Empty states none, and a comparison does not judge it, so a
	// table described before these fields existed keeps its meaning. No
	// other engine has a table-level default, so only MySQL's builders
	// describe them.
	Charset   string
	Collation string
	// Checks is the table's named CHECK constraints. Nil is a table that
	// declares none.
	Checks []Check
	// EngineIndexes is the table's indexes Indexes cannot describe, by name.
	// Nil is a table that declares none.
	EngineIndexes []EngineIndexRef
	// Settings is everything else the definition says of the table and its
	// objects, each a Setting. A description made by an engine's CREATE TABLE
	// builder has every one its statement states; nil is a table that states
	// none, or one described by hand before the field existed.
	Settings []Setting
}

// Ref returns the expr.Table for this declaration, so a schema and the queries
// against it are never written out twice.
func (t Table) Ref() expr.Table {
	return expr.Table{Name: t.Name, Schema: t.Schema, Alias: t.Alias}
}

// Column finds a column by name.
func (t Table) Column(name string) (Column, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return Column{}, false
}

// ColumnNames returns the declared column names in order.
func (t Table) ColumnNames() []string {
	out := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		out[i] = c.Name
	}
	return out
}

// Col returns the typed expression for one of this table's columns.
//
// It is a function rather than a method because Go methods cannot take type
// parameters. The type argument is the caller's claim about the column's Go
// type, and it is checked against the declaration: asking for Col[int] on a
// text column is the mistake this package can actually catch, and catching it
// at declaration time beats a scan error in production.
func Col[T any](t Table, name string) (expr.Expr[T], error) {
	c, ok := t.Column(name)
	if !ok {
		return expr.Expr[T]{}, fmt.Errorf("schema: table %q has no column %q", t.Name, name)
	}
	if err := checkGoType[T](c); err != nil {
		return expr.Expr[T]{}, fmt.Errorf("schema: %s.%s: %w", t.Name, name, err)
	}
	return expr.Col[T](t.Ref(), name), nil
}

// MustCol is Col for a package-level declaration, panicking instead of
// returning an error.
//
// A library declares its columns in a var block, where there is no error to
// return: package initialisation has no error path, so every consumer would
// otherwise write the same three-line must helper around Col. Panicking is
// right here and nowhere else in this module, for the reason regexp.MustCompile
// panics — the argument is a literal the author wrote, so a failure is a
// program that is wrong rather than an input that is bad, it happens at package
// load, and it therefore cannot survive the first run of any test.
//
// Use Col wherever the table or the column name comes from outside the source,
// because there the failure is data and an error is the honest answer.
func MustCol[T any](t Table, name string) expr.Expr[T] {
	c, err := Col[T](t, name)
	if err != nil {
		panic(err)
	}
	return c
}

// ErrTypeMismatch reports that a Go type does not match a column's declared
// type.
var ErrTypeMismatch = errors.New("schema: Go type does not match the declared column type")

// checkGoType compares a requested Go type against the declaration. A Raw
// column is not checked, because this package does not know what the engine's
// own spelling means; that is the cost of the escape hatch and it is documented
// on Raw.
func checkGoType[T any](c Column) error {
	if c.Raw != "" {
		return nil
	}
	var zero T
	got := fmt.Sprintf("%T", zero)
	if got == "<nil>" {
		return nil // an interface or any: the caller has opted out
	}
	want, known := goTypes[c.Type]
	if !known {
		return nil
	}
	base := strings.TrimPrefix(got, "*")
	if base != got && !c.Nullable {
		return fmt.Errorf("%w: column is NOT NULL but was asked for %s", ErrTypeMismatch, got)
	}
	for _, w := range want {
		if base == w {
			return nil
		}
	}
	return fmt.Errorf("%w: column is %s, which is %s, but was asked for %s",
		ErrTypeMismatch, c.Type, strings.Join(want, " or "), got)
}

// goTypes is the Go types each portable type accepts. More than one is allowed
// where the choice is genuinely the caller's, such as whether a timestamp
// arrives as time.Time or as a string.
var goTypes = map[Type][]string{
	TypeText:      {"string"},
	TypeInt:       {"int", "int32", "int64"},
	TypeBigInt:    {"int64", "uint64"},
	TypeBool:      {"bool"},
	TypeFloat:     {"float32", "float64"},
	TypeBytes:     {"[]uint8"},
	TypeTimestamp: {"time.Time", "string"},
	TypeDate:      {"time.Time", "string"},
	TypeUUID:      {"string", "[]uint8"},
	TypeJSON:      {"string", "[]uint8"},
	TypeDecimal:   {"string", "float64"},
}

// Validate reports every problem with a declaration, rather than the first.
//
// Returning all of them matters because a schema is usually written in one
// sitting: fixing one typo only to be told about the next is the slowest
// possible way to find four mistakes.
func (t Table) Validate() error {
	var errs []error
	if t.Name == "" {
		errs = append(errs, errors.New("table has no name"))
	}
	if len(t.Columns) == 0 {
		errs = append(errs, fmt.Errorf("table %q declares no columns", t.Name))
	}
	seen := map[string]bool{}
	for _, c := range t.Columns {
		switch {
		case c.Name == "":
			errs = append(errs, fmt.Errorf("table %q has a column with no name", t.Name))
		case seen[c.Name]:
			errs = append(errs, fmt.Errorf("table %q declares column %q twice", t.Name, c.Name))
		}
		seen[c.Name] = true
		if c.Raw == "" && c.Type == "" {
			errs = append(errs, fmt.Errorf("column %s.%s has neither Type nor Raw", t.Name, c.Name))
		}
		if c.Raw != "" && c.Type != "" {
			errs = append(errs, fmt.Errorf("column %s.%s sets both Type and Raw; Raw would win silently", t.Name, c.Name))
		}
		errs = append(errs, t.checkValueSource(c)...)
	}
	errs = append(errs, t.checkChecks()...)
	errs = append(errs, t.checkEngineIndexes()...)
	errs = append(errs, t.checkRefs(seen)...)
	return errors.Join(errs...)
}

// checkValueSource validates a column's identity and generated expression,
// and refuses the pairs no engine accepts: a column takes its value from one
// source, the application's default, a sequence or an expression.
func (t Table) checkValueSource(c Column) []error {
	var errs []error
	switch c.Identity {
	case IdentityNone, IdentityByDefault, IdentityAlways, IdentitySerial:
	default:
		errs = append(errs, fmt.Errorf("column %s.%s has an unknown identity kind %q", t.Name, c.Name, c.Identity))
	}
	if c.Generated.Stored && c.Generated.Expr == "" {
		errs = append(errs, fmt.Errorf("column %s.%s is a stored generated column with no expression", t.Name, c.Name))
	}
	generated := c.Generated.Expr != ""
	if generated && c.Identity != IdentityNone {
		errs = append(errs, fmt.Errorf("column %s.%s is both an identity and generated", t.Name, c.Name))
	}
	if c.Default != "" && (generated || c.Identity != IdentityNone) {
		errs = append(errs, fmt.Errorf("column %s.%s has a default and a generated value", t.Name, c.Name))
	}
	return errs
}

// checkChecks validates the table's checks: each has a name, since a tool
// matches a check by it, and an expression, and no name is used twice.
func (t Table) checkChecks() []error {
	var errs []error
	seen := map[string]bool{}
	for _, ck := range t.Checks {
		switch {
		case ck.Name == "":
			errs = append(errs, fmt.Errorf("table %q has a check with no name", t.Name))
		case seen[ck.Name]:
			errs = append(errs, fmt.Errorf("table %q declares check %q twice", t.Name, ck.Name))
		}
		seen[ck.Name] = true
		if ck.Expr == "" {
			errs = append(errs, fmt.Errorf("check %q on %q has no expression", ck.Name, t.Name))
		}
	}
	return errs
}

// checkEngineIndexes validates the engine indexes: each is matched by its
// name, so it must have one, and the name must not be another index's.
func (t Table) checkEngineIndexes() []error {
	var errs []error
	seen := map[string]bool{}
	for _, ix := range t.Indexes {
		seen[ix.Name] = ix.Name != ""
	}
	for _, ix := range t.EngineIndexes {
		switch {
		case ix.Name == "":
			errs = append(errs, fmt.Errorf("table %q has an engine index with no name", t.Name))
		case seen[ix.Name]:
			errs = append(errs, fmt.Errorf("table %q declares index %q twice", t.Name, ix.Name))
		}
		seen[ix.Name] = true
	}
	return errs
}

// checkRefs validates every place a declaration names one of its own columns.
func (t Table) checkRefs(cols map[string]bool) []error {
	var errs []error
	for _, pk := range t.PrimaryKey {
		if !cols[pk] {
			errs = append(errs, fmt.Errorf("table %q has primary key column %q that it does not declare", t.Name, pk))
		}
	}
	for _, ix := range t.Indexes {
		if len(ix.Columns) == 0 {
			errs = append(errs, fmt.Errorf("index %q on %q names no columns", ix.Name, t.Name))
		}
		for _, c := range ix.Columns {
			if !cols[c] {
				errs = append(errs, fmt.Errorf("index %q on %q names column %q that the table does not declare", ix.Name, t.Name, c))
			}
		}
		if ix.Orders != nil && len(ix.Orders) != len(ix.Columns) {
			errs = append(errs, fmt.Errorf("index %q on %q has %d columns but %d key orders", ix.Name, t.Name, len(ix.Columns), len(ix.Orders)))
		}
		for _, c := range ix.Include {
			if !cols[c] {
				errs = append(errs, fmt.Errorf("index %q on %q includes column %q that the table does not declare", ix.Name, t.Name, c))
			}
		}
		if ix.OpClasses != nil && len(ix.OpClasses) != len(ix.Columns) {
			errs = append(errs, fmt.Errorf("index %q on %q has %d columns but %d operator classes", ix.Name, t.Name, len(ix.Columns), len(ix.OpClasses)))
		}
		if ix.Method == "" && (ix.Include != nil || ix.OpClasses != nil) {
			errs = append(errs, fmt.Errorf("index %q on %q states included columns or operator classes but no method, so they would not be compared", ix.Name, t.Name))
		}
		for _, o := range ix.Orders {
			switch o.Direction {
			case "", Ascending, Descending:
			default:
				errs = append(errs, fmt.Errorf("index %q on %q has an unknown direction %q", ix.Name, t.Name, o.Direction))
			}
			switch o.Nulls {
			case "", NullsFirst, NullsLast:
			default:
				errs = append(errs, fmt.Errorf("index %q on %q has an unknown nulls order %q", ix.Name, t.Name, o.Nulls))
			}
		}
	}
	for _, fk := range t.ForeignKeys {
		if fk.RefTable == "" {
			errs = append(errs, fmt.Errorf("foreign key %q on %q names no referenced table", fk.Name, t.Name))
		}
		if len(fk.Columns) != len(fk.RefColumns) {
			errs = append(errs, fmt.Errorf("foreign key %q on %q has %d columns but %d referenced columns",
				fk.Name, t.Name, len(fk.Columns), len(fk.RefColumns)))
		}
		for _, c := range fk.Columns {
			if !cols[c] {
				errs = append(errs, fmt.Errorf("foreign key %q on %q names column %q that the table does not declare", fk.Name, t.Name, c))
			}
		}
	}
	return errs
}
