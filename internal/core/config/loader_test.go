package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/logging"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

func TestLoadMinimalAppliesDefaults(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": "version: 1\n"}, nil)
	d := cfg.Daemon
	if d.Socket != DefaultSocket || d.SocketMode != DefaultSocketMode || d.StateDir != DefaultStateDir ||
		d.Timezone != DefaultTimezone || d.ShutdownTimeout != DefaultShutdownTimeout ||
		d.Log.Level != DefaultLogLevel || d.Log.Format != logging.FormatAuto {
		t.Errorf("defaults not applied: %+v", d)
	}
	if len(cfg.Modules) != 0 || len(cfg.Warnings) != 0 {
		t.Errorf("modules = %v, warnings = %v", cfg.Modules, cfg.Warnings)
	}
	if len(cfg.Files) != 1 || filepath.Base(cfg.Files[0]) != "sentinel.yaml" {
		t.Errorf("Files = %v", cfg.Files)
	}
}

func TestLoadCentralFile(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": `
version: 1
daemon:
  socket: /run/sentinel/test.sock
  socket_mode: "0640"
  socket_group: sentinel
  state_dir: /var/lib/sentinel-test
  timezone: Europe/Rome
  shutdown_timeout: 1m
  log: {level: debug, format: json}
  access: {operator_group: ops}
notifications:
  channels:
    - name: ops
      type: webhook
      url: https://hooks.example.org/x
      headers:
        Authorization: Bearer ${TOKEN}
`}, map[string]string{"TOKEN": "s3cret"})

	d := cfg.Daemon
	if d.Socket != "/run/sentinel/test.sock" || d.SocketMode != 0o640 || d.SocketGroup != "sentinel" ||
		d.StateDir != "/var/lib/sentinel-test" || d.Timezone != "Europe/Rome" ||
		d.ShutdownTimeout.Std() != time.Minute || d.Log.Level != "debug" || d.Log.Format != logging.FormatJSON ||
		d.Access.OperatorGroup != "ops" {
		t.Errorf("daemon = %+v", d)
	}
	ch, ok := cfg.Channel("ops")
	if !ok {
		t.Fatal("channel ops missing")
	}
	if ch.Method != http.MethodPost || ch.Retry.Attempts != 3 || ch.Headers["Content-Type"] != "application/json" {
		t.Errorf("channel defaults not applied: %+v", ch)
	}
	if ch.Headers["Authorization"] != "Bearer s3cret" {
		t.Errorf("${TOKEN} not expanded: %q", ch.Headers["Authorization"])
	}
}

func TestLoadCentralErrors(t *testing.T) {
	tests := []struct {
		name string
		main string
		want []string
	}{
		{"empty file", "", []string{"file is empty"}},
		{"missing version", "daemon: {}\n", []string{"version is required"}},
		{"newer version", "version: 2\n", []string{"unsupported configuration version 2"}},
		{"version as string", "version: \"1\"\n", []string{"must be the integer 1"}},
		{"two documents", "version: 1\n---\nversion: 1\n", []string{"multiple YAML documents"}},
		{"top level list", "- version: 1\n", []string{"top level must be a mapping"}},
		{"syntax error", "version: 1\ndaemon: [\n", []string{"sentinel.yaml"}},
		{"unknown top-level key", "version: 1\nsettings: {}\n", []string{`line 2: unknown field "settings"`}},
		{"unknown daemon key", "version: 1\ndaemon:\n  sockets: /x\n", []string{`line 3: unknown field "sockets"`, "valid fields"}},
		{"duration as integer", "version: 1\ndaemon:\n  shutdown_timeout: 30\n", []string{"duration must be a string"}},
		{"relative socket", "version: 1\ndaemon: {socket: run/s.sock}\n", []string{"daemon.socket", "absolute path"}},
		{"unclean state dir", "version: 1\ndaemon: {state_dir: /var/lib/../x}\n", []string{"daemon.state_dir", "clean path"}},
		{"world-writable socket", "version: 1\ndaemon: {socket_mode: \"0666\"}\n", []string{"daemon.socket_mode", "world-writable"}},
		{"unknown time zone", "version: 1\ndaemon: {timezone: Mars/Olympus}\n", []string{"daemon.timezone"}},
		{"log level", "version: 1\ndaemon: {log: {level: verbose}}\n", []string{"daemon.log.level", "debug, info, warn, error"}},
		{"log format", "version: 1\ndaemon: {log: {format: xml}}\n", []string{"daemon.log.format", "auto, text, json, journal"}},
		{"bad group", "version: 1\ndaemon: {access: {admin_group: \"Bad Group\"}}\n", []string{"daemon.access.admin_group"}},
		{"planned channel type", "version: 1\nnotifications:\n  channels:\n    - {name: s, type: slack, url: https://x.org}\n",
			[]string{"notifications.channels[s].type", "planned but not implemented"}},
		{"channel URL scheme", "version: 1\nnotifications:\n  channels:\n    - {name: w, type: webhook, url: ftp://x.org}\n",
			[]string{"notifications.channels[w].url", "http or https"}},
		{"duplicate channel", "version: 1\nnotifications:\n  channels:\n    - {name: w, type: webhook, url: https://x.org}\n    - {name: w, type: webhook, url: https://y.org}\n",
			[]string{"duplicate channel name"}},
		{"header injection", "version: 1\nnotifications:\n  channels:\n    - {name: w, type: webhook, url: https://x.org, headers: {X-A: \"a\\r\\nX-B: b\"}}\n",
			[]string{"headers.X-A: line 4: value contains a control character"}},
		{"undefined variable", "version: 1\ndaemon:\n  state_dir: ${NOPE}\n", []string{`"NOPE" is not set`, "line 3"}},
		{"channel type missing", channelDoc(`url: https://x.org`), []string{"notifications.channels[w].type", "is required"}},
		{"channel type unknown", channelDoc(`type: smtp, url: https://x.org`), []string{`unknown notification type "smtp"`}},
		{"channel URL missing", channelDoc(`type: webhook`), []string{"notifications.channels[w].url", "is required"}},
		{"channel URL host missing", channelDoc(`type: webhook, url: "https:///path"`), []string{"host is missing"}},
		{"channel URL with a port only", channelDoc(`type: webhook, url: "https://:8443/path"`), []string{"host is missing"}},
		{"quoted yes as a boolean", channelDoc(`type: webhook, url: "https://example.org", tls: {insecure_skip_verify: "yes"}`), []string{"without quotes"}},
		{"quoted off as a boolean", channelDoc(`type: webhook, url: "https://example.org", enabled: 'off'`), []string{"without quotes"}},
		{"channel method", channelDoc(`type: webhook, url: https://x.org, method: GET`), []string{"channels[w].method", "allowed: POST, PUT"}},
		{"channel timeout", channelDoc(`type: webhook, url: https://x.org, timeout: 10m`), []string{"channels[w].timeout", "out of range"}},
		{"retry attempts", channelDoc(`type: webhook, url: https://x.org, retry: {attempts: 50}`), []string{"retry.attempts", "out of range (1 - 10)"}},
		{"retry delays", channelDoc(`type: webhook, url: https://x.org, retry: {delay: 2m, max_delay: 1m}`), []string{"retry.max_delay", "greater than or equal"}},
		{"retry backoff", channelDoc(`type: webhook, url: https://x.org, retry: {backoff: linear}`), []string{"retry.backoff"}},
		{"status code", channelDoc(`type: webhook, url: https://x.org, success_status_codes: [700]`), []string{"700 is not a valid HTTP status code"}},
		{"tagged string as a boolean", channelDoc(`type: webhook, url: "https://example.org", tls: {insecure_skip_verify: !!str yes}`), []string{"without quotes"}},
		{"block string as a boolean", "version: 1\nnotifications:\n  channels:\n    - name: w\n      type: webhook\n      url: https://example.org\n      enabled: |-\n        off\n", []string{"without quotes"}},
		// The anchor is named like another field: the checks would read one key, the decoder the other.
		{"alias as a key", "version: 1\nnotifications:\n  channels:\n    - name: &server_name insecure_skip_verify\n      type: webhook\n      url: https://example.org\n      tls:\n        ? *server_name\n        : \"yes\"\n", []string{"line 8", "alias cannot be a key"}},
		{"alias as a key of the daemon block", "version: 1\nnotifications:\n  channels:\n    - {name: &state_dir socket_mode, type: webhook, url: 'https://example.org'}\ndaemon:\n  ? *state_dir\n  : \"0000\"\n", []string{"line 6", "alias cannot be a key"}},
		{"interim status as success", channelDoc(`type: webhook, url: https://x.org, success_status_codes: [101]`), []string{"101 is an interim answer"}},
		{"redirect status as success", channelDoc(`type: webhook, url: https://x.org, success_status_codes: [200, 302]`), []string{"302 is a redirect"}},
		{"CA file relative", channelDoc(`type: webhook, url: https://x.org, tls: {ca_file: ca.pem}`), []string{"tls.ca_file", "absolute path"}},
		{"bad header name", channelDoc(`type: webhook, url: https://x.org, headers: {"Bad Header": x}`), []string{"invalid header name"}},
		{"invalid channel name", "version: 1\nnotifications:\n  channels:\n    - {name: Bad_Name, type: webhook, url: https://x.org}\n",
			[]string{"notifications.channels[0].name", "must match"}},
	}
	// Problems about the file as a whole, with no line to name.
	fileLevel := map[string]bool{"empty file": true, "missing version": true, "two documents": true, "top level list": true}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, map[string]string{"sentinel.yaml": tt.main}, nil)
			requireProblem(t, err, tt.want...)
			// B-001: a problem about a value names its line; only those
			// about the file as a whole cannot.
			for _, p := range ProblemsOf(err, "", "") {
				if !strings.HasPrefix(p.Message, "line ") && !fileLevel[tt.name] {
					t.Errorf("problem without a line: %s", p)
				}
			}
		})
	}
}

// channelDoc returns a central file with one channel named w and fields.
func channelDoc(fields string) string {
	return "version: 1\nnotifications:\n  channels:\n    - {name: w, " + fields + "}\n"
}

// The configuration accepts exactly what the logger accepts: the logging
// package owns levels and formats.
func TestLoadLogSettingsMatchTheLogger(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": "version: 1\ndaemon: {log: {level: warning, format: journal}}\n"}, nil)
	level, err := logging.ParseLevel(cfg.Daemon.Log.Level)
	if err != nil || level != slog.LevelWarn {
		t.Errorf("level %q: %v, %v", cfg.Daemon.Log.Level, level, err)
	}
	if _, err := logging.New(logging.Options{Format: cfg.Daemon.Log.Format, Output: io.Discard}); err != nil {
		t.Errorf("format %q: %v", cfg.Daemon.Log.Format, err)
	}
}

func TestLoadCoreRouteAndRepeatInterval(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"sentinel.yaml": "version: 1\nnotifications:\n  core: {channels: [ops], events: [daemon_error]}\n" +
			"  channels:\n    - {name: ops, type: webhook, url: 'https://x.example', repeat_interval: 30m}\n" +
			"modules:\n  alpha: {enabled: true}\n",
	}, nil)
	if r := cfg.Notifications.Core; len(r.Channels) != 1 || !r.Matches(model.EventDaemonError) || r.Matches(model.EventConfigurationError) {
		t.Errorf("core route %+v", r)
	}
	if ch, _ := cfg.Channel("ops"); ch.RepeatInterval.Std() != 30*time.Minute {
		t.Errorf("repeat_interval %s", ch.RepeatInterval)
	}
	if alpha, _ := cfg.Module("alpha"); strings.Join(alpha.Channels, ",") != "ops" {
		t.Errorf("module channels %v", alpha.Channels)
	}
	if red := cfg.Redacted(); len(red.Notifications.Core.Channels) != 1 {
		t.Errorf("Redacted lost the core route: %+v", red.Notifications.Core)
	}

	tests := []struct{ name, notifications, want string }{
		{"unknown channel", "  core: [pager]\n", "notifications.core: line 3: channel 1 of the route is not a configured notification channel"},
		{"module event", "  core: {channels: [ops], events: [service_failed]}\n", "event 1 of the route is not an event type"},
		{"repeat_interval out of range", "", "repeat_interval"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			interval := "1m"
			if tt.notifications == "" {
				interval = "48h"
			}
			_, err := load(t, map[string]string{"sentinel.yaml": "version: 1\nnotifications:\n" + tt.notifications +
				"  channels:\n    - {name: ops, type: webhook, url: 'https://x.example', repeat_interval: " + interval + "}\n"}, nil)
			requireProblem(t, err, tt.want)
		})
	}
}

func TestLoadCentralWarnings(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": `
version: 1
daemon: {access: {admin_group: wheel}}
notifications:
  channels:
    - {name: w, type: webhook, url: "http://x.org", tls: {insecure_skip_verify: true}}
`}, nil)
	for _, want := range []string{"root-equivalent", "plain HTTP", "verification is disabled"} {
		if !hasWarning(cfg.Warnings, want) {
			t.Errorf("missing warning %q in %v", want, cfg.Warnings)
		}
	}
}

func TestLoadChannelMethodInAnyCase(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": channelDoc(`type: webhook, url: "https://example.org", method: put`)}, nil)
	if got := cfg.Notifications.Channels[0].Method; got != "PUT" {
		t.Errorf("method %q, want PUT", got)
	}
}

// Audit 1.0 (Codex): url.Parse accepts a scheme in any case.
func TestLoadWarnsAboutPlainHTTPInAnyCase(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": channelDoc(`type: webhook, url: "HTTP://example.org"`)}, nil)
	if !hasWarning(cfg.Warnings, "plain HTTP") {
		t.Errorf("no plain HTTP warning: %v", cfg.Warnings)
	}
}

// Audit 1.0 (Codex): a quoted value stays a string also when it comes from
// the environment; an unquoted one is typed after expansion.
func TestLoadBooleanFromTheEnvironment(t *testing.T) {
	doc := func(v string) map[string]string {
		return map[string]string{"sentinel.yaml": channelDoc("type: webhook, url: \"https://example.org\", tls: {insecure_skip_verify: " + v + "}")}
	}
	_, err := load(t, doc(`"${SKIP}"`), map[string]string{"SKIP": "yes"})
	requireProblem(t, err, "without quotes")
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": "version: 1\nnotifications:\n  channels:\n    - name: ops\n      type: webhook\n" +
		"      url: https://example.org\n      tls:\n        insecure_skip_verify: ${SKIP}\n"}, map[string]string{"SKIP": "true"})
	if !cfg.Notifications.Channels[0].TLS.InsecureSkipVerify {
		t.Error("an unquoted boolean from the environment was not read")
	}
}

func TestLoadModuleSwitches(t *testing.T) {
	tests := []struct {
		name string
		mods string
		want []string
	}{
		{"unknown module", "  gamma: {enabled: true}\n", []string{"modules.gamma", `unknown module "gamma"`, "alpha (available)"}},
		{"unknown even if disabled", "  gamma: {enabled: false}\n", []string{`unknown module "gamma"`}},
		{"enabled planned", "  planned: {enabled: true}\n", []string{"modules.planned", "planned but not implemented"}},
		{"enabled not built", "  excluded: {enabled: true}\n", []string{"modules.excluded", "not built into this binary"}},
		{"enabled not boolean", "  alpha: {enabled: \"yes\"}\n", []string{"modules.alpha.enabled", "true or false"}},
		{"block not a mapping", "  alpha: [enabled]\n", []string{"modules.alpha", "must be a mapping"}},
		{"duplicate module", "  alpha: {}\n  alpha: {}\n", []string{`line 4: duplicate key "alpha" (first defined on line 3)`}},
		{"duplicate switch", "  alpha: {enabled: true, enabled: false}\n", []string{`duplicate key "enabled"`}},
		{"alias key inside a key that is a list", "  planned:\n    ? [&processes processes, &block {enabled: true, *processes : true}]\n    : null\n  alpha: *block\n",
			[]string{"line 4", "alias cannot be a key"}},
		{"merge key in a module block", "  alpha: {<<: {enabled: true}}\n", []string{"merge keys (<<) are not supported"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, map[string]string{"sentinel.yaml": "version: 1\nmodules:\n" + tt.mods}, nil)
			requireProblem(t, err, tt.want...)
		})
	}
}

// Anchors and aliases are allowed (D-071), also for a whole module block
// or its switch.
func TestLoadAliasedModuleBlocks(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": `version: 1
modules:
  alpha: &block {enabled: true}
  beta: *block
`}, nil)
	for _, name := range []string{"alpha", "beta"} {
		if mc, _ := cfg.Module(name); !mc.Enabled {
			t.Errorf("%s is not enabled", name)
		}
	}
	// The aliased switch counts: enabling a planned module is an error.
	_, err := load(t, map[string]string{"sentinel.yaml": `version: 1
modules:
  alpha: {enabled: &on true}
  planned: {enabled: *on}
`}, nil)
	requireProblem(t, err, "modules.planned", "planned but not implemented")
}

func TestLoadDisabledPlannedModulesAreAccepted(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": `
version: 1
modules:
  planned: {enabled: false}
  excluded: {}
  alpha:
`}, nil)
	var names []string
	for _, m := range cfg.Modules {
		names = append(names, m.Name)
		if m.Enabled {
			t.Errorf("module %s enabled by default", m.Name)
		}
	}
	if want := []string{"alpha", "excluded", "planned"}; !slices.Equal(names, want) {
		t.Errorf("modules = %v, want %v (sorted)", names, want)
	}
}

func TestLoadModuleDirectory(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"sentinel.yaml": `
version: 1
modules:
  alpha:
    enabled: true
    mode: read_only
`,
		"alpha/20-b.yml":          "version: 1\nitems: [b]\n",
		"alpha/10-a.yaml":         "version: 1\nsettings: {x: 1}\nitems: [\"${ITEM}\"]\n",
		"alpha/.hidden.yaml":      "not: [valid",
		"alpha/README.md":         "ignored",
		"alpha/old/30-c.yaml":     "version: 1\n",
		"alpha/notes.yaml.bak":    "ignored",
		"beta/10-ignored.yaml":    "not: [valid",
		"unknown-dir/10-any.yaml": "not: [valid",
	}, map[string]string{"ITEM": "a"})

	alpha, ok := cfg.Module("alpha")
	if !ok || !alpha.Enabled || alpha.Availability != ModuleAvailable || !alpha.DirExists {
		t.Fatalf("alpha = %+v", alpha)
	}
	if alpha.Central.Has("enabled") || !alpha.Central.Has("mode") {
		t.Errorf("central keys = %v, want [mode]", alpha.Central.Keys())
	}
	var got []string
	for _, f := range alpha.Files {
		got = append(got, filepath.Base(f.File))
		if f.Has("version") {
			t.Errorf("%s: version key not removed", f.File)
		}
	}
	if want := []string{"10-a.yaml", "20-b.yml"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}

	var first struct {
		Settings struct {
			X int `yaml:"x"`
		} `yaml:"settings"`
		Items []string `yaml:"items"`
	}
	if err := alpha.Files[0].Decode(&first); err != nil {
		t.Fatal(err)
	}
	if first.Settings.X != 1 || !slices.Equal(first.Items, []string{"a"}) {
		t.Errorf("decoded %+v (${ITEM} must be expanded)", first)
	}

	if !hasWarning(cfg.Warnings, "subdirectories are not read") {
		t.Errorf("no warning for alpha/old: %v", cfg.Warnings)
	}
	if len(cfg.IgnoredDirs) != 1 || filepath.Base(cfg.IgnoredDirs[0]) != "beta" {
		t.Errorf("IgnoredDirs = %v, want [.../beta]", cfg.IgnoredDirs)
	}
	if len(cfg.Files) != 3 {
		t.Errorf("Files = %v, want central + 2 module files", cfg.Files)
	}
}

func TestLoadEnabledModuleWithoutDirectory(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"sentinel.yaml": "version: 1\nmodules:\n  alpha: {enabled: true}\n"}, nil)
	alpha, _ := cfg.Module("alpha")
	if alpha.DirExists || len(alpha.Files) != 0 {
		t.Errorf("alpha = %+v, want no directory", alpha)
	}
}

func TestLoadDisabledModuleDirectoryIsNotRead(t *testing.T) {
	files := map[string]string{
		"sentinel.yaml":   "version: 1\nmodules:\n  alpha: {enabled: false}\n",
		"alpha/10-x.yaml": "version: 1\nvalue: ${UNDEFINED}\n",
	}
	cfg, err := load(t, files, nil)
	if err != nil {
		t.Fatalf("disabled module directory was read: %v", err)
	}
	if len(cfg.IgnoredDirs) != 1 {
		t.Errorf("IgnoredDirs = %v", cfg.IgnoredDirs)
	}

	// validate --all reads it and reports the problem.
	_, err = Load(LoadOptions{MainFile: writeTree(t, files), Modules: testModules, Lookup: env(nil), IncludeDisabled: true})
	requireProblem(t, err, "10-x.yaml", `"UNDEFINED" is not set`)
}

func TestLoadModuleFileErrors(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"missing version", map[string]string{"alpha/a.yaml": "items: []\n"}, []string{"a.yaml", "version is required"}},
		{"settings twice", map[string]string{"alpha/a.yaml": "version: 1\nsettings: {}\n", "alpha/b.yaml": "version: 1\nitems: []\nsettings: {}\n"},
			[]string{"b.yaml: line 3:", "`settings` may appear in only one file", "a.yaml line 2"}},
		{"syntax error", map[string]string{"alpha/a.yaml": "version: 1\nitems: [\n"}, []string{"a.yaml"}},
		{"directory is a file", map[string]string{"alpha": "x"}, []string{"alpha", "not a directory"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.files["sentinel.yaml"] = "version: 1\nmodules:\n  alpha: {enabled: true}\n"
			_, err := load(t, tt.files, nil)
			requireProblem(t, err, tt.want...)
		})
	}
}

func TestLoadRejectsWritableFiles(t *testing.T) {
	tests := []struct {
		name  string
		chmod string // path relative to the temp dir; "" is the dir itself
		mode  os.FileMode
		want  string
	}{
		{"central file group-writable", "sentinel.yaml", 0o620, "sentinel.yaml"},
		{"config directory world-writable", "", 0o777, "directory is writable by group or others"},
		{"module directory group-writable", "alpha", 0o770, "alpha: directory is writable"},
		{"module file world-writable", "alpha/a.yaml", 0o606, "a.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			main := writeTree(t, map[string]string{
				"sentinel.yaml": "version: 1\nmodules:\n  alpha: {enabled: true}\n",
				"alpha/a.yaml":  "version: 1\n",
			})
			target := filepath.Join(filepath.Dir(main), tt.chmod)
			if err := os.Chmod(target, tt.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(target, 0o700) })
			_, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)})
			requireProblem(t, err, tt.want, "writable by group or others")
		})
	}
}

func TestLoadEnvValuesDoNotInjectStructure(t *testing.T) {
	// The value stays one string: it is rejected as a group name instead
	// of adding a `modules` key to the document.
	_, err := load(t, map[string]string{"sentinel.yaml": `
version: 1
daemon:
  socket_group: ${GROUP}
`}, map[string]string{"GROUP": "x\nmodules: {alpha: {enabled: true}}"})
	requireProblem(t, err, "daemon.socket_group", `invalid group name "[REDACTED]"`)
}

// Values substituted from the environment are often secrets: no problem
// may quote them, whichever check fails.
func TestLoadDoesNotEchoEnvironmentValues(t *testing.T) {
	secret := map[string]string{"TOKEN": "s3cret-token"}
	tests := []struct {
		name, main, want string
	}{
		{"duration parse", "version: 1\ndaemon:\n  shutdown_timeout: ${TOKEN}\n", "invalid duration"},
		{"decoder type", "version: 1\nnotifications:\n  channels:\n    - name: w\n      type: webhook\n" +
			"      url: https://x.example\n      retry:\n        attempts: ${TOKEN}\n", "line 8"},
		{"validation", "version: 1\ndaemon:\n  log:\n    level: ${TOKEN}\n", "daemon.log.level"},
		{"unterminated", "version: 1\ndaemon:\n  socket: /run/s3cret-token${X\n", "unterminated"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, map[string]string{"sentinel.yaml": tt.main}, secret)
			requireProblem(t, err, tt.want)
			if strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("problem quotes the value: %v", err)
			}
		})
	}
}

// Problem paths can contain values too (a channel name), and yaml.v3 does
// not escape backticks inside the value it quotes.
func TestLoadRedactsProblemPathsAndQuotedValues(t *testing.T) {
	tests := []struct {
		name, body, secret, leaked string
	}{
		{"path", "notifications:\n  channels:\n    - {name: '${TOKEN}', type: webhook, url: bad}\n",
			"s3cret-token", "s3cret-token"},
		{"backtick in a quoted value", "notifications:\n  channels:\n    - name: w\n      type: webhook\n" +
			"      url: https://example.org\n      retry: {attempts: '${TOKEN}'}\n",
			"abc`defghijkl", "abc"},
		// Audit 1.0 F-d298e55f1a: upper-cased before it was quoted.
		{"channel method", "notifications:\n  channels:\n    - {name: w, type: webhook, url: 'https://example.org', method: '${TOKEN}'}\n",
			"s3cret-token", "S3CRET-TOKEN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, map[string]string{"sentinel.yaml": "version: 1\n" + tt.body},
				map[string]string{"TOKEN": tt.secret})
			if err == nil {
				t.Fatal("expected a validation failure")
			}
			if strings.Contains(err.Error(), tt.leaked) {
				t.Fatalf("problem leaks the value: %v", err)
			}
		})
	}
}

func TestModuleSectionDoesNotEchoEnvironmentValues(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"sentinel.yaml":    "version: 1\nmodules:\n  alpha: {enabled: true}\n",
		"alpha/alpha.yaml": "version: 1\nsettings:\n  count: ${TOKEN}\n",
	}, map[string]string{"TOKEN": "s3cret-token"})
	mc, _ := cfg.Module("alpha")
	var dst struct {
		Settings struct {
			Count int `yaml:"count"`
		} `yaml:"settings"`
	}
	err := mc.Files[0].Decode(&dst)
	requireProblem(t, err, "line 3")
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("problem quotes the value: %v", err)
	}
}

func TestLoadDoesNotExpandKeys(t *testing.T) {
	_, err := load(t, map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  ${KEY}: /x\n"},
		map[string]string{"KEY": "socket"})
	requireProblem(t, err, `unknown field "${KEY}"`)
}

func TestLoadMainFileRequired(t *testing.T) {
	if _, err := Load(LoadOptions{}); err == nil {
		t.Fatal("Load with an empty MainFile succeeded")
	}
	_, err := Load(LoadOptions{MainFile: filepath.Join(t.TempDir(), "missing.yaml")})
	requireProblem(t, err, "missing.yaml", "no such file")
}

func TestExampleConfiguration(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "configs", "sentinel.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// Copy into a private directory: the checkout's modes depend on umask.
	main := writeTree(t, map[string]string{"sentinel.yaml": string(data)})
	_, err = Load(LoadOptions{
		MainFile: main,
		Modules: map[string]ModuleAvailability{
			"supervisor": ModulePlanned, "firewall": ModulePlanned, "remote": ModulePlanned,
		},
		Lookup: env(map[string]string{"SENTINEL_WEBHOOK_URL": "https://hooks.example.org/x", "SENTINEL_WEBHOOK_TOKEN": "t"}),
	})
	if err != nil {
		t.Fatalf("configs/sentinel.yaml: %v", err)
	}
}

func TestLoadRejectsAmbiguousYAML(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"duplicate version", map[string]string{"sentinel.yaml": "version: 1\nversion: 2\n"},
			[]string{`duplicate key "version"`}},
		{"merged settings in a module file", map[string]string{
			"sentinel.yaml": "version: 1\nmodules:\n  alpha: {enabled: true}\n",
			"alpha/a.yaml":  "version: 1\n<<: {settings: {x: 1}}\n",
		}, []string{"a.yaml", "merge keys"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, tt.files, nil)
			requireProblem(t, err, tt.want...)
		})
	}
}

func TestLoadSymlinksStayInsideTheirDirectory(t *testing.T) {
	main := writeTree(t, map[string]string{
		"sentinel.yaml":   "version: 1\nmodules:\n  alpha: {enabled: true}\n",
		"alpha/10-a.yaml": "version: 1\nitems: [a]\n",
		"outside.yaml":    "version: 1\nitems: [stolen]\n",
	})
	dir := filepath.Dir(main)
	// Inside the module directory: allowed.
	if err := os.Symlink("10-a.yaml", filepath.Join(dir, "alpha", "20-link.yaml")); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)})
	if err != nil {
		t.Fatalf("symlink inside the module directory: %v", err)
	}
	if alpha, _ := cfg.Module("alpha"); len(alpha.Files) != 2 {
		t.Errorf("files = %d, want 2", len(alpha.Files))
	}

	// Leaving the module directory: rejected.
	if err := os.Symlink("../outside.yaml", filepath.Join(dir, "alpha", "30-escape.yaml")); err != nil {
		t.Fatal(err)
	}
	_, err = Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)})
	requireProblem(t, err, "30-escape.yaml")
}

func TestLoadCentralFileSymlinkMustStayInside(t *testing.T) {
	elsewhere := writeTree(t, map[string]string{"sentinel.yaml": "version: 1\n"})
	dir := t.TempDir()
	main := filepath.Join(dir, "sentinel.yaml")
	if err := os.Symlink(elsewhere, main); err != nil {
		t.Fatal(err)
	}
	_, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)})
	requireProblem(t, err, "sentinel.yaml")
}

// The parents of the path as written are checked, not only those of the
// resolved directory: whoever can write a parent can swap a symbolic link.
// Every directory traversed while links are resolved is checked, not only
// the parents of the written and of the final path (entry -> shared/hop
// -> configuration directory, with shared world-writable).
func TestLoadChecksDirectoriesTraversedByLinks(t *testing.T) {
	main := writeTree(t, map[string]string{"sentinel.yaml": "version: 1\n"})
	base := filepath.Dir(main)
	shared := filepath.Join(base, "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shared, 0o700) })
	if err := os.Symlink(base, filepath.Join(shared, "hop")); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(base, "entry")
	if err := os.Symlink(filepath.Join(shared, "hop"), entry); err != nil {
		t.Fatal(err)
	}
	_, err := Load(LoadOptions{MainFile: filepath.Join(entry, "sentinel.yaml"), Modules: testModules, Lookup: env(nil)})
	requireProblem(t, err, "shared", "writable by group or others")
}

func TestLoadChecksParentsOfALinkedConfigDir(t *testing.T) {
	main := writeTree(t, map[string]string{"sentinel.yaml": "version: 1\n"})
	shared := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777); err != nil { // writable, no sticky bit
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shared, 0o700) })
	link := filepath.Join(shared, "conf")
	if err := os.Symlink(filepath.Dir(main), link); err != nil {
		t.Fatal(err)
	}
	_, err := Load(LoadOptions{MainFile: filepath.Join(link, "sentinel.yaml"), Modules: testModules, Lookup: env(nil)})
	requireProblem(t, err, "shared", "writable by group or others")
}

// A link may only name an entry of its own directory: a target in a
// subdirectory would make that subdirectory part of the trusted path
// without checking it. Here the subdirectory is even world-writable.
func TestLoadRejectsLinksThroughOtherDirectories(t *testing.T) {
	const central = "version: 1\nmodules:\n  alpha: {enabled: true}\n"
	tests := []struct {
		name     string
		files    map[string]string
		writable string // directory made world-writable
		link     string
		target   string
	}{
		{
			name:     "module directory",
			files:    map[string]string{"sentinel.yaml": central, "store/alpha/10-a.yaml": "version: 1\n"},
			writable: "store",
			link:     "alpha",
			target:   "store/alpha",
		},
		{
			name:     "module file",
			files:    map[string]string{"sentinel.yaml": central, "alpha/sub/b.yaml": "version: 1\n"},
			writable: "alpha/sub",
			link:     "alpha/20-b.yaml",
			target:   "sub/b.yaml",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			main := writeTree(t, tt.files)
			dir := filepath.Dir(main)
			writable := filepath.Join(dir, tt.writable)
			if err := os.Chmod(writable, 0o777); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(writable, 0o700) })
			if err := os.Symlink(tt.target, filepath.Join(dir, tt.link)); err != nil {
				t.Fatal(err)
			}
			_, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)})
			requireProblem(t, err, filepath.Base(tt.link), "symbolic link")
		})
	}
}

// At most maxTotalBytes are read: four valid files of maxFileSize bytes
// plus the central file do not fit.
func TestLoadBoundsTotalBytes(t *testing.T) {
	const head = "version: 1\n#"
	full := head + strings.Repeat("x", maxFileSize-len(head))
	files := map[string]string{"sentinel.yaml": "version: 1\nmodules:\n  alpha: {enabled: true}\n"}
	for i := range maxTotalBytes / maxFileSize {
		files[fmt.Sprintf("alpha/%02d.yaml", i)] = full
	}
	_, err := load(t, files, nil)
	requireProblem(t, err, "03.yaml", "in total")
}

// A file that grows after its check is still read only up to what
// remains of the total, and the total error is reported.
func TestReadDocumentStopsAtRemainingTotalBudget(t *testing.T) {
	main := writeTree(t, map[string]string{"sentinel.yaml": ""})
	root, err := os.OpenRoot(filepath.Dir(main))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	l := &loader{opts: LoadOptions{Lookup: env(nil)}, euid: os.Geteuid(), bytesRead: maxTotalBytes - 1}
	l.readFile = func(r *os.Root, name string, limit int, check func(os.FileInfo) error) ([]byte, error) {
		return readFile(r, name, limit, func(info os.FileInfo) error {
			if err := check(info); err != nil {
				return err
			}
			return os.WriteFile(main, []byte(strings.Repeat("x", maxFileSize+1)), 0o600) // grows now
		})
	}
	if _, ok := l.readDocument(root, "sentinel.yaml", main); ok {
		t.Fatal("readDocument succeeded")
	}
	requireProblem(t, &ValidationError{Problems: l.errs}, "in total")
	// One byte beyond the limit is how a read tells "at the limit" from
	// "larger" (io.LimitReader with limit+1); it is charged too.
	if l.bytesRead > maxTotalBytes+1 {
		t.Errorf("read %d bytes, total limit %d", l.bytesRead, maxTotalBytes)
	}
}

// The bytes actually read are charged, also when the read fails.
func TestReadDocumentChargesBytesReadOnFailure(t *testing.T) {
	l := &loader{opts: LoadOptions{Lookup: env(nil)}, euid: os.Geteuid()}
	l.readFile = func(*os.Root, string, int, func(os.FileInfo) error) ([]byte, error) {
		return make([]byte, 1000), errors.New("read: input/output error")
	}
	if _, ok := l.readDocument(nil, "f.yaml", "f.yaml"); ok {
		t.Fatal("readDocument succeeded")
	}
	if l.bytesRead != 1000 {
		t.Errorf("charged %d bytes, want 1000", l.bytesRead)
	}
}

func TestLoadBoundsDirectoryEntries(t *testing.T) {
	main := writeTree(t, map[string]string{"sentinel.yaml": "version: 1\nmodules:\n  alpha: {enabled: true}\n"})
	dir := filepath.Join(filepath.Dir(main), "alpha")
	for i := range maxDirEntries + 1 {
		if err := os.MkdirAll(filepath.Join(dir, strconv.Itoa(i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)})
	requireProblem(t, err, "alpha", "more than")
}

func TestLoadSkipsFIFOWithoutBlocking(t *testing.T) {
	main := writeTree(t, map[string]string{
		"sentinel.yaml":   "version: 1\nmodules:\n  alpha: {enabled: true}\n",
		"alpha/10-a.yaml": "version: 1\n",
	})
	fifo := filepath.Join(filepath.Dir(main), "alpha", "20-pipe.yaml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		cfg, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)})
		if err == nil && !hasWarning(cfg.Warnings, "not a regular file") {
			err = errors.New("no warning for the FIFO")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Load blocked on a FIFO")
	}
}

func TestLoadTotalSizeLimit(t *testing.T) {
	files := map[string]string{"sentinel.yaml": "version: 1\nmodules:\n  alpha: {enabled: true}\n"}
	padding := strings.Repeat("#", 4_000_000)
	for i := range 5 {
		files[filepath.Join("alpha", "f"+strconv.Itoa(i)+".yaml")] = "version: 1\n" + padding + "\n"
	}
	_, err := load(t, files, nil)
	requireProblem(t, err, "exceeds 16777216 bytes in total")
}

func TestLoadExpansionGrowthLimit(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	_, err := load(t, map[string]string{"sentinel.yaml": `
version: 1
daemon:
  socket_group: ${BIG}${BIG}${BIG}${BIG}${BIG}
`}, map[string]string{"BIG": big})
	requireProblem(t, err, "environment variable values add more than")
}

func TestLoadIncludeDisabledReadsUnnamedModules(t *testing.T) {
	main := writeTree(t, map[string]string{
		"sentinel.yaml":  "version: 1\n",
		"beta/10-x.yaml": "not: [valid",
	})
	if _, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil)}); err != nil {
		t.Fatalf("an unnamed module directory was read: %v", err)
	}
	_, err := Load(LoadOptions{MainFile: main, Modules: testModules, Lookup: env(nil), IncludeDisabled: true})
	requireProblem(t, err, "10-x.yaml")
}

// Plan review C5 (D-092): the socket's group is set with chown, which takes an int:
// a numeric socket_group above MaxInt32 is refused by validate, not at start.
func TestSocketGroupIDFitsChown(t *testing.T) {
	_, err := load(t, map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  socket_group: \"3000000000\"\n"}, nil)
	requireProblem(t, err, "daemon.socket_group", "out of range for the socket")
	if _, err := load(t, map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  access: {operator_group: \"3000000000\"}\n"}, nil); err != nil {
		t.Errorf("an access group id over MaxInt32 is valid: %v", err)
	}
}

// Every module gets the daemon's time zone, defaults applied: jobs
// schedule in it (3c-4a).
func TestLoadModuleTimezone(t *testing.T) {
	tests := []struct{ central, want string }{
		{"version: 1\nmodules:\n  alpha: {enabled: true}\n", "Local"},
		{"version: 1\ndaemon: {timezone: Europe/Rome}\nmodules:\n  alpha: {enabled: true}\n", "Europe/Rome"},
		{"version: 1\ndaemon: {timezone: UTC}\nmodules:\n  alpha: {enabled: false}\n", "UTC"},
	}
	for _, tt := range tests {
		cfg := mustLoad(t, map[string]string{"sentinel.yaml": tt.central}, nil)
		if alpha, _ := cfg.Module("alpha"); alpha.Timezone != tt.want {
			t.Errorf("%q: module timezone %q, want %q", tt.central, alpha.Timezone, tt.want)
		}
	}
}

// D-093 (5), Q2: redaction leaves values under 4 bytes alone, so the ones
// likely to be secrets are reported, by name: the value is the secret.
func TestShortSecretWarnings(t *testing.T) {
	const value = "x9z"
	tests := []struct {
		name string
		file string
		vars map[string]string
		want string
	}{
		{"a short expansion", "daemon: {socket: \"/run/${SOCK}.sock\"}\n", map[string]string{"SOCK": value}, "${SOCK}"},
		{"a sensitive header", "notifications:\n  channels:\n    - {name: w, type: webhook, url: \"https://x.org\", headers: {Authorization: " + value + "}}\n", nil, "headers.Authorization"},
		{"a harmless header", "notifications:\n  channels:\n    - {name: w, type: webhook, url: \"https://x.org\", headers: {X-Tag: " + value + "}}\n", nil, ""},
		{"a long expansion", "daemon: {socket: \"/run/${SOCK}.sock\"}\n", map[string]string{"SOCK": "sentinel"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := mustLoad(t, map[string]string{"sentinel.yaml": "version: 1\n" + tt.file}, tt.vars)
			var hits []string
			for _, w := range cfg.Warnings {
				if strings.Contains(w.Message, value) || strings.Contains(w.Path, value) {
					t.Errorf("the value is printed: %+v", w)
				}
				if strings.Contains(w.Message, "shorter than 4 bytes") {
					hits = append(hits, w.Path)
				}
			}
			if (tt.want == "") != (len(hits) == 0) || (tt.want != "" && !strings.Contains(strings.Join(hits, " "), tt.want)) {
				t.Errorf("warnings %+v, want %q", cfg.Warnings, tt.want)
			}
		})
	}
}

// F4 (3e-6b): an explicit "0000" is not "unset"; it used to load as the
// 0660 default, widening what the operator asked for. An absent or null key
// still takes the default.
func TestLoadSocketModeDefault(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want FileMode // 0: refused as not granting the owner read and write
	}{
		{"absent", "version: 1\n", DefaultSocketMode},
		{"null", "version: 1\ndaemon:\n  socket_mode:\n", DefaultSocketMode},
		{"tilde", "version: 1\ndaemon: {socket_mode: ~}\n", DefaultSocketMode},
		{"explicit", "version: 1\ndaemon: {socket_mode: \"0640\"}\n", 0o640},
		{"explicit zero", "version: 1\ndaemon: {socket_mode: \"0000\"}\n", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(t, map[string]string{"sentinel.yaml": tc.doc}, nil)
			if tc.want == 0 {
				requireProblem(t, err, "daemon.socket_mode", "must grant read and write to the owner")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Daemon.SocketMode != tc.want {
				t.Errorf("socket_mode = %s, want %s", cfg.Daemon.SocketMode, tc.want)
			}
		})
	}
}
