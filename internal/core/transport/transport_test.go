package transport

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/audit"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/authz"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
)

var (
	root    = authz.Peer{UID: 0}
	visitor = authz.Peer{UID: 1000, GID: 1000}
)

// socketPath returns a socket path in a fresh private directory, short
// enough for the Unix socket limit (t.TempDir paths can be too long on macOS).
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "run", "s.sock")
}

func echo(context.Context, authz.Peer, jsontext.Value) (any, *api.Error) {
	return map[string]string{"ok": "yes"}, nil
}

// recorder is an audit log in memory. With err set, recording fails, for
// every result or only failOn. An outcome takes outcomeDelay to write,
// within its ctx, whose time left on entry is outcomeLeft.
type recorder struct {
	mu           sync.Mutex
	entries      []audit.Entry
	err          error
	failOn       audit.Result
	outcomeDelay time.Duration
	outcomeLeft  time.Duration
	// With outcomeGate set, an outcome closes outcomeEntered and waits for
	// outcomeGate to close (both set before the server runs).
	outcomeEntered chan struct{}
	outcomeGate    chan struct{}
}

func (r *recorder) Record(ctx context.Context, e audit.Entry) (audit.Record, error) {
	if (e.Result == audit.ResultOK || e.Result == audit.ResultFailed) && r.outcomeGate != nil {
		close(r.outcomeEntered)
		select {
		case <-r.outcomeGate:
		case <-ctx.Done():
			return audit.Record{}, ctx.Err()
		}
	}
	if e.Result == audit.ResultOK || e.Result == audit.ResultFailed {
		if deadline, ok := ctx.Deadline(); ok {
			r.mu.Lock()
			r.outcomeLeft = time.Until(deadline)
			r.mu.Unlock()
		}
		select { // outcomeDelay is set before the server runs
		case <-time.After(r.outcomeDelay):
		case <-ctx.Done():
			return audit.Record{}, ctx.Err()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil && (r.failOn == "" || r.failOn == e.Result) {
		return audit.Record{}, r.err
	}
	r.entries = append(r.entries, e)
	return audit.Record{}, nil
}

func (r *recorder) recorded() []audit.Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.entries)
}

func options(path string, peer authz.Peer, bindings ...Binding) Options {
	return Options{
		Path: path, Mode: 0o660, GID: -1,
		Peer:     func(*net.UnixConn) (authz.Peer, error) { return peer, nil },
		Bindings: append([]Binding{{Command: api.CoreStatus, Run: echo}}, bindings...),
		Recorder: &recorder{},
		Logger:   slog.New(slog.DiscardHandler),
	}
}

func listenT(t *testing.T, opts Options) *Server {
	t.Helper()
	s, err := Listen(opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Serve()
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

func call(t *testing.T, path, command string) api.Response {
	t.Helper()
	resp, err := Call(context.Background(), path, api.Request{Version: api.Version, Command: command})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestServeAndCall(t *testing.T) {
	path := socketPath(t)
	listenT(t, options(path, root))
	resp := call(t, path, "core.status")
	if resp.Error != nil || string(resp.Result) != `{"ok":"yes"}` {
		t.Errorf("response %+v", resp)
	}
}

func TestSocketModeGroupAndRemoval(t *testing.T) {
	path := socketPath(t)
	opts := options(path, root)
	opts.Mode, opts.GID = 0o640, os.Getgid()
	s := listenT(t, opts)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeSocket == 0 || info.Mode().Perm() != 0o640 {
		t.Errorf("socket mode %s", info.Mode())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Gid) != os.Getgid() {
		t.Errorf("socket gid %v", info.Sys())
	}
	if dir, err := os.Stat(filepath.Dir(path)); err != nil || dir.Mode().Perm() != parentMode {
		t.Errorf("parent directory: %v %v", dir.Mode(), err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
	if _, err := os.Lstat(path + ".lock"); err != nil {
		t.Errorf("lock file removed: %v", err)
	}
}

// B-071: without a configured group the socket has the daemon's group, not
// the one it inherits from its directory (setgid on Linux, always on BSD).
func TestSocketGroupIsNotInherited(t *testing.T) {
	other := secondGroup(t)
	path := socketPath(t)
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, -1, other); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755|fs.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	opts := options(path, visitor)
	opts.GID = -1
	listenT(t, opts)
	if gid := groupOf(t, path); gid != os.Getegid() {
		t.Errorf("socket group %d, want the daemon's %d (directory %d)", gid, os.Getegid(), other)
	}
}

func TestSocketHasTheConfiguredGroup(t *testing.T) {
	path := socketPath(t)
	opts := options(path, visitor)
	opts.GID = secondGroup(t)
	listenT(t, opts)
	if gid := groupOf(t, path); gid != opts.GID {
		t.Errorf("socket group %d, want the configured %d", gid, opts.GID)
	}
}

// secondGroup returns a group of this user other than its effective one.
func secondGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(groups, func(g int) bool { return g != os.Getegid() })
	if i < 0 {
		t.Skip("needs a user with a second group")
	}
	return groups[i]
}

func groupOf(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Gid)
}

// A crashed daemon's socket is replaced; a live socket, a second daemon and
// anything that is not a socket are refused and left alone.
func TestListenExistingEntries(t *testing.T) {
	t.Run("stale socket", func(t *testing.T) {
		path := socketPath(t)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		l.SetUnlinkOnClose(false)
		_ = l.Close() // the file stays, nobody listens: a crash
		listenT(t, options(path, root))
		if resp := call(t, path, "core.status"); resp.Error != nil {
			t.Errorf("response %+v", resp)
		}
	})
	t.Run("live socket of another process", func(t *testing.T) {
		path := socketPath(t)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		if _, err := Listen(options(path, root)); err == nil || !strings.Contains(err.Error(), "another process") {
			t.Errorf("err = %v", err)
		}
		if conn, err := net.Dial("unix", path); err != nil {
			t.Errorf("the live socket was harmed: %v", err)
		} else {
			_ = conn.Close()
		}
	})
	t.Run("second daemon", func(t *testing.T) {
		path := socketPath(t)
		listenT(t, options(path, root))
		if _, err := Listen(options(path, root)); err == nil || !strings.Contains(err.Error(), "in use by another sentineld") {
			t.Errorf("err = %v", err)
		}
		if resp := call(t, path, "core.status"); resp.Error != nil {
			t.Errorf("first daemon harmed: %+v", resp)
		}
	})
	for name, make := range map[string]func(path string) error{
		"regular file": func(path string) error { return os.WriteFile(path, []byte("keep"), 0o600) },
		"directory":    func(path string) error { return os.Mkdir(path, 0o700) },
		"symlink":      func(path string) error { return os.Symlink("/etc/passwd", path) },
	} {
		t.Run(name, func(t *testing.T) {
			path := socketPath(t)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := make(path); err != nil {
				t.Fatal(err)
			}
			if _, err := Listen(options(path, root)); err == nil || !strings.Contains(err.Error(), "not a socket") {
				t.Errorf("err = %v", err)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Errorf("entry removed: %v", err)
			}
		})
	}
}

// B-033: a lock file others can open lets them hold the flock and keep
// sentineld from starting, so a lock readable by group or others is
// refused, with the fix in the message, and left as it is.
func TestListenRefusesAnExposedLock(t *testing.T) {
	// One case per group and other bit: write and execute alone let
	// another user open the file and hold the flock too.
	for _, mode := range []fs.FileMode{0o640, 0o620, 0o610, 0o604, 0o602, 0o601, 0o644} {
		t.Run(mode.String(), func(t *testing.T) {
			path := socketPath(t)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			lock := path + ".lock"
			if err := os.WriteFile(lock, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(lock, mode); err != nil { // the umask would mask it
				t.Fatal(err)
			}
			_, err := Listen(options(path, root))
			if err == nil || !strings.Contains(err.Error(), "chmod 600") {
				t.Errorf("err = %v", err)
			}
			if info, err := os.Stat(lock); err != nil || info.Mode().Perm() != mode {
				t.Errorf("lock file changed: %v %v", info, err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("socket created: %v", err)
			}
		})
	}
}

// The owner's own bits do not matter: a lock at 0600 or 0700 is accepted.
func TestListenAcceptsAPrivateLock(t *testing.T) {
	for _, mode := range []fs.FileMode{0o600, 0o700} {
		t.Run(mode.String(), func(t *testing.T) {
			path := socketPath(t)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".lock", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path+".lock", mode); err != nil {
				t.Fatal(err)
			}
			listenT(t, options(path, root))
		})
	}
}

func TestListenRefusesAnUnsafeParent(t *testing.T) {
	path := socketPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o777); err != nil { // writable by others, not sticky
		t.Fatal(err)
	}
	if _, err := Listen(options(path, root)); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Errorf("err = %v", err)
	}
}

func TestListenRejectsBadBindings(t *testing.T) {
	path := socketPath(t)
	if _, err := Listen(options(path, root, Binding{Command: api.CoreStatus, Run: echo})); err == nil {
		t.Error("a command bound twice was accepted")
	}
	if _, err := Listen(options(path, root, Binding{Command: api.Command{Name: "status", Tier: api.TierRead}, Run: echo})); err == nil {
		t.Error("an invalid command name was accepted")
	}
	// Design review 2026-10-16 Q10: a missing function is a wiring error,
	// found here rather than as a panic while serving.
	if _, err := Listen(options(path, root, Binding{Command: api.CoreAudit})); err == nil {
		t.Error("a binding without Run was accepted")
	}
	noPeer := options(path, root)
	noPeer.Peer = nil
	if _, err := Listen(noPeer); err == nil {
		t.Error("options without Peer were accepted")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a rejected Listen created the socket: %v", err)
	}
}

// pipeServer returns a server for serve() over net.Pipe, without a socket.
func pipeServer(peer authz.Peer, bindings ...Binding) *Server {
	opts := options("", peer, bindings...)
	opts.Timeout = DefaultTimeout
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{opts: opts, commands: map[string]Binding{}, admit: newAdmission(clock.Real()), denials: newDenialBudget(clock.Real()), ctx: ctx, cancel: cancel}
	s.SetPolicy(opts.Policy)
	for _, b := range opts.Bindings {
		s.commands[b.Command.Name] = b
	}
	return s
}

// roundTrip writes raw to a server goroutine over a pipe and returns the
// response line it gets back, once the server is done with the exchange
// (an outcome is recorded after the response).
func roundTrip(t *testing.T, s *Server, peer authz.Peer, peerErr error, raw string) api.Response {
	t.Helper()
	client, server := net.Pipe()
	served := make(chan struct{})
	defer func() { <-served }()
	defer client.Close()
	go func() { defer close(served); s.serve(server, peer, peerErr) }()
	go func() { _, _ = io.WriteString(client, raw) }()
	resp, err := api.ReadResponse(client)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp
}

func TestServeAnswers(t *testing.T) {
	var ran atomic.Int32
	operate := Binding{Command: api.Command{Name: "core.reload", Tier: api.TierOperate}, Run: func(context.Context, authz.Peer, jsontext.Value) (any, *api.Error) {
		ran.Add(1)
		return nil, nil
	}}
	failing := Binding{Command: api.Command{Name: "core.events", Tier: api.TierRead}, Run: func(context.Context, authz.Peer, jsontext.Value) (any, *api.Error) {
		return nil, &api.Error{Code: api.CodeUnsupported, Message: "later"}
	}}
	huge := Binding{Command: api.Command{Name: "core.huge", Tier: api.TierRead}, Run: func(context.Context, authz.Peer, jsontext.Value) (any, *api.Error) {
		return strings.Repeat("x", api.MaxResponseBytes), nil
	}}
	tests := []struct {
		name    string
		peer    authz.Peer
		peerErr error
		raw     string
		code    api.Code
	}{
		{"ok", visitor, nil, `{"version":1,"command":"core.status"}` + "\n", ""},
		{"malformed", visitor, nil, "{nope\n", api.CodeBadRequest},
		{"other version", visitor, nil, `{"version":7,"command":"core.status"}` + "\n", api.CodeUnsupportedVersion},
		{"unknown command", visitor, nil, `{"version":1,"command":"core.nope"}` + "\n", api.CodeUnknownCommand},
		{"denied", visitor, nil, `{"version":1,"command":"core.reload"}` + "\n", api.CodePermissionDenied},
		{"no credentials", root, errors.New("peer credentials are supported on Linux only"), `{"version":1,"command":"core.status"}` + "\n", api.CodeUnavailable},
		{"command error", visitor, nil, `{"version":1,"command":"core.events"}` + "\n", api.CodeUnsupported},
		{"result too large", visitor, nil, `{"version":1,"command":"core.huge"}` + "\n", api.CodeInternal},
		{"forged tier is not a member", root, nil, `{"version":1,"command":"core.status","tier":"admin"}` + "\n", api.CodeBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := roundTrip(t, pipeServer(tt.peer, operate, failing, huge), tt.peer, tt.peerErr, tt.raw)
			var got api.Code
			if resp.Error != nil {
				got = resp.Error.Code
			}
			if got != tt.code {
				t.Errorf("code %q, want %q (%+v)", got, tt.code, resp.Error)
			}
		})
	}
	if ran.Load() != 0 {
		t.Error("a denied command ran")
	}
}

// A client that never sends its request is cut off at the deadline.
func TestServeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := pipeServer(visitor)
		client, server := net.Pipe()
		defer client.Close()
		done := make(chan struct{})
		go func() { s.serve(server, visitor, nil); close(done) }()
		begin := time.Now()
		<-done
		if elapsed := time.Since(begin); elapsed != DefaultTimeout {
			t.Errorf("served %s, deadline %s", elapsed, DefaultTimeout)
		}
	})
}

// Past MaxConns, a connection is closed at once; Close cancels running
// commands and returns once they end.
func TestBusyServerAndClose(t *testing.T) {
	path := socketPath(t)
	entered := make(chan struct{})
	blocking := Binding{Command: api.Command{Name: "core.block", Tier: api.TierRead}, Run: func(ctx context.Context, _ authz.Peer, _ jsontext.Value) (any, *api.Error) {
		close(entered)
		<-ctx.Done()
		return nil, &api.Error{Code: api.CodeUnavailable, Message: "daemon stopping"}
	}}
	opts := options(path, root, blocking)
	opts.MaxConns = 1
	s, err := Listen(opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Serve()
	first := make(chan api.Response, 1)
	go func() {
		resp, _ := Call(context.Background(), path, api.Request{Version: api.Version, Command: "core.block"})
		first <- resp
	}()
	<-entered
	if _, err := Call(context.Background(), path, api.Request{Version: api.Version, Command: "core.status"}); err == nil {
		t.Error("a connection past MaxConns was served")
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if resp := <-first; resp.Error == nil || resp.Error.Code != api.CodeUnavailable {
		t.Errorf("running command not cancelled cleanly: %+v", resp)
	}
}

func TestCallErrors(t *testing.T) {
	path := socketPath(t)
	_, err := Call(context.Background(), path, api.Request{Version: api.Version, Command: "core.status"})
	if !errors.Is(err, syscall.ENOENT) {
		t.Errorf("no daemon: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Call(ctx, path, api.Request{Version: api.Version, Command: "core.status"}); err == nil {
		t.Error("cancelled call succeeded")
	}
}

// A command that ignores cancellation does not hold Close past its
// deadline: its connection is cut and Close says so.
func TestCloseCutsConnectionsAtTheDeadline(t *testing.T) {
	path := socketPath(t)
	entered, release := make(chan struct{}), make(chan struct{})
	stuck := Binding{Command: api.Command{Name: "core.stuck", Tier: api.TierRead}, Run: func(context.Context, authz.Peer, jsontext.Value) (any, *api.Error) {
		close(entered)
		<-release
		return nil, nil
	}}
	s, err := Listen(options(path, root, stuck))
	if err != nil {
		t.Fatal(err)
	}
	s.Serve()
	answered := make(chan error, 1)
	go func() {
		_, err := Call(context.Background(), path, api.Request{Version: api.Version, Command: "core.stuck"})
		answered <- err
	}()
	<-entered
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Close(expired); err == nil || !strings.Contains(err.Error(), "cut") {
		t.Errorf("Close = %v", err)
	}
	if err := <-answered; err == nil {
		t.Error("the client of a cut connection got an answer")
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
	close(release)
}

// Review 2c-2 R1: the exchange deadline cancels the running command, not
// only the connection.
func TestExchangeDeadlineCancelsHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan struct{})
		wait := Binding{Command: api.Command{Name: "core.wait", Tier: api.TierRead}, Run: func(ctx context.Context, _ authz.Peer, _ jsontext.Value) (any, *api.Error) {
			<-ctx.Done()
			close(cancelled)
			return nil, nil
		}}
		s := pipeServer(visitor, wait)
		client, server := net.Pipe()
		defer client.Close()
		done := make(chan struct{})
		go func() { s.serve(server, visitor, nil); close(done) }()
		defer func() { s.cancel(); <-done }()
		if _, err := io.WriteString(client, `{"version":1,"command":"core.wait"}`+"\n"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(DefaultTimeout + time.Second)
		select {
		case <-cancelled:
		default:
			t.Error("the exchange deadline did not cancel the command")
		}
	})
}

// Review 2c-2 (second) R3: under sentineld's umask 027 the socket
// directory sentineld creates still gets 0755, so members of socket_group
// can reach the socket.
func TestSocketDirectoryWithDaemonUmask(t *testing.T) {
	if os.Getenv("SENTINEL_TEST_UMASK_CHILD") == "1" {
		syscall.Umask(0o027)
		TestSocketModeGroupAndRemoval(t)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSocketDirectoryWithDaemonUmask$")
	cmd.Env = append(os.Environ(), "SENTINEL_TEST_UMASK_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("socket directory under the daemon's umask: %v\n%s", err, out)
	}
}

// Every request for an operate or admin command is audited, accepted or
// denied, before it runs; when the intent cannot be recorded the command
// does not run (fail closed, ADR-0011, ADR-0012). Read commands are not
// audited.
func TestPrivilegedRequestsAreAudited(t *testing.T) {
	operator := authz.Peer{UID: 1000, GID: 1000, PID: 4242}
	tests := []struct {
		name    string
		peer    authz.Peer
		command string
		fails   bool // the command answers an error
		recErr  error
		failOn  audit.Result
		code    api.Code
		ran     int32
		results []audit.Result
	}{
		{"allowed", root, "core.reload", false, nil, "", "", 1, []audit.Result{audit.ResultIntent, audit.ResultOK}},
		{"command fails", root, "core.reload", true, nil, "", api.CodeInternal, 1, []audit.Result{audit.ResultIntent, audit.ResultFailed}},
		{"denied", operator, "core.reload", false, nil, "", api.CodePermissionDenied, 0, []audit.Result{audit.ResultDenied}},
		{"denied, audit failing", operator, "core.reload", false, errors.New("disk full"), "", api.CodePermissionDenied, 0, nil},
		{"intent not written", root, "core.reload", false, errors.New("disk full"), "", api.CodeUnavailable, 0, nil},
		{"chain broken", root, "core.reload", false, audit.ErrBroken, "", api.CodeUnavailable, 0, nil},
		{"result not written", root, "core.reload", false, errors.New("disk full"), audit.ResultOK, "", 1, []audit.Result{audit.ResultIntent}},
		{"read command", operator, "core.status", false, nil, "", "", 0, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ran atomic.Int32
			op := Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: func(context.Context, authz.Peer, jsontext.Value) (any, *api.Error) {
				ran.Add(1)
				if tt.fails {
					return nil, &api.Error{Code: api.CodeInternal, Message: "failed"}
				}
				return "done", nil
			}}
			s := pipeServer(tt.peer, op)
			rec := s.opts.Recorder.(*recorder)
			rec.err, rec.failOn = tt.recErr, tt.failOn
			resp := roundTrip(t, s, tt.peer, nil, `{"version":1,"command":"`+tt.command+`"}`+"\n")
			var code api.Code
			if resp.Error != nil {
				code = resp.Error.Code
			}
			if code != tt.code || ran.Load() != tt.ran {
				t.Fatalf("code %q ran %d, want %q ran %d (%+v)", code, ran.Load(), tt.code, tt.ran, resp.Error)
			}
			if tt.name == "chain broken" && !strings.Contains(resp.Error.Message, "broken") {
				t.Errorf("message %q does not say why", resp.Error.Message)
			}
			entries := rec.recorded()
			var results []audit.Result
			for _, e := range entries {
				results = append(results, e.Result)
				if e.Action != "core.reload" || e.Actor.Kind != audit.ActorSocket || *e.Actor.UID != tt.peer.UID ||
					*e.Actor.GID != tt.peer.GID || e.Actor.PID != tt.peer.PID {
					t.Errorf("record %+v does not name the request and its peer", e)
				}
			}
			if !slices.Equal(results, tt.results) {
				t.Errorf("records %v, want %v", results, tt.results)
			}
			if len(entries) == 2 && (entries[0].CorrelationID == "" || entries[0].CorrelationID != entries[1].CorrelationID) {
				t.Errorf("intent and result not correlated: %q %q", entries[0].CorrelationID, entries[1].CorrelationID)
			}
			if tt.name == "denied" && entries[0].Detail["tier"] != "read" {
				t.Errorf("denial detail %v", entries[0].Detail)
			}
		})
	}
}

// Audit 1.0 F-edebd61126: a denial is recorded within a deadline of its
// own. The client chooses when its request ends, so with the exchange's
// deadline it could leave no time for the record.
func TestDenialHasItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		op := Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo}
		s := pipeServer(visitor, op)
		var left time.Duration
		s.opts.Recorder = recorderFunc(func(ctx context.Context, _ audit.Entry) (audit.Record, error) {
			deadline, _ := ctx.Deadline()
			left = time.Until(deadline)
			return audit.Record{}, ctx.Err()
		})
		client, server := net.Pipe()
		defer client.Close()
		served := make(chan struct{})
		go func() { defer close(served); s.serve(server, visitor, nil) }()
		time.Sleep(DefaultTimeout - time.Millisecond)
		go func() { _, _ = io.WriteString(client, `{"version":1,"command":"core.reload"}`+"\n") }()
		if resp, err := api.ReadResponse(client); err != nil || resp.Error == nil || resp.Error.Code != api.CodePermissionDenied {
			t.Fatalf("response %+v, %v", resp, err)
		}
		<-served
		if left != DefaultTimeout {
			t.Errorf("the denial had %s to be recorded, want its own %s", left, DefaultTimeout)
		}
	})
}

type recorderFunc func(context.Context, audit.Entry) (audit.Record, error)

func (f recorderFunc) Record(ctx context.Context, e audit.Entry) (audit.Record, error) {
	return f(ctx, e)
}

// Audit 1.0 F-622b84ef70, F-7dc1f4283b: denials share one budget of audit
// records whatever uid they come from, so they cannot push the records of
// actions out of the log; those past it are counted in the next one
// recorded, and actions are always recorded.
func TestDenialsHaveABudget(t *testing.T) {
	c := clock.NewFake(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC))
	op := Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo}
	s := pipeServer(visitor, op)
	s.denials = newDenialBudget(c)
	rec := s.opts.Recorder.(*recorder)
	const request = `{"version":1,"command":"core.reload"}` + "\n"
	for i := range denialBurst + 25 {
		peer := authz.Peer{UID: 100000 + uint32(i), GID: 1000}
		if resp := roundTrip(t, s, peer, nil, request); resp.Error == nil || resp.Error.Code != api.CodePermissionDenied {
			t.Fatalf("request %d: %+v", i, resp)
		}
	}
	if n := len(rec.recorded()); n != denialBurst {
		t.Fatalf("%d denials recorded, want %d", n, denialBurst)
	}
	if resp := roundTrip(t, s, root, nil, request); resp.Error != nil {
		t.Fatalf("root: %+v", resp.Error)
	}
	if n := len(rec.recorded()); n != denialBurst+2 {
		t.Errorf("an action was not recorded beside the denials: %d records", n)
	}
	c.Advance(denialEvery)
	roundTrip(t, s, visitor, nil, request)
	entries := rec.recorded()
	if last := entries[len(entries)-1]; last.Result != audit.ResultDenied || last.Detail["not_recorded"] != "25" {
		t.Errorf("last record %+v does not count the 25 denials left out", last)
	}
}

// The refill of the denials' budget: one a minute, never more than the burst.
func TestDenialBudgetRefill(t *testing.T) {
	c := clock.NewFake(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC))
	b := newDenialBudget(c)
	taken := func(n int) (ok int) {
		for range n {
			if _, got := b.take(); got {
				ok++
			}
		}
		return ok
	}
	if got := taken(2 * denialBurst); got != denialBurst {
		t.Fatalf("%d at once, want %d", got, denialBurst)
	}
	for i := range 4 {
		c.Advance(15 * time.Second)
		if got, want := taken(1), i/3; got != want {
			t.Errorf("after %d s: %d, want %d", 15*(i+1), got, want)
		}
	}
	c.Advance(24 * time.Hour)
	if got := taken(2 * denialBurst); got != denialBurst {
		t.Errorf("%d after a day idle, want %d", got, denialBurst)
	}
}

// A denial whose record fails is counted, with those it reported, by the
// next one recorded.
func TestDenialCountSurvivesAFailedRecord(t *testing.T) {
	c := clock.NewFake(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC))
	s := pipeServer(visitor, Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo})
	s.denials = newDenialBudget(c)
	rec, fail := s.opts.Recorder.(*recorder), false
	s.opts.Recorder = recorderFunc(func(ctx context.Context, e audit.Entry) (audit.Record, error) {
		if fail {
			return audit.Record{}, context.DeadlineExceeded
		}
		return rec.Record(ctx, e)
	})
	deny := func() { roundTrip(t, s, visitor, nil, `{"version":1,"command":"core.reload"}`+"\n") }
	for range denialBurst + 5 {
		deny()
	}
	for _, want := range []string{"6", ""} { // the 5 and the failed one, once
		c.Advance(denialEvery)
		if want != "" {
			fail = true
			deny()
			fail = false
			c.Advance(denialEvery)
		}
		deny()
		entries := rec.recorded()
		if got := entries[len(entries)-1].Detail["not_recorded"]; got != want {
			t.Errorf("not_recorded = %q, want %q", got, want)
		}
	}
}

// A denial waiting for a busy audit log does not hold back a shutdown.
func TestDenialEndsWithTheServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := pipeServer(visitor, Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo})
		waiting := make(chan struct{})
		s.opts.Recorder = recorderFunc(func(ctx context.Context, _ audit.Entry) (audit.Record, error) {
			close(waiting)
			<-ctx.Done()
			return audit.Record{}, ctx.Err()
		})
		client, server := net.Pipe()
		defer client.Close()
		served := make(chan struct{})
		go func() { defer close(served); s.serve(server, visitor, nil) }()
		go func() { _, _ = io.WriteString(client, `{"version":1,"command":"core.reload"}`+"\n") }()
		go func() { _, _ = io.Copy(io.Discard, client) }()
		<-waiting
		start := time.Now()
		s.cancel() // as Shutdown does
		<-served
		if d := time.Since(start); d != 0 {
			t.Errorf("the denial went on for %s after the shutdown", d)
		}
	})
}

// B-044: a command that ends near its exchange's deadline still gets its
// answer when the outcome record takes longer than what is left: the
// answer is written first, and the outcome still gets its own deadline.
func TestAnswerBeforeASlowOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		op := Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin},
			Run: func(context.Context, authz.Peer, jsontext.Value) (any, *api.Error) {
				time.Sleep(DefaultTimeout - 100*time.Millisecond)
				return "done", nil
			}}
		s := pipeServer(root, op)
		rec := s.opts.Recorder.(*recorder)
		rec.outcomeDelay = 2 * time.Second
		resp := roundTrip(t, s, root, nil, `{"version":1,"command":"core.reload"}`+"\n")
		if resp.Error != nil || string(resp.Result) != `"done"` {
			t.Fatalf("response %+v", resp)
		}
		synctest.Wait()
		var results []audit.Result
		for _, e := range rec.recorded() {
			results = append(results, e.Result)
		}
		if !slices.Equal(results, []audit.Result{audit.ResultIntent, audit.ResultOK}) {
			t.Errorf("records %v", results)
		}
		rec.mu.Lock()
		left := rec.outcomeLeft
		rec.mu.Unlock()
		if left != DefaultTimeout { // never what is left of the exchange (Q4)
			t.Errorf("the outcome had %s, want its own %s", left, DefaultTimeout)
		}
	})
}

// Re-review 3e-3 R1: the outcome does not wait for the client to read the
// answer: a slow reader would otherwise hold it past the socket's share of
// a shutdown, and the audit log could close before it is written.
func TestOutcomeDoesNotWaitForTheReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		op := Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo}
		s := pipeServer(root, op)
		rec := s.opts.Recorder.(*recorder)
		client, server := net.Pipe()
		served := make(chan struct{})
		go func() { defer close(served); s.serve(server, root, nil) }()
		go func() { _, _ = io.WriteString(client, `{"version":1,"command":"core.reload"}`+"\n") }()
		synctest.Wait() // the answer waits for a reader that does not read
		var results []audit.Result
		for _, e := range rec.recorded() {
			results = append(results, e.Result)
		}
		if !slices.Equal(results, []audit.Result{audit.ResultIntent, audit.ResultOK}) {
			t.Errorf("records %v while the answer is not read", results)
		}
		if _, err := api.ReadResponse(client); err != nil {
			t.Fatal(err)
		}
		_ = client.Close()
		<-served
	})
}

func TestListenRefusesPrivilegedCommandsWithoutAudit(t *testing.T) {
	opts := options(socketPath(t), root, Binding{Command: api.Command{Name: "core.reload", Tier: api.TierOperate}, Run: echo})
	opts.Recorder = nil
	if s, err := Listen(opts); err == nil {
		_ = s.Close(context.Background())
		t.Fatal("an operate command was bound without an audit recorder")
	}
}

func TestAdmission(t *testing.T) {
	c := clock.NewFake(time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC))
	a := newAdmission(c)
	for i := range admitBurst {
		if ok, _ := a.allow(1000); !ok {
			t.Fatalf("connection %d of the burst refused", i)
		}
	}
	if ok, first := a.allow(1000); ok || !first {
		t.Errorf("past the burst: ok %v first %v", ok, first)
	}
	if ok, first := a.allow(1000); ok || first {
		t.Errorf("second refusal: ok %v first %v (logged once)", ok, first)
	}
	if ok, _ := a.allow(1001); !ok {
		t.Error("another user was limited")
	}
	for range 100 {
		if ok, _ := a.allow(0); !ok {
			t.Fatal("root was limited")
		}
	}
	c.Advance(time.Second)
	if ok, _ := a.allow(1000); !ok {
		t.Error("no connection after a second")
	}
	// The table is bounded: idle users are forgotten, busy ones kept.
	for uid := range uint32(maxTrackedUsers) {
		a.allow(uid + 2000)
	}
	if ok, _ := a.allow(99999); ok {
		t.Error("a new user was tracked past the bound while every user was busy")
	}
	c.Advance(time.Minute)
	if ok, _ := a.allow(99999); !ok || len(a.users) > maxTrackedUsers {
		t.Errorf("idle users not pruned: ok %v, %d tracked", ok, len(a.users))
	}
}

// A user looping connections is refused before any request is read, and
// the last connection slot stays free for root.
func TestFloodingUserIsRefusedAndRootServed(t *testing.T) {
	path := socketPath(t)
	var mu sync.Mutex
	peer := visitor
	opts := options(path, visitor)
	opts.Peer = func(*net.UnixConn) (authz.Peer, error) { mu.Lock(); defer mu.Unlock(); return peer, nil }
	opts.Clock = clock.NewFake(time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)) // no refill
	listenT(t, opts)
	refused := 0
	for range admitBurst + 5 {
		if _, err := Call(context.Background(), path, api.Request{Version: api.Version, Command: "core.status"}); err != nil {
			refused++
		}
	}
	if refused != 5 {
		t.Errorf("%d connections refused, want 5", refused)
	}
	mu.Lock()
	peer = root
	mu.Unlock()
	if resp := call(t, path, "core.status"); resp.Error != nil {
		t.Errorf("root refused: %+v", resp.Error)
	}

	s := pipeServer(visitor)
	s.slots = make(chan struct{}, 2)
	s.opts.MaxConns = 2
	if !s.takeSlot(false) || s.takeSlot(false) || !s.takeSlot(true) {
		t.Error("the last slot is not kept for root")
	}
}

// Review 2c-3a R7: Shutdown stops serving but keeps the lock, so a second
// daemon cannot start while the first one is still stopping; Release lets
// it.
func TestShutdownKeepsTheLockUntilRelease(t *testing.T) {
	path := socketPath(t)
	s, err := Listen(options(path, root))
	if err != nil {
		t.Fatal(err)
	}
	s.Serve()
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket file left after Shutdown: %v", err)
	}
	if s2, err := Listen(options(path, root)); err == nil {
		_ = s2.Close(context.Background())
		t.Fatal("a second server listened while the first still held the lock")
	}
	s.Release()
	s.Release() // twice is harmless
	s2, err := Listen(options(path, root))
	if err != nil {
		t.Fatalf("after Release: %v", err)
	}
	_ = s2.Close(context.Background())
}

// A command with its own time limit (a reload) keeps the connection and
// its context until that limit, but only once the request is authorized.
func TestCommandTimeoutExtendsTheExchange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		long := 3 * DefaultTimeout
		var deadline time.Time
		slow := Binding{Command: api.Command{Name: "core.slow", Tier: api.TierRead}, Timeout: long,
			Run: func(ctx context.Context, _ authz.Peer, _ jsontext.Value) (any, *api.Error) {
				deadline, _ = ctx.Deadline()
				time.Sleep(2 * DefaultTimeout) // past the default limit
				return "done", nil
			}}
		begin := time.Now()
		resp := roundTrip(t, pipeServer(visitor, slow), visitor, nil, `{"version":1,"command":"core.slow"}`+"\n")
		if resp.Error != nil || string(resp.Result) != `"done"` {
			t.Fatalf("response %+v", resp)
		}
		if got := deadline.Sub(begin); got != long {
			t.Errorf("command deadline %s after the start, want %s", got, long)
		}
	})
}

// SetPolicy applies to the requests read after it: a reload that changes
// daemon.access needs no restart of the socket.
func TestSetPolicy(t *testing.T) {
	operator := authz.Peer{UID: 1000, GID: 1000, Groups: []uint32{100}}
	op := Binding{Command: api.Command{Name: "core.reload", Tier: api.TierOperate}, Run: echo}
	s := pipeServer(operator, op)
	ask := func() api.Code {
		resp := roundTrip(t, s, operator, nil, `{"version":1,"command":"core.reload"}`+"\n")
		if resp.Error != nil {
			return resp.Error.Code
		}
		return ""
	}
	if code := ask(); code != api.CodePermissionDenied {
		t.Fatalf("before: %q", code)
	}
	s.SetPolicy(authz.Policy{OperatorGIDs: []uint32{100}})
	if code := ask(); code != "" {
		t.Errorf("after SetPolicy: %q", code)
	}
}

// Design review 2026-10-16 Q11: Shutdown reports a socket file it could
// not even look at, instead of treating it as removed.
func TestShutdownReportsUninspectableSocket(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	path := socketPath(t)
	s := listenT(t, options(path, root))
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o600); err != nil { // no search permission: Lstat fails
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, parentMode) })
	err := s.Shutdown(context.Background())
	s.Release()
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Shutdown = %v", err)
	}
}

func TestAuditTargetAndCorrelation(t *testing.T) {
	operator := authz.Peer{UID: 1000, GID: 1000}
	targeted := api.Command{Name: "supervisor.stop", Tier: api.TierOperate, TargetsName: true}
	tests := []struct {
		name   string
		cmd    api.Command
		peer   authz.Peer
		args   string // the request's args member; "" for none
		target string
	}{
		{"valid name", targeted, root, `{"name":"web"}`, "web"},
		{"denied keeps the target", targeted, operator, `{"name":"web"}`, "web"},
		{"invalid name", targeted, root, `{"name":"../etc/passwd"}`, "-"},
		{"name not a string", targeted, root, `{"name":42}`, "-"},
		{"no name", targeted, root, `{}`, "-"},
		{"no args", targeted, root, "", "-"},
		{"command without a target", api.Command{Name: "core.reload", Tier: api.TierOperate}, root, `{"name":"web"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seen atomic.Pointer[string]
			b := Binding{Command: tt.cmd, Run: func(ctx context.Context, _ authz.Peer, _ jsontext.Value) (any, *api.Error) {
				id := audit.CorrelationFrom(ctx)
				seen.Store(&id)
				return "done", nil
			}}
			s := pipeServer(tt.peer, b)
			rec := s.opts.Recorder.(*recorder)
			line := `{"version":1,"command":"` + tt.cmd.Name + `"`
			if tt.args != "" {
				line += `,"args":` + tt.args
			}
			roundTrip(t, s, tt.peer, nil, line+"}\n")
			entries := rec.recorded()
			if len(entries) == 0 {
				t.Fatal("nothing recorded")
			}
			for _, e := range entries {
				if e.Target != tt.target {
					t.Errorf("%s record target %q, want %q", e.Result, e.Target, tt.target)
				}
			}
			if tt.peer.UID == operator.UID {
				if seen.Load() != nil {
					t.Error("a denied command ran")
				}
				return
			}
			if got := seen.Load(); got == nil || *got == "" || *got != entries[0].CorrelationID {
				t.Errorf("the command's context does not carry the request's correlation id %q", entries[0].CorrelationID)
			}
		})
	}
}

func FuzzTargetOf(f *testing.F) {
	for _, seed := range []string{``, `{}`, `{"name":"web"}`, `{"name":"A"}`, `{"name":42}`, `[1]`, `{"name":"x","name":"y"}`,
		`{"name":"` + strings.Repeat("a", 64) + `"}`} {
		f.Add([]byte(seed))
	}
	cmd := api.Command{Name: "supervisor.stop", Tier: api.TierOperate, TargetsName: true}
	f.Fuzz(func(t *testing.T, args []byte) {
		got := targetOf(cmd, jsontext.Value(args))
		if got != "-" && !api.ValidName(got) {
			t.Fatalf("target %q from %q is neither a valid name nor -", got, args)
		}
		if targetOf(api.Command{Name: "core.reload", Tier: api.TierOperate}, jsontext.Value(args)) != "" {
			t.Fatal("a command without a target got one")
		}
	})
}

// B-063: Shutdown does not report a connection as cut once its client has
// the answer, even though its outcome is still being recorded; Wait, after
// Shutdown, waits for that outcome until its context ends.
func TestWaitForTheOutcomesAfterShutdown(t *testing.T) {
	path := socketPath(t)
	opts := options(path, root, Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo})
	rec := opts.Recorder.(*recorder)
	rec.outcomeEntered, rec.outcomeGate = make(chan struct{}), make(chan struct{})
	s, err := Listen(opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Serve()
	defer s.Release()
	bg := context.Background()
	if err := s.Wait(bg); err == nil {
		t.Error("Wait before Shutdown returned nil")
	}
	if resp := call(t, path, "core.reload"); resp.Error != nil {
		t.Fatalf("core.reload: %+v", resp.Error)
	}
	<-rec.outcomeEntered
	for !allAnswered(s) { // the outcome runs beside the reply: wait for the reply too
		time.Sleep(time.Millisecond)
	}
	short, cancel := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(short); err != nil {
		t.Errorf("Shutdown = %v; the only connection left had its answer", err)
	}
	held, cancelHeld := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancelHeld()
	if err := s.Wait(held); err == nil {
		t.Error("Wait returned while an outcome was still being recorded")
	}
	close(rec.outcomeGate)
	for i := range 2 { // a second Wait returns at once
		if err := s.Wait(bg); err != nil {
			t.Fatalf("Wait %d after the outcome: %v", i+1, err)
		}
	}
	ended, cancelEnded := context.WithCancel(bg)
	cancelEnded()
	if err := s.Wait(ended); err != nil {
		t.Errorf("Wait with an ended context once everything finished = %v", err)
	}
	var results []audit.Result
	for _, e := range rec.recorded() {
		results = append(results, e.Result)
	}
	if !slices.Equal(results, []audit.Result{audit.ResultIntent, audit.ResultOK}) {
		t.Errorf("records %v", results)
	}
}

// allAnswered reports whether every connection s tracks has had its answer.
func allAnswered(s *Server) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, answered := range s.conns {
		if !answered {
			return false
		}
	}
	return true
}

// A stop interrupted at once (an ended ctx) must not report outcomes as
// unconfirmed when nothing was being served: the daemon would keep its
// locks for nothing (test-linux, 3e-6a). Repeated because the failure
// depended on the goroutine scheduler.
func TestWaitWithNothingPendingAndAnEndedContext(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for i := range 50 {
		s := listenT(t, options(socketPath(t), root))
		_ = s.Shutdown(ended) // nothing to cut; the error, if any, is the socket file's
		if err := s.Wait(ended); err != nil {
			t.Fatalf("round %d: Wait = %v with nothing pending", i+1, err)
		}
		s.Release()
	}
}

// Audit 3e-6 (a-agy A3): an accept that fails for a moment (the process
// is out of descriptors) does not end the accept loop; it retries after a
// pause that grows, and serves again once the kernel accepts.
func TestAcceptSurvivesATransientError(t *testing.T) {
	path := socketPath(t)
	opts := options(path, root)
	c := clock.NewFake(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	opts.Clock = c
	s, err := Listen(opts)
	if err != nil {
		t.Fatal(err)
	}
	const fails = 3
	n := 0 // read by the accept loop only
	accept := s.acceptConn
	s.acceptConn = func() (*net.UnixConn, error) {
		if n++; n <= fails {
			return nil, syscall.EMFILE
		}
		return accept()
	}
	s.Serve()
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	go func() { // one pause per failure; never returns if the loop has ended
		for range fails {
			c.BlockUntilTimers(1)
			c.Advance(time.Second)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := Call(ctx, path, api.Request{Version: api.Version, Command: api.CoreStatus.Name})
	if err != nil || resp.Error != nil {
		t.Fatalf("core.status after %d failed accepts: %v %+v", fails, err, resp.Error)
	}
}

// The pause after a failed accept ends when the server shuts down: the
// accept loop returns at once, without waiting for its timer.
func TestShutdownEndsTheAcceptRetry(t *testing.T) {
	opts := options(socketPath(t), root)
	c := clock.NewFake(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	opts.Clock = c
	s, err := Listen(opts)
	if err != nil {
		t.Fatal(err)
	}
	paused := make(chan struct{})
	var once sync.Once
	s.acceptConn = func() (*net.UnixConn, error) {
		once.Do(func() { close(paused) })
		return nil, syscall.EMFILE
	}
	s.Serve()
	defer s.Release()
	select {
	case <-paused:
	case <-time.After(2 * time.Second):
		t.Fatal("the accept loop did not run")
	}
	ended := make(chan error, 1)
	go func() { // the clock never moves: only the shutdown can end the pause
		err := s.Shutdown(context.Background())
		s.wg.Wait()
		ended <- err
	}()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the accept loop still waits for its retry after Shutdown")
	}
}

// The pause after a failed accept starts at 5 ms and doubles up to 1 s; a
// successful accept sets it back to 0, so the next failure starts again.
func TestNextPause(t *testing.T) {
	prev := time.Duration(0)
	var got []time.Duration
	for range 10 {
		prev = nextPause(prev)
		got = append(got, prev)
	}
	ms := time.Millisecond
	want := []time.Duration{5 * ms, 10 * ms, 20 * ms, 40 * ms, 80 * ms, 160 * ms, 320 * ms, 640 * ms, time.Second, time.Second}
	if !slices.Equal(got, want) {
		t.Errorf("pauses %v, want %v", got, want)
	}
}

// doneReleases is a context whose Done, the first time it is called,
// releases the outcome and returns only once the server has finished, so
// that both of Wait's cases are ready together.
type doneReleases struct {
	context.Context
	once    sync.Once
	release func()
	ended   chan struct{}
}

func (c *doneReleases) Done() <-chan struct{} {
	c.once.Do(c.release)
	return c.ended
}

func (c *doneReleases) Err() error { return context.Canceled }

// Review 3e-6a (code-review R4): an outcome that finishes while the
// deadline ends too counts as finished; Wait's select must not pick the
// deadline at random.
func TestWaitPrefersFinishedOverAnEndedContext(t *testing.T) {
	for i := range 30 {
		path := socketPath(t)
		opts := options(path, root, Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo})
		rec := opts.Recorder.(*recorder)
		rec.outcomeEntered, rec.outcomeGate = make(chan struct{}), make(chan struct{})
		s := listenT(t, opts)
		if resp := call(t, path, "core.reload"); resp.Error != nil {
			t.Fatalf("core.reload: %+v", resp.Error)
		}
		<-rec.outcomeEntered
		for !allAnswered(s) {
			time.Sleep(time.Millisecond)
		}
		ended := make(chan struct{})
		close(ended)
		stop, cancel := context.WithCancel(context.Background())
		cancel()
		_ = s.Shutdown(stop) // returns at once; nothing to cut: the only connection is answered
		ctx := &doneReleases{Context: context.Background(), ended: ended, release: func() {
			close(rec.outcomeGate)
			for !finished(s) {
				time.Sleep(time.Millisecond)
			}
		}}
		if err := s.Wait(ctx); err != nil {
			t.Fatalf("round %d: Wait = %v after every outcome finished", i+1, err)
		}
	}
}

// finished reports whether s has served every connection and recorded
// every outcome.
func finished(s *Server) bool {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// Review 3e-6a (re-review R1): an outcome refused while the server stops
// (here the log was already broken) is lost although it has finished;
// Wait reports it, so the stop does not look clean.
func TestWaitReportsAnOutcomeLostWhileStopping(t *testing.T) {
	path := socketPath(t)
	opts := options(path, root, Binding{Command: api.Command{Name: "core.reload", Tier: api.TierAdmin}, Run: echo})
	rec := opts.Recorder.(*recorder)
	rec.outcomeEntered, rec.outcomeGate = make(chan struct{}), make(chan struct{})
	rec.err, rec.failOn = audit.ErrBroken, audit.ResultOK
	s := listenT(t, opts)
	if resp := call(t, path, "core.reload"); resp.Error != nil {
		t.Fatalf("core.reload: %+v", resp.Error)
	}
	<-rec.outcomeEntered
	stop, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.Shutdown(stop)
	close(rec.outcomeGate)
	err := s.Wait(context.Background())
	if err == nil || !strings.Contains(err.Error(), "could not be recorded while stopping") {
		t.Errorf("Wait = %v, want the lost outcome reported", err)
	}
}

// After a successful accept the pause starts again at 5 ms: a failure,
// a success, then a failure that a 5 ms step of the clock must end.
func TestAcceptPauseStartsAgainAfterASuccess(t *testing.T) {
	path := socketPath(t)
	opts := options(path, root)
	c := clock.NewFake(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	opts.Clock = c
	s, err := Listen(opts)
	if err != nil {
		t.Fatal(err)
	}
	n := 0 // read by the accept loop only
	accept := s.acceptConn
	s.acceptConn = func() (*net.UnixConn, error) {
		if n++; n == 1 || n == 3 {
			return nil, syscall.EMFILE
		}
		return accept()
	}
	s.Serve()
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	go func() { // one 5 ms step per failure; a longer pause would never end
		for range 2 {
			c.BlockUntilTimers(1)
			c.Advance(acceptRetryMin)
		}
	}()
	for i := range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		resp, err := Call(ctx, path, api.Request{Version: api.Version, Command: api.CoreStatus.Name})
		cancel()
		if err != nil || resp.Error != nil {
			t.Fatalf("call %d: %v %+v", i+1, err, resp.Error)
		}
	}
}

// gatedClose is a connection whose first Close closes it, signals closed
// and returns only when gate closes; it counts every Close.
type gatedClose struct {
	net.Conn
	closes atomic.Int32
	closed chan struct{}
	gate   chan struct{}
}

func (c *gatedClose) Close() error {
	err := c.Conn.Close()
	if c.closes.Add(1) == 1 {
		close(c.closed)
		<-c.gate
	}
	return err
}

// Review 3e-6a (re-review R5): a connection that serve is closing after
// its answer is neither closed again nor reported cut by a Shutdown that
// gives up at that moment.
func TestShutdownDoesNotCutAConnectionBeingClosed(t *testing.T) {
	s := listenT(t, options(socketPath(t), root))
	client, server := net.Pipe()
	conn := &gatedClose{Conn: server, closed: make(chan struct{}), gate: make(chan struct{})}
	if !s.track(conn) {
		t.Fatal("not tracked")
	}
	s.wg.Go(func() {
		defer s.untrack(conn)
		s.serve(conn, root, nil)
	})
	go func() { _, _ = io.WriteString(client, `{"version":1,"command":"core.status"}`+"\n") }()
	if _, err := api.ReadResponse(client); err != nil {
		t.Fatal(err)
	}
	<-conn.closed
	stop, cancel := context.WithCancel(context.Background())
	cancel()
	err := s.Shutdown(stop)
	close(conn.gate)
	if err != nil {
		t.Errorf("Shutdown = %v; the connection had its answer", err)
	}
	if n := conn.closes.Load(); n != 1 {
		t.Errorf("the connection was closed %d times", n)
	}
}
