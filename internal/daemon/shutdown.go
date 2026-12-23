package daemon

import (
	"context"
	"slices"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
)

// WaitForShutdown lets the running modules end the work a shutdown must not
// interrupt (module.ShutdownWaiter, D-119). Call it once Start has
// returned, before Stop, whose budget begins only then. Meanwhile sentineld
// goes on working and its control socket answers; reloads are refused from
// now on, and one in progress starts no more modules. It does not wait for
// that reload: a module it stops is not waited for. waiting gets the names
// of what is waited for each time they change; core.status shows them. It
// returns when nothing is left or ctx ends.
//
// The modules are asked one after the other: only the supervisor waits.
func (d *Daemon) WaitForShutdown(ctx context.Context, waiting func(names []string)) {
	if !d.started || d.stopped { // as Stop
		return
	}
	d.mu.Lock()
	d.stopping = true
	d.mu.Unlock()
	report := func(names []string) {
		d.setShutdownWaiting(slices.Clone(names))
		waiting(names)
	}
	defer d.setShutdownWaiting(nil)
	for _, m := range d.runs() {
		w, ok := m.mod.(module.ShutdownWaiter)
		if !ok || d.moduleState(m) != ModuleRunning {
			continue
		}
		d.waitForModule(ctx, m, w, report)
	}
}

// waitForModule asks one module, recovering a panic: a module that breaks
// must not keep sentineld from stopping.
func (d *Daemon) waitForModule(ctx context.Context, m *moduleRun, w module.ShutdownWaiter, waiting func([]string)) {
	defer func() {
		if recover() != nil {
			d.report(m.name, "shutdown wait", 0, &panicError{frames: panicFrames()})
		}
	}()
	w.WaitForShutdown(ctx, waiting)
}

func (d *Daemon) setShutdownWaiting(names []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shutdownWaiting = names
}

// isStopping reports whether a shutdown has begun, its wait included.
func (d *Daemon) isStopping() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopping
}

// ShutdownTimeout is daemon.shutdown_timeout as it is now, the budget Stop
// would have; a reload may change it.
func (d *Daemon) ShutdownTimeout() time.Duration { return d.config().Daemon.ShutdownTimeout.Std() }
