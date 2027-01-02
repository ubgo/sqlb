package enginetest

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// The walk over the change kinds: a run refused for the rows leaves the
// catalogue, the ledger and every row as they were, whatever change it would
// have made before the refused one. Each kind has a release that makes it; the
// release is taken once alone, which shows that it makes the kind, and then
// beside an owner after it whose rows refuse its change. A kind whose change a
// row can refuse is refused itself too, after another owner's change. A kind
// without a release here, or a reason for having none, fails the walk.

// aheadPrefix is the prefix of the walk's tables: widgets and notes are the
// kinds', orders the other owner's.
const aheadPrefix = "akw"

// kindCase is a pair of releases whose second makes one kind of change.
type kindCase struct {
	kind migrate.ChangeKind
	// on are the engines that make the kind in place or by a rebuild, every
	// engine when empty; the others make no such change.
	on []string
	// why says why no run of Auto makes the kind, for a case without releases.
	why string
	// from and to are the releases.
	from, to func(e autoEngine) []migrate.Contribution
	// fill gives the tables of from rows, and spoil changes them to what the
	// kind's own change refuses; spoil is empty for a change no row refuses.
	fill  []string
	spoil func(e autoEngine) string
	// config changes the second run's Config.
	config func(cfg *migrate.Config, db *sql.DB)
	// byHand is true when files cannot hold the change: it repairs what a hand
	// made of the database, or is no change of a definition.
	byHand bool
	// clean is run before the first release.
	clean func(t *testing.T, db *sql.DB)
}

// one is a release of prefix_widgets alone.
func one(gen int, spec func(e autoEngine) releaseSpec) func(e autoEngine) []migrate.Contribution {
	return func(e autoEngine) []migrate.Contribution {
		return []migrate.Contribution{gearAt(e, aheadPrefix, gen, spec(e))}
	}
}

// fixedSpec is spec on every engine.
func fixedSpec(spec releaseSpec) func(autoEngine) releaseSpec {
	return func(autoEngine) releaseSpec { return spec }
}

// movedAt is the release gen of prefix_widgets as movedTable makes it.
func movedAt(gen int, table, def string, nameNotNull bool, edit ...func(c *migrate.Contribution)) func(e autoEngine) []migrate.Contribution {
	return func(e autoEngine) []migrate.Contribution {
		c := migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{movedTable(e, sqlb.Table{Name: aheadPrefix + table}, def, nameNotNull)}}
		for _, f := range edit {
			f(&c)
		}
		return []migrate.Contribution{c}
	}
}

// postgresOnly is a release of f on Postgres.
func postgresOnly(f func() migrate.Contribution) func(e autoEngine) []migrate.Contribution {
	return func(autoEngine) []migrate.Contribution { return []migrate.Contribution{f()} }
}

// kindCases are the walk's cases.
func kindCases() []kindCase {
	const p = aheadPrefix
	w := widgetsT(p)
	name := func(column string) sqlb.Expr[string] { return sqlb.Col[string](w, column) }
	size := func(e autoEngine) ddl.ColumnSpec { return textCol(e, p, "size", "m") }
	plain := fixedSpec(releaseSpec{})
	keyed := func(k keyKind, cols ...string) func(autoEngine) releaseSpec {
		return func(e autoEngine) releaseSpec {
			return releaseSpec{cols: []ddl.ColumnSpec{size(e)}, keys: []releaseKey{{name: p + "_key", kind: k, cols: cols}}}
		}
	}
	checked := func(text string) func(autoEngine) releaseSpec {
		return fixedSpec(releaseSpec{checks: []releaseCheck{{p + "_known", sqlb.NotEq(name("name"), text)}}})
	}
	generated := func(x sqlb.Expr[string]) func(autoEngine) releaseSpec {
		return fixedSpec(releaseSpec{gen: []releaseGenerated{{"code", x, true}}})
	}
	typed := func(gen int) func(e autoEngine) []migrate.Contribution {
		return one(gen, func(e autoEngine) releaseSpec {
			was, is := "text", "integer"
			if e.name == render.DialectMySQL {
				was, is = "VARCHAR(20)", "INT"
			}
			if gen == 1 {
				is = was
			}
			return releaseSpec{cols: []ddl.ColumnSpec{ddl.Column(sqlb.Col[*string](w, "count")).As(ddl.RawType[*string](is))}}
		})
	}
	ref := releaseRef{p + "_ref", "note_id"}
	refs := func(gen int, refs ...releaseRef) func(e autoEngine) []migrate.Contribution {
		return func(e autoEngine) []migrate.Contribution {
			return []migrate.Contribution{refsAt(e, p, gen, releaseSpec{cols: []ddl.ColumnSpec{refCol(p, "note_id")}}, refs...)}
		}
	}
	retired := func(f func(e autoEngine) []migrate.Contribution, rs ...migrate.Retirement) func(e autoEngine) []migrate.Contribution {
		return func(e autoEngine) []migrate.Contribution {
			cs := f(e)
			cs[0] = retire(cs[0], rs...)
			return cs
		}
	}
	renamed := func(f func(e autoEngine) []migrate.Contribution, rs func(e autoEngine) migrate.Rename) func(e autoEngine) []migrate.Contribution {
		return func(e autoEngine) []migrate.Contribution {
			cs := f(e)
			cs[0].Renames = []migrate.Rename{rs(e)}
			return cs
		}
	}
	drop := func(cfg *migrate.Config, _ *sql.DB) { cfg.AllowDrop = true }
	rows := []string{"INSERT INTO " + p + "_widgets (id, name) VALUES (1, 'bolt'), (2, 'nut')"}
	twice := func(autoEngine) string { return "UPDATE " + p + "_widgets SET name = 'nut'" }
	nobody := func(autoEngine) string { return "UPDATE " + p + "_widgets SET name = NULL WHERE id = 2" }
	both := []string{render.DialectPostgres, render.DialectMySQL}
	postgres := []string{render.DialectPostgres}
	commented := func(gen int, text string) func(e autoEngine) []migrate.Contribution {
		return func(e autoEngine) []migrate.Contribution {
			c := gearAt(e, p, gen, releaseSpec{})
			switch ct := c.Tables[0].(type) {
			case *ddl.CreateTableReady[pg.Dialect]:
				c.Tables[0] = ct.Clause(pg.TableComment(w, text))
			case *ddl.CreateTableReady[mysql.Dialect]:
				c.Tables[0] = ct.Clause(mysql.TableComment(text))
			}
			return []migrate.Contribution{c}
		}
	}
	set := func(e autoEngine) []migrate.Contribution {
		c := gearAt(e, p, 2, checked("gear")(e))
		switch ct := c.Tables[0].(type) {
		case *ddl.CreateTableReady[pg.Dialect]:
			c.Tables[0] = ct.Clause(pg.TableStorage(pg.IntParameter("fillfactor", 80)))
		case *ddl.CreateTableReady[sqliteddl.Dialect]:
			c.Tables[0] = ct.Clause(sqliteddl.Strict())
		case *ddl.CreateTableReady[mysql.Dialect]:
			c.Tables[0] = ct.Clause(mysql.Check(constraintOf(p, p+"_more"), sqlb.NotEq(name("name"), "gear")))
		}
		return []migrate.Contribution{c}
	}
	return []kindCase{
		{kind: migrate.ChangeCreateTable, from: one(1, plain), fill: rows, to: func(e autoEngine) []migrate.Contribution {
			c := gearAt(e, p, 2, releaseSpec{})
			c.Tables = append(c.Tables, movedTable(e, sqlb.Table{Name: p + "_notes"}, "red", false))
			return []migrate.Contribution{c}
		}},
		{kind: migrate.ChangeAddColumn, from: one(1, plain), to: one(2, func(e autoEngine) releaseSpec { return releaseSpec{cols: []ddl.ColumnSpec{size(e)}} }), fill: rows},
		{kind: migrate.ChangeAddIndex, from: one(1, func(e autoEngine) releaseSpec { return releaseSpec{cols: []ddl.ColumnSpec{size(e)}} }), to: one(2, keyed(uniqueIndex, "name")), fill: rows, spoil: twice},
		{kind: migrate.ChangeRebuildIndex, on: postgres, byHand: true, spoil: twice, config: func(cfg *migrate.Config, db *sql.DB) { cfg.Direct = db },
			// As a concurrent build that failed on a duplicate leaves it.
			fill: append(slices.Clone(rows), "UPDATE pg_index SET indisvalid = false, indisready = false WHERE indexrelid = '"+p+"_key'::regclass"),
			from: one(1, keyed(uniqueIndex, "name")), to: one(1, keyed(uniqueIndex, "name"))},
		{kind: migrate.ChangeReplaceIndex, from: one(1, keyed(plainIndex, "name")), to: one(2, keyed(uniqueIndex, "name")), fill: rows, spoil: twice},
		{kind: migrate.ChangeSetDefault, from: movedAt(1, "_widgets", "red", false), to: movedAt(2, "_widgets", "blue", false), fill: rows},
		{kind: migrate.ChangeDropDefault, from: one(1, func(e autoEngine) releaseSpec { return releaseSpec{cols: []ddl.ColumnSpec{size(e)}} }), to: one(2, func(e autoEngine) releaseSpec {
			return releaseSpec{cols: []ddl.ColumnSpec{shortText(e, ddl.Column(name("size")))}}
		}), fill: rows},
		{kind: migrate.ChangeSetNotNull, from: movedAt(1, "_widgets", "red", false), to: movedAt(2, "_widgets", "red", true), fill: rows, spoil: nobody},
		{kind: migrate.ChangeDropNotNull, from: movedAt(1, "_widgets", "red", true), to: movedAt(2, "_widgets", "red", false), fill: rows},
		{kind: migrate.ChangeAlterType, from: typed(1), to: typed(2), fill: rows, config: func(cfg *migrate.Config, _ *sql.DB) { cfg.AllowTypeChange = true },
			spoil: func(e autoEngine) string {
				return "UPDATE " + p + "_widgets SET " + e.d.QuoteIdent("count") + " = 'many'"
			}},
		{kind: migrate.ChangeAddForeignKey, from: refs(1), to: refs(2, ref), fill: rows, spoil: func(autoEngine) string { return "UPDATE " + p + "_widgets SET note_id = 9" }},
		{kind: migrate.ChangeAddCheck, from: one(1, plain), to: one(2, checked("gear")), fill: rows, spoil: func(autoEngine) string { return "UPDATE " + p + "_widgets SET name = 'gear'" }},
		{kind: migrate.ChangeReplaceCheck, from: one(1, checked("gear")), to: one(2, checked("cog")), fill: rows, spoil: func(autoEngine) string { return "UPDATE " + p + "_widgets SET name = 'cog'" }},
		{kind: migrate.ChangeValidateConstraint, on: postgres, byHand: true, from: one(1, plain), to: one(2, checked("gear")),
			fill: append(slices.Clone(rows), "ALTER TABLE "+p+"_widgets ADD CONSTRAINT "+p+"_known CHECK (name <> 'gear') NOT VALID"),
			spoil: func(autoEngine) string {
				return "ALTER TABLE " + p + "_widgets DROP CONSTRAINT " + p + "_known; UPDATE " + p + "_widgets SET name = 'gear'; ALTER TABLE " + p + "_widgets ADD CONSTRAINT " + p + "_known CHECK (name <> 'gear') NOT VALID"
			}},
		{kind: migrate.ChangeRenameTable, from: movedAt(1, "_widgets", "red", false), fill: rows, to: movedAt(2, "_notes", "red", false, func(c *migrate.Contribution) {
			c.Renames = []migrate.Rename{migrate.RenameTable(sqlb.Table{Name: p + "_notes"}, p+"_widgets")}
		})},
		{kind: migrate.ChangeRenameColumn, from: one(1, plain), fill: rows, to: renamed(one(2, fixedSpec(releaseSpec{named: "title"})), func(autoEngine) migrate.Rename { return migrate.RenameColumn(name("title"), "name") })},
		{kind: migrate.ChangeRenameIndex, from: one(1, keyed(plainIndex, "name")), fill: rows,
			to: renamed(one(2, func(e autoEngine) releaseSpec {
				s := keyed(plainIndex, "name")(e)
				s.keys[0].name = p + "_by_name"
				return s
			}), func(e autoEngine) migrate.Rename {
				return migrate.RenameIndex(releaseIndex(e, p, releaseKey{name: p + "_by_name", kind: plainIndex, cols: []string{"name"}}).(migrate.NamedIndex), p+"_key")
			})},
		{kind: migrate.ChangeRenameConstraint, from: one(1, checked("gear")), fill: rows,
			to: renamed(one(2, fixedSpec(releaseSpec{checks: []releaseCheck{{p + "_sane", sqlb.NotEq(name("name"), "gear")}}})),
				func(autoEngine) migrate.Rename {
					return migrate.RenameConstraint(constraintOf(p, p+"_sane"), p+"_known")
				})},
		{kind: migrate.ChangeDropTable, from: refs(1), to: retired(one(2, fixedSpec(releaseSpec{cols: []ddl.ColumnSpec{refCol(p, "note_id")}})), migrate.RetireTable(sqlb.Table{Name: p + "_notes"})), fill: rows, config: drop},
		{kind: migrate.ChangeDropColumn, from: one(1, func(e autoEngine) releaseSpec { return releaseSpec{cols: []ddl.ColumnSpec{size(e)}} }), to: retired(one(2, plain), migrate.RetireColumn(w, "size")), fill: rows, config: drop},
		{kind: migrate.ChangeDropIndex, from: one(1, keyed(plainIndex, "name")), to: retired(one(2, func(e autoEngine) releaseSpec { return releaseSpec{cols: []ddl.ColumnSpec{size(e)}} }), migrate.RetireIndex(w, p+"_key")), fill: rows, config: drop},
		{kind: migrate.ChangeDropConstraint, from: one(1, checked("gear")), to: retired(one(2, plain), migrate.RetireConstraint(constraintOf(p, p+"_known"))), fill: rows, config: drop},
		{kind: migrate.ChangeComment, on: both, from: commented(1, "things"), to: commented(2, "things for sale"), fill: rows},
		{kind: migrate.ChangeCreateExtension, on: postgres, byHand: true, from: one(1, plain), to: one(1, plain), fill: rows, config: func(cfg *migrate.Config, _ *sql.DB) { cfg.Extensions = []migrate.Extension{{Name: "tablefunc"}} },
			clean: func(t *testing.T, db *sql.DB) { dropExtensions(t, db, "tablefunc") }},
		{kind: migrate.ChangeCreateEnum, on: postgres, from: one(1, plain), fill: rows,
			to:    postgresOnly(func() migrate.Contribution { return withEnum(2, "new", "paid") }),
			clean: func(t *testing.T, db *sql.DB) { dropEnumsAfter(t, db, p, "") }},
		{kind: migrate.ChangeAddEnumValue, on: postgres, fill: rows,
			from:  postgresOnly(func() migrate.Contribution { return withEnum(1, "new", "paid") }),
			to:    postgresOnly(func() migrate.Contribution { return withEnum(2, "new", "paid", "void") }),
			clean: func(t *testing.T, db *sql.DB) { dropEnumsAfter(t, db, p, "") }},
		{kind: migrate.ChangeDropExtension, why: "only Prune drops an extension"},
		{kind: migrate.ChangeMoveTable, from: func(e autoEngine) []migrate.Contribution { return []migrate.Contribution{pluginOwner(e, p)} },
			to: func(e autoEngine) []migrate.Contribution {
				return []migrate.Contribution{coreOwner(e, p, 1, true, false)}
			}, fill: rows},
		{kind: migrate.ChangeAlterCollation, config: func(cfg *migrate.Config, _ *sql.DB) { cfg.AllowTypeChange = true },
			from: func(e autoEngine) []migrate.Contribution {
				return []migrate.Contribution{collWidgets(e, p, 1, map[string]string{render.DialectMySQL: "utf8mb4_bin"}[e.name])}
			},
			to: func(e autoEngine) []migrate.Contribution {
				return []migrate.Contribution{collWidgets(e, p, 2, map[string]string{render.DialectMySQL: "utf8mb4_0900_ai_ci", render.DialectPostgres: "C", render.DialectSQLite: "NOCASE"}[e.name])}
			},
			fill: []string{"INSERT INTO " + p + "_widgets (id, tenant, name) VALUES (1, 1, 'bolt'), (2, 1, 'nut')"},
			spoil: func(e autoEngine) string {
				if e.name == render.DialectPostgres {
					return "" // every collation used here tells all texts apart
				}
				return "UPDATE " + p + "_widgets SET name = 'BOLT' WHERE id = 2"
			}},
		{kind: migrate.ChangeAlterGenerated, from: one(1, generated(sqlb.Upper(name("name")))), to: one(2, generated(sqlb.Lower(name("name")))), fill: rows},
		{kind: migrate.ChangeAlterSetting, from: func(e autoEngine) []migrate.Contribution {
			c := gearAt(e, p, 1, checked("gear")(e))
			if ct, ok := c.Tables[0].(*ddl.CreateTableReady[mysql.Dialect]); ok {
				c.Tables[0] = ct.Clause(mysql.Check(constraintOf(p, p+"_more"), sqlb.NotEq(name("name"), "gear")).NotEnforced())
			}
			return []migrate.Contribution{c}
		}, to: set, fill: rows},
	}
}

// withEnum is prefix_widgets beside an enum of labels no column has.
func withEnum(gen int, first widgetState, rest ...widgetState) migrate.Contribution {
	c := gearAt(autoEngines()[render.DialectPostgres], aheadPrefix, gen, releaseSpec{})
	c.Enums = []migrate.Enum{pg.CreateEnum(enumType(aheadPrefix, ""), first, rest...)}
	return c
}

// besideAt is the other owner at gen: prefix_orders, its name NOT NULL when
// known, with a note when noted.
func besideAt(e autoEngine, gen int, known, noted bool, after ...string) migrate.Contribution {
	o := ordersT(aheadPrefix)
	var extra []ddl.ColumnSpec
	if noted {
		extra = append(extra, noteColumn(o))
	}
	return migrate.Contribution{Owner: "acme/beside", Generation: gen, After: after, Tables: []migrate.Table{movedTable(e, o, "red", known, extra...)}}
}

// everythingOf is what db holds of prefix: each table as the catalogue reads
// it and its rows, the types, the extensions and the ledger.
func everythingOf(t *testing.T, e autoEngine, db *sql.DB, prefix string) string {
	t.Helper()
	var out []string
	for _, table := range []string{"_widgets", "_notes", "_orders", "_ledger"} {
		if !tableExists(t, e, db, prefix+table) {
			out = append(out, "no "+prefix+table)
			continue
		}
		out = append(out, tableText(t, e, db, prefix+table), rowsText(t, db, "SELECT * FROM "+prefix+table))
	}
	if e.name == render.DialectPostgres {
		out = append(out, rowsText(t, db, "SELECT t.typname, l.enumlabel, l.enumsortorder FROM pg_type t JOIN pg_enum l ON l.enumtypid = t.oid WHERE t.typname = '"+prefix+"_state' ORDER BY 3"),
			rowsText(t, db, "SELECT extname FROM pg_extension WHERE extname = 'tablefunc'"),
			// The file of each table: nothing was rewritten and put back.
			rowsText(t, db, "SELECT relname, relfilenode, reloptions FROM pg_class WHERE relname LIKE '"+prefix+"\\_%' AND relnamespace = current_schema()::regnamespace ORDER BY 1"))
	}
	return strings.Join(out, "\n")
}

// rowsText is every row q reads, a line each, sorted.
func rowsText(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		values, to := make([]sql.NullString, len(columns)), make([]any, len(columns))
		for i := range values {
			to[i] = &values[i]
		}
		if err := rows.Scan(to...); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, fmt.Sprint(values))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// linesChanged is every line of was that is lacks, and of is that was lacks.
func linesChanged(was, is string) string {
	a, b := strings.Split(was, "\n"), strings.Split(is, "\n")
	var out []string
	for _, l := range a {
		if !slices.Contains(b, l) {
			out = append(out, "- "+l)
		}
	}
	for _, l := range b {
		if !slices.Contains(a, l) {
			out = append(out, "+ "+l)
		}
	}
	return strings.Join(out, "\n")
}

// everyKind is every ChangeKind, by walking up from the first until one has no
// name of its own, so a new one is in it unlisted.
func everyKind() []migrate.ChangeKind {
	var out []migrate.ChangeKind
	for k := migrate.ChangeCreateTable; k.String() != migrate.ChangeKind(255).String(); k++ {
		out = append(out, k)
	}
	return out
}

// TestRefused_EveryKind takes every case of the walk.
func TestRefused_EveryKind(t *testing.T) {
	cases := kindCases()
	for _, k := range everyKind() {
		if n := len(slices.DeleteFunc(slices.Clone(cases), func(c kindCase) bool { return c.kind != k })); n != 1 {
			t.Errorf("%s has %d cases, want one: a run refused after such a change leaves the database as it was, shown by a case or said not to be", k, n)
		}
	}
	for _, c := range cases {
		if c.why != "" {
			continue
		}
		t.Run(strings.ReplaceAll(c.kind.String(), " ", "_"), func(t *testing.T) {
			eachAutoEngine(t, aheadPrefix, func(t *testing.T, e autoEngine, _ *sql.DB) {
				if len(c.on) > 0 && !slices.Contains(c.on, e.name) {
					t.Skip("the engine makes no such change")
				}
				t.Run("makes it", func(t *testing.T) { c.makes(t, e) })
				t.Run("before a refused one", func(t *testing.T) {
					c.refused(t, e, "", func(gen int, c migrate.Contribution) []migrate.Contribution {
						return []migrate.Contribution{c, besideAt(e, gen, gen == 2, false, c.Owner)}
					}, migrate.ErrColumnHoldsNull)
				})
				if c.spoil == nil || c.spoil(e) == "" {
					return
				}
				t.Run("refused itself", func(t *testing.T) {
					c.refused(t, e, c.spoil(e), func(gen int, c migrate.Contribution) []migrate.Contribution {
						c.After = append(c.After, "acme/beside")
						return []migrate.Contribution{besideAt(e, gen, false, gen == 2), c}
					}, migrate.ErrColumnHoldsNull, migrate.ErrDuplicateKeys, migrate.ErrOrphanRows, migrate.ErrCheckViolated, migrate.ErrValueDoesNotConvert)
				})
			})
		})
	}
}

// start is a database of from, filled.
func (c kindCase) start(t *testing.T, e autoEngine, from []migrate.Contribution) (*sql.DB, migrate.Config) {
	t.Helper()
	db := freshAutoDB(t, e, aheadPrefix)
	if c.clean != nil {
		c.clean(t, db)
	}
	if _, err := migrate.Auto(t.Context(), db, autoConfig(e, aheadPrefix), from...); err != nil {
		t.Fatal(err)
	}
	for _, q := range c.fill {
		mustExec(t, db, q)
	}
	cfg := autoConfig(e, aheadPrefix)
	if c.config != nil {
		c.config(&cfg, db)
	}
	return db, cfg
}

// makes requires the second release to make a change of the kind.
func (c kindCase) makes(t *testing.T, e autoEngine) {
	db, cfg := c.start(t, e, c.from(e))
	res, err := migrate.Auto(t.Context(), db, cfg, c.to(e)...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Applied, func(a migrate.Change) bool { return a.Kind == c.kind }) {
		t.Errorf("the release makes no %s:\n%s", c.kind, res.Applied.Text())
	}
}

// refused requires the second release, beside another owner's as with has it,
// to be refused with one of wants by Auto and by Up, and the database to be as
// it was.
func (c kindCase) refused(t *testing.T, e autoEngine, spoil string, with func(gen int, c migrate.Contribution) []migrate.Contribution, wants ...error) {
	first, second := with(1, c.from(e)[0]), with(2, c.to(e)[0])
	fill := "INSERT INTO " + aheadPrefix + "_orders (id, name) VALUES (1, NULL), (2, 'crate')"
	requireRefused := func(t *testing.T, applied int, err error, db *sql.DB, was string) {
		t.Helper()
		if !slices.ContainsFunc(wants, func(w error) bool { return errors.Is(err, w) }) {
			t.Fatalf("want one of %v, got %v; %d applied", wants, err, applied)
		}
		if applied != 0 {
			t.Errorf("the refused run reports %d as applied", applied)
		}
		if !strings.Contains(err.Error(), "nothing it would do from here on is made") {
			t.Errorf("the refusal does not say that nothing was made: %v", err)
		}
		if is := everythingOf(t, e, db, aheadPrefix); is != was {
			t.Errorf("the refused run changed the database:\n%s", linesChanged(was, is))
		}
	}
	t.Run("Auto", func(t *testing.T) {
		db, cfg := c.start(t, e, first)
		for _, q := range []string{fill, spoil} {
			if q != "" {
				mustExec(t, db, q)
			}
		}
		was := everythingOf(t, e, db, aheadPrefix)
		res, err := migrate.Auto(t.Context(), db, cfg, second...)
		requireRefused(t, len(res.Applied), err, db, was)
	})
	if c.byHand {
		return
	}
	t.Run("Up", func(t *testing.T) {
		db := freshAutoDB(t, e, aheadPrefix)
		if c.clean != nil {
			c.clean(t, db)
		}
		cfg := autoConfig(e, aheadPrefix)
		if c.config != nil {
			c.config(&cfg, db)
		}
		dir := migrate.Directory{Engine: migrate.Engine(e.name)}
		dir.Files = []migrate.File{diffRelease(t, cfg, dir, 0, first)}
		if _, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, first...); err != nil {
			t.Fatal(err)
		}
		for _, q := range append(slices.Clone(c.fill), fill, spoil) {
			if q != "" {
				mustExec(t, db, q)
			}
		}
		was := everythingOf(t, e, db, aheadPrefix)
		dir.Files = append(slices.Clone(dir.Files), diffRelease(t, cfg, dir, 1, second))
		res, err := migrate.Up(t.Context(), db, cfg, dir, migrate.UpOptions{}, second...)
		requireRefused(t, len(res.Applied), err, db, was)
	})
}
