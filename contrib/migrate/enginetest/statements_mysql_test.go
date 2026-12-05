package enginetest

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/render"
)

// A Once statement through Auto on MySQL 8.4 (SQLB_MYSQL_DSN), interrupted
// between its work and its ledger row. MySQL commits DDL implicitly, so the
// runner runs every script but Write alone there and writes the row after it,
// in a transaction of its own; a process that dies between the two leaves the
// work done and no row, and the next start runs the statement again. The
// crash is injected by a trigger on the ledger that fails the statement's row
// insert, after the statement committed, which is exactly that state.

// crashBeforeRow makes every insert of the ledger row named row fail, as a
// process dying before it wrote the row would leave it, and removes the
// trigger when the test ends or heal is called.
func crashBeforeRow(t *testing.T, db *sql.DB, ledger, row string) (heal func()) {
	t.Helper()
	trigger := ledger + "_crash"
	if _, err := db.Exec("CREATE TRIGGER `" + trigger + "` BEFORE INSERT ON `" + ledger + "` FOR EACH ROW " +
		"BEGIN IF NEW.`name` = '" + row + "' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'injected crash before the ledger row'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	heal = func() {
		if _, err := db.Exec("DROP TRIGGER IF EXISTS `" + trigger + "`"); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(heal)
	return heal
}

// mysqlIndexes is the names of table's indexes, sorted in Go (the catalogue's
// collation ignores case), read with SQL of the test's own.
func mysqlIndexes(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query("SELECT DISTINCT index_name FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ?", table)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// statementRows is prefix's ledger rows of statements, as ledgerRows writes
// them.
func statementRows(t *testing.T, e autoEngine, db *sql.DB, prefix string) []string {
	t.Helper()
	var out []string
	for _, r := range ledgerRows(t, e, db, prefix) {
		if strings.Contains(r, "statement/") {
			out = append(out, r)
		}
	}
	return out
}

func TestStatements_MySQLOnceInterruptedBeforeItsRow(t *testing.T) {
	e := autoEngines()[render.DialectMySQL]
	ctx := t.Context()
	// owner is widgets on MySQL with statements, at generation 2; generation
	// 1, the same tables with none, runs first so the ledger exists for the
	// trigger.
	owner := func(prefix string, ss ...migrate.Statement) migrate.Contribution {
		c := widgetsAt(e, prefix, 2)
		c.Engines, c.Statements = []migrate.Engine{migrate.EngineMySQL}, ss
		return c
	}
	start := func(t *testing.T, prefix string) (*sql.DB, migrate.Config) {
		t.Helper()
		db := freshAutoDB(t, e, prefix)
		cfg := autoConfig(e, prefix)
		first := widgetsAt(e, prefix, 1)
		first.Engines = []migrate.Engine{migrate.EngineMySQL}
		if _, err := migrate.Auto(ctx, db, cfg, first); err != nil {
			t.Fatal(err)
		}
		return db, cfg
	}

	t.Run("a guarded index runs again and is recorded", func(t *testing.T) {
		db, cfg := start(t, "mo")
		w := widgetsT("mo")
		byID := migrate.Once("widgets_by_id_name",
			migrate.MySQL(mysql.CreateIndex(mysql.Index{Name: "mo_widgets_by_id_name"}, w).OnColumns(sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")).IfNotExists())).Idempotent()
		heal := crashBeforeRow(t, db, "mo_ledger", "statement/widgets_by_id_name")
		_, err := migrate.Auto(ctx, db, cfg, owner("mo", byID))
		if err == nil || !strings.Contains(err.Error(), "injected crash") {
			t.Fatalf("the interrupted start: %v, want the injected crash", err)
		}
		if got := mysqlIndexes(t, db, "mo_widgets"); !slices.Contains(got, "mo_widgets_by_id_name") {
			t.Fatalf("indexes %v: the statement did not commit before its row, so nothing was interrupted", got)
		}
		if got := statementRows(t, e, db, "mo"); len(got) != 0 {
			t.Fatalf("statement rows %v, want none: the crash came before the row", got)
		}
		heal()
		res, err := migrate.Auto(ctx, db, cfg, owner("mo", byID))
		if err != nil {
			t.Fatalf("the next start: %v", err)
		}
		if got := appliedKinds(res); !strings.Contains(strings.Join(got, "\n"), `statement "widgets_by_id_name"`) {
			t.Errorf("applied %v, want the statement run again", got)
		}
		if got := mysqlIndexes(t, db, "mo_widgets"); !slices.Equal(got, []string{"PRIMARY", "mo_widgets_by_id_name", "mo_widgets_by_name"}) {
			t.Errorf("indexes %v", got)
		}
		if got := statementRows(t, e, db, "mo"); len(got) != 1 {
			t.Errorf("statement rows %v, want its one row", got)
		}
		if res, err := migrate.Auto(ctx, db, cfg, owner("mo", byID)); err != nil || len(res.Applied) != 0 {
			t.Errorf("a third start applied %v, %v", appliedKinds(res), err)
		}
	})

	t.Run("a Write rolls back with its row", func(t *testing.T) {
		db, cfg := start(t, "mw")
		if _, err := db.Exec("INSERT INTO `mw_widgets` (`id`, `name`) VALUES (1, 'bolt'), (2, 'nut')"); err != nil {
			t.Fatal(err)
		}
		w := widgetsT("mw")
		name := sqlb.Col[string](w, "name")
		upper := migrate.Once("upper_names", migrate.Write(sqlb.NewUpdate(mysql.Dialect{}).Table(w).Set(sqlb.SetExpr(name, sqlb.Fn[string]("upper", name))).All()))
		heal := crashBeforeRow(t, db, "mw_ledger", "statement/upper_names")
		if _, err := migrate.Auto(ctx, db, cfg, owner("mw", upper)); err == nil || !strings.Contains(err.Error(), "injected crash") {
			t.Fatalf("the interrupted start: %v, want the injected crash", err)
		}
		if got := widgetNames(t, db, "mw"); got != "bolt nut" {
			t.Fatalf("names %q after the crash, want them as they were: a Write commits with its row on MySQL", got)
		}
		heal()
		if _, err := migrate.Auto(ctx, db, cfg, owner("mw", upper)); err != nil {
			t.Fatal(err)
		}
		if got := widgetNames(t, db, "mw"); got != "BOLT NUT" {
			t.Errorf("names %q", got)
		}
	})

	t.Run("one that cannot run twice fails when it does", func(t *testing.T) {
		// What the acknowledgement is for: a statement wrongly marked
		// Idempotent, a plain CREATE INDEX, ran before the crash and fails
		// when the next start runs it again.
		db, cfg := start(t, "mu")
		plain := migrate.Once("widgets_by_id", migrate.Raw(migrate.EngineMySQL, "CREATE INDEX `mu_widgets_by_id` ON `mu_widgets` (`id`, `name`)")).Idempotent()
		heal := crashBeforeRow(t, db, "mu_ledger", "statement/widgets_by_id")
		if _, err := migrate.Auto(ctx, db, cfg, owner("mu", plain)); err == nil || !strings.Contains(err.Error(), "injected crash") {
			t.Fatalf("the interrupted start: %v, want the injected crash", err)
		}
		heal()
		if _, err := migrate.Auto(ctx, db, cfg, owner("mu", plain)); err == nil || !strings.Contains(err.Error(), "Duplicate key name") {
			t.Errorf("the next start: %v, want MySQL's duplicate key name", err)
		}
	})

	t.Run("one not marked is refused before anything runs", func(t *testing.T) {
		db, cfg := start(t, "mr")
		plain := migrate.Once("widgets_by_id", migrate.Raw(migrate.EngineMySQL, "CREATE INDEX `mr_widgets_by_id` ON `mr_widgets` (`id`, `name`)"))
		before := ledgerRows(t, e, db, "mr")
		_, err := migrate.Auto(ctx, db, cfg, owner("mr", plain))
		if !errors.Is(err, migrate.ErrInvalid) || !strings.Contains(err.Error(), `statement "widgets_by_id": on MySQL, which commits DDL implicitly`) {
			t.Fatalf("Auto: %v, want the statement refused as invalid", err)
		}
		if got := mysqlIndexes(t, db, "mr_widgets"); slices.Contains(got, "mr_widgets_by_id") {
			t.Errorf("indexes %v: the refused statement ran", got)
		}
		if got := ledgerRows(t, e, db, "mr"); !slices.Equal(got, before) {
			t.Errorf("ledger %v, want it as it was, %v", got, before)
		}
	})
}

// widgetNames is prefix's widget names in id order, space-separated.
func widgetNames(t *testing.T, db *sql.DB, prefix string) string {
	t.Helper()
	rows, err := db.Query("SELECT `name` FROM `" + prefix + "_widgets` ORDER BY `id`")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " ")
}
