package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/authz"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/jsonshape"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/notify"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/modules/supervisor"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

// The 1.x compatibility tests of the daemon (docs/compatibility.md, D-108).
// Each reads a frozen 1.0 sample under testdata/compat and runs it through
// the real code. A failure means a stable surface broke: change the code,
// not the sample, unless the change waits for 2.0.

const compatToken = "compat-secret-0123456789"

// compatConfig copies the frozen 1.0 configuration into a private
// directory, with a real CA bundle, and returns its central file.
func compatConfig(t *testing.T) string {
	t.Helper()
	dir := copyPrivate(t, "testdata/compat/config")
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SENTINEL_COMPAT_CA", ca)
	t.Setenv("SENTINEL_COMPAT_TOKEN", compatToken)
	return filepath.Join(dir, "sentinel.yaml")
}

// compatValidate validates the frozen 1.0 configuration as root would.
func compatValidate(t *testing.T) *config.Config {
	t.Helper()
	reg, err := ValidationModules()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Validate(reg, compatConfig(t), false)
	if err != nil {
		t.Fatalf("the 1.0 configuration no longer loads: %v", err)
	}
	return cfg
}

// A 1.0 configuration using every key loads in every 1.x, with no problem,
// and means what it meant. Warnings may be added (a deprecation is one);
// the one it asks for (admin_group is root-equivalent) stays.
func TestCompatConfigLoads(t *testing.T) {
	cfg := compatValidate(t)
	if !slices.ContainsFunc(cfg.Warnings, func(p config.Problem) bool { return p.Path == "daemon.access.admin_group" }) {
		t.Errorf("warnings on the 1.0 configuration: %v", cfg.Warnings)
	}
	d := cfg.Daemon
	if d.ShutdownTimeout != config.Duration(45*time.Second) || d.SocketMode != 0o660 || d.Access.AdminGroup != "sentinel-admins" {
		t.Errorf("daemon = %+v", d)
	}
	if !slices.Equal(cfg.Notifications.Core.Channels, []string{"ops"}) {
		t.Errorf("notifications.core = %+v", cfg.Notifications.Core)
	}
	ops, ok := cfg.Channel("ops")
	if !ok || ops.Retry.Attempts != 4 || ops.Headers["Authorization"] != "Bearer "+compatToken {
		t.Errorf("channel ops = %+v", ops)
	}
	sup, ok := cfg.Module("supervisor")
	if !ok || !sup.Enabled || len(sup.Files) != 4 {
		t.Fatalf("supervisor = %+v", sup)
	}
	var services, jobs int
	for _, f := range sup.Files {
		var doc struct {
			Settings any              `yaml:"settings"`
			Services []map[string]any `yaml:"services"`
			Jobs     []map[string]any `yaml:"jobs"`
		}
		if err := f.Decode(&doc); err != nil {
			t.Fatalf("%s: %v", f.File, err)
		}
		services += len(doc.Services)
		jobs += len(doc.Jobs)
	}
	if services != 7 || jobs != 3 {
		t.Errorf("%d services and %d jobs, want 7 and 3", services, jobs)
	}
}

// Configuration stays strict in 1.x (D-008): an unknown key is refused.
func TestCompatConfigRefusesUnknownKeys(t *testing.T) {
	main := compatConfig(t)
	data, err := os.ReadFile(main)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "  timezone: Europe/Rome\n", "  timezone: Europe/Rome\n  colour: blue\n", 1))
	if err := os.WriteFile(main, data, 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := ValidationModules()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Validate(reg, main, false); err == nil || !strings.Contains(err.Error(), "colour") {
		t.Errorf("unknown key: %v", err)
	}
}

// `sentinelctl config show` keeps the shape of 1.0: core.config_show is
// asked of a daemon started with the 1.0 configuration, over its socket.
func TestCompatConfigShow(t *testing.T) {
	cfg := compatValidate(t)
	// Only where it runs changes: the paths of the test, no module.
	cfg.Daemon.Socket, cfg.Daemon.StateDir = socketPath(t), filepath.Join(t.TempDir(), "state")
	cfg.Modules = nil
	d := New(cfg, nil, Options{
		Logger: slog.New(slog.DiscardHandler), Hostname: "web1", Version: "test",
		NewSender:       func(config.Channel) (notify.Sender, error) { return &sender{}, nil },
		PeerCredentials: func(*net.UnixConn) (authz.Peer, error) { return authz.Peer{UID: 0}, nil },
		LookupGroup:     func(string) (uint32, error) { return uint32(os.Getgid()), nil },
	})
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	resp := callSocket(t, cfg.Daemon.Socket, api.Request{Version: api.Version, Command: api.CoreConfigShow.Name})
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	if strings.Contains(string(resp.Result), compatToken) {
		t.Errorf("secret in config show: %s", resp.Result)
	}
	compareShape(t, "testdata/compat/config-show.json", resp.Result)
}

// compareShape fails when got lacks a path or kind of the frozen sample.
func compareShape(t *testing.T, sample string, got []byte) {
	t.Helper()
	missing, err := jsonshape.MissingFrom(sample, got)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range missing {
		t.Errorf("%s: lost %s (docs/compatibility.md); got %s", sample, m, got)
	}
}

// compatLines returns the lines of a frozen sample, without comments and
// blank lines.
func compatLines(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata/compat", name))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// The results of 1.0 commands whose shape every 1.x keeps, by command, as
// the requests of requests.jsonl get them. core.reload, core.status and
// core.audit are compared after a reload that changes something, when
// every member is filled (TestCompatRequests).
var compatResults = map[string]string{
	api.CoreModules.Name:      "results/core.modules.json",
	api.CoreEvents.Name:       "results/core.events.json",
	api.SupervisorList.Name:   "results/supervisor.list.json",
	api.SupervisorStatus.Name: "results/supervisor.status.json",
	// The other operator commands answer the same type; on the http service
	// of the test only disable and enable apply.
	api.SupervisorDisable.Name: "results/supervisor.action.json",
}

// Every 1.0 request is still understood by the real daemon and the real
// supervisor over the socket: never refused as malformed or unknown, each
// command served to a peer of its 1.0 tier and refused below it, and its
// result keeps the 1.0 shape. An unknown argument is still refused
// (requests stay strict).
func TestCompatRequests(t *testing.T) {
	h := newSupervisorHarness(t, supervisedWeb)
	h.checker.down.Store(true)
	await(t, "service_failed in core.events", func() bool {
		resp := callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.CoreEvents.Name})
		return resp.Error == nil && strings.Contains(string(resp.Result), string(supervisor.EventServiceFailed))
	})

	requests := map[string][]api.Request{}
	var order []api.Request
	for _, line := range compatLines(t, "requests.jsonl") {
		req, err := api.ReadRequest(strings.NewReader(line + "\n"))
		if err != nil {
			t.Fatalf("1.0 request %s: %v", line, err)
		}
		requests[req.Command] = append(requests[req.Command], req)
		order = append(order, req)
	}

	// One user per probe: the socket admits 10 connections at once per
	// user (D-077).
	for i, line := range compatLines(t, "commands.txt") {
		name, tier, _ := strings.Cut(line, " ")
		reqs := requests[name]
		if len(reqs) == 0 {
			t.Errorf("%s: no 1.0 request in requests.jsonl", name)
			continue
		}
		probes := []struct {
			peer    authz.Peer
			allowed bool
		}{
			{authz.Peer{UID: uint32(1000 + i), GID: 1000}, tier == "read"},
			{authz.Peer{UID: uint32(2000 + i), GID: operatorsGID}, tier == "read" || tier == "operate"},
		}
		for _, p := range probes {
			h.peer.Store(&p.peer)
			resp := callSocket(t, h.sock, reqs[0])
			denied := resp.Error != nil && resp.Error.Code == "permission_denied"
			if denied == p.allowed {
				t.Errorf("%s (1.0 tier %s) for gid %d: %+v", name, tier, p.peer.GID, resp.Error)
			}
		}
	}

	h.peer.Store(nil) // root
	for _, req := range order {
		resp := callSocket(t, h.sock, req)
		if e := resp.Error; e != nil && (e.Code == "bad_request" || e.Code == "unknown_command" || e.Code == "unsupported_version") {
			t.Errorf("1.0 request %s %s refused: %+v", req.Command, req.Args, e)
			continue
		}
		if sample, ok := compatResults[req.Command]; ok {
			if resp.Error != nil {
				t.Errorf("%s: %+v", req.Command, resp.Error)
				continue
			}
			compareShape(t, filepath.Join("testdata/compat", sample), resp.Result)
		}
	}

	resp := callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.SupervisorStatus.Name,
		Args: []byte(`{"name":"web","verbose":true}`)})
	if resp.Error == nil || resp.Error.Code != "bad_request" {
		t.Errorf("unknown argument: %+v", resp.Error)
	}

	// A reload that changes the service fills every member of its result;
	// status and audit then show the reload and correlated records.
	h.write(t, "supervisor/web.yaml", strings.Replace(supervisedWeb, "[ops]", "[pager]", 1))
	for _, c := range []struct{ command, sample string }{
		{api.CoreReload.Name, "results/core.reload.json"},
		{api.CoreStatus.Name, "results/core.status.json"},
		{api.CoreAudit.Name, "results/core.audit.json"},
	} {
		resp := callSocket(t, h.sock, api.Request{Version: api.Version, Command: c.command})
		if resp.Error != nil {
			t.Errorf("%s: %+v", c.command, resp.Error)
			continue
		}
		compareShape(t, filepath.Join("testdata/compat", c.sample), resp.Result)
	}
}

// core.status and core.audit keep the members they have only in some
// states: a module directory that is not read, a shutdown that waits for
// jobs, and a broken audit chain.
func TestCompatStatusVariants(t *testing.T) {
	c, _ := controlHarness(t) // a directory of a disabled module is ignored
	resp := c.call(t, api.CoreStatus.Name, "")
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	compareShape(t, "testdata/compat/results/core.status-ignored.json", resp.Result)

	release := make(chan struct{})
	c.d.mods[0].mod.(*testModule).wait = holdShutdown(release, "backup")
	done := waitDaemon(t, c.d, "backup")
	resp = c.call(t, api.CoreStatus.Name, "")
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	compareShape(t, "testdata/compat/results/core.status-stopping.json", resp.Result)
	close(release)
	mustReturn(t, done)

	b := brokenAuditHarness(t)
	resp = b.call(t, api.CoreStatus.Name, "")
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	compareShape(t, "testdata/compat/results/core.status-broken.json", resp.Result)
	resp = b.call(t, api.CoreAudit.Name, "")
	if resp.Error != nil {
		t.Fatal(resp.Error)
	}
	compareShape(t, "testdata/compat/results/core.audit-broken.json", resp.Result)
}

// brokenAuditHarness starts a daemon whose audit chain is broken at start:
// its head knows records that are gone.
func brokenAuditHarness(t *testing.T) *harness {
	t.Helper()
	b := newHarness(t)
	if err := os.MkdirAll(b.cfg.Daemon.StateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	head := `{"version":1,"last":{"seq":5,"hash":"sha256:` + zeros + `"},"anchor":{"seq":0,"hash":"sha256:` + zeros + `"}}`
	if err := os.WriteFile(filepath.Join(b.cfg.Daemon.StateDir, "audit_head.json"), []byte(head), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.d.Stop(context.Background()) })
	return b
}

// The attributes of each 1.0 core event variant keep their names and JSON
// kinds, and each its source type (D-108): a reload applied, applied in
// part and rejected, a module that failed to start, an audit chain found
// broken.
func TestCompatCoreEventAttributes(t *testing.T) {
	variants := map[string]model.Event{}

	// Reloads that restart a module, fail in part, stop one and start one:
	// their results fill every member of api.ReloadResult.
	// core.reload is asked over the socket, as sentinelctl does.
	h := newReloadHarness(t, "", baseModules, map[string]string{"alpha/10.yaml": alphaV1})
	results := map[string]jsontext.Value{}
	reload := func(name string) {
		t.Helper()
		resp := callSocket(t, h.sock, api.Request{Version: api.Version, Command: api.CoreReload.Name})
		if resp.Error != nil {
			t.Fatalf("%s reload: %v", name, resp.Error)
		}
		results[name] = resp.Result
	}
	h.write(t, map[string]string{"alpha/10.yaml": alphaV2})
	reload("restarted")
	h.instance("alpha", 1).stopErr = errors.New("still active")
	h.write(t, map[string]string{"alpha/10.yaml": alphaV1})
	reload("partial")
	h.rewriteCentral(t, "", "https://hooks.example.com/1", "modules:\n  alpha: {enabled: true}\n  beta: {enabled: false}\n")
	reload("stopped")
	h.rewriteCentral(t, "", "https://hooks.example.com/1", baseModules)
	reload("started")
	got, err := json.Marshal(results)
	if err != nil {
		t.Fatal(err)
	}
	compareShape(t, "testdata/compat/results/core.reload-variants.json", got)

	h.write(t, map[string]string{"alpha/10.yaml": "version: 1\nsettings: [unclosed\n"})
	if _, apiErr := h.reload(t); apiErr == nil {
		t.Fatal("invalid configuration applied")
	}
	// Failed: the partial one, the two after it (alpha is still stuck,
	// D-116) and the rejected one.
	await(t, "the reload events", func() bool {
		return len(h.delivered(model.EventConfigReloaded)) > 0 && len(h.delivered(model.EventConfigReloadFailed)) == 4
	})
	variants["config_reloaded"] = h.delivered(model.EventConfigReloaded)[0]
	for _, e := range h.delivered(model.EventConfigReloadFailed) {
		variants["config_reload_failed "+e.Attributes["result"].(string)] = e
	}

	c, _ := controlHarness(t) // its module "broken" fails to start
	variants["daemon_error"] = c.waitEvents(t, model.EventDaemonError, 1)[0]
	b := brokenAuditHarness(t)
	variants["audit_integrity_broken"] = b.waitEvents(t, model.EventAuditIntegrityBroken, 1)[0]

	compareEvents(t, "testdata/compat/core-event-attributes.json", variants)
}

// compareEvents compares the source type of each event variant with the
// frozen sample by value, and its attributes by shape.
func compareEvents(t *testing.T, sample string, variants map[string]model.Event) {
	t.Helper()
	doc := map[string]any{}
	for name, e := range variants {
		doc[name] = map[string]any{"source_type": e.SourceType, "attributes": e.Attributes}
	}
	got, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	compareShape(t, sample, got)
	data, err := os.ReadFile(sample)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]struct {
		SourceType model.SourceType `json:"source_type"`
	}
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	for name, w := range want {
		if e, ok := variants[name]; !ok || e.SourceType != w.SourceType {
			t.Errorf("%s: source_type %q, want %q", name, e.SourceType, w.SourceType)
		}
	}
}

// Every member of every 1.0 result type appears in a frozen sample, so
// that a member no sample shows cannot be removed unnoticed. Names are
// matched across all samples: it finds a member no sample has, not one
// that one result lost while another kept it; that is each sample's test. The result
// types are those the commands of commands.txt answer; a new one is added
// here with its sample. The samples of supervisor.list, supervisor.status
// and supervisor.logs for every service type live with the supervisor, the
// webhook payload with notify: they are read from there.
func TestCompatSamplesCoverResults(t *testing.T) {
	types := []reflect.Type{
		reflect.TypeFor[api.Status](), reflect.TypeFor[api.ModuleInfo](), reflect.TypeFor[api.EventsResult](),
		reflect.TypeFor[api.AuditResult](), reflect.TypeFor[api.ReloadResult](),
		reflect.TypeFor[api.SupervisorListResult](), reflect.TypeFor[api.SupervisorStatusResult](),
		reflect.TypeFor[api.SupervisorLogsResult](), reflect.TypeFor[api.SupervisorActionResult](),
		reflect.TypeFor[model.Event](),
	}
	want := map[string]bool{}
	for _, typ := range types {
		jsonMembers(typ, want, map[reflect.Type]bool{})
	}
	have := map[string]bool{}
	for _, dir := range []string{"testdata/compat/results", "../modules/supervisor/testdata/compat", "../core/notify/testdata/compat"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.json"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %v", dir, err)
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var v any
			if err := json.Unmarshal(data, &v); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			memberNames(v, have)
		}
	}
	for name := range want {
		if !have[name] {
			t.Errorf("no frozen sample shows the member %q", name)
		}
	}
}

// jsonMembers adds the JSON member names of the struct type typ and of the
// struct types it holds.
func jsonMembers(typ reflect.Type, out map[string]bool, seen map[reflect.Type]bool) {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || seen[typ] || typ.PkgPath() == "time" {
		return
	}
	seen[typ] = true
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = true
		jsonMembers(f.Type, out, seen)
	}
}

// memberNames adds every object member name in v.
func memberNames(v any, out map[string]bool) {
	switch v := v.(type) {
	case map[string]any:
		for k, m := range v {
			out[k] = true
			memberNames(m, out)
		}
	case []any:
		for _, e := range v {
			memberNames(e, out)
		}
	}
}
