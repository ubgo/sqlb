#!/usr/bin/env python3
"""Fail when a released command module requires an older release of a module
of this repository than the newest one tagged.

A command module (a go.mod whose root directory holds package main, such as
contrib/vet/cmd/sqlb) is not a library: `go install <module>@<version>` builds
it from exactly the versions its go.mod requires, so a pin left behind ships
the old library to everyone who installs it. contrib/vet/cmd/sqlb required
contrib/vet v0.1.5 while contrib/vet v0.1.6 carried the collation checks, and
nothing said so. A library may require an older release of the core on
purpose (minimum version selection lets its users have a newer one); a
command may not, because it is the end of the chain.

For every command module not marked `internal: true` in its .volt.yml, each
requirement on github.com/ubgo/sqlb or one of its contrib modules must be the
newest tag of that module: a bare vX.Y.Z tag for the root, <dir>/vX.Y.Z for a
module in <dir>. Tags are read from git, so run it in a checkout that has them
(`git fetch --tags`); a module this repository has no tag for fails closed,
naming it, rather than passing a pin nothing was compared with.

The order this enforces is the release order in CONTRIBUTING.md: release the
libraries, then raise the command's pins to them in a pull request, then
release the command.

usage: check-cli-pins.py [repo-root]
"""

import os
import re
import subprocess
import sys

ROOT_MODULE = "github.com/ubgo/sqlb"
VERSION = re.compile(r"^v(\d+)\.(\d+)\.(\d+)$")


def semver(v):
    m = VERSION.match(v)
    return tuple(int(x) for x in m.groups()) if m else None


def newest_tags(root):
    """The newest release tag of every module, by its directory ("." for the root)."""
    out = subprocess.run(["git", "-C", root, "tag", "-l"], check=True, capture_output=True, text=True).stdout.split()
    newest = {}
    for tag in out:
        prefix, _, version = tag.rpartition("/")
        key = prefix or "."
        v = semver(version)
        if v is None:
            continue
        if key not in newest or v > newest[key][0]:
            newest[key] = (v, version)
    return {k: v[1] for k, v in newest.items()}


def command_modules(root):
    """Every released module whose own directory holds package main."""
    found = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if not d.startswith(".") and d not in ("testdata", "docsi")]
        if "go.mod" not in filenames or dirpath == root:
            continue
        volt = os.path.join(dirpath, ".volt.yml")
        if os.path.exists(volt) and re.search(r"^internal:\s*true", open(volt).read(), re.M):
            continue
        mains = [f for f in filenames if f.endswith(".go") and not f.endswith("_test.go")
                 and re.search(r"^package main\b", open(os.path.join(dirpath, f)).read(), re.M)]
        if mains:
            found.append(os.path.relpath(dirpath, root))
    return sorted(found)


def requirements(gomod):
    """The (module, version) pairs a go.mod requires, direct and indirect."""
    text = open(gomod).read()
    reqs = []
    for block in re.findall(r"^require\s*\((.*?)^\)", text, re.S | re.M):
        reqs += re.findall(r"^\s*(\S+)\s+(v\S+)", block, re.M)
    reqs += re.findall(r"^require\s+(\S+)\s+(v\S+)", text, re.M)
    return reqs


def main():
    root = os.path.abspath(sys.argv[1] if len(sys.argv) > 1 else ".")
    tags = newest_tags(root)
    commands = command_modules(root)
    if not commands:
        print("check-cli-pins: found no command module; the scan matched nothing", file=sys.stderr)
        return 1
    failures = []
    checked = 0
    for cmd in commands:
        for mod, version in requirements(os.path.join(root, cmd, "go.mod")):
            if mod != ROOT_MODULE and not mod.startswith(ROOT_MODULE + "/"):
                continue
            rel = "." if mod == ROOT_MODULE else mod[len(ROOT_MODULE) + 1:]
            if not os.path.exists(os.path.join(root, rel, "go.mod")):
                continue
            checked += 1
            want = tags.get(rel)
            if want is None:
                failures.append(f"{cmd} requires {mod} {version}, and this checkout has no tag of {rel}: fetch the tags (git fetch --tags) and run again")
            elif version != want:
                failures.append(f"{cmd} requires {mod} {version}, and the newest release is {want}: raise the pin, so `go install` of the command builds the release")
    if checked == 0:
        print(f"check-cli-pins: the command modules {commands} require no module of this repository; the scan matched nothing", file=sys.stderr)
        return 1
    for f in failures:
        print("check-cli-pins: " + f, file=sys.stderr)
    if failures:
        return 1
    print(f"check-cli-pins: {checked} pins in {len(commands)} command module(s) are the newest releases")
    return 0


if __name__ == "__main__":
    sys.exit(main())
