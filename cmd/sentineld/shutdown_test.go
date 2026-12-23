package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/daemon"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/sdnotify"
)

// waitRig runs a shutdownWait on the fake time of a synctest bubble and
// records what systemd is told, with the time since the start.
type waitRig struct {
	shutdownWait
	began   time.Time
	timeout atomic.Int64 // daemon.shutdown_timeout, a time.Duration
	sent    []sentAt
	fail    func(at time.Duration) bool // whether systemd refuses a message
}

type sentAt struct {
	at     time.Duration
	states string
}

func newWaitRig() *waitRig {
	r := &waitRig{began: time.Now(), fail: func(time.Duration) bool { return false }}
	r.timeout.Store(int64(30 * time.Second))
	r.shutdownWait = shutdownWait{clock: clock.Real(), asked: r.began, logger: slog.New(slog.DiscardHandler), signals: &stopSignals{},
		budget: func() time.Duration { return time.Duration(r.timeout.Load()) },
		send: func(states ...string) error {
			at := time.Since(r.began)
			if r.fail(at) {
				return errors.New("refused")
			}
			r.sent = append(r.sent, sentAt{at, strings.Join(states, "\n")})
			return nil
		}}
	return r
}

// D-119: systemd learns at once that sentineld stops, what it waits for and
// how long it may take; the grant is renewed every 20s with the
// shutdown_timeout of the moment, and once more for the shutdown itself.
func TestShutdownWaitGrants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newWaitRig()
		time.AfterFunc(30*time.Second, func() { r.timeout.Store(int64(45 * time.Second)) }) // a reload in progress raises it
		r.run(func(_ context.Context, waiting func([]string)) {
			waiting([]string{"backup", "report"})
			time.Sleep(10 * time.Second)
			waiting([]string{"backup"})
			time.Sleep(40 * time.Second)
		})
		time.Sleep(time.Hour)
		want := []sentAt{
			{0, "STOPPING=1\nSTATUS=waiting for 2 jobs to end before stopping: backup, report\nEXTEND_TIMEOUT_USEC=90000000"},
			{10 * time.Second, "STOPPING=1\nSTATUS=waiting for 1 job to end before stopping: backup"},
			{20 * time.Second, "EXTEND_TIMEOUT_USEC=90000000"},
			{40 * time.Second, "EXTEND_TIMEOUT_USEC=105000000"},
			{50 * time.Second, "EXTEND_TIMEOUT_USEC=105000000"},
		}
		if !slices.Equal(r.sent, want) {
			t.Errorf("sent %+v\nwant %+v", r.sent, want)
		}
	})
}

// With nothing to wait for systemd is told nothing: the shutdown is the one
// of a sentineld without wait jobs, a second signal included.
func TestShutdownWaitNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newWaitRig()
		r.run(func(context.Context, func([]string)) {
			time.Sleep(3 * time.Second) // a job loop slow to end
			if r.signals.interruptWait() {
				t.Error("a signal would end a wait that reported nothing")
			}
		})
		if len(r.sent) != 0 {
			t.Errorf("sent %+v", r.sent)
		}
	})
}

// When systemd does not take the grants, the wait ends while the time it
// already has still covers a normal shutdown: 40s after the last one taken,
// and 10s when it took none (the unit's TimeoutStopSec= is 45s).
func TestShutdownWaitGrantsLost(t *testing.T) {
	const job = 5 * time.Minute
	for _, tt := range []struct {
		name string
		fail func(at time.Duration) bool
		want time.Duration
	}{
		{"none taken", func(time.Duration) bool { return true }, 10 * time.Second},
		{"none after the first", func(at time.Duration) bool { return at > 0 }, 40 * time.Second},
		{"the first lost", func(at time.Duration) bool { return at == 0 }, job},
		{"one lost", func(at time.Duration) bool { return at == 40*time.Second }, job},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newWaitRig()
				r.fail = tt.fail
				r.run(func(ctx context.Context, waiting func([]string)) {
					waiting([]string{"backup"})
					select {
					case <-ctx.Done():
					case <-time.After(job):
					}
				})
				if d := time.Since(r.began); d != tt.want {
					t.Errorf("waited %s, want %s", d, tt.want)
				}
			})
		})
	}
}

// Review of D-119 (codex R1, agy R4): however late the jobs are known and
// however slow systemd's refusals are, the wait leaves a whole
// shutdown_timeout of the unit's TimeoutStopSec= (45s) when no grant was
// taken, counted from the first signal.
func TestFirstGrantLostLeavesTheStopItsTime(t *testing.T) {
	for _, tt := range []struct {
		name            string
		cancelled, find time.Duration // the start cut short, then the job loops
	}{
		{"at once", 0, 0},
		{"last try just before the limit", 0, 2500 * time.Millisecond},
		{"job loops slow to end", 0, 5 * time.Second},
		{"start slow to end", 8 * time.Second, 2 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newWaitRig()
				r.send = func(...string) error {
					time.Sleep(time.Second) // what sdnotify retries for
					return errors.New("the queue is full")
				}
				time.Sleep(tt.cancelled)
				r.run(func(ctx context.Context, waiting func([]string)) {
					time.Sleep(tt.find)
					waiting([]string{"backup"})
					<-ctx.Done()
				})
				_ = r.send(sdnotify.Stopping) // as main does before Stop
				if used := time.Since(r.began); used+r.budget() > 45*time.Second {
					t.Errorf("%s used before a stop of %s: more than 45s", used, r.budget())
				}
			})
		})
	}
}

// Review of D-119 (codex R4, agy R2): names systemd did not take are sent
// again with the next grant, so systemctl status is right all the time.
func TestShutdownWaitResendsLostNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newWaitRig()
		r.fail = func(at time.Duration) bool { return at == 0 || at == 10*time.Second }
		r.run(func(_ context.Context, waiting func([]string)) {
			waiting([]string{"backup", "report"})
			time.Sleep(10 * time.Second)
			waiting([]string{"backup"})
			time.Sleep(40 * time.Second)
		})
		want := []sentAt{
			{5 * time.Second, "STOPPING=1\nSTATUS=waiting for 2 jobs to end before stopping: backup, report\nEXTEND_TIMEOUT_USEC=90000000"},
			{25 * time.Second, "STOPPING=1\nSTATUS=waiting for 1 job to end before stopping: backup\nEXTEND_TIMEOUT_USEC=90000000"},
			{45 * time.Second, "EXTEND_TIMEOUT_USEC=90000000"},
			{50 * time.Second, "EXTEND_TIMEOUT_USEC=90000000"},
		}
		if !slices.Equal(r.sent, want) {
			t.Errorf("sent %+v\nwant %+v", r.sent, want)
		}
	})
}

// Review of D-119 (codex R5, agy R3, second look R2): once the jobs have
// ended, a signal ends the process again, also while a message sent during
// the wait, or the last grant, is still on its way.
func TestSignalAfterTheWaitIsNotSwallowed(t *testing.T) {
	for during, name := range []string{"the first message", "the last grant"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newWaitRig()
				sends, taken := 0, false
				r.send = func(...string) error {
					if sends++; sends == during+1 {
						synctest.Wait() // the jobs have ended
						taken = r.signals.interruptWait()
					}
					return nil
				}
				r.run(func(_ context.Context, waiting func([]string)) { waiting([]string{"backup"}) })
				if sends != 2 || taken {
					t.Errorf("%d messages; the signal ended a wait already over: %v", sends, taken)
				}
			})
		})
	}
}

// waiter is a test module with a job to wait for at shutdown: it ends when
// the file in waiterFileEnv exists. waiterModeEnv makes its Start last until
// the first signal ("start"), its Stop hang ("stop") or its Reconfigure
// hang ("reload").
type waiter struct{}

const (
	waiterFileEnv = "SENTINELD_TEST_WAITER_FILE"
	waiterModeEnv = "SENTINELD_TEST_WAITER_MODE"
)

func (waiter) Name() string                                               { return "waiter" }
func (w waiter) Configure(config.ModuleConfig) (module.Configured, error) { return w, nil }

func (waiter) Start(ctx context.Context, _ module.Runtime) error {
	if os.Getenv(waiterModeEnv) == "start" {
		fmt.Fprintln(os.Stderr, "waiter starting")
		<-ctx.Done()
	}
	return nil
}

func (waiter) Stop(context.Context) error {
	if os.Getenv(waiterModeEnv) == "stop" {
		select {}
	}
	return nil
}

func (waiter) Reconfigure(context.Context, module.Configured, module.Runtime) error {
	if os.Getenv(waiterModeEnv) == "reload" {
		fmt.Fprintln(os.Stderr, "waiter reconfiguring")
		select {}
	}
	return nil
}

func (waiter) WaitForShutdown(ctx context.Context, waiting func([]string)) {
	waiting([]string{"backup"})
	for ctx.Err() == nil {
		if _, err := os.Stat(os.Getenv(waiterFileEnv)); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waiterModules(func([]byte) error) (*module.Registry, error) {
	reg, err := daemon.Modules(nil)
	if err != nil {
		return nil, err
	}
	return reg, reg.Register(func() module.Module { return waiter{} })
}

// waiterRun is a sentineld process with the module waiter.
type waiterRun struct {
	cmd   *exec.Cmd
	lines chan string // its log, closed at its end
	file  string      // ends the job waited for
	conf  string      // its configuration file
}

func startWaiter(t *testing.T, mode string, env ...string) *waiterRun {
	t.Helper()
	path, _ := writeConfig(t, "modules:\n  waiter: {enabled: true}\n")
	r := &waiterRun{lines: make(chan string, 256), file: filepath.Join(t.TempDir(), "ended"), conf: path}
	r.cmd = exec.Command(os.Args[0], "-config", path)
	r.cmd.Env = append(append(os.Environ(), helperEnv+"=waiter", waiterFileEnv+"="+r.file, waiterModeEnv+"="+mode), env...)
	stderr, err := r.cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.cmd.Process.Kill(); _ = r.cmd.Wait() })
	go func() {
		defer close(r.lines)
		for sc := bufio.NewScanner(stderr); sc.Scan(); {
			r.lines <- sc.Text()
		}
	}()
	return r
}

func (r *waiterRun) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := r.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

func (r *waiterRun) endJob(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(r.file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// end returns the rest of the log and the signal that ended the process, 0
// when it exited 0. It fails when the process does not end within 30s.
func (r *waiterRun) end(t *testing.T) (string, syscall.Signal) {
	t.Helper()
	timeout := time.AfterFunc(30*time.Second, func() { _ = r.cmd.Process.Signal(syscall.SIGQUIT) })
	defer timeout.Stop()
	var rest []string
	for line := range r.lines {
		rest = append(rest, line)
	}
	log := strings.Join(rest, "\n")
	err := r.cmd.Wait()
	if err == nil {
		return log, 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return log, status.Signal()
		}
	}
	t.Fatalf("exit: %v\n%s", err, log)
	return "", 0
}

// The log records the tests wait for before the next signal.
const (
	logWaiting  = "waiting for jobs to end before stopping"
	logStopping = "msg=stopping"
	logStopped  = "sentineld stopped"
)

// Brief B-095, decision 5: the first signal waits for the job, the second
// ends the wait and stops cleanly, the third ends the process at once. A
// SIGHUP during the wait is only logged.
func TestSignalsDuringTheWait(t *testing.T) {
	t.Run("the job ends", func(t *testing.T) {
		r := startWaiter(t, "")
		waitFor(t, r.lines, "sentineld ready")
		r.signal(t, syscall.SIGTERM)
		waitFor(t, r.lines, logWaiting)
		r.signal(t, syscall.SIGHUP)
		waitFor(t, r.lines, "SIGHUP ignored: sentineld is stopping")
		r.endJob(t)
		log, sig := r.end(t)
		if sig != 0 || !strings.Contains(log, logStopped) || strings.Contains(log, "reload") {
			t.Errorf("ended by signal %v:\n%s", sig, log)
		}
	})
	for _, second := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run("a second "+second.String(), func(t *testing.T) {
			r := startWaiter(t, "")
			waitFor(t, r.lines, "sentineld ready")
			r.signal(t, syscall.SIGTERM)
			waitFor(t, r.lines, logWaiting)
			r.signal(t, second)
			if log, sig := r.end(t); sig != 0 || !strings.Contains(log, logStopped) {
				t.Errorf("ended by signal %v:\n%s", sig, log)
			}
		})
	}
	t.Run("a third", func(t *testing.T) {
		r := startWaiter(t, "stop")
		waitFor(t, r.lines, "sentineld ready")
		r.signal(t, syscall.SIGTERM)
		waitFor(t, r.lines, logWaiting)
		r.signal(t, syscall.SIGTERM)
		waitFor(t, r.lines, logStopping)
		r.signal(t, syscall.SIGINT)
		if log, sig := r.end(t); sig != syscall.SIGINT || strings.Contains(log, logStopped) {
			t.Errorf("ended by signal %v, want SIGINT:\n%s", sig, log)
		}
	})
	t.Run("a second after the job ended", func(t *testing.T) {
		r := startWaiter(t, "stop")
		waitFor(t, r.lines, "sentineld ready")
		r.signal(t, syscall.SIGTERM)
		waitFor(t, r.lines, logWaiting)
		r.endJob(t)
		waitFor(t, r.lines, logStopping)
		r.signal(t, syscall.SIGTERM)
		if log, sig := r.end(t); sig != syscall.SIGTERM {
			t.Errorf("ended by signal %v, want SIGTERM:\n%s", sig, log)
		}
	})
}

// A SIGHUP reload that hangs does not hold back a stop: the wait begins
// beside it.
func TestStopDuringASlowReload(t *testing.T) {
	r := startWaiter(t, "reload")
	waitFor(t, r.lines, "sentineld ready")
	raw, err := os.ReadFile(r.conf)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(raw), "{enabled: true}", "{enabled: true, changed: 1}", 1)
	if err := os.WriteFile(r.conf, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	r.signal(t, syscall.SIGHUP)
	waitFor(t, r.lines, "waiter reconfiguring")
	r.signal(t, syscall.SIGTERM)
	waitFor(t, r.lines, logWaiting)
}

// A wait that does not end when asked to must not swallow the third signal.
func TestThirdSignalDuringAStuckWait(t *testing.T) {
	var s stopSignals
	stops, ended, killed := 0, 0, 0
	s.waitWith(func() bool { ended++; return true })
	sigs := make(chan os.Signal, 3)
	for range cap(sigs) {
		sigs <- syscall.SIGTERM
	}
	close(sigs)
	s.handle(sigs, func() { stops++ }, func(os.Signal) { killed++ })
	if stops != 1 || ended != 1 || killed != 1 {
		t.Errorf("three signals: %d stops, the wait ended %d times, %d kills; want one each", stops, ended, killed)
	}
}

// Without anything to wait for, the second signal still ends the process at
// once, also while a module does not stop.
func TestSecondSignalWithoutAWait(t *testing.T) {
	path, _ := writeConfig(t, "modules:\n  a: {enabled: true}\n")
	cmd, scanner, _ := startHelperWith(t, []string{helperEnv + "=hungstop"}, "-config", path)
	r := &waiterRun{cmd: cmd, lines: make(chan string, 256)}
	go func() {
		defer close(r.lines)
		for scanner.Scan() {
			r.lines <- scanner.Text()
		}
	}()
	r.signal(t, syscall.SIGTERM)
	waitFor(t, r.lines, logStopping)
	r.signal(t, syscall.SIGTERM)
	if log, sig := r.end(t); sig != syscall.SIGTERM {
		t.Errorf("ended by signal %v, want SIGTERM:\n%s", sig, log)
	}
}

// A signal while sentineld starts: what already runs is waited for, and
// systemd is never told READY=1.
func TestSignalDuringStartWaits(t *testing.T) {
	conn, socket := notifySocket(t)
	r := startWaiter(t, "start", sdnotify.EnvSocket+"="+socket)
	waitFor(t, r.lines, "waiter starting")
	r.signal(t, syscall.SIGTERM)
	waitFor(t, r.lines, logWaiting)
	r.endJob(t)
	if log, sig := r.end(t); sig != 0 || !strings.Contains(log, logStopped) {
		t.Errorf("ended by signal %v:\n%s", sig, log)
	}
	var sent []string // the process has ended: everything it sent is queued
	for d := datagram(t, conn, 10*time.Millisecond); d != ""; d = datagram(t, conn, 10*time.Millisecond) {
		sent = append(sent, d)
	}
	if runtime.GOOS != "linux" {
		return // sd_notify is sent on Linux only
	}
	if len(sent) != 3 || !strings.HasPrefix(sent[0], "STOPPING=1\nSTATUS=waiting for 1 job") ||
		sent[2] != "STOPPING=1\nSTATUS=stopping" || slices.ContainsFunc(sent, func(d string) bool { return strings.Contains(d, sdnotify.Ready) }) {
		t.Errorf("sent %q, want the wait, the grant of the stop and the stop, and no READY=1", sent)
	}
}
