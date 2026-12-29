# Changelog

All notable changes to `github.com/ubgo/sqlb/contrib/driver-sqlite` are documented here. The format follows Keep a Changelog, and versioning is SemVer with the pre-GA convention that `v0.x` may break. Released together with the parent `github.com/ubgo/sqlb` module.

## [Unreleased]

## [0.1.2] - 2026-12-29

### Changed

- `Open` begins every transaction that is not read-only `BEGIN IMMEDIATE` (`DefaultTxLock`, the driver's `_txlock` parameter), so concurrent read-then-write transactions queue under the busy timeout instead of failing `SQLITE_BUSY`; `WithTxLock(TxLockDeferred)` restores SQLite's own `BEGIN`. A hundred goroutines buying ten seats on a file now sell ten, refuse ninety and fail none busy; deferred, 96 to 98 failed busy.
- `busy_timeout` defaults to 30000 rather than 5000: SQLite's busy handler polls, and a hundred writers each holding the lock 20ms passed five seconds.

### Added

- `TxLock`, `TxLockImmediate`, `TxLockDeferred`, `TxLockExclusive`, `DefaultTxLock` and `WithTxLock`.

## [0.1.0] - 2026-10-11

### Added

- `Open` and `Memory`, which open a SQLite database with the pragmas a library-owned schema needs: WAL, a busy timeout, foreign key enforcement and `synchronous=NORMAL`.
- `WithPragma`, `WithoutDefaultPragmas` and `WithMaxOpenConns`.
- The conformance run: `sqlbtest` against an in-memory database and against a file-backed one.

[Unreleased]: https://github.com/ubgo/sqlb/commits/main
