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

// Versioned mode and string columns whose collation is not the server's
// default. A MySQL MODIFY COLUMN and a Postgres ALTER COLUMN TYPE restate a
// column and give it the collation they state, or the default one when they
// state none, whatever it had. Auto reads the live collation; a versioned
// file never reads the database (V10). The two modes must still write one
// statement for one column, and a file must refuse, never reset, a column
// changed outside the files, as Auto refuses one.

// collatedLabels is acme/widgets at gen under prefix: prefix_widgets (id,
// title, code), title stating no collation and code stating one other than
// the one title takes; on MySQL the table's default is utf8mb4_bin, so title
// has a collation other than the server's default too.
//
//	1 title, code nullable VARCHAR(40)
//	2 both NOT NULL
//	3 both VARCHAR(80)
//	4 code's collation changed (POSIX, RTRIM, utf8mb4_general_ci)
//	5 code's collation removed
func collatedLabels(e autoEngine, prefix string, gen int) migrate.Contribution {
	w := widgetsT(prefix)
	id := sqlb.Col[int64](w, "id")
	spelling := "VARCHAR(40)"
	if gen >= 3 {
		spelling = "VARCHAR(80)"
	}
	column := func(name string) (ddl.ColumnSpec, sqlb.Expr[string]) {
		if gen == 1 {
			c := sqlb.Col[*string](w, name)
			return ddl.Column(c).As(ddl.RawType[*string](spelling)), sqlb.Col[string](w, name)
		}
		c := sqlb.Col[string](w, name)
		return ddl.Column(c).As(ddl.RawType[string](spelling)), c
	}
	title, _ := column("title")
	code, codeCol := column("code")
	var table migrate.Table
	switch e.name {
	case render.DialectPostgres:
		ct := pg.CreateTable(w).Column(ddl.Column(id), title, code).Clause(pg.PrimaryKey(id))
		switch {
		case gen < 4:
			ct = ct.Clause(pg.ColumnCollate(codeCol, "C"))
		case gen == 4:
			ct = ct.Clause(pg.ColumnCollate(codeCol, "POSIX"))
		}
		table = ct
	case render.DialectSQLite:
		ct := sqliteddl.CreateTable(w).Column(ddl.Column(id), title, code).Clause(sqliteddl.PrimaryKey(id))
		switch {
		case gen < 4:
			ct = ct.Clause(sqliteddl.ColumnCollate(codeCol, sqliteddl.NoCase))
		case gen == 4:
			ct = ct.Clause(sqliteddl.ColumnCollate(codeCol, sqliteddl.RTrim))
		}
		table = ct
	default:
		ct := mysql.CreateTable(w).Column(ddl.Column(id), title, code).
			Clause(mysql.PrimaryKey(id), mysql.DefaultCharset("utf8mb4"), mysql.TableCollate("utf8mb4_bin"))
		switch {
		case gen < 4:
			ct = ct.Clause(mysql.ColumnCollate(codeCol, "utf8mb4_0900_ai_ci"))
		case gen == 4:
			ct = ct.Clause(mysql.ColumnCollate(codeCol, "utf8mb4_general_ci"))
		}
		table = ct
	}
	return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
}

// labelShape is title's and code's type, nullability and collation on
// e as its catalogue prints them; on SQLite, whose catalogue keeps a
// collation only in it, the table's CREATE TABLE text.
func labelShape(t *testing.T, e autoEngine, db *sql.DB, prefix string) []string {
	t.Helper()
	if e.name == render.DialectSQLite {
		var text string
		if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", prefix+"_widgets").Scan(&text); err != nil {
			t.Fatal(err)
		}
		return []string{text}
	}
	var out []string
	for _, column := range []string{"title", "code"} {
		var shape string
		var err error
		if e.name == render.DialectPostgres {
			err = db.QueryRow("SELECT data_type || '(' || character_maximum_length || ') ' || is_nullable || ' ' || coalesce(collation_name, 'default') FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2", prefix+"_widgets", column).Scan(&shape)
		} else {
			err = db.QueryRow("SELECT concat(column_type, ' ', is_nullable, ' ', collation_name) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?", prefix+"_widgets", column).Scan(&shape)
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, column+" "+shape)
	}
	return out
}

// TestVersioned_UpIsAutoForCollatedColumns climbs collatedLabels with Auto
// and with a file per generation and Up, and requires after every step the
// same columns, collations included, the same ledger rows, checksums
// included, and nothing left for Auto: generations 4 and 5 change code's
// declared collation and remove it, which both modes make as one alter
// collation. Before versioned mode stated what
// Auto states, MySQL's MODIFY of title restated utf8mb4_bin under Auto and
// nothing in the file, so the two change rows' checksums differed.
func TestVersioned_UpIsAutoForCollatedColumns(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vk", func(t *testing.T, e autoEngine, autoDB *sql.DB) {
		cfg := autoConfig(e, "vk")
		var shapes, rows [][]string
		for gen := 1; gen <= 5; gen++ {
			if _, err := migrate.Auto(ctx, autoDB, cfg, collatedLabels(e, "vk", gen)); err != nil {
				t.Fatalf("Auto at generation %d: %v", gen, err)
			}
			shapes = append(shapes, labelShape(t, e, autoDB, "vk"))
			rows = append(rows, comparableRows(t, e, autoDB, "vk"))
		}
		wantCollated(t, e, shapes[2])
		wantCodeChanged(t, e, shapes[3], shapes[4])
		db := freshAutoDB(t, e, "vk")
		var dir migrate.Directory
		at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		for gen := 1; gen <= 5; gen++ {
			c := collatedLabels(e, "vk", gen)
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "labels", Now: at.Add(time.Duration(gen) * time.Hour)}, c)
			if err != nil {
				t.Fatalf("Diff at generation %d: %v", gen, err)
			}
			if len(f.Ops) == 0 {
				t.Fatalf("generation %d: Diff wrote no operation", gen)
			}
			dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
			if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, c); err != nil {
				t.Fatalf("Up at generation %d: %v", gen, err)
			}
			if got := labelShape(t, e, db, "vk"); !slices.Equal(got, shapes[gen-1]) {
				t.Fatalf("generation %d: the columns differ:\nversioned %v\nauto      %v", gen, got, shapes[gen-1])
			}
			if got := comparableRows(t, e, db, "vk"); !slices.Equal(got, rows[gen-1]) {
				t.Fatalf("generation %d: the ledgers differ:\nversioned:\n%s\nauto:\n%s", gen, strings.Join(got, "\n"), strings.Join(rows[gen-1], "\n"))
			}
			if err := migrate.Check(ctx, db, cfg, c); err != nil {
				t.Fatalf("generation %d: Auto would still change the versioned database: %v", gen, err)
			}
		}
	})
}

// wantCollated fails unless shape, labelShape's reading of the last
// generation, has each column at the collation its declaration gives it, so
// the parity test cannot pass on two databases that both lost one.
func wantCollated(t *testing.T, e autoEngine, shape []string) {
	t.Helper()
	var want []string
	switch e.name {
	case render.DialectPostgres:
		want = []string{"title character varying(80) NO default", "code character varying(80) NO C"}
	case render.DialectMySQL:
		want = []string{"title varchar(80) NO utf8mb4_bin", "code varchar(80) NO utf8mb4_0900_ai_ci"}
	default:
		if len(shape) != 1 || strings.Count(shape[0], "COLLATE NOCASE") != 1 || !strings.Contains(shape[0], `"code" VARCHAR(80) COLLATE NOCASE NOT NULL`) {
			t.Fatalf("the table after the last generation: %v", shape)
		}
		return
	}
	if !slices.Equal(shape, want) {
		t.Fatalf("the columns after the last generation: %v, want %v", shape, want)
	}
}

// wantCodeChanged fails unless code has the collation generation 4 declares
// in changed and the one a column that states none takes in removed.
func wantCodeChanged(t *testing.T, e autoEngine, changed, removed []string) {
	t.Helper()
	var want []string
	switch e.name {
	case render.DialectPostgres:
		want = []string{"code character varying(80) NO POSIX", "code character varying(80) NO default"}
	case render.DialectMySQL:
		want = []string{"code varchar(80) NO utf8mb4_general_ci", "code varchar(80) NO utf8mb4_bin"}
	default:
		if !strings.Contains(changed[0], `"code" VARCHAR(80) COLLATE RTRIM NOT NULL`) || strings.Contains(removed[0], "COLLATE") {
			t.Fatalf("code after generations 4 and 5: %v, %v", changed, removed)
		}
		return
	}
	if !slices.Contains(changed, want[0]) || !slices.Contains(removed, want[1]) {
		t.Fatalf("code after generations 4 and 5: %v, %v, want %v", changed, removed, want)
	}
}

// TestVersioned_UpRefusesAColumnChangedOutsideTheFiles applies
// collatedLabels' first file, changes a column by hand as an operator
// would, and requires Up to refuse the file that restates it with
// ErrColumnDrifted, leaving the column as it was, where it once reset it in
// silence (measured on MySQL 8.4 and Postgres 17): title's collation (Auto
// restates it; the file cannot), code's declared collation changed to
// another (Auto refuses it), and on MySQL an ON UPDATE CURRENT_TIMESTAMP,
// which no definition models and MODIFY drops (Auto refuses it). SQLite's
// case, a rebuild over a collation given by hand, is
// TestVersioned_SQLiteUpRefusesARebuildDroppingACollation.
func TestVersioned_UpRefusesAColumnChangedOutsideTheFiles(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		engine, name string
		// by is what the operator ran; column the column it changed;
		// want what labelShape reads for it after the refused Up, which
		// applied no file, the NOT NULL one before the refused included.
		by, column, want string
	}{
		{render.DialectMySQL, "title's collation", "ALTER TABLE vd_widgets MODIFY title VARCHAR(40) NULL COLLATE utf8mb4_0900_ai_ci", "title", "title varchar(40) YES utf8mb4_0900_ai_ci"},
		{render.DialectMySQL, "code's declared collation", "ALTER TABLE vd_widgets MODIFY code VARCHAR(40) NULL COLLATE utf8mb4_bin", "code", "code varchar(40) YES utf8mb4_bin"},
		{render.DialectPostgres, "title's collation", `ALTER TABLE vd_widgets ALTER COLUMN title TYPE varchar(40) COLLATE "C"`, "title", "title character varying(40) YES C"},
		{render.DialectPostgres, "code's declared collation", `ALTER TABLE vd_widgets ALTER COLUMN code TYPE varchar(40) COLLATE "POSIX"`, "code", "code character varying(40) YES POSIX"},
	} {
		t.Run(tc.engine+"/"+tc.name, func(t *testing.T) {
			e := autoEngines()[tc.engine]
			db := freshAutoDB(t, e, "vd")
			cfg := autoConfig(e, "vd")
			var dir migrate.Directory
			for gen := 1; gen <= 3; gen++ {
				f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "labels", Now: at.Add(time.Duration(gen) * time.Hour)}, collatedLabels(e, "vd", gen))
				if err != nil {
					t.Fatalf("Diff at generation %d: %v", gen, err)
				}
				dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
			}
			first := migrate.Directory{Engine: dir.Engine, Files: dir.Files[:1]}
			if _, err := migrate.Up(ctx, db, cfg, first, migrate.UpOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tc.by); err != nil {
				t.Fatal(err)
			}
			// Postgres's NOT NULL leaves the collation alone and would pass;
			// its type change, a file later, restates the column and is
			// refused. MySQL's MODIFY restates it at the NOT NULL already.
			_, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{})
			if !errors.Is(err, migrate.ErrColumnDrifted) || !strings.Contains(err.Error(), `column "`+tc.column+`"`) {
				t.Fatalf("Up over a column changed by hand: %v, want ErrColumnDrifted naming %s", err, tc.column)
			}
			if got := labelShape(t, e, db, "vd"); !slices.Contains(got, tc.want) {
				t.Fatalf("after the refusal the columns are %v, want %q kept", got, tc.want)
			}
		})
	}
	t.Run("mysql/an attribute no definition models", func(t *testing.T) {
		e := autoEngines()[render.DialectMySQL]
		db := freshAutoDB(t, e, "vu")
		cfg := autoConfig(e, "vu")
		w := widgetsT("vu")
		id := sqlb.Col[int64](w, "id")
		touched := func(gen int) migrate.Contribution {
			var c ddl.ColumnSpec = ddl.Column(sqlb.Col[*time.Time](w, "touched")).As(ddl.RawType[*time.Time]("DATETIME"))
			if gen == 2 {
				c = ddl.Column(sqlb.Col[time.Time](w, "touched")).As(ddl.RawType[time.Time]("DATETIME"))
			}
			return migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{mysql.CreateTable(w).Column(ddl.Column(id), c).Clause(mysql.PrimaryKey(id))}}
		}
		dir := migrate.Directory{Engine: migrate.EngineMySQL}
		for gen := 1; gen <= 2; gen++ {
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "touched", Now: at.Add(time.Duration(gen) * time.Hour)}, touched(gen))
			if err != nil {
				t.Fatal(err)
			}
			dir.Files = append(slices.Clone(dir.Files), f)
		}
		if _, err := migrate.Up(ctx, db, cfg, migrate.Directory{Engine: dir.Engine, Files: dir.Files[:1]}, migrate.UpOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("ALTER TABLE vu_widgets MODIFY touched DATETIME NULL ON UPDATE CURRENT_TIMESTAMP"); err != nil {
			t.Fatal(err)
		}
		_, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{})
		if !errors.Is(err, migrate.ErrColumnDrifted) || !strings.Contains(err.Error(), "on update CURRENT_TIMESTAMP") {
			t.Fatalf("Up over an ON UPDATE added by hand: %v, want ErrColumnDrifted naming it", err)
		}
		var extra, nullable string
		if err := db.QueryRow("SELECT extra, is_nullable FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'vu_widgets' AND column_name = 'touched'").Scan(&extra, &nullable); err != nil {
			t.Fatal(err)
		}
		if extra != "on update CURRENT_TIMESTAMP" || nullable != "YES" {
			t.Fatalf("after the refusal: extra %q, nullable %s", extra, nullable)
		}
	})
}
