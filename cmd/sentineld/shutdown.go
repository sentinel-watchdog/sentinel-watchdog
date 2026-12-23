package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/sdnotify"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
)

// How a shutdown that waits for jobs keeps systemd from ending sentineld
// (D-119). Each grant covers the shutdown that follows the wait and
// grantMargin beyond it, so that a few lost ones do no harm; when systemd
// takes none for grantLost, the wait ends while the last one still covers a
// normal shutdown. Before the first is taken only the unit's own
// TimeoutStopSec= holds (45s, 15s more than the default shutdown_timeout):
// the wait ends firstGrantLost after the stop signal, which leaves a few
// seconds for sends that systemd refuses slowly.
const (
	grantMargin    = 60 * time.Second
	grantEvery     = 20 * time.Second
	grantRetry     = 5 * time.Second // after one systemd did not take
	grantLost      = 40 * time.Second
	firstGrantLost = 10 * time.Second
)

// stopSignals decides what SIGTERM and SIGINT do, from the start of the
// process to its end: the first asks for the stop; a later one ends the wait
// for jobs if one is on, and otherwise the process at once, even while
// modules start or stop.
type stopSignals struct {
	mu      sync.Mutex
	endWait func() bool // set once the shutdown waits for jobs; false: they have ended
}

// handle takes the signals until sigs is closed. stop asks for the stop;
// kill ends the process.
func (s *stopSignals) handle(sigs <-chan os.Signal, stop func(), kill func(os.Signal)) {
	if _, ok := <-sigs; !ok {
		return
	}
	stop()
	for sig := range sigs {
		if !s.interruptWait() {
			kill(sig)
		}
	}
}

// waitWith makes the next signal call end, which reports whether there was
// still a wait to end.
func (s *stopSignals) waitWith(end func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endWait = end
}

// interruptWait ends the wait, once; false when none is on.
func (s *stopSignals) interruptWait() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	end := s.endWait
	s.endWait = nil
	return end != nil && end()
}

// killSelf ends the process as sig does by default, so that whoever started
// it sees which signal ended it.
func killSelf(sig os.Signal) {
	signal.Reset(sig)
	if s, ok := sig.(syscall.Signal); ok {
		_ = syscall.Kill(os.Getpid(), s) // it cannot fail for our own pid
	}
}

// shutdownWait is the part of a shutdown that lets jobs end (D-119): it
// reports what it waits for to the log and to systemd, and keeps asking
// systemd for time.
type shutdownWait struct {
	clock   clock.Clock
	logger  *slog.Logger
	signals *stopSignals
	// send tells systemd states; an error means it did not take them.
	send func(states ...string) error
	// budget is the time the shutdown after the wait may take, now.
	budget func() time.Duration
	// asked is when the first stop signal came: from then on the time of the
	// unit's TimeoutStopSec= runs, also while the start is cut short.
	asked time.Time
}

// run calls wait (Daemon.WaitForShutdown) and returns when it does. While
// wait reports nothing, nothing is sent and a signal ends the process.
func (w shutdownWait) run(wait func(ctx context.Context, waiting func(names []string))) {
	ctx, end := context.WithCancel(context.Background())
	defer end()
	changes, done := make(chan []string), make(chan struct{})
	go func() {
		defer close(done)
		wait(ctx, func(names []string) {
			select {
			case changes <- names:
			case <-ctx.Done():
			}
		})
	}()
	select {
	case <-done:
		return
	case names := <-changes:
		w.signals.waitWith(func() bool {
			select {
			case <-done: // a signal from now on ends the process
				return false
			default:
			}
			w.logger.Warn("a second signal ends the wait: the jobs still running are stopped")
			end()
			return true
		})
		w.follow(names, changes, done, end)
	}
	w.grant() // the shutdown that follows has its whole budget, whatever became of the others
}

// follow reports names and each change of them, and renews the grant, until
// done is closed; it calls end when systemd takes no grant.
func (w shutdownWait) follow(names []string, changes <-chan []string, done <-chan struct{}, end func()) {
	var untold []string // what systemd has not taken yet, sent again with the next grant
	announce := func(names []string) { untold = []string{sdnotify.Stopping, w.waitingFor(names)} }
	limit, last := firstGrantLost, w.asked
	renew := func() time.Duration { // sends a grant, ends the wait after too many lost ones, returns when to try again
		if w.grant(untold...) {
			untold, limit, last = nil, grantLost, w.clock.Now()
			return grantEvery
		}
		if left := limit - w.clock.Now().Sub(last); left > 0 {
			return min(left, grantRetry)
		}
		w.logger.Error("systemd does not take the requests for more time: the jobs still running are stopped")
		end()
		return grantRetry
	}
	announce(names)
	timer := w.clock.NewTimer(renew())
	defer func() { timer.Stop() }()
	for {
		select {
		case <-done:
			return
		case names := <-changes:
			announce(names)
			if w.tell(untold...) {
				untold = nil
			}
		case <-timer.C():
			timer = w.clock.NewTimer(renew())
		}
	}
}

// waitingFor logs the jobs waited for and returns them as a status, the
// count first: a long list is cut.
func (w shutdownWait) waitingFor(names []string) string {
	w.logger.Info("waiting for jobs to end before stopping (on_shutdown: wait); a second SIGTERM or SIGINT stops them", "jobs", names)
	jobs := "1 job"
	if len(names) != 1 {
		jobs = fmt.Sprintf("%d jobs", len(names))
	}
	return sdnotify.Status("waiting for " + jobs + " to end before stopping: " + strings.Join(names, ", "))
}

// grant asks systemd for the time of a whole shutdown and the margin from
// now on, beside other states, and reports whether it took them.
func (w shutdownWait) grant(states ...string) bool {
	return w.tell(append(states, sdnotify.ExtendTimeout(w.budget()+grantMargin))...)
}

func (w shutdownWait) tell(states ...string) bool {
	if err := w.send(states...); err != nil {
		w.logger.Warn("systemd notification failed", "error", err)
		return false
	}
	return true
}

// reloadOnHangup reloads the configuration at each SIGHUP until hup is
// closed; once ctx has ended, sentineld is stopping and a SIGHUP is only
// logged. A stop signal cancels a reload in progress (ctx); nobody waits for
// this goroutine, since Daemon.Stop waits for that reload within its budget.
func reloadOnHangup(ctx context.Context, hup <-chan os.Signal, logger *slog.Logger, reload func(context.Context) *api.Error) {
	for range hup {
		if ctx.Err() != nil {
			logger.Warn("SIGHUP ignored: sentineld is stopping")
			continue
		}
		if apiErr := reload(ctx); apiErr != nil {
			logger.Error("reload on SIGHUP failed", "code", apiErr.Code, "error", apiErr.Message)
		}
	}
}
