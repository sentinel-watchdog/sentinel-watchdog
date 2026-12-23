package main

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/jsonshape"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/transport"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
)

// The command line of 1.0 (docs/compatibility.md): every command of the
// frozen list still runs, with every flag it had, and each outcome keeps
// its exit status. The usage text itself is not stable. A failure means a
// stable surface broke: change the code, not the list, unless the change
// waits for 2.0.
func TestCompatCommandLine(t *testing.T) {
	data, err := os.ReadFile("testdata/compat/cli.txt")
	if err != nil {
		t.Fatal(err)
	}
	flagRe := regexp.MustCompile(`(?m)^  -(\S+)`)
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var command, flags []string
		for _, w := range strings.Fields(line) {
			if strings.HasPrefix(w, "-") {
				flags = append(flags, strings.TrimPrefix(w, "-"))
			} else {
				command = append(command, w)
			}
		}
		t.Run(strings.Join(command, " "), func(t *testing.T) {
			if len(flags) == 0 {
				if code, _, errOut := runCmd(command...); code != 0 {
					t.Fatalf("exit %d: %s", code, errOut)
				}
				return
			}
			code, _, errOut := runCmd(append(command, "-h")...)
			if code != 0 {
				t.Fatalf("-h: exit %d: %s", code, errOut)
			}
			var have []string
			for _, m := range flagRe.FindAllStringSubmatch(errOut, -1) {
				have = append(have, m[1])
			}
			for _, f := range flags {
				if !slices.Contains(have, f) {
					t.Errorf("flag -%s is gone; flags now: %v", f, have)
				}
			}
		})
	}
}

// The exit statuses of 1.0, as numbers: scripts and package hooks test
// them (D-107).
func TestCompatExitStatus(t *testing.T) {
	unsetEnv(t, "SENTINEL_TEST_UNSET_URL")
	tests := []struct {
		name string
		args []string
		code int
	}{
		{"valid", []string{"validate", "-config", writeConfig(t, "")}, 0},
		{"invalid", []string{"validate", "-config", writeConfig(t, "no_such_key: 1\n")}, 1},
		{"daemon unreachable", []string{"status", "-socket", filepath.Join(t.TempDir(), "none.sock")}, 1},
		{"usage", []string{"validate", "-nope"}, 2},
		{"unknown command", []string{"frobnicate"}, 2},
		{"-h", []string{"-h"}, 0},
		{"-help", []string{"-help"}, 0},
		{"--help", []string{"--help"}, 0},
		{"undecided", []string{"validate", "-config",
			writeConfig(t, "notifications:\n  channels:\n    - {name: w, type: webhook, url: \"${SENTINEL_TEST_UNSET_URL}\"}\n")}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if code, out, errOut := runCmd(tt.args...); code != tt.code {
				t.Errorf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tt.code, out, errOut)
			}
		})
	}
}

// A 1.x sentinelctl shows the answer of a later 1.x daemon (D-108): every
// frozen 1.0 result, with an unknown member added to each of its objects,
// is rendered without an error. The samples are read where the daemon and
// the supervisor keep them, so that every result their tests freeze is
// rendered here too.
func TestCompatRenderIgnoresUnknownMembers(t *testing.T) {
	commands := map[string]api.Command{}
	for _, c := range []api.Command{api.CoreStatus, api.CoreModules, api.CoreEvents, api.CoreAudit, api.CoreReload,
		api.SupervisorList, api.SupervisorStatus, api.SupervisorDisable} {
		commands[c.Name] = c
	}
	commands[api.SupervisorLogs.Name] = api.SupervisorLogs
	// Sample files named after a variant or a shared result type, not a command.
	commands["supervisor.action"] = api.SupervisorDisable
	commands["core.status-ignored"], commands["core.status-broken"] = api.CoreStatus, api.CoreStatus
	commands["core.status-stopping"] = api.CoreStatus
	commands["core.audit-broken"], commands["core.reload-variants"] = api.CoreAudit, api.CoreReload
	daemon, err := filepath.Glob("../../internal/daemon/testdata/compat/results/*.json")
	if err != nil {
		t.Fatal(err)
	}
	module, err := filepath.Glob("../../internal/modules/supervisor/testdata/compat/supervisor.*.json")
	if err != nil || len(daemon) == 0 || len(module) == 0 {
		t.Fatalf("samples: %v %v %v", daemon, module, err)
	}
	for _, f := range append(daemon, module...) {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		cmd, ok := commands[name]
		if !ok {
			t.Errorf("%s: no command", name)
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		results := []any{}
		if name == "core.reload-variants" { // one result per variant
			var variants map[string]any
			if err := json.Unmarshal(data, &variants); err != nil {
				t.Fatal(err)
			}
			for _, v := range variants {
				results = append(results, v)
			}
		} else {
			var v any
			if err := json.Unmarshal(data, &v); err != nil {
				t.Fatal(err)
			}
			results = append(results, v)
		}
		for _, v := range results {
			later, err := json.Marshal(addMember(v))
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if err := render(&out, cmd, later); err != nil || out.Len() == 0 {
				t.Errorf("%s: %q, %v", name, out.String(), err)
			}
		}
	}
}

// addMember adds a member no 1.0 client knows to every object in v.
func addMember(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, m := range v {
			v[k] = addMember(m)
		}
		v["added_in_1_9"] = "x" // a string: detail and headers are maps of strings
	case []any:
		for i, e := range v {
			v[i] = addMember(e)
		}
	}
	return v
}

// unsetEnv unsets name for the test and restores it after.
func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "") // restores the old value at the end
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// `-json` prints the socket result as it is (D-108): every member path and
// JSON type of the daemon's answer is in sentinelctl's output.
func TestCompatJSONOutputKeepsTheResult(t *testing.T) {
	socket := startDaemon(t)
	for _, cmd := range []api.Command{api.CoreStatus, api.CoreModules, api.CoreEvents} {
		resp, err := transport.Call(context.Background(), socket, api.Request{Version: api.Version, Command: cmd.Name})
		if err != nil || resp.Error != nil {
			t.Fatalf("%s: %v %v", cmd.Name, err, resp.Error)
		}
		words := strings.Fields(strings.NewReplacer(".", " ", "_", " ").Replace(strings.TrimPrefix(cmd.Name, "core.")))
		code, out, errOut := runCmd(append(words, "-json", "-socket", socket)...)
		if code != 0 {
			t.Fatalf("%s -json: exit %d: %s", cmd.Name, code, errOut)
		}
		missing, err := jsonshape.Missing(resp.Result, []byte(out))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range missing {
			t.Errorf("%s -json lost %s; printed %s", cmd.Name, m, out)
		}
	}
}
