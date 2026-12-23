package supervisor

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
)

// D-058, D-086: name and command are enough; every default applies.
func TestProcessDefaults(t *testing.T) {
	in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": "version: 1\nservices:\n  - name: worker\n    command: /bin/sh\n"}, &fakeLauncher{})
	def := in.byName["worker"].def
	want := Process{Command: "/bin/sh", Args: []string{}, WorkingDir: "/", Env: []string{"PATH=" + defaultPath},
		Output: Output{Kind: outputLog}, StopSignal: syscall.SIGTERM, StopTimeout: 10 * time.Second, StartupGrace: 5 * time.Second}
	if def.Type != typeProcess || def.URL != nil || !equalProcess(def.Process, want) {
		t.Errorf("def = %+v\nwant %+v", def.Process, want)
	}
	if !in.processes || len(in.warnings) != 0 {
		t.Errorf("armed %v, warnings %v", in.processes, in.warnings)
	}
}

func equalProcess(a, b Process) bool {
	return a.Command == b.Command && slices.Equal(a.Args, b.Args) && a.Script == b.Script && a.User == b.User &&
		a.Group == b.Group && (a.Cred == nil) == (b.Cred == nil) && a.WorkingDir == b.WorkingDir &&
		slices.Equal(a.Env, b.Env) && a.Output == b.Output && a.StopSignal == b.StopSignal &&
		a.StopTimeout == b.StopTimeout && a.StartupGrace == b.StartupGrace && a.Limits == b.Limits
}

// Every key of a process service, decoded.
func TestProcessKeys(t *testing.T) {
	logDir := t.TempDir()
	body := "version: 1\nservices:\n" +
		"  - name: worker\n    command: /bin/sh\n    args: [-c, \"exit 0\"]\n    user: worker\n    group: staff\n" +
		"    working_dir: /tmp\n    environment: {QUEUE: jobs, PATH: /opt/bin, API_TOKEN: \"${TOKEN}\"}\n" +
		"    output: {file: " + logDir + "/w.log, mode: \"0600\"}\n    stop_signal: INT\n    stop_timeout: 30s\n    startup_grace: 0s\n" +
		"    limits: {memory: 512MiB}\n    notifications: [ops]\n" +
		"  - name: job\n    script: \"echo hi\"\n    output: discard\n" +
		"  - name: job2\n    type: process\n    script: \"echo hi\"\n    shell: /bin/sh\n"
	in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": body}, &fakeLauncher{})
	w := in.byName["worker"].def.Process
	if w.Cred == nil || w.Cred.UID != 1001 || w.Cred.GID != 50 || len(w.Cred.Groups) != 0 {
		t.Errorf("cred = %+v", w.Cred)
	}
	wantEnv := []string{"API_TOKEN=tok-9f8e7d", "PATH=/opt/bin", "QUEUE=jobs"}
	if !slices.Equal(w.Env, wantEnv) || !slices.Equal(w.Args, []string{"-c", "exit 0"}) || w.WorkingDir != "/tmp" ||
		w.Output != (Output{Kind: outputFile, File: logDir + "/w.log", Mode: 0o600}) || w.StopSignal != syscall.SIGINT ||
		w.StopTimeout != 30*time.Second || w.StartupGrace != 0 || w.Limits.Memory != 512<<20 {
		t.Errorf("worker = %+v", w)
	}
	j := in.byName["job"].def.Process
	if !j.Script || j.Command != defaultShell || !slices.Equal(j.Args, []string{"-c", "echo hi"}) || j.Output.Kind != outputDiscard {
		t.Errorf("job = %+v", j)
	}
	if in.byName["job2"].def.Type != typeProcess {
		t.Error("explicit type: process not taken")
	}
}

// Every invalid key is reported with its line, and no problem quotes a
// value: arguments, scripts and environment values may hold secrets.
func TestProcessProblems(t *testing.T) {
	untrusted := filepath.Join(t.TempDir(), "open")
	if err := os.MkdirAll(untrusted, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(untrusted+"/prog", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(untrusted, 0o777); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, service string
		want          string // in the problem
	}{
		{"ambiguous", "{name: a, url: \"https://h/\", command: /bin/sh}", "ambiguous service"},
		{"neither", "{name: a}", "needs url (an http service), command or script (a process service) or unit"},
		{"command and script", "{name: a, command: /bin/sh, script: \"x\"}", "command and script exclude each other"},
		{"relative command", "{name: a, command: sh}", "command must be an absolute path"},
		{"unclean command", "{name: a, command: /bin/../bin/sh}", "must be a clean path"},
		{"shell with command", "{name: a, command: /bin/sh, shell: /bin/sh}", "shell goes with script"},
		{"args with script", "{name: a, script: x, args: [a]}", "args go with command"},
		{"empty script", "{name: a, script: \"\"}", "script is empty"},
		{"relative shell", "{name: a, script: x, shell: sh}", "shell must be an absolute path"},
		{"missing command", "{name: a, command: /nonexistent/prog}", "the program cannot be run"},
		{"untrusted command", "{name: a, command: " + untrusted + "/prog}", "untrusted executable"},
		{"unknown user", "{name: a, command: /bin/sh, user: nobody-here}", "user not found"},
		{"numeric user without group", "{name: a, command: /bin/sh, user: \"1001\"}", "needs a group"},
		{"empty user", "{name: a, command: /bin/sh, user: \"\"}", "must not be empty"},
		{"relative working_dir", "{name: a, command: /bin/sh, working_dir: tmp}", "working_dir must be an absolute path"},
		{"bad env name", "{name: a, command: /bin/sh, environment: {\"1X\": v}}", "invalid variable name"},
		{"NUL in env", "{name: a, command: /bin/sh, environment: {X: \"a\\0b\"}}", "contains a NUL byte"},
		{"bad output", "{name: a, command: /bin/sh, output: journal}", "output must be log, discard"},
		{"integer mode", "{name: a, command: /bin/sh, output: {file: /tmp/x.log, mode: 0640}}", "quoted"},
		{"writable mode", "{name: a, command: /bin/sh, output: {file: /tmp/x.log, mode: \"0666\"}}", "must not be writable"},
		{"relative output", "{name: a, command: /bin/sh, output: {file: x.log}}", "output file must be an absolute path"},
		{"output on root", "{name: a, command: /bin/sh, output: {file: /}}", "output file is the root directory"},
		{"stop signal", "{name: a, command: /bin/sh, stop_signal: SIGSEGV}", "stop_signal must be one of"},
		{"stop timeout", "{name: a, command: /bin/sh, stop_timeout: 10m}", "must be between 1s and 5m0s"},
		{"startup grace", "{name: a, command: /bin/sh, startup_grace: 1h}", "must be between 0s and 10m0s"},
		{"failure_policy", "{name: a, command: /bin/sh, failure_policy: {consecutive_failures: 2}}", "every exit of a process is a failure"},
		{"check_interval", "{name: a, command: /bin/sh, check_interval: 10s}", "check_interval is for checked services"},
		{"on_shutdown", "{name: a, command: /bin/sh, on_shutdown: wait}", "on_shutdown is for jobs: a process service runs until it is stopped"},
		{"recovery not a mapping", "{name: a, command: /bin/sh, recovery: 3}", "recovery must be a mapping"},
		{"recovery action", "{name: a, command: /bin/sh, recovery: {action: notify}}", "action must be restart"},
		{"recovery unknown key", "{name: a, command: /bin/sh, recovery: {retries: 3}}", "unknown field"},
		{"max_attempts", "{name: a, command: /bin/sh, recovery: {max_attempts: 0}}", "must be between 1 and 100"},
		{"window", "{name: a, command: /bin/sh, recovery: {window: 10s}}", "must be between 1m0s and 24h0m0s"},
		{"delay", "{name: a, command: /bin/sh, recovery: {delay: 10ms}}", "must be between 100ms and 10m0s"},
		{"backoff", "{name: a, command: /bin/sh, recovery: {backoff: linear}}", "backoff must be fixed or exponential"},
		{"max_delay with fixed", "{name: a, command: /bin/sh, recovery: {backoff: fixed, max_delay: 1m}}", "max_delay goes with backoff: exponential"},
		{"max_delay below delay", "{name: a, command: /bin/sh, recovery: {delay: 10s, max_delay: 5s}}", "must be between delay (10s)"},
		{"stable_after below grace", "{name: a, command: /bin/sh, startup_grace: 30s, recovery: {stable_after: 10s}}",
			"must not be shorter than startup_grace"},
		{"cooldown", "{name: a, command: /bin/sh, recovery: {cooldown: 30s}}", "must be between 1m0s and 168h0m0s"},
		{"recovery on http", "{name: a, url: \"https://h/\", recovery: {max_attempts: 3}}", "nothing to restart"},
		{"empty limits", "{name: a, command: /bin/sh, limits: {}}", "limits is empty"},
		{"null limits", "{name: a, command: /bin/sh, limits: null}", "limits is empty"},
		{"limits not a mapping", "{name: a, command: /bin/sh, limits: 512MiB}", "limits must be a mapping"},
		{"limit not supported", "{name: a, command: /bin/sh, limits: {memory: 64MiB, cpu: 2}}", "only limits.memory is supported"},
		{"memory zero", "{name: a, command: /bin/sh, limits: {memory: 0}}", "between 1MiB and 1024TiB"},
		{"memory below 1MiB", "{name: a, command: /bin/sh, limits: {memory: 1023KiB}}", "between 1MiB and 1024TiB"},
		{"memory above 1PiB", "{name: a, command: /bin/sh, limits: {memory: 1125899906842625}}", "between 1MiB and 1024TiB"},
		{"memory above int64", "{name: a, command: /bin/sh, limits: {memory: 9223372036854775808}}", "between 1MiB and 1024TiB"},
		{"memory largest uint64", "{name: a, command: /bin/sh, limits: {memory: 18446744073709551615}}", "between 1MiB and 1024TiB"},
		{"memory null", "{name: a, command: /bin/sh, limits: {memory: null}}", "memory must be a size such as 512MiB"},
		{"memory empty", "{name: a, command: /bin/sh, limits: {memory: }}", "memory must be a size such as 512MiB"},
		{"memory overflows", "{name: a, command: /bin/sh, limits: {memory: 18446744073709551616}}", "invalid size"},
		{"memory not a size", "{name: a, command: /bin/sh, limits: {memory: lots}}", "invalid size"},
		{"limits on http", "{name: a, url: \"https://h/\", limits: {memory: 64MiB}}", "limits are for process services"},
		{"enabled not a boolean", "{name: a, command: /bin/sh, enabled: maybe}", "line "},
		{"http key", "{name: a, command: /bin/sh, method: GET}", "unknown field"},
		{"process key on http", "{name: a, url: \"https://h/\", user: worker}", "unknown field"},
		{"explicit http with command", "{name: a, type: http, command: /bin/sh}", "unknown field"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := "version: 1\nservices:\n  - " + tt.service + "\n"
			_, err := configureProcs(t, map[string]string{"supervisor/a.yaml": body}, &fakeLauncher{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), "line ") {
				t.Errorf("no line in %v", err)
			}
		})
	}
}

// D-084 (5): a process service without recovery gets the defaults;
// every key can be set; stable_after is never shorter than startup_grace.
func TestProcessRecoveryConfig(t *testing.T) {
	body := "version: 1\nservices:\n  - {name: plain, command: /bin/sh}\n" +
		"  - {name: slow, command: /bin/sh, startup_grace: 3m}\n" +
		"  - name: tuned\n    command: /bin/sh\n    recovery: {action: restart, max_attempts: 2, window: 1h, delay: 5s," +
		" backoff: fixed, stable_after: 30s, cooldown: 2h}\n" +
		"  - {name: capped, command: /bin/sh, recovery: {delay: 2s, max_delay: 2s}}\n" +
		"  - {name: manual, command: /bin/sh, recovery: {cooldown: 0s}}\n"
	in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": body}, &fakeLauncher{})
	tests := []struct {
		name string
		want Recovery
	}{
		{"plain", Recovery{MaxAttempts: 5, Window: 10 * time.Minute, Delay: time.Second, Backoff: config.BackoffExponential,
			MaxDelay: time.Minute, StableAfter: time.Minute, Cooldown: 10 * time.Minute}},
		{"slow", Recovery{MaxAttempts: 5, Window: 10 * time.Minute, Delay: time.Second, Backoff: config.BackoffExponential,
			MaxDelay: time.Minute, StableAfter: 3 * time.Minute, Cooldown: 10 * time.Minute}},
		{"tuned", Recovery{MaxAttempts: 2, Window: time.Hour, Delay: 5 * time.Second, Backoff: config.BackoffFixed,
			MaxDelay: 5 * time.Second, StableAfter: 30 * time.Second, Cooldown: 2 * time.Hour}},
		{"capped", Recovery{MaxAttempts: 5, Window: 10 * time.Minute, Delay: 2 * time.Second, Backoff: config.BackoffExponential,
			MaxDelay: 2 * time.Second, StableAfter: time.Minute, Cooldown: 10 * time.Minute}},
		// D-013: a cooldown of 0 keeps the service exhausted until a reset.
		{"manual", Recovery{MaxAttempts: 5, Window: 10 * time.Minute, Delay: time.Second, Backoff: config.BackoffExponential,
			MaxDelay: time.Minute, StableAfter: time.Minute, Cooldown: 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := in.byName[tt.name].def.Recovery; got != tt.want {
				t.Errorf("recovery = %+v, want %+v", got, tt.want)
			}
		})
	}
	// The policy is not part of the digest: changing it keeps the budget.
	if in.byName["plain"].digest != digestOf(Service{Type: typeProcess, Process: in.byName["plain"].def.Process}) {
		t.Error("the recovery policy is in the digest")
	}
}

// No problem quotes an argument, a script or an environment value, even
// when they are invalid (secrets, threat model T-08).
func TestProcessProblemsHideValues(t *testing.T) {
	long := strings.Repeat("s3cr3t", maxArgBytes)
	body := "version: 1\nservices:\n  - name: a\n    command: /bin/sh\n    args: [\"" + long + "\", \"x\\0SECRETARG\"]\n" +
		"    environment: {TOKEN: \"" + strings.Repeat("v", maxEnvValue+1) + "\", OTHER: \"y\\0SECRETENV\", \"bad name\": \"${TOKEN}\"}\n" +
		"  - name: b\n    script: \"x\\0SECRETSCRIPT\"\n"
	_, err := configureProcs(t, map[string]string{"supervisor/a.yaml": body}, &fakeLauncher{})
	if err == nil {
		t.Fatal("accepted")
	}
	for _, secret := range []string{"s3cr3t", "SECRETARG", "SECRETENV", "SECRETSCRIPT", "tok-9f8e7d", "vvvv"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("a problem quotes %q: %v", secret, err)
		}
	}
}

// D-084 (1): without the central switch, process services are validated
// and a warning says they will not run; the switch is the only central key.
func TestProcessSwitch(t *testing.T) {
	files := map[string]string{"sentinel.yaml": centralFile,
		"supervisor/a.yaml": "version: 1\nservices:\n  - {name: a, command: /bin/sh}\n  - {name: b, script: x}\n"}
	in := mustConfigureProcs(t, files, &fakeLauncher{})
	if in.processes || len(in.warnings) != 1 || !strings.Contains(in.warnings[0].Message, "2 process services are configured but modules.supervisor.processes is false") {
		t.Errorf("armed %v, warnings %+v", in.processes, in.warnings)
	}
	files = map[string]string{"sentinel.yaml": centralFile + "    processes: true\n    mode: enforce\n",
		"supervisor/a.yaml": "version: 1\nservices:\n  - {name: a, command: /bin/sh}\n"}
	if _, err := configureProcs(t, files, &fakeLauncher{}); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Errorf("unknown central key: %v", err)
	}
	var verr *config.ValidationError
	files = map[string]string{"sentinel.yaml": centralFile + "    processes: true\n",
		"supervisor/a.yaml": "version: 1\nservices:\n  - {name: a, command: relative}\n"}
	if _, err := configureProcs(t, files, &fakeLauncher{}); err == nil || !asValidation(err, &verr) {
		t.Errorf("an armed switch must not skip validation: %v", err)
	}
}

// The shipped example stays valid. Its programs and users do not exist
// here, so only what Configure checks without the system is checked.
func TestProcessExampleFile(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "configs", "supervisor", "process.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	mc, err := moduleConfig(t, map[string]string{"sentinel.yaml": armedCentral, "supervisor/process.yaml": string(data)},
		map[string]string{"BILLING_DB_URL": "postgres://x"})
	if err != nil {
		t.Fatal(err)
	}
	p := parse(mc)
	if len(p.problems) != 0 || len(p.warnings) != 0 || p.count(typeProcess) != 3 {
		t.Errorf("problems %v, warnings %v, %d services", p.problems, p.warnings, len(p.services))
	}
}

// D-090: the bounds of limits.memory are inclusive.
func TestMemoryLimitBounds(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  uint64
	}{{"1MiB", 1 << 20}, {"1048576", 1 << 20}, {"1024TiB", 1 << 50}, {"1125899906842624", 1 << 50}, {"512MB", 512e6}} {
		t.Run(tt.value, func(t *testing.T) {
			body := "version: 1\nservices:\n  - {name: a, command: /bin/sh, limits: {memory: " + tt.value + "}}\n"
			in, err := configureProcs(t, map[string]string{"supervisor/a.yaml": body}, &fakeLauncher{})
			if err != nil {
				t.Fatal(err)
			}
			if got := in.byName["a"].def.Process.Limits.Memory; got != tt.want {
				t.Errorf("memory = %d, want %d", got, tt.want)
			}
		})
	}
}

// D-021: an unsupported limit is refused once, with its reason, and the
// supported one is still checked beside it.
func TestUnsupportedLimit(t *testing.T) {
	body := "version: 1\nservices:\n  - name: a\n    command: /bin/sh\n    limits:\n      cpu: 2\n      memory: 1KiB\n"
	_, err := configureProcs(t, map[string]string{"supervisor/a.yaml": body}, &fakeLauncher{})
	var v *config.ValidationError
	if !asValidation(err, &v) || len(v.Problems) != 2 {
		t.Fatalf("err = %v", err)
	}
	if p := v.Problems[0]; p.Path != "services[0].limits.cpu" || !strings.Contains(p.Message, "line 6: only limits.memory") {
		t.Errorf("cpu: %+v", p)
	}
	if p := v.Problems[1]; p.Path != "services[0].limits.memory" || !strings.Contains(p.Message, "line 7:") {
		t.Errorf("memory: %+v", p)
	}
}

// The digest of a process service does not change when the program keys
// are shared with jobs (3c-4a): a changed digest would make every process
// service start again from unknown after an upgrade.
func TestProcessDigestGolden(t *testing.T) {
	body := "version: 1\nservices:\n" +
		"  - name: worker\n    command: /bin/sh\n    args: [-c, \"exit 0\"]\n    working_dir: /tmp\n" +
		"    environment: {QUEUE: jobs}\n    output: discard\n    stop_signal: INT\n    stop_timeout: 30s\n    startup_grace: 2s\n" +
		"  - name: script\n    script: \"echo hi\"\n    shell: /bin/sh\n"
	in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": body}, &fakeLauncher{})
	for name, want := range map[string]string{
		"worker": "sha256:529a848cfd285bc2bc4c4c41032f65ce5df5dd31cf9461802d5e179cb9dbe35c",
		"script": "sha256:bd10958a1301e79acd669b9ce48c3aa8c0ab8187a9e2f57434755955ebfa5186",
	} {
		if got := in.byName[name].digest; got != want {
			t.Errorf("%s digest = %s, want %s", name, got, want)
		}
	}
}
