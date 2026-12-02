package daemon

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The exit statuses of the validate commands (B-050): valid, refused, or
// undecided when only unset variables are to blame or the result cannot be
// written.
func TestWriteValidation(t *testing.T) {
	tests := []struct {
		name    string
		central string
		failing bool // the writer fails every write
		want    int
		output  string
	}{
		{"valid", "", false, ValidationValid, "configuration is valid"},
		{"refused", "modules:\n  firewall: {enabled: true}\n", false, ValidationRefused, "error: "},
		{"only an unset variable", "notifications:\n  channels:\n    - {name: w, type: webhook, url: \"${SENTINEL_TEST_UNSET_URL}\"}\n",
			false, ValidationUndecided, `"SENTINEL_TEST_UNSET_URL" is not set`},
		{"valid, unwritable", "", true, ValidationUndecided, ""},
		{"refused, unwritable", "modules:\n  firewall: {enabled: true}\n", true, ValidationUndecided, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			main := filepath.Join(dir, "sentinel.yaml")
			body := "version: 1\ndaemon:\n  state_dir: " + filepath.Join(dir, "state") + "\n" + tt.central
			if err := os.WriteFile(main, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			reg, err := ValidationModules()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := Validate(reg, main, false)
			var out strings.Builder
			var w io.Writer = &out
			if tt.failing {
				w = failWriter{}
			}
			if got := WriteValidation(w, cfg, err); got != tt.want {
				t.Errorf("status %d, want %d; output:\n%s", got, tt.want, out.String())
			}
			if !strings.Contains(out.String(), tt.output) {
				t.Errorf("output lacks %q:\n%s", tt.output, out.String())
			}
		})
	}
}

// failWriter fails every write, as a closed pipe does.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
