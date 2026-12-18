package supervisor

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/audit"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/events"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/state"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

// TestMain runs the tests with umask 022: they write configuration and
// state under t.TempDir(), which the checks refuse when group-writable.
func TestMain(m *testing.M) {
	syscall.Umask(0o022)
	m.Run()
}

// writeTree writes files under a fresh directory and returns it.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// centralFile enables the supervisor and declares the channels ops and
// pager; extra goes under modules.supervisor.
const centralFile = "version: 1\nnotifications:\n  channels:\n" +
	"    - {name: ops, type: webhook, url: \"https://hooks.example.com/1\"}\n" +
	"    - {name: pager, type: webhook, url: \"https://hooks.example.com/2\"}\n" +
	"modules:\n  supervisor:\n    enabled: true\n"

// moduleConfig loads files (paths relative to the configuration
// directory; "sentinel.yaml" defaults to centralFile) through config.Load,
// the only way to build Sections, and returns the supervisor's part.
func moduleConfig(t *testing.T, files map[string]string, env map[string]string) (config.ModuleConfig, error) {
	t.Helper()
	if _, ok := files["sentinel.yaml"]; !ok {
		files["sentinel.yaml"] = centralFile
	}
	dir := writeTree(t, files)
	cfg, err := config.Load(config.LoadOptions{MainFile: filepath.Join(dir, "sentinel.yaml"),
		Modules: map[string]config.ModuleAvailability{moduleName: config.ModuleAvailable},
		Lookup:  func(k string) (string, bool) { v, ok := env[k]; return v, ok }})
	if err != nil {
		return config.ModuleConfig{}, err
	}
	mc, ok := cfg.Module(moduleName)
	if !ok {
		t.Fatal("no supervisor in the configuration")
	}
	return mc, nil
}

// configure loads files and configures the module with checkers.
func configure(t *testing.T, files map[string]string, checkers func(Service) (Checker, error)) (*instance, error) {
	t.Helper()
	mc, err := moduleConfig(t, files, nil)
	if err != nil {
		return nil, err
	}
	c, err := New(Options{EUID: notRoot, NewChecker: checkers}).Configure(mc)
	if err != nil {
		return nil, err
	}
	return c.(*instance), nil
}

// fake is a programmable checker. check decides each result; nil is a
// success.
type fake struct {
	mu    sync.Mutex
	check func(ctx context.Context) Result
	calls int
}

func (f *fake) Check(ctx context.Context) Result {
	f.mu.Lock()
	f.calls++
	check := f.check
	f.mu.Unlock()
	if check == nil {
		return Result{}
	}
	return check(ctx)
}

func (f *fake) set(check func(ctx context.Context) Result) {
	f.mu.Lock()
	f.check = check
	f.mu.Unlock()
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func failing(context.Context) Result { return Result{Failure: FailureCheck} }

// fakes builds one fake per service, by name.
type fakes struct {
	mu  sync.Mutex
	all map[string]*fake
}

func newFakes() *fakes { return &fakes{all: map[string]*fake{}} }

func (fs *fakes) build(s Service) (Checker, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	f, ok := fs.all[s.Name]
	if !ok {
		f = &fake{}
		fs.all[s.Name] = f
	}
	return f, nil
}

func (fs *fakes) get(name string) *fake {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.all[name]
}

// rig runs a configured instance with a real bus and state directory.
type rig struct {
	in       *instance
	stateDir string
	dir      *state.Dir // closed by stop: a restart reopens stateDir (its lock, D-092)
	bus      *events.Bus
	sub      *events.Subscription
	logs     *syncBuffer
	audit    *fakeAuditor
	faults   *faults
	clock    clock.Clock // nil: the real clock (the bubble's in synctest)
}

// fakeAuditor records the entries of the module's audit log; fail, when
// set, decides which entries are refused; hold, when set, keeps every
// intent waiting until it is closed or ctx ends; stuck, when set, keeps
// every record of result stuckOn (an intent by default) waiting until it
// is closed, whatever ctx, as a write stuck in the kernel does.
type fakeAuditor struct {
	mu      sync.Mutex
	entries []module.AuditEntry
	fail    func(module.AuditEntry) bool
	hold    chan struct{}
	stuck   chan struct{}
	stuckOn audit.Result
	panics  bool // an intent panics with panicValue
}

// panicValue is what a panicking fakeAuditor panics with: it must never
// reach the log.
const panicValue = "audit-panic-SECRET"

func (a *fakeAuditor) Record(ctx context.Context, e module.AuditEntry) error {
	a.mu.Lock()
	fail, hold, stuck, stuckOn, panics := a.fail, a.hold, a.stuck, a.stuckOn, a.panics
	if stuckOn == "" {
		stuckOn = audit.ResultIntent
	}
	a.mu.Unlock()
	if panics && e.Result == audit.ResultIntent {
		panic(panicValue)
	}
	if hold != nil && e.Result == audit.ResultIntent {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	}
	if stuck != nil && e.Result == stuckOn {
		<-stuck
	}
	if fail != nil && fail(e) {
		return errors.New("audit: log broken")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	a.entries = append(a.entries, e)
	a.mu.Unlock()
	return nil
}

func (a *fakeAuditor) setFail(fail func(module.AuditEntry) bool) {
	a.mu.Lock()
	a.fail = fail
	a.mu.Unlock()
}

func (a *fakeAuditor) recorded() []module.AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

// faults records the module's Fault calls.
type faults struct {
	mu    sync.Mutex
	calls []string
}

func (f *faults) report(op, failure string) {
	f.mu.Lock()
	f.calls = append(f.calls, op+"/"+failure)
	f.mu.Unlock()
}

func (f *faults) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// start starts in over stateDir ("" for a fresh one).
func start(t *testing.T, in *instance, stateDir string) *rig {
	t.Helper()
	return startOn(t, in, stateDir, nil)
}

// startOn starts in over stateDir with clk as its clock (nil: real).
func startOn(t *testing.T, in *instance, stateDir string, clk clock.Clock) *rig {
	t.Helper()
	if stateDir == "" {
		stateDir = filepath.Join(t.TempDir(), "state")
	}
	dir, err := state.OpenDir(stateDir, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() }) // a second Close only returns an error
	r := &rig{in: in, stateDir: stateDir, dir: dir, logs: &syncBuffer{}, clock: clk}
	rt := runtimeFor(r, dir)
	if err := in.Start(context.Background(), rt); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return r
}

// startWithSecrets starts in over a new state directory with secrets as
// the configuration's (Runtime.Secrets).
func startWithSecrets(t *testing.T, in *instance, secrets ...string) *rig {
	t.Helper()
	r := &rig{in: in, stateDir: filepath.Join(t.TempDir(), "state"), logs: &syncBuffer{}}
	dir, err := state.OpenDir(r.stateDir, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	r.dir = dir
	rt := runtimeFor(r, dir)
	rt.Secrets = secrets
	if err := in.Start(context.Background(), rt); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return r
}

// runtimeFor is the runtime of r's instance over dir, on the real clock
// (the fake time of a synctest bubble when run in one).
func runtimeFor(r *rig, dir *state.Dir) module.Runtime {
	if r.bus == nil {
		r.bus = events.NewBus(events.NewRegistry(), events.Options{Hostname: "web1", Version: "test"})
		r.sub = r.bus.Subscribe(64)
	}
	if r.audit == nil {
		r.audit, r.faults = &fakeAuditor{}, &faults{}
	}
	clk := r.clock
	if clk == nil {
		clk = clock.Real()
	}
	return module.Runtime{Logger: slog.New(slog.NewTextHandler(r.logs, nil)), Clock: clk,
		Events: r.bus.Emitter(moduleName),
		State:  func(v int) (*state.Store, error) { return dir.Store(moduleName, v) },
		Audit:  r.audit, Fault: r.faults.report}
}

// stop stops the instance; it must stop cleanly.
func (r *rig) stop(t *testing.T) {
	t.Helper()
	if err := r.in.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if r.dir != nil {
		_ = r.dir.Close()
	}
}

// drain returns the events published so far.
func (r *rig) drain() []model.Event {
	var out []model.Event
	for {
		select {
		case e := <-r.sub.Events():
			out = append(out, e)
		default:
			return out
		}
	}
}

// syncBuffer is a bytes.Buffer safe for the logger's concurrent writes.
type syncBuffer struct {
	mu   sync.Mutex
	buf  []byte
	hook func(line string)
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.buf = append(b.buf, p...)
	hook := b.hook
	b.mu.Unlock()
	if hook != nil {
		hook(string(p))
	}
	return len(p), nil
}

// onWrite calls hook with every line logged from now on, where it is
// logged: a test acts there in the middle of an operation.
func (b *syncBuffer) onWrite(hook func(line string)) {
	b.mu.Lock()
	b.hook = hook
	b.mu.Unlock()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func eventFor(source, typ string) model.Event {
	return model.Event{Module: moduleName, Source: source, Type: model.EventType(typ)}
}

// notRoot is the euid tests run the module with, whoever runs them: the
// root warning (D7) has its own test with both identities.
func notRoot() int { return 1000 }
