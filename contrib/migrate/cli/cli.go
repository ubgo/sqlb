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
//	ledger split        migrate.SplitLedger: write old ledger tables back from the central ledger
//	ledger drop-source  migrate.DropLedgerSource: drop an old ledger table once the central ledger records every row
//	lint    the plan, or with --files the versioned files, against sqlb's safety codes (migrate.Lint, migrate.LintFiles); --stale-hints adds SB501; fails on any not --ignore'd
//	prune   drop what one owner no longer contributes (migrate.PlanPrune, migrate.Prune),
//	        after the operator types the owner's name
//
// and, for an application in versioned mode, which reviews every change as
// a generated Go file before it reaches a database:
//
//	diff <name>       write the next migration file (migrate.Diff), index.go and migrations.sum
//	check             the CI gate (migrate.CheckFiles), with no database
//	up                apply the pending files (migrate.Up)
//	rebase <version>  write a merged branch's file again after the target's files (migrate.Rebase)
//
// Adopting the old ledgers named in migrate.Config.Legacy needs no command
// of its own: status lists the rows they would adopt (OwnerStatus.Adopting),
// which is the adoption's dry run, and apply adopts them. The two ledger
// commands are the way back from that adoption and its end.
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
	// Migrations is the application's versioned directory as it compiles it,
	// the Directory variable of the generated index.go, which diff, check,
	// up and rebase read; nil refuses those commands. diff and rebase write
	// the next files to disk, and the binary must be built again before the
	// next command reads them; diff, rebase and check refuse a binary whose
	// directory does not match migrations.sum on disk.
	Migrations *migrate.Directory
	// MigrationsDir is where the directory's files are on disk, which diff
	// and rebase write into and check reads migrations.sum from; empty is
	// "migrations". --dir overrides it. The package name of a file written
	// is index.go's when it exists, otherwise the directory's base name.
	MigrationsDir string
	// Stdout receives a command's output, text or JSON; nil is os.Stdout.
	Stdout io.Writer
	// Stderr receives usage and errors; nil is os.Stderr.
	Stderr io.Writer
	// Stdin is where prune reads the owner's name the operator types to
	// confirm the drops; nil is os.Stdin. A script confirms by piping the
	// name in.
	Stdin io.Reader
}

// The exit codes Main returns. A script decides on the code; the output says
// why.
const (
	// ExitOK is a command that did what it was asked: apply brought the
	// database to the definitions or found nothing to do, plan, sql and
	// status printed what they read, drift found no difference, lint reported nothing it was not told
	// to ignore, prune dropped what the operator confirmed or found nothing
	// to drop, diff and rebase wrote their file or found nothing to write,
	// check passed, up applied the pending files or found none.
	ExitOK = 0
	// ExitDifference is drift finding a difference, lint reporting a code
	// not passed to --ignore, or status --strict
	// finding an owner behind this release (changes pending) or ahead of it
	// (the database newer), or check finding definitions no file holds or a
	// newest file that renders differently now, or up finding the database
	// other than the definitions once every file ran. Legacy rows to adopt and statements to record
	// without running are not behind: apply writes only their ledger rows,
	// so status --strict judges a database as migrate.Check does.
	ExitDifference = 1
	// ExitRefused is a run refused, with nothing of the refused owner
	// changed: a command line Main cannot run (an unknown command or flag,
	// --owner on apply, no database URL, ledger drop-source without its
	// --confirm), an old ledger drop-source will not drop
	// (migrate.ErrLedgerSourceNotRecorded), a contribution or Config
	// migrate.ErrInvalid refuses, a plan migrate.Auto refuses
	// (migrate.ErrRefused), a database a newer release migrated, a legacy
	// ledger that does not adopt, a missing extension privilege, or a change
	// whose rows refused it (a NULL, a duplicate key, a value that does not
	// convert), a prune the operator did not confirm or whose drop list
	// moved since it was printed (migrate.ErrPruneChanged). The code or the
	// data must change, not the timing.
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
	name, rest := args[0], args[1:]
	if name == "ledger" {
		if len(rest) == 0 {
			say(stderr, "migrate ledger: no subcommand given: split or drop-source\n%s", seeHelp)
			return ExitRefused
		}
		name, rest = name+" "+rest[0], rest[1:]
	}
	cmd, ok := commandNamed(name)
	if !ok {
		say(stderr, "migrate: unknown command %q\n%s", name, seeHelp)
		return ExitRefused
	}
	inv, err := parse(cmd, rest, cfg)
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
  ledger split        write the legacy ledger tables back from the ledger, so an older release that reads one can run again
  ledger drop-source  drop a legacy ledger table once the ledger records every row it holds
  lint     print the plan's safety findings (SB codes); exit 1 on any not ignored
  prune    drop the tables one owner left behind, after you type the owner to confirm

versioned mode (cli.Config.Migrations, the generated index.go's Directory):
  diff NAME        write the next migration file, index.go and migrations.sum; rebuild before the next command
  check            the CI gate, no database: the sum, the order, nothing left to diff, the newest file renders the same
  up               apply the pending migration files, each operation with its ledger row
  rebase VERSION   write that file again after every other file, under a new version (after a merge); rebuild after

flags:
  --url URL              the database (default $DATABASE_URL)
  --direct-url URL       a connection without a transaction pooler, for CREATE INDEX CONCURRENTLY
  --allow-drop           drop what the contributions retired
  --allow-type-change    change a column's type in a way that is not a widening
  --owner OWNER          only this owner's output, repeatable (plan, sql, status, drift, lint; never apply);
                         prune: the one owner to prune, required, "app" for extensions
  --drop-extensions      drop the extensions a run created that nothing declares (prune, with --owner app)
  --ignore CODE          a lint code not to fail on, repeatable (lint)
  --files                lint the versioned directory's newest file instead of the plan; no database (lint)
  --file VERSION         lint this versioned file, repeatable; implies --files (lint)
  --stale-hints          also report rename hints no longer needed, SB501 (lint)
  --format text|json     the output's form (default text; not sql or prune)
  --ledger-table NAME    the ledger table (default the application's)
  --ledger-schema NAME   the ledger table's schema, Postgres and MySQL (default the application's)
  --lock-wait DURATION   how long the command waits for the migration lock; negative tries once (apply, ledger split, ledger drop-source)
  --lock-timeout DURATION  how long each change waits for a table's lock (apply)
  --strict               exit 1 when an owner has changes pending or is ahead of this release (status)
  --from TABLE           a legacy ledger table of Config.Legacy, schema-qualified when its entry names a schema:
                         repeatable, default every one (ledger split); the one to drop, required (ledger drop-source)
  --dry-run              print what would be written or dropped; nothing is (ledger split, ledger drop-source)
  --confirm TABLE        the table to drop, typed again; required unless --dry-run (ledger drop-source)
  --dir DIR              the migration directory on disk (default the application's, or migrations) (diff, check, rebase)
  --baseline             write the first file as a baseline for databases apply already brought to these definitions (diff)
  --baseline VERSION     record every file up to VERSION without running it, on a database that records none (up)
  --allow-out-of-order   apply a pending file older than the newest applied one (up)

exit codes:
  0  done, or nothing to do
  1  drift found a difference, lint a code not ignored, status --strict found changes pending or an owner ahead, check failed on pending changes or a file that renders differently, or up left the database other than the definitions
  2  refused: the command line, the definitions, the plan or the data, or a prune not confirmed; nothing of that owner changed;
     or drop-source found rows the ledger does not record, and dropped nothing
  3  locked: another process holds the migration lock, or a table's lock was not taken in time
  4  a database error
`

// command is one command: its name, the flags it reads beyond --url,
// --direct-url, --ledger-table and --ledger-schema, which every command
// reads, and what it does with the database.
type command struct {
	name string
	// format, owner, allow, lockWait, lockTimeout, strict, from, dryRun
	// and confirm say which optional flags the command reads; a flag a
	// command does not read is not defined for it, so giving one is a usage
	// error rather than silently nothing.
	format, owner, allow, lockWait, lockTimeout, strict, from, dryRun, confirm bool
	// oneFrom requires exactly one --from: the table a command acts on.
	oneFrom bool
	// prune reads --owner once, as the owner to prune rather than a filter,
	// whether or not a contribution has it, and --drop-extensions; ignore
	// reads --ignore.
	prune, ignore bool
	// versioned is a versioned-mode command, refused without
	// Config.Migrations; noDB opens no database and reads no --url; arg
	// names the one positional argument it takes, empty for none.
	versioned, noDB bool
	arg             string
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
	{name: "apply", format: true, refuseOwner: true, allow: true, lockWait: true, lockTimeout: true, run: runApply},
	{name: "ledger split", format: true, lockWait: true, from: true, dryRun: true, run: runSplit},
	{name: "ledger drop-source", format: true, lockWait: true, from: true, oneFrom: true, dryRun: true, confirm: true, run: runDropSource},
	{name: "lint", format: true, owner: true, allow: true, ignore: true, run: runLint},
	{name: "prune", prune: true, lockWait: true, lockTimeout: true, run: runPrune},
	{name: "diff", versioned: true, noDB: true, arg: "NAME", allow: true, run: runDiff},
	{name: "check", versioned: true, noDB: true, allow: true, run: runCheck},
	{name: "up", versioned: true, lockWait: true, lockTimeout: true, run: runUp},
	{name: "rebase", versioned: true, noDB: true, arg: "VERSION", allow: true, run: runRebase},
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
	// from is the --from values, the legacy ledger tables a ledger command
	// acts on.
	from []string
	// dryRun is --dry-run: Config.DryRun for a ledger command.
	dryRun bool
	// dropExtensions is prune's --drop-extensions.
	dropExtensions bool
	// ignore is lint's --ignore codes.
	ignore []migrate.LintCode
	// arg is the command's positional argument; dir is --dir or the
	// configured directory; baseline and baselineVersion are diff's and
	// up's --baseline; outOfOrder is --allow-out-of-order.
	arg             string
	dir             string
	baseline        bool
	baselineVersion string
	outOfOrder      bool
	// files is lint's --files or --file: the versioned directory's files
	// are linted, with no database; fileVersions are the --file versions,
	// none meaning the newest; staleHints is --stale-hints.
	files        bool
	fileVersions owners
	staleHints   bool
}

// owners is a repeatable flag, --owner or --ignore: one value per use.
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
	if cmd.owner || cmd.refuseOwner || cmd.prune {
		fs.Var(&only, "owner", "")
	}
	if cmd.prune {
		fs.BoolVar(&inv.dropExtensions, "drop-extensions", false, "")
	}
	var ignored owners
	if cmd.ignore {
		fs.Var(&ignored, "ignore", "")
		fs.BoolVar(&inv.files, "files", false, "")
		fs.Var(&inv.fileVersions, "file", "")
		fs.BoolVar(&inv.staleHints, "stale-hints", false, "")
	}
	var allowDrop, allowTypeChange bool
	if cmd.allow {
		fs.BoolVar(&allowDrop, "allow-drop", false, "")
		fs.BoolVar(&allowTypeChange, "allow-type-change", false, "")
	}
	var lockWait, lockTimeout time.Duration
	if cmd.lockWait {
		fs.DurationVar(&lockWait, "lock-wait", 0, "")
	}
	if cmd.lockTimeout {
		fs.DurationVar(&lockTimeout, "lock-timeout", 0, "")
	}
	if cmd.strict {
		fs.BoolVar(&inv.strict, "strict", false, "")
	}
	var from owners
	if cmd.from {
		fs.Var(&from, "from", "")
	}
	if cmd.dryRun {
		fs.BoolVar(&inv.dryRun, "dry-run", false, "")
	}
	var confirm string
	if cmd.confirm {
		fs.StringVar(&confirm, "confirm", "", "")
	}
	inv.dir = cfg.MigrationsDir
	if inv.dir == "" {
		inv.dir = "migrations"
	}
	switch cmd.name {
	case "diff":
		fs.BoolVar(&inv.baseline, "baseline", false, "")
		fs.StringVar(&inv.dir, "dir", inv.dir, "")
	case "check", "rebase":
		fs.StringVar(&inv.dir, "dir", inv.dir, "")
	case "up":
		fs.StringVar(&inv.baselineVersion, "baseline", "", "")
		fs.BoolVar(&inv.outOfOrder, "allow-out-of-order", false, "")
	}
	if cmd.arg != "" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		inv.arg, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return invocation{}, err
	}
	if fs.NArg() > 0 && cmd.arg != "" && inv.arg == "" {
		inv.arg = fs.Arg(0)
		if fs.NArg() > 1 {
			return invocation{}, fmt.Errorf("unexpected argument %q", fs.Arg(1))
		}
	} else if fs.NArg() > 0 {
		return invocation{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if cmd.arg != "" && inv.arg == "" {
		return invocation{}, fmt.Errorf("%s needs its %s", cmd.name, cmd.arg)
	}
	if cmd.versioned && cfg.Migrations == nil {
		return invocation{}, errors.New("cli.Config.Migrations is nil; an application in versioned mode passes its migration directory's Directory")
	}
	if cmd.refuseOwner && len(only) > 0 {
		return invocation{}, errors.New("--owner is refused on apply: an apply always runs every owner, because the ledger is judged as a whole")
	}
	if cmd.oneFrom && len(from) != 1 {
		return invocation{}, errors.New("--from names the one legacy ledger table to drop, once")
	}
	if cmd.confirm && !inv.dryRun && confirm != from[0] {
		return invocation{}, fmt.Errorf("dropping %s cannot be undone: type the table again with --confirm %s, or look first with --dry-run", from[0], from[0])
	}
	inv.from = from
	switch format {
	case "text":
	case "json":
		inv.json = true
	default:
		return invocation{}, fmt.Errorf("--format is text or json, not %q", format)
	}
	switch {
	case cmd.prune && len(only) != 1:
		return invocation{}, errors.New("prune needs one --owner: the owner whose leftover tables are dropped, or app with --drop-extensions")
	case !cmd.prune:
		if err := knownOwners(only, cfg); err != nil {
			return invocation{}, err
		}
	}
	for _, code := range ignored {
		if !slices.Contains(migrate.LintCodes(), migrate.LintCode(code)) {
			return invocation{}, fmt.Errorf("--ignore %q: not a lint code; the codes are SB101 to SB402, each in docs/migrate/lint.md", code)
		}
		inv.ignore = append(inv.ignore, migrate.LintCode(code))
	}
	inv.owners = only
	inv.files = inv.files || len(inv.fileVersions) > 0
	if inv.files && cfg.Migrations == nil {
		return invocation{}, errors.New("--files lints the versioned directory, and cli.Config.Migrations is nil")
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	inv.runConfig.AllowDrop = inv.runConfig.AllowDrop || allowDrop
	inv.runConfig.AllowTypeChange = inv.runConfig.AllowTypeChange || allowTypeChange
	if cmd.noDB || inv.files {
		return inv, nil
	}
	if cfg.Open == nil {
		return invocation{}, errors.New("cli.Config.Open is nil; the application passes its driver's opener")
	}
	if inv.url == "" {
		inv.url = os.Getenv("DATABASE_URL")
	}
	if inv.url == "" {
		return invocation{}, errors.New("no database: pass --url or set DATABASE_URL")
	}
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
	inv.runConfig.DryRun = inv.runConfig.DryRun || inv.dryRun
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
	if cmd.noDB || inv.files {
		code, err := cmd.run(ctx, nil, inv, stdout)
		if err != nil {
			say(stderr, "%v\n", err)
			return exitCode(err)
		}
		return code
	}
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
	case errors.Is(err, migrate.ErrPending), errors.Is(err, migrate.ErrRendersDifferently):
		return ExitDifference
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
	migrate.ErrNewerDatabase, migrate.ErrUnknownMigration, migrate.ErrChecksumMismatch, migrate.ErrPruneChanged,
	migrate.ErrExtensionPrivilege, migrate.ErrLedgerSourceNotRecorded,
	migrate.ErrColumnHoldsNull, migrate.ErrDuplicateKeys, migrate.ErrValueDoesNotConvert, migrate.ErrCheckFailed,
	migrate.ErrOutOfOrder, migrate.ErrNotClean, migrate.ErrBadDirectory, errSumMismatch,
}
