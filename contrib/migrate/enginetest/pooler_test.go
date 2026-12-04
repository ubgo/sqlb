package enginetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/ubgo/sqlb"
	"github.com/ubgo/sqlb/contrib/migrate"
	"github.com/ubgo/sqlb/ddl"
)

// The ledger behind a connection pooler in transaction mode: PgBouncer with
// pool_mode = transaction, the usual setting of a shared host, gives a client
// a server connection for one transaction only, and a statement outside a
// transaction to whichever server connection is free. A session-level
// advisory lock taken that way stays on the server connection that ran it,
// and its unlock can run on another, so the lock is left held by a pooled
// connection nobody owns, and the next deploy waits for it for ever. These
// tests start Postgres and PgBouncer in Docker (skipped where Docker cannot
// be reached) and prove the ledger's default lock leaves nothing held.

// Images the pooler tests run: Postgres 17 and PgBouncer 1.25.2, by digest so
// a retagged image cannot change what the test proves.
const (
	poolerPostgresImage  = "postgres:17"
	poolerPgBouncerImage = "edoburu/pgbouncer@sha256:4c1ca296ef525f108f5d3552cc337c0c09587cf8dae7f0067fd93349e47dc1cd"
)

// pgbouncerSettings are a shared host's pooler settings, the ones that shape
// how connections are handed out: transaction mode, prepared statements
// tracked across server connections, the pool sizes and the timeouts.
const pgbouncerSettings = `pool_mode = transaction
max_prepared_statements = 200
max_client_conn = 1000
default_pool_size = 20
min_pool_size = 5
reserve_pool_size = 5
reserve_pool_timeout = 3
max_db_connections = 100
max_user_connections = 100
server_idle_timeout = 600
client_idle_timeout = 0
client_login_timeout = 60
query_timeout = 0
query_wait_timeout = 120
`

// pooler is one Postgres with a PgBouncer in front of it.
type pooler struct {
	// direct reaches Postgres itself, to read pg_locks; pooled goes through
	// PgBouncer, as the app does.
	direct, pooled string
}

// docker runs the docker CLI and returns its trimmed output.
func docker(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// startPooler starts Postgres and PgBouncer on a network of their own and
// removes both, the network and the config folder when the test ends,
// whatever its result. It skips the test when Docker cannot be reached.
func startPooler(t *testing.T) pooler {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("SKIPPED, NOT PASSED: no docker CLI to start Postgres and PgBouncer")
	}
	if out, err := docker("info", "--format", "{{.ServerVersion}}"); err != nil {
		t.Skipf("SKIPPED, NOT PASSED: docker not reachable: %s", out)
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	id := "sqlb-pooler-" + hex.EncodeToString(b[:])
	pg, bouncer := id+"-pg", id+"-bouncer"
	if out, err := docker("network", "create", id); err != nil {
		t.Fatalf("docker network create: %s", out)
	}
	t.Cleanup(func() {
		_, _ = docker("rm", "-f", "-v", bouncer, pg)
		_, _ = docker("network", "rm", id)
	})
	runContainer(t, pg, "--network", id, "-e", "POSTGRES_USER=widgets",
		"-e", "POSTGRES_PASSWORD=widgets", "-e", "POSTGRES_DB=widgets", "-p", "127.0.0.1::5432", poolerPostgresImage)
	// The config folder is read by PgBouncer's own user inside the
	// container, so it is world-readable; it holds a throwaway password.
	dir := t.TempDir()
	ini := "[databases]\n* = host=" + pg + " port=5432\n\n[pgbouncer]\nlisten_addr = 0.0.0.0\nlisten_port = 6432\n" +
		"auth_type = scram-sha-256\nauth_file = /etc/pgbouncer/userlist.txt\n" + pgbouncerSettings
	for name, body := range map[string]string{"pgbouncer.ini": ini, "userlist.txt": `"widgets" "widgets"` + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runContainer(t, bouncer, "--network", id, "-v", dir+":/etc/pgbouncer:ro",
		"-p", "127.0.0.1::6432", "--entrypoint", "pgbouncer", poolerPgBouncerImage, "/etc/pgbouncer/pgbouncer.ini")
	port := func(name, inner string) string {
		out, err := docker("port", name, inner)
		if err != nil {
			t.Fatalf("docker port %s: %s", name, out)
		}
		return strings.TrimSpace(strings.Split(out, "\n")[0])
	}
	// The role and its throwaway password are both "widgets", set above.
	dsn := func(hostPort string) string {
		u := url.URL{Scheme: "postgres", User: url.UserPassword("widgets", "widgets"), Host: hostPort, Path: "/widgets", RawQuery: "sslmode=disable"}
		return u.String()
	}
	p := pooler{direct: dsn(port(pg, "5432/tcp")), pooled: dsn(port(bouncer, "6432/tcp"))}
	for _, dsn := range []string{p.direct, p.pooled} {
		ready(t, dsn)
	}
	return p
}

// runContainer starts a detached container called name. Publishing a port
// on a random host port can lose a race with another process taking the same
// port at that moment (rootless Docker reports it from its port manager), so
// that refusal is retried with a new port a few times; any other is fatal.
func runContainer(t *testing.T, name string, args ...string) {
	t.Helper()
	var out string
	var err error
	for range 5 {
		out, err = docker(append([]string{"run", "-d", "--name", name}, args...)...)
		if err == nil {
			return
		}
		_, _ = docker("rm", "-f", "-v", name)
		if !strings.Contains(out, "PortManager") && !strings.Contains(out, "address already in use") && !strings.Contains(out, "port is already allocated") {
			break
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("start %s: %s", name, out)
}

// ready waits up to two minutes for dsn to answer a query.
func ready(t *testing.T, dsn string) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var last error
	for range 240 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, last = db.ExecContext(ctx, "SELECT 1")
		cancel()
		if last == nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("%s never answered: %v", dsn, last)
}

// openPG opens dsn with pgx and closes it when the test ends.
func openPG(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// advisoryLocks lists every advisory lock in pg_locks, granted or waited for,
// with the state of the backend that has it.
func advisoryLocks(t *testing.T, direct *sql.DB) []string {
	t.Helper()
	rows, err := direct.Query(`SELECT l.pid, l.granted, coalesce(a.state, '') FROM pg_locks l
		LEFT JOIN pg_stat_activity a ON a.pid = l.pid WHERE l.locktype = 'advisory'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var pid int
		var granted bool
		var state string
		if err := rows.Scan(&pid, &granted, &state); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("pid %d granted=%t state=%s", pid, granted, state))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// noAdvisoryLocks fails the test when an advisory lock is still there after
// the pooler had a moment to finish closing what a test ended.
func noAdvisoryLocks(t *testing.T, direct *sql.DB, when string) {
	t.Helper()
	var held []string
	for range 20 {
		if held = advisoryLocks(t, direct); len(held) == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s: advisory locks left in pg_locks: %v", when, held)
}

// noise is the rest of an app's traffic through the same pooler: short
// queries from several connections, so a server connection a statement
// released is soon handed to someone else, as on a busy host. Without it a
// pooler that hands the most recent connection back first can hide the
// fault. It stops when the test ends.
func noise(t *testing.T, dsn string) {
	t.Helper()
	db := openPG(t, dsn)
	db.SetMaxOpenConns(8)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				_, _ = db.ExecContext(ctx, "SELECT pg_sleep(0.002)")
			}
		}()
	}
	t.Cleanup(func() { cancel(); wg.Wait() })
}

// poolerHistory is a history several deploys race to apply: five tables, each
// migration slow enough that two runs overlap.
func poolerHistory(prefix string) []migrate.Migration {
	var ms []migrate.Migration
	for i := 1; i <= 5; i++ {
		ms = append(ms, migrate.Migration{Owner: "acme", Name: fmt.Sprintf("%03d_widgets", i), Script: ddl.Script{
			{SQL: "SELECT pg_sleep(0.05)", Transactional: true},
			{SQL: fmt.Sprintf("CREATE TABLE %s_widgets_%d (id INTEGER)", prefix, i), Transactional: true},
		}})
	}
	return ms
}

// gatedHistory is a history whose one migration waits for the test: it locks
// the gate table, which the test holds, so a run can be stopped inside it.
func gatedHistory(prefix string) []migrate.Migration {
	return []migrate.Migration{{Owner: "acme", Name: "001_gated", Script: ddl.Script{
		{SQL: "LOCK TABLE " + prefix + "_gate IN ACCESS EXCLUSIVE MODE", Transactional: true},
		{SQL: "CREATE TABLE " + prefix + "_after_gate (id INTEGER)", Transactional: true},
	}}}
}

// envPoolerHelper makes the test binary a deploy that is killed: it applies
// gatedHistory through the pooler and is killed by the parent test inside it.
const envPoolerHelper = "SQLB_POOLER_HELPER_DSN"

// TestPoolerHelperProcess is not a test: it is the killed deploy of
// TestLedger_BehindATransactionPooler, run as a child process.
func TestPoolerHelperProcess(t *testing.T) {
	dsn := os.Getenv(envPoolerHelper)
	if dsn == "" {
		t.Skip("only a child process of TestLedger_BehindATransactionPooler runs this")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		os.Exit(2)
	}
	d := sqlb.PostgresDialect{}
	l, err := migrate.NewLedger(d, "pk_ledger", migrate.EngineLock(d, "pk_lock"))
	if err != nil {
		os.Exit(2)
	}
	_, _ = l.ApplyDB(context.Background(), db, gatedHistory("pk")...)
	os.Exit(3) // never reached while the gate is held: the parent kills it
}

// TestLedger_BehindATransactionPooler is the deploy that hung: several
// deploys at once, a deploy cancelled inside a migration and one killed
// inside it, all through PgBouncer in transaction mode, and after each no
// advisory lock may be left in pg_locks and the next deploy must finish
// promptly. With the session lock this module used up to v0.1.4 the lock is
// left held by an idle pooled connection after the first round.
func TestLedger_BehindATransactionPooler(t *testing.T) {
	p := startPooler(t)
	direct := openPG(t, p.direct)
	noise(t, p.pooled)
	d := sqlb.PostgresDialect{}
	ctx := context.Background()

	t.Run("deploys at once", func(t *testing.T) {
		for round := 1; round <= 3; round++ {
			prefix := fmt.Sprintf("pr%d", round)
			l, err := migrate.NewLedger(d, prefix+"_ledger", migrate.EngineLock(d, "pr_lock"))
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			var mu sync.Mutex
			var all []string
			var failed atomic.Value
			for range 3 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					// Each deploy is its own process with its own pool.
					db, err := sql.Open("pgx", p.pooled)
					if err != nil {
						failed.Store(err)
						return
					}
					defer func() { _ = db.Close() }()
					runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
					defer cancel()
					got, err := l.ApplyDB(runCtx, db, poolerHistory(prefix)...)
					if err != nil {
						failed.Store(err)
						return
					}
					mu.Lock()
					all = append(all, got...)
					mu.Unlock()
				}()
			}
			wg.Wait()
			if err, _ := failed.Load().(error); err != nil {
				t.Fatalf("round %d: a deploy failed: %v", round, err)
			}
			slices.Sort(all)
			if len(all) != 5 || len(slices.Compact(slices.Clone(all))) != 5 {
				t.Fatalf("round %d: the deploys applied %v, want each of the five migrations exactly once", round, all)
			}
			noAdvisoryLocks(t, direct, fmt.Sprintf("round %d", round))
		}
	})

	t.Run("a deploy cancelled inside a migration", func(t *testing.T) {
		gateHeld(t, direct, "pc", func() {
			db := openPG(t, p.pooled)
			l, err := migrate.NewLedger(d, "pc_ledger", migrate.EngineLock(d, "pc_lock"))
			if err != nil {
				t.Fatal(err)
			}
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				_, err := l.ApplyDB(runCtx, db, gatedHistory("pc")...)
				done <- err
			}()
			waitForGateWaiter(t, direct, "pc")
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("a cancelled deploy reported success")
				}
			case <-time.After(30 * time.Second):
				t.Fatal("a cancelled deploy did not return")
			}
		})
		noAdvisoryLocks(t, direct, "after a cancelled deploy")
		nextDeployIsPrompt(t, p.pooled, "pc")
	})

	t.Run("a deploy killed inside a migration", func(t *testing.T) {
		gateHeld(t, direct, "pk", func() {
			cmd := exec.Command(os.Args[0], "-test.run=^TestPoolerHelperProcess$", "-test.count=1")
			cmd.Env = append(os.Environ(), envPoolerHelper+"="+p.pooled)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waitForGateWaiter(t, direct, "pk")
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()
		})
		noAdvisoryLocks(t, direct, "after a killed deploy")
		nextDeployIsPrompt(t, p.pooled, "pk")
	})
}

// gateHeld creates prefix_gate, holds a lock on it from a direct connection
// while fn runs, so gatedHistory's migration waits inside its transaction,
// and releases it after.
func gateHeld(t *testing.T, direct *sql.DB, prefix string, fn func()) {
	t.Helper()
	ctx := context.Background()
	if _, err := direct.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+prefix+"_gate (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	tx, err := direct.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+prefix+"_gate IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	fn()
}

// waitForGateWaiter waits until a backend is waiting for prefix_gate: the
// deploy is inside its migration, holding the ledger's lock.
func waitForGateWaiter(t *testing.T, direct *sql.DB, prefix string) {
	t.Helper()
	for range 120 {
		var n int
		err := direct.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE $1`,
			"LOCK TABLE "+prefix+"_gate%").Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("the deploy never reached its migration")
}

// nextDeployIsPrompt runs the gated history again, with the gate free, and
// requires it to finish within fifteen seconds: no lock was left behind.
func nextDeployIsPrompt(t *testing.T, pooled, prefix string) {
	t.Helper()
	db := openPG(t, pooled)
	d := sqlb.PostgresDialect{}
	l, err := migrate.NewLedger(d, prefix+"_ledger", migrate.EngineLock(d, prefix+"_lock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	got, err := l.ApplyDB(ctx, db, gatedHistory(prefix)...)
	if err != nil || len(got) != 1 {
		t.Fatalf("the next deploy: %v, %v (want the gated migration applied promptly)", got, err)
	}
}

// TestLocks_OnPostgres pins every lock kind and wait on a real Postgres,
// direct (the session lock is for direct connections only): the session
// kind serializes two deploys, none takes no lock, a custom Locker is used
// in place of the built-in, and a held lock fails a deploy that may wait
// only so long with ErrLocked, before anything is applied.
func TestLocks_OnPostgres(t *testing.T) {
	p := startPooler(t)
	direct := openPG(t, p.direct)
	d := sqlb.PostgresDialect{}
	ctx := context.Background()

	// hold takes the session lock named name on its own connection until
	// the returned release.
	hold := func(t *testing.T, name string) func() {
		t.Helper()
		conn, err := direct.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		lock := migrate.PostgresAdvisoryLock{Key: migrate.AdvisoryKey(name)}
		if err := lock.Lock(ctx, conn); err != nil {
			t.Fatal(err)
		}
		return func() { _ = lock.Unlock(ctx, conn); _ = conn.Close() }
	}

	t.Run("session lock serializes deploys on a direct connection", func(t *testing.T) {
		lock, err := migrate.NewLock(d, migrate.LockConfig{Kind: migrate.LockSession, Name: "ks_lock"})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := lock.(migrate.PostgresAdvisoryLock); !ok {
			t.Fatalf("LockSession on Postgres is %T", lock)
		}
		l, err := migrate.NewLedger(d, "ks_ledger", lock)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var total atomic.Int32
		var failed atomic.Value
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := l.ApplyDB(ctx, direct, poolerHistory("ks")...)
				if err != nil {
					failed.Store(err)
				}
				total.Add(int32(len(got)))
			}()
		}
		wg.Wait()
		if err, _ := failed.Load().(error); err != nil || total.Load() != 5 {
			t.Fatalf("session-locked deploys: applied %d, %v; want 5 and no error", total.Load(), err)
		}
		noAdvisoryLocks(t, direct, "after session-locked deploys")
		// A held session lock makes the session kind wait.
		release := hold(t, "ks_lock")
		waiting, err := migrate.NewLock(d, migrate.LockConfig{Kind: migrate.LockSession, Name: "ks_lock", Wait: 300 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		lw, _ := migrate.NewLedger(d, "ks2_ledger", waiting)
		if _, err := lw.ApplyDB(ctx, direct, migrations("ks2")...); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("a held session lock with a wait: %v, want ErrLocked", err)
		}
		release()
	})

	t.Run("transaction lock waits as told", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			wait time.Duration
			max  time.Duration
		}{{"a wait", 400 * time.Millisecond, 5 * time.Second}, {"no wait", migrate.LockNoWait, 2 * time.Second}} {
			t.Run(tc.name, func(t *testing.T) {
				release := hold(t, "kt_lock")
				defer release()
				lock, err := migrate.NewLock(d, migrate.LockConfig{Name: "kt_lock", Wait: tc.wait})
				if err != nil {
					t.Fatal(err)
				}
				l, _ := migrate.NewLedger(d, "kt_ledger", lock)
				start := time.Now()
				_, err = l.ApplyDB(ctx, direct, migrations("kt")...)
				if !errors.Is(err, migrate.ErrLocked) {
					t.Fatalf("a held lock: %v, want ErrLocked", err)
				}
				if took := time.Since(start); took < max(tc.wait, 0) || took > tc.max {
					t.Fatalf("gave up after %s, want between %s and %s", took, max(tc.wait, 0), tc.max)
				}
				var n int
				if err := direct.QueryRow("SELECT count(*) FROM pg_tables WHERE tablename LIKE 'kt\\_%'").Scan(&n); err != nil || n != 0 {
					t.Fatalf("a refused deploy created %d tables (%v)", n, err)
				}
			})
		}
		noAdvisoryLocks(t, direct, "after refused deploys")
	})

	t.Run("a context deadline ends the default wait with ErrLocked", func(t *testing.T) {
		release := hold(t, "kd_lock")
		defer release()
		l, _ := migrate.NewLedger(d, "kd_ledger", migrate.EngineLock(d, "kd_lock"))
		short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		if _, err := l.ApplyDB(short, direct, migrations("kd")...); !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("a held lock past the deadline: %v, want ErrLocked", err)
		}
	})

	t.Run("none takes no lock", func(t *testing.T) {
		release := hold(t, "kn_lock")
		defer release()
		lock, err := migrate.NewLock(d, migrate.LockConfig{Kind: migrate.LockNone})
		if err != nil {
			t.Fatal(err)
		}
		l, _ := migrate.NewLedger(d, "kn_ledger", lock)
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if got, err := l.ApplyDB(short, direct, migrations("kn")...); err != nil || len(got) != 2 {
			t.Fatalf("LockNone with the lock held elsewhere: %v, %v; want both applied at once", got, err)
		}
	})

	t.Run("a migration outside a transaction is held by the session lock", func(t *testing.T) {
		// CREATE INDEX CONCURRENTLY cannot run in a transaction, so the
		// transaction lock holds its session form around this migration. It
		// waits for every transaction older than itself; the other deploy
		// waits for the lock between single tries with no transaction open,
		// so the build never waits for it and neither deploy fails. Up to
		// v0.1.5 the waiting deploy failed with "deadlock detected"
		// (SQLSTATE 40P01); the deterministic proof is
		// TestLedger_PostgresConcurrentIndexWithASecondReplicaWaiting.
		ms := []migrate.Migration{
			{Owner: "acme", Name: "001_t", Script: ddl.Script{{SQL: "CREATE TABLE kc_t (id INTEGER)", Transactional: true}}},
			{Owner: "acme", Name: "002_idx", Script: ddl.Script{{SQL: "CREATE INDEX CONCURRENTLY kc_t_id ON kc_t (id)"}}},
		}
		l, _ := migrate.NewLedger(d, "kc_ledger", migrate.EngineLock(d, "kc_lock"))
		var wg sync.WaitGroup
		var mu sync.Mutex
		var all []string
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := l.ApplyDB(ctx, direct, ms...)
				if err != nil {
					t.Errorf("a deploy beside a CONCURRENTLY migration failed: %v", err)
				}
				mu.Lock()
				all = append(all, got...)
				mu.Unlock()
			}()
		}
		wg.Wait()
		slices.Sort(all)
		if strings.Join(all, ",") != "acme/001_t,acme/002_idx" {
			t.Fatalf("two deploys with a CONCURRENTLY migration applied %v, want each migration once", all)
		}
		if got, err := l.ApplyDB(ctx, direct, ms...); err != nil || len(got) != 0 {
			t.Fatalf("a restarted deploy: %v, %v; want nothing left to apply", got, err)
		}
		noAdvisoryLocks(t, direct, "after a CONCURRENTLY migration")
	})
}
