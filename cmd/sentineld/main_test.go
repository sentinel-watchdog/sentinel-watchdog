package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/daemon"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/sdnotify"
)

// helperEnv makes the test binary act as sentineld (TestMain), so tests
// can send real signals to a real process.
const helperEnv = "SENTINELD_TEST_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "run":
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	case "probe":
		modules = probeModules
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	case "hungstop":
		modules = hungStopModules
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	case "waiter":
		modules = waiterModules
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	case "slowstart", "hungstart":
		modules = slowModules(os.Getenv(helperEnv) == "hungstart")
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	case "umask":
		run([]string{"-version"}, io.Discard, io.Discard)
		fmt.Printf("%04o\n", syscall.Umask(0))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// writeConfig writes a central file whose state directory is inside the
// test's temporary directory, and returns its path and the state path.
func writeConfig(t *testing.T, extra string) (string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "swc") // short: the socket path has a 104-byte limit on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	stateDir := filepath.Join(dir, "state")
	body := fmt.Sprintf("version: 1\ndaemon:\n  socket: %s\n  state_dir: %s\n  shutdown_timeout: 5s\n%s",
		filepath.Join(dir, "run", "s.sock"), stateDir, extra)
	path := filepath.Join(dir, "sentinel.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, stateDir
}

func runCmd(args ...string) (int, string, string) {
	var stdout, stderr strings.Builder
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := runCmd("-version")
	if code != exitOK || !strings.HasPrefix(out, "sentineld ") {
		t.Errorf("exit %d, output %q", code, out)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{{"-nope"}, {"extra"}} {
		if code, _, _ := runCmd(args...); code != exitUsage {
			t.Errorf("%v: exit %d, want %d", args, code, exitUsage)
		}
	}
}

// -validate warns about a program that will run as root, whoever runs it
// (D-105, Q-A of review 3e-2).
func TestValidateRootWarning(t *testing.T) {
	path, _ := writeConfig(t, "modules:\n  supervisor: {enabled: true, processes: true}\n")
	dir := filepath.Join(filepath.Dir(path), "supervisor")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("version: 1\nservices:\n  - {name: w, command: /bin/sh}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCmd("-validate", "-config", path)
	if code != exitOK || !strings.Contains(out, "runs as root") {
		t.Errorf("exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
}

// -validate reports every problem, exits 1 on an invalid configuration
// and changes nothing on disk.
func TestValidate(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		code  int
		want  []string
	}{
		{"valid", "", exitOK, []string{"configuration is valid"}},
		{"two problems", "notifications:\n  core: [missing]\nmodules:\n  firewall: {enabled: true}\n", exitFailure,
			[]string{"error: ", "notifications.core: line 7: channel 1 of the route", "firewall"}},
		{"planned module", "modules:\n  remote: {enabled: true}\n", exitFailure, []string{"remote"}},
		// B-050: a variable the environment lacks leaves it undecided; any
		// other problem refuses the configuration.
		{"only an unset variable", unsetChannel, exitUndecided,
			[]string{`error: `, `"SENTINEL_TEST_UNSET_URL" is not set`}},
		{"unset variable and an unknown key", unsetChannel + "no_such_key: true\n", exitFailure,
			[]string{`unknown field "no_such_key"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, stateDir := writeConfig(t, tt.extra)
			code, out, _ := runCmd("-validate", "-config", path)
			if code != tt.code {
				t.Errorf("exit %d, want %d; output:\n%s", code, tt.code, out)
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q:\n%s", w, out)
				}
			}
			if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("-validate created the state directory: %v", err)
			}
		})
	}
}

// unsetChannel is a channel whose URL names a variable no test sets.
const unsetChannel = "notifications:\n  channels:\n    - {name: w, type: webhook, url: \"${SENTINEL_TEST_UNSET_URL}\"}\n"

// A result that cannot be written is never a refusal (exit 1): a package
// hook would keep the old version running for a reason nobody saw (B-050).
func TestValidateUnwritableResult(t *testing.T) {
	for _, extra := range []string{"", "modules:\n  firewall: {enabled: true}\n"} {
		path, _ := writeConfig(t, extra)
		var stderr strings.Builder
		if code := run([]string{"-validate", "-config", path}, failWriter{}, &stderr); code != exitUndecided {
			t.Errorf("%q: exit %d, want %d; stderr:\n%s", extra, code, exitUndecided, stderr.String())
		}
	}
}

// failWriter fails every write, as a closed pipe does.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestInvalidConfigurationRefusesToStart(t *testing.T) {
	path, stateDir := writeConfig(t, "modules:\n  firewall: {enabled: true}\n")
	code, _, errOut := runCmd("-config", path)
	if code != exitFailure || !strings.Contains(errOut, "firewall") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an invalid configuration created the state directory: %v", err)
	}
}

// startHelper runs the test binary as sentineld and waits until it logs
// that it is ready.
func startHelper(t *testing.T, args ...string) (*exec.Cmd, *bufio.Scanner) {
	t.Helper()
	cmd, lines, _ := startHelperWith(t, []string{helperEnv + "=run"}, args...)
	return cmd, lines
}

// startHelperWith is startHelper with extra environment variables; it also
// returns the lines logged up to "ready".
func startHelperWith(t *testing.T, env []string, args ...string) (*exec.Cmd, *bufio.Scanner, []string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), env...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := bufio.NewScanner(stderr)
	ready := make(chan []string, 1)
	go func() {
		var before []string
		for lines.Scan() {
			before = append(before, lines.Text())
			if strings.Contains(lines.Text(), "sentineld ready") {
				ready <- before
				return
			}
		}
		ready <- nil
	}()
	select {
	case before := <-ready:
		if before == nil {
			t.Fatal("sentineld exited before it was ready")
		}
		return cmd, lines, before
	case <-time.After(30 * time.Second):
		t.Fatal("sentineld not ready after 30s")
	}
	return nil, nil, nil // unreachable: t.Fatal
}

// B-004 (Q3): a log destination that closes, such as a pipe whose reader
// has ended, never ends sentineld: it reloads and stops cleanly, its
// records lost.
func TestClosedLogPipeDoesNotEndTheDaemon(t *testing.T) {
	path, _ := writeConfig(t, "")
	cmd := exec.Command(os.Args[0], "-config", path)
	cmd.Env = append(os.Environ(), helperEnv+"=run")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make(chan bool, 1)
	go func() {
		lines := bufio.NewScanner(stderr)
		for lines.Scan() {
			if strings.Contains(lines.Text(), "sentineld ready") {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("sentineld exited before it was ready")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("sentineld not ready after 30s")
	}
	_ = stderr.Close() // the reader ends: every later write gets EPIPE
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM} {
		time.Sleep(200 * time.Millisecond) // let the reload log first
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatalf("%s: %v (the daemon has ended)", sig, err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("exit: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("sentineld did not exit after SIGTERM")
	}
}

// Review 3e-3 R5: SIGPIPE is handled from the first write: an invalid
// configuration reported to a closed stderr still exits 1.
func TestClosedStderrBeforeTheFirstWrite(t *testing.T) {
	path, _ := writeConfig(t, "bogus: 1\n")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close() // nobody will ever read
	cmd := exec.Command(os.Args[0], "-config", path)
	cmd.Env = append(os.Environ(), helperEnv+"=run")
	cmd.Stderr = w
	err = cmd.Run()
	_ = w.Close()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != exitFailure {
		t.Errorf("exit: %v, want status %d", err, exitFailure)
	}
}

// Re-review 3e-3 R6: with SIGPIPE handled, a version that cannot be
// written is a failure, not a silent success.
func TestVersionToAClosedStdout(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	cmd := exec.Command(os.Args[0], "-version")
	cmd.Env = append(os.Environ(), helperEnv+"=run")
	cmd.Stdout = w
	err = cmd.Run()
	_ = w.Close()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != exitFailure {
		t.Errorf("exit: %v, want status %d", err, exitFailure)
	}
}

// SIGTERM and SIGINT stop the daemon cleanly: exit 0 after "stopped".
func TestSignalsStopTheDaemon(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			path, stateDir := writeConfig(t, "")
			cmd, lines := startHelper(t, "-config", path)
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			stopped := false
			for lines.Scan() {
				stopped = stopped || strings.Contains(lines.Text(), "sentineld stopped")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("exit: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("sentineld did not exit after the signal")
			}
			if !stopped {
				t.Error("shutdown not logged")
			}
			if info, err := os.Stat(stateDir); err != nil || info.Mode().Perm() != 0o750 {
				t.Errorf("state directory: %v, mode %v", err, info.Mode().Perm())
			}
		})
	}
}

// SIGHUP reloads the configuration (D-075): an invalid file is rejected and
// the daemon keeps running, a valid one is applied; both are audited with
// the signal as actor, and the daemon still stops cleanly afterwards.
func TestSIGHUPReloads(t *testing.T) {
	path, stateDir := writeConfig(t, "")
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd, scanner := startHelper(t, "-config", path)
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	waitLine := func(want string) {
		t.Helper()
		timeout := time.After(30 * time.Second)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("sentineld exited before logging %q", want)
				}
				if strings.Contains(line, want) {
					return
				}
			case <-timeout:
				t.Fatalf("no %q after 30s", want)
			}
		}
	}
	reload := func(body string, want string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		waitLine(want)
	}

	reload(string(valid)+"modules:\n  firewall: {enabled: true}\n", "configuration reload rejected")
	reload(strings.Replace(string(valid), "shutdown_timeout: 5s", "shutdown_timeout: 6s", 1), "configuration reloaded")

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitLine("sentineld stopped")
	for range lines { // drain, so that the process can exit
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("exit: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(stateDir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var results []string
	for line := range strings.Lines(string(data)) {
		if !strings.Contains(line, `"action":"core.config_reload"`) {
			continue
		}
		if !strings.Contains(line, `"actor":{"kind":"signal"}`) {
			t.Errorf("reload record without the signal as actor: %s", line)
		}
		for _, r := range []string{"intent", "failed", "ok"} {
			if strings.Contains(line, `"result":"`+r+`"`) {
				results = append(results, r)
			}
		}
	}
	if want := []string{"intent", "failed", "intent", "ok"}; !slices.Equal(results, want) {
		t.Errorf("audited reload results %v, want %v", results, want)
	}
}

// The daemon sets its own umask whatever it inherits.
func TestUmaskIsRestrictive(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", `umask 000; exec "$0"`, os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"=umask")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != fmt.Sprintf("%04o", umask) {
		t.Errorf("umask %s, want %04o", got, umask)
	}
}

// slowStart is a test module whose Start announces itself on stderr and
// waits for ctx (or, with ignoreCtx, forever).
type slowStart struct {
	name      string
	ignoreCtx bool
}

func (m slowStart) Name() string { return m.name }

func (m slowStart) Configure(config.ModuleConfig) (module.Configured, error) { return m, nil }

func (m slowStart) Start(ctx context.Context, _ module.Runtime) error {
	fmt.Fprintln(os.Stderr, "entered start", m.name)
	if m.ignoreCtx {
		select {}
	}
	<-ctx.Done()
	return nil
}

func (slowStart) Stop(context.Context) error { return nil }

// hungStop is a test module whose Stop never returns: the daemon's stop
// uses its whole budget and ends unclean.
type hungStop struct{}

func (hungStop) Name() string                                               { return "a" }
func (m hungStop) Configure(config.ModuleConfig) (module.Configured, error) { return m, nil }
func (hungStop) Start(context.Context, module.Runtime) error                { return nil }
func (hungStop) Stop(context.Context) error                                 { select {} }

func hungStopModules(func([]byte) error) (*module.Registry, error) {
	reg, err := daemon.Modules(nil)
	if err != nil {
		return nil, err
	}
	return reg, reg.Register(func() module.Module { return hungStop{} })
}

// Review 3e-3 R6: an unclean stop still writes its last records ("stop
// incomplete") to a stderr that reads: Stop keeps part of its budget for
// the end, and the flush has what is left of it.
func TestUncleanStopLogsItsEnd(t *testing.T) {
	path, _ := writeConfig(t, "modules:\n  a: {enabled: true}\n")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "shutdown_timeout: 5s", "shutdown_timeout: 1s", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, lines, _ := startHelperWith(t, []string{helperEnv + "=hungstop"}, "-config", path)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var rest []string
	for lines.Scan() {
		rest = append(rest, lines.Text())
	}
	if err := cmd.Wait(); err == nil {
		t.Error("an unclean stop exited 0")
	}
	if !strings.Contains(strings.Join(rest, "\n"), "stop incomplete") {
		t.Errorf("the last record is lost:\n%s", strings.Join(rest, "\n"))
	}
}

// slowModules registers two slow test modules, "a" before "b".
func slowModules(ignoreCtx bool) func(func([]byte) error) (*module.Registry, error) {
	return func(func([]byte) error) (*module.Registry, error) {
		reg, err := daemon.Modules(nil)
		if err != nil {
			return nil, err
		}
		for _, name := range []string{"a", "b"} {
			if err := reg.Register(func() module.Module { return slowStart{name: name, ignoreCtx: ignoreCtx} }); err != nil {
				return nil, err
			}
		}
		return reg, nil
	}
}

// Review 2c-1 R4: a signal during start lets the starting module return and
// starts no other; a second signal ends a start that ignores the first, at
// once (the process dies of SIGTERM, well before the 5s start timeout).
// Neither tells systemd it is ready (D-079).
func TestSignalDuringStart(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		signals int
	}{
		{"first signal cancels start", "slowstart", 1},
		{"second signal ends the process", "hungstart", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, socket := notifySocket(t)
			path, _ := writeConfig(t, "modules:\n  a: {enabled: true}\n  b: {enabled: true}\n")
			cmd := exec.Command(os.Args[0], "-config", path)
			cmd.Env = append(os.Environ(), helperEnv+"="+tt.mode, sdnotify.EnvSocket+"="+socket)
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			lines := make(chan string, 64)
			go func() {
				defer close(lines)
				for sc := bufio.NewScanner(stderr); sc.Scan(); {
					lines <- sc.Text()
				}
			}()
			var out []string
			timeout := time.After(30 * time.Second)
			for entered := false; !entered; {
				select {
				case line, ok := <-lines:
					if !ok {
						t.Fatalf("sentineld exited before starting a:\n%s", strings.Join(out, "\n"))
					}
					out = append(out, line)
					entered = strings.Contains(line, "entered start a")
				case <-timeout:
					t.Fatal("module a never started")
				}
			}
			for range tt.signals {
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				time.Sleep(100 * time.Millisecond) // let the first signal be handled
			}
			exited := make(chan error, 1)
			go func() {
				for line := range lines {
					out = append(out, line)
				}
				exited <- cmd.Wait()
			}()
			select {
			case err = <-exited:
			case <-time.After(3 * time.Second): // shorter than the 5s start timeout
				t.Fatal("sentineld did not exit promptly after the signal")
			}
			log := strings.Join(out, "\n")
			if strings.Contains(log, "entered start b") {
				t.Errorf("b started after the signal:\n%s", log)
			}
			var sent []string
			for d := datagram(t, conn, 10*time.Millisecond); d != ""; d = datagram(t, conn, 10*time.Millisecond) {
				sent = append(sent, d)
			}
			if slices.ContainsFunc(sent, func(d string) bool { return strings.Contains(d, sdnotify.Ready) }) {
				t.Errorf("READY after a cancelled start: %q", sent)
			}
			if tt.signals == 1 {
				if err != nil {
					t.Errorf("exit: %v\n%s", err, log)
				}
				return
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("exit %v, want death by SIGTERM", err)
			}
			if status, ok := exitErr.Sys().(syscall.WaitStatus); !ok || !status.Signaled() || status.Signal() != syscall.SIGTERM {
				t.Errorf("exit %v, want death by SIGTERM", exitErr)
			}
		})
	}
}
