package migrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/dialect/mysql"
	"github.com/ubgo/sqlb/dialect/postgres"
	"github.com/ubgo/sqlb/dialect/sqlite"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	"github.com/ubgo/sqlb/schema"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// Validation, judged without a database: a valid set passes, every rule
// refuses its own case naming the owner and the object, and every rule in the
// list has such a case, so a rule added without one fails here.

// definedTable is a Table whose description, statements and dialect are
// given, so a case can state exactly the definition it refuses.
type definedTable struct {
	t      schema.Table
	d      render.Dialect
	script ddl.Script
}

func (d definedTable) Build() (ddl.Script, error)      { return d.script, nil }
func (d definedTable) Describe() (schema.Table, error) { return d.t, nil }
func (d definedTable) Dialect() render.Dialect         { return d.d }

// The tables of the valid set.
var (
	widgetsT = sqlb.Table{Name: "widgets"}
	ordersT  = sqlb.Table{Name: "orders"}
)

// widgetsDef is acme/widgets' table: a key, a name and an index on it.
func widgetsDef() definedTable {
	return definedTable{d: postgres.Dialect{}, t: schema.Table{
		Name:       "widgets",
		Columns:    []schema.Column{{Name: "id", Type: schema.TypeBigInt}, {Name: "title", Type: schema.TypeText}},
		PrimaryKey: []string{"id"},
		Indexes:    []schema.Index{{Name: "widgets_by_title", Columns: []string{"title"}}},
	}}
}

// ordersDef is acme/orders' table, referencing widgets, with a unique
// constraint and a check.
func ordersDef() definedTable {
	return definedTable{d: postgres.Dialect{}, t: schema.Table{
		Name:        "orders",
		Columns:     []schema.Column{{Name: "id", Type: schema.TypeBigInt}, {Name: "widget_id", Type: schema.TypeBigInt}},
		PrimaryKey:  []string{"id"},
		Indexes:     []schema.Index{{Name: "orders_widget_key", Columns: []string{"widget_id"}, Unique: true}},
		ForeignKeys: []schema.ForeignKey{{Name: "orders_widget_fk", Columns: []string{"widget_id"}, RefTable: "widgets", RefColumns: []string{"id"}}},
		Checks:      []schema.Check{{Name: "orders_id_ok", Expr: `"id" > 0`}},
	}}
}

// validSet is two owners every rule accepts, using every field validation
// reads: engines, a migration, a hint of every kind, a move, a statement of every
// kind and script, each covering the engines its owner runs on, and an
// extension of the first owner's table by the second, with an index that
// names a column of the table besides its own and a column it retired.
func validSet() []Contribution {
	return []Contribution{
		{
			Owner: "acme/widgets", Generation: 2, Tables: []Table{widgetsDef()},
			Engines: []Engine{EnginePostgres, EngineSQLite},
			Renames: []Rename{
				RenameTable(widgetsT, "gadgets"),
				RenameColumn(sqlb.Col[string](widgetsT, "title"), "name"),
			},
			Retired: []Retirement{RetireTable(sqlb.Table{Name: "widget_tags"}), RetireColumn(widgetsT, "legacy")},
			Moves:   []Move{MovedFrom(widgetsT, "acme/legacy")},
			Statements: []Statement{
				Once("backfill_titles", backfillTitles()),
				OnChange("widgets_view", Postgres(sqlText("CREATE OR REPLACE VIEW PG")), SQLite(sqlText("CREATE VIEW LITE"))),
				Step("index_titles", 1, noStep),
			},
		},
		{
			Owner: "acme/orders", Generation: 1, Tables: []Table{ordersDef()},
			Extend:     []TableExtension{orderCountExtension()},
			Migrations: []Migration{{Name: "0001_seed"}, {Owner: "acme/orders", Name: "0002_backfill"}},
			Renames:    []Rename{RenameConstraint(ddl.TableConstraint{Table: ordersT, Name: "orders_id_ok"}, "orders_id_check")},
			Retired:    []Retirement{RetireIndex(ordersT, "orders_by_day"), RetireConstraint(ddl.TableConstraint{Table: ordersT, Name: "orders_old_ck"}), RetireColumn(widgetsT, "orders_legacy")},
			Statements: []Statement{
				Once("seed_orders", Raw(EnginePostgres, "INSERT PG"), Raw(EngineSQLite, "INSERT LITE"), Raw(EngineMySQL, "INSERT MY")).Idempotent(),
				Once("backfill_orders", backfillTitles()),
				OnChange("orders_view", Portable(sqlText("CREATE VIEW EVERY"))),
			},
		},
	}
}

// orderCountExtension is acme/orders' column on acme/widgets' table, with an
// index on it and the table's own title column.
func orderCountExtension() TableExtension {
	count := sqlb.Col[int64](widgetsT, "order_count")
	return TableExtension{
		Table:   widgetsT,
		Columns: []ddl.ColumnSpec{ddl.Column(count).Default(0)},
		Indexes: []ExtensionIndex{pg.CreateIndex(pg.Index{Name: "widgets_by_order_count"}, widgetsT).OnColumns(count, sqlb.Col[string](widgetsT, "title"))},
	}
}

// withExtension replaces acme/orders' extension by the one f makes from it.
func withExtension(f func(x *TableExtension)) func([]Contribution) []Contribution {
	return set(1, func(c *Contribution) { f(&c.Extend[0]) })
}

// pgRun is a Postgres run.
var pgRun = Config{Dialect: postgres.Dialect{}}

// TestValidateContributions_UpperCaseWhereEveryEngineKeepsIt is the case
// rule's other half: an owner whose Engines lists postgres alone may declare
// upper-case names, in its schema, table, columns, indexes, keys and checks,
// because Postgres keeps a quoted name's case and this module quotes every
// name; the same names in an owner that may also run on SQLite or MySQL, or
// on any engine (no Engines), are refused, since those engines match names
// regardless of case.
func TestValidateContributions_UpperCaseWhereEveryEngineKeepsIt(t *testing.T) {
	upper := func(engines ...Engine) []Contribution {
		cs := validSet()
		cs[1].Engines = engines
		d := cs[1].Tables[0].(definedTable)
		d.t.Schema = "Shop"
		d.t.Columns = append(d.t.Columns, schema.Column{Name: "Note", Type: schema.TypeText})
		d.t.Indexes[0].Name = "Orders_Widget_Key"
		d.t.ForeignKeys[0].Name = "Orders_Widget_FK"
		d.t.Checks[0].Name = "Orders_ID_OK"
		cs[1].Tables[0] = d
		cs[1].Renames, cs[1].Retired, cs[1].Extend = nil, nil, nil
		return cs
	}
	if _, err := validateContributions(pgRun, upper(EnginePostgres)); err != nil {
		t.Fatalf("upper case in a Postgres-only owner was refused: %v", err)
	}
	if _, err := validateContributions(pgRun, upper(EnginePostgres, EnginePostgres)); err != nil {
		t.Fatalf("upper case in an owner listing postgres twice was refused: %v", err)
	}
	for _, engines := range [][]Engine{nil, {EnginePostgres, EngineSQLite}, {EnginePostgres, EngineMySQL}} {
		_, err := validateContributions(pgRun, upper(engines...))
		if err == nil || !strings.Contains(err.Error(), `must be lower case`) || !strings.Contains(err.Error(), `"Shop"`) || !strings.Contains(err.Error(), `"Orders_ID_OK"`) {
			t.Errorf("upper case with Engines %v: %v, want every upper-case name refused", engines, err)
		}
	}
}

func TestValidateContributions_AcceptsAValidSet(t *testing.T) {
	if _, err := validateContributions(pgRun, validSet()); err != nil {
		t.Fatalf("a valid set was refused: %v", err)
	}
	if _, err := validateContributions(pgRun, nil); err != nil {
		t.Fatalf("no contributions were refused: %v", err)
	}
	required := validSet()
	required[1].Requires = []string{"pg_trgm", "citext"}
	declared := Config{Dialect: postgres.Dialect{}, Extensions: []Extension{{Name: "citext"}, {Name: "pg_trgm", Schema: "extensions", AtLeast: "1.6"}}}
	if _, err := validateContributions(declared, required); err != nil {
		t.Fatalf("extensions the application declares were refused: %v", err)
	}
}

// refusalCase is one definition validation must refuse: the rule that refuses
// it, and the owner and object the refusal must name.
type refusalCase struct {
	name   string
	rule   string
	cfg    Config
	change func(cs []Contribution) []Contribution
	owner  string
	object string
}

// set applies f to the valid set's contribution i.
func set(i int, f func(c *Contribution)) func([]Contribution) []Contribution {
	return func(cs []Contribution) []Contribution {
		f(&cs[i])
		return cs
	}
}

// withTable replaces contribution i's first table by the one f makes from it.
func withTable(i int, f func(d definedTable) Table) func([]Contribution) []Contribution {
	return set(i, func(c *Contribution) { c.Tables[0] = f(c.Tables[0].(definedTable)) })
}

// longName is a name of n bytes.
func longName(n int) string { return strings.Repeat("w", n) }

// refusalCases is one case or more per rule.
func refusalCases() []refusalCase {
	concurrentIndex := pg.CreateIndex(pg.Index{Name: "widgets_by_title"}, widgetsT).OnColumns(sqlb.Col[string](widgetsT, "title")).IfNotExists().Concurrently()
	realWidgets := pg.CreateTable(widgetsT).Column(ddl.Column(sqlb.Col[int64](widgetsT, "id")), ddl.Column(sqlb.Col[string](widgetsT, "title")))
	return []refusalCase{
		{name: "no owner", rule: "owner name", change: set(0, func(c *Contribution) { c.Owner = "" }), owner: "contribution 1 (no owner)"},
		{name: "owner app", rule: "owner name", change: set(1, func(c *Contribution) { c.Owner = "app"; c.Migrations = nil }), owner: "refused app:"},
		{name: "owner twice", rule: "owner unique", change: set(1, func(c *Contribution) { c.Owner = "acme/widgets"; c.Migrations, c.Extend, c.Retired = nil, nil, nil }), owner: "acme/widgets"},
		{name: "generation zero", rule: "generation", change: set(0, func(c *Contribution) { c.Generation = 0 }), owner: "acme/widgets"},
		{name: "unknown engine", rule: "engines", change: set(0, func(c *Contribution) { c.Engines = append(c.Engines, "postgresql") }), owner: "acme/widgets", object: `"postgresql"`},
		{name: "engine left out", rule: "engines", change: set(0, func(c *Contribution) { c.Engines = []Engine{EngineSQLite} }), owner: "acme/widgets", object: "sqlite only"},
		{name: "table of another engine", rule: "table dialect", change: withTable(0, func(d definedTable) Table { d.d = sqlite.Dialect{}; return d }), owner: "acme/widgets", object: `table "widgets": written for sqlite`},
		{name: "a sqlite builder in a postgres run", rule: "table dialect", change: set(1, func(c *Contribution) {
			c.Tables = []Table{sqliteddl.CreateTable(ordersT).Column(ddl.Column(sqlb.Col[int64](ordersT, "id")))}
			c.Renames, c.Retired = nil, nil
		}), owner: "acme/orders", object: `table "orders": written for sqlite`},
		{name: "table with no dialect", rule: "table dialect", change: set(0, func(c *Contribution) { c.Tables = []Table{described{t: widgetsDef().t}} }), owner: "acme/widgets", object: `table "widgets": the table cannot say`},
		{name: "upper-case column", rule: "lower case", change: withTable(0, func(d definedTable) Table {
			d.t.Columns = append(d.t.Columns, schema.Column{Name: "Note", Type: schema.TypeText})
			return d
		}), owner: "acme/widgets", object: `table "widgets" column "Note"`},
		{name: "upper-case index", rule: "lower case", change: withTable(1, func(d definedTable) Table { d.t.Indexes[0].Name = "Orders_Widget_Key"; return d }), owner: "acme/orders", object: `table "orders" index "Orders_Widget_Key"`},
		{name: "upper case on postgres and mysql", rule: "lower case", change: func(cs []Contribution) []Contribution {
			cs[1].Engines = []Engine{EnginePostgres, EngineMySQL}
			d := cs[1].Tables[0].(definedTable)
			d.t.Columns = append(d.t.Columns, schema.Column{Name: "Note", Type: schema.TypeText})
			cs[1].Tables[0] = d
			return cs
		}, owner: "acme/orders", object: `table "orders" column "Note": the name "Note" must be lower case: SQLite and MySQL match names regardless of case, so only an owner whose Engines lists postgres alone`},
		{name: "two names differing only in case, postgres alone", rule: "lower case", change: func(cs []Contribution) []Contribution {
			cs[1].Engines = []Engine{EnginePostgres}
			d := cs[1].Tables[0].(definedTable)
			d.t.Columns = append(d.t.Columns, schema.Column{Name: "Widget_ID", Type: schema.TypeText})
			cs[1].Tables[0] = d
			return cs
		}, owner: "acme/orders", object: `table "orders" column "Widget_ID": the name "Widget_ID" differs only in case from "widget_id" (table "orders" column "widget_id")`},
		{name: "a table and an index differing only in case, postgres alone", rule: "lower case", change: func(cs []Contribution) []Contribution {
			cs[1].Engines = []Engine{EnginePostgres}
			d := cs[1].Tables[0].(definedTable)
			d.t.Indexes[0].Name = "Orders"
			cs[1].Tables[0] = d
			return cs
		}, owner: "acme/orders", object: `table "orders" index "Orders": the name "Orders" differs only in case from "orders" (table "orders")`},
		{name: "name too long", rule: "name length", change: withTable(0, func(d definedTable) Table {
			d.t.Checks = []schema.Check{{Name: longName(64), Expr: "true"}}
			return d
		}), owner: "acme/widgets", object: `check "` + longName(64) + `"`},
		{name: "an index named like another index's temporary name", rule: "names unique", change: withTable(0, func(d definedTable) Table {
			d.t.Indexes = append(d.t.Indexes, schema.Index{Name: "widgets_by_title_sqlb_new", Columns: []string{"id"}})
			return d
		}), owner: "acme/widgets", object: `table "widgets" index "widgets_by_title": its temporary name "widgets_by_title_sqlb_new", which a changed index is built under, is also table "widgets" index "widgets_by_title_sqlb_new" of acme/widgets`},
		{name: "unnamed index", rule: "named", change: withTable(0, func(d definedTable) Table {
			d.t.Indexes = append(d.t.Indexes, schema.Index{Columns: []string{"id", "title"}})
			return d
		}), owner: "acme/widgets", object: `table "widgets": an index on [id title] has no name`},
		{name: "unnamed foreign key", rule: "named", change: withTable(1, func(d definedTable) Table { d.t.ForeignKeys[0].Name = ""; return d }), owner: "acme/orders", object: `table "orders": a foreign key on [widget_id] to widgets has no name`},
		{name: "an enum label twice", rule: "enums", change: set(0, func(c *Contribution) {
			c.Enums = []Enum{pg.CreateEnum(pg.Enum[string]{Name: "widget_state"}, "new", "new")}
		}), owner: "acme/widgets", object: `enum "widget_state": the label "new" is declared twice`},
		{name: "an enum label over 63 bytes", rule: "enums", change: set(0, func(c *Contribution) {
			c.Enums = []Enum{pg.CreateEnum(pg.Enum[string]{Name: "widget_state"}, strings.Repeat("x", 64))}
		}), owner: "acme/widgets", object: `enum "widget_state": the label "` + strings.Repeat("x", 64) + `" is 64 bytes; Postgres keeps 63`},
		{name: "an upper-case enum", rule: "enums", change: set(0, func(c *Contribution) {
			c.Enums = []Enum{pg.CreateEnum(pg.Enum[string]{Name: "Widget_State"}, "new")}
		}), owner: "acme/widgets", object: `enum "Widget_State": the name "Widget_State" must be lower case`},
		{name: "an enum name over the limit", rule: "enums", change: set(0, func(c *Contribution) {
			c.Enums = []Enum{pg.CreateEnum(pg.Enum[string]{Name: strings.Repeat("e", 64)}, "new")}
		}), owner: "acme/widgets", object: `is 64 bytes; postgres keeps 63`},
		{name: "an enum named like a table", rule: "names unique", change: set(0, func(c *Contribution) {
			c.Enums = []Enum{pg.CreateEnum(pg.Enum[string]{Name: "widgets"}, "new")}
		}), owner: "acme/widgets", object: `enum "widgets": the name "widgets" is also table "widgets" of acme/widgets`},
		{name: "an enum two owners declare", rule: "names unique", change: func(cs []Contribution) []Contribution {
			cs[0].Enums = []Enum{pg.CreateEnum(pg.Enum[string]{Name: "state"}, "new")}
			cs[1].Enums = []Enum{pg.CreateEnum(pg.Enum[string]{Name: "state"}, "old")}
			return cs
		}, owner: "acme/orders", object: `enum "state": the name "state" is also enum "state" of acme/widgets`},
		{name: "index named like another owner's", rule: "names unique", change: withTable(1, func(d definedTable) Table {
			d.t.Indexes = append(d.t.Indexes, schema.Index{Name: "widgets_by_title", Columns: []string{"id"}})
			return d
		}), owner: "acme/orders", object: `index "widgets_by_title": the name "widgets_by_title" is also table "widgets" index "widgets_by_title" of acme/widgets`},
		{name: "index named like a table", rule: "names unique", change: withTable(1, func(d definedTable) Table {
			d.t.Indexes = append(d.t.Indexes, schema.Index{Name: "widgets", Columns: []string{"id"}})
			return d
		}), owner: "acme/orders", object: `is also table "widgets" of acme/widgets`},
		{name: "reference to a retired table", rule: "retired", change: set(0, func(c *Contribution) { c.Retired = append(c.Retired, RetireTable(sqlb.Table{Name: "widgets"})) }), owner: "acme/widgets", object: `table "widgets": retired, but acme/widgets still declares it`},
		{name: "a foreign key to a retired table", rule: "retired", change: func(cs []Contribution) []Contribution {
			cs[0].Retired = append(cs[0].Retired, RetireTable(sqlb.Table{Name: "catalogue"}))
			d := cs[1].Tables[0].(definedTable)
			d.t.ForeignKeys = append(d.t.ForeignKeys, schema.ForeignKey{Name: "orders_catalogue_fk", Columns: []string{"id"}, RefTable: "catalogue", RefColumns: []string{"id"}})
			cs[1].Tables[0] = d
			return cs
		}, owner: "acme/orders", object: `table "orders": a foreign key on [id] references table "catalogue", which acme/widgets retired`},
		{name: "a column retired always", rule: "retired", change: set(0, func(c *Contribution) { c.Retired = append(c.Retired, RetireColumn(widgetsT, "legacy").Always()) }), owner: "acme/widgets", object: `table "widgets" column "legacy": retires column "legacy" with Always, which only an index or a constraint can be`},
		{name: "a table retired always", rule: "retired", change: set(0, func(c *Contribution) { c.Retired = append(c.Retired, RetireTable(sqlb.Table{Name: "gone"}).Always()) }), owner: "acme/widgets", object: `table "gone": retires table "gone" with Always, which only an index or a constraint can be`},
		{name: "a column retired concurrently", rule: "retired", change: set(0, func(c *Contribution) { c.Retired = append(c.Retired, RetireColumn(widgetsT, "legacy").Concurrently()) }), owner: "acme/widgets", object: `table "widgets" column "legacy": retires column "legacy" concurrently, which only an index's drop can be`},
		{name: "retired column still declared", rule: "retired", change: set(0, func(c *Contribution) { c.Retired = append(c.Retired, RetireColumn(widgetsT, "title")) }), owner: "acme/widgets", object: `table "widgets" column "title": retires column "title", which table "widgets" still declares`},
		{name: "retired constraint on an undeclared table", rule: "retired", change: set(1, func(c *Contribution) {
			c.Retired = append(c.Retired, RetireConstraint(ddl.TableConstraint{Table: sqlb.Table{Name: "catalogue"}, Name: "catalogue_ck"}))
		}), owner: "acme/orders", object: `retires constraint "catalogue_ck" of table "catalogue", which the owner does not declare`},
		{name: "retired extension column still declared", rule: "retired", change: set(1, func(c *Contribution) { c.Retired = append(c.Retired, RetireColumn(widgetsT, "order_count")) }),
			owner: "acme/orders", object: `table "widgets" column "order_count": retires column "order_count", which table "widgets" still declares`},
		{name: "an extended table retired", rule: "retired", change: set(1, func(c *Contribution) { c.Retired = append(c.Retired, RetireTable(widgetsT)) }),
			owner: "acme/orders", object: `table "widgets": retired, but acme/widgets still declares it`},
		{name: "an extension of a table no contribution declares", rule: "extend", change: set(1, func(c *Contribution) {
			c.Extend = append(c.Extend, TableExtension{Table: sqlb.Table{Name: "accounts"}, Columns: []ddl.ColumnSpec{ddl.Column(sqlb.Col[bool](sqlb.Table{Name: "accounts"}, "verified")).Default(false)}})
		}), owner: "acme/orders", object: `table "accounts": extended, and no contribution of the run declares the table`},
		{name: "an extension of the owner's own table", rule: "extend", change: set(0, func(c *Contribution) {
			c.Extend = []TableExtension{{Table: widgetsT, Columns: []ddl.ColumnSpec{ddl.Column(sqlb.Col[bool](widgetsT, "hidden")).Default(false)}}}
		}), owner: "acme/widgets", object: `table "widgets": extended by the owner that declares it`},
		{name: "one table extended twice by one owner", rule: "extend", change: set(1, func(c *Contribution) {
			c.Extend = append(c.Extend, TableExtension{Table: widgetsT, Columns: []ddl.ColumnSpec{ddl.Column(sqlb.Col[bool](widgetsT, "on_order")).Default(false)}})
		}), owner: "acme/orders", object: `table "widgets": extended twice`},
		{name: "an extension index naming a column nobody declares", rule: "extend", change: withExtension(func(x *TableExtension) {
			x.Indexes = []ExtensionIndex{pg.CreateIndex(pg.Index{Name: "widgets_by_colour"}, widgetsT).OnColumns(sqlb.Col[string](widgetsT, "colour"))}
		}), owner: "acme/orders", object: `table "widgets" index "widgets_by_colour": names column "colour", which neither acme/widgets nor an extension of the table declares`},
		{name: "a column the table's owner declares too", rule: "extend", change: withExtension(func(x *TableExtension) {
			x.Columns = append(x.Columns, ddl.Column(sqlb.Col[string](widgetsT, "title")))
		}), owner: "acme/orders", object: `table "widgets" column "title": declares it, and acme/widgets declares it`},
		{name: "a column the table's owner retires", rule: "extend", change: withExtension(func(x *TableExtension) {
			x.Columns = append(x.Columns, ddl.Column(sqlb.Col[string](widgetsT, "legacy")).Nullable())
		}), owner: "acme/orders", object: `table "widgets" column "legacy": declares it, and acme/widgets retires it`},
		{name: "an extension column the table's owner renames from", rule: "extend", change: withExtension(func(x *TableExtension) {
			x.Columns = append(x.Columns, ddl.Column(sqlb.Col[string](widgetsT, "name")).Nullable())
		}), owner: "acme/orders", object: `table "widgets" column "name": declares it, and acme/widgets renames from it`},
		{name: "a column two extensions declare", rule: "extend", change: func(cs []Contribution) []Contribution {
			return append(cs, Contribution{Owner: "acme/reviews", Generation: 1, Extend: []TableExtension{{Table: widgetsT, Columns: []ddl.ColumnSpec{ddl.Column(sqlb.Col[int64](widgetsT, "order_count")).Default(0)}}}})
		}, owner: "acme/reviews", object: `table "widgets" column "order_count": declares it, and acme/orders declares it`},
		{name: "a rename of a table the owner only extends", rule: "extend", change: set(1, func(c *Contribution) { c.Renames = append(c.Renames, RenameTable(widgetsT, "gizmos")) }),
			owner: "acme/orders", object: `table "widgets": renames a table the owner only extends`},
		{name: "a retired constraint on a table the owner only extends", rule: "extend", change: set(1, func(c *Contribution) {
			c.Retired = append(c.Retired, RetireConstraint(ddl.TableConstraint{Table: widgetsT, Name: "widgets_count_ck"}))
		}), owner: "acme/orders", object: `table "widgets" constraint "widgets_count_ck": retires a constraint of a table the owner only extends`},
		{name: "zero retirement", rule: "retired", change: set(1, func(c *Contribution) { c.Retired = append(c.Retired, Retirement{}) }), owner: "acme/orders", object: "a Retirement not made by"},
		{name: "rename target not declared", rule: "renamed", change: set(0, func(c *Contribution) {
			c.Renames = append(c.Renames, RenameColumn(sqlb.Col[string](widgetsT, "label"), "caption"))
		}), owner: "acme/widgets", object: `table "widgets" column "label": renames column "label", which table "widgets" does not declare`},
		{name: "rename from a name still declared", rule: "renamed", change: set(1, func(c *Contribution) {
			c.Renames = append(c.Renames, RenameColumn(sqlb.Col[int64](ordersT, "widget_id"), "id"))
		}), owner: "acme/orders", object: `table "orders" column "widget_id": renames column "widget_id" from "id", which table "orders" still declares`},
		{name: "index renamed from a name still declared", rule: "renamed", change: set(0, func(c *Contribution) {
			d := c.Tables[0].(definedTable)
			d.t.Indexes = append(d.t.Indexes, schema.Index{Name: "widgets_by_id", Columns: []string{"id"}})
			c.Tables[0] = d
			c.Renames = append(c.Renames, RenameIndex(pg.CreateIndex(pg.Index{Name: "widgets_by_title"}, widgetsT).OnColumns(sqlb.Col[string](widgetsT, "title")), "widgets_by_id"))
		}), owner: "acme/widgets", object: `table "widgets" index "widgets_by_title": renames index "widgets_by_title" from "widgets_by_id"`},
		{name: "table renamed from another owner's table", rule: "renamed", change: set(0, func(c *Contribution) { c.Renames = append(c.Renames, RenameTable(widgetsT, "orders")) }), owner: "acme/widgets", object: `table "widgets": renamed from "orders", which acme/orders still declares`},
		{name: "rename to its own name", rule: "renamed", change: set(0, func(c *Contribution) { c.Renames = append(c.Renames, RenameTable(widgetsT, "widgets")) }), owner: "acme/widgets", object: `renames table "widgets" to its own name`},
		{name: "zero move", rule: "moved", change: set(0, func(c *Contribution) { c.Moves = append(c.Moves, Move{}) }), owner: "acme/widgets", object: "a move names no table or no owner"},
		{name: "a move from the owner itself", rule: "moved", change: set(0, func(c *Contribution) { c.Moves = append(c.Moves, MovedFrom(widgetsT, "acme/widgets")) }),
			owner: "acme/widgets", object: `table "widgets": moved from the owner itself`},
		{name: "a move from app", rule: "moved", change: set(0, func(c *Contribution) { c.Moves = append(c.Moves, MovedFrom(widgetsT, "app")) }),
			owner: "acme/widgets", object: `table "widgets": moved from "app"`},
		{name: "a move of a table the owner does not declare", rule: "moved", change: set(0, func(c *Contribution) { c.Moves = append(c.Moves, MovedFrom(sqlb.Table{Name: "gizmos"}, "acme/legacy")) }),
			owner: "acme/widgets", object: `table "gizmos": moved, but the owner does not declare the table in Tables`},
		{name: "a move of a table the owner only extends", rule: "moved", change: set(1, func(c *Contribution) { c.Moves = append(c.Moves, MovedFrom(widgetsT, "acme/legacy")) }),
			owner: "acme/orders", object: `table "widgets": moved, but the owner does not declare the table in Tables`},
		{name: "a table moved twice", rule: "moved", change: set(0, func(c *Contribution) {
			c.Moves = append(c.Moves, MovedFrom(widgetsT, "acme/legacy"), MovedFrom(widgetsT, "acme/other"))
		}), owner: "acme/widgets", object: `table "widgets": moved twice`},
		{name: "zero rename", rule: "renamed", change: set(0, func(c *Contribution) { c.Renames = append(c.Renames, RenameIndex(nil, "x")) }), owner: "acme/widgets", object: "a Rename not made by"},
		{name: "migration of another owner", rule: "migration owner", change: set(1, func(c *Contribution) {
			c.Migrations = append(c.Migrations, Migration{Owner: "acme/widgets", Name: "0003_fix"})
		}), owner: "acme/orders", object: `migration "0003_fix": its Owner is "acme/widgets"`},
		{name: "concurrent if not exists, from the pg builder", rule: "concurrent if not exists", change: set(0, func(c *Contribution) { c.Tables = []Table{realWidgets.Index(concurrentIndex)} }), owner: "acme/widgets", object: `table "widgets": builds an index CONCURRENTLY with IF NOT EXISTS`},
		{name: "concurrent if not exists, any spelling", rule: "concurrent if not exists", change: withTable(1, func(d definedTable) Table {
			d.script = ddl.Script{{SQL: "create  unique index\tconcurrently if not exists orders_x on orders (id)"}}
			return d
		}), owner: "acme/orders", object: `table "orders": builds an index CONCURRENTLY`},
		{name: "a zero statement", rule: "statements", change: set(0, func(c *Contribution) { c.Statements = append(c.Statements, Statement{}) }), owner: "acme/widgets", object: "a Statement not made by"},
		{name: "a statement with no name", rule: "statements", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("", Portable(sqlText("X"))).Idempotent())
		}), owner: "acme/orders", object: `statement "": a statement needs a name`},
		{name: "a name with a slash", rule: "statements", change: set(1, func(c *Contribution) { c.Statements = append(c.Statements, Step("labels/v2", 1, noStep)) }), owner: "acme/orders", object: `step "labels/v2": its name holds "/"`},
		{name: "a name twice", rule: "statements", change: set(0, func(c *Contribution) { c.Statements = append(c.Statements, Step("widgets_view", 1, noStep)) }), owner: "acme/widgets", object: `step "widgets_view": another statement or step`},
		{name: "a statement with no script", rule: "statements", change: set(1, func(c *Contribution) { c.Statements = append(c.Statements, OnChange("empty")) }), owner: "acme/orders", object: `statement "empty": it has no script`},
		{name: "a script from a nil builder", rule: "statements", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("half", Portable(sqlText("X")), Postgres(nil)).Idempotent())
		}), owner: "acme/orders", object: `statement "half": script 2 was not made by`},
		{name: "empty raw text", rule: "statements", change: set(1, func(c *Contribution) { c.Statements = append(c.Statements, Once("blank", Raw(EnginePostgres, ""))) }), owner: "acme/orders", object: `statement "blank": script 1 was not made by`},
		{name: "a step at version 0", rule: "statements", change: set(0, func(c *Contribution) { c.Statements = append(c.Statements, Step("zero", 0, noStep)) }), owner: "acme/widgets", object: `step "zero": its version is 0`},
		{name: "a step with no function", rule: "statements", change: set(0, func(c *Contribution) { c.Statements = append(c.Statements, Step("none", 1, nil)) }), owner: "acme/widgets", object: `step "none": a Step with no function`},
		{name: "a statement missing an engine the owner runs on", rule: "statement engines", change: set(0, func(c *Contribution) {
			c.Statements = append(c.Statements, OnChange("pg_only", Postgres(sqlText("CREATE FUNCTION"))))
		}), owner: "acme/widgets", object: `statement "pg_only": it has no script for sqlite`},
		{name: "every engine when Engines is empty", rule: "statement engines", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("two_of_three", Raw(EnginePostgres, "A"), Raw(EngineSQLite, "B")))
		}), owner: "acme/orders", object: `statement "two_of_three": it has no script for mysql`},
		{name: "a raw script for an unknown engine", rule: "statement engines", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("misspelt", Portable(sqlText("X")), Raw("postgresql", "Y")).Idempotent())
		}), owner: "acme/orders", object: `statement "misspelt": script 2 is for engine "postgresql"`},
		{name: "done by on an OnChange", rule: "done by", cfg: legacyRun, change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, OnChange("orders_fn", Portable(sqlText("CREATE FUNCTION"))).DoneBy("0002_backfill"))
		}), owner: "acme/orders", object: `statement "orders_fn": DoneBy is for a Once statement`},
		{name: "done by on a step", rule: "done by", cfg: legacyRun, change: set(0, func(c *Contribution) {
			c.Statements = append(c.Statements, Step("fill_tags", 1, noStep).DoneBy("0012_fill_tags"))
		}), owner: "acme/widgets", object: `step "fill_tags": DoneBy is for a Once statement`},
		{name: "done by a migration with no name", rule: "done by", cfg: legacyRun, change: set(0, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("fill_tags", Portable(sqlText("UPDATE"))).DoneBy(""))
		}), owner: "acme/widgets", object: `statement "fill_tags": DoneBy names a migration with no name`},
		{name: "done by one migration twice", rule: "done by", cfg: legacyRun, change: set(0, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("fill_tags", Portable(sqlText("UPDATE"))).DoneBy("0012_fill_tags").DoneBy("0012_fill_tags"))
		}), owner: "acme/widgets", object: `statement "fill_tags": DoneBy names migration "0012_fill_tags" twice`},
		{name: "a once statement MySQL runs alone, not marked idempotent", rule: "idempotent", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("orders_by_day", Portable(sqlText("CREATE INDEX"))))
		}), owner: "acme/orders", object: `statement "orders_by_day": on MySQL, which commits DDL implicitly, its script 1 runs outside the change's transaction`},
		{name: "idempotent on an OnChange", rule: "idempotent", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, OnChange("orders_fn", Portable(sqlText("CREATE FUNCTION"))).Idempotent())
		}), owner: "acme/orders", object: `statement "orders_fn": Idempotent is for a Once statement`},
		{name: "idempotent on a step", rule: "idempotent", change: set(0, func(c *Contribution) {
			c.Statements = append(c.Statements, Step("fill_tags", 1, noStep).Idempotent())
		}), owner: "acme/widgets", object: `step "fill_tags": Idempotent is for a Once statement`},
		{name: "formerly on an OnChange", rule: "formerly", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, OnChange("orders_fn", Portable(sqlText("CREATE FUNCTION"))).Formerly(Portable(sqlText("CREATE FUNCTION old"))))
		}), owner: "acme/orders", object: `statement "orders_fn": Formerly is for a Once statement`},
		{name: "formerly on a step", rule: "formerly", change: set(0, func(c *Contribution) {
			c.Statements = append(c.Statements, Step("fill_tags", 1, noStep).Formerly(Portable(sqlText("UPDATE"))))
		}), owner: "acme/widgets", object: `step "fill_tags": Formerly is for a Once statement`},
		{name: "formerly with no script", rule: "formerly", change: set(0, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("fill_tags", Portable(sqlText("UPDATE"))).Formerly())
		}), owner: "acme/widgets", object: `statement "fill_tags": Formerly names no script`},
		{name: "a required extension nobody declares", rule: "requires", change: set(1, func(c *Contribution) { c.Requires = []string{"vector"} }),
			owner: "acme/orders", object: `extension "vector": required, and the application does not declare it in Config.Extensions`},
		{name: "a required extension beside a declared one", rule: "requires", cfg: Config{Dialect: postgres.Dialect{}, Extensions: []Extension{{Name: "pg_trgm"}}},
			change: set(0, func(c *Contribution) { c.Requires = []string{"pg_trgm", "citext"} }), owner: "acme/widgets", object: `extension "citext": required`},
		{name: "after an empty owner", rule: "after", change: set(0, func(c *Contribution) { c.After = []string{""} }),
			owner: "acme/widgets", object: "After names an empty owner"},
		{name: "after the owner itself", rule: "after", change: set(1, func(c *Contribution) { c.After = []string{"acme/orders"} }),
			owner: "acme/orders", object: "After names the owner itself"},
		{name: "after an owner no contribution has", rule: "after", change: set(0, func(c *Contribution) { c.After = []string{"acme/order"} }),
			owner: "acme/widgets", object: `After names "acme/order", which no contribution of the run has`},
		{name: "done by a migration the owner never had", rule: "done by", change: set(1, func(c *Contribution) {
			c.Statements = append(c.Statements, Once("fill_orders", Portable(sqlText("UPDATE"))).DoneBy("0002_backfill", "0003_fill_orders").Idempotent())
		}), owner: "acme/orders", object: `statement "fill_orders": DoneBy names migration "0003_fill_orders", which the owner never had`},
	}
}

// legacyRun is a Postgres run whose Config.Legacy names acme/widgets' and
// acme/orders' old ledgers, so a DoneBy may name a migration only the
// database knows.
var legacyRun = Config{Dialect: postgres.Dialect{}, Legacy: []LegacyLedger{{Owner: "acme/widgets"}, {Owner: "acme/orders"}}}

func TestValidateContributions_EveryRuleRefusesItsCase(t *testing.T) {
	for _, c := range refusalCases() {
		t.Run(c.name, func(t *testing.T) {
			cfg := c.cfg
			if cfg.Dialect == nil {
				cfg = pgRun
			}
			_, err := validateContributions(cfg, c.change(validSet()))
			got := refusals(err)
			if len(got) == 0 {
				t.Fatalf("not refused: %v", err)
			}
			if !errors.Is(err, errInvalidContribution) {
				t.Errorf("the error does not wrap errInvalidContribution: %v", err)
			}
			named := false
			for _, r := range got {
				if r.rule != c.rule {
					t.Errorf("refused by rule %q, want only %q: %v", r.rule, c.rule, r)
				}
				named = named || (strings.Contains(r.Error(), c.owner) && strings.Contains(r.Error(), c.object))
			}
			if !named {
				t.Errorf("no refusal names owner %q and %q:\n%v", c.owner, c.object, err)
			}
		})
	}
}

// TestValidateContributions_EveryRuleIsReached is the detector: every rule in
// the list has a refusal case, and the test above holds each case to being
// refused by its rule alone, so a rule added without a case, or one no case
// can reach, fails here.
func TestValidateContributions_EveryRuleIsReached(t *testing.T) {
	if len(rules) == 0 {
		t.Fatal("no rules: the detector would pass vacuously")
	}
	covered := map[string]bool{}
	for _, c := range refusalCases() {
		covered[c.rule] = true
	}
	for _, r := range rules {
		if !covered[r.name] {
			t.Errorf("rule %q has no refusal case", r.name)
		}
		delete(covered, r.name)
	}
	for name := range covered {
		t.Errorf("a refusal case names rule %q, which is not in the list", name)
	}
}

// refusals is every refusal in err, which validation joins.
func refusals(err error) []refusal {
	var out []refusal
	var walk func(error)
	walk = func(e error) {
		if r, ok := e.(refusal); ok {
			out = append(out, r)
			return
		}
		if j, ok := e.(interface{ Unwrap() []error }); ok {
			for _, x := range j.Unwrap() {
				walk(x)
			}
		}
	}
	walk(err)
	return out
}

// TestValidateContributions_ReportsEveryRefusalAtOnce pins that a set with
// problems under several rules and owners is refused with all of them, so a
// developer fixes every one in one pass.
func TestValidateContributions_ReportsEveryRefusalAtOnce(t *testing.T) {
	cs := validSet()
	cs[0].Generation = 0
	cs[1].Engines = []Engine{EngineMySQL}
	_, err := validateContributions(pgRun, cs)
	got := refusals(err)
	var rs []string
	for _, r := range got {
		rs = append(rs, r.owner+"/"+r.rule)
	}
	if want := []string{"acme/widgets/generation", "acme/orders/engines"}; !slices.Equal(rs, want) {
		t.Fatalf("refusals %v, want %v", rs, want)
	}
}

// TestValidateContributions_StopsWhereNothingCanBeRead pins the refusals that
// come before the rules: a run on an engine with no ledger, and a table that
// is nil or does not describe itself, which every rule would need to read.
func TestValidateContributions_StopsWhereNothingCanBeRead(t *testing.T) {
	if _, err := validateContributions(Config{}, validSet()); !errors.Is(err, errInvalidContribution) || !strings.Contains(err.Error(), "Config.Dialect is unknown") {
		t.Errorf("no dialect: %v", err)
	}
	cs := validSet()
	cs[0].Tables = append(cs[0].Tables, nil, described{err: errors.New("boom")})
	_, err := validateContributions(pgRun, cs)
	got := refusals(err)
	if len(got) != 2 || got[0].object != "table 1" || got[0].reason != "a nil table" || got[1].object != "table 2" || got[1].reason != "boom" {
		t.Fatalf("refusals = %v, want the nil table and the failing Describe, nothing else", got)
	}
	// A statement that does not render for the run's engine stops it too:
	// what would run is unknown. One for another engine is not rendered.
	cs = validSet()
	cs[1].Statements = append(cs[1].Statements, Once("broken", Postgres(failingBuilder{}), Portable(sqlText("X"))), Once("elsewhere", SQLite(failingBuilder{}), Portable(sqlText("X"))))
	_, err = validateContributions(pgRun, cs)
	if got := refusals(err); len(got) != 1 || got[0].rule != "renders" || got[0].owner != "acme/orders" || got[0].object != `statement "broken"` || !strings.Contains(got[0].reason, "script 1: boom") {
		t.Fatalf("refusals = %v, want the statement that does not render, nothing else", got)
	}
	if !errors.Is(err, errBoom) || !errors.Is(err, ErrInvalid) {
		t.Errorf("a statement that does not render: %v, want it wrapping the builder's error and ErrInvalid", err)
	}
}

// TestValidateContributions_RefusalWrapsTheBuildersError pins that a refusal
// written from a builder's error wraps it, so errors.Is finds the builder's
// sentinel from Auto as it does from Install: a CREATE TABLE holding another
// table's column is ddl.ErrForeignColumn, and still ErrInvalid.
func TestValidateContributions_RefusalWrapsTheBuildersError(t *testing.T) {
	widgets, other := sqlb.Table{Name: "widgets"}, sqlb.Table{Name: "gadgets"}
	bad := pg.CreateTable(widgets).Column(ddl.Column(sqlb.Col[int64](widgets, "id")), ddl.Column(sqlb.Col[int64](other, "id")))
	_, err := validateContributions(pgRun, []Contribution{{Owner: "acme/widgets", Generation: 1, Tables: []Table{bad}}})
	if !errors.Is(err, ddl.ErrForeignColumn) || !errors.Is(err, ErrInvalid) || !errors.Is(err, errInvalidContribution) {
		t.Fatalf("a table holding another table's column: %v, want ddl.ErrForeignColumn, ErrInvalid and errInvalidContribution", err)
	}
	if got := refusals(err); len(got) != 1 || got[0].rule != "describes" || got[0].object != "table 0" {
		t.Fatalf("refusals = %v, want the one table", got)
	}
	cs := validSet()
	cs[0].Tables = append(cs[0].Tables, described{err: errBoom})
	if _, err := validateContributions(pgRun, cs); !errors.Is(err, errBoom) {
		t.Errorf("a Describe that fails: %v, want it wrapped", err)
	}
}

// TestValidateContributions_IdentifierLimitIsPerEngine pins decision A17's
// table: Postgres counts 63 bytes, MySQL 64 characters, SQLite none, so one
// name of 64 two-byte characters fits MySQL and no Postgres.
func TestValidateContributions_IdentifierLimitIsPerEngine(t *testing.T) {
	name := strings.Repeat("é", 50) // 50 characters, 100 bytes
	for _, c := range []struct {
		d       render.Dialect
		refused bool
	}{{postgres.Dialect{}, true}, {mysql.Dialect{}, false}, {sqlite.Dialect{}, false}} {
		def := definedTable{d: c.d, t: schema.Table{Name: "widgets", Columns: []schema.Column{{Name: name, Type: schema.TypeText}}}}
		_, err := validateContributions(Config{Dialect: c.d}, []Contribution{{Owner: "acme/widgets", Generation: 1, Tables: []Table{def}}})
		if (err != nil) != c.refused {
			t.Errorf("%s: err = %v, want refused %v", render.DialectName(c.d), err, c.refused)
		}
	}
	def := definedTable{d: mysql.Dialect{}, t: schema.Table{Name: longName(65)}}
	if _, err := validateContributions(Config{Dialect: mysql.Dialect{}}, []Contribution{{Owner: "acme/widgets", Generation: 1, Tables: []Table{def}}}); err == nil || !strings.Contains(err.Error(), "65 characters; mysql keeps 64") {
		t.Errorf("mysql, 65 characters: %v", err)
	}
}

// TestTemporaryIndexName_FitsEveryLimit pins the temporary name a changed
// index is built under: unchanged from every earlier release while the name
// and the suffix fit, so an earlier release's leftover is still found; cut
// to the engine's limit, at a character boundary, with a hash of the whole
// name otherwise, so a name up to the limit can change and two long names
// sharing the part kept stay apart.
func TestTemporaryIndexName_FitsEveryLimit(t *testing.T) {
	pgl, my, lite := identifierLimits[render.DialectPostgres], identifierLimits[render.DialectMySQL], identifierLimits[render.DialectSQLite]
	for _, l := range []identifierLimit{pgl, my, lite} {
		if got := l.temporaryIndexName("widgets_by_title"); got != "widgets_by_title_sqlb_new" {
			t.Errorf("%+v: a short name's temporary name = %q, want the name and _sqlb_new", l, got)
		}
	}
	if got := pgl.temporaryIndexName(longName(54)); got != longName(54)+"_sqlb_new" {
		t.Errorf("postgres, 54 bytes, which fits with the suffix: %q", got)
	}
	if got := lite.temporaryIndexName(longName(200)); got != longName(200)+"_sqlb_new" {
		t.Errorf("sqlite has no limit: %q", got)
	}
	short := strings.Repeat("é", 30) + "w"   // 31 characters, 61 bytes
	long := strings.Repeat("é", 60) + "wwww" // 64 characters, 124 bytes
	if got := my.temporaryIndexName(short); got != short+"_sqlb_new" {
		t.Errorf("mysql counts characters, and 40 fit: %q", got)
	}
	for _, c := range []struct {
		l    identifierLimit
		name string
	}{{pgl, longName(55)}, {pgl, longName(63)}, {my, longName(56)}, {my, longName(64)}, {pgl, short}, {my, long}} {
		got := c.l.temporaryIndexName(c.name)
		if n := c.l.length(got); n > c.l.max {
			t.Errorf("%q: temporary name %q is %d %s, over %d", c.name, got, n, c.l.unit(), c.l.max)
		}
		if !utf8.ValidString(got) || !strings.HasSuffix(got, "_sqlb_new") {
			t.Errorf("%q: temporary name %q is not valid UTF-8 ending in _sqlb_new", c.name, got)
		}
		if again := c.l.temporaryIndexName(c.name); again != got {
			t.Errorf("%q: temporary name not deterministic: %q, then %q", c.name, got, again)
		}
		if other := c.l.temporaryIndexName(c.name[:len(c.name)-1] + "x"); other == got {
			t.Errorf("%q: two names sharing the part kept got one temporary name %q", c.name, got)
		}
	}
	if got := pgl.temporaryIndexName(longName(63)); len(got) != 63 {
		t.Errorf("postgres, 63 bytes: temporary name %q is %d bytes, want the 63 the limit allows", got, len(got))
	}
	if got := my.temporaryIndexName(long); utf8.RuneCountInString(got) != 64 {
		t.Errorf("mysql, 64 characters of 124 bytes: temporary name %q is %d characters, want 64", got, utf8.RuneCountInString(got))
	}
	if got := pgl.temporaryIndexName(short); len(got) > 63 || !strings.HasPrefix(got, strings.Repeat("é", 22)+"_") {
		t.Errorf("postgres, 61 bytes of two-byte characters: temporary name %q, want 22 whole characters (44 bytes) kept", got)
	}
}

// TestValidateContributions_AcceptsIndexNamesUpToTheLimit pins the gap this
// rule closed: an index named up to the engine's limit, which an earlier
// release of a library may have made, is declared and adopted, on Postgres
// (63 bytes) and MySQL (64 characters); only a name over the limit is
// refused.
func TestValidateContributions_AcceptsIndexNamesUpToTheLimit(t *testing.T) {
	for _, c := range []struct {
		d   render.Dialect
		max int
	}{{postgres.Dialect{}, 63}, {mysql.Dialect{}, 64}} {
		at := func(n int) []Contribution {
			def := definedTable{d: c.d, t: schema.Table{Name: "widgets", Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}, {Name: "title", Type: schema.TypeText}},
				Indexes: []schema.Index{{Name: longName(n), Columns: []string{"title"}}, {Name: longName(n-1) + "x", Columns: []string{"id", "title"}}}}}
			return []Contribution{{Owner: "acme/widgets", Generation: 1, Tables: []Table{def}}}
		}
		if _, err := validateContributions(Config{Dialect: c.d}, at(c.max)); err != nil {
			t.Errorf("%s: index names of %d were refused: %v", render.DialectName(c.d), c.max, err)
		}
		if _, err := validateContributions(Config{Dialect: c.d}, at(c.max+1)); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("is %d", c.max+1)) {
			t.Errorf("%s: index names of %d: %v, want refused", render.DialectName(c.d), c.max+1, err)
		}
	}
}

// TestValidateContributions_MySQLTemporaryNamesArePerTable pins that the
// temporary-name rule uses each engine's namespace: MySQL names an index per
// table, so one table's index may be named like another table's temporary
// name, and only the same table refuses it.
func TestValidateContributions_MySQLTemporaryNamesArePerTable(t *testing.T) {
	table := func(name string, indexes ...string) Table {
		def := definedTable{d: mysql.Dialect{}, t: schema.Table{Name: name, Columns: []schema.Column{{Name: "id", Type: schema.TypeBigInt}}}}
		for _, ix := range indexes {
			def.t.Indexes = append(def.t.Indexes, schema.Index{Name: ix, Columns: []string{"id"}})
		}
		return def
	}
	run := Config{Dialect: mysql.Dialect{}}
	apart := []Contribution{{Owner: "acme/widgets", Generation: 1, Tables: []Table{table("widgets", "by_id"), table("gadgets", "by_id_sqlb_new")}}}
	if _, err := validateContributions(run, apart); err != nil {
		t.Errorf("an index named like another table's temporary name was refused on mysql: %v", err)
	}
	together := []Contribution{{Owner: "acme/widgets", Generation: 1, Tables: []Table{table("widgets", "by_id", "by_id_sqlb_new")}}}
	if _, err := validateContributions(run, together); err == nil || !strings.Contains(err.Error(), `its temporary name "by_id_sqlb_new"`) {
		t.Errorf("an index named like its own table's temporary name on mysql: %v, want refused", err)
	}
}

// TestRenameIndex_ANilIndexIsTheZeroRename pins that a nil index, typed or
// not, makes the zero Rename validation refuses, rather than a panic in the
// constructor.
func TestRenameIndex_ANilIndexIsTheZeroRename(t *testing.T) {
	var typed *pg.CreateIndexReady
	if RenameIndex(nil, "a") != (Rename{}) || RenameIndex(typed, "a") != (Rename{}) {
		t.Fatal("a nil index made a Rename that names something")
	}
}

// TestInstall_IgnoresTheRunFields pins that Install reads Owner, Tables and
// Extend only: a contribution with hints, engines and migrations that validation
// would refuse still installs.
func TestInstall_IgnoresTheRunFields(t *testing.T) {
	c := Contribution{
		Owner: "acme/widgets", Tables: []Table{pg.CreateTable(widgetsT).Column(ddl.Column(sqlb.Col[int64](widgetsT, "id")))},
		Engines: []Engine{"postgresql"}, Renames: []Rename{{}}, Retired: []Retirement{{}}, Migrations: []Migration{{Owner: "acme/orders"}},
	}
	s, err := Install(c)
	if err != nil || len(s) != 1 {
		t.Fatalf("Install = %v, %v", s, err)
	}
}

// TestInstall_ASerialKey pins that a table whose key is pg.Serial or
// pg.BigSerial installs: Install validates the described table, and
// schema.Table.Validate once listed every identity kind but serial, so
// every module that declared its serial keys could plan and adopt them but
// not render its install script.
func TestInstall_ASerialKey(t *testing.T) {
	small := sqlb.Table{Name: "tickets"}
	c := Contribution{Owner: "acme/widgets", Tables: []Table{
		pg.CreateTable(widgetsT).Column(ddl.Column(sqlb.Col[int64](widgetsT, "id")).As(pg.BigSerial[int64]())),
		pg.CreateTable(small).Column(ddl.Column(sqlb.Col[int32](small, "id")).As(pg.Serial[int32]())),
	}}
	s, err := Install(c)
	if err != nil || len(s) != 2 {
		t.Fatalf("Install = %v, %v", s, err)
	}
	// Install orders tables by name: tickets, then widgets.
	for i, want := range []string{`"id" serial NOT NULL`, `"id" bigserial NOT NULL`} {
		if got := s[i].SQL; !strings.Contains(got, want) {
			t.Errorf("statement %d = %q, want %s", i, got, want)
		}
	}
}
