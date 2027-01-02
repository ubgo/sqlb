package enginetest

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/contrib/migrate/cli"
	"github.com/ubgo/sqlb/ddl"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	"github.com/ubgo/sqlb/render"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// Versioned mode on every engine: a ladder of generations that makes most
// change kinds (a column added, an index and a check added, a column
// renamed, an index and a column dropped), a statement and a Go step, applied
// to one database by Auto and to another by Diff's files and Up, must leave
// the same tables, the same ledger rows (file rows aside) and nothing for
// Auto to do on the versioned one, so switching modes needs nothing.

// ladderSteps counts the Go step's runs, to prove Up runs it from the
// contribution.
var ladderSteps int

// ladder is the widgets and orders owners under prefix at gen on e:
//
//	1 widgets (id, name, index by name), orders referencing it
//	2 + color (nullable), a Once statement painting it
//	3 + an index on color, a check that name is not empty, a Go step
//	4 color renamed colour
//	5 the index on colour retired
//	6 colour retired (its rename hint goes with it)
//
// and acme/notes, whose table is renamed at 4.
func ladder(e autoEngine, prefix string, gen int) []migrate.Contribution {
	w := widgetsT(prefix)
	id, name := sqlb.Col[int64](w, "id"), sqlb.Col[string](w, "name")
	colorName := "color"
	if gen >= 4 {
		colorName = "colour"
	}
	color := sqlb.Col[*string](w, colorName)
	cols := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(name)}
	if e.name == render.DialectMySQL {
		cols[1] = ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))
	}
	if gen >= 2 && gen < 6 {
		c := ddl.Column(color)
		if e.name == render.DialectMySQL {
			c = c.As(ddl.RawType[*string]("VARCHAR(40)"))
		}
		cols = append(cols, c)
	}
	byName, byColor := prefix+"_widgets_by_name", prefix+"_widgets_by_color"
	check := ddl.Check(ddl.TableConstraint{Table: w, Name: prefix + "_widgets_name_ok"}, sqlb.NotEq(name, ""))
	var table migrate.Table
	switch e.name {
	case render.DialectPostgres:
		ct := pg.CreateTable(w).Columns(cols).Clause(pg.PrimaryKey(id)).Index(pg.CreateIndex(pg.Index{Name: byName}, w).OnColumns(name))
		if gen >= 3 {
			ct = ct.Constraint(check)
		}
		if gen == 3 || gen == 4 {
			ct = ct.Index(pg.CreateIndex(pg.Index{Name: byColor}, w).OnColumns(color))
		}
		table = ct
	case render.DialectSQLite:
		ct := sqliteddl.CreateTable(w).Columns(cols).Clause(sqliteddl.PrimaryKey(id)).Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: byName}, w).OnColumns(name))
		if gen >= 3 {
			ct = ct.Constraint(check)
		}
		if gen == 3 || gen == 4 {
			ct = ct.Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: byColor}, w).OnColumns(color))
		}
		table = ct
	default:
		ct := mysql.CreateTable(w).Columns(cols).Clause(mysql.PrimaryKey(id)).Index(mysql.CreateIndex(mysql.Index{Name: byName}, w).OnColumns(name))
		if gen >= 3 {
			ct = ct.Constraint(check)
		}
		if gen == 3 || gen == 4 {
			ct = ct.Index(mysql.CreateIndex(mysql.Index{Name: byColor}, w).OnColumns(color))
		}
		table = ct
	}
	widgets := migrate.Contribution{Owner: "acme/widgets", Generation: gen, Tables: []migrate.Table{table}}
	if gen >= 2 {
		q := e.d.QuoteIdent
		paint := "UPDATE " + q(w.Name) + " SET " + q("color") + " = 'red' WHERE " + q("color") + " IS NULL"
		widgets.Statements = append(widgets.Statements, migrate.Once("paint",
			migrate.Raw(migrate.EnginePostgres, migrate.RawSQL(paint)), migrate.Raw(migrate.EngineSQLite, migrate.RawSQL(paint)), migrate.Raw(migrate.EngineMySQL, migrate.RawSQL(paint))).Idempotent())
	}
	if gen >= 3 {
		widgets.Statements = append(widgets.Statements, migrate.Step("count", 1, func(ctx context.Context, tx sqlb.DBTX) error {
			ladderSteps++
			_, err := tx.ExecContext(ctx, "SELECT 1")
			return err
		}))
	}
	if gen == 4 || gen == 5 {
		widgets.Renames = []migrate.Rename{migrate.RenameColumn(color, "color")}
	}
	if gen >= 5 {
		widgets.Retired = append(widgets.Retired, migrate.RetireIndex(w, byColor))
	}
	if gen >= 6 {
		widgets.Retired = append(widgets.Retired, migrate.RetireColumn(w, "colour"))
	}
	return []migrate.Contribution{widgets, ordersAt(e, prefix), notesAt(e, prefix, gen)}
}

// notesAt is acme/notes under prefix: prefix_notes (id), renamed
// prefix_memos from the ladder's generation 4, its own generation 2, so a
// table rename (and on Postgres its key's) is planned from a folded state.
func notesAt(e autoEngine, prefix string, ladderGen int) migrate.Contribution {
	t, gen := sqlb.Table{Name: prefix + "_notes"}, 1
	if ladderGen >= 4 {
		t, gen = sqlb.Table{Name: prefix + "_memos"}, 2
	}
	id := sqlb.Col[int64](t, "id")
	var table migrate.Table
	switch e.name {
	case render.DialectPostgres:
		table = pg.CreateTable(t).Column(ddl.Column(id)).Clause(pg.PrimaryKey(id))
	case render.DialectSQLite:
		table = sqliteddl.CreateTable(t).Column(ddl.Column(id)).Clause(sqliteddl.PrimaryKey(id))
	default:
		table = mysql.CreateTable(t).Column(ddl.Column(id)).Clause(mysql.PrimaryKey(id))
	}
	c := migrate.Contribution{Owner: "acme/notes", Generation: gen, Tables: []migrate.Table{table}}
	if ladderGen >= 4 {
		c.Renames = []migrate.Rename{migrate.RenameTable(t, prefix+"_notes")}
	}
	return c
}

// dropMemos drops prefix_memos, which freshAutoDB does not know, now and
// when the test ends.
func dropMemos(t *testing.T, e autoEngine, db *sql.DB, prefix string) {
	drop := func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent(prefix+"_memos")) }
	drop()
	t.Cleanup(drop)
}

// ladderConfig is a run on e under prefix that may drop what is retired.
func ladderConfig(e autoEngine, prefix string) migrate.Config {
	cfg := autoConfig(e, prefix)
	cfg.AllowDrop = true
	return cfg
}

// seq matches a ledger row's sequence in its name.
var seqInName = regexp.MustCompile(`^(change|state)/[0-9]+$`)

// comparableRows is prefix's ledger as ledgerRows reads it with each row's
// checksum, file rows left out and each change and state row's sequence
// dropped from its name, which file rows move: what Auto and Up must write
// alike.
func comparableRows(t *testing.T, e autoEngine, db *sql.DB, prefix string) []string {
	t.Helper()
	var out []string
	sums := ledgerChecksums(t, e, db, prefix)
	for i, r := range ledgerRows(t, e, db, prefix) {
		f := strings.SplitN(r, " ", 6)
		if f[2] == string(migrate.RowFile) {
			continue
		}
		f[2] += " " + sums[i]
		if seqInName.MatchString(f[1]) {
			f[1], _, _ = strings.Cut(f[1], "/")
		}
		// A drop's detail ends with the table's row estimate, which only a
		// catalogue read gives; a type change's or a default's quotes the
		// live value as the plan read it, the catalogue's printing under
		// Auto (character varying(40), 'red'::text) and the declaration's
		// under Up, which reads no database (V10). Neither is read back by
		// anything; the statements and checksums are compared whole.
		for _, estimate := range []string{"; the table holds ", "; about ", "; no row estimate", "; type: live ", "default: live "} {
			if at := strings.Index(f[len(f)-1], estimate); at >= 0 {
				f[len(f)-1] = f[len(f)-1][:at]
			}
		}
		out = append(out, strings.Join(f, " "))
	}
	return out
}

// ledgerChecksums is every row's checksum, in ledgerRows's order.
func ledgerChecksums(t *testing.T, e autoEngine, db *sql.DB, prefix string) []string {
	t.Helper()
	q := e.d.QuoteIdent
	rows, err := db.Query("SELECT " + q("checksum") + " FROM " + q(prefix+"_ledger") + " ORDER BY coalesce(" + q("seq") + ", 0), " + q("name"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var sum string
		if err := rows.Scan(&sum); err != nil {
			t.Fatal(err)
		}
		out = append(out, sum)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// fileRows is prefix's ledger's file rows.
func fileRows(t *testing.T, e autoEngine, db *sql.DB, prefix string) []string {
	t.Helper()
	var out []string
	for _, r := range ledgerRows(t, e, db, prefix) {
		if strings.SplitN(r, " ", 4)[2] == string(migrate.RowFile) {
			out = append(out, r)
		}
	}
	return out
}

// widgetsShape is every column of prefix_widgets as columnShape reads it,
// and which tables exist.
func widgetsShape(t *testing.T, e autoEngine, db *sql.DB, prefix string) []string {
	t.Helper()
	var out []string
	for _, c := range []string{"id", "name", "color", "colour"} {
		out = append(out, c+"="+columnShape(t, e, db, prefix+"_widgets", c))
	}
	for _, table := range []string{"_notes", "_memos"} {
		out = append(out, table+"="+strconv.FormatBool(tableExists(t, e, db, prefix+table)))
	}
	return out
}

// TestVersioned_UpIsAuto climbs the ladder on each engine twice, once with
// Auto and once with a file per generation and Up, and requires the two
// databases to agree after every step: the columns, the ledger rows, and
// nothing for Auto, PlanDB or CheckFiles to do on the versioned one.
func TestVersioned_UpIsAuto(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "va", func(t *testing.T, e autoEngine, autoDB *sql.DB) {
		cfg := ladderConfig(e, "va")
		dropMemos(t, e, autoDB, "va")
		var shapes [][]string
		var rows [][]string
		for gen := 1; gen <= 6; gen++ {
			if _, err := migrate.Auto(ctx, autoDB, cfg, ladder(e, "va", gen)...); err != nil {
				t.Fatalf("Auto at generation %d: %v", gen, err)
			}
			shapes = append(shapes, widgetsShape(t, e, autoDB, "va"))
			rows = append(rows, comparableRows(t, e, autoDB, "va"))
		}
		ladderSteps = 0
		db := freshAutoDB(t, e, "va")
		dropMemos(t, e, db, "va")
		var dir migrate.Directory
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		for gen := 1; gen <= 6; gen++ {
			cs := ladder(e, "va", gen)
			f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "gen" + string(rune('0'+gen)), Now: at.Add(time.Duration(gen) * time.Hour)}, cs...)
			if err != nil {
				t.Fatalf("Diff at generation %d: %v", gen, err)
			}
			if len(f.Ops) == 0 {
				t.Fatalf("generation %d: Diff wrote no operation", gen)
			}
			dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: append(slices.Clone(dir.Files), f)}
			if err := migrate.CheckFiles(ctx, cfg, dir, dir.Sum(), cs...); err != nil {
				t.Fatalf("CheckFiles at generation %d: %v", gen, err)
			}
			res, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...)
			if err != nil {
				t.Fatalf("Up at generation %d: %v", gen, err)
			}
			if len(res.Applied) != 1 || res.Applied[0] != f.Version+"_"+f.Name {
				t.Fatalf("generation %d: Up applied %v", gen, res.Applied)
			}
			if got := widgetsShape(t, e, db, "va"); !slices.Equal(got, shapes[gen-1]) {
				t.Fatalf("generation %d: the columns differ:\nversioned %v\nauto      %v", gen, got, shapes[gen-1])
			}
			if got := comparableRows(t, e, db, "va"); !slices.Equal(got, rows[gen-1]) {
				t.Fatalf("generation %d: the ledgers differ:\nversioned:\n%s\nauto:\n%s", gen, strings.Join(got, "\n"), strings.Join(rows[gen-1], "\n"))
			}
			if err := migrate.Check(ctx, db, cfg, cs...); err != nil {
				t.Fatalf("generation %d: Auto would still change the versioned database: %v", gen, err)
			}
			again, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...)
			if err != nil || len(again.Applied) != 0 {
				t.Fatalf("generation %d: a second Up applied %v (%v)", gen, again.Applied, err)
			}
		}
		if ladderSteps != 1 {
			t.Fatalf("the Go step ran %d times under Up, want once", ladderSteps)
		}
		// Back to auto mode: the next generation's Auto on the versioned
		// database finds the same nothing it finds on the auto one.
		if res, err := migrate.Auto(ctx, db, cfg, ladder(e, "va", 6)...); err != nil || len(res.Applied) != 0 {
			t.Fatalf("Auto after Up: %v (%v)", res.Applied, err)
		}
		// The ledger holds one complete file row per file.
		files := fileRows(t, e, db, "va")
		for _, r := range files {
			if !strings.Contains(r, "operations") || strings.Contains(r, "recorded") {
				t.Fatalf("a file row: %s", r)
			}
		}
		if len(files) != 6 {
			t.Fatalf("%d file rows, want 6: %v", len(files), files)
		}
	})
}

// TestVersioned_OutOfOrder applies a directory, then adds a file older than
// its newest, as a merged branch brings one: Up refuses it with
// ErrOutOfOrder, applies it with AllowOutOfOrder, and a changed applied file
// is ErrChecksumMismatch.
func TestVersioned_OutOfOrder(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vo", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "vo")
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		first, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "widgets", Now: at}, widgetsAt(e, "vo", 1))
		if err != nil {
			t.Fatal(err)
		}
		base := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{first}}
		// Branch one adds orders at 12:00; branch two adds color at 11:00
		// and is merged after branch one was applied.
		orders, err := migrate.Diff(ctx, cfg, base, migrate.DiffOptions{Name: "orders", Now: at.Add(2 * time.Hour)}, widgetsAt(e, "vo", 1), ordersAt(e, "vo"))
		if err != nil {
			t.Fatal(err)
		}
		color, err := migrate.Diff(ctx, cfg, base, migrate.DiffOptions{Name: "color", Now: at.Add(time.Hour)}, widgetsAt(e, "vo", 2, colorColumn("vo")))
		if err != nil {
			t.Fatal(err)
		}
		applied := migrate.Directory{Engine: base.Engine, Files: []migrate.File{first, orders}}
		all := []migrate.Contribution{widgetsAt(e, "vo", 2, colorColumn("vo")), ordersAt(e, "vo")}
		if _, err := migrate.Up(ctx, db, cfg, applied, migrate.UpOptions{}); err != nil {
			t.Fatal(err)
		}
		merged := migrate.Directory{Engine: base.Engine, Files: []migrate.File{first, color, orders}}
		if _, err := migrate.Up(ctx, db, cfg, merged, migrate.UpOptions{}, all...); !errors.Is(err, migrate.ErrOutOfOrder) {
			t.Fatalf("Up with an older file pending: %v, want ErrOutOfOrder", err)
		}
		if columnShape(t, e, db, "vo_widgets", "color") != "" {
			t.Fatal("the refused file ran")
		}
		res, err := migrate.Up(ctx, db, cfg, merged, migrate.UpOptions{AllowOutOfOrder: true}, all...)
		if err != nil || !slices.Equal(res.Applied, []string{color.Version + "_color"}) {
			t.Fatalf("Up allowing it: %v (%v)", res.Applied, err)
		}
		edited := migrate.Directory{Engine: base.Engine, Files: slices.Clone(merged.Files)}
		edited.Files[0].Ops = slices.Clone(edited.Files[0].Ops)
		edited.Files[0].Ops[0].Detail += " (edited)"
		if _, err := migrate.Up(ctx, db, cfg, edited, migrate.UpOptions{}); !errors.Is(err, migrate.ErrChecksumMismatch) {
			t.Fatalf("Up with an applied file edited: %v, want ErrChecksumMismatch", err)
		}
		if _, err := migrate.Up(ctx, db, cfg, base, migrate.UpOptions{}); !errors.Is(err, migrate.ErrNewerDatabase) {
			t.Fatalf("Up with a directory missing applied files: %v, want ErrNewerDatabase", err)
		}
	})
}

// TestVersioned_TwoBranchesMerge: two branches each add a file changing
// widgets from the same directory; merged, CheckFiles fails until the second
// branch's file is rebased, and a database that applied the first branch's
// file then applies the rebased one.
func TestVersioned_TwoBranchesMerge(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vm", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "vm")
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		size := ddl.Column(sqlb.Col[*int64](widgetsT("vm"), "size"))
		first, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "widgets", Now: at}, widgetsAt(e, "vm", 1))
		if err != nil {
			t.Fatal(err)
		}
		base := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{first}}
		color, err := migrate.Diff(ctx, cfg, base, migrate.DiffOptions{Name: "color", Now: at.Add(time.Hour)}, widgetsAt(e, "vm", 2, colorColumn("vm")))
		if err != nil {
			t.Fatal(err)
		}
		sized, err := migrate.Diff(ctx, cfg, base, migrate.DiffOptions{Name: "size", Now: at.Add(2 * time.Hour)}, widgetsAt(e, "vm", 2, size))
		if err != nil {
			t.Fatal(err)
		}
		mainDir := migrate.Directory{Engine: base.Engine, Files: []migrate.File{first, color}}
		if _, err := migrate.Up(ctx, db, cfg, mainDir, migrate.UpOptions{}); err != nil {
			t.Fatal(err)
		}
		both := widgetsAt(e, "vm", 3, colorColumn("vm"), size)
		merged := migrate.Directory{Engine: base.Engine, Files: []migrate.File{first, color, sized}}
		if err := migrate.CheckFiles(ctx, cfg, merged, merged.Sum(), both); !errors.Is(err, migrate.ErrPending) {
			t.Fatalf("CheckFiles on the merge before the rebase: %v, want ErrPending", err)
		}
		rebased, err := migrate.Rebase(ctx, cfg, merged, sized.Version, migrate.DiffOptions{Now: at.Add(3 * time.Hour)}, both)
		if err != nil {
			t.Fatal(err)
		}
		mended := migrate.Directory{Engine: base.Engine, Files: []migrate.File{first, color, rebased}}
		if err := migrate.CheckFiles(ctx, cfg, mended, mended.Sum(), both); err != nil {
			t.Fatal(err)
		}
		if _, err := migrate.Up(ctx, db, cfg, mended, migrate.UpOptions{}, both); err != nil {
			t.Fatal(err)
		}
		if columnShape(t, e, db, "vm_widgets", "size") == "" || columnShape(t, e, db, "vm_widgets", "color") == "" {
			t.Fatal("the merged columns are not both there")
		}
	})
}

// TestVersioned_BaselineAndNotClean: a database Auto brought to generation 1
// records the baseline file without running it and applies the next file; a
// fresh database runs the baseline; a database with the tables and no
// matching ledger is ErrNotClean until UpOptions.Baseline records the file.
func TestVersioned_BaselineAndNotClean(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vb", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "vb")
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		gen1 := []migrate.Contribution{widgetsAt(e, "vb", 1), ordersAt(e, "vb")}
		gen2 := []migrate.Contribution{widgetsAt(e, "vb", 2, colorColumn("vb")), ordersAt(e, "vb")}
		if _, err := migrate.Auto(ctx, db, cfg, gen1...); err != nil {
			t.Fatal(err)
		}
		initial, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "initial", Now: at, Baseline: true}, gen1...)
		if err != nil {
			t.Fatal(err)
		}
		dir := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{initial}}
		res, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, gen1...)
		if err != nil || len(res.Recorded) != 1 || len(res.Applied) != 0 {
			t.Fatalf("Up of the baseline on an Auto database: recorded %v applied %v (%v)", res.Recorded, res.Applied, err)
		}
		next, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "color", Now: at.Add(time.Hour)}, gen2...)
		if err != nil {
			t.Fatal(err)
		}
		dir.Files = append(dir.Files, next)
		if res, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, gen2...); err != nil || len(res.Applied) != 1 {
			t.Fatalf("Up of the next file: %v (%v)", res.Applied, err)
		}
		fresh := freshAutoDB(t, e, "vb")
		if res, err := migrate.Up(ctx, fresh, cfg, dir, migrate.UpOptions{}, gen2...); err != nil || len(res.Applied) != 2 {
			t.Fatalf("Up on a fresh database: %v (%v)", res.Applied, err)
		}
		// Tables made by hand with a ledger that records nothing.
		byHand := freshAutoDB(t, e, "vb")
		other := cfg
		other.Ledger.Table = "vb_notes"
		if _, err := migrate.Auto(ctx, byHand, other, gen1...); err != nil {
			t.Fatal(err)
		}
		_, _ = byHand.Exec("DROP TABLE " + e.d.QuoteIdent("vb_notes"))
		plain := migrate.Directory{Engine: dir.Engine, Files: []migrate.File{plainCopy(initial), next}}
		if _, err := migrate.Up(ctx, byHand, cfg, plain, migrate.UpOptions{}, gen2...); !errors.Is(err, migrate.ErrNotClean) {
			t.Fatalf("Up on tables made elsewhere: %v, want ErrNotClean", err)
		}
		res, err = migrate.Up(ctx, byHand, cfg, plain, migrate.UpOptions{Baseline: initial.Version}, gen2...)
		if err != nil || len(res.Recorded) != 1 || len(res.Applied) != 1 {
			t.Fatalf("Up with UpOptions.Baseline: recorded %v applied %v (%v)", res.Recorded, res.Applied, err)
		}
	})
}

// plainCopy is f as an ordinary file rather than a baseline.
func plainCopy(f migrate.File) migrate.File {
	f.Baseline = false
	return f
}

// TestVersioned_ResumesAfterAFailedOperation: a file adding a column with a
// default and a unique index over it stops at the index, whose data check finds
// the default twice and cannot be asked before the column is there; the column
// and its file row stay recorded (1 of 3), and once the duplicates are gone Up
// resumes at the index.
func TestVersioned_ResumesAfterAFailedOperation(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vr", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := autoConfig(e, "vr")
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		w := widgetsT("vr")
		first, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "widgets", Now: at}, widgetsAt(e, "vr", 1))
		if err != nil {
			t.Fatal(err)
		}
		dir := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{first}}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); err != nil {
			t.Fatal(err)
		}
		q := e.d.QuoteIdent
		if _, err := db.Exec("INSERT INTO " + q(w.Name) + " (" + q("id") + ", " + q("name") + ") VALUES (1, 'a'), (2, 'b')"); err != nil {
			t.Fatal(err)
		}
		gen2 := widgetsAt(e, "vr", 2, textCol(e, "vr", "color", "red"))
		var unique migrate.Table
		color := sqlb.Col[string](w, "color")
		switch e.name {
		case render.DialectPostgres:
			unique = gen2.Tables[0].(*ddl.CreateTableReady[pg.Dialect]).Index(pg.CreateIndex(pg.Index{Name: "vr_color_key"}, w).Unique().OnColumns(color))
		case render.DialectSQLite:
			unique = gen2.Tables[0].(*ddl.CreateTableReady[sqliteddl.Dialect]).Index(sqliteddl.CreateIndex(sqliteddl.Index{Name: "vr_color_key"}, w).Unique().OnColumns(color))
		default:
			unique = gen2.Tables[0].(*ddl.CreateTableReady[mysql.Dialect]).Index(mysql.CreateIndex(mysql.Index{Name: "vr_color_key"}, w).Unique().OnColumns(color))
		}
		gen2.Tables[0] = unique
		next, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "unique_color", Now: at.Add(time.Hour)}, gen2)
		if err != nil {
			t.Fatal(err)
		}
		if len(next.Ops) != 3 || next.Ops[0].Kind != migrate.ChangeAddColumn || next.Ops[1].Kind != migrate.ChangeAddIndex || len(next.Ops[1].Checks) != 1 {
			t.Fatalf("the file: %+v", next.Ops)
		}
		dir.Files = append(dir.Files, next)
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, gen2); !errors.Is(err, migrate.ErrDuplicateKeys) {
			t.Fatalf("Up over duplicates: %v, want ErrDuplicateKeys", err)
		}
		if columnShape(t, e, db, "vr_widgets", "color") == "" {
			t.Fatal("the column added before the refused index is gone")
		}
		var progress string
		for _, r := range fileRows(t, e, db, "vr") {
			if strings.Contains(r, next.Version) {
				progress = r
			}
		}
		if !strings.Contains(progress, ": 1 of 3 operations") {
			t.Fatalf("the file row: %q", progress)
		}
		if _, err := db.Exec("DELETE FROM " + q(w.Name) + " WHERE " + q("id") + " = 2"); err != nil {
			t.Fatal(err)
		}
		res, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, gen2)
		if err != nil || len(res.Changes) != 1 || res.Changes[0].Kind != migrate.ChangeAddIndex {
			t.Fatalf("Up resumed: %+v (%v)", res.Changes, err)
		}
	})
}

// libraryMigrations is acme/lib under prefix: one hand-written migration
// creating items (id, name), and the definition of items, with a note column
// when withNote, which the migration does not make.
func libraryMigrations(e autoEngine, prefix string, withNote bool) migrate.Contribution {
	items := sqlb.Table{Name: prefix + "_items"}
	q := e.d.QuoteIdent
	text, bigint := "text", "bigint"
	switch e.name {
	case render.DialectMySQL:
		text = "VARCHAR(100)"
	case render.DialectSQLite:
		bigint = "INTEGER"
	}
	create := "CREATE TABLE " + q(items.Name) + " (" + q("id") + " " + bigint + " NOT NULL, " + q("name") + " " + text + " NOT NULL, PRIMARY KEY (" + q("id") + "))"
	id, name := sqlb.Col[int64](items, "id"), sqlb.Col[string](items, "name")
	cols := []ddl.ColumnSpec{ddl.Column(id), ddl.Column(name)}
	if e.name == render.DialectMySQL {
		cols[1] = ddl.Column(name).As(ddl.RawType[string]("VARCHAR(100)"))
	}
	if withNote {
		cols = append(cols, ddl.Column(sqlb.Col[*string](items, "note")))
	}
	var table migrate.Table
	switch e.name {
	case render.DialectPostgres:
		table = pg.CreateTable(items).Columns(cols).Clause(pg.PrimaryKey(id))
	case render.DialectSQLite:
		table = sqliteddl.CreateTable(items).Columns(cols).Clause(sqliteddl.PrimaryKey(id))
	default:
		table = mysql.CreateTable(items).Columns(cols).Clause(mysql.PrimaryKey(id))
	}
	return migrate.Contribution{Owner: "acme/lib", Generation: 1, Tables: []migrate.Table{table},
		Migrations: []migrate.Migration{{Name: "0001_items", Script: ddl.Script{{SQL: create, Transactional: true}}}}}
}

// TestVersioned_CopiesALibrarysMigrations: Diff copies a library's
// hand-written migration into the application's file, with its owner and
// name, and plans nothing more for tables the migration makes; Up writes the
// rows Auto writes. A definition the migration does not make is caught by
// Up's check once every file ran, and is ErrPending.
func TestVersioned_CopiesALibrarysMigrations(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vl", func(t *testing.T, e autoEngine, autoDB *sql.DB) {
		_, _ = autoDB.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent("vl_items"))
		t.Cleanup(func() { _, _ = autoDB.Exec("DROP TABLE IF EXISTS " + e.d.QuoteIdent("vl_items")) })
		cfg := autoConfig(e, "vl")
		lib := libraryMigrations(e, "vl", false)
		if _, err := migrate.Auto(ctx, autoDB, cfg, lib); err != nil {
			t.Fatal(err)
		}
		want := comparableRows(t, e, autoDB, "vl")
		_, _ = autoDB.Exec("DROP TABLE " + e.d.QuoteIdent("vl_items"))
		db := freshAutoDB(t, e, "vl")
		f, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "lib", Now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}, lib)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Ops) != 2 || f.Ops[0].Row != migrate.RowMigration || f.Ops[0].Owner != "acme/lib" || f.Ops[0].Name != "0001_items" || f.Ops[1].Row != migrate.RowState {
			t.Fatalf("the file: %+v", f.Ops)
		}
		dir := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{f}}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, lib); err != nil {
			t.Fatal(err)
		}
		if got := comparableRows(t, e, db, "vl"); !slices.Equal(got, want) {
			t.Fatalf("the ledgers differ:\nversioned:\n%s\nauto:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		_, _ = db.Exec("DROP TABLE " + e.d.QuoteIdent("vl_items"))
		_, _ = db.Exec("DROP TABLE " + e.d.QuoteIdent("vl_ledger"))
		noted := libraryMigrations(e, "vl", true)
		g, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "lib", Now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}, noted)
		if err != nil {
			t.Fatal(err)
		}
		dir = migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{g}}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, noted); !errors.Is(err, migrate.ErrPending) || !strings.Contains(err.Error(), `column "note"`) {
			t.Fatalf("Up with a definition the migration does not make: %v, want ErrPending naming note", err)
		}
	})
}

// TestVersioned_UpNeedsTheStepsFunction: a file holding a Go step is refused,
// the step named, before its first operation when Up is given no contribution
// registering it, and applies once it is.
func TestVersioned_UpNeedsTheStepsFunction(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vs", func(t *testing.T, e autoEngine, db *sql.DB) {
		cfg := ladderConfig(e, "vs")
		dropMemos(t, e, db, "vs")
		cs := ladder(e, "vs", 3)
		f, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "all", Now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}, cs...)
		if err != nil {
			t.Fatal(err)
		}
		dir := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{f}}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}); err == nil || !strings.Contains(err.Error(), `step "count"`) {
			t.Fatalf("Up without the contributions: %v, want the step named", err)
		}
		if tableExists(t, e, db, "vs_widgets") {
			t.Fatal("the operations before the step were applied")
		}
		if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, cs...); err != nil {
			t.Fatal(err)
		}
	})
}

// TestCLI_UpOnEveryEngine runs `migrate up` as an application's binary does:
// the files a database lacks applied and named, then nothing to apply, and
// a --baseline naming no file refused before the database changes.
func TestCLI_UpOnEveryEngine(t *testing.T) {
	ctx := context.Background()
	eachAutoEngine(t, "vc", func(t *testing.T, e autoEngine, _ *sql.DB) {
		driver, url := cliDatabase(t, e)
		cfg := autoConfig(e, "vc")
		cs := []migrate.Contribution{widgetsAt(e, "vc", 2, colorColumn("vc")), ordersAt(e, "vc")}
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		first, err := migrate.Diff(ctx, cfg, migrate.Directory{}, migrate.DiffOptions{Name: "initial", Now: at}, widgetsAt(e, "vc", 1), ordersAt(e, "vc"))
		if err != nil {
			t.Fatal(err)
		}
		dir := migrate.Directory{Engine: migrate.Engine(e.name), Files: []migrate.File{first}}
		second, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "color", Now: at.Add(time.Hour)}, cs...)
		if err != nil {
			t.Fatal(err)
		}
		dir.Files = append(dir.Files, second)
		run := func(args ...string) (int, string) {
			var out bytes.Buffer
			code := cli.Main(ctx, append(args, "--url", url), cli.Config{
				Open:          func(url string) (*sql.DB, error) { return sql.Open(driver, url) },
				Contributions: cs, Migrate: cfg, Migrations: &dir, Stdout: &out, Stderr: &out,
			})
			return code, out.String()
		}
		if code, out := run("up", "--baseline", "19990101000000"); code != cli.ExitRefused || !strings.Contains(out, "version of no file") {
			t.Fatalf("up --baseline naming no file: exit %d: %s", code, out)
		}
		want := "applied " + first.Version + "_initial\napplied " + second.Version + "_color\n"
		if code, out := run("up"); code != cli.ExitOK || out != want {
			t.Fatalf("up: exit %d:\n%s\nwant:\n%s", code, out, want)
		}
		if code, out := run("up"); code != cli.ExitOK || out != "nothing to apply\n" {
			t.Fatalf("up again: exit %d: %s", code, out)
		}
	})
}

// TestVersioned_EnumsAsAuto_Postgres: a native enum created with the table
// that uses it, then a label added between two, written as files and applied
// with Up, leaves the labels, the ledger and nothing for Auto, as Auto does
// on a database of its own.
func TestVersioned_EnumsAsAuto_Postgres(t *testing.T) {
	ctx := context.Background()
	e := autoEngines()[render.DialectPostgres]
	gens := [][]widgetState{{"draft", "live"}, {"draft", "review", "live"}}
	run := func(t *testing.T, versioned bool) ([]string, [][]string) {
		db := freshAutoDB(t, e, "ve")
		dropEnumsAfter(t, db, "ve", "")
		cfg := autoConfig(e, "ve")
		var dir migrate.Directory
		var labels [][]string
		at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
		for i, ls := range gens {
			c := enumWidgets("ve", "", i+1, "draft", ls)
			if !versioned {
				if _, err := migrate.Auto(ctx, db, cfg, c); err != nil {
					t.Fatal(err)
				}
			} else {
				f, err := migrate.Diff(ctx, cfg, dir, migrate.DiffOptions{Name: "states", Now: at.Add(time.Duration(i) * time.Hour)}, c)
				if err != nil {
					t.Fatal(err)
				}
				dir = migrate.Directory{Engine: migrate.EnginePostgres, Files: append(slices.Clone(dir.Files), f)}
				if err := migrate.CheckFiles(ctx, cfg, dir, dir.Sum(), c); err != nil {
					t.Fatal(err)
				}
				if _, err := migrate.Up(ctx, db, cfg, dir, migrate.UpOptions{}, c); err != nil {
					t.Fatal(err)
				}
			}
			labels = append(labels, liveLabels(t, db, `"ve_state"`))
		}
		return comparableRows(t, e, db, "ve"), labels
	}
	t.Run("postgres", func(t *testing.T) {
		autoRows, autoLabels := run(t, false)
		rows, labels := run(t, true)
		if !slices.EqualFunc(labels, autoLabels, slices.Equal[[]string]) || !slices.Equal(labels[1], []string{"draft", "review", "live"}) {
			t.Fatalf("labels: versioned %v, auto %v", labels, autoLabels)
		}
		if !slices.Equal(rows, autoRows) {
			t.Fatalf("the ledgers differ:\nversioned:\n%s\nauto:\n%s", strings.Join(rows, "\n"), strings.Join(autoRows, "\n"))
		}
	})
}
