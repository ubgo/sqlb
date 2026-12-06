package migrate

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestPerDatabaseLockName_FitsAndSeparates pins the name a PerDatabase
// MySQLNamedLock takes: the lock's name, "@" and 16 hex digits, one per
// database, never over MySQL's 64 characters, and two long names that share
// their first 47 characters still two names.
func TestPerDatabaseLockName_FitsAndSeparates(t *testing.T) {
	a, b := perDatabaseLockName(DefaultLedgerTable, "shop"), perDatabaseLockName(DefaultLedgerTable, "blog")
	if a == b || !strings.HasPrefix(a, DefaultLedgerTable+"@") || len(a) != len(DefaultLedgerTable)+1+mysqlLockHash {
		t.Errorf("shop %q, blog %q: want %s@ and %d hex digits, different", a, b, DefaultLedgerTable, mysqlLockHash)
	}
	if a != perDatabaseLockName(DefaultLedgerTable, "shop") {
		t.Error("the name is not stable")
	}
	long := strings.Repeat("ü", 60)
	for _, name := range []string{long + "a", long + "b"} {
		if got := perDatabaseLockName(name, "shop"); utf8.RuneCountInString(got) != mysqlLockNameMax {
			t.Errorf("a %d-character name gives %q, %d characters; want %d", utf8.RuneCountInString(name), got, utf8.RuneCountInString(got), mysqlLockNameMax)
		}
	}
	if perDatabaseLockName(long+"a", "shop") == perDatabaseLockName(long+"b", "shop") {
		t.Error("two names that differ after the kept prefix take one lock")
	}
	if perDatabaseLockName("ab", "c") == perDatabaseLockName("a", "bc") {
		t.Error("the name and the database run together")
	}
}
