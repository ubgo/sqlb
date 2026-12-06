package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
)

// myAccounts is acme/accounts on MySQL: prefix_accounts and prefix_teams,
// each with a handle, and with keys keys set the keys a later release
// declares inside CREATE TABLE: a named unique key on accounts' email, an
// unnamed one on accounts' handle (an inline UNIQUE column), a second unnamed
// one whose first column is handle too, a TableIndex on accounts' name, and
// an unnamed unique key on teams' handle.
func myAccounts(prefix string, gen int, keys bool) migrate.Contribution {
	a, tm := sqlb.Table{Name: prefix + "_accounts"}, sqlb.Table{Name: prefix + "_teams"}
	id, email, handle, name := sqlb.Col[int64](a, "id"), sqlb.Col[string](a, "email"), sqlb.Col[*string](a, "handle"), sqlb.Col[string](a, "name")
	tid, thandle := sqlb.Col[int64](tm, "id"), sqlb.Col[string](tm, "handle")
	accounts := mysql.CreateTable(a).Column(ddl.Column(id), ddl.Column(email).As(ddl.RawType[string]("VARCHAR(100)")),
		ddl.Column(handle).As(ddl.RawType[*string]("VARCHAR(40)")), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))).
		Clause(mysql.PrimaryKey(id))
	teams := mysql.CreateTable(tm).Column(ddl.Column(tid), ddl.Column(thandle).As(ddl.RawType[string]("VARCHAR(40)"))).Clause(mysql.PrimaryKey(tid))
	if keys {
		accounts = accounts.Clause(mysql.Unique(mysql.TableConstraint{Table: a, Name: prefix + "_accounts_email_key"}, email),
			mysql.UnnamedUnique(handle), mysql.UnnamedUnique(handle, name), mysql.TableIndex(mysql.Index{Name: prefix + "_accounts_by_name"}, name))
		teams = teams.Clause(mysql.UnnamedUnique(thandle))
	}
	return migrate.Contribution{Owner: "acme/accounts", Generation: gen, Tables: []migrate.Table{accounts, teams}}
}

// TestChangeAddIndex_MySQLKeysOfCreateTable adds keys written inside CREATE
// TABLE to two tables that hold rows. While two accounts share a handle the
// run is refused with ErrDuplicateKeys naming the table, the column and the
// value, before MySQL's own refusal (1062) could arise, and the handle keys
// are not made. Once the duplicate is gone every key is added by ALTER TABLE
// ... ADD: the named one under its declared name, each unnamed one named by
// MySQL on its own table (handle on both tables, handle_2 for the second key
// on accounts' handle), the plain index by its name; rows with a NULL handle
// do not count as duplicates, the keys are enforced, and a second run applies
// nothing.
func TestChangeAddIndex_MySQLKeysOfCreateTable(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()[render.DialectMySQL]
	db := e.open(t)
	const prefix = "mk"
	drop := func() {
		for _, name := range []string{"_accounts", "_teams", "_ledger", "_ledger_lock"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS `" + prefix + name + "`")
		}
	}
	drop()
	t.Cleanup(drop)
	cfg := autoConfig(e, prefix)
	if _, err := migrate.Auto(ctx, db, cfg, myAccounts(prefix, 1, false)); err != nil {
		t.Fatal(err)
	}
	myExec(t, db,
		"INSERT INTO `mk_accounts` (id, email, handle, name) VALUES (1, 'al@example.com', 'al', 'Al'), (2, 'bo@example.com', 'al', 'Bo'), (3, 'cy@example.com', NULL, 'Cy'), (4, 'di@example.com', NULL, 'Di')",
		"INSERT INTO `mk_teams` (id, handle) VALUES (1, 'al'), (2, 'bo')")
	next := myAccounts(prefix, 2, true)

	_, err := migrate.Auto(ctx, db, cfg, next)
	if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), "`mk_accounts`") || !strings.Contains(err.Error(), `(handle) = ("al")`) {
		t.Fatalf("with a duplicate handle: %v; want ErrDuplicateKeys naming mk_accounts and (handle) = (\"al\")", err)
	}
	if got := myIndexColumns(t, db, "mk_accounts", "handle"); got != "" {
		t.Errorf("a refused key was made, on %q", got)
	}

	myExec(t, db, "UPDATE `mk_accounts` SET handle = 'bo' WHERE id = 2")
	res, err := migrate.Auto(ctx, db, cfg, next)
	if err != nil {
		t.Fatalf("applied\n%s%v", res.Applied.Text(), err)
	}
	for _, c := range res.Applied {
		if c.Kind != 0 && c.Kind != migrate.ChangeAddIndex {
			t.Errorf("applied %v, want only add index:\n%s", c.Kind, res.Applied.Text())
		}
	}
	want := map[string]string{
		"mk_accounts mk_accounts_email_key": "email unique",
		"mk_accounts handle":                "handle unique",
		"mk_accounts handle_2":              "handle,name unique",
		"mk_accounts mk_accounts_by_name":   "name",
		"mk_teams handle":                   "handle unique",
	}
	if got := myKeys(t, db, "mk_accounts", "mk_teams"); !maps.Equal(got, want) {
		t.Errorf("the keys are %v, want %v", got, want)
	}
	if text := planText(t, db, cfg, next); text != "nothing to apply\n" {
		t.Errorf("the plan afterwards:\n%s", text)
	}
	again, err := migrate.Auto(ctx, db, cfg, next)
	if err != nil || slices.ContainsFunc(again.Applied, func(c migrate.Change) bool { return c.Kind != 0 }) {
		t.Errorf("a second run applied\n%s%v", again.Applied.Text(), err)
	}
	for _, q := range []string{
		"INSERT INTO `mk_accounts` (id, email, handle, name) VALUES (5, 'al@example.com', 'ed', 'Ed')",
		"INSERT INTO `mk_accounts` (id, email, handle, name) VALUES (5, 'ed@example.com', 'al', 'Ed')",
		"INSERT INTO `mk_teams` (id, handle) VALUES (3, 'al')",
	} {
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), "1062") {
			t.Errorf("%s: %v, want the key's refusal 1062", q, err)
		}
	}
}

// myKeys is every index but PRIMARY of tables, by "table index", as its
// columns in order and "unique" when it is.
func myKeys(t *testing.T, db *sql.DB, tables ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range tables {
		rows, err := db.Query("SELECT index_name, GROUP_CONCAT(column_name ORDER BY seq_in_index), MIN(non_unique) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name <> 'PRIMARY' GROUP BY index_name", table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name, cols string
			var nonUnique int
			if err := rows.Scan(&name, &cols, &nonUnique); err != nil {
				t.Fatal(err)
			}
			if nonUnique == 0 {
				cols += " unique"
			}
			out[table+" "+name] = cols
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return out
}
