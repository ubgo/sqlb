package ddl_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/render"
)

// builder is anything a DDL constructor or method returns that can be built.
type builder interface {
	Build() (ddl.Script, error)
}

type pgCreate = *ddl.CreateTable[postgres.Dialect]
type pgCreateReady = *ddl.CreateTableReady[postgres.Dialect]
type pgAlter = *ddl.AlterTable[postgres.Dialect]
type pgAlterReady = *ddl.AlterTableReady[postgres.Dialect]
type pgDrop = *ddl.DropTable[postgres.Dialect]

var (
	joinable = ddl.NewAlterClause[postgres.Dialect](func(*render.Args) string { return "X" })
	element  = ddl.NewTableClause[postgres.Dialect](ddl.PositionElement, func(*render.Args) string { return "Y" })
	cascade  = ddl.NewDropClause[postgres.Dialect](func(*render.Args) string { return "CASCADE" })
)

func baseCreate() pgCreate { return ddl.NewCreateTable(postgres.Dialect{}, users) }
func baseReady() pgCreateReady {
	return ddl.NewCreateTable(postgres.Dialect{}, users).Column(ddl.Column(id))
}
func baseAlter() pgAlter { return ddl.NewAlterTable(postgres.Dialect{}, users) }
func baseAlterReady() pgAlterReady {
	return ddl.NewAlterTable(postgres.Dialect{}, users).Action(ddl.AddColumn(ddl.Column(phone)))
}
func baseDrop() pgDrop { return ddl.NewDropTable(postgres.Dialect{}, users) }

// ddlMethods is every method on every DDL statement type that returns a
// statement, keyed Type.Method, which TestDDLBuilders_AreAllCovered checks
// against the source. Incomplete forms have no Build, so a derivation is
// compared through the complete form it leads to.
var ddlMethods = map[string]struct {
	before func() builder // the receiver's state, built
	derive func() (receiverAfter, derived builder)
}{
	"CreateTable.IfNotExists": {
		func() builder { return baseCreate().Column(ddl.Column(id)) },
		func() (builder, builder) {
			b := baseCreate()
			d := b.IfNotExists()
			return b.Column(ddl.Column(id)), d.Column(ddl.Column(id))
		},
	},
	"CreateTable.Constraint": {
		func() builder { return baseCreate().Column(ddl.Column(id)) },
		func() (builder, builder) {
			b := baseCreate()
			d := b.Constraint(ddl.OneOf(ddl.TableConstraint{Table: stat.Table(), Name: "k"}, stat, "a"))
			return b.Column(ddl.Column(id)), d.Column(ddl.Column(id), ddl.Column(stat))
		},
	},
	"CreateTable.Clause": {
		func() builder { return baseCreate().Column(ddl.Column(id)) },
		func() (builder, builder) {
			b := baseCreate()
			d := b.Clause(element)
			return b.Column(ddl.Column(id)), d.Column(ddl.Column(id))
		},
	},
	"CreateTable.Column": {
		func() builder { return baseCreate().Column(ddl.Column(id)) },
		func() (builder, builder) {
			b := baseCreate()
			_ = b.Column(ddl.Column(email))
			return b.Column(ddl.Column(id)), b.Column(ddl.Column(id), ddl.Column(email))
		},
	},
	"CreateTable.Columns": {
		func() builder { return baseCreate().Column(ddl.Column(id)) },
		func() (builder, builder) {
			b := baseCreate()
			_ = b.Columns([]ddl.ColumnSpec{ddl.Column(email)})
			return b.Column(ddl.Column(id)), b.Columns([]ddl.ColumnSpec{ddl.Column(id), ddl.Column(email)})
		},
	},
	"CreateTable.Index": {
		func() builder { return baseCreate().Column(ddl.Column(id)) },
		func() (builder, builder) {
			b := baseCreate()
			d := b.Index(ixOn("users_id", id))
			return b.Column(ddl.Column(id)), d.Column(ddl.Column(id))
		},
	},
	"CreateTableReady.Index": {
		func() builder { return baseReady() },
		func() (builder, builder) { b := baseReady(); return b, b.Index(ixOn("users_id", id)) },
	},
	"CreateTableReady.IfNotExists": {
		func() builder { return baseReady() },
		func() (builder, builder) { b := baseReady(); return b, b.IfNotExists() },
	},
	"CreateTableReady.Column": {
		func() builder { return baseReady() },
		func() (builder, builder) { b := baseReady(); return b, b.Column(ddl.Column(email)) },
	},
	"CreateTableReady.Constraint": {
		func() builder { return baseReady().Column(ddl.Column(stat)) },
		func() (builder, builder) {
			b := baseReady().Column(ddl.Column(stat))
			return b, b.Constraint(ddl.OneOf(ddl.TableConstraint{Table: stat.Table(), Name: "k"}, stat, "a"))
		},
	},
	"CreateTableReady.Clause": {
		func() builder { return baseReady() },
		func() (builder, builder) { b := baseReady(); return b, b.Clause(element) },
	},
	"AlterTable.Action": {
		func() builder { return baseAlter().Action(ddl.AddColumn(ddl.Column(phone))) },
		func() (builder, builder) {
			b := baseAlter()
			d := b.Action(ddl.DropColumn(email))
			return b.Action(ddl.AddColumn(ddl.Column(phone))), d
		},
	},
	"AlterTable.Clause": {
		func() builder { return baseAlter().Action(ddl.AddColumn(ddl.Column(phone))) },
		func() (builder, builder) {
			b := baseAlter()
			d := b.Clause(joinable)
			return b.Action(ddl.AddColumn(ddl.Column(phone))), d
		},
	},
	"AlterTableReady.Action": {
		func() builder { return baseAlterReady() },
		func() (builder, builder) { b := baseAlterReady(); return b, b.Action(ddl.DropColumn(email)) },
	},
	"AlterTableReady.Clause": {
		func() builder { return baseAlterReady() },
		func() (builder, builder) { b := baseAlterReady(); return b, b.Clause(joinable) },
	},
	"DropTable.IfExists": {
		func() builder { return baseDrop() },
		func() (builder, builder) { b := baseDrop(); return b, b.IfExists() },
	},
	"DropTable.Clause": {
		func() builder { return baseDrop() },
		func() (builder, builder) { b := baseDrop(); return b, b.Clause(cascade) },
	},
}

func sqlOf(t *testing.T, b builder) string {
	t.Helper()
	s, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(s.SQL(), ";")
}

// TestDDLBuilders_MethodsDoNotWriteToTheirReceiver is the builder invariant
// for DDL: every method returns a derived statement and leaves its receiver
// alone, so a table definition shared by two migrations cannot be changed
// through either.
func TestDDLBuilders_MethodsDoNotWriteToTheirReceiver(t *testing.T) {
	for name, m := range ddlMethods {
		t.Run(name, func(t *testing.T) {
			want := sqlOf(t, m.before())
			after, derived := m.derive()
			if got := sqlOf(t, after); got != want {
				t.Errorf("the method wrote to its receiver:\nbefore %s\nafter  %s", want, got)
			}
			if sqlOf(t, derived) == want {
				t.Errorf("the derived statement did not change: %s", want)
			}
		})
	}
}

// ddlMethod finds a method on a DDL statement type that returns a statement.
var ddlMethod = regexp.MustCompile(`(?m)^func \(\w+ \*(CreateTable|CreateTableReady|AlterTable|AlterTableReady|DropTable)\[D\]\) ([A-Z]\w*)\([^)]*\) \*\w+\[D\]`)

// TestDDLBuilders_AreAllCovered fails when a DDL statement type gains a method
// the test above does not walk, which is how three engine builders went
// unchecked for as long as they did. It fails closed on an empty scan.
func TestDDLBuilders_AreAllCovered(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ddlMethod.FindAllStringSubmatch(string(src), -1) {
			found[m[1]+"."+m[2]] = true
		}
	}
	if len(found) == 0 {
		t.Fatal("found no DDL builder method; the matcher is broken")
	}
	var missing []string
	for k := range found {
		if _, ok := ddlMethods[k]; !ok {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("DDL builder methods with no receiver-write coverage: %v", missing)
	}
}

// TestCreateTableReady_ReadersReturnCopies pins the readers' promise: each
// gives the parts in the order they were given, and a caller writing through
// the slice it got back changes neither the statement nor what the next read
// returns. contrib/migrate's planner reads a table definition the application
// shares with its CREATE TABLE, so a write that reached the builder would
// change the table being created.
func TestCreateTableReady_ReadersReturnCopies(t *testing.T) {
	con := ddl.OneOf(ddl.TableConstraint{Table: stat.Table(), Name: "k"}, stat, "a")
	b := baseReady().Column(ddl.Column(stat)).Constraint(con).Clause(element).Index(ixOn("users_id", id))
	want := sqlOf(t, b)

	cols, cons, cls, ixs := b.ColumnSpecs(), b.Constraints(), b.TableClauses(), b.CarriedIndexes()
	if len(cols) != 2 || cols[0].ColumnName() != "id" || cols[1].ColumnName() != "status" {
		t.Fatalf("ColumnSpecs: %v", cols)
	}
	if len(cons) != 1 || len(cls) != 1 || cls[0].Position() != ddl.PositionElement {
		t.Fatalf("Constraints %d, TableClauses %v", len(cons), cls)
	}
	if len(ixs) != 1 || ixs[0].IndexName() != "users_id" {
		t.Fatalf("CarriedIndexes: %v", ixs)
	}

	cols[0], cons[0], cls[0], ixs[0] = ddl.Column(email), nil, nil, ixOn("users_email", email)

	if got := sqlOf(t, b); got != want {
		t.Errorf("writing through a reader's slice changed the statement:\nbefore %s\nafter  %s", want, got)
	}
	if got := b.ColumnSpecs()[0].ColumnName(); got != "id" {
		t.Errorf("ColumnSpecs after a write: first column %q, want id", got)
	}
	if b.Constraints()[0] == nil || b.TableClauses()[0] == nil {
		t.Error("Constraints or TableClauses after a write: the nil written to the copy reached the statement")
	}
	if got := b.CarriedIndexes()[0].IndexName(); got != "users_id" {
		t.Errorf("CarriedIndexes after a write: %q, want users_id", got)
	}
}

// TestCreateTableReady_DialectIsTheOneGiven pins that Dialect gives back the
// dialect the statement started with, for a typed dialect, for a runtime one
// holding another engine, and through every derivation, since contrib/migrate
// reads it to refuse a table written for another engine than its database.
func TestCreateTableReady_DialectIsTheOneGiven(t *testing.T) {
	if got := render.DialectName(baseReady().Column(ddl.Column(stat)).Dialect()); got != render.DialectPostgres {
		t.Errorf("typed: Dialect names %q, want postgres", got)
	}
	var d render.Dialect = sqlite.Dialect{}
	rt := ddl.NewCreateTable(d, users).Column(ddl.Column(id)).IfNotExists()
	if got := rt.Dialect(); got != d {
		t.Errorf("runtime: Dialect = %#v, want the value given", got)
	}
	var z ddl.CreateTableReady[render.Dialect]
	if z.Dialect() != nil {
		t.Errorf("zero runtime statement: Dialect = %#v, want nil", z.Dialect())
	}
}

// TestCreateTableReady_ReadersOfAZeroStatementAreEmpty pins that the readers
// of a zero statement return nothing rather than panic, so a caller can read
// a statement before deciding whether it builds.
func TestCreateTableReady_ReadersOfAZeroStatementAreEmpty(t *testing.T) {
	var z ddl.CreateTableReady[postgres.Dialect]
	if n := len(z.ColumnSpecs()) + len(z.Constraints()) + len(z.TableClauses()) + len(z.CarriedIndexes()); n != 0 {
		t.Errorf("a zero statement read %d parts", n)
	}
}
