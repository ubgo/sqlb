package migrate

import (
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/render"
)

// guarded is one statement of the ledger's script as the golden pins it: its
// text and the SkipIf query that makes it a no-op when its column is there.
type guarded struct{ sql, skipIf string }

// TestCreateLedger_IsTheLedgerAtItsCurrentShapeOnEveryEngine pins, byte for
// byte, what every start runs before it reads the ledger: CREATE TABLE IF NOT
// EXISTS with every column, then one guarded ADD COLUMN per column added
// since the first release, in the order they were added. The shape is fixed
// once, because every release deployed against a database reads it; a change
// to this golden is a change to what every installed ledger becomes. MySQL's
// state and detail are MEDIUMTEXT, since its text spelling, VARCHAR(255),
// cannot hold an owner's encoded state. Every engine guards each ADD COLUMN
// with a catalogue query as SkipIf, so a start on a ledger at its shape runs
// no ALTER TABLE; Postgres also keeps its own IF NOT EXISTS. TableScript is
// the CREATE alone, which a person can run as plain text, and the test holds
// it to the start's first statement.
func TestCreateLedger_IsTheLedgerAtItsCurrentShapeOnEveryEngine(t *testing.T) {
	pgGuard := func(col string) string {
		return "SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid = to_regclass('\"sqlb_migrations\"') AND attname = '" + col + "' AND NOT attisdropped"
	}
	sqliteGuard := func(col string) string {
		return "SELECT 1 FROM pragma_table_info('sqlb_migrations') WHERE name = '" + col + "'"
	}
	mysqlGuard := func(col string) string {
		return "SELECT 1 FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'sqlb_migrations' AND column_name = '" + col + "'"
	}
	cases := []struct {
		d    render.Dialect
		want []guarded
	}{
		{sqlb.PostgresDialect{}, []guarded{
			{`CREATE TABLE IF NOT EXISTS "sqlb_migrations" ("owner" TEXT NOT NULL, "name" TEXT NOT NULL, "checksum" TEXT NOT NULL, "applied_at" TEXT NOT NULL, "seq" BIGINT, "kind" TEXT, "generation" BIGINT, "effect" TEXT, "detail" TEXT, "applied_by" TEXT, "state" TEXT, PRIMARY KEY ("owner", "name"))`, ""},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN IF NOT EXISTS "seq" BIGINT`, pgGuard("seq")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN IF NOT EXISTS "kind" TEXT`, pgGuard("kind")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN IF NOT EXISTS "generation" BIGINT`, pgGuard("generation")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN IF NOT EXISTS "effect" TEXT`, pgGuard("effect")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN IF NOT EXISTS "detail" TEXT`, pgGuard("detail")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN IF NOT EXISTS "applied_by" TEXT`, pgGuard("applied_by")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN IF NOT EXISTS "state" TEXT`, pgGuard("state")},
		}},
		{sqlb.MySQLDialect{}, []guarded{
			{"CREATE TABLE IF NOT EXISTS `sqlb_migrations` (`owner` VARCHAR(255) NOT NULL, `name` VARCHAR(255) NOT NULL, `checksum` VARCHAR(255) NOT NULL, `applied_at` VARCHAR(255) NOT NULL, `seq` BIGINT, `kind` VARCHAR(255), `generation` BIGINT, `effect` VARCHAR(255), `detail` MEDIUMTEXT, `applied_by` VARCHAR(255), `state` MEDIUMTEXT, PRIMARY KEY (`owner`, `name`))", ""},
			{"ALTER TABLE `sqlb_migrations` ADD COLUMN `seq` BIGINT", mysqlGuard("seq")},
			{"ALTER TABLE `sqlb_migrations` ADD COLUMN `kind` VARCHAR(255)", mysqlGuard("kind")},
			{"ALTER TABLE `sqlb_migrations` ADD COLUMN `generation` BIGINT", mysqlGuard("generation")},
			{"ALTER TABLE `sqlb_migrations` ADD COLUMN `effect` VARCHAR(255)", mysqlGuard("effect")},
			{"ALTER TABLE `sqlb_migrations` ADD COLUMN `detail` MEDIUMTEXT", mysqlGuard("detail")},
			{"ALTER TABLE `sqlb_migrations` ADD COLUMN `applied_by` VARCHAR(255)", mysqlGuard("applied_by")},
			{"ALTER TABLE `sqlb_migrations` ADD COLUMN `state` MEDIUMTEXT", mysqlGuard("state")},
		}},
		{sqlb.SQLiteDialect{}, []guarded{
			{`CREATE TABLE IF NOT EXISTS "sqlb_migrations" ("owner" TEXT NOT NULL, "name" TEXT NOT NULL, "checksum" TEXT NOT NULL, "applied_at" TEXT NOT NULL, "seq" INTEGER, "kind" TEXT, "generation" INTEGER, "effect" TEXT, "detail" TEXT, "applied_by" TEXT, "state" TEXT, PRIMARY KEY ("owner", "name"))`, ""},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN "seq" INTEGER`, sqliteGuard("seq")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN "kind" TEXT`, sqliteGuard("kind")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN "generation" INTEGER`, sqliteGuard("generation")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN "effect" TEXT`, sqliteGuard("effect")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN "detail" TEXT`, sqliteGuard("detail")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN "applied_by" TEXT`, sqliteGuard("applied_by")},
			{`ALTER TABLE "sqlb_migrations" ADD COLUMN "state" TEXT`, sqliteGuard("state")},
		}},
	}
	for _, c := range cases {
		name := render.DialectName(c.d)
		l, err := NewLedger(c.d, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := l.createLedger()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		table, err := l.TableScript()
		if err != nil || len(table) != 1 || table[0] != got[0] {
			t.Errorf("%s: TableScript %v, %v; want the start's CREATE alone", name, table.SQL(), err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("%s: %d statements, want %d: %v", name, len(got), len(c.want), got.SQL())
		}
		for i, st := range got {
			if st.SQL != c.want[i].sql || st.SkipIf != c.want[i].skipIf {
				t.Errorf("%s statement %d:\n got %q skip %q\nwant %q skip %q", name, i, st.SQL, st.SkipIf, c.want[i].sql, c.want[i].skipIf)
			}
			if !st.Transactional || st.OutsideTransaction || st.MustReturnNoRows {
				t.Errorf("%s statement %d has flags %+v; every ledger statement is a plain transactional one, as the CREATE always was", name, i, st)
			}
		}
	}
}
