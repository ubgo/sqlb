package migrate

import (
	"slices"
	"strings"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/catalog"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/expr"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A SQLite rebuild makes the table from its declaration, and a live table may
// rightly hold more than the rebuilding owner declares: what an owner retired
// and the run has not dropped, a column another owner is about to rename, a
// check another owner's extension declares. Each of those is accounted for,
// so losing it would be wrong and refusing the rebuild for it would stop
// every start: a rebuild carries it as the live table has it, by name
// (carriedNames, carryLive). What no owner says anything about is not
// carried, and the rebuild is refused naming it (undeclaredInRebuild).
//
// Carrying never drops, so a run without Config.AllowDrop keeps every retired
// object through the rebuild, a check still refusing the rows it refused; the
// drop phase, planned after it, drops them one at a time, each rebuild
// carrying the ones still to come. And it changes one thing in what it
// carries: the owner's own retired column that would refuse an insert leaving
// it out becomes nullable (plan_retired.go). A
// check another owner declares with a new predicate is carried with the old
// one, for that owner's own change to replace.
//
// What cannot be restated exactly from the catalogue is not carried, and is
// refused as an undeclared object is: a column of the primary key, one with
// no declared type or with a collation of the application's own, and every
// foreign key and UNIQUE constraint, since the catalogue does not say whether
// a key is deferrable or what a conflict does.

// carriedNames are the columns and checks of a live SQLite table a rebuild
// carries when the declaration it writes lacks them.
type carriedNames struct {
	columns, checks []string
	// relaxed are the carried columns made nullable when they refuse an
	// insert that leaves them out (needsRelaxing).
	relaxed []string
}

// relaxing is n with every column it carries relaxed: what the owner whose
// change rebuilds the table retired. Another owner's columns are carried as
// they are, for that owner's own change to relax, so a folded directory
// reads each owner's columns from its own changes (fold.go's relaxKept).
func (n carriedNames) relaxing() carriedNames {
	n.relaxed = n.columns
	return n
}

// and is n with more's names after its own.
func (n carriedNames) and(more carriedNames) carriedNames {
	return carriedNames{columns: slices.Concat(n.columns, more.columns), checks: slices.Concat(n.checks, more.checks), relaxed: slices.Concat(n.relaxed, more.relaxed)}
}

// retiredNames are the columns and constraints owner o retired on the table
// with catalogue key key.
func (o owned) retiredNames(key string) carriedNames {
	var n carriedNames
	for _, r := range o.c.Retired {
		if catalog.Key(r.table.Schema, r.table.Name) != key {
			continue
		}
		switch r.kind {
		case kindColumn:
			n.columns = append(n.columns, r.name)
		case kindConstraint:
			n.checks = append(n.checks, r.name)
		}
	}
	return n
}

// carryLive adds to the rebuild of a SQLite table, declared by ct and
// described by desc, every column and check of the live table lt that names
// lists and the declaration lacks, as lt has it, but for a relaxed column
// that refuses an insert leaving it out, which becomes nullable. A check that names a carried
// column is carried with it, listed or not: it stands or goes with its
// column. One that cannot be restated is left out, for the caller to refuse
// as lost.
func carryLive(ct *ddl.CreateTableReady[sqliteddl.Dialect], desc schema.Table, lt catalog.Table, names carriedNames) (*ddl.CreateTableReady[sqliteddl.Dialect], schema.Table) {
	table := ct.Table()
	desc.Columns, desc.Checks = slices.Clone(desc.Columns), slices.Clone(desc.Checks)
	var carried []string
	for _, lc := range lt.Columns {
		if !slices.Contains(names.columns, lc.Name) || slices.ContainsFunc(desc.Columns, func(c schema.Column) bool { return c.Name == lc.Name }) {
			continue
		}
		if sqliteCarryRefusal(lc, lt) != "" {
			continue
		}
		if slices.Contains(names.relaxed, lc.Name) && needsRelaxing(lc) {
			lc.Nullable = true
		}
		sc := schema.Column{Name: lc.Name, Raw: lc.Type, Nullable: lc.Nullable}
		spec := ddl.Column(sqlb.Col[any](table, lc.Name)).As(ddl.RawType[any](lc.Type))
		if lc.Nullable {
			spec = spec.Nullable()
		} else {
			spec = spec.NotNull()
		}
		if lc.Default != nil {
			sc.Default = *lc.Default
			spec = spec.DefaultExpr(verbatim[any](sc.Default))
		}
		ct = ct.Column(spec)
		if catalog.HasStatedCollation(lc, lt) {
			sc.Collation = lc.Collation
			ct = ct.Clause(sqliteddl.ColumnCollate(sqlb.Col[string](table, lc.Name), sqliteCollation(lc.Collation)))
		}
		desc.Columns = append(desc.Columns, sc)
		carried = append(carried, lc.Name)
	}
	for _, lc := range lt.Checks {
		if lc.Name == "" || slices.ContainsFunc(desc.Checks, func(c schema.Check) bool { return c.Name == lc.Name }) {
			continue
		}
		listed := slices.Contains(names.checks, lc.Name) || slices.ContainsFunc(carried, func(c string) bool { return checkNames(lc.Expr, c) })
		if !listed || !quotedNamesIn(lc.Expr, desc.Columns) {
			continue
		}
		text := lc.Expr
		ct = ct.Constraint(ddl.Check(ddl.TableConstraint{Table: table, Name: lc.Name}, expr.PredicateOf(func(*render.Args) string { return text })))
		desc.Checks = append(desc.Checks, lc)
	}
	return ct, desc
}

// sqliteCarryRefusal is why a SQLite rebuild cannot carry the column lc of lt
// as the catalogue reads it, empty when it can.
func sqliteCarryRefusal(lc catalog.Column, lt catalog.Table) string {
	switch {
	case lc.Type == "":
		return "it has no declared type"
	case slices.Contains(lt.PrimaryKey, lc.Name):
		return "it is part of the primary key"
	case catalog.HasStatedCollation(lc, lt) && sqliteCollation(lc.Collation) == 0:
		return "its collation " + lc.Collation + " is not one of BINARY, NOCASE and RTRIM"
	case lc.Generated != (schema.Generated{}):
		return "it is generated"
	}
	return ""
}

// verbatim is an expression written exactly as SQLite's catalogue gave it.
func verbatim[T any](text string) expr.Expr[T] {
	return expr.New[T](func(*render.Args) string { return text })
}

// sqliteCollation is the built-in SQLite collation named name, zero for
// another.
func sqliteCollation(name string) sqliteddl.Collation {
	switch strings.ToUpper(name) {
	case "BINARY":
		return sqliteddl.Binary
	case "NOCASE":
		return sqliteddl.NoCase
	case "RTRIM":
		return sqliteddl.RTrim
	}
	return 0
}

// afterDrop is the live table lt once target t, a column, an index or a
// check, was dropped from it: what the next drop of the table is planned
// from. A column takes the keys, indexes and checks that name it with it.
func afterDrop(t dropTarget, lt catalog.Table) catalog.Table {
	on := func(columns []string) bool { return t.kind == ChangeDropColumn && slices.Contains(columns, t.name) }
	named := func(kind ChangeKind, name string) bool { return t.kind == kind && name == t.name }
	lt.Columns = slices.DeleteFunc(slices.Clone(lt.Columns), func(c catalog.Column) bool { return named(ChangeDropColumn, c.Name) })
	lt.Checks = slices.DeleteFunc(slices.Clone(lt.Checks), func(c schema.Check) bool {
		return named(ChangeDropConstraint, c.Name) || t.kind == ChangeDropColumn && checkNames(c.Expr, t.name)
	})
	lt.ForeignKeys = slices.DeleteFunc(slices.Clone(lt.ForeignKeys), func(fk schema.ForeignKey) bool { return on(fk.Columns) })
	lt.Indexes = slices.DeleteFunc(slices.Clone(lt.Indexes), func(ix schema.Index) bool { return named(ChangeDropIndex, ix.Name) || on(ix.Columns) })
	lt.EngineIndexes = slices.DeleteFunc(slices.Clone(lt.EngineIndexes), func(ix schema.EngineIndexRef) bool { return named(ChangeDropIndex, ix.Name) })
	return lt
}

// checkNames reports whether the text of a check, as SQLite keeps it, names
// the column named column, quoted in any of SQLite's ways or bare. A string
// holding the name, and a longer name holding it, do not.
func checkNames(text, column string) bool {
	return slices.ContainsFunc(sqliteNames(text), func(n sqliteName) bool { return strings.EqualFold(n.text, column) })
}

// quotedNamesIn reports whether every double-quoted name in the text of a
// check is one of columns. SQLite reads a double-quoted name no column of the
// table has as a string, silently, so a check carried without its column
// would compare a constant and hold for every row, or for none.
func quotedNamesIn(text string, columns []schema.Column) bool {
	for _, n := range sqliteNames(text) {
		if n.doubleQuoted && !slices.ContainsFunc(columns, func(c schema.Column) bool { return strings.EqualFold(c.Name, n.text) }) {
			return false
		}
	}
	return true
}

// renameInCheck is the text of a check with every place that names the column
// from holding to, a quoted name, instead.
func renameInCheck(text, from, to string) string {
	var b strings.Builder
	done := 0
	for _, n := range sqliteNames(text) {
		if strings.EqualFold(n.text, from) {
			b.WriteString(text[done:n.start])
			b.WriteString(to)
			done = n.end
		}
	}
	return b.String() + text[done:]
}

// sqliteName is one name, or bare word, in a SQLite expression, and where in
// it.
type sqliteName struct {
	text         string
	doubleQuoted bool
	start, end   int
}

// sqliteNames is every quoted name and bare word of a SQLite expression that
// may be a column's, in order: strings, comments, a function's name and the
// letter of a blob literal are skipped, a keyword is not.
func sqliteNames(s string) []sqliteName {
	var out []sqliteName
	word := func(c byte) bool {
		return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			start := i
			var b strings.Builder
			for i++; i < len(s); i++ {
				if s[i] == c {
					if i+1 >= len(s) || s[i+1] != c {
						break
					}
					i++
				}
				b.WriteByte(s[i])
			}
			i++
			if c != '\'' {
				out = append(out, sqliteName{text: b.String(), doubleQuoted: c == '"', start: start, end: min(i, len(s))})
			}
		case c == '[':
			end := strings.IndexByte(s[i:], ']')
			if end < 0 {
				return out
			}
			out = append(out, sqliteName{text: s[i+1 : i+end], start: i, end: i + end + 1})
			i += end + 1
		case strings.HasPrefix(s[i:], "--"):
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				return out
			}
			i += end + 1
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return out
			}
			i += end + 4
		case word(c):
			start := i
			for i < len(s) && word(s[i]) {
				i++
			}
			if after := strings.TrimLeft(s[i:], " \t\r\n"); !strings.HasPrefix(after, "(") && !strings.HasPrefix(s[i:], "'") {
				out = append(out, sqliteName{text: s[start:i], start: start, end: i})
			}
		default:
			i++
		}
	}
	return out
}
