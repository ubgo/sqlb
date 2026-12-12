package enginetest

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/pg"
)

// TestTask_CompareUnderALibrarysOwnCollation is the job pg.CollateWith exists
// for: a library creates a case-insensitive collation in its own schema,
// which the application's search path does not name, and a query compares
// an email under it, finding 'alice@example.com' for 'ALICE@example.com'
// where a plain comparison finds nothing. Collate with the qualified text is
// one identifier holding a dot, a collation that does not exist, which
// Postgres refuses with 42704; that refusal is evidence because the
// statement is otherwise the one that runs. Everything is made in a
// transaction rolled back after, so no other package's test sees it.
func TestTask_CompareUnderALibrarysOwnCollation(t *testing.T) {
	inTx(t, func(tx *sql.Tx) {
		ctx := context.Background()
		for _, q := range []string{
			`CREATE SCHEMA pgxcoll_acme`,
			`CREATE TABLE pgxcoll_acme.accounts (id bigint PRIMARY KEY, email text NOT NULL)`,
			`INSERT INTO pgxcoll_acme.accounts VALUES (1, 'alice@example.com'), (2, 'bob@example.com')`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		ci := pg.Collation{Schema: "pgxcoll_acme", Name: "ci"}
		runB(t, tx, pg.CreateCollation(ci, "und-u-ks-level2").ICU().Nondeterministic())

		accounts := sqlb.Table{Schema: "pgxcoll_acme", Name: "accounts"}
		id, email := sqlb.Col[int64](accounts, "id"), sqlb.Col[string](accounts, "email")
		ids := func(where sqlb.Predicate) ([]int64, error) {
			q, err := pg.Select().Exprs(id).From(accounts).Where(where).Order(sqlb.OrderBy(pg.CollateWith(email, ci), sqlb.SortAsc)).Build()
			if err != nil {
				t.Fatal(err)
			}
			rows, err := tx.QueryContext(ctx, q.SQL, q.Args...)
			if err != nil {
				return nil, err
			}
			defer func() { _ = rows.Close() }()
			var out []int64
			for rows.Next() {
				var n int64
				if err := rows.Scan(&n); err != nil {
					return nil, err
				}
				out = append(out, n)
			}
			return out, rows.Err()
		}
		got, err := ids(sqlb.Eq(pg.CollateWith(email, ci), "ALICE@example.com"))
		if err != nil || len(got) != 1 || got[0] != 1 {
			t.Fatalf("under pgxcoll_acme.ci, 'ALICE@example.com' found %v, %v; want account 1", got, err)
		}
		if got, err := ids(sqlb.Eq[string](email, "ALICE@example.com")); err != nil || len(got) != 0 {
			t.Fatalf("under the default collation, 'ALICE@example.com' found %v, %v; want none", got, err)
		}
		_, err = ids(sqlb.Eq(pg.Collate(email, "pgxcoll_acme.ci"), "ALICE@example.com"))
		if err == nil || !strings.Contains(err.Error(), "42704") {
			t.Fatalf("Collate with the qualified text as one identifier: %v, want 42704", err)
		}
	})
}
