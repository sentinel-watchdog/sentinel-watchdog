package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/audit"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

// holdShutdown returns a testModule.wait that waits for names until release
// is closed or the wait is ended.
func holdShutdown(release <-chan struct{}, names ...string) func(context.Context, func([]string)) {
	return func(ctx context.Context, waiting func([]string)) {
		waiting(names)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
}

// waitDaemon calls WaitForShutdown and returns once it reports names, with
// what is closed when it returns.
func waitDaemon(t *testing.T, d *Daemon, want ...string) <-chan struct{} {
	t.Helper()
	reported, done := make(chan []string, 8), make(chan struct{})
	go func() {
		defer close(done)
		d.WaitForShutdown(t.Context(), func(names []string) { reported <- names })
	}()
	select {
	case names := <-reported:
		if !slices.Equal(names, want) {
			t.Fatalf("waiting for %v, want %v", names, want)
		}
	case <-done:
		t.Fatal("the wait returned without reporting anything")
	case <-time.After(10 * time.Second):
		t.Fatal("nothing reported")
	}
	return done
}

// eventually polls until ok, at most 10 s.
func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not within 10s")
		}
	}
}

func mustReturn(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not return")
	}
}

// D-119: the wait has no limit of its own and takes nothing from the budget
// of Stop. Meanwhile the control socket answers and status names what is
// waited for; a reload is refused.
func TestDaemonWaitForShutdown(t *testing.T) {
	h, fake := controlHarness(t)
	h.d.opts.Load = func() (*config.Config, []module.Instance, error) { return nil, nil, errors.New("not reached") }
	release := make(chan struct{})
	h.d.mods[0].mod.(*testModule).wait = holdShutdown(release, "backup", "report")
	status := func() (st api.Status, raw string) {
		t.Helper()
		resp := h.call(t, api.CoreStatus.Name, "")
		if resp.Error != nil {
			t.Fatal(resp.Error)
		}
		if err := json.Unmarshal(resp.Result, &st); err != nil {
			t.Fatal(err)
		}
		return st, string(resp.Result)
	}
	if _, raw := status(); strings.Contains(raw, "shutdown_waiting") {
		t.Errorf("shutdown_waiting before a shutdown: %s", raw)
	}
	done := waitDaemon(t, h.d, "backup", "report")
	fake.Advance(time.Hour) // shutdown_timeout is 8s
	if st, _ := status(); !slices.Equal(st.ShutdownWaiting, []string{"backup", "report"}) {
		t.Errorf("shutdown_waiting = %v", st.ShutdownWaiting)
	}
	if resp := h.call(t, api.CoreReload.Name, ""); resp.Error == nil || resp.Error.Code != api.CodeUnavailable {
		t.Errorf("reload during the wait: %+v", resp)
	}
	select {
	case <-done:
		t.Fatal("the wait ended by itself")
	default:
	}
	close(release)
	mustReturn(t, done)
	if _, raw := status(); strings.Contains(raw, "shutdown_waiting") {
		t.Errorf("shutdown_waiting after the wait: %s", raw)
	}
	if h.d.ShutdownTimeout() != 8*time.Second {
		t.Errorf("ShutdownTimeout() = %s", h.d.ShutdownTimeout())
	}
	_ = h.d.Stop(context.Background()) // unclean: "broken" failed to start
	if got := h.d.StopDeadline().Sub(fake.Now()); got != 8*time.Second {
		t.Errorf("Stop had %s after the wait, want its whole budget", got)
	}
}

// The wait neither waits for a reload in progress nor holds it: it reports
// and returns while the reload is held. That reload starts no module any
// more, and another one is refused without waiting for it.
func TestWaitForShutdownBesideAReload(t *testing.T) {
	h := newReloadHarnessWith(t, reconfigurable("alpha"), "", baseModules,
		map[string]string{"alpha/10.yaml": alphaV1, "beta/10.yaml": alphaV1})
	// A long budget first: nothing here is meant to end by a timeout.
	central, err := os.ReadFile(h.main)
	if err != nil {
		t.Fatal(err)
	}
	h.write(t, map[string]string{"sentinel.yaml": strings.Replace(string(central), "shutdown_timeout: 2s", "shutdown_timeout: 60s", 1)})
	if _, apiErr := h.reload(t); apiErr != nil {
		t.Fatal(apiErr)
	}
	alpha := h.instance("alpha", 0)
	held, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(held) })
	defer letGo()
	alpha.reconfBlock, alpha.wait = held, holdShutdown(release, "backup")
	h.write(t, map[string]string{"alpha/10.yaml": alphaV2, "beta/10.yaml": alphaV2})
	type outcome struct {
		res api.ReloadResult
		err *api.Error
	}
	reloaded := make(chan outcome, 1)
	go func() {
		res, err := h.d.Reload(context.Background(), audit.Actor{Kind: audit.ActorSignal})
		reloaded <- outcome{res, err}
	}()
	eventually(t, func() bool { return slices.Contains(h.rec.list(), "reconfigure alpha") })

	done := waitDaemon(t, h.d, "backup")
	if resp := h.call(t, "alpha.ping", ""); resp.Error != nil {
		t.Errorf("a module command during the wait: %+v", resp.Error)
	}
	refused := make(chan *api.Error, 1)
	go func() {
		_, err := h.d.Reload(context.Background(), audit.Actor{Kind: audit.ActorSignal})
		refused <- err
	}()
	select {
	case err := <-refused:
		if err == nil || err.Code != api.CodeUnavailable {
			t.Errorf("second reload: %+v", err)
		}
	case <-time.After(10 * time.Second): // the reload's budget is 2 minutes
		t.Error("the second reload waits for the first")
	}
	close(release)
	mustReturn(t, done)
	select {
	case o := <-reloaded:
		t.Fatalf("the reload ended while held: %+v", o)
	default:
	}
	letGo()
	o := <-reloaded
	if o.err != nil || !slices.Contains(o.res.Failed, "beta") {
		t.Errorf("reload: %+v %+v, want beta failed: not started", o.res, o.err)
	}
	starts := 0
	for _, c := range h.rec.list() {
		if c == "start beta" {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("beta started %d times: %v", starts, h.rec.list())
	}
}

// A module whose wait panics does not hold or break the shutdown; the
// panic is reported without its value.
func TestWaitForShutdownPanic(t *testing.T) {
	alpha := &testModule{name: "alpha", wait: func(context.Context, func([]string)) { panic(secret) }}
	h := newHarness(t, alpha)
	if err := h.d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.d.WaitForShutdown(context.Background(), func([]string) { t.Error("waiting called") })
	if err := h.d.Stop(context.Background()); err != nil {
		t.Errorf("Stop: %v", err)
	}
	errs := h.daemonErrors()
	if len(errs) != 1 || errs[0].Type != model.EventDaemonError || errs[0].Attributes["failure"] != "panic" {
		t.Errorf("daemon errors = %+v", errs)
	}
	if strings.Contains(h.logs.String(), secret) {
		t.Error("the panic value was logged")
	}
}

// Without a module that waits, or before a start, the call does nothing.
func TestWaitForShutdownWithoutWork(t *testing.T) {
	none := func([]string) { t.Error("waiting called") }
	h := newHarness(t, &testModule{name: "alpha"}, &testModule{name: "down", startErr: errors.New("no"),
		wait: func(context.Context, func([]string)) { t.Error("a module that is not running was asked") }})
	h.d.WaitForShutdown(t.Context(), none)
	if h.d.isStopping() {
		t.Error("a call before the start refuses every reload")
	}
	if err := h.d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.d.WaitForShutdown(t.Context(), none)
	_ = h.d.Stop(context.Background()) // unclean: "down" failed to start
}

// A reload that replaces a module stops the old instance without asking it
// to wait (D-119, second look R6).
func TestReloadDoesNotAskToWait(t *testing.T) {
	h := newReloadHarnessWith(t, reconfigurable("alpha"), "", baseModules,
		map[string]string{"alpha/10.yaml": alphaV1, "beta/10.yaml": alphaV1})
	h.instance("beta", 0).wait = func(context.Context, func([]string)) { t.Error("asked to wait") }
	h.write(t, map[string]string{"beta/10.yaml": alphaV2})
	if _, apiErr := h.reload(t); apiErr != nil {
		t.Fatal(apiErr)
	}
	if !slices.Contains(h.rec.list(), "stop beta") {
		t.Errorf("beta was not replaced: %v", h.rec.list())
	}
}

// Only WaitForShutdown asks a module to wait, not Stop.
func TestStopDoesNotAskToWait(t *testing.T) {
	h := newHarness(t, &testModule{name: "alpha", wait: func(context.Context, func([]string)) { t.Error("asked to wait") }})
	if err := h.d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.d.Stop(context.Background()); err != nil {
		t.Error(err)
	}
}
