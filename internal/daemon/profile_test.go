package daemon

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// The example profile linux-server (D10) is a configuration to install as
// is: the real loader and the real supervisor, validating as root would
// run it (ValidationModules), accept it without an error or a warning,
// and it enables what it promises. Every file of the directory is copied,
// as the packages ship it. A run as root on real hosts is in
// tests/packaging/lifecycle.sh (sequence A).
func TestLinuxServerProfile(t *testing.T) {
	dir := copyPrivate(t, "../../configs/examples/linux-server")
	reg, err := ValidationModules()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Validate(reg, filepath.Join(dir, "sentinel.yaml"), false)
	if err != nil {
		t.Fatalf("linux-server: %v", err)
	}
	if len(cfg.Warnings) != 0 || len(cfg.IgnoredDirs) != 0 {
		t.Errorf("linux-server warnings %v, ignored directories %v", cfg.Warnings, cfg.IgnoredDirs)
	}

	sup, ok := cfg.Module("supervisor")
	if !ok || !sup.Enabled {
		t.Fatalf("supervisor = %+v, want enabled", sup)
	}
	var switches struct {
		Processes      bool `yaml:"processes"`
		SystemdRestart bool `yaml:"systemd_restart"`
	}
	if err := sup.Central.Decode(&switches); err != nil || !switches.Processes || switches.SystemdRestart {
		t.Errorf("supervisor switches %+v (%v), want processes true, systemd_restart false", switches, err)
	}
	// What each file promises, entry by entry (re-review 3e-4 R7): an
	// empty list or a job as root would load without a warning too.
	var got []map[string]any
	for _, f := range sup.Files {
		var doc struct {
			Services []map[string]any `yaml:"services"`
			Jobs     []map[string]any `yaml:"jobs"`
		}
		if err := f.Decode(&doc); err != nil {
			t.Fatalf("%s: %v", f.File, err)
		}
		got = append(got, doc.Services...)
		got = append(got, doc.Jobs...)
	}
	want := []map[string]any{
		{"name": "local-web", "url": "http://127.0.0.1/", "check_interval": "1m"},
		{"name": "journald", "unit": "systemd-journald.service"},
		{"name": "disk-usage", "schedule": "@hourly", "script": "exec df -P /", "user": "nobody"},
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(g map[string]any) bool { return reflect.DeepEqual(g, w) }) {
			t.Errorf("linux-server has no entry %v; entries: %v", w, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("linux-server has %d entries, want %d: %v", len(got), len(want), got)
	}
}
