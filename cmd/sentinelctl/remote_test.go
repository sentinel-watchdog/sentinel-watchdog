package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/audit"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/authz"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/transport"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/daemon"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
)

// startDaemon runs an in-process daemon on a temporary socket. Its peers
// are faked as root: real credentials are Linux-only and covered by
// internal/platform/peercred.
func startDaemon(t *testing.T) string {
	t.Helper()
	return startDaemonWith(t, nil)
}

// startDaemonWith runs prepare on the state directory before the daemon
// starts.
func startDaemonWith(t *testing.T, prepare func(stateDir string)) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "swl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if prepare != nil {
		state := filepath.Join(dir, "state")
		if err := os.Mkdir(state, 0o750); err != nil {
			t.Fatal(err)
		}
		prepare(state)
	}
	cfg := &config.Config{Daemon: config.Daemon{
		Socket: filepath.Join(dir, "run", "s.sock"), SocketMode: 0o660,
		StateDir: filepath.Join(dir, "state"), ShutdownTimeout: config.Duration(5 * time.Second),
	}}
	d := daemon.New(cfg, nil, daemon.Options{
		Logger: slog.New(slog.DiscardHandler), Version: "9.9.9", LogRecordsDropped: func() uint64 { return 42 },
		Modules:         map[string]config.ModuleAvailability{"supervisor": config.ModulePlanned},
		PeerCredentials: func(*net.UnixConn) (authz.Peer, error) { return authz.Peer{UID: 0}, nil },
	})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return cfg.Daemon.Socket
}

func TestRemoteCommands(t *testing.T) {
	socket := startDaemon(t)
	tests := []struct {
		args   []string
		code   int
		stdout []string
		stderr string
	}{
		{[]string{"status", "-socket", socket}, exitOK, []string{"sentineld 9.9.9, up ", "MODULE", "supervisor", "planned", "CHANNEL", "audit chain: ok, last record 0", "log records dropped: 42"}, ""},
		{[]string{"audit", "-socket", socket}, exitOK, []string{"audit chain: ok", "SEQ"}, ""},
		{[]string{"audit", "-n", "0", "-socket", socket}, exitFailure, nil, "bad_request"},
		{[]string{"audit", "-n", "5000", "-socket", socket}, exitFailure, nil, "bad_request"},
		{[]string{"modules", "-socket", socket}, exitOK, []string{"MODULE", "supervisor  planned"}, ""},
		{[]string{"config", "show", "-socket", socket}, exitOK, []string{`"daemon": {`, `"socket": "` + socket}, ""},
		{[]string{"events", "-socket", socket}, exitOK, []string{"no events since sentineld started"}, ""},
		{[]string{"events", "-n", "0", "-socket", socket}, exitFailure, nil, "limit must be 1 to 256 (bad_request)"},
		{[]string{"status", "-socket", socket, "extra"}, exitUsage, nil, "unexpected argument"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args[:1], " "), func(t *testing.T) {
			code, out, errOut := runCmd(tt.args...)
			if code != tt.code || !strings.Contains(errOut, tt.stderr) {
				t.Fatalf("exit %d (want %d)\nstdout: %s\nstderr: %s", code, tt.code, out, errOut)
			}
			for _, want := range tt.stdout {
				if !strings.Contains(out, want) {
					t.Errorf("stdout lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestRemoteJSON(t *testing.T) {
	socket := startDaemon(t)
	code, out, errOut := runCmd("status", "-json", "-socket", socket)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var st api.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Version != "9.9.9" {
		t.Errorf("status %+v, %v\n%s", st, err, out)
	}
}

// The errors an operator meets get an explanation, not a raw system error.
func TestRemoteExplainsFailures(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "none.sock")
	if code, _, errOut := runCmd("status", "-socket", missing); code != exitFailure || !strings.Contains(errOut, "sentineld is not running") {
		t.Errorf("no daemon: exit %d, %s", code, errOut)
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the socket's mode")
	}
	socket := startDaemon(t)
	if err := os.Chmod(socket, 0); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCmd("status", "-socket", socket); code != exitFailure || !strings.Contains(errOut, "no access to") {
		t.Errorf("no access: exit %d, %s", code, errOut)
	}
}

// B-069: a peer chosen with -socket cannot send the terminal control
// characters, neither in an error's code nor in a result printed as JSON.
func TestRemoteEscapesThePeer(t *testing.T) {
	tests := []struct{ name, answer string }{
		{"error code", `{"version":1,"error":{"code":"bad\u009b31m","message":"no"}}`},
		{"JSON result", "{\"version\":1,\"result\":{\"version\":\"1\u009b31m\"}}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "sw") // short: a socket path has a limit
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			l, err := net.Listen("unix", filepath.Join(dir, "s"))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			go func() {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = conn.Read(make([]byte, 4096))
				_, _ = io.WriteString(conn, tt.answer+"\n")
			}()
			_, out, errOut := runCmd("status", "-json", "-socket", l.Addr().String())
			if all := out + errOut; strings.ContainsRune(all, '\u009b') || !strings.Contains(all, `\u009b31m`) {
				t.Errorf("not escaped: %q", all)
			}
		})
	}
}

// Audit 1.0 F-ac4f12ffca: -json prints text a program chose. What a
// terminal could interpret is escaped, and the value stays the same.
func TestTerminalJSON(t *testing.T) {
	const text = "a\u009b31mb\u202ec\u007fd \u00e8 \U0001f600 \U000e0001"
	in, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	value := jsontext.Value(in)
	if err := value.Indent(); err != nil {
		t.Fatal(err)
	}
	out := terminalJSON(value)
	for _, r := range out {
		if r != '\n' && r != '\t' && !unicode.IsGraphic(r) {
			t.Errorf("%U reaches the terminal: %q", r, out)
		}
	}
	if !strings.Contains(out, "\u00e8 \U0001f600") {
		t.Errorf("readable text was escaped: %s", out)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["text"] != text {
		t.Errorf("the value changed: %q, %v", got["text"], err)
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("nginx\x1b[31m"); got != `"nginx\x1b[31m"` {
		t.Errorf("printable = %s", got)
	}
	if got := printable("nginx.service"); got != "nginx.service" {
		t.Errorf("printable = %s", got)
	}
}

// sentinelctl audit shows the last records and what a broken chain means.
func TestAuditCommand(t *testing.T) {
	socket := startDaemonWith(t, func(state string) {
		root, err := os.OpenRoot(state)
		if err != nil {
			t.Fatal(err)
		}
		l, err := audit.Open(root, audit.Options{Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		uid := uint32(1000)
		for _, r := range []audit.Result{audit.ResultDenied, audit.ResultIntent} {
			_, err := l.Record(context.Background(), audit.Entry{Actor: audit.Actor{Kind: audit.ActorSocket, UID: &uid, PID: 7},
				Action: "supervisor.stop", Target: "worker", Result: r, Detail: map[string]string{"tier": "read"}})
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := l.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
	code, out, errOut := runCmd("audit", "-n", "1", "-socket", socket)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"audit chain: ok, last record 2", "TARGET", "socket uid 1000 pid 7", "supervisor.stop  worker",
		"intent", "tier=read"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "denied") {
		t.Errorf("-n 1 printed more than one record:\n%s", out)
	}

	broken := startDaemonWith(t, func(state string) {
		if err := os.WriteFile(filepath.Join(state, "audit.jsonl"), []byte("tampered\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if code, out, _ := runCmd("status", "-socket", broken); code != exitOK ||
		!strings.Contains(out, "audit chain: BROKEN (bad_record at audit.jsonl line 1): operate and admin requests are refused") {
		t.Errorf("status of a broken chain: exit %d\n%s", code, out)
	}
}

// startReloadDaemon runs an in-process daemon loaded from a central file
// that the test rewrites, and returns the socket and the file's path.
func startReloadDaemon(t *testing.T) (string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "swr") // short: the socket path has a 104-byte limit on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "sentinel.yaml")
	body := "version: 1\ndaemon:\n  socket: " + filepath.Join(dir, "s.sock") + "\n  state_dir: " +
		filepath.Join(dir, "state") + "\n  shutdown_timeout: 5s\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := daemon.Modules(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, mods, err := daemon.Load(reg, path)
	if err != nil {
		t.Fatal(err)
	}
	d := daemon.New(cfg, mods, daemon.Options{
		Logger: slog.New(slog.DiscardHandler), Version: "9.9.9", Modules: reg.Availability(),
		Load:            func() (*config.Config, []module.Instance, error) { return daemon.Load(reg, path) },
		PeerCredentials: func(*net.UnixConn) (authz.Peer, error) { return authz.Peer{UID: 0}, nil },
	})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return cfg.Daemon.Socket, path
}

// sentinelctl reload prints what the reload did, or every problem of a
// rejected configuration, one per line; status then shows the outcome.
func TestReloadCommand(t *testing.T) {
	socket, path := startReloadDaemon(t)
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rewrite := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rewrite(strings.Replace(string(valid), "shutdown_timeout: 5s", "shutdown_timeout: 5s\n  socket_mode: \"0600\"", 1))
	code, out, errOut := runCmd("reload", "-socket", socket)
	if code != exitOK || !strings.Contains(out, "configuration reloaded: ") ||
		!strings.Contains(out, "warning: daemon.socket_mode changed: restart sentineld to apply it") {
		t.Errorf("reload: exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}

	rewrite(string(valid) + "notifications:\n  core: [missing]\nmodules:\n  firewall: {enabled: true}\n")
	code, out, errOut = runCmd("reload", "-socket", socket)
	if code != exitFailure || out != "" ||
		!strings.Contains(errOut, "the configuration was not reloaded; sentineld keeps the running one:\n  ") ||
		!strings.Contains(errOut, "notifications.core: line 7: channel 1 of the route") || !strings.Contains(errOut, "firewall") {
		t.Errorf("rejected reload: exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	if strings.Count(errOut, "\n  ") < 2 {
		t.Errorf("problems not one per line:\n%s", errOut)
	}

	code, out, _ = runCmd("status", "-socket", socket)
	if code != exitOK || !strings.Contains(out, "last reload: rejected at ") || !strings.Contains(out, "configuration: ") {
		t.Errorf("status after reloads: exit %d\n%s", code, out)
	}
	if code, _, errOut := runCmd("reload", "-timeout", "soon", "-socket", socket); code != exitUsage {
		t.Errorf("bad -timeout: exit %d, %s", code, errOut)
	}
}

// A reload that does not answer in time may still be running: the CLI
// says so instead of a bare timeout.
func TestReloadCommandTimeout(t *testing.T) {
	dir, err := os.MkdirTemp("", "swt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { // reads the request and never answers
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
	}()
	code, _, errOut := runCmd("reload", "-timeout", "100ms", "-socket", socket)
	if code != exitFailure || !strings.Contains(errOut, "no answer within 100ms; the reload may still be running") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

// startSupervisorDaemon runs an in-process daemon with the production
// registry, so the supervisor checks over real HTTP: service up answers
// from a local server, service down points at a closed port and fails on
// its first check. Its URL holds a token that output must never show.
func startSupervisorDaemon(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	_ = l.Close()                       // nothing listens there now
	dir, err := os.MkdirTemp("", "sws") // short: the socket path has a 104-byte limit on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "sentinel.yaml")
	files := map[string]string{
		path: "version: 1\ndaemon:\n  socket: " + filepath.Join(dir, "s.sock") + "\n  state_dir: " +
			filepath.Join(dir, "state") + "\n  shutdown_timeout: 5s\nmodules:\n  supervisor: {enabled: true}\n",
		filepath.Join(dir, "supervisor", "web.yaml"): "version: 1\nservices:\n" +
			"  - {name: up, url: \"" + srv.URL + "/health?token=s3cr3t\", check_interval: 1s}\n" +
			"  - {name: down, url: \"http://" + closed + "/\", check_interval: 1s, failure_policy: {consecutive_failures: 1}}\n",
	}
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := daemon.Modules(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, mods, err := daemon.Load(reg, path)
	if err != nil {
		t.Fatal(err)
	}
	d := daemon.New(cfg, mods, daemon.Options{
		Logger: slog.New(slog.DiscardHandler), Version: "9.9.9", Modules: reg.Availability(), Commands: reg.Commands(),
		PeerCredentials: func(*net.UnixConn) (authz.Peer, error) { return authz.Peer{UID: 0}, nil },
	})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return cfg.Daemon.Socket
}

// Phase 3a-4: sentinelctl supervisor list and status, against the real
// HTTP checker.
func TestSupervisorCommands(t *testing.T) {
	socket := startSupervisorDaemon(t)
	deadline := time.Now().Add(15 * time.Second) // a safety net, not a timing assumption
	for {
		// The state changes before the event is published, and the recent
		// events are recorded asynchronously: wait for both (a CI flake on
		// arm64, 2026-10-22).
		_, out, _ := runCmd("supervisor", "list", "-socket", socket)
		_, evs, _ := runCmd("events", "-socket", socket)
		if strings.Contains(out, "healthy") && strings.Contains(out, "failed") && strings.Contains(evs, "service_failed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("services never settled:\n%s", out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	tests := []struct {
		args   []string
		code   int
		stdout []string
		stderr string
	}{
		{[]string{"supervisor", "list", "-socket", socket}, exitOK, []string{"SERVICE  TYPE  STATE", "down     http  failed", "up       http  healthy"}, ""},
		{[]string{"supervisor", "status", "-socket", socket}, exitOK, []string{"checks in flight: ", "of 16", "down (http): failed", "up (http): healthy"}, ""},
		{[]string{"supervisor", "status", "down", "-socket", socket}, exitOK, []string{"down (http): failed", "endpoint", "http://127.0.0.1:",
			"last failure", "connect_failed", "incident", "interval, timeout", "1s, 10s"}, ""},
		{[]string{"supervisor", "status", "-socket", socket, "nosuch"}, exitFailure, nil, `no service or job named "nosuch"`},
		{[]string{"supervisor", "status", "-socket", socket, "BAD NAME"}, exitFailure, nil, "invalid service name"},
		{[]string{"supervisor", "status", "up", "down", "-socket", socket}, exitUsage, nil, `unexpected argument "down"`},
		{[]string{"supervisor", "list", "x", "-socket", socket}, exitUsage, nil, `sentinelctl supervisor list: unexpected argument "x"`},
		{[]string{"supervisor"}, exitUsage, nil, "unknown command"},
		{[]string{"events", "-n", "5", "-socket", socket}, exitOK, []string{"TIME", "SEVERITY", "MODULE", "supervisor", "service_failed", "service down failed"}, ""},
	}
	for i, tt := range tests {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			code, out, errOut := runCmd(tt.args...)
			if code != tt.code || !strings.Contains(errOut, tt.stderr) {
				t.Fatalf("%v: exit %d (want %d)\nstdout: %s\nstderr: %s", tt.args, code, tt.code, out, errOut)
			}
			for _, want := range tt.stdout {
				if !strings.Contains(out, want) {
					t.Errorf("%v: stdout lacks %q:\n%s", tt.args, want, out)
				}
			}
			if strings.Contains(out, "s3cr3t") || strings.Contains(out, "/health") {
				t.Errorf("output shows the URL's path or query:\n%s", out)
			}
		})
	}
	// -json after the name; the result is the protocol's type.
	code, out, errOut := runCmd("supervisor", "status", "up", "-json", "-socket", socket)
	var st api.SupervisorStatusResult
	if code != exitOK || json.Unmarshal([]byte(out), &st) != nil || len(st.Services) != 1 || st.Services[0].State != "healthy" {
		t.Errorf("status -json: exit %d, %+v\n%s%s", code, st, out, errOut)
	}
}

// D-086: the status of a process service shows its phase, pid, uptime,
// starts and last exit, and that process services are not armed.
func TestServiceStatusProcess(t *testing.T) {
	now := time.Now()
	st := api.SupervisorStatusResult{MaxConcurrentChecks: 16, PendingCleanups: 1, Services: []api.ServiceStatus{
		{Name: "worker", Type: "process", State: "healthy", Phase: "running", Pid: 4242, StartedAt: now.Add(-90 * time.Second),
			Starts: 1, LastExit: &api.ExitStatus{Code: -1, Signal: "signal 40", At: now}, OutputLost: true,
			MemoryLimit: 512 << 20, MemoryRSS: 96 << 20, MemorySampledAt: now},
	}}
	var b strings.Builder
	serviceStatus(&b, st)
	for _, want := range []string{"process services and jobs: not started (modules.supervisor.processes is false)",
		"process groups left by a previous run: 1", "worker (process): healthy", "phase\trunning", "pid\t4242, up 1m3",
		"starts\t1, 0 failed", "last exit\tsignal 40 at", "output\tLOST", "memory\t96.0 MiB of 512.0 MiB, sampled at"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "endpoint") || strings.Contains(b.String(), "interval") {
		t.Errorf("http rows for a process:\n%s", b.String())
	}
}

// D-093: the status of a systemd service shows its unit and the unit's
// state, the restarts systemd made, and why a check decided nothing.
func TestServiceStatusSystemd(t *testing.T) {
	st := api.SupervisorStatusResult{MaxConcurrentChecks: 16, ProcessesArmed: true, Services: []api.ServiceStatus{
		{Name: "web", Type: "systemd", State: "healthy", Unit: "nginx.service", ActiveState: "active", SubState: "running",
			UnitRestarts: 2, CheckInterval: "30s", Timeout: "10s", Checks: 4},
		{Name: "db", Type: "systemd", State: "unknown", Unit: "postgresql.service", Phase: "unavailable",
			Undecided: "systemd_unavailable", CheckInterval: "30s", Timeout: "10s"},
		{Name: "cache", Type: "systemd", State: "healthy", Unit: "redis.service", Phase: "unavailable",
			Undecided: "unit_invalid", CheckInterval: "30s", Timeout: "10s"},
	}}
	var b strings.Builder
	serviceStatus(&b, st)
	for _, want := range []string{"web (systemd): healthy", "unit\tnginx.service: active (running)",
		"restarted by systemd\t2 times", "db (systemd): unknown", "undecided\tsystemd_unavailable: systemd or its bus could not be read",
		"interval, timeout\t30s, 10s",
		"undecided\tunit_invalid: systemd answered something sentineld does not know"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "endpoint") {
		t.Errorf("an endpoint row for a systemd service:\n%s", b.String())
	}
}

// D-087: the status of a process service shows its recovery: restarts,
// attempts in the window, and why and until when it waits.
func TestServiceStatusRecovery(t *testing.T) {
	at := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		s    api.ServiceStatus
		want []string
	}{
		{"exhausted", api.ServiceStatus{Phase: "exhausted", Restarts: 5, Attempts: 5, MaxAttempts: 5,
			ExhaustedAt: at, ResumeAt: at.Add(10 * time.Minute)},
			[]string{"5 restarts", "recovery\t5 of 5 attempts in the window", "exhausted\tsince 2026-10-23T12:00:00Z, next attempt after the cooldown, at 2026-10-23T12:10:00Z"}},
		{"blocked", api.ServiceStatus{Phase: "blocked", MaxAttempts: 5, BlockedReason: "audit_unavailable", NextAttemptAt: at},
			[]string{"blocked\taudit_unavailable; next try at 2026-10-23T12:00:00Z"}},
		{"restarting", api.ServiceStatus{Phase: "restarting", Attempts: 1, MaxAttempts: 5, NextAttemptAt: at},
			[]string{"recovery\t1 of 5 attempts", "next attempt\t2026-10-23T12:00:00Z"}},
		// Review 3b-3 R3: the phase decides, whatever else is set.
		{"blocked after a cooldown", api.ServiceStatus{Phase: "blocked", MaxAttempts: 5, BlockedReason: "state_unavailable",
			NextAttemptAt: at, ResumeAt: at.Add(-time.Minute)},
			[]string{"blocked\tstate_unavailable"}},
		// D-088: no next try: the new definition waits for a restart.
		{"blocked by a reload", api.ServiceStatus{Phase: "blocked", MaxAttempts: 5, BlockedReason: "reload_stop_failed"},
			[]string{"blocked\treload_stop_failed: the running instance did not stop for a reload; restart sentineld"}},
		// D-089: the same wait after an operator's stop that failed; the
		// rows that follow are still shown.
		{"blocked by an operator's stop", api.ServiceStatus{Phase: "blocked", MaxAttempts: 5, BlockedReason: "operator_stop_failed",
			IncidentID: "abc"}, []string{"blocked\toperator_stop_failed: the process did not stop when asked", "incident\tabc"}},
		// D-013: a cooldown of 0 waits for a reset.
		{"exhausted until reset", api.ServiceStatus{Phase: "exhausted", Attempts: 5, MaxAttempts: 5, ExhaustedAt: at},
			[]string{"exhausted\tsince 2026-10-23T12:00:00Z, no attempt until sentinelctl supervisor reset worker"}},
		{"held by operators", api.ServiceStatus{Phase: "disabled", MaxAttempts: 5, Disabled: "operator", StoppedBy: "operator"},
			[]string{"disabled\tby operator: not run", "stopped\tby operator: held until sentinelctl supervisor start worker"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.s.Name, tt.s.Type, tt.s.State = "worker", "process", "failed"
			var b strings.Builder
			serviceStatus(&b, api.SupervisorStatusResult{ProcessesArmed: true, StateRecovered: true, Services: []api.ServiceStatus{tt.s}})
			for _, want := range append(tt.want, "state file: was corrupt at start") {
				if !strings.Contains(b.String(), want) {
					t.Errorf("no %q in:\n%s", want, b.String())
				}
			}
			if tt.s.Phase != "exhausted" && strings.Contains(b.String(), "exhausted\t") {
				t.Errorf("an exhaustion shown in phase %s:\n%s", tt.s.Phase, b.String())
			}
		})
	}
}

// D-089: the operator's commands over the socket, their text and JSON
// output, refusals and usage errors.
func TestSupervisorActionCommands(t *testing.T) {
	socket := startSupervisorDaemon(t)
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, out, _ := runCmd("supervisor", "list", "-socket", socket); strings.Contains(out, "healthy") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("services never settled")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tests := []struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{[]string{"supervisor", "disable", "up", "-socket", socket}, exitOK, "up: disabled", ""},
		{[]string{"supervisor", "disable", "up", "-socket", socket}, exitOK, "up: already disabled, nothing to do", ""},
		{[]string{"supervisor", "list", "-socket", socket}, exitOK, "healthy, disabled", ""},
		{[]string{"supervisor", "status", "up", "-socket", socket}, exitOK, "by operator: not checked", ""},
		{[]string{"supervisor", "stop", "up", "-socket", socket}, exitFailure, "", "applies to process services"},
		{[]string{"supervisor", "enable", "-socket", socket, "up"}, exitOK, "up: enabled", ""},
		{[]string{"supervisor", "reset", "nosuch", "-socket", socket}, exitFailure, "", `no service or job named "nosuch"`},
		{[]string{"supervisor", "stop", "-socket", socket}, exitUsage, "", "sentinelctl supervisor stop: name the service"},
		{[]string{"supervisor", "restart", "up", "down", "-socket", socket}, exitUsage, "", `unexpected argument "down"`},
	}
	for i, tt := range tests {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			code, out, errOut := runCmd(tt.args...)
			if code != tt.code || !strings.Contains(out, tt.stdout) || !strings.Contains(errOut, tt.stderr) {
				t.Fatalf("%v: exit %d (want %d)\nstdout: %s\nstderr: %s", tt.args, code, tt.code, out, errOut)
			}
		})
	}
	code, out, _ := runCmd("supervisor", "disable", "down", "-json", "-socket", socket)
	var r api.SupervisorActionResult
	if code != exitOK || json.Unmarshal([]byte(out), &r) != nil || r.Name != "down" || r.Action != "disable" || !r.Done {
		t.Errorf("disable -json: exit %d, %+v\n%s", code, r, out)
	}
}

// D-089: an action still in progress and an unsaved one say so.
func TestActionResultText(t *testing.T) {
	var b strings.Builder
	actionResult(&b, api.SupervisorActionResult{Name: "worker", Action: "stop", Phase: "stopping"})
	actionResult(&b, api.SupervisorActionResult{Name: "worker", Action: "stop", Done: true, Changed: true, NotSaved: true})
	actionResult(&b, api.SupervisorActionResult{Name: "worker", Action: "reset", Done: true, Changed: true})
	for _, want := range []string{"worker: stop in progress (phase stopping); see sentinelctl supervisor status worker",
		"worker: stopped\nwarning: the state file could not be written", "worker: recovery budget renewed"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
}

// Review 3b-5 R3: a start whose launch failed or waits is not reported as
// started.
func TestActionResultFailedLaunch(t *testing.T) {
	for _, phase := range []string{"start_failed", "blocked", "exhausted", "restarting"} {
		var b strings.Builder
		actionResult(&b, api.SupervisorActionResult{Name: "worker", Action: "start", Done: true, Changed: true, Phase: phase})
		if strings.Contains(b.String(), "started") || !strings.Contains(b.String(), phase) {
			t.Errorf("phase %s: %q", phase, b.String())
		}
	}
}

// D-090: the memory row says what is known of the limit: nothing without
// one, the limit before the first sample, and loudly when samples fail.
func TestServiceStatusMemory(t *testing.T) {
	tests := []struct {
		name string
		s    api.ServiceStatus
		want string
	}{
		{"no limit", api.ServiceStatus{Phase: "running"}, ""},
		{"not sampled yet", api.ServiceStatus{Phase: "running", MemoryLimit: 64 << 20}, "memory\tlimit 64.0 MiB"},
		{"unknown", api.ServiceStatus{Phase: "running", MemoryLimit: 64 << 20, MemoryUnknown: true},
			"memory\tUNKNOWN: samples fail; the limit of 64.0 MiB is not checked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.s.Name, tt.s.Type = "worker", "process"
			var b strings.Builder
			serviceStatus(&b, api.SupervisorStatusResult{ProcessesArmed: true, Services: []api.ServiceStatus{tt.s}})
			if got := b.String(); (tt.want == "") == strings.Contains(got, "memory\t") ||
				(tt.want != "" && !strings.Contains(got, tt.want)) {
				t.Errorf("want %q in:\n%s", tt.want, got)
			}
		})
	}
}

// D-119: status says that sentineld is stopping and which jobs it waits
// for, and nothing at any other time.
func TestStatusShutdownWaiting(t *testing.T) {
	for want, waiting := range map[string][]string{
		"\n\nstopping: waits for backup, report to end\n\nMODULE": {"backup", "report"}, "\n\nMODULE": nil,
	} {
		raw, err := json.Marshal(api.Status{Version: "1.0.0", ShutdownWaiting: waiting})
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		if err := render(&b, api.CoreStatus, raw); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), want) || strings.Contains(b.String(), "stopping") != (waiting != nil) {
			t.Errorf("want %q in:\n%s", want, b.String())
		}
	}
}

// Phase 3c-4a: list and status show jobs, alone or beside services.
func TestRenderJobs(t *testing.T) {
	at := time.Date(2026, 11, 3, 2, 30, 0, 0, time.UTC)
	job := api.JobSummary{Name: "backup", Schedule: "30 2 * * *", Timezone: "Europe/Rome", Phase: "scheduled", NextRun: at}
	status := api.JobStatus{Name: "backup", Schedule: "30 2 * * *", Timezone: "Europe/Rome", Timeout: "1h0m0s", Phase: "running",
		ConcurrencyPolicy: "forbid", MissedRuns: "skip",
		NextRun: at, ActiveRuns: []api.JobRun{{RunID: "0123", Scheduled: at, Started: at, Pid: 42, Phase: "running"}},
		Last: &api.JobRunEnded{RunID: "ab", Scheduled: at, Started: at, Ended: at, Result: "failed", Failure: "exit_code", ExitCode: 3},
		Runs: 2, Failed: 1, Skipped: 4, Missed: 1, LastMissedFrom: at, LastMissedTo: at}
	tests := []struct {
		name   string
		cmd    api.Command
		result any
		want   []string
		not    []string
	}{
		{"jobs only", api.SupervisorList, api.SupervisorListResult{Services: []api.ServiceSummary{}, Jobs: []api.JobSummary{job}},
			[]string{"JOB", "SCHEDULE", "backup", "30 2 * * *", "Europe/Rome", "scheduled", "2026-11-03T02:30:00Z"}, []string{"SERVICE", "no services"}},
		{"mixed", api.SupervisorList, api.SupervisorListResult{Services: []api.ServiceSummary{{Name: "web", Type: "http", State: "healthy"}}, Jobs: []api.JobSummary{job}},
			[]string{"SERVICE", "web", "JOB", "backup"}, nil},
		{"none", api.SupervisorList, api.SupervisorListResult{Services: []api.ServiceSummary{}, Jobs: []api.JobSummary{}},
			[]string{"no services or jobs are supervised"}, nil},
		{"status", api.SupervisorStatus, api.SupervisorStatusResult{ProcessesArmed: true, Services: []api.ServiceStatus{}, Jobs: []api.JobStatus{status}},
			[]string{"backup (job): running", "30 2 * * * in Europe/Rome, timeout 1h0m0s", "pid 42", "failed (exit_code), exit code 3",
				"concurrency forbid, missed runs skip", "runs", "2: 0 succeeded, 1 failed", "4 slots", "1 catch-ups"},
			[]string{"overlapping job runs", "pending"}},
		{"status of 3c-4b", api.SupervisorStatus, api.SupervisorStatusResult{MaxConcurrentRuns: 7, ProcessesArmed: true, Services: []api.ServiceStatus{},
			Jobs: []api.JobStatus{{Name: "backup", Phase: "scheduled", ConcurrencyPolicy: "allow", MissedRuns: "run_once", CatchUpPending: true, BlockedReason: "runs_full"}}},
			[]string{"overlapping job runs: at most 7", "concurrency allow, missed runs run_once", "catch-up", "pending", "max_concurrent_runs runs active"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.result)
			if err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			if err := render(&b, tt.cmd, raw); err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.want {
				if !strings.Contains(b.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, b.String())
				}
			}
			for _, n := range tt.not {
				if strings.Contains(b.String(), n) {
					t.Errorf("output has %q:\n%s", n, b.String())
				}
			}
		})
	}
}

// Lines a full journal refused are counted in status (D-100).
func TestRenderOutputDropped(t *testing.T) {
	var b strings.Builder
	serviceStatus(&b, api.SupervisorStatusResult{OutputDropped: 12})
	if !strings.Contains(b.String(), "program output lines dropped: 12") {
		t.Errorf("output:\n%s", b.String())
	}
	b.Reset()
	serviceStatus(&b, api.SupervisorStatusResult{})
	if strings.Contains(b.String(), "dropped") {
		t.Errorf("output:\n%s", b.String())
	}
}

// A log line is whatever a program or a local user wrote: sequences a terminal
// would act on reach it quoted, as text (criterion 12).
func TestRenderLogs(t *testing.T) {
	at := time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)
	tests := []struct {
		name string
		res  api.SupervisorLogsResult
		want []string
		not  []string
	}{
		{"journal lines have their time",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Time: at, Text: "hello world"}}},
			[]string{"2026-11-05T09:30:00Z hello world"}, nil},
		{"a job's lines name their run",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Time: at, Text: "done", RunID: "0123456789abcdef0123456789abcdef"}}},
			[]string{"2026-11-05T09:30:00Z 0123456789abcdef0123456789abcdef done"}, nil},
		{"file lines have none",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Text: "hello world"}}},
			[]string{"hello world\n"}, []string{"0001"}},
		{"a CSI sequence is quoted",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Text: "a\x1b[2Jb"}}},
			[]string{`"a\x1b[2Jb"`}, []string{"\x1b"}},
		{"an OSC sequence is quoted",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Text: "\x1b]0;owned\x07"}}},
			[]string{`"\x1b]0;owned\a"`}, []string{"\x1b", "\a"}},
		{"a carriage return cannot rewrite the line",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Text: "real\rfake"}}},
			[]string{`"real\rfake"`}, []string{"\r"}},
		{"a tab does not reach the table writer",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Text: "a\tb"}}},
			[]string{`"a\tb"`}, nil},
		{"lines may be missing",
			api.SupervisorLogsResult{Lines: []api.LogLine{{Text: "x"}}, Truncated: true},
			[]string{"x\n", "some lines may be missing"}, nil},
		{"nothing to show",
			api.SupervisorLogsResult{Lines: []api.LogLine{}},
			[]string{"no lines"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.res)
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if err := render(&out, api.SupervisorLogs, data); err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output %q lacks %q", out.String(), want)
				}
			}
			for _, not := range tt.not {
				if strings.Contains(out.String(), not) {
					t.Errorf("output %q holds %q", out.String(), not)
				}
			}
		})
	}
}

// The daemon checks the name and the limit, so that it answers proves the
// request carried both, in either order of flag and operand.
func TestLogsCommand(t *testing.T) {
	socket := startSupervisorDaemon(t)
	tests := []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"supervisor", "logs", "up", "-socket", socket}, exitFailure, "an http service has no output"},
		{[]string{"supervisor", "logs", "up", "-n", "0", "-socket", socket}, exitFailure, "limit must be 1 to 1000"},
		{[]string{"supervisor", "logs", "-n", "1001", "up", "-socket", socket}, exitFailure, "limit must be 1 to 1000"},
		{[]string{"supervisor", "logs", "-socket", socket, "-n", "5", "up"}, exitFailure, "an http service has no output"},
		{[]string{"supervisor", "logs", "nosuch", "-socket", socket}, exitFailure, `no service or job named "nosuch"`},
		{[]string{"supervisor", "logs", "-socket", socket}, exitUsage, "name the service"},
		{[]string{"supervisor", "logs", "up", "down", "-socket", socket}, exitUsage, "unexpected argument"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args[2:], " "), func(t *testing.T) {
			code, _, stderr := runCmd(tt.args...)
			if code != tt.code || !strings.Contains(stderr, tt.stderr) {
				t.Errorf("code %d, stderr %q", code, stderr)
			}
		})
	}
}

// The CLI waits for the daemon's own bound on the exchange, and a little
// more, so the daemon's answer arrives before the client gives up.
func TestExchangeTimeout(t *testing.T) {
	if got := exchangeTimeout(api.SupervisorList); got != transport.DefaultTimeout {
		t.Errorf("default: %v", got)
	}
	if got := exchangeTimeout(api.SupervisorLogs); got <= api.SupervisorLogs.Timeout {
		t.Errorf("logs: %v", got)
	}
}
