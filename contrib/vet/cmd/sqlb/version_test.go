package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubgo/buildinfo"
)

func TestVersionLine(t *testing.T) {
	info := buildinfo.Info{Version: "v0.1.5", Commit: "1a2b3c4d5e6f7a8b9c0d", BuildTime: "2026-12-12T10:00:00Z", GoVersion: "go1.25.0", GOOS: "linux", GOARCH: "amd64"}
	want := "sqlb v0.1.5 (commit 1a2b3c4d5e6f, built 2026-12-12T10:00:00Z, go1.25.0 linux/amd64)"
	if got := versionLine(info); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	info.Modified = true
	if got := versionLine(info); !strings.Contains(got, "1a2b3c4d5e6f-dirty") {
		t.Fatalf("a modified build must say so: %s", got)
	}
}

func TestRunVersion_JSONAndRefusal(t *testing.T) {
	info := buildinfo.Info{Version: "v0.1.5", Commit: "abc", BuildTime: "t"}
	var out, errb bytes.Buffer
	if code := runVersion([]string{"--json"}, info, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	var got buildinfo.Info
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Version != "v0.1.5" || got.Commit != "abc" {
		t.Fatalf("json %q: %v", out.String(), err)
	}
	if code := runVersion([]string{"--bogus"}, info, &out, &errb); code != 2 {
		t.Fatalf("an unknown argument exits 2, got %d", code)
	}
}

// TestVersion_LdflagsLand builds the binary with the -X flags volt's default
// stamp map passes and runs `sqlb version`: the flags only land when the
// binary links github.com/ubgo/buildinfo, which is the gap a release build
// warned about ("-X target not found") while `sqlb version` did not exist.
func TestVersion_LdflagsLand(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "sqlb")
	ld := "-X github.com/ubgo/buildinfo.Version=v9.8.7 -X github.com/ubgo/buildinfo.Commit=feedfacecafe1234 -X github.com/ubgo/buildinfo.BuildTime=2026-12-12T10:00:00Z"
	build := exec.Command("go", "build", "-trimpath", "-ldflags", ld, "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"version"}, {"--version"}} {
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		s := string(out)
		// "-dirty" follows the commit when the tree this test builds in has
		// uncommitted changes (vcs.modified); a release builds a clean one.
		s = strings.Replace(s, "feedfacecafe-dirty", "feedfacecafe", 1)
		if !strings.HasPrefix(s, "sqlb v9.8.7 (commit feedfacecafe, built 2026-12-12T10:00:00Z, ") {
			t.Fatalf("%v printed %q", args, s)
		}
	}
}
