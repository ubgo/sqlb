#!/usr/bin/env python3
"""Read a `go test -json` report of an engine run and fail unless the engine ran.

Every engine proof here skips loudly when its server is missing, and `go test`
prints `ok` for a package whose tests all skipped. A run whose DSN never reached
the tests therefore looks green. This script is what makes the manual engine
jobs in .github/workflows/test.yml fail instead:

  - any test or package that failed fails the run;
  - any test of this engine that skipped because its server or an extension it
    needs was missing fails the run, naming the test and its reason;
  - every test named with --require must have passed, so a run that skipped a
    whole package for any other reason is caught as well.

Every skip is printed with its reason, so the ones that remain are read rather
than counted.

usage: check-engine-run.py --engine postgres|mysql [--require pkg-suffix:TestName]... report.json
"""

import argparse
import json
import re
import sys

# What a test prints when it skips because this engine's server, or something
# the server must ship, is missing. The other engine's variable is not here:
# in the Postgres job a MySQL case skips by design.
MISSING = {
    "postgres": [
        r"SQLB_PG_DSN",
        r"Postgres proof did not run",
        r"migratetest\.Postgres was given no DSN",
        r"this server does not ship",
    ],
    "mysql": [
        r"SQLB_MYSQL_DSN",
        r"MySQL proof did not run",
    ],
}

# Tests whose skip is the assertion: they pin the loud skip itself.
EXPECTED_SKIPS = {
    "TestPostgres_SkipsWithoutADSN/no_dsn",
}


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--engine", required=True, choices=sorted(MISSING))
    ap.add_argument("--require", action="append", default=[], metavar="PKG_SUFFIX:TEST")
    ap.add_argument("report")
    args = ap.parse_args()
    missing = re.compile("|".join(MISSING[args.engine]))

    output: dict[tuple[str, str], list[str]] = {}
    result: dict[tuple[str, str], str] = {}
    failed_pkgs: list[str] = []
    events = 0
    with open(args.report, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line.startswith("{"):
                continue
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                continue
            events += 1
            pkg, test, action = ev.get("Package", ""), ev.get("Test", ""), ev.get("Action", "")
            if action == "output" and test:
                output.setdefault((pkg, test), []).append(ev.get("Output", ""))
            elif action in ("pass", "fail", "skip"):
                if test:
                    result[(pkg, test)] = action
                elif action == "fail":
                    failed_pkgs.append(pkg)

    problems: list[str] = []
    if events == 0:
        problems.append("the report holds no test events: the run did not start")
    for pkg in failed_pkgs:
        problems.append(f"package failed: {pkg}")
    for (pkg, test), action in sorted(result.items()):
        if action == "fail" and "/" not in test:
            problems.append(f"test failed: {pkg} {test}")

    skips = []
    for (pkg, test), action in sorted(result.items()):
        if action != "skip":
            continue
        reason = " ".join(
            l.strip() for l in output.get((pkg, test), []) if not l.startswith(("=== ", "--- "))
        ).strip()
        skips.append((pkg, test, reason))
        if test not in EXPECTED_SKIPS and missing.search(reason):
            problems.append(f"skipped for a missing {args.engine} server or extension: {pkg} {test}: {reason}")

    for want in args.require:
        suffix, _, test = want.rpartition(":")
        hits = [a for (p, t), a in result.items() if t == test and p.endswith(suffix)]
        if hits != ["pass"]:
            problems.append(f"required test did not pass: {suffix} {test} ({hits or 'not run'})")

    print(f"{len(skips)} skipped tests:")
    for pkg, test, reason in skips:
        print(f"  {pkg} {test}: {reason}")
    for (pkg, test), action in sorted(result.items()):
        if action == "fail":
            print(f"\n--- output of {pkg} {test}:")
            print("".join(output.get((pkg, test), [])[-60:]), end="")
    if problems:
        print(f"\n{args.engine} engine run FAILED:")
        for p in problems:
            print(f"  {p}")
        return 1
    print(f"\nok: the {args.engine} engine run executed ({sum(1 for a in result.values() if a == 'pass')} tests passed)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
