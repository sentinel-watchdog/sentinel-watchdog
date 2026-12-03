package config

import (
	"os"
	"path/filepath"
	"testing"
)

// The paths of 1.0 (docs/compatibility.md): where the central file is
// looked for, and where a configuration that names nothing puts the
// control socket and the state. Scripts, units and packages use them.
func TestCompatDefaultPaths(t *testing.T) {
	if DefaultMainFile != "/etc/sentinel/sentinel.yaml" {
		t.Errorf("central file %s", DefaultMainFile)
	}
	main := filepath.Join(t.TempDir(), "sentinel.yaml")
	if err := os.WriteFile(main, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(LoadOptions{MainFile: main})
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Daemon
	if d.Socket != "/run/sentinel/sentinel.sock" || d.StateDir != "/var/lib/sentinel" || d.SocketMode != 0o660 {
		t.Errorf("defaults: socket %s (mode %o), state %s", d.Socket, d.SocketMode, d.StateDir)
	}
}
