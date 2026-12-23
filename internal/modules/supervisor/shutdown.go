package supervisor

import (
	"context"
	"maps"
	"slices"
	"time"
)

// WaitForShutdown implements module.ShutdownWaiter (D-119): it waits for
// the active runs of the jobs with on_shutdown: wait. A run keeps the
// definition it was launched with, so a reload does not change whether it
// is waited for. The loops of all jobs end first, so no new run starts, and
// a slot that passes meanwhile follows missed_runs at the next start; a
// launch on its way is kept, and waited for if its job says so. Services,
// checks and the other runs go on until Stop.
func (in *instance) WaitForShutdown(ctx context.Context, waiting func(names []string)) {
	in.mu.Lock()
	if !in.mayWaitLocked() {
		in.mu.Unlock()
		return
	}
	in.endJobLoops()
	loops := in.jobLoopsLocked()
	active := in.waitRunsLocked()
	in.mu.Unlock()
	names := namesOf(active)
	if len(names) > 0 { // before the loops: one may take a while to end
		waiting(names)
	}
	in.waitJobLoops(ctx, loops)

	in.mu.Lock()
	in.waitCollected = true // a launch still on its way stops itself
	runs := in.waitRunsLocked()
	in.mu.Unlock()
	ended := make(chan *jobRun, len(runs)) // buffered: no waitRun is left behind
	for _, r := range runs {
		go func() {
			in.waitRun(ctx, r)
			ended <- r
		}()
	}
	for len(runs) > 0 {
		if left := namesOf(runs); ctx.Err() == nil && !slices.Equal(left, names) {
			names = left
			waiting(names)
		}
		r := <-ended // every waitRun returns: its run ends, its bound passes or ctx ends
		runs = slices.DeleteFunc(runs, func(o *jobRun) bool { return o == r })
	}
}

// mayWaitLocked reports whether a shutdown has something to wait for: a run
// of a wait job, or such a job whose loop may be launching one. The caller
// holds in.mu.
func (in *instance) mayWaitLocked() bool {
	return len(in.waitRunsLocked()) > 0 || slices.ContainsFunc(in.jobs, func(j *job) bool {
		return j.def.OnShutdown == shutdownWait && j.runnable(in.processes)
	})
}

// waitRunsLocked returns the active runs a shutdown waits for; the caller
// holds in.mu.
func (in *instance) waitRunsLocked() []*jobRun {
	return slices.DeleteFunc(slices.Collect(maps.Values(in.runs)), func(r *jobRun) bool {
		return r.def.OnShutdown != shutdownWait
	})
}

// namesOf returns the names of the jobs of runs, sorted, once each.
func namesOf(runs []*jobRun) []string {
	names := make([]string, 0, len(runs))
	for _, r := range runs {
		names = append(names, r.def.Name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// jobLoopsWait bounds the wait for the job loops at a shutdown. It comes
// before systemd is asked for time when no run is active yet, so it must
// stay well within the unit's TimeoutStopSec=.
const jobLoopsWait = 5 * time.Second

// waitJobLoops waits for the loops to end, at most jobLoopsWait: one may
// be held by an audit write or a launch, and must not hold the shutdown.
func (in *instance) waitJobLoops(ctx context.Context, loops []<-chan struct{}) {
	timer := in.rt.Clock.NewTimer(jobLoopsWait)
	defer timer.Stop()
	for _, done := range loops {
		select {
		case <-done:
		case <-timer.C():
			in.log.Warn("supervisor does not wait for a job's loop any longer; a run it still launches is stopped")
			return
		case <-ctx.Done():
			return
		}
	}
}

// waitRun waits until r ends or ctx ends, at most what is left of r's
// timeout and then what its stop may take. Once a stop is asked for, before
// the wait or during it (a reload in progress), only the latter counts. The
// bound matters only for a process that does not end even with SIGKILL.
func (in *instance) waitRun(ctx context.Context, r *jobRun) {
	timeout := in.rt.Clock.NewTimer(r.started.Add(r.def.Timeout).Sub(in.rt.Clock.Now()))
	defer timeout.Stop()
	select {
	case <-r.done:
		return
	case <-ctx.Done():
		return
	case <-timeout.C():
	case <-r.stop:
	}
	stop := in.rt.Clock.NewTimer(stopAllowance(r))
	defer stop.Stop()
	select {
	case <-r.done:
	case <-ctx.Done():
	case <-stop.C():
		in.log.Error("supervisor does not wait for the job any longer: it did not end when stopped", "job", r.def.Name, "run_id", r.id)
	}
}

// stopAllowance is the most the stop of r may take: its stop_timeout, its
// group's cleanup and the saves of its end.
func stopAllowance(r *jobRun) time.Duration {
	return r.def.Program.StopTimeout + 2*killWait + cleanupTimeout + replaceSlack
}
