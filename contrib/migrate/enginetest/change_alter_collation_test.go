package enginetest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// A declared collation change is a planned change (ChangeAlterCollation):
// when a definition's collation differs from the one the owner's recorded
// state declared, the run changes the column, refusing first when two rows a
// unique key holds apart become equal under the new collation, and refusing
// a collation no definition declared. Each case reads the column back with
// its own SQL.

// collWidgets is acme/widgets at gen on e under prefix: prefix_widgets (id,
// tenant, name VARCHAR(40) NOT NULL) with name under coll, none for "", and
// a unique index prefix_widgets_name_tenant on (name, tenant). On MySQL the
// table's default is utf8mb4_0900_ai_ci, stated; on SQLite coll is a built-in
// collation's keyword.
func collWidgets(e autoEngine, prefix string, gen int, coll string) migrate.Contribution {
	w := widgetsT(prefix)
	id, tenant, name := sqlb.Col[int64](w, "id"), sqlb.Col[int64](w, "tenant"), sqlb.Col[string](w, "name")
	columns := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(tenant), ddl.Column(name).As(ddl.RawType[string]("VARCHAR(40)"))}
	ix := prefix + "_widgets_name_tenant"
	var table migrate.Table
	switch e.name {
	case render.DialectPostgres:
		clauses := []ddl.TableClause[pg.Dialect]{pg.PrimaryKey(id)}
		if coll != "" {
			clauses = append(clauses, pg.ColumnCollate(name, coll))
		}
		table = pg.CreateTable(w).Columns(columns).Clause(clauses...).Index(pg.CreateIndex(pg.Index{Name: ix}, w).Unique().OnColumns(name, tenant))
	case render.DialectSQLite:
		clauses := []ddl.TableClause[sqliteddl.Dialect]{sqliteddl.PrimaryKey(id)}
		if coll != "" {
			clauses = append(clauses, sqliteddl.ColumnCollate(name, map[string]sqliteddl.Collation{"BINARY": sqliteddl.Binary, "NOCASE": sqliteddl.NoCase, "RTRIM": sqliteddl.RTrim}[coll]))
		}
		table = sqliteddl.CreateTable(w).Columns(columns).Clause(clauses...).Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: ix}, w).Unique().OnColumns(name, tenant))
	default:
		clauses := []ddl.TableClause[mysql.Dialect]{mysql.PrimaryKey(id), mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_0900_ai_ci")}
		if coll != "" {
			clauses = append(clauses, mysql.ColumnCollate(name, coll))
		}
		table = mysql.CreateTable(w).Columns(columns).Clause(clauses...).Index(mysql.CreateIndex(mysql.Index{Name: ix}, w).Unique().OnColumns(name, tenant))
	}
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
}

// nameCollation is prefix_widgets.name's collation as e prints it: Postgres's
// collation_name ("default" for none), MySQL's collation_name, and on SQLite
// the column's definition in the CREATE TABLE text, which is where SQLite
// keeps it.
func nameCollation(t *testing.T, e autoEngine, db *sql.DB, prefix string) string {
	t.Helper()
	switch e.name {
	case render.DialectPostgres:
		return scalarOf(t, db, "SELECT coalesce(collation_name, 'default') FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = '"+prefix+"_widgets' AND column_name = 'name'")
	case render.DialectMySQL:
		return columnCollation(t, db, prefix+"_widgets", "name")
	}
	text := scalarOf(t, db, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = '"+prefix+"_widgets'")
	at := strings.Index(text, `"name"`)
	if at < 0 {
		// A table made by hand may name it bare.
		at = strings.Index(text, " name ") + 1
	}
	if at <= 0 {
		t.Fatalf("no name column in %s", text)
	}
	def, _, _ := strings.Cut(text[at:], ",")
	return def
}

// appliedOf is the applied changes of res as "kind object", the state row
// left out.
func appliedOf(res migrate.Result) []string {
	var out []string
	for _, c := range res.Applied {
		if c.Kind != 0 {
			out = append(out, c.Kind.String()+" "+c.Object)
		}
	}
	return out
}

// wantCollationChange runs Auto at c and requires exactly the collation
// change of prefix_widgets.name, breaking, and then nothing left to do.
func wantCollationChange(t *testing.T, db *sql.DB, cfg migrate.Config, prefix string, c migrate.Contribution) {
	t.Helper()
	ctx := context.Background()
	plan, err := migrate.PlanDB(ctx, db, cfg, c)
	if err != nil {
		t.Fatal(err)
	}
	object := `table "` + prefix + `_widgets" column "name"`
	i := slices.IndexFunc(plan, func(ch migrate.Change) bool { return ch.Kind == migrate.ChangeAlterCollation })
	if i < 0 || plan[i].Object != object || plan[i].Effect != migrate.EffectBreaking || !strings.Contains(plan[i].Detail, "collation: from ") {
		t.Fatalf("the plan %+v, want a breaking alter collation of %s", plan, object)
	}
	res, err := migrate.Auto(ctx, db, cfg, c)
	if got, want := appliedOf(res), []string{"alter collation " + object}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("applied %v, %v; want %v", got, err, want)
	}
	if err := migrate.Check(ctx, db, cfg, c); err != nil {
		t.Fatalf("after the change: %v", err)
	}
}

// wantDuplicatesRefused runs Auto at c over a table holding 'Alice' and
// 'alice' for one tenant and requires ErrDuplicateKeys naming both, the
// collation left as it was.
func wantDuplicatesRefused(t *testing.T, e autoEngine, db *sql.DB, cfg migrate.Config, prefix string, c migrate.Contribution) {
	t.Helper()
	before := nameCollation(t, e, db, prefix)
	_, err := migrate.Auto(context.Background(), db, cfg, c)
	if !errors.Is(err, migrate.ErrDuplicateKeys) || !strings.Contains(err.Error(), `"`+prefix+`_widgets_name_tenant"`) ||
		!strings.Contains(err.Error(), `"Alice", "1"`) || !strings.Contains(err.Error(), `"alice", "1"`) {
		t.Fatalf("a collation change two rows' keys collide under: %v, want ErrDuplicateKeys naming both", err)
	}
	if got := nameCollation(t, e, db, prefix); got != before {
		t.Fatalf("after the refusal the collation is %q, was %q", got, before)
	}
}

// TestChangeAlterCollation_Postgres changes a column's collation on a table
// holding rows, under a unique index on it:
//
//  1. to a case-insensitive ICU collation: refused while 'Alice' and
//     'alice' share a tenant, naming both; with one removed, changed, the
//     rows not rewritten (the table's file node kept) and the index built
//     again (its file node moved), and 'ALICE' refused by the index after;
//  2. changed by hand to "C": refused while the definition still declares
//     the recorded one, and while it declares another, since no definition
//     declared "C"; declaring "C" adopts it, with nothing to change;
//  3. the declared collation removed: back to the database's default;
//  4. a view on the column: refused before anything runs.
func TestChangeAlterCollation_Postgres(t *testing.T) {
	e := autoEngines()[render.DialectPostgres]
	db := freshAutoDB(t, e, "acp")
	mustExec(t, db, `CREATE COLLATION IF NOT EXISTS acp_ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false)`)
	t.Cleanup(func() {
		for _, q := range []string{`DROP VIEW IF EXISTS acp_names`, `DROP TABLE IF EXISTS acp_widgets`, `DROP COLLATION acp_ci`} {
			if _, err := db.Exec(q); err != nil {
				t.Errorf("after the case: %s: %v", q, err)
			}
		}
	})
	ctx := context.Background()
	cfg := autoConfig(e, "acp")
	if _, err := migrate.Auto(ctx, db, cfg, collWidgets(e, "acp", 1, "")); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO acp_widgets (id, tenant, name) VALUES (1, 1, 'Alice'), (2, 1, 'alice'), (3, 2, 'Bob')`)

	wantDuplicatesRefused(t, e, db, cfg, "acp", collWidgets(e, "acp", 2, "acp_ci"))
	mustExec(t, db, `DELETE FROM acp_widgets WHERE id = 2`)
	heap, index := fileNode(t, db, "acp_widgets"), fileNode(t, db, "acp_widgets_name_tenant")
	wantCollationChange(t, db, cfg, "acp", collWidgets(e, "acp", 2, "acp_ci"))
	if got := nameCollation(t, e, db, "acp"); got != "acp_ci" {
		t.Fatalf("the collation is %q, want acp_ci", got)
	}
	if fileNode(t, db, "acp_widgets") != heap || fileNode(t, db, "acp_widgets_name_tenant") == index {
		t.Fatal("a collation change rewrote the table, or did not build the index again")
	}
	if _, err := db.Exec(`INSERT INTO acp_widgets (id, tenant, name) VALUES (4, 1, 'ALICE')`); err == nil {
		t.Fatal("'ALICE' beside 'Alice' under the case-insensitive collation was accepted")
	}

	mustExec(t, db, `ALTER TABLE acp_widgets ALTER COLUMN name TYPE varchar(40) COLLATE "C"`)
	for _, tc := range []struct {
		gen  int
		coll string
		want string
	}{
		{2, "acp_ci", "the owner's recorded state declared acp_ci too"},
		{3, "", "which the column no longer has"},
	} {
		_, err := migrate.Auto(ctx, db, cfg, collWidgets(e, "acp", tc.gen, tc.coll))
		if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "collation: live pg_catalog.C") || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("a collation changed by hand, declaring %q: %v, want it refused (%s)", tc.coll, err, tc.want)
		}
	}
	res, err := migrate.Auto(ctx, db, cfg, collWidgets(e, "acp", 3, "C"))
	if err != nil || len(appliedOf(res)) != 0 {
		t.Fatalf("declaring the collation the column was given by hand: %v, applied %v, want nothing to change", err, appliedOf(res))
	}

	wantCollationChange(t, db, cfg, "acp", collWidgets(e, "acp", 4, ""))
	if got := nameCollation(t, e, db, "acp"); got != "default" {
		t.Fatalf("after removing the declared collation it is %q, want default", got)
	}

	mustExec(t, db, `CREATE VIEW acp_names AS SELECT name FROM acp_widgets`)
	_, err = migrate.Auto(ctx, db, cfg, collWidgets(e, "acp", 5, "C"))
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "a view uses (") || !strings.Contains(err.Error(), "acp_names") {
		t.Fatalf("a collation change under a view: %v, want it refused naming the view", err)
	}
}

// TestChangeAlterCollation_MySQL changes a column's collation on a table
// holding rows, under a unique index on it:
//
//  1. utf8mb4_bin removed, back to the table's case-insensitive default:
//     refused while 'Alice' and 'alice' share a tenant, naming both; with one
//     removed, changed by MODIFY COLUMN, which keeps the column's NOT NULL;
//  2. changed by hand to utf8mb4_general_ci: a definition declaring
//     utf8mb4_bin is refused, since the recorded state declared none and the
//     column no longer has the table's default;
//  3. utf8mb4_bin declared again: changed;
//  4. a foreign key of another table on the column: refused, naming it
//     (MySQL refuses the MODIFY with 3780);
//  5. latin1_bin, another character set: refused while a value does not
//     convert (ErrValueDoesNotConvert), changed once it is removed.
func TestChangeAlterCollation_MySQL(t *testing.T) {
	e := autoEngines()[render.DialectMySQL]
	db := freshAutoDB(t, e, "acm")
	t.Cleanup(func() {
		if _, err := db.Exec("DROP TABLE IF EXISTS acm_refs"); err != nil {
			t.Errorf("after the case: %v", err)
		}
	})
	ctx := context.Background()
	cfg := autoConfig(e, "acm")
	if _, err := migrate.Auto(ctx, db, cfg, collWidgets(e, "acm", 1, "utf8mb4_bin")); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO acm_widgets (id, tenant, name) VALUES (1, 1, 'Alice'), (2, 1, 'alice'), (3, 2, 'Bob')`)

	wantDuplicatesRefused(t, e, db, cfg, "acm", collWidgets(e, "acm", 2, ""))
	mustExec(t, db, `DELETE FROM acm_widgets WHERE id = 2`)
	wantCollationChange(t, db, cfg, "acm", collWidgets(e, "acm", 2, ""))
	if got := nameCollation(t, e, db, "acm"); got != "utf8mb4_0900_ai_ci" {
		t.Fatalf("the collation is %q, want the table's default", got)
	}
	if got := scalarOf(t, db, "SELECT is_nullable FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'acm_widgets' AND column_name = 'name'"); got != "NO" {
		t.Fatalf("after MODIFY COLUMN the column is nullable: %s", got)
	}

	mustExec(t, db, "ALTER TABLE acm_widgets MODIFY name VARCHAR(40) NOT NULL COLLATE utf8mb4_general_ci")
	_, err := migrate.Auto(ctx, db, cfg, collWidgets(e, "acm", 3, "utf8mb4_bin"))
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), "collation: live utf8mb4_general_ci") || !strings.Contains(err.Error(), "which the column no longer has") {
		t.Fatalf("a collation changed by hand: %v, want it refused", err)
	}
	mustExec(t, db, "ALTER TABLE acm_widgets MODIFY name VARCHAR(40) NOT NULL COLLATE utf8mb4_0900_ai_ci")
	wantCollationChange(t, db, cfg, "acm", collWidgets(e, "acm", 3, "utf8mb4_bin"))
	if got := nameCollation(t, e, db, "acm"); got != "utf8mb4_bin" {
		t.Fatalf("the collation is %q, want utf8mb4_bin", got)
	}

	mustExec(t, db, "CREATE TABLE acm_refs (id BIGINT NOT NULL PRIMARY KEY, wname VARCHAR(40) COLLATE utf8mb4_bin, wtenant BIGINT, CONSTRAINT acm_refs_wname_fk FOREIGN KEY (wname, wtenant) REFERENCES acm_widgets (name, tenant))")
	_, err = migrate.Auto(ctx, db, cfg, collWidgets(e, "acm", 4, ""))
	if !errors.Is(err, migrate.ErrRefused) || !strings.Contains(err.Error(), `foreign key "acm_refs_wname_fk"`) {
		t.Fatalf("a collation change of a column a foreign key references: %v, want it refused naming the key", err)
	}
	mustExec(t, db, "DROP TABLE acm_refs")

	mustExec(t, db, "INSERT INTO acm_widgets (id, tenant, name) VALUES (5, 3, 'ā')")
	_, err = migrate.Auto(ctx, db, cfg, collWidgets(e, "acm", 4, "latin1_bin"))
	if !errors.Is(err, migrate.ErrValueDoesNotConvert) {
		t.Fatalf("a collation of another character set over a value it cannot hold: %v, want ErrValueDoesNotConvert", err)
	}
	mustExec(t, db, "DELETE FROM acm_widgets WHERE id = 5")
	wantCollationChange(t, db, cfg, "acm", collWidgets(e, "acm", 4, "latin1_bin"))
	if got := nameCollation(t, e, db, "acm"); got != "latin1_bin" {
		t.Fatalf("the collation is %q, want latin1_bin", got)
	}
}

// TestChangeAlterCollation_SQLite changes a column's collation on a SQLite
// file and on a database in memory, each holding rows under a unique index
// on it: NOCASE refused while 'Alice' and 'alice' share a tenant, naming
// both, then made by the table's rebuild, which writes the new COLLATE and
// keeps the index, refusing 'ALICE' after; then the declared collation
// removed, which the rebuild makes too, where it once refused to drop it.
func TestChangeAlterCollation_SQLite(t *testing.T) {
	for name, open := range sqliteDBs {
		t.Run(name, func(t *testing.T) {
			e := autoEngines()[render.DialectSQLite]
			db := open(t)
			cfg := autoConfig(e, "acs")
			ctx := context.Background()
			if _, err := migrate.Auto(ctx, db, cfg, collWidgets(e, "acs", 1, "")); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `INSERT INTO acs_widgets (id, tenant, name) VALUES (1, 1, 'Alice'), (2, 1, 'alice'), (3, 2, 'Bob')`)
			wantDuplicatesRefused(t, e, db, cfg, "acs", collWidgets(e, "acs", 2, "NOCASE"))
			mustExec(t, db, `DELETE FROM acs_widgets WHERE id = 2`)
			wantCollationChange(t, db, cfg, "acs", collWidgets(e, "acs", 2, "NOCASE"))
			if got := nameCollation(t, e, db, "acs"); !strings.Contains(got, "COLLATE NOCASE") {
				t.Fatalf("the column is %q, want COLLATE NOCASE", got)
			}
			if _, err := db.Exec(`INSERT INTO acs_widgets (id, tenant, name) VALUES (4, 1, 'ALICE')`); err == nil {
				t.Fatal("'ALICE' beside 'Alice' under NOCASE was accepted: the rebuild lost the index or the collation")
			}
			wantCollationChange(t, db, cfg, "acs", collWidgets(e, "acs", 3, ""))
			if got := nameCollation(t, e, db, "acs"); strings.Contains(got, "COLLATE") {
				t.Fatalf("after removing the declared collation the column is %q", got)
			}
		})
	}
}

// TestVersioned_CollationChange writes a file per generation of collWidgets,
// from one collation (from) to another (to), and runs Up on three databases
// that applied the first file:
//
//   - untouched: the change runs, as Auto's does;
//   - changed by hand to to, and the definition then declared what it had:
//     the change's check finds it done, and Up records the row and runs
//     nothing (on SQLite the hand-made CREATE TABLE text is kept, where the
//     rebuild would have written its own); Auto then has nothing to do;
//   - changed by hand to a third collation (other): refused with
//     ErrColumnDrifted, the column left as it was.
func TestVersioned_CollationChange(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	cases := map[string]struct {
		from, to, other string
		// set is what an operator runs to give name the collation coll.
		set func(coll string) []string
	}{
		render.DialectPostgres: {"", "C", "POSIX", func(coll string) []string {
			return []string{`ALTER TABLE vc_widgets ALTER COLUMN name TYPE varchar(40) COLLATE "` + coll + `"`}
		}},
		render.DialectMySQL: {"utf8mb4_bin", "", "utf8mb4_general_ci", func(coll string) []string {
			if coll == "" {
				coll = "utf8mb4_0900_ai_ci"
			}
			return []string{"ALTER TABLE vc_widgets MODIFY name VARCHAR(40) NOT NULL COLLATE " + coll}
		}},
		render.DialectSQLite: {"", "NOCASE", "RTRIM", func(coll string) []string {
			return []string{
				"create table vc_new (id integer not null, tenant integer not null, name varchar(40) not null collate " + coll + ", primary key (id))",
				"insert into vc_new select id, tenant, name from vc_widgets",
				"drop table vc_widgets",
				"alter table vc_new rename to vc_widgets",
				"create unique index vc_widgets_name_tenant on vc_widgets (name, tenant)",
			}
		}},
	}
	eachAutoEngine(t, "vc", func(t *testing.T, e autoEngine, _ *sql.DB) {
		tc := cases[e.name]
		cfg := autoConfig(e, "vc")
		dir := migrate.Directory{Engine: migrate.Engine(e.name)}
		for gen, coll := range []string{tc.from, tc.to} {
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "names", Now: at.Add(time.Duration(gen) * time.Hour)}, collWidgets(e, "vc", gen+1, coll))
			if err != nil {
				t.Fatalf("Diff at generation %d: %v", gen+1, err)
			}
			dir.Files = append(slices.Clone(dir.Files), f)
		}
		last := dir.Files[1].Ops
		if i := slices.IndexFunc(last, func(op migrate.Op) bool { return op.Kind == migrate.ChangeAlterCollation }); i < 0 || last[i].Effect != migrate.EffectBreaking {
			t.Fatalf("the second file's operations %+v, want a breaking alter collation", last)
		}
		first := migrate.Directory{Engine: dir.Engine, Files: dir.Files[:1]}
		up := func(t *testing.T, by []string) (*sql.DB, error) {
			db := freshAutoDB(t, e, "vc")
			t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS vc_new") })
			if _, err := migrate.Up(ctx, db, cfg, first, migrate.UpOptions{}); err != nil {
				t.Fatal(err)
			}
			for _, q := range by {
				mustExec(t, db, q)
			}
			_, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{})
			return db, err
		}
		t.Run("untouched", func(t *testing.T) {
			db, err := up(t, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := migrate.Check(ctx, db, cfg, collWidgets(e, "vc", 2, tc.to)); err != nil {
				t.Fatalf("Auto would still change the versioned database: %v", err)
			}
		})
		t.Run("already changed by hand", func(t *testing.T) {
			db, err := up(t, tc.set(tc.to))
			if err != nil {
				t.Fatalf("Up over a column already given the declared collation: %v", err)
			}
			if e.name == render.DialectSQLite {
				if got := nameCollation(t, e, db, "vc"); got != `name varchar(40) not null collate NOCASE` {
					t.Fatalf("the column is %q: the rebuild ran", got)
				}
			}
			if !slices.ContainsFunc(ledgerRows(t, e, db, "vc"), func(r string) bool { return strings.Contains(r, "collation: from ") }) {
				t.Fatalf("the change was not recorded:\n%s", strings.Join(ledgerRows(t, e, db, "vc"), "\n"))
			}
			if err := migrate.Check(ctx, db, cfg, collWidgets(e, "vc", 2, tc.to)); err != nil {
				t.Fatalf("Auto after a change recorded and not run: %v", err)
			}
		})
		t.Run("changed by hand to another", func(t *testing.T) {
			db, err := up(t, tc.set(tc.other))
			if !errors.Is(err, migrate.ErrColumnDrifted) || !strings.Contains(err.Error(), `column "name"`) {
				t.Fatalf("Up over a column given a collation no definition declared: %v, want ErrColumnDrifted", err)
			}
			if got := nameCollation(t, e, db, "vc"); !strings.Contains(strings.ToUpper(got), strings.ToUpper(tc.other)) {
				t.Fatalf("after the refusal the column is %q, want %s kept", got, tc.other)
			}
		})
	})
}
