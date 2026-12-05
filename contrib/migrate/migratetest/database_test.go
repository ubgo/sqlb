package migratetest

import (
	"errors"
	"testing"
)

// TestWithSearchPath pins how Postgres scopes a pool to its schema: the
// option joins a URL's query, after any options it already has, and a
// key=value DSN as one more pair, which must not set options already.
func TestWithSearchPath(t *testing.T) {
	for _, c := range []struct{ dsn, want string }{
		{"postgres://127.0.0.1:5432/db?sslmode=disable", "postgres://127.0.0.1:5432/db?options=-csearch_path%3Dsqlbtest_x&sslmode=disable"},
		{"postgresql:///db", "postgresql:///db?options=-csearch_path%3Dsqlbtest_x"},
		{"postgres:///db?options=-cstatement_timeout%3D5s", "postgres:///db?options=-cstatement_timeout%3D5s+-csearch_path%3Dsqlbtest_x"},
		{"host=127.0.0.1 dbname=db sslmode=disable", "host=127.0.0.1 dbname=db sslmode=disable options='-csearch_path=sqlbtest_x'"},
	} {
		got, err := withSearchPath(c.dsn, "sqlbtest_x")
		if err != nil || got != c.want {
			t.Errorf("withSearchPath(%q) = %q, %v; want %q", c.dsn, got, err, c.want)
		}
	}
	if _, err := withSearchPath("host=127.0.0.1 options='-cwork_mem=64MB'", "sqlbtest_x"); !errors.Is(err, errOptionsInDSN) {
		t.Errorf("a key=value DSN with options: %v, want errOptionsInDSN", err)
	}
}

// TestPostgres_SkipsWithoutADSN pins the loud skip: a library's test run with
// no server is reported skipped, not passed.
func TestPostgres_SkipsWithoutADSN(t *testing.T) {
	t.Run("no dsn", func(t *testing.T) {
		Postgres(t, nil, "")
		t.Error("Postgres returned with no DSN")
	})
}
