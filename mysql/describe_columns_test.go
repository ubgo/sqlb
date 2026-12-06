package mysql_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/schema"
)

var (
	dcItems  = sqlb.Table{Name: "items", Alias: "i"}
	dcID     = sqlb.Col[int64](dcItems, "id")
	dcPrice  = sqlb.Col[int64](dcItems, "price")
	dcDouble = sqlb.Col[int64](dcItems, "double_price")
	dcTriple = sqlb.Col[int64](dcItems, "triple_price")
	dcName   = sqlb.Col[string](dcItems, "name")
	dcBody   = sqlb.Col[string](dcItems, "body")
	dcNote   = sqlb.Col[string](dcItems, "note")
)

// TestDescribe_MySQLColumnClausesAndChecks pins what every MySQL clause that
// changes a column or the table, and a check, contributes to the description
// of a CREATE TABLE, each expression exactly as Build writes it:
// AUTO_INCREMENT as a BY DEFAULT identity, the kind that takes an explicit
// value; a stored and a virtual generated column, nullable because the
// statement writes no NOT NULL on one; a collation by name; a column's and the
// table's comment; and a check, whose NOT ENFORCED is not described. A
// FULLTEXT key written in the statement and a FULLTEXT index it carries are
// named in EngineIndexes.
func TestDescribe_MySQLColumnClausesAndChecks(t *testing.T) {
	stmt := mysql.CreateTable(dcItems).Column(
		ddl.Column(dcID), ddl.Column(dcPrice), ddl.Column(dcDouble), ddl.Column(dcTriple), ddl.Column(dcName),
		ddl.Column(dcBody).As(ddl.RawType[string]("TEXT")), ddl.Column(dcNote).As(ddl.RawType[string]("TEXT")),
	).Clause(
		mysql.AutoIncrement(dcID), mysql.PrimaryKey(dcID),
		mysql.GeneratedStored(dcDouble, sqlb.Mul(dcPrice, sqlb.Literal[int64]("2"))),
		mysql.GeneratedVirtual(dcTriple, sqlb.Mul(dcPrice, sqlb.Literal[int64]("3"))),
		mysql.ColumnCollate(dcName, "utf8mb4_bin"), mysql.ColumnComment(dcName, "shown to buyers"),
		mysql.Check(mysql.TableConstraint{Table: dcItems, Name: "items_price_ok"}, sqlb.Greater(dcPrice, int64(0))).NotEnforced(),
		mysql.TableFulltext(mysql.Index{Name: "items_body_fts"}, dcBody),
		mysql.TableComment("catalogue items"),
	).Index(mysql.CreateIndex(mysql.Index{Name: "items_note_fts"}, dcItems).Fulltext().On(mysql.IndexKey(dcNote)))
	got, err := stmt.Describe()
	if err != nil {
		t.Fatal(err)
	}
	want := []schema.Column{
		{Name: "id", Type: schema.TypeBigInt, Identity: schema.IdentityByDefault},
		{Name: "price", Type: schema.TypeBigInt},
		{Name: "double_price", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: "(`price` * 2)", Stored: true}},
		{Name: "triple_price", Type: schema.TypeBigInt, Nullable: true, Generated: schema.Generated{Expr: "(`price` * 3)"}},
		{Name: "name", Type: schema.TypeText, Collation: "utf8mb4_bin", Comment: "shown to buyers"},
		{Name: "body", Raw: "TEXT"},
		{Name: "note", Raw: "TEXT"},
	}
	if !reflect.DeepEqual(got.Columns, want) {
		t.Errorf("columns\ngot  %+v\nwant %+v", got.Columns, want)
	}
	if !reflect.DeepEqual(got.Checks, []schema.Check{{Name: "items_price_ok", Expr: "`price` > 0"}}) {
		t.Errorf("checks %+v", got.Checks)
	}
	if got.Comment != "catalogue items" {
		t.Errorf("table comment %q", got.Comment)
	}
	engine := []schema.EngineIndexRef{{Name: "items_body_fts"}, {Name: "items_note_fts"}}
	if !reflect.DeepEqual(got.EngineIndexes, engine) || len(got.Indexes) != 0 {
		t.Errorf("indexes %+v, engine indexes %+v", got.Indexes, got.EngineIndexes)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("the description is invalid: %v", err)
	}
	s, err := stmt.Build()
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"((`price` * 2)) STORED", "((`price` * 3)) VIRTUAL", "CHECK (`price` > 0)", "COLLATE `utf8mb4_bin`", "COMMENT 'shown to buyers'"} {
		if !strings.Contains(s[0].SQL, text) {
			t.Errorf("Build did not write %s, so the description is not its text:\n%s", text, s[0].SQL)
		}
	}
}

// TestOptionRank_MySQLTableOptionsPrecedePartitioning pins, by rendering
// rather than by reading source, that every MySQL table option renders before
// PARTITION BY when the caller passes it after, which MySQL's grammar
// requires. TableComment is the case that needs it: it is a table option that
// also describes the table, so it is a type of its own embedding the option,
// and an embedded interface does not carry the option's rank; the type has to
// state it, and the source gate cannot see that it does.
func TestOptionRank_MySQLTableOptionsPrecedePartitioning(t *testing.T) {
	for name, opt := range map[string]mysql.TableClause{
		"InnoDB": mysql.InnoDB(), "TableEngine": mysql.TableEngine(mysql.EngineInnoDB), "RowFormat": mysql.RowFormat(mysql.RowFormatDynamic),
		"DefaultCharset": mysql.DefaultCharset("utf8mb4"), "TableCollate": mysql.TableCollate("utf8mb4_bin"),
		"TableComment": mysql.TableComment("c"), "RawTableOption": mysql.RawTableOption("KEY_BLOCK_SIZE = 8"),
	} {
		s, err := mysql.CreateTable(dcItems).Column(ddl.Column(dcID)).
			Clause(mysql.PrimaryKey(dcID), mysql.PartitionByKey(4, dcID), opt).Build()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.HasSuffix(s[0].SQL, "PARTITION BY KEY (`id`) PARTITIONS 4") {
			t.Errorf("%s renders after PARTITION BY: %s", name, s[0].SQL)
		}
	}
}

// TestDescribe_MySQLTableCharsetAndCollation pins that the table's default
// charset and collation options describe the table, so a migration compares
// them with the live table's, and that a table stating neither describes
// neither, as before the fields existed.
func TestDescribe_MySQLTableCharsetAndCollation(t *testing.T) {
	got, err := mysql.CreateTable(dcItems).Column(ddl.Column(dcID)).
		Clause(mysql.PrimaryKey(dcID), mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_bin")).Describe()
	if err != nil {
		t.Fatal(err)
	}
	if got.Charset != "utf8mb4" || got.Collation != "utf8mb4_bin" {
		t.Errorf("charset %q, collation %q; want utf8mb4, utf8mb4_bin", got.Charset, got.Collation)
	}
	plain, err := mysql.CreateTable(dcItems).Column(ddl.Column(dcID)).Clause(mysql.PrimaryKey(dcID), mysql.InnoDB()).Describe()
	if err != nil || plain.Charset != "" || plain.Collation != "" {
		t.Errorf("a table stating neither: %q, %q (%v)", plain.Charset, plain.Collation, err)
	}
}
