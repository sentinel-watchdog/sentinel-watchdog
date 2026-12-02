package main

import (
	"os"
	"syscall"
	"testing"
)

// TestMain runs the tests with umask 022. They write files under
// t.TempDir(), whose directories get mode 0777 &^ umask, and the code under
// test rightly refuses group-writable directories: with the umask 002 of
// many Linux desktops these tests would fail (docs/development.md, "Test levels").
//
// With helperEnv set, the test binary acts as sentinelctl instead, so a
// test can give it a real closed pipe.
func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "run" {
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	syscall.Umask(0o022)
	m.Run()
}

const helperEnv = "SENTINELCTL_TEST_HELPER"
