package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// B-095: under systemd the stop signal goes to sentineld alone, which stops
// each program with its own stop_signal. With the default control-group
// every program would get SIGTERM from systemd at once. What systemd does
// with the installed unit is checked in tests/packaging/lifecycle.sh
// (sequence H).
func TestUnitStopsOnlySentineld(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/systemd/sentineld.service")
	if err != nil {
		t.Fatal(err)
	}
	var modes []string
	for line := range strings.Lines(string(raw)) {
		if mode, ok := strings.CutPrefix(strings.TrimSpace(line), "KillMode="); ok {
			modes = append(modes, mode)
		}
	}
	if !slices.Equal(modes, []string{"mixed"}) {
		t.Errorf("KillMode= %q in the packaged unit, want mixed, once", modes)
	}
}
