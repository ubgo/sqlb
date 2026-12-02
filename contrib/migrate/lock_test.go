package migrate_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
)

// TestNewLock_EveryKindOnEveryEngine pins the table NewLock documents: the
// transaction-level lock is the default on Postgres, the session lock is
// opt-in, MySQL and SQLite keep their own lock for both kinds, LockNone is
// no lock, and the name and the wait reach the lock.
func TestNewLock_EveryKindOnEveryEngine(t *testing.T) {
	wait := 3 * time.Second
	key := migrate.AdvisoryKey("widgets")
	cases := []struct {
		dialect sqlb.Dialect
		kind    migrate.LockKind
		want    migrate.Locker
	}{
		{sqlb.PostgresDialect{}, migrate.LockTransaction, migrate.PostgresXactLock{Key: key, Wait: wait}},
		{sqlb.PostgresDialect{}, migrate.LockSession, migrate.PostgresAdvisoryLock{Key: key, Wait: wait}},
		{sqlb.MySQLDialect{}, migrate.LockTransaction, migrate.MySQLNamedLock{Name: "widgets", Wait: wait}},
		{sqlb.MySQLDialect{}, migrate.LockSession, migrate.MySQLNamedLock{Name: "widgets", Wait: wait}},
		{sqlb.SQLiteDialect{}, migrate.LockTransaction, migrate.TableLock{Dialect: sqlb.SQLiteDialect{}, Table: "widgets_lock", StaleAfter: migrate.DefaultStaleAfter, Wait: wait}},
		{sqlb.SQLiteDialect{}, migrate.LockSession, migrate.TableLock{Dialect: sqlb.SQLiteDialect{}, Table: "widgets_lock", StaleAfter: migrate.DefaultStaleAfter, Wait: wait}},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%T/%s", tc.dialect, tc.kind), func(t *testing.T) {
			got, err := migrate.NewLock(tc.dialect, migrate.LockConfig{Kind: tc.kind, Name: "widgets", Wait: wait})
			if err != nil || got != tc.want {
				t.Fatalf("NewLock = %#v, %v; want %#v", got, err, tc.want)
			}
		})
	}
	// The default needs no option: EngineLock, and a LockConfig with only a
	// name, are the transaction lock on Postgres.
	if got := migrate.EngineLock(sqlb.PostgresDialect{}, "widgets"); got != (migrate.PostgresXactLock{Key: key}) {
		t.Fatalf("EngineLock on Postgres = %#v, want the transaction lock", got)
	}
	if _, ok := migrate.EngineLock(sqlb.PostgresDialect{}, "widgets").(migrate.TxLocker); !ok {
		t.Fatal("the default Postgres lock is not a TxLocker")
	}
	for _, d := range []sqlb.Dialect{sqlb.MySQLDialect{}, sqlb.SQLiteDialect{}} {
		if _, ok := migrate.EngineLock(d, "widgets").(migrate.TxLocker); ok {
			t.Fatalf("%T's lock must stay a lock held for the whole run", d)
		}
	}
}

// TestNewLock_NoneCustomAndRefusals pins the rest of LockConfig: LockNone
// needs no name, a Locker of the caller's is used as it is, and a built-in
// lock with no name or an unknown kind is ErrBadLock.
func TestNewLock_NoneCustomAndRefusals(t *testing.T) {
	none, err := migrate.NewLock(sqlb.PostgresDialect{}, migrate.LockConfig{Kind: migrate.LockNone})
	if err != nil || none == nil {
		t.Fatalf("LockNone: %v, %v", none, err)
	}
	if _, ok := none.(migrate.TxLocker); ok {
		t.Fatal("LockNone must not be a TxLocker")
	}
	own := migrate.MySQLNamedLock{Name: "acme"}
	if got, err := migrate.NewLock(sqlb.PostgresDialect{}, migrate.LockConfig{Locker: own, Kind: migrate.LockSession}); err != nil || got != own {
		t.Fatalf("a custom Locker: %#v, %v", got, err)
	}
	if _, err := migrate.NewLock(sqlb.PostgresDialect{}, migrate.LockConfig{}); !errors.Is(err, migrate.ErrBadLock) {
		t.Fatalf("no name: %v, want ErrBadLock", err)
	}
	if _, err := migrate.NewLock(sqlb.PostgresDialect{}, migrate.LockConfig{Kind: 9, Name: "widgets"}); !errors.Is(err, migrate.ErrBadLock) {
		t.Fatalf("an unknown kind: %v, want ErrBadLock", err)
	}
	for k, want := range map[migrate.LockKind]string{migrate.LockTransaction: "transaction", migrate.LockSession: "session", migrate.LockNone: "none", 9: "LockKind(9)"} {
		if k.String() != want {
			t.Errorf("%d.String() = %q, want %q", k, k.String(), want)
		}
	}
	// The key is the first eight bytes of the name's SHA-256 read
	// big-endian, as before the function was exported: a deploy of this
	// release and one of the last must take the same lock.
	if got := migrate.AdvisoryKey("widgets"); got != 630627441437353428 {
		t.Fatalf("AdvisoryKey(widgets) = %d, want 630627441437353428", got)
	}
}
