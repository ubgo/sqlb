package main

import (
	"fmt"
	"io"

	"github.com/ubgo/buildinfo"
)

// runVersion prints what this binary is: its version, the commit and time it
// was built from, and the Go toolchain and platform. A release built by volt
// stamps the three build fields into github.com/ubgo/buildinfo through
// ldflags; `go install …@vX` carries the module version, and its commit and
// time only when the build saw a git checkout, so the rest reads "unknown".
// --json prints the same as one JSON object. Exit status 0, or 2 for an
// unknown argument.
func runVersion(args []string, info buildinfo.Info, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		switch a {
		case "--json", "-json":
			asJSON = true
		default:
			_, _ = fmt.Fprintf(stderr, "sqlb version: unknown argument %q\n%s\n", a, usage)
			return 2
		}
	}
	if asJSON {
		b, err := info.JSON()
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	}
	_, _ = fmt.Fprintln(stdout, versionLine(info))
	return 0
}

// versionLine is the one-line form: sqlb v0.1.5 (commit 1a2b3c4, built
// 2026-12-12T10:00:00Z, go1.25.0 linux/amd64).
func versionLine(info buildinfo.Info) string {
	commit := info.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if info.Modified {
		commit += "-dirty"
	}
	return fmt.Sprintf("sqlb %s (commit %s, built %s, %s %s/%s)", info.Version, commit, info.BuildTime, info.GoVersion, info.GOOS, info.GOARCH)
}
