package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/audit"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/authz"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/notify"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/transport"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/modules/supervisor"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

// The supervisor through the real daemon (Phase 3a-3): the module is
// registered by a test registry with a fake checker, so each test decides
// every check's outcome.

// switchable is a checker whose outcome the test sets.
type switchable struct{ down atomic.Bool }

func (s *switchable) Check(context.Context) supervisor.Result {
	if s.down.Load() {
		return supervisor.Result{Failure: supervisor.FailureCheck}
	}
	return supervisor.Result{}
}

type supervisorHarness struct {
	d       *Daemon
	dir     string
	main    string
	sock    string
	peer    atomic.Pointer[authz.Peer]
	checker *switchable
	mu      sync.Mutex
	senders map[string]*sender // by channel name
}

func newSupervisorHarness(t *testing.T, services string) *supervisorHarness {
	t.Helper()
	h := &supervisorHarness{dir: t.TempDir(), sock: socketPath(t), checker: &switchable{}, senders: map[string]*sender{}}
	h.main = filepath.Join(h.dir, "sentinel.yaml")
	h.write(t, "sentinel.yaml", "version: 1\ndaemon:\n  socket: "+h.sock+"\n  state_dir: "+filepath.Join(h.dir, "state")+
		"\n  shutdown_timeout: 2s\n  access: {operator_group: ops}\nnotifications:\n  channels:\n"+
		"    - {name: ops, type: webhook, url: \"https://hooks.example.com/1\"}\n"+
		"    - {name: pager, type: webhook, url: \"https://hooks.example.com/2\"}\n"+
		"modules:\n  supervisor: {enabled: true}\n")
	h.write(t, "supervisor/web.yaml", services)
	reg := module.NewRegistry()
	if err := reg.Register(func() module.Module {
		return supervisor.New(supervisor.Options{NewChecker: func(supervisor.Service) (supervisor.Checker, error) { return h.checker, nil }})
	}); err != nil {
		t.Fatal(err)
	}
	load := func() (*config.Config, []module.Instance, error) { return Load(reg, h.main) }
	cfg, mods, err := load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	h.d = New(cfg, mods, Options{
		Logger: slog.New(slog.DiscardHandler), Hostname: "web1", Version: "test",
		Commands: reg.Commands(), Modules: reg.Availability(), Load: load,
		NewSender: func(ch config.Channel) (notify.Sender, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			s := &sender{}
			h.senders[ch.Name] = s // a reload replaces the channels' senders
			return s, nil
		},
		PeerCredentials: func(*net.UnixConn) (authz.Peer, error) {
			if p := h.peer.Load(); p != nil {
				return *p, nil
			}
			return authz.Peer{UID: 0}, nil
		},
		LookupGroup: func(name string) (uint32, error) {
			if name == "ops" {
				return operatorsGID, nil
			}
			return 0, errors.New("unknown group")
		},
	})
	if err := h.d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.d.Stop(context.Background()) })
	return h
}

// operatorsGID is the group "ops" of the supervisor harness, its
// operator_group: a peer in it has the operate tier.
const operatorsGID = 100

func (h *supervisorHarness) write(t *testing.T, name, body string) {
	t.Helper()
	path := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// delivered returns the events of type typ the channel received.
func (h *supervisorHarness) delivered(channel string, typ model.EventType) []model.Event {
	h.mu.Lock()
	s := h.senders[channel]
	h.mu.Unlock()
	var out []model.Event
	if s == nil {
		return nil
	}
	for _, p := range s.delivered() {
		if p.Event.Type == typ {
			out = append(out, p.Event)
		}
	}
	return out
}

// await polls cond for up to five seconds: the loops run on real time.
func await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (h *supervisorHarness) status(t *testing.T, args string) (api.SupervisorStatusResult, *api.Error) {
	t.Helper()
	req := api.Request{Version: api.Version, Command: api.SupervisorStatus.Name}
	if args != "" {
		req.Args = []byte(args)
	}
	resp := callSocket(t, h.sock, req)
	var st api.SupervisorStatusResult
	if resp.Error == nil {
		if err := json.Unmarshal(resp.Result, &st); err != nil {
			t.Fatal(err)
		}
	}
	return st, resp.Error
}

const supervisedWeb = "version: 1\nservices:\n  - name: web\n    url: \"https://web.example.org/health?token=SECRET\"\n" +
	"    check_interval: 1s\n    failure_policy: {consecutive_failures: 1}\n    notifications: [ops]\n"

// AC6, AC7, AC9: a failure reaches the service's own channel only, and
// the commands answer a read-tier peer over the socket.
func TestSupervisorThroughTheDaemon(t *testing.T) {
	h := newSupervisorHarness(t, supervisedWeb)
	h.peer.Store(&authz.Peer{UID: 1000, GID: 1000}) // read tier
	await(t, "the first check", func() bool {
		st, _ := h.status(t, "")
		return len(st.Services) == 1 && st.Services[0].State == "healthy"
	})
	h.checker.down.Store(true)
	await(t, "service_failed on ops", func() bool { return len(h.delivered("ops", supervisor.EventServiceFailed)) == 1 })
	if evs := h.delivered("pager", supervisor.EventServiceFailed); len(evs) != 0 {
		t.Errorf("pager received %d events", len(evs))
	}
	ev := h.delivered("ops", supervisor.EventServiceFailed)[0]
	if ev.Module != "supervisor" || ev.Source != "web" || ev.Attributes["endpoint"] != "https://web.example.org" {
		t.Errorf("event %+v", ev)
	}
	st, apiErr := h.status(t, `{"name":"web"}`)
	if apiErr != nil || st.Services[0].State != "failed" || st.Services[0].IncidentID != ev.ID {
		t.Fatalf("status %+v %v", st, apiErr)
	}
	resp := callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.SupervisorList.Name})
	var list api.SupervisorListResult
	if resp.Error != nil || json.Unmarshal(resp.Result, &list) != nil || len(list.Services) != 1 {
		t.Errorf("list %+v", resp)
	}
	if _, apiErr := h.status(t, `{"name":"nope"}`); apiErr == nil || apiErr.Code != api.CodeBadRequest {
		t.Errorf("unknown service: %+v", apiErr)
	}
}

// AC8: a reload that changes only the routes reconfigures the module in
// place (D-088) and keeps its incident; disabling the module
// leaves its commands unavailable while the daemon serves.
func TestSupervisorReload(t *testing.T) {
	h := newSupervisorHarness(t, supervisedWeb)
	h.checker.down.Store(true)
	await(t, "service_failed", func() bool { return len(h.delivered("ops", supervisor.EventServiceFailed)) == 1 })
	incident := h.delivered("ops", supervisor.EventServiceFailed)[0].ID

	h.write(t, "supervisor/web.yaml", supervisedWeb[:len(supervisedWeb)-len("[ops]\n")]+"[pager]\n")
	res, apiErr := h.d.Reload(context.Background(), audit.Actor{Kind: audit.ActorSignal})
	if apiErr != nil || !slices.Equal(res.Reconfigured, []string{"supervisor"}) || len(res.Restarted) != 0 {
		t.Fatalf("reload %+v %v", res, apiErr)
	}
	st, apiErr := h.status(t, "")
	if apiErr != nil || st.Services[0].IncidentID != incident || st.Services[0].State != "failed" {
		t.Fatalf("after a route change: %+v %v", st, apiErr)
	}
	h.checker.down.Store(false)
	await(t, "service_recovered on pager", func() bool { return len(h.delivered("pager", supervisor.EventServiceRecovered)) == 1 })
	if ev := h.delivered("pager", supervisor.EventServiceRecovered)[0]; ev.CorrelationID != incident {
		t.Errorf("recovery correlation %s, want %s", ev.CorrelationID, incident)
	}

	h.write(t, "sentinel.yaml", "version: 1\ndaemon:\n  socket: "+h.sock+"\n  state_dir: "+filepath.Join(h.dir, "state")+
		"\n  shutdown_timeout: 2s\nmodules:\n  supervisor: {enabled: false}\n")
	if _, apiErr := h.d.Reload(context.Background(), audit.Actor{Kind: audit.ActorSignal}); apiErr != nil {
		t.Fatalf("reload disabling the module: %v", apiErr)
	}
	if _, apiErr := h.status(t, ""); apiErr == nil || apiErr.Code != api.CodeUnavailable {
		t.Errorf("status of a disabled module: %+v", apiErr)
	}
}

// Phase 3a-4 (critique C4): production registers the supervisor with its
// HTTP checker and its commands; the other roadmap modules stay planned.
// The checker is the real one: a CA bundle it cannot read is reported by
// validate, which a fake checker would not do.
// D-089: the operator's commands are bound at tier operate: a read peer
// is denied; an allowed one acts, and the socket's records and the
// module's own record name the service and share the request's
// correlation id.
func TestSupervisorOperatorCommandsThroughTheDaemon(t *testing.T) {
	h := newSupervisorHarness(t, supervisedWeb)
	await(t, "the first check", func() bool {
		st, _ := h.status(t, "")
		return len(st.Services) == 1 && st.Services[0].State == "healthy"
	})
	disable := api.Request{Version: api.Version, Command: api.SupervisorDisable.Name, Args: []byte(`{"name":"web"}`)}
	h.peer.Store(&authz.Peer{UID: 1000, GID: 1000}) // read tier
	if resp := callSocket(t, h.sock, disable); resp.Error == nil || resp.Error.Code != api.CodePermissionDenied {
		t.Fatalf("a read peer: %+v", resp)
	}
	h.peer.Store(nil)
	resp := callSocket(t, h.sock, disable)
	var res api.SupervisorActionResult
	if resp.Error != nil || json.Unmarshal(resp.Result, &res) != nil || !res.Done || !res.Changed {
		t.Fatalf("disable: %+v", resp)
	}
	if st, _ := h.status(t, `{"name":"web"}`); st.Services[0].Disabled != "operator" {
		t.Errorf("status %+v", st.Services[0])
	}
	resp = callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.CoreAudit.Name})
	var audits api.AuditResult
	if resp.Error != nil || json.Unmarshal(resp.Result, &audits) != nil {
		t.Fatalf("core.audit: %+v", resp)
	}
	var got []string
	correlations := map[string]bool{}
	for _, r := range audits.Records {
		if r.Action != api.SupervisorDisable.Name {
			continue
		}
		got = append(got, r.Actor.Kind+"/"+r.Result+"/"+r.Target)
		if r.Result != "denied" {
			correlations[r.CorrelationID] = true
		}
	}
	want := []string{"socket/denied/web", "socket/intent/web", "daemon/ok/web", "socket/ok/web"}
	if !slices.Equal(got, want) || len(correlations) != 1 || correlations[""] {
		t.Errorf("records %v (want %v), correlation ids %v", got, want, correlations)
	}
}

func TestProductionRegistersSupervisor(t *testing.T) {
	reg, err := Modules(nil)
	if err != nil {
		t.Fatal(err)
	}
	avail := reg.Availability()
	if avail["supervisor"] != config.ModuleAvailable || avail["firewall"] != config.ModulePlanned ||
		avail["remote"] != config.ModulePlanned {
		t.Errorf("availability %v", avail)
	}
	cmds := reg.Commands()["supervisor"]
	for _, c := range []api.Command{api.SupervisorList, api.SupervisorStatus, api.SupervisorStart, api.SupervisorStop,
		api.SupervisorRestart, api.SupervisorEnable, api.SupervisorDisable, api.SupervisorReset, api.SupervisorLogs} {
		if !slices.Contains(cmds, c) {
			t.Errorf("supervisor commands %v lack %s", cmds, c.Name)
		}
	}
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("sentinel.yaml", "version: 1\nmodules:\n  supervisor: {enabled: true}\n")
	write("supervisor/web.yaml", "version: 1\nservices:\n  - name: web\n    url: https://web.example.org/\n"+
		"    tls: {ca_file: "+filepath.Join(dir, "missing.pem")+"}\n")
	_, err = Validate(reg, filepath.Join(dir, "sentinel.yaml"), false)
	if err == nil || !strings.Contains(err.Error(), "tls.ca_file does not exist (the file or a directory on its path)") {
		t.Errorf("validate: %v", err)
	}
}

// callSocket sends req to the control socket at sock.
func callSocket(t *testing.T, sock string, req api.Request) api.Response {
	t.Helper()
	resp, err := transport.Call(context.Background(), sock, req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// D-083, critique C1: core.events gives a read-tier peer the supervisor's
// events and nothing of the secrets its configuration holds (the URL's
// path and query, header values, the body); the history outlives a reload.
func TestEventsThroughTheDaemon(t *testing.T) {
	const secret = "Zq7SECRET"
	services := "version: 1\nservices:\n  - name: web\n" +
		"    url: \"https://u:" + secret + "@web.example.org/" + secret + "/health?token=" + secret + "\"\n" +
		"    method: POST\n    headers: {Authorization: \"Bearer " + secret + "\"}\n    body: \"" + secret + "\"\n" +
		"    check_interval: 1s\n    failure_policy: {consecutive_failures: 1}\n    notifications: [ops]\n"
	h := newSupervisorHarness(t, services)
	h.checker.down.Store(true)
	recent := func() (api.EventsResult, jsontext.Value) {
		resp := callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.CoreEvents.Name})
		var res api.EventsResult
		if resp.Error != nil || json.Unmarshal(resp.Result, &res) != nil {
			t.Fatalf("core.events: %+v", resp)
		}
		return res, resp.Result
	}
	failedIn := func(res api.EventsResult) bool {
		return slices.ContainsFunc(res.Events, func(e model.Event) bool {
			return e.Type == supervisor.EventServiceFailed && e.Source == "web" && e.Attributes["endpoint"] == "https://web.example.org"
		})
	}
	// Polled as root: the socket rate-limits other users.
	await(t, "service_failed in core.events", func() bool { res, _ := recent(); return failedIn(res) })
	h.peer.Store(&authz.Peer{UID: 1000, GID: 1000}) // read tier
	if _, raw := recent(); strings.Contains(string(raw), secret) {
		t.Errorf("core.events shows a secret of the configuration:\n%s", raw)
	}
	h.peer.Store(nil)
	h.write(t, "supervisor/web.yaml", strings.Replace(services, "[ops]", "[pager]", 1))
	if _, apiErr := h.d.Reload(context.Background(), audit.Actor{Kind: audit.ActorSignal}); apiErr != nil {
		t.Fatal(apiErr)
	}
	await(t, "config_reloaded in core.events", func() bool {
		res, _ := recent()
		return len(res.Events) > 0 && res.Events[0].Type == model.EventConfigReloaded
	})
	if res, _ := recent(); !failedIn(res) || res.Dropped != 0 {
		t.Errorf("after the reload: %d events, dropped %d, service_failed kept %v", len(res.Events), res.Dropped, failedIn(res))
	}
}

// ADR-0012, D-099: logs may hold what a program was given, so a read peer is
// denied, and every request is audited with its name as target. A name that is
// not valid is recorded as "-", never as the raw argument (criterion 10).
func TestSupervisorLogsThroughTheDaemon(t *testing.T) {
	output := filepath.Join(t.TempDir(), "w.log")
	if err := os.WriteFile(output, []byte("hello\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	h := newSupervisorHarness(t, supervisedWeb+"  - {name: w, command: /bin/sh, output: {file: "+output+"}}\n")
	logs := func(args string) api.Response {
		return callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.SupervisorLogs.Name, Args: []byte(args)})
	}
	h.peer.Store(&authz.Peer{UID: 1000, GID: 1000}) // read tier
	if resp := logs(`{"name":"web"}`); resp.Error == nil || resp.Error.Code != api.CodePermissionDenied {
		t.Fatalf("a read peer: %+v", resp)
	}
	h.peer.Store(nil)
	if resp := logs(`{"name":"web"}`); resp.Error == nil || resp.Error.Code != api.CodeUnsupported {
		t.Fatalf("an http service: %+v", resp)
	}
	if resp := logs(`{"name":"--grep=x"}`); resp.Error == nil || resp.Error.Code != api.CodeBadRequest {
		t.Fatalf("an option as name: %+v", resp)
	}
	resp := logs(`{"name":"w","limit":5}`)
	var read api.SupervisorLogsResult
	if resp.Error != nil || json.Unmarshal(resp.Result, &read) != nil || len(read.Lines) != 1 || read.Lines[0].Text != "hello" {
		t.Fatalf("an accepted read: %+v", resp)
	}
	resp = callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.CoreAudit.Name})
	var audits api.AuditResult
	if resp.Error != nil || json.Unmarshal(resp.Result, &audits) != nil {
		t.Fatalf("core.audit: %+v", resp)
	}
	var targets []string
	for _, r := range audits.Records {
		if r.Action != api.SupervisorLogs.Name {
			continue
		}
		targets = append(targets, r.Result+"/"+r.Target)
		if strings.Contains(r.Target, "grep") {
			t.Errorf("the raw argument reached the audit log: %+v", r)
		}
	}
	if !slices.Contains(targets, "denied/web") || !slices.Contains(targets, "intent/web") || !slices.Contains(targets, "intent/-") ||
		!slices.Contains(targets, "intent/w") || !slices.Contains(targets, "ok/w") {
		t.Errorf("records %v", targets)
	}
	bound := false
	for _, b := range h.d.moduleBindings() {
		if b.Command == api.SupervisorLogs {
			bound = b.Timeout == api.SupervisorLogs.Timeout && b.Timeout > transport.DefaultTimeout
		}
	}
	if !bound {
		t.Error("the command's own timeout does not reach its binding")
	}
}
