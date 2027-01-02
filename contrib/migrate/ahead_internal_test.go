package migrate

import (
	"testing"

	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
)

// TestRowCheckKinds_Complete: every kind of data check is said to read rows or
// not, so a new one is asked before a run's first change or is left out on
// purpose.
func TestRowCheckKinds_Complete(t *testing.T) {
	n := 0
	for k := CheckDuplicates; k <= lastCheckKind; k++ {
		n++
		if _, ok := rowCheckKinds[k]; !ok {
			t.Errorf("rowCheckKinds does not say whether check kind %d reads rows", k)
		}
	}
	if n != len(rowCheckKinds) {
		t.Errorf("rowCheckKinds has %d kinds and the constants %d", len(rowCheckKinds), n)
	}
}

// TestWrites_ByText: code is taken to write the tables its text names, and any
// table when a statement does not begin with a word that names them.
func TestWrites_ByText(t *testing.T) {
	for _, c := range []struct {
		name, sql string
		may       bool
	}{
		{"an update of the table", `UPDATE "orders" SET note = ''`, true},
		{"an update of another", `UPDATE widgets SET note = ''`, false},
		{"an insert with its columns", `INSERT INTO app.orders(id) VALUES (1)`, true},
		{"a comment", "UPDATE widgets SET note = mend() /* orders */", true},
		{"a longer word first", "UPDATE orders_old SET a = 1 WHERE id IN (SELECT id FROM orders)", true},
		{"a name within another", `DELETE FROM orders_old`, false},
		{"a second statement", "UPDATE widgets SET a = 1; delete from app.orders", true},
		{"a function", `SELECT fix_everything()`, true},
		{"a block", `DO $$ BEGIN PERFORM 1; END $$`, true},
		{"a common table expression", `WITH x AS (SELECT 1) INSERT INTO widgets SELECT * FROM x`, true},
	} {
		if got := writesOfScript(ddl.Script{{SQL: c.sql}}).mayWrite([]string{"orders"}); got != c.may {
			t.Errorf("%s: may write orders is %v, want %v", c.name, got, c.may)
		}
	}
	made := writesOfScript(ddl.Script{{SQL: "CREATE TRIGGER t AFTER UPDATE ON widgets EXECUTE FUNCTION f()"}})
	if !made.makes || made.dml || made.rows {
		t.Errorf("a trigger made is %+v, want what later writes go through", made)
	}
	if both := writesOfScript(ddl.Script{{SQL: "CREATE TRIGGER t AFTER UPDATE ON widgets EXECUTE FUNCTION f(); UPDATE widgets SET a = 1"}}); !both.makes || !both.dml || both.rows {
		t.Errorf("a trigger made and a write after it are %+v", both)
	}
	if !writesOf(change{kind: RowStep}).mayWrite([]string{"orders"}) {
		t.Error("a Go step is taken to write nothing")
	}
}

// TestOp_Decides: an operation of a file is what a later check waits for when
// it makes the table, or the column the check reads.
func TestOp_Decides(t *testing.T) {
	on := func(k ChangeKind, object string) Op {
		return Op{Row: RowChange, Kind: k, Table: `"orders"`, Object: object}
	}
	key := DataCheck{Kind: CheckDuplicates, Table: `"orders"`, Key: []string{"code"}, Columns: []string{"code"}}
	ref := DataCheck{Kind: CheckOrphans, Table: `"lines"`, Key: []string{"order_id"}, Columns: []string{"order_id"}, RefTable: "orders", RefColumns: []string{"id"}}
	for _, c := range []struct {
		name  string
		op    Op
		check DataCheck
		want  bool
	}{
		{"the table made", on(ChangeCreateTable, `table "orders"`), key, true},
		{"the column added", on(ChangeAddColumn, `table "orders" column "code"`), key, true},
		{"another column added", on(ChangeAddColumn, `table "orders" column "note"`), key, false},
		{"the column converted", on(ChangeAlterType, `table "orders" column "code"`), key, true},
		{"another index", on(ChangeAddIndex, `table "orders" index "x"`), key, false},
		{"a rebuild", Op{Row: RowChange, Kind: ChangeAddCheck, Table: `"orders"`, Rebuild: &Rebuild{}}, key, true},
		{"another table", on(ChangeRenameTable, `table "orders"`), DataCheck{Table: `"widgets"`, Key: []string{"code"}}, false},
		{"the referenced column", on(ChangeAlterType, `table "orders" column "id"`), ref, true},
		{"a column of the referenced table", on(ChangeAlterType, `table "orders" column "code"`), ref, false},
		{"a state", Op{Row: RowState, Table: `"orders"`}, key, false},
	} {
		if got := c.op.decides(c.check, pg.Dialect{}); got != c.want {
			t.Errorf("%s: decides is %v, want %v", c.name, got, c.want)
		}
	}
	if !(Op{Row: RowChange, Kind: ChangeCreateTable, Table: "`orders`"}).decides(ref, mysql.Dialect{}) {
		t.Error("the referenced table made, on MySQL: not decided")
	}
}

// TestKeepingKinds_Complete: every change kind is said to leave a refusal about
// another table as it is or not, so a new one that is not is never taken to.
func TestKeepingKinds_Complete(t *testing.T) {
	for _, k := range allKinds() {
		if _, ok := keepingKinds[k]; !ok {
			t.Errorf("keepingKinds does not say whether %s keeps a refusal about another table", k)
		}
	}
	if len(keepingKinds) != len(allKinds()) {
		t.Errorf("keepingKinds has %d kinds, the set %d", len(keepingKinds), len(allKinds()))
	}
}

// TestWatched_Keeps: what runs before a refusal that reads no row leaves it
// standing only when it can touch nothing the refusal is about.
func TestWatched_Keeps(t *testing.T) {
	about := watched{tables: []string{"orders"}}
	of := func(k ChangeKind, table string) change { return change{kind: RowChange, changeKind: k, table: table} }
	code := func(sql string) change {
		return change{kind: RowMigration, script: ddl.Script{{SQL: sql, Transactional: true}}}
	}
	for _, c := range []struct {
		name string
		c    change
		want bool
	}{
		{"a column of another table", of(ChangeAddColumn, `"app"."widgets"`), true},
		{"a column of the table, in a schema", of(ChangeAddColumn, `"app"."orders"`), false},
		{"an index dropped elsewhere", of(ChangeDropIndex, `"widgets"`), false},
		{"an index renamed elsewhere", of(ChangeRenameIndex, `"widgets"`), false},
		{"a table moved", of(ChangeMoveTable, `"widgets"`), false},
		{"rows of another table", code("UPDATE widgets SET a = 1"), true},
		{"rows of the table", code("UPDATE orders SET a = 1"), false},
		{"a view dropped", code("DROP VIEW latest"), false},
		{"a step", change{kind: RowStep}, false},
		{"a state", change{kind: RowState}, true},
	} {
		if got := about.keeps(c.c, nil); got != c.want {
			t.Errorf("%s: keeps is %v, want %v", c.name, got, c.want)
		}
	}
	if about.keeps(code("UPDATE widgets SET a = 1"), []string{"widgets"}) {
		t.Error("a write of a table with a trigger keeps")
	}
	ledger := watched{tables: []string{"sqlb_ledger"}, ledger: true}
	if !ledger.keeps(of(ChangeDropIndex, `"widgets"`), nil) || ledger.keeps(of(ChangeMoveTable, `"widgets"`), nil) {
		t.Error("a refusal of the ledger's: want it kept by a drop and not by a move")
	}
}
