// Package cli is contrib/migrate's command line, as a package an application
// embeds in a binary of its own. The definitions a run compares the
// database with are the application's Go code, every library's
// contribution, so a tool that cannot import them cannot plan; the
// application's own binary can. A ten-line cmd/migrate/main.go passes Main
// its driver's opener (contrib/migrate has no third-party dependency and
// names no driver), its contributions and the migrate.Config its start
// passes to migrate.Auto, and the command line then plans, applies and
// reports exactly as the application's start would.
//
// The commands, each a call contrib/migrate already has:
//
//	plan    the changes migrate.Auto would apply (migrate.PlanDB), nothing applied
//	sql     the same plan as plain SQL, for a person or a DBA to read or run
//	status  how each owner stands (migrate.Inspect); --strict fails when one is behind
//	drift   what the database has that no definition declares, or has otherwise
//	apply   migrate.Auto, for a release job
//
// Old ledgers named in migrate.Config.Legacy need no command of their own:
// status lists the rows they would adopt (OwnerStatus.Adopting), which is the
// adoption's dry run, and apply adopts them.
//
// Main reads the standard library's flag package only, prints text or JSON,
// and returns one of five exit codes, so a release job or a script decides
// on the code alone.
package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ubgo/sqlb/contrib/migrate"
)

// Config is what an application gives the command line: how to open its
// database, its contributions and its run's configuration. Main reads it and
// never changes it.
type Config struct {
	// Open opens the database a URL names, with the application's driver,
	// for example func(url string) (*sql.DB, error) { return sql.Open("pgx",
	// url) }. contrib/migrate depends on no driver, so the application,
	// which already has one, passes it here. Main opens --url (or
	// DATABASE_URL) with it, and --direct-url when given, and closes both
	// before it returns. Required.
	Open func(url string) (*sql.DB, error)
	// Contributions is every library's contribution, the list the
	// application's start passes to migrate.Auto. Every command plans with
	// all of them, whatever --owner says, because a run over fewer owners
	// would judge the ledger's rows differently.
	Contributions []migrate.Contribution
	// Migrate is the migrate.Config the application's start passes to
	// migrate.Auto: its Dialect, Ledger, Legacy, Extensions and the rest. The
	// flags change a copy for one command: --allow-drop and
	// --allow-type-change turn AllowDrop and AllowTypeChange on,
	// --ledger-table sets Ledger.Table, --ledger-schema Ledger.Schema,
	// --lock-wait Ledger.Lock.Wait,
	// --lock-timeout LockTimeout and --direct-url Direct; a flag not given
	// leaves the field as the application set it.
	Migrate migrate.Config
	// Stdout receives a command's output, text or JSON; nil is os.Stdout.
	Stdout io.Writer
	// Stderr receives usage and errors; nil is os.Stderr.
	Stderr io.Writer
}

// The exit codes Main returns. A script decides on the code; the output says
// why.
const (
	// ExitOK is a command that did what it was asked: apply brought the
	// database to the definitions or found nothing to do, plan, sql and
	// status printed what they read, drift found no difference.
	ExitOK = 0
	// ExitDifference is drift finding a difference, or status --strict
	// finding an owner behind this release (changes pending) or ahead of it
	// (the database newer). Legacy rows to adopt and statements to record
	// without running are not behind: apply writes only their ledger rows,
	// so status --strict judges a database as migrate.Check does.
	ExitDifference = 1
	// ExitRefused is a run refused, with nothing of the refused owner
	// changed: a command line Main cannot run (an unknown command or flag,
	// --owner on apply, no database URL), a contribution or Config
	// migrate.ErrInvalid refuses, a plan migrate.Auto refuses
	// (migrate.ErrRefused), a database a newer release migrated, a legacy
	// ledger that does not adopt, a missing extension privilege, or a change
	// whose rows refused it (a NULL, a duplicate key, a value that does not
	// convert). The code or the data must change, not the timing.
	ExitRefused = 2
	// ExitLocked is another process holding the migration lock past
	// --lock-wait (migrate.ErrLocked), or a change that waited longer than
	// --lock-timeout for a table's lock (migrate.ErrLockTimeout). Nothing
	// of the waiting change ran; running again later is the remedy.
	ExitLocked = 3
	// ExitDatabase is any other error: the database could not be opened,
	// reached or read, or a change failed there. Every change before it is
	// applied and recorded.
	ExitDatabase = 4
)

// Main runs the command args names, args being the command line after the
// program's name (os.Args[1:]), and returns its exit code: ExitOK,
// ExitDifference, ExitRefused, ExitLocked or ExitDatabase. It prints the
// command's output to cfg.Stdout and usage and errors to cfg.Stderr, never
// calls os.Exit, and runs until ctx ends or the command does.
//
// "help", -h and --help, as the command or a command's flag, print the
// usage to Stdout and return ExitOK. A command line it cannot run prints the
// reason to Stderr and returns ExitRefused, before any database is opened.
func Main(ctx context.Context, args []string, cfg Config) int {
	stdout, stderr := cfg.Stdout, cfg.Stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	if len(args) == 0 {
		say(stderr, "migrate: no command given\n%s", seeHelp)
		return ExitRefused
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		say(stdout, "%s", usage)
		return ExitOK
	}
	cmd, ok := commandNamed(args[0])
	if !ok {
		say(stderr, "migrate: unknown command %q\n%s", args[0], seeHelp)
		return ExitRefused
	}
	inv, err := parse(cmd, args[1:], cfg)
	if errors.Is(err, flag.ErrHelp) {
		say(stdout, "%s", usage)
		return ExitOK
	}
	if err != nil {
		say(stderr, "migrate %s: %v\n%s", cmd.name, err, seeHelp)
		return ExitRefused
	}
	return inv.run(ctx, cmd, stdout, stderr)
}

// say writes a message for a person: an error on Stderr, or the usage. A
// failed write is dropped, because there is no channel left to report it on
// and the exit code Main returns already says how the command ended.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// seeHelp ends a usage error: the reason is printed, the usage is one
// command away.
const seeHelp = "help prints every command and flag\n"

// usage is what help prints: every command, every flag and the exit codes.
const usage = `usage: migrate <command> [flags]

commands:
  plan     print the changes apply would make; nothing is applied
  sql      print the plan as plain SQL, for a person to read or run
  status   print how each owner stands: generations, rows, legacy rows to adopt, statements to record, pending changes
  drift    print what the database has that no definition declares, or has otherwise
  apply    bring the database to the definitions, adopting legacy ledgers first

flags:
  --url URL              the database (default $DATABASE_URL)
  --direct-url URL       a connection without a transaction pooler, for CREATE INDEX CONCURRENTLY
  --allow-drop           drop what the contributions retired
  --allow-type-change    change a column's type in a way that is not a widening
  --owner OWNER          only this owner's output, repeatable (plan, sql, status, drift; never apply)
  --format text|json     the output's form (default text; not sql)
  --ledger-table NAME    the ledger table (default the application's)
  --ledger-schema NAME   the ledger table's schema, Postgres and MySQL (default the application's)
  --lock-wait DURATION   how long apply waits for the migration lock; negative tries once (apply)
  --lock-timeout DURATION  how long each change waits for a table's lock (apply)
  --strict               exit 1 when an owner has changes pending or is ahead of this release (status)

exit codes:
  0  done, or nothing to do
  1  drift found a difference, or status --strict found changes pending or an owner ahead
  2  refused: the command line, the definitions, the plan or the data; nothing of that owner changed
  3  locked: another process holds the migration lock, or a table's lock was not taken in time
  4  a database error
`

// command is one command: its name, the flags it reads beyond --url,
// --direct-url, --ledger-table and --ledger-schema, which every command
// reads, and what it does with the database.
type command struct {
	name string
	// format, owner, allow, lock and strict say which optional flags the
	// command reads; a flag a command does not read is not defined for it,
	// so giving one is a usage error rather than silently nothing.
	format, owner, allow, lock, strict bool
	// refuseOwner defines --owner only to refuse it with the reason: apply
	// is always the whole application.
	refuseOwner bool
	run         func(ctx context.Context, db *sql.DB, inv invocation, out io.Writer) (int, error)
}

// commands is every command Main runs.
var commands = []command{
	{name: "plan", format: true, owner: true, allow: true, run: runPlan},
	{name: "sql", owner: true, allow: true, run: runSQL},
	{name: "status", format: true, owner: true, allow: true, strict: true, run: runStatus},
	{name: "drift", format: true, owner: true, allow: true, run: runDrift},
	{name: "apply", format: true, refuseOwner: true, allow: true, lock: true, run: runApply},
}

// commandNamed is the command called name.
func commandNamed(name string) (command, bool) {
	i := slices.IndexFunc(commands, func(c command) bool { return c.name == name })
	if i < 0 {
		return command{}, false
	}
	return commands[i], true
}

// invocation is one parsed command line: the databases to open, the
// migrate.Config the run uses, the owners to print and the output's form.
type invocation struct {
	cfg       Config
	url       string
	directURL string
	runConfig migrate.Config
	// owners is the --owner values; empty prints every owner.
	owners []string
	json   bool
	strict bool
}

// owners is the --owner flag: one value per use.
type owners []string

// String is the values given, for the flag package.
func (o *owners) String() string { return strings.Join(*o, ",") }

// Set adds one value.
func (o *owners) Set(v string) error {
	*o = append(*o, v)
	return nil
}

// parse reads cmd's flags from args, refusing what cmd does not read, and
// returns the invocation with cfg.Migrate changed by the flags given.
func parse(cmd command, args []string, cfg Config) (invocation, error) {
	fs := flag.NewFlagSet("migrate "+cmd.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	inv := invocation{cfg: cfg, runConfig: cfg.Migrate}
	fs.StringVar(&inv.url, "url", "", "")
	fs.StringVar(&inv.directURL, "direct-url", "", "")
	ledgerTable := fs.String("ledger-table", "", "")
	ledgerSchema := fs.String("ledger-schema", "", "")
	format := "text"
	if cmd.format {
		fs.StringVar(&format, "format", "text", "")
	}
	var only owners
	if cmd.owner || cmd.refuseOwner {
		fs.Var(&only, "owner", "")
	}
	var allowDrop, allowTypeChange bool
	if cmd.allow {
		fs.BoolVar(&allowDrop, "allow-drop", false, "")
		fs.BoolVar(&allowTypeChange, "allow-type-change", false, "")
	}
	var lockWait, lockTimeout time.Duration
	if cmd.lock {
		fs.DurationVar(&lockWait, "lock-wait", 0, "")
		fs.DurationVar(&lockTimeout, "lock-timeout", 0, "")
	}
	if cmd.strict {
		fs.BoolVar(&inv.strict, "strict", false, "")
	}
	if err := fs.Parse(args); err != nil {
		return invocation{}, err
	}
	if fs.NArg() > 0 {
		return invocation{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if cmd.refuseOwner && len(only) > 0 {
		return invocation{}, errors.New("--owner is refused on apply: an apply always runs every owner, because the ledger is judged as a whole")
	}
	switch format {
	case "text":
	case "json":
		inv.json = true
	default:
		return invocation{}, fmt.Errorf("--format is text or json, not %q", format)
	}
	if err := knownOwners(only, cfg); err != nil {
		return invocation{}, err
	}
	inv.owners = only
	if cfg.Open == nil {
		return invocation{}, errors.New("cli.Config.Open is nil; the application passes its driver's opener")
	}
	if inv.url == "" {
		inv.url = os.Getenv("DATABASE_URL")
	}
	if inv.url == "" {
		return invocation{}, errors.New("no database: pass --url or set DATABASE_URL")
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	inv.runConfig.AllowDrop = inv.runConfig.AllowDrop || allowDrop
	inv.runConfig.AllowTypeChange = inv.runConfig.AllowTypeChange || allowTypeChange
	if given["ledger-table"] {
		inv.runConfig.Ledger.Table = *ledgerTable
	}
	if given["ledger-schema"] {
		inv.runConfig.Ledger.Schema = *ledgerSchema
	}
	if given["lock-wait"] {
		// A negative wait is migrate.LockNoWait's meaning: try once.
		inv.runConfig.Ledger.Lock.Wait = lockWait
	}
	if given["lock-timeout"] {
		inv.runConfig.LockTimeout = lockTimeout
	}
	return inv, nil
}

// knownOwners refuses an --owner that names no contribution, nor "app" when
// the application declares extensions: a misspelt owner would otherwise
// print nothing and read as "nothing to do".
func knownOwners(given []string, cfg Config) error {
	known := map[string]bool{}
	for _, c := range cfg.Contributions {
		known[c.Owner] = true
	}
	if len(cfg.Migrate.Extensions) > 0 {
		known["app"] = true
	}
	for _, o := range given {
		if !known[o] {
			return fmt.Errorf("--owner %q: no contribution has this owner", o)
		}
	}
	return nil
}

// run opens the databases, runs cmd and closes them, returning the exit
// code; an error is printed to stderr and decides the code.
func (inv invocation) run(ctx context.Context, cmd command, stdout, stderr io.Writer) int {
	db, err := inv.cfg.Open(inv.url)
	if err != nil {
		say(stderr, "migrate %s: opening --url: %v\n", cmd.name, err)
		return ExitDatabase
	}
	defer func() { _ = db.Close() }()
	if inv.directURL != "" {
		direct, err := inv.cfg.Open(inv.directURL)
		if err != nil {
			say(stderr, "migrate %s: opening --direct-url: %v\n", cmd.name, err)
			return ExitDatabase
		}
		defer func() { _ = direct.Close() }()
		inv.runConfig.Direct = direct
	}
	code, err := cmd.run(ctx, db, inv, stdout)
	if err != nil {
		say(stderr, "%v\n", err)
		return exitCode(err)
	}
	return code
}

// exitCode is the exit code for an error a migrate call returned:
// ExitLocked for migrate.ErrLocked and migrate.ErrLockTimeout, ExitRefused
// for a refusal (migrate.ErrInvalid, migrate.ErrRefused and the other
// sentinels in refusals), ExitDatabase for anything else, and ExitOK for nil.
func exitCode(err error) int {
	switch {
	case err == nil:
		return ExitOK
	case errors.Is(err, migrate.ErrLocked), errors.Is(err, migrate.ErrLockTimeout):
		return ExitLocked
	case slices.ContainsFunc(refusals, func(r error) bool { return errors.Is(err, r) }):
		return ExitRefused
	default:
		return ExitDatabase
	}
}

// refusals is every sentinel that means "refused": the code, the
// configuration or the data must change. Every other error is the
// database's.
var refusals = []error{
	migrate.ErrInvalid, migrate.ErrBadMigration, migrate.ErrBadLock, migrate.ErrOwnerCycle, migrate.ErrNoLedgerDialect,
	migrate.ErrRefused, migrate.ErrNotInPhase1, migrate.ErrPoolerNeedsDirect,
	migrate.ErrNewerDatabase, migrate.ErrUnknownMigration, migrate.ErrChecksumMismatch,
	migrate.ErrExtensionPrivilege,
	migrate.ErrColumnHoldsNull, migrate.ErrDuplicateKeys, migrate.ErrValueDoesNotConvert, migrate.ErrCheckFailed,
}
