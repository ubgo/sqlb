// Package versioneddir is a versioned migration directory exactly as
// `migrate diff` writes one: the six generations of the versioned engine
// tests' ladder on Postgres, one generated file each, index.go and
// migrations.sum. It is compiled with the enginetest module, so the
// generator's Go is proven to build, and TestVersioned_GeneratedDirectory
// requires the compiled values, the files' bytes and the sum to be what Diff
// and the generator write today. Regenerate it with
// go test -run TestVersioned_GeneratedDirectory -update-versioned.
package versioneddir
