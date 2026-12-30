package migrate

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/mysql"
	"github.com/ubgo/sqlb/pg"
	sqliteddl "github.com/ubgo/sqlb/sqlite"
)

// TestConfigLedger_LegacyLocksFollowTheLedgersLock pins how Config.Legacy's
// locks join the ledger's: after it, in the order of Config.Legacy, each
// built by the engine from its Name, waiting the ledger's Wait unless it
// sets its own; none for a zero config or LockNone; one config the same as
// the ledger's or an earlier entry's taken once; a TxLocker set only when
// every member is one; and a lock NewLock refuses refused as the entry's.
// One lock is one lock as built, whatever its kind of config.
func TestConfigLedger_LegacyLocksFollowTheLedgersLock(t *testing.T) {
	legacy := func(locks ...LockConfig) []LegacyLedger {
		var out []LegacyLedger
		for _, l := range locks {
			out = append(out, LegacyLedger{Owner: "acme/shop", Table: "shop_migrations", Lock: l})
		}
		return out
	}
	wait := LockConfig{Wait: 3 * time.Second}
	l, err := Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Lock: wait}, Legacy: legacy(LockConfig{Name: "shop_migrate"}, LockConfig{}, LockConfig{Kind: LockNone}, LockConfig{Name: "shop_migrate"}, LockConfig{Name: DefaultLedgerTable}, LockConfig{Name: "blog_migrate", Wait: LockNoWait})}.ledger()
	if err != nil {
		t.Fatal(err)
	}
	want := txLockSet{lockSet{
		PostgresXactLock{Key: AdvisoryKey(DefaultLedgerTable), Wait: 3 * time.Second},
		PostgresXactLock{Key: AdvisoryKey("shop_migrate"), Wait: 3 * time.Second},
		PostgresXactLock{Key: AdvisoryKey("blog_migrate"), Wait: LockNoWait},
	}}
	got, ok := l.lock.(txLockSet)
	if !ok || !slices.Equal(got.lockSet, want.lockSet) || got.TxWait() != 3*time.Second {
		t.Fatalf("Postgres: %#v, want %#v", l.lock, want)
	}
	// A session-level legacy lock beside the transaction-level ledger lock
	// makes the set a plain lock, held for the run.
	l, _ = Config{Dialect: pg.Dialect{}, Legacy: legacy(LockConfig{Kind: LockSession, Name: "shop_migrate"})}.ledger()
	if _, ok := l.lock.(TxLocker); ok {
		t.Errorf("a session lock beside the ledger's: %#v is a TxLocker", l.lock)
	}
	for _, c := range []struct {
		cfg  Config
		want Locker
	}{
		{Config{Dialect: mysql.Dialect{}, Legacy: legacy(LockConfig{Name: "shop_migrate"})}, lockSet{MySQLNamedLock{Name: DefaultLedgerTable, PerDatabase: true}, MySQLNamedLock{Name: "shop_migrate"}}},
		// The ledger's default MySQL lock is its database's own; the plain
		// table name is the server-wide lock releases before v0.1.15 took,
		// another lock, so an application switching from one names it here
		// and both are taken.
		{Config{Dialect: mysql.Dialect{}, Legacy: legacy(LockConfig{Name: DefaultLedgerTable})}, lockSet{MySQLNamedLock{Name: DefaultLedgerTable, PerDatabase: true}, MySQLNamedLock{Name: DefaultLedgerTable}}},
		// A session lock under the ledger's key is the ledger's lock: one
		// key space, taken once, and the set stays the ledger's TxLocker.
		{Config{Dialect: pg.Dialect{}, Legacy: legacy(LockConfig{Kind: LockSession, Name: DefaultLedgerTable})}, PostgresXactLock{Key: AdvisoryKey(DefaultLedgerTable)}},
		{Config{Dialect: sqliteddl.Dialect{}, Legacy: legacy(LockConfig{Name: "shop_migrations"})}, lockSet{
			TableLock{Dialect: sqliteddl.Dialect{}, Table: DefaultLedgerTable + "_lock", StaleAfter: DefaultStaleAfter},
			TableLock{Dialect: sqliteddl.Dialect{}, Table: "shop_migrations_lock", StaleAfter: DefaultStaleAfter},
		}},
		{Config{Dialect: pg.Dialect{}, Legacy: legacy(LockConfig{}, LockConfig{Kind: LockNone})}, PostgresXactLock{Key: AdvisoryKey(DefaultLedgerTable)}},
		{Config{Dialect: pg.Dialect{}, Legacy: legacy(LockConfig{Locker: noLock{}}, LockConfig{Locker: noLock{}})}, lockSet{PostgresXactLock{Key: AdvisoryKey(DefaultLedgerTable)}, noLock{}}},
	} {
		l, err := c.cfg.ledger()
		if err != nil {
			t.Fatal(err)
		}
		if set, ok := c.want.(lockSet); ok {
			if got, _ := l.lock.(lockSet); !slices.Equal(got, set) {
				t.Errorf("%s: %#v, want %#v", c.cfg.Dialect, l.lock, c.want)
			}
		} else if l.lock != c.want {
			t.Errorf("%s: %#v, want %#v", c.cfg.Dialect, l.lock, c.want)
		}
	}
	if _, err := (Config{Dialect: pg.Dialect{}, Legacy: legacy(LockConfig{Kind: LockKind(9), Name: "x"})}).ledger(); !errors.Is(err, ErrBadLock) || !errors.Is(err, ErrInvalid) {
		t.Errorf("a legacy lock of no kind: %v, want ErrBadLock and ErrInvalid", err)
	}
	if _, err := (Config{Dialect: pg.Dialect{}, Legacy: legacy(LockConfig{Wait: time.Second})}).ledger(); !errors.Is(err, ErrBadLock) {
		t.Errorf("a legacy lock with a Wait and no name: %v, want ErrBadLock", err)
	}
}

// recordingLock records what it was asked to do in log, and fails Lock when
// fail is set.
type recordingLock struct {
	name string
	log  *[]string
	fail bool
	held bool
}

func (r recordingLock) Lock(context.Context, *sql.Conn) error {
	*r.log = append(*r.log, "lock "+r.name)
	if r.fail {
		return errors.New(r.name + " refused")
	}
	return nil
}

func (r recordingLock) Unlock(context.Context, *sql.Conn) error {
	*r.log = append(*r.log, "unlock "+r.name)
	return nil
}

func (r recordingLock) TryLockTx(context.Context, sqlb.DBTX) (bool, error) {
	*r.log = append(*r.log, "try "+r.name)
	return !r.held, nil
}

func (recordingLock) TxWait() time.Duration { return 0 }

// TestLockSet_OrderAndRelease pins the set's order: locks taken first to
// last and released last to first; a lock that fails releases those taken
// before it and no other; and a transaction attempt stops at the first lock
// held.
func TestLockSet_OrderAndRelease(t *testing.T) {
	var log []string
	a, b, c := recordingLock{name: "a", log: &log}, recordingLock{name: "b", log: &log}, recordingLock{name: "c", log: &log}
	set := lockSet{a, b, c}
	if err := set.Lock(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	_ = set.Unlock(t.Context(), nil)
	if want := []string{"lock a", "lock b", "lock c", "unlock c", "unlock b", "unlock a"}; !slices.Equal(log, want) {
		t.Errorf("lock and unlock: %v, want %v", log, want)
	}
	log = nil
	b.fail = true
	if err := (lockSet{a, b, c}).Lock(t.Context(), nil); err == nil {
		t.Fatal("a set whose second lock fails was taken")
	}
	if want := []string{"lock a", "lock b", "unlock a"}; !slices.Equal(log, want) {
		t.Errorf("a failing second lock: %v, want %v", log, want)
	}
	log = nil
	b.held = true
	got, err := txLockSet{lockSet{a, b, c}}.TryLockTx(t.Context(), nil)
	if got || err != nil {
		t.Fatalf("a set whose second lock is held: %v, %v", got, err)
	}
	if want := []string{"try a", "try b"}; !slices.Equal(log, want) {
		t.Errorf("a held second lock: %v, want %v", log, want)
	}
}

// TestConfigLedger_LockFollowsTheSchema pins when the default Postgres lock
// is named by the connection's schema: with no Schema, no Name and no Locker,
// unless a legacy ledger is locked by the bare table name, which is then
// taken exclusively as it always was; and what the lock becomes, the legacy
// locks after it unchanged.
func TestConfigLedger_LockFollowsTheSchema(t *testing.T) {
	bare := LockConfig{Name: DefaultLedgerTable}
	for name, c := range map[string]struct {
		cfg  Config
		want bool
	}{
		"default":           {Config{Dialect: pg.Dialect{}}, true},
		"session":           {Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Lock: LockConfig{Kind: LockSession}}}, true},
		"another table":     {Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Table: "acme_ledger"}, Legacy: []LegacyLedger{{Lock: bare}}}, true},
		"a legacy lock":     {Config{Dialect: pg.Dialect{}, Legacy: []LegacyLedger{{Lock: LockConfig{Name: "shop_migrate"}}, {}}}, true},
		"the legacy's own":  {Config{Dialect: pg.Dialect{}, Legacy: []LegacyLedger{{Lock: bare}}}, false},
		"a schema":          {Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Schema: "acme"}}, false},
		"a name":            {Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Lock: bare}}, false},
		"a lock of its own": {Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Lock: LockConfig{Locker: PostgresXactLock{Key: 1}}}}, false},
		"no lock":           {Config{Dialect: pg.Dialect{}, Ledger: LedgerConfig{Lock: LockConfig{Kind: LockNone}}}, false},
		"MySQL":             {Config{Dialect: mysql.Dialect{}}, false},
		"SQLite":            {Config{Dialect: sqliteddl.Dialect{}}, false},
	} {
		l, err := c.cfg.ledger()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if l.lockInSchema != c.want {
			t.Errorf("%s: named by the schema %t, want %t", name, l.lockInSchema, c.want)
		}
	}
	keys := pgSchemaKeys{own: 7, table: 1, wait: time.Second}
	xact, session, legacy := PostgresXactLock{Key: 1, Wait: time.Second}, PostgresAdvisoryLock{Key: 1, Wait: time.Second}, PostgresXactLock{Key: 2}
	if got := inSchema(xact, 7); got != (pgSchemaXactLock{keys}) {
		t.Errorf("the transaction lock: %#v", got)
	}
	if got := inSchema(session, 7); got != (pgSchemaLock{keys}) {
		t.Errorf("the session lock: %#v", got)
	}
	if got, ok := inSchema(txLockSet{lockSet{xact, legacy}}, 7).(txLockSet); !ok || !slices.Equal(got.lockSet, lockSet{pgSchemaXactLock{keys}, legacy}) || got.TxWait() != time.Second {
		t.Errorf("with a legacy lock: %#v", got)
	}
	if got, ok := inSchema(lockSet{xact, session}, 7).(lockSet); !ok || !slices.Equal(got, lockSet{pgSchemaXactLock{keys}, session}) {
		t.Errorf("with a legacy session lock: %#v", got)
	}
}
