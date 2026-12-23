package supervisor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/executor"
)

var _ module.ShutdownWaiter = (*instance)(nil)

const waitKey = ", on_shutdown: wait"

// shutdownWaiting is a WaitForShutdown in progress.
type shutdownWaiting struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu    sync.Mutex
	names [][]string // each call of waiting
}

// waitForShutdown calls WaitForShutdown in its own goroutine and lets it
// begin.
func waitForShutdown(t *testing.T, in *instance) *shutdownWaiting {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	w := &shutdownWaiting{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		in.WaitForShutdown(ctx, func(names []string) {
			w.mu.Lock()
			w.names = append(w.names, slices.Clone(names))
			w.mu.Unlock()
		})
	}()
	synctest.Wait()
	return w
}

func (w *shutdownWaiting) returned() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *shutdownWaiting) announced() [][]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.names)
}

func equalNames(a, b [][]string) bool { return slices.EqualFunc(a, b, slices.Equal) }

// D-119: the shutdown waits for the active runs of wait jobs, naming the
// ones left; meanwhile nothing is stopped and services go on, but no job
// has a new run.
func TestWaitForShutdownWaitsForItsJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		body := workerService + "  - {name: web, url: \"https://web.example/\", check_interval: 30s}\n" + "jobs:\n" + jobDef("b", "* * * * *", "b", waitKey) + jobDef("a", "* * * * *", "a", waitKey) +
			jobDef("s", "* * * * *", "s", "") + jobDef("later", "2 * * * *", "later", waitKey)
		in := mustConfigureProcs(t, map[string]string{"sentinel.yaml": jobsCentral, "supervisor/a.yaml": body}, l)
		r := start(t, in, "")
		defer r.stop(t)
		tick(time.Minute)
		if n := l.launches(); n != 4 {
			t.Fatalf("%d launches, want the service and three jobs", n)
		}
		w := waitForShutdown(t, in)
		if got := w.announced(); !equalNames(got, [][]string{{"a", "b"}}) || w.returned() {
			t.Fatalf("waiting for %v, returned %v", got, w.returned())
		}
		l.proc(launchesOf(l, "--token")[0]).end(executor.Exit{Code: 1}, nil) // the service crashes
		web := in.services[slices.IndexFunc(in.services, func(s *service) bool { return s.def.Name == "web" })].checker.(*fake)
		checks := web.count()
		tick(5 * time.Minute)
		if n := web.count() - checks; n < 5 {
			t.Errorf("%d checks of web in 5 minutes of the wait", n)
		}
		if n := len(launchesOf(l, "--token")); n != 2 {
			t.Errorf("the crashed service has %d launches during the wait, want 2", n)
		}
		if n := l.launches(); n != 5 {
			t.Errorf("%d launches, want no new run of any job", n)
		}
		l.proc(launchesOf(l, "a")[0]).end(executor.Exit{}, nil)
		synctest.Wait()
		if got := w.announced(); !equalNames(got, [][]string{{"a", "b"}, {"b"}}) || w.returned() {
			t.Fatalf("after one ended: waiting for %v, returned %v", got, w.returned())
		}
		for i := range l.launches() {
			if calls := l.proc(i).stopCalls(); len(calls) != 0 {
				t.Errorf("launch %d was stopped during the wait: %+v", i, calls)
			}
		}
		l.proc(launchesOf(l, "b")[0]).end(executor.Exit{}, nil)
		synctest.Wait()
		if !w.returned() {
			t.Fatal("still waiting with no wait run left")
		}
		evs := eventsOf(r.drain(), EventJobSucceeded)
		if len(evs) != 2 {
			t.Errorf("job_succeeded: %+v", evs)
		}
	})
}

// D-119: slots that pass during the wait follow missed_runs at the next
// start, as when sentineld was not running.
func TestWaitForShutdownSlotsAreMissed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		body := jobFile(jobDef("w", "* * * * *", "w", waitKey), jobDef("skip", "5 * * * *", "skip", ""),
			jobDef("once", "5 * * * *", "once", runOnceKey))
		r := start(t, configureJobs(t, body, l), "")
		tick(time.Minute)
		w := waitForShutdown(t, r.in)
		tick(10 * time.Minute) // 00:11, past the slot of both
		l.proc(0).end(executor.Exit{}, nil)
		synctest.Wait()
		if !w.returned() || l.launches() != 1 {
			t.Fatalf("returned %v, %d launches", w.returned(), l.launches())
		}
		r.stop(t)

		r2 := start(t, configureJobs(t, body, l), r.stateDir)
		defer r2.stop(t)
		synctest.Wait()
		if n := len(launchesOf(l, "once")); n != 1 {
			t.Errorf("run_once launched %d times after the restart, want its catch-up", n)
		}
		if n := len(launchesOf(l, "skip")); n != 0 {
			t.Errorf("skip launched %d times for a slot it missed", n)
		}
		if st := readFileState(t, r.stateDir).Jobs["skip"]; st.Missed != 1 {
			t.Errorf("skip: missed %d, want 1", st.Missed)
		}
	})
}

// Without a run or a job to wait for, the call returns at once and leaves
// the module as it was: its jobs still run.
func TestWaitForShutdownNothingToWaitFor(t *testing.T) {
	stopJob := jobDef("s", "* * * * *", "s", "")
	for _, tt := range []struct {
		name, central, body string
		launches            int
	}{
		{"no wait job", jobsCentral, jobFile(stopJob), 2},
		{"wait job disabled", jobsCentral, jobFile(stopJob, jobDef("w", "* * * * *", "w", waitKey+", enabled: false")), 2},
		{"programs not armed", strings.Replace(jobsCentral, "processes: true", "processes: false", 1),
			jobFile(jobDef("w", "* * * * *", "w", waitKey)), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &fakeLauncher{}
				in := mustConfigureProcs(t, map[string]string{"sentinel.yaml": tt.central, "supervisor/a.yaml": tt.body}, l)
				r := start(t, in, "")
				defer r.stop(t)
				tick(time.Minute)
				w := waitForShutdown(t, in)
				if !w.returned() || len(w.announced()) != 0 {
					t.Fatalf("returned %v, announced %v", w.returned(), w.announced())
				}
				if l.launches() > 0 {
					l.proc(0).end(executor.Exit{}, nil)
				}
				tick(time.Minute)
				if n := l.launches(); n != tt.launches {
					t.Errorf("%d launches after the call, want %d", n, tt.launches)
				}
			})
		})
	}
}

// A wait job with no active run is not waited for, and does not run again.
func TestWaitForShutdownIdleJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		r := start(t, configureJobs(t, jobFile(jobDef("w", "* * * * *", "w", waitKey)), l), "")
		defer r.stop(t)
		synctest.Wait()
		w := waitForShutdown(t, r.in)
		if !w.returned() || len(w.announced()) != 0 {
			t.Fatalf("returned %v, announced %v", w.returned(), w.announced())
		}
		tick(3 * time.Minute)
		if n := l.launches(); n != 0 {
			t.Errorf("%d launches after the wait", n)
		}
	})
}

// A launch on its way when the wait begins is kept and waited for; one
// that takes longer than the wait gives the loops is stopped when it
// completes.
func TestWaitForShutdownLaunchInProgress(t *testing.T) {
	for _, tt := range []struct {
		name  string
		after time.Duration
		kept  bool
	}{{"soon", time.Second, true}, {"too late", 30 * time.Second, false}} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				l := &fakeLauncher{gate: gate}
				r := start(t, configureJobs(t, jobFile(jobDef("w", "* * * * *", "w", waitKey)), l), "")
				defer r.stop(t)
				tick(time.Minute) // the launch is held at the gate
				began := time.Now()
				w := waitForShutdown(t, r.in)
				if len(w.announced()) != 0 || w.returned() {
					t.Fatalf("announced %v, returned %v before the launch", w.announced(), w.returned())
				}
				if !tt.kept {
					<-w.done
					if d := time.Since(began); d != 5*time.Second {
						t.Errorf("returned after %s, want 5s", d)
					}
				}
				tick(tt.after - time.Since(began))
				close(gate)
				synctest.Wait()
				p := l.proc(0)
				if !tt.kept {
					if calls := p.stopCalls(); len(calls) != 1 || calls[0].sig != syscall.SIGTERM {
						t.Errorf("the late run's stops: %+v", calls)
					}
					if evs := eventsOf(r.drain(), EventJobFailed); len(evs) != 1 || evs[0].Attributes["failure"] != failureCanceled {
						t.Errorf("events = %+v", evs)
					}
					return
				}
				if got := w.announced(); !equalNames(got, [][]string{{"w"}}) || w.returned() || len(p.stopCalls()) != 0 {
					t.Fatalf("announced %v, returned %v, stops %+v", got, w.returned(), p.stopCalls())
				}
				p.end(executor.Exit{}, nil)
				synctest.Wait()
				if evs := eventsOf(r.drain(), EventJobSucceeded); !w.returned() || len(evs) != 1 {
					t.Errorf("returned %v, events %+v", w.returned(), evs)
				}
			})
		})
	}
}

// Brief B-095, decision 3: a run is waited for at most its own timeout and
// what its stop may take, from now when it is already being stopped; a run
// that passes its timeout during the wait is timed_out, not canceled.
func TestWaitForShutdownBounds(t *testing.T) {
	const (
		timeout   = 10 * time.Minute
		stopMost  = 25200 * time.Millisecond // stop_timeout 10s, 2 * 100ms, cleanup 5s, slack 10s
		untilWait = 2 * time.Minute          // from the launch to the wait
	)
	job := func(extra string) string { return jobFile(jobDef("w", "* * * * *", "w", waitKey+extra)) }
	unkillable := func(l *fakeLauncher) { setUnkillable(l.proc(0)) }
	for _, tt := range []struct {
		name, body string
		setup      func(l *fakeLauncher)
		want       time.Duration
		result     string // the event type of the run's end, "" while it goes on
	}{
		{"ends at its timeout", job(", timeout: 10m"), func(*fakeLauncher) {}, timeout - untilWait, "job_timeout"},
		{"never ends", job(", timeout: 10m"), unkillable, timeout - untilWait + stopMost, ""},
		{"already timed out", job(", timeout: 119s"), unkillable, stopMost, ""},
		{"being replaced", job(", timeout: 10m, concurrency_policy: replace"), unkillable, stopMost, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &fakeLauncher{}
				r := start(t, configureJobs(t, tt.body, l), "")
				defer r.stop(t)
				tick(time.Minute)
				tt.setup(l)
				defer func() { l.proc(0).end(executor.Exit{Code: -1, Signal: "SIGKILL"}, nil); synctest.Wait() }()
				tick(untilWait)
				began := time.Now()
				w := waitForShutdown(t, r.in)
				if w.returned() {
					t.Fatal("did not wait")
				}
				<-w.done
				synctest.Wait()
				if d := time.Since(began); d != tt.want {
					t.Errorf("waited %s, want %s", d, tt.want)
				}
				var ends []string
				for _, e := range r.drain() {
					ends = append(ends, string(e.Type))
				}
				if got := strings.Join(ends, ","); got != tt.result {
					t.Errorf("events %q, want %q", got, tt.result)
				}
				if n := l.launches(); n != 1 {
					t.Errorf("%d launches", n)
				}
			})
		})
	}
}

// Review of D-119 (codex R3, agy R1, risk R3): a run that a reload in
// progress stops during the wait is waited for as one already being
// stopped, not for what was left of its timeout.
func TestWaitForShutdownRunStoppedMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		body := jobFile(jobDef("w", "* * * * *", "w", waitKey+", timeout: 10m"))
		r := start(t, configureJobs(t, body, l), "")
		defer r.stop(t)
		tick(time.Minute)
		setUnkillable(l.proc(0))
		defer func() { l.proc(0).end(executor.Exit{Code: -1, Signal: "SIGKILL"}, nil); synctest.Wait() }()
		w := waitForShutdown(t, r.in)
		tick(time.Minute)
		began := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_ = reconfigureTo(t, ctx, r, l, map[string]string{ // it gives up: the run survives its SIGKILL
			"sentinel.yaml": strings.Replace(jobsCentral, "processes: true", "processes: false", 1), "supervisor/a.yaml": body})
		<-w.done
		if d := time.Since(began); d != 25200*time.Millisecond {
			t.Errorf("waited %s from the stop, want 25.2s: stop_timeout 10s, 2 * 100ms, cleanup 5s, slack 10s", d)
		}
	})
}

// The active runs are named at once, also while a launch on its way holds
// a job's loop: systemd must be asked for time from the start.
func TestWaitForShutdownNamesBeforeALaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		r := start(t, configureJobs(t, jobFile(jobDef("a", "1 * * * *", "a", waitKey), jobDef("b", "2 * * * *", "b", waitKey)), l), "")
		defer r.stop(t)
		tick(time.Minute)
		gate := make(chan struct{})
		l.mu.Lock()
		l.gate = gate
		l.mu.Unlock()
		tick(time.Minute) // the launch of b is held
		w := waitForShutdown(t, r.in)
		if got := w.announced(); !equalNames(got, [][]string{{"a"}}) {
			t.Errorf("announced %v while the launch is held, want a", got)
		}
		close(gate)
		synctest.Wait()
		if got := w.announced(); !equalNames(got, [][]string{{"a"}, {"a", "b"}}) || w.returned() {
			t.Errorf("announced %v, returned %v", got, w.returned())
		}
	})
}

// Two runs of one job: its name once, and nothing new when one of them ends.
func TestWaitForShutdownOverlappingRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		r := start(t, configureJobs(t, jobFile(jobDef("a", "* * * * *", "a", waitKey+", concurrency_policy: allow")), l), "")
		defer r.stop(t)
		tick(time.Minute)
		tick(time.Minute)
		w := waitForShutdown(t, r.in)
		l.proc(0).end(executor.Exit{}, nil)
		synctest.Wait()
		if got := w.announced(); l.launches() != 2 || !equalNames(got, [][]string{{"a"}}) || w.returned() {
			t.Fatalf("%d launches, announced %v, returned %v", l.launches(), got, w.returned())
		}
		l.proc(1).end(executor.Exit{}, nil)
		synctest.Wait()
		if !w.returned() {
			t.Error("still waiting")
		}
	})
}

// A reload in progress goes on during the wait: a job it changes launches
// nothing before the next start.
func TestReloadedJobDuringTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		body := func(arg string) string {
			return jobFile(jobDef("w", "1 * * * *", "w", waitKey), jobDef("b", "*/2 * * * *", arg, ""))
		}
		r := start(t, configureJobs(t, body("b1"), l), "")
		defer r.stop(t)
		tick(time.Minute)
		w := waitForShutdown(t, r.in)
		if err := reloadJobs(t, r, l, jobsCentral, body("b2")); err != nil {
			t.Fatal(err)
		}
		tick(5 * time.Minute)
		if n := l.launches(); n != 1 || w.returned() {
			t.Errorf("%d launches, want only w; returned %v", n, w.returned())
		}
	})
}

// An operator who ends the wait: it returns at once, the run untouched;
// Stop then stops the run as it does without the key.
func TestWaitForShutdownEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		r := start(t, configureJobs(t, jobFile(jobDef("w", "* * * * *", "w", waitKey+", stop_signal: INT")), l), "")
		tick(time.Minute)
		w := waitForShutdown(t, r.in)
		tick(time.Minute)
		if w.returned() {
			t.Fatal("returned with a run active")
		}
		w.cancel()
		synctest.Wait()
		if calls := l.proc(0).stopCalls(); !w.returned() || len(calls) != 0 {
			t.Fatalf("returned %v, stops %+v", w.returned(), calls)
		}
		r.stop(t)
		if calls := l.proc(0).stopCalls(); len(calls) != 1 || calls[0].sig != syscall.SIGINT {
			t.Errorf("stops = %+v", calls)
		}
		if evs := eventsOf(r.drain(), EventJobFailed); len(evs) != 1 || evs[0].Attributes["failure"] != failureCanceled {
			t.Errorf("events = %+v", evs)
		}
	})
}

// A reload changes on_shutdown for the next run: the active one keeps the
// value it was launched with, and the job its counters and watermark.
func TestJobOnShutdownReload(t *testing.T) {
	for _, tt := range []struct {
		name, from, to string
		next           bool // wait during the next run, not the one active at the reload
		waits          bool
	}{
		{"stop to wait", "", waitKey, false, false},
		{"stop to wait, next run", "", waitKey, true, true},
		{"wait to stop", waitKey, "", false, true},
		{"wait to stop, next run", waitKey, "", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &fakeLauncher{}
				job := func(key string) string { return jobFile(jobDef("a", "* * * * *", "a", dayTimeout+key)) }
				r := start(t, configureJobs(t, job(tt.from), l), "")
				defer r.stop(t)
				tick(time.Minute)
				l.proc(0).end(executor.Exit{}, nil)
				tick(time.Minute) // the second run is active
				before := readFileState(t, r.stateDir).Jobs["a"]
				if err := reloadJobs(t, r, l, jobsCentral, job(tt.to)); err != nil {
					t.Fatal(err)
				}
				after := readFileState(t, r.stateDir).Jobs["a"]
				if before.Runs != 2 || after.Runs != 2 || after.Succeeded != 1 || !after.Through.Equal(before.Through) {
					t.Errorf("state before %+v, after %+v", before, after)
				}
				if got := r.in.jobByName["a"].def.OnShutdown == shutdownWait; got != (tt.to == waitKey) {
					t.Errorf("the reload was not taken: %+v", r.in.jobByName["a"].def)
				}
				run := 1
				if tt.next { // the run launched after the reload
					l.proc(1).end(executor.Exit{}, nil)
					tick(time.Minute)
					run = 2
				}
				w := waitForShutdown(t, r.in)
				if got := len(w.announced()) == 1 && !w.returned(); got != tt.waits {
					t.Errorf("waits %v, want %v (announced %v)", got, tt.waits, w.announced())
				}
				l.proc(run).end(executor.Exit{}, nil)
				synctest.Wait()
				if !w.returned() {
					t.Error("still waiting")
				}
			})
		})
	}
}

// Brief B-095, decision 9: only the shutdown waits. A reload that disarms
// programs stops the runs, before the wait or during it, and the module's
// Stop (a module disabled or restarted by a reload) does too.
func TestOnlyTheShutdownWaits(t *testing.T) {
	disarmed := strings.Replace(jobsCentral, "processes: true", "processes: false", 1)
	body := jobFile(jobDef("w", "* * * * *", "w", waitKey))
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("processes false, during the wait %v", during), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &fakeLauncher{}
				r := start(t, configureJobs(t, body, l), "")
				defer r.stop(t)
				tick(time.Minute)
				var w *shutdownWaiting
				if during {
					w = waitForShutdown(t, r.in)
				}
				if err := reloadJobs(t, r, l, disarmed, body); err != nil {
					t.Fatal(err)
				}
				if calls := l.proc(0).stopCalls(); len(calls) != 1 {
					t.Errorf("stops = %+v", calls)
				}
				if !during {
					w = waitForShutdown(t, r.in)
				}
				synctest.Wait()
				if !w.returned() {
					t.Error("still waiting")
				}
			})
		})
	}
	t.Run("module stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := &fakeLauncher{}
			r := start(t, configureJobs(t, body, l), "")
			tick(time.Minute)
			began := time.Now()
			r.stop(t)
			if calls := l.proc(0).stopCalls(); len(calls) != 1 || time.Since(began) != 0 {
				t.Errorf("stops %+v after %s", calls, time.Since(began))
			}
		})
	})
}

// An operator may enable a job during the wait: it is saved, and runs from
// the next start.
func TestEnableDuringTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLauncher{}
		body := jobFile(jobDef("w", "* * * * *", "w", waitKey), jobDef("a", "* * * * *", "a", ""))
		r := start(t, configureJobs(t, body, l), "")
		actOK(t, r.in, "a", actDisable)
		tick(time.Minute)
		w := waitForShutdown(t, r.in)
		if out := actOK(t, r.in, "a", actEnable); !out.Changed {
			t.Errorf("enable = %+v", out)
		}
		if st := readFileState(t, r.stateDir).Jobs["a"]; st.Disabled {
			t.Errorf("state = %+v", st)
		}
		tick(3 * time.Minute)
		if n := len(launchesOf(l, "a")); n != 0 || w.returned() {
			t.Errorf("%d launches during the wait, returned %v", n, w.returned())
		}
		l.proc(0).end(executor.Exit{}, nil)
		synctest.Wait()
		r.stop(t)
		r2 := start(t, configureJobs(t, body, l), r.stateDir)
		defer r2.stop(t)
		tick(time.Minute)
		if n := len(launchesOf(l, "a")); n != 1 {
			t.Errorf("%d launches after the restart, want 1", n)
		}
	})
}
