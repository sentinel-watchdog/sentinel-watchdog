package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The command line of 1.0 (docs/compatibility.md): every flag of the frozen
// list is still accepted, and each outcome of -validate keeps its exit
// status. A failure means a stable surface broke: change the code, not the
// list, unless the change waits for 2.0.
func TestCompatCommandLine(t *testing.T) {
	data, err := os.ReadFile("testdata/compat/cli.txt")
	if err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCmd("-h")
	if code != 0 {
		t.Fatalf("-h: exit %d", code)
	}
	var have []string
	for _, m := range regexp.MustCompile(`(?m)^  -(\S+)`).FindAllStringSubmatch(errOut, -1) {
		have = append(have, m[1])
	}
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, f := range strings.Fields(line) {
			if !slices.Contains(have, strings.TrimPrefix(f, "-")) {
				t.Errorf("flag %s is gone; flags now: %v", f, have)
			}
		}
	}
}

// The exit statuses of 1.0, as numbers (D-107).
func TestCompatExitStatus(t *testing.T) {
	t.Setenv("SENTINEL_TEST_UNSET_URL", "") // restores the old value at the end
	if err := os.Unsetenv("SENTINEL_TEST_UNSET_URL"); err != nil {
		t.Fatal(err)
	}
	valid, _ := writeConfig(t, "")
	invalid, _ := writeConfig(t, "no_such_key: 1\n")
	unset, _ := writeConfig(t, unsetChannel)
	tests := []struct {
		name string
		args []string
		code int
	}{
		{"valid", []string{"-validate", "-config", valid}, 0},
		{"invalid", []string{"-validate", "-config", invalid}, 1},
		{"usage", []string{"-nope"}, 2},
		{"undecided", []string{"-validate", "-config", unset}, 3},
		{"version", []string{"-version"}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if code, out, errOut := runCmd(tt.args...); code != tt.code {
				t.Errorf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tt.code, out, errOut)
			}
		})
	}
}
