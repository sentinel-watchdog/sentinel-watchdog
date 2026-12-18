package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/state"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/executor"
)

const workerService = "version: 1\nservices:\n  - name: worker\n    command: /bin/sh\n    args: [\"--token\", \"ARGSECRET\"]\n" +
	"    environment: {API_KEY: \"literal-secret-42\", SHORT: ab}\n    startup_grace: 2s\n    stop_signal: SIGINT\n    stop_timeout: 3s\n" +
	"    notifications: [ops]\n"

// readFileState reads the supervisor's state file under dir.
func readFileState(t *testing.T, dir string) fileState {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, moduleName, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		SchemaVersion int       `json:"schema_version"`
		Data          fileState `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.SchemaVersion != stateVersion {
		t.Fatalf("state file %s: %v", raw, err)
	}
	// A file the next start would find corrupt loses every record (review
	// 3c-4a R1): every test that reads the file checks it.
	if err := env.Data.Validate(); err != nil {
		t.Fatalf("state file is invalid: %v\n%s", err, raw)
	}
	return env.Data
}

// AC1, AC3: the process is launched once with the configured spec,
// becomes healthy after startup_grace; a crash is one service_failed, and
// recovery launches it again after the first delay (D-087).
func TestProcessLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		defer r.stop(t)
		synctest.Wait()
		if l.launches() != 1 {
			t.Fatalf("%d launches", l.launches())
		}
		spec := l.spec(0)
		if spec.Arg0 != "/bin/sh" || !filepath.IsAbs(spec.Path) || spec.Dir != "/" ||
			strings.Join(spec.Args, " ") != "--token ARGSECRET" ||
			strings.Join(spec.Env, " ") != "API_KEY=literal-secret-42 PATH="+defaultPath+" SHORT=ab" {
			t.Errorf("spec = %+v", spec)
		}
		s := statusOf(t, in, "worker")
		if s.Phase != phaseStarting || s.Pid != 1001 || s.State != "unknown" || s.Starts != 1 || s.StartedAt.IsZero() {
			t.Errorf("starting: %+v", s)
		}
		if g := readFileState(t, r.stateDir).Groups["worker"]; g.Pgid != 1001 || g.Boot != testBoot {
			t.Errorf("group record not saved at launch: %+v", g)
		}
		tick(2 * time.Second)
		if s := statusOf(t, in, "worker"); s.Phase != phaseRunning || s.State != "healthy" {
			t.Errorf("after the grace: %+v", s)
		}
		l.proc(0).end(executor.Exit{Code: 0}, nil) // status 0 is a failure too
		synctest.Wait()
		evs := r.drain()
		if len(evs) != 1 || evs[0].Type != EventServiceFailed || evs[0].Attributes["failure"] != string(FailureExited) ||
			evs[0].Attributes["exit_code"] != 0 || evs[0].Attributes["startup"] != false || evs[0].SourceType != "process" ||
			evs[0].PreviousState != "healthy" {
			t.Fatalf("events = %+v", evs)
		}
		for _, secret := range []string{"ARGSECRET", "literal-secret-42", "/bin/sh"} {
			if strings.Contains(evs[0].Message, secret) || strings.Contains(r.logs.String(), secret) {
				t.Errorf("%q in an event or the log", secret)
			}
		}
		s = statusOf(t, in, "worker")
		if s.Phase != phaseRestarting || s.State != "failed" || s.Pid != 0 || s.LastExit == nil || s.LastExit.Code != 0 ||
			s.LastFailure != string(FailureExited) || s.IncidentID != evs[0].ID || s.NextAttemptAt.IsZero() {
			t.Errorf("after the exit: %+v", s)
		}
		if _, ok := readFileState(t, r.stateDir).Groups["worker"]; ok {
			t.Error("the group record outlived the process")
		}
		incident := evs[0].ID
		tick(time.Second)
		evs = r.drain()
		if l.launches() != 2 || len(evs) != 1 || evs[0].Type != EventServiceRestarted || evs[0].CorrelationID != incident ||
			evs[0].Attributes["attempt"] != 1 {
			t.Fatalf("launches %d, events %+v", l.launches(), evs)
		}
		if s := statusOf(t, in, "worker"); s.Restarts != 1 || s.Attempts != 1 || s.Starts != 2 || s.Phase != phaseStarting {
			t.Errorf("after the restart: %+v", s)
		}
	})
}

// An exit before startup_grace, and an exit by a signal.
func TestProcessExitDuringStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		defer r.stop(t)
		synctest.Wait()
		l.proc(0).end(executor.Exit{Code: -1, Signal: "signal 40"}, nil) // outside the named signals
		synctest.Wait()
		evs := r.drain()
		if len(evs) != 1 || evs[0].Attributes["failure"] != string(FailureKilled) || evs[0].Attributes["signal"] != "signal 40" ||
			evs[0].Attributes["startup"] != true || evs[0].PreviousState != "unknown" {
			t.Fatalf("events = %+v", evs)
		}
		// The state file with that signal loads again, not as corrupt.
		r.stop(t)
		in2 := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, &fakeLauncher{})
		r2 := start(t, in2, r.stateDir)
		defer r2.stop(t)
		if strings.Contains(r2.logs.String(), "corrupt") || statusOf(t, in2, "worker").LastExit.Signal != "signal 40" {
			t.Errorf("reload: %s", r2.logs.String())
		}
	})
}

// Start failures are classified; the output sink of a failed launch is
// closed.
func TestProcessStartFailures(t *testing.T) {
	tests := []struct {
		err  error
		want Failure
	}{
		{fs.ErrNotExist, FailureNotFound},
		{fs.ErrPermission, FailurePermission},
		{syscall.EPERM, FailurePermission},
		{executor.ErrUnsupported, FailureUnsupported},
		{errFakeExec, FailureExec},
	}
	for _, tt := range tests {
		t.Run(string(tt.want), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &fakeLauncher{launchErr: tt.err}
				in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
				r := start(t, in, "")
				defer r.stop(t)
				synctest.Wait()
				evs := r.drain()
				if len(evs) != 1 || evs[0].Attributes["failure"] != string(tt.want) {
					t.Fatalf("events = %+v", evs)
				}
				if s := statusOf(t, in, "worker"); s.State != "failed" || s.LastFailure != string(tt.want) {
					t.Errorf("status = %+v", s)
				}
			})
		})
	}
}

// D-084 (1): with the switch off nothing is launched, but the group a
// previous run left is still cleaned up.
func TestProcessNotArmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		writeStateFile(t, stateDir, `{"services": {}, "groups": {"worker": {"pgid": 4242, "sid": 50, "start": 9, "boot": "`+testBoot+`"}}}`)
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"sentinel.yaml": centralFile, "supervisor/a.yaml": workerService}, l)
		r := start(t, in, stateDir)
		defer r.stop(t)
		synctest.Wait()
		if l.launches() != 0 {
			t.Fatal("launched without modules.supervisor.processes")
		}
		if c := l.cleaned(); len(c) != 1 || c[0].Pgid != 4242 {
			t.Errorf("cleanups = %+v", c)
		}
		st, _ := in.status("")
		if st.ProcessesArmed || st.Services[0].Phase != phaseNotArmed || st.PendingCleanups != 0 {
			t.Errorf("status = %+v", st)
		}
	})
}

// writeStateFile writes a supervisor state file of the current version.
func writeStateFile(t *testing.T, stateDir, data string) {
	t.Helper()
	dir := filepath.Join(stateDir, moduleName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	doc := `{"schema_version": 2, "data": ` + data + `}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

// D-084 (2): a recorded group is cleaned up before the service's launch;
// records of services no longer configured as processes are cleaned up
// too; a failed cleanup keeps the service from starting and the record
// for the next run.
func TestProcessCleanupAtStart(t *testing.T) {
	groups := `"groups": {"worker": {"pgid": 4242, "sid": 50, "start": 9, "boot": "` + testBoot + `"},` +
		` "gone": {"pgid": 4343, "sid": 50, "start": 9, "boot": "` + testBoot + `"},` +
		` "web": {"pgid": 4444, "sid": 50, "start": 9, "boot": "` + testBoot + `"}}`
	files := func() map[string]string {
		return map[string]string{"supervisor/a.yaml": workerService + "  - {name: web, url: \"https://h/\"}\n"}
	}
	t.Run("success", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "state")
			writeStateFile(t, stateDir, `{"services": {}, `+groups+`}`)
			l := &fakeLauncher{}
			r := start(t, mustConfigureProcs(t, files(), l), stateDir)
			defer r.stop(t)
			synctest.Wait()
			got := map[int]bool{}
			for _, g := range l.cleaned() {
				got[g.Pgid] = true
			}
			if len(got) != 3 || !got[4242] || !got[4343] || !got[4444] || l.launches() != 1 {
				t.Errorf("cleanups %v, launches %d", got, l.launches())
			}
			g := readFileState(t, stateDir).Groups
			if len(g) != 1 || g["worker"].Pgid != 1001 {
				t.Errorf("records = %+v: only the new process's", g)
			}
		})
	})
	t.Run("failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "state")
			writeStateFile(t, stateDir, `{"services": {}, `+groups+`}`)
			l := &fakeLauncher{cleanupErr: executor.ErrCleanupIncomplete}
			in := mustConfigureProcs(t, files(), l)
			r := start(t, in, stateDir)
			defer r.stop(t)
			synctest.Wait()
			if l.launches() != 0 {
				t.Fatal("launched beside what a previous run left")
			}
			evs := r.drain()
			if len(evs) != 1 || evs[0].Attributes["failure"] != string(FailureCleanup) {
				t.Errorf("events = %+v", evs)
			}
			if g := readFileState(t, stateDir).Groups; len(g) != 3 {
				t.Errorf("records = %+v: all must stay", g)
			}
			if st, _ := in.status(""); st.PendingCleanups != 3 {
				t.Errorf("pending = %d", st.PendingCleanups)
			}
		})
	})
}

// AC5: Stop stops the process with its stop signal and timeout; that is
// not a failure; the record is cleared and the launcher closed.
func TestProcessStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		synctest.Wait()
		r.stop(t)
		if c := l.proc(0).stopCalls(); len(c) != 1 || c[0] != (stopCall{syscall.SIGINT, 3 * time.Second}) {
			t.Errorf("stops = %+v", c)
		}
		if len(r.drain()) != 0 {
			t.Error("a stop by sentineld emitted an event")
		}
		if s := statusOf(t, in, "worker"); s.Phase != phaseStopped || s.State != "unknown" || s.LastFailure != "" {
			t.Errorf("status = %+v", s)
		}
		if g := readFileState(t, r.stateDir).Groups; len(g) != 0 || !l.closed {
			t.Errorf("records %+v, closed %v", g, l.closed)
		}
	})
}

// A process that does not end when stopped makes Stop fail at its
// deadline (the daemon treats the instance as not stopped, D-078) and its
// record stays for the next start.
func TestProcessStopStubborn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		synctest.Wait()
		l.proc(0).stubborn = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := in.Stop(ctx); err == nil || !strings.Contains(err.Error(), "1 processes did not end") {
			t.Fatalf("Stop = %v", err)
		}
		if g := readFileState(t, r.stateDir).Groups; g["worker"].Pgid != 1001 {
			t.Errorf("records = %+v", g)
		}
	})
}

// C4: a launch that completes while the module stops is owned and
// stopped like any other.
func TestProcessLaunchDuringStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{gate: make(chan struct{})}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		start(t, in, "")
		synctest.Wait() // the loop is in Launch
		stopped := make(chan error)
		go func() { stopped <- in.Stop(context.Background()) }()
		synctest.Wait()
		close(l.gate) // the launch succeeds after the cancellation
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		if l.launches() != 1 || len(l.proc(0).stopCalls()) != 1 {
			t.Errorf("launches %d; the late process was not stopped", l.launches())
		}
	})
}

// Q3 (D-086): a relaunched process with an open incident (a previous
// run's crash) recovers after a minute of running, not at startup_grace.
func TestProcessRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		files := map[string]string{"supervisor/a.yaml": workerService}
		in := mustConfigureProcs(t, files, l)
		r := start(t, in, "")
		synctest.Wait()
		l.proc(0).end(executor.Exit{Code: 3}, nil)
		synctest.Wait()
		failed := r.drain()[0]
		r.stop(t)
		l2 := &fakeLauncher{}
		in2 := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l2)
		r2 := start(t, in2, r.stateDir)
		defer r2.stop(t)
		tick(30 * time.Second) // launched at 1s: the incident was open, so this is attempt 1
		if evs := r2.drain(); statusOf(t, in2, "worker").State != "failed" || len(evs) != 1 || evs[0].Type != EventServiceRestarted {
			t.Fatalf("recovered before stable_after: %+v", evs)
		}
		tick(31 * time.Second)
		evs := r2.drain()
		if len(evs) != 1 || evs[0].Type != EventServiceRecovered || evs[0].CorrelationID != failed.ID {
			t.Fatalf("events = %+v", evs)
		}
		if s := statusOf(t, in2, "worker"); s.State != "healthy" || s.IncidentID != "" {
			t.Errorf("status = %+v", s)
		}
	})
}

// A crash while an incident is open adds no second service_failed.
func TestProcessCrashDuringIncident(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		synctest.Wait()
		l.proc(0).end(executor.Exit{Code: 3}, nil)
		synctest.Wait()
		incident := r.drain()[0].ID
		r.stop(t)
		l2 := &fakeLauncher{}
		in2 := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l2)
		r2 := start(t, in2, r.stateDir)
		defer r2.stop(t)
		tick(time.Second)
		l2.proc(0).end(executor.Exit{Code: 4}, nil)
		synctest.Wait()
		for _, e := range r2.drain() {
			if e.Type == EventServiceFailed {
				t.Errorf("a second service_failed: %+v", e)
			}
		}
		if s := statusOf(t, in2, "worker"); s.IncidentID != incident || s.Failures != 2 || s.LastExit.Code != 4 {
			t.Errorf("status = %+v", s)
		}
	})
}

// D-086: a process's log output is masked with the configuration's
// secrets and the environment's values (four bytes or more).
func TestProcessOutputRedacted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{output: []string{"key is literal-secret-42", "token tok-9f8e7d here", "short ab stays"}}
		files := map[string]string{"supervisor/a.yaml": workerService +
			"  - name: other\n    command: /bin/sh\n    environment: {T: \"${TOKEN}\"}\n    output: discard\n"}
		in := mustConfigureProcs(t, files, l)
		r := &rig{in: in, stateDir: filepath.Join(t.TempDir(), "state"), logs: &syncBuffer{}}
		dir, err := state.OpenDir(r.stateDir, clock.Real())
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		rt := runtimeFor(r, dir)
		rt.Secrets = []string{"tok-9f8e7d"}
		if err := in.Start(context.Background(), rt); err != nil {
			t.Fatal(err)
		}
		defer r.stop(t)
		synctest.Wait()
		logs := r.logs.String()
		if strings.Contains(logs, "literal-secret-42") || strings.Contains(logs, "tok-9f8e7d") ||
			!strings.Contains(logs, "key is [REDACTED]") || !strings.Contains(logs, "token [REDACTED] here") ||
			!strings.Contains(logs, "short ab stays") || !strings.Contains(logs, "stream=stdout") {
			t.Errorf("logs:\n%s", logs)
		}
		for i := range l.launches() {
			if spec := l.spec(i); slices.Contains(spec.Env, "T=tok-9f8e7d") && spec.Stdout != nil { // "other" discards
				t.Error("discard has a sink")
			}
		}
	})
}

// Audit 3e-6 F10: a launch refused for its program or its output file
// logs the error masked: a path built from a secret (${VAR}) shows no part
// of the value.
func TestPrepareErrorsAreMasked(t *testing.T) {
	tests := []struct {
		name string
		// spoil makes the launch fail once Configure has checked the paths.
		spoil func(t *testing.T, dir string)
		want  Failure
	}{
		{"missing program", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "bin", "worker")); err != nil {
				t.Fatal(err)
			}
		}, FailureNotFound},
		{"untrusted program", func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "bin"), 0o777); err != nil {
				t.Fatal(err)
			}
		}, FailureUntrusted},
		{"missing output directory", func(t *testing.T, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, "out")); err != nil {
				t.Fatal(err)
			}
		}, FailureOutput},
	}
	for _, tt := range tests {
		// The value is a secret of the configuration, or only a value of
		// the program's environment (review of 3e-6c RC10).
		for _, via := range []string{"configuration", "environment"} {
			t.Run(tt.name+" via "+via, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const secret = "zq-secret-dir"
					dir := filepath.Join(t.TempDir(), secret)
					for _, sub := range []string{"bin", "out"} {
						if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
							t.Fatal(err)
						}
					}
					prog := filepath.Join(dir, "bin", "worker")
					if err := os.WriteFile(prog, []byte("#!/bin/sh\n"), 0o755); err != nil {
						t.Fatal(err)
					}
					body := "version: 1\nservices:\n  - name: worker\n    command: " + prog +
						"\n    output: {file: " + filepath.Join(dir, "out", "out.log") + "}\n"
					l := &fakeLauncher{}
					in, err := configureProcs(t, map[string]string{"supervisor/a.yaml": body}, l)
					if err != nil {
						t.Skipf("the temporary directory is not trusted here: %v", err)
					}
					if via == "environment" {
						// Only the launch knows the value: the module's list
						// does not hold it, as after a reload that dropped
						// it (re-review of 3e-6c R5).
						r := start(t, in, "")
						defer r.stop(t)
						synctest.Wait()
						tt.spoil(t, dir)
						pr := in.services[0].def.Process
						pr.Env = append(slices.Clip(pr.Env), "T="+secret)
						before := len(r.logs.String())
						if _, _, f := in.prepareProgram(pr, withEnvMasked(in.redactor(), pr.Env), "service", "worker", ""); f != tt.want {
							t.Errorf("failure %q", f)
						}
						if logs := r.logs.String()[before:]; strings.Contains(logs, secret) || !strings.Contains(logs, "[REDACTED]") {
							t.Errorf("logs:\n%s", logs)
						}
						return
					}
					tt.spoil(t, dir)
					r := startWithSecrets(t, in, secret)
					defer r.stop(t)
					synctest.Wait()
					if s := statusOf(t, in, "worker"); s.LastFailure != string(tt.want) || l.launches() != 0 {
						t.Errorf("%d launches, %+v", l.launches(), s)
					}
					if logs := r.logs.String(); strings.Contains(logs, secret) || !strings.Contains(logs, "[REDACTED]") {
						t.Errorf("logs:\n%s", logs)
					}
				})
			})
		}
	}
}

// D-009: an output file that cannot be opened is output_failed, and no
// process starts; one that can is the sink of both streams.
func TestProcessOutputFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		svc := func(name, file string) string {
			return "  - name: " + name + "\n    command: /bin/sh\n    output: {file: " + file + "}\n"
		}
		if err := os.Symlink("/etc/passwd", filepath.Join(dir, "planted.log")); err != nil {
			t.Fatal(err)
		}
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": "version: 1\nservices:\n" +
			svc("good", dir+"/good.log") + svc("planted", dir+"/planted.log")}, l)
		r := start(t, in, "")
		defer r.stop(t)
		synctest.Wait()
		if s := statusOf(t, in, "planted"); s.LastFailure != string(FailureOutput) {
			t.Errorf("planted link: %+v", s)
		}
		if l.launches() != 1 || l.spec(0).Stdout == nil || l.spec(0).Stdout != l.spec(0).Stderr {
			t.Errorf("good: %+v", l.specs)
		}
		if info, err := os.Stat(dir + "/good.log"); err != nil || info.Mode().Perm() != 0o640 {
			t.Errorf("good.log: %v %v", info, err)
		}
	})
}

// An output sink that failed is reported once the process ends.
func TestProcessOutputLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		defer r.stop(t)
		synctest.Wait()
		l.proc(0).end(executor.Exit{Code: 1}, errors.New("disk full"))
		synctest.Wait()
		if s := statusOf(t, in, "worker"); !s.OutputLost {
			t.Errorf("status = %+v", s)
		}
	})
}

// Audit 3e-6 F5: a configuration secret that contains the process's own
// environment value is masked whole in its output. Masking the
// environment first left "XYZ-" and "-ABC" around the placeholder, which
// the configuration's secret then no longer matched.
func TestProcessOutputMasksASecretAroundItsEnvironment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{output: []string{"webhook XYZ-literal-secret-42-ABC end"}}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := startWithSecrets(t, in, "XYZ-literal-secret-42-ABC")
		defer r.stop(t)
		synctest.Wait()
		if logs := r.logs.String(); strings.Contains(logs, "XYZ-") || strings.Contains(logs, "-ABC") ||
			!strings.Contains(logs, "webhook [REDACTED] end") {
			t.Errorf("logs:\n%s", logs)
		}
	})
}

// Review 3b-2 R4: a configuration secret inside a longer environment value
// (and the reverse) does not leave the rest of the longer one exposed.
func TestProcessRedactorMasksOverlappingSources(t *testing.T) {
	ss := []*service{{def: Service{Process: Process{Env: []string{"TOKEN=prefix-private-token", "SHORT=priv"}}}}}
	r := processRedactor([]string{"prefix", "x-prefix-private-token-y"}, ss, nil).mask
	for in, want := range map[string]string{
		"prefix-private-token":     "[REDACTED]",
		"x-prefix-private-token-y": "[REDACTED]",
		"a priv b":                 "a [REDACTED] b",
	} {
		if got := r(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// Review 3b-2 R1: a launch that completes after Stop gave up waiting for
// its loop is stopped by the loop itself.
func TestLateLaunchIsStoppedAfterStopDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{gate: make(chan struct{})}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		start(t, in, "")
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := in.Stop(ctx); err == nil {
			t.Fatal("expected the blocked launch to exceed Stop's deadline")
		}
		close(l.gate)
		synctest.Wait()
		if got := len(l.proc(0).stopCalls()); got != 1 {
			t.Fatalf("late successful launch escaped Stop (%d stops)", got)
		}
		if s := statusOf(t, in, "worker"); s.Phase != phaseStopped || s.Pid != 0 {
			t.Errorf("status = %+v", s)
		}
	})
}

// Review 3b-2 R1: a Start the daemon gave up waiting for launches nothing.
func TestAbandonedStartLaunchesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := &rig{in: in, stateDir: filepath.Join(t.TempDir(), "state"), logs: &syncBuffer{}}
		dir, err := state.OpenDir(r.stateDir, clock.Real())
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := in.Start(ctx, runtimeFor(r, dir)); !errors.Is(err, context.Canceled) {
			t.Fatalf("Start = %v", err)
		}
		synctest.Wait()
		if l.launches() != 0 || !l.closed {
			t.Errorf("launches %d, launcher closed %v", l.launches(), l.closed)
		}
	})
}

// Review 3b-2 R3: when the leader ends but its group cannot be confirmed
// empty, the record stays for the next start.
func TestLeaderExitKeepsUncleanedGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{cleanupErr: executor.ErrCleanupIncomplete}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		defer r.stop(t)
		synctest.Wait()
		l.proc(0).end(executor.Exit{Code: 0}, nil)
		synctest.Wait()
		if _, ok := readFileState(t, r.stateDir).Groups["worker"]; !ok {
			t.Fatal("discarded the group record without confirming the group is gone")
		}
		tick(time.Hour) // recovery retries the cleanup, and launches nothing beside the survivors
		c := l.cleaned()
		for _, g := range c {
			if g.Pgid != 1001 {
				t.Errorf("cleanups = %+v", c)
			}
		}
		if len(c) < 2 || l.launches() != 1 {
			t.Errorf("%d cleanups, %d launches", len(c), l.launches())
		}
	})
}

// Review 3b-2 R3: the record of a stopped process goes only once its group
// is confirmed empty.
func TestStopKeepsUncleanedGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		synctest.Wait()
		l.mu.Lock()
		l.cleanupErr = executor.ErrCleanupIncomplete
		l.mu.Unlock()
		r.stop(t)
		if g := readFileState(t, r.stateDir).Groups; g["worker"].Pgid != 1001 {
			t.Errorf("records = %+v", g)
		}
	})
}

// Review 3b-2 R5: launches in flight reserve their record, so concurrent
// launches never write more records than a state file may hold. The state
// keeps maxGroups-1 records of a previous run that cannot be cleaned up;
// two services launch at once: one gets the last slot, the other is
// refused before it starts.
func TestConcurrentLaunchesRespectGroupLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var b strings.Builder
		for i := range maxGroups - 1 {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, `"old-%d": {"pgid": 4242, "sid": 50, "start": 9, "boot": "%s"}`, i, testBoot)
		}
		stateDir := filepath.Join(t.TempDir(), "state")
		writeStateFile(t, stateDir, `{"services": {}, "groups": {`+b.String()+`}}`)
		l := &fakeLauncher{gate: make(chan struct{}), cleanupErr: executor.ErrCleanupIncomplete}
		files := map[string]string{"supervisor/a.yaml": workerService + "  - name: second\n    command: /bin/sh\n"}
		in := mustConfigureProcs(t, files, l)
		r := start(t, in, stateDir)
		defer r.stop(t)
		synctest.Wait()
		close(l.gate)
		synctest.Wait()
		f := readFileState(t, stateDir)
		if err := f.Validate(); err != nil {
			t.Fatalf("launches wrote invalid state: %v", err)
		}
		if l.launches() != 1 {
			t.Errorf("%d launches, want 1", l.launches())
		}
		refused := 0
		for _, name := range []string{"worker", "second"} {
			if statusOf(t, in, name).LastFailure == string(FailureCleanup) {
				refused++
			}
		}
		if refused != 1 {
			t.Errorf("%d services refused, want 1", refused)
		}
	})
}

// Review 3b-2 R4 (second pass): crossing configuration and environment
// secrets leave nothing of either.
func TestProcessRedactorMasksCrossingSecrets(t *testing.T) {
	ss := []*service{{def: Service{Process: Process{Env: []string{"TOKEN=private-token"}}}}}
	r := processRedactor([]string{"prefix-private"}, ss, nil).mask
	if got := r("prefix-private-token"); got != "[REDACTED]" {
		t.Fatalf("secret partially exposed: %q", got)
	}
}

// Review of 3e-6c RC4: a launch's masker keeps the module's list as it is
// and adds the program's own values beside it: copying the whole list per
// launch costs memory for every process that runs, output or not.
func TestLaunchMaskerSharesTheModuleList(t *testing.T) {
	env := make([]string, 0, 20000)
	for i := range 20000 {
		env = append(env, fmt.Sprintf("K%d=value-%06d", i, i))
	}
	module := processRedactor(nil, []*service{{def: Service{Process: Process{Env: env}}}}, nil)
	own := []string{"OWN=launch-own-value"}
	const launches = 10
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	kept := make([]masker, 0, launches)
	for range launches {
		kept = append(kept, withEnvMasked(module, own))
	}
	runtime.ReadMemStats(&after)
	if perLaunch := (after.TotalAlloc - before.TotalAlloc) / launches; perLaunch > 64<<10 {
		t.Errorf("%d bytes per launch: the module's list was copied", perLaunch)
	}
	if got := kept[0].mask("x launch-own-value value-000042 y"); got != "x [REDACTED] [REDACTED] y" {
		t.Errorf("masked %q", got)
	}
}

// B-029 (code-review-2 R4 of 3e-6c): equal values of the same length are
// kept once, so each output line is scanned once per distinct secret.
func TestProcessRedactorKeepsEachSecretOnce(t *testing.T) {
	ss := []*service{{def: Service{Process: Process{Env: []string{"A=tok-1111", "B=tok-2222", "C=tok-1111"}}}}}
	m := processRedactor([]string{"tok-2222", "tok-1111"}, ss, nil)
	if len(m) != 1 || !slices.Equal(m[0], []string{"tok-1111", "tok-2222"}) {
		t.Errorf("masker = %q", m)
	}
}

// Re-review of 3e-6c R3: a launch adds only the environment values the
// module's list does not hold, so no secret is searched twice per line.
func TestLaunchMaskerKeepsEachSecretOnce(t *testing.T) {
	ss := []*service{{def: Service{Process: Process{Env: []string{"A=tok-1111"}}}}}
	m := withEnvMasked(processRedactor(nil, ss, nil), []string{"A=tok-1111", "B=tok-3333"})
	if len(m) != 2 || !slices.Equal(m[0], []string{"tok-1111"}) || !slices.Equal(m[1], []string{"tok-3333"}) {
		t.Errorf("masker = %q", m)
	}
}

// heldCloser holds its first Close until release is closed, as a sink
// whose last line waits does, and counts them all.
type heldCloser struct {
	entered, release chan struct{}
	closes           atomic.Int32
}

func (c *heldCloser) Close() error {
	if c.closes.Add(1) == 1 {
		close(c.entered)
		<-c.release
	}
	return nil
}

// Audit 3e-6 c1-codex R9 (B-098): a process that ended by itself, its end
// still being recorded when module Stop gives up on the loops, is recorded
// once: Stop neither closes its sinks again nor calls the end its own.
func TestProcessEndRecordedOnceBesideStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		in := mustConfigureProcs(t, map[string]string{"supervisor/a.yaml": workerService}, l)
		r := start(t, in, "")
		defer r.stop(t)
		synctest.Wait()
		s := in.byName["worker"]
		if !in.endLoop(t.Context(), s) { // the process stays owned; the test is its loop now
			t.Fatal("the loop did not end")
		}
		p := l.proc(0)
		p.end(executor.Exit{Code: 3}, nil)
		sink := &heldCloser{entered: make(chan struct{}), release: make(chan struct{})}
		sinks := []io.Closer{sink}
		recorded := make(chan struct{})
		go func() {
			defer close(recorded)
			in.recordEnd(t.Context(), s, launched{proc: p, group: s.group}, sinks, false)
		}()
		<-sink.entered
		if !in.stopOne(t.Context(), s, p, sinks) {
			t.Error("stopOne reports a process that has ended as not stopped")
		}
		close(sink.release)
		<-recorded
		if n := sink.closes.Load(); n != 1 {
			t.Errorf("the sink was closed %d times, want 1", n)
		}
		if st := statusOf(t, in, "worker"); st.Phase != phaseExited || st.LastExit == nil || st.LastExit.Code != 3 {
			t.Errorf("status %+v, want the process's own end", st)
		}
	})
}
