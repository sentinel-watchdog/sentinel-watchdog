// Package supervisor is the supervisor module (ADR-0015 §4, D-080, D-084):
// it checks services, runs the process services it owns, keeps their state
// across restarts, and emits service_failed and service_recovered, routed
// by each service's notifications.
//
// http services are checked over HTTP (http.go) by one loop each
// (service.go); process services are launched and watched by one loop
// each (process.go) once the central switch modules.supervisor.processes
// allows it. Tests give the module fake checkers (Options.NewChecker) and
// a fake launcher (Options.NewLauncher).
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/state"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/executor"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/logsource"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/privilege"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/systemd"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

const moduleName = "supervisor"

// saveEvery bounds how often counters alone are written: transitions are
// saved at once, the counters of a steady service at most this often
// (D-080 (3)).
const saveEvery = 60 * time.Second

// Options configure the module.
type Options struct {
	// NewChecker builds the checker of a service at Configure, so that
	// `sentinelctl validate` reports what it cannot build (a CA file,
	// D-080 (4)). It must not start goroutines or change the system.
	// The variation it isolates is the kind of check and the fakes of the
	// tests. nil: the HTTP checker.
	NewChecker func(Service) (Checker, error)
	// Lookup resolves the users and groups of process services at
	// Configure; the zero value reads the system's account files.
	Lookup privilege.Lookup
	// NewLauncher builds what starts and cleans up the processes of
	// process services, at Start. nil: the executor.
	NewLauncher func(clock.Clock) (launcher, error)
	// NewUnitClient builds what reads systemd units, at Start; it must not
	// dial or change the system. nil: systemd.Open, the system manager.
	NewUnitClient func() unitClient
	// BootID reads the running boot's id, once at Start: a unit started in
	// another boot was not restarted (D-095). nil: systemd.BootID.
	BootID func() (string, error)
	// JournalSend sends one native journal entry. The composition root sets
	// it when sentineld's stderr is journald's stream (D-100); nil means no
	// journal: log output goes to the logger and cannot be read back. The
	// variation it isolates is journald versus the recording fake of tests.
	JournalSend func(entry []byte) error
	// EUID returns sentineld's effective user id, read at Configure to warn
	// about programs that would run as root (D7). The variation it
	// isolates is root versus the tests' own user. nil: os.Geteuid.
	EUID func() int
}

// Module is the unconfigured supervisor.
type Module struct{ opts Options }

// New returns the supervisor module.
func New(opts Options) *Module { return &Module{opts: opts} }

// Name implements module.Module.
func (*Module) Name() string { return moduleName }

// Commands implements module.Commander.
func (*Module) Commands() []api.Command {
	return []api.Command{api.SupervisorList, api.SupervisorStatus, api.SupervisorStart, api.SupervisorStop,
		api.SupervisorRestart, api.SupervisorEnable, api.SupervisorDisable, api.SupervisorReset, api.SupervisorLogs}
}

// Configure implements module.Module: it decodes and checks the
// configuration and builds the checkers, without starting anything.
func (m *Module) Configure(mc config.ModuleConfig) (module.Configured, error) {
	p := parse(mc)
	if mc.Enabled { // validate --all also configures a disabled supervisor, which runs nothing
		p.warnRoot(m.euid())
	}
	in := &instance{settings: p.settings, processes: p.processes, systemdRestart: p.systemdRestart, warnings: p.warnings, byName: map[string]*service{},
		newLauncher: m.opts.NewLauncher, newUnitClient: m.opts.NewUnitClient, bootID: m.opts.BootID, journalSend: m.opts.JournalSend, cleaning: map[string]chan struct{}{}, retired: map[string]*service{},
		ops: make(chan struct{}, 1), jobByName: map[string]*job{}, retiredJobs: map[string]*job{}}
	if len(p.problems) == 0 {
		for i, def := range p.services {
			var c Checker
			var why string
			switch def.Type {
			case typeProcess:
				why = m.resolveProcess(&def.Process)
			case typeHTTP:
				c, why = m.checker(def)
			}
			if why != "" {
				w := p.where[i]
				p.problems = append(p.problems, config.Problem{File: w.file, Path: "services",
					Message: fmt.Sprintf("line %d: %s", w.line, why)})
				continue
			}
			s := &service{def: def, checker: c, digest: digestOf(def)}
			in.services = append(in.services, s)
			in.byName[def.Name] = s
		}
	}
	if len(p.problems) == 0 {
		for i, def := range p.jobs {
			if why := m.resolveJob(&def, mc.Timezone); why != "" {
				w := p.jobWhere[i]
				p.problems = append(p.problems, config.Problem{File: w.file, Path: "jobs",
					Message: fmt.Sprintf("line %d: %s", w.line, why)})
				continue
			}
			j := &job{def: def, digest: digestJob(def)}
			in.jobs = append(in.jobs, j)
			in.jobByName[def.Name] = j
		}
	}
	if len(p.problems) > 0 {
		return nil, &config.ValidationError{Problems: p.problems, Warnings: p.warnings}
	}
	slices.SortFunc(in.services, func(a, b *service) int { return strings.Compare(a.def.Name, b.def.Name) })
	slices.SortFunc(in.jobs, func(a, b *job) int { return strings.Compare(a.def.Name, b.def.Name) })
	in.routes.Store(routesOf(in.services, in.jobs))
	return in, nil
}

// euid returns sentineld's effective user id (Options.EUID).
func (m *Module) euid() int {
	if m.opts.EUID != nil {
		return m.opts.EUID()
	}
	return os.Geteuid()
}

// checker builds def's checker, or says why it cannot.
func (m *Module) checker(def Service) (Checker, string) {
	build := m.opts.NewChecker
	if build == nil {
		build = newHTTPChecker
	}
	c, err := build(def)
	switch {
	case err != nil:
		return nil, "the check cannot be built: " + err.Error() // checker errors name keys, never values
	case c == nil:
		return nil, "the check cannot be built"
	}
	return c, ""
}

// service is one configured service and what the module knows about it.
type service struct {
	def     Service
	checker Checker
	digest  string

	// Guarded by instance.mu.
	st serviceState
	// Process services: the running process and its output sinks (nil
	// when none), its pid and start time, and its phase.
	proc       proc
	sinks      []io.Closer
	group      executor.Group
	pid        int
	startedAt  time.Time
	phase      string
	outputLost bool
	// rss samples the running process's memory (launched.rss); the last
	// sample and when it was taken, and whether samples fail (memUnknown,
	// D-090: the process keeps running). over is set once the process is
	// being stopped for its memory limit.
	rss          func() (uint64, error)
	memRSS       uint64
	memSampledAt time.Time
	memUnknown   bool
	over         *memoryOver
	// memoryStopping: the loop is carrying out a memory stop, its audit
	// records and the release of the group included. over lasts longer when
	// the stop gave up (until the process ends) and shorter when it worked.
	memoryStopping bool
	// While the loop waits: the next launch (phaseRestarting,
	// phaseBlocked) and why it is blocked, or the end of the cooldown
	// (phaseExhausted).
	nextAttemptAt time.Time
	resumeAt      time.Time
	blocked       string

	// systemd services: what the loop remembers of the unit, and why the
	// last check decided nothing ("" when it decided).
	unit      unitMemo
	undecided string

	prev         Health // the health before the last transition
	lastDuration time.Duration
	lastSlotWait time.Duration
	waitingSince time.Time
	stalled      bool
	// ending: a reload or an operator's action is ending the service's
	// loop (endLoop); a launch that completes from then on is stopped by
	// the loop itself, as after Stop collected the processes.
	ending bool

	// The service's own lifetime inside the module's (startLoop), so that
	// a reload or an operator's action can end one service alone (D-088,
	// D-089): cancel ends its loop, done is closed when the loop has
	// returned, decided once the loop has made its first decision (an
	// operator's command waits for it), and checks counts its http checks
	// still running, stalled ones included.
	cancel  context.CancelFunc
	done    chan struct{}
	decided chan struct{}
	decide  func() // closes decided, once
	checks  sync.WaitGroup
}

// instance is a configured supervisor.
type instance struct {
	settings  settings
	processes bool // modules.supervisor.processes (D-084 (1))
	// systemdRestart is modules.supervisor.systemd_restart (D-095).
	systemdRestart bool
	services       []*service // sorted by name
	byName         map[string]*service
	jobs           []*job // sorted by name
	jobByName      map[string]*job
	warnings       []config.Problem
	// routes are the services' notification routes by name, read by
	// NotificationChannels without a lock and replaced whole.
	routes atomic.Pointer[map[string]config.Route]
	// newLauncher is Options.NewLauncher, newUnitClient
	// Options.NewUnitClient.
	newLauncher   func(clock.Clock) (launcher, error)
	newUnitClient func() unitClient
	bootID        func() (string, error)
	// journalSend is Options.JournalSend, fixed for the instance's life.
	journalSend func(entry []byte) error
	// outputDropped counts the lines of log output a full journal refused
	// since the module started (D-100); journalWarned: the fallback to the
	// logger was reported once already.
	outputDropped atomic.Uint64
	journalWarned atomic.Bool
	// ops is held by the operator's action in progress or by a reload
	// (one slot): both end and start service loops (D-089).
	ops chan struct{}

	// Set by Start.
	rt       module.Runtime
	log      *slog.Logger
	launcher launcher
	reader   *logsource.Reader // answers supervisor.logs
	units    unitClient        // reads the units of systemd services
	// boot is the running boot's id, "" when it cannot be read: restarts
	// are then compared as within one boot (review 3c-2 C11).
	boot string
	// samplesMemory: the launcher's processes can be sampled, so memory
	// limits are enforced (memorySampler).
	samplesMemory bool
	// redact masks secrets in what processes print: the configuration's
	// and the values of the processes' environments (D-086).
	redact masker
	store  *state.Store
	life   context.Context // the module's own lifetime, parent of every loop
	cancel context.CancelFunc
	// jobLife is the lifetime of the job loops, inside life: the wait of a
	// shutdown ends it with endJobLoops, so that no job runs again (D-119).
	jobLife     context.Context
	endJobLoops context.CancelFunc
	slots       chan struct{} // max_concurrent_checks
	workers     sync.WaitGroup
	checks      sync.WaitGroup // check goroutines, stalled ones included
	// audits holds the memory stops' audit records still being written
	// after their bound (recordBounded): Stop waits for them last.
	audits  sync.WaitGroup
	running atomic.Int64 // checks in flight

	saveMu sync.Mutex // one save at a time

	mu       sync.Mutex             // guards the services' runtime fields and what follows
	groups   map[string]groupRecord // fileState.Groups
	runRecs  map[string]runRecord   // fileState.Runs
	runs     map[string]*jobRun     // the runs this instance owns, by id
	reserved int                    // record slots taken by launches in progress
	// overlapReserved counts the allow slots claimed and not recorded yet: a
	// claim comes before the intent, so two loops cannot pass the cap on the
	// same minute and the loser writes no audit record (review OE-1).
	overlapReserved int
	collected       bool // Stop has collected the processes to stop
	// runsCollected: Stop, or a reload that disarmed processes, has
	// collected the runs to stop; a run launched from now on stops itself.
	runsCollected bool
	// waitCollected: the wait of a shutdown has collected the runs it waits
	// for; a run launched from now on stops itself.
	waitCollected bool
	// cleaning maps a name to the cleanup that owns its group record
	// until it ends (startCleanup): a loop for that name waits for it.
	cleaning map[string]chan struct{}
	// retired holds, by name, the services a reload could not stop
	// (Reconfigure): they keep running as they were until Stop, and their
	// name takes no new definition until sentineld restarts. Not in the
	// state file; their group record is the name's.
	retired map[string]*service
	// retiredJobs holds, by name, the job loops a reload could not end:
	// their name takes no new loop until they have (review 3c-4a R3).
	retiredJobs map[string]*job
	// stateRecovered: the state file was corrupt at Start; the recovery
	// budgets were treated as spent (D-084 (3)).
	stateRecovered bool
	gen            uint64 // bumped by every change of the state
	savedGen       uint64 // the generation the file holds
	lastSave       time.Time
	notSaved       bool // the last save failed
	startedOK      bool
}

// Warnings implements module.Warner.
func (in *instance) Warnings() []config.Problem { return in.warnings }

// NotificationChannels implements module.Router: a service's events go to
// its notifications. It reads the routes without a lock, so it never
// blocks.
func (in *instance) NotificationChannels(e model.Event) []string {
	r, ok := (*in.routes.Load())[e.Source]
	if !ok || !r.Matches(e.Type) {
		return nil
	}
	return slices.Clone(r.Channels)
}

// routesOf returns the routes of services and jobs by name.
func routesOf(services []*service, jobs []*job) *map[string]config.Route {
	routes := make(map[string]config.Route, len(services)+len(jobs))
	for _, s := range services {
		routes[s.def.Name] = s.def.Route
	}
	for _, j := range jobs {
		routes[j.def.Name] = j.def.Route
	}
	return &routes
}

// Start implements module.Configured: it registers the event types, loads
// the state file, reconciles it with the configuration and starts one
// loop per service, plus one that cleans up the process groups of
// services no longer configured. It does not wait for processes or
// cleanups: those happen in the loops.
func (in *instance) Start(ctx context.Context, rt module.Runtime) error {
	in.rt, in.log = rt, rt.Logger
	if rt.Audit == nil || rt.Fault == nil {
		return errors.New("supervisor: the runtime has no audit log or fault reporter")
	}
	if err := rt.Events.Register(eventSpecs...); err != nil {
		return err
	}
	store, err := rt.State(stateVersion)
	if err != nil {
		return err
	}
	kept, report, err := state.LoadMigrating[*fileState](store, migrations)
	if err != nil { // a newer schema version, or an older one without migration: left untouched (D-015)
		return err
	}
	if report.Recovered {
		in.log.Warn("supervisor state file was corrupt; moved aside, starting fresh with the recovery budgets spent",
			"moved_to", report.QuarantinedTo)
		rt.Fault("state_load", "state_corrupt")
	}
	if report.MigratedFrom != 0 {
		in.log.Info("supervisor state file migrated", "from_schema", report.MigratedFrom, "to_schema", stateVersion)
	}
	newLauncher := in.newLauncher
	if newLauncher == nil {
		newLauncher = newExecLauncher
	}
	l, err := newLauncher(rt.Clock)
	if err != nil {
		return err
	}
	in.launcher = l
	// A launcher that is no runner means no journal here: the Reader takes nil
	// for that, and files still read.
	runner, _ := l.(logsource.Runner)
	in.reader = logsource.NewReader(runner, in.log)
	newUnitClient := in.newUnitClient
	if newUnitClient == nil {
		newUnitClient = func() unitClient { return systemd.Open() }
	}
	in.units = newUnitClient()
	in.boot = in.readBoot()
	sm, ok := l.(memorySampler)
	in.samplesMemory = ok && sm.SamplesMemory()
	in.redact = processRedactor(rt.Secrets, in.services, in.jobs)
	in.store = store
	in.mu.Lock()
	in.groups = map[string]groupRecord{}
	in.runRecs, in.runs = map[string]runRecord{}, map[string]*jobRun{}
	if kept != nil {
		maps.Copy(in.groups, kept.Groups)
		maps.Copy(in.runRecs, kept.Runs)
	}
	jobsChanged := reconcileJobs(kept, in.jobs, rt.Clock.Now(), in.processes)
	if reset := resetFarWatermarks(in.jobs, rt.Clock.Now()); len(reset) > 0 {
		in.log.Warn("supervisor reset the watermark of jobs that was more than a day ahead of the clock: the clock was wrong forward; a slot of that day may run again",
			"jobs", reset)
		jobsChanged = true
	}
	if reconcile(kept, in.services) || jobsChanged || report.FirstRun || report.Recovered {
		in.gen++
	}
	if report.Recovered {
		in.stateRecovered = true
		spendBudgets(in.services, rt.Clock.Now())
	}
	gates := make([]gate, len(in.services))
	for i, s := range in.services {
		s.prev = s.st.Health
		gates[i] = in.gateOf(s, in.processes)
	}
	gen := in.gen
	in.lastSave = rt.Clock.Now()
	in.mu.Unlock()
	if gen > 0 {
		in.save(gen)
	}
	// A Start the daemon gave up waiting for is not followed by Stop: it
	// must not leave loops that launch processes (review 3b-2 R1).
	if err := ctx.Err(); err != nil {
		in.launcher.Close()
		_ = in.units.Close() // nothing to report: no read has run
		return err
	}
	ctx, cancel := context.WithCancel(context.Background()) // the module's own lifetime
	in.life, in.cancel = ctx, cancel
	in.jobLife, in.endJobLoops = context.WithCancel(ctx)
	in.slots = make(chan struct{}, in.settings.MaxConcurrentChecks)
	if stale := in.staleRecords(); len(stale) > 0 {
		in.startCleanup(ctx, stale)
	}
	for i, s := range in.services {
		in.startLoop(ctx, s, gates[i], cause{})
	}
	in.startJobs(ctx, slices.Sorted(maps.Keys(kept.runsOrNil())))
	in.startedOK = true
	return nil
}

// readBoot reads the boot id; a failure is logged when a systemd service
// is configured (a reload may add one later: it then compares as within
// one boot).
func (in *instance) readBoot() string {
	read := in.bootID
	if read == nil {
		read = systemd.BootID
	}
	id, err := read()
	if err == nil && !bootRe.MatchString(id) { // Options.BootID may be any function
		err = errors.New("not a boot id")
	}
	if err != nil && slices.ContainsFunc(in.services, func(s *service) bool { return s.def.Type == typeSystemd }) {
		in.log.Warn("supervisor cannot read the boot id; a reboot will be counted as one restart of each systemd unit",
			"error", err)
	}
	if err != nil {
		return ""
	}
	return id
}

// gate is why a loop must not launch its process or check its service,
// fixed for the loop's life: a reload or an operator's action that changes
// it ends the loop and starts another (review 3b-5 C1). A gated loop still
// cleans up what a previous run left, then shows the gate and returns.
type gate string

const (
	gateNone     gate = ""
	gateConfig   gate = "configuration" // enabled: false (D-020: it wins)
	gateOperator gate = "operator"      // supervisor disable
	gateStopped  gate = "stopped"       // supervisor stop (process services)
	gateNotArmed gate = "not_armed"     // modules.supervisor.processes is false
)

// gateOf is the gate of a loop for s started now, with armed the central
// switch; the caller holds in.mu.
func (in *instance) gateOf(s *service, armed bool) gate {
	switch {
	case s.def.Disabled:
		return gateConfig
	case s.st.Disabled:
		return gateOperator
	case s.def.Type != typeProcess:
		return gateNone
	case s.st.Stopped:
		return gateStopped
	case !armed:
		return gateNotArmed
	}
	return gateNone
}

// phase is how a gated service shows in status.
func (g gate) phase() string {
	switch g {
	case gateConfig, gateOperator:
		return phaseDisabled
	case gateStopped:
		return phaseStopped
	}
	return phaseNotArmed
}

// startLoop starts the loop of s in its own lifetime inside ctx, the
// module's (D-088). g is fixed for the whole life of the loop; c is what
// asked for its first launch. It is called once the previous loop of s,
// if any, has returned (endLoop), and never for a service whose process
// did not stop (blocked): no other goroutine uses s's lifetime fields
// then. It returns what the loop's first decision closes.
func (in *instance) startLoop(ctx context.Context, s *service, g gate, c cause) <-chan struct{} {
	ctx, cancel := context.WithCancel(ctx)
	decided := make(chan struct{})
	in.mu.Lock()
	s.cancel, s.done, s.decided, s.decide = cancel, make(chan struct{}), decided, sync.OnceFunc(func() { close(decided) })
	s.ending = false
	done := s.done
	in.mu.Unlock()
	in.workers.Add(1)
	go func() {
		defer in.workers.Done()
		defer close(done)
		defer s.decide() // a loop that ends before deciding releases who waits
		defer cancel()   // a loop that returns by itself (gated) frees its context
		switch s.def.Type {
		case typeProcess:
			in.runProcess(ctx, s, g, c)
		case typeSystemd:
			in.runUnit(ctx, s, g, c)
		default:
			in.run(ctx, s, g)
		}
	}()
	return decided
}

// endLoop ends the loop of s and waits for it; false when ctx ended
// first. Its process, if any, keeps running: the caller stops it or a new
// loop adopts it. A launch the loop completes from now on is stopped by
// the loop itself (ending).
func (in *instance) endLoop(ctx context.Context, s *service) bool {
	in.mu.Lock()
	s.ending = true
	cancel, done := s.cancel, s.done
	in.mu.Unlock()
	cancel()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// startCleanup cleans up the group records of names in its own goroutine,
// which owns them until it ends: a loop started for one of the names
// waits for it, so an old cleanup never races a new launch of the same
// name (review 3b-4 C2).
func (in *instance) startCleanup(ctx context.Context, names []string) {
	done := make(chan struct{})
	in.mu.Lock()
	for _, name := range names {
		in.cleaning[name] = done
	}
	in.mu.Unlock()
	in.workers.Add(1)
	go func() {
		defer in.workers.Done()
		defer func() {
			in.mu.Lock()
			for _, name := range names {
				if in.cleaning[name] == done {
					delete(in.cleaning, name)
				}
			}
			in.mu.Unlock()
			close(done)
		}()
		in.cleanupStale(ctx, names)
	}()
}

// spendBudgets treats the recovery budget of every service sentineld
// restarts (process services, systemd services with recovery) as spent at
// now, after the attempts were lost with a corrupt state file (D-084 (3),
// review 3c-2 C3): the processes still start, but a crash in the next
// window exhausts the budget instead of restarting a crash loop the file
// may have been counting.
func spendBudgets(services []*service, now time.Time) {
	for _, s := range services {
		if !s.def.restarted() {
			continue
		}
		attempts := make([]time.Time, s.def.Recovery.MaxAttempts)
		for i := range attempts {
			attempts[i] = now
		}
		s.st.Attempts = attempts
	}
}

// staleRecords returns the names whose group records belong to no
// configured process service.
func (in *instance) staleRecords() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.staleLocked()
}

// Stop implements module.Configured: it ends the loops, stops the job
// runs and the processes the module owns, in parallel so that one slow to
// stop does not hold back the others (audit 3e-6 F6, D-118: nor does a
// memory stop in progress, whose loop is waited for last), waits for the audit
// records of memory stops, saves the state, then waits for the checks
// still running. It never leaves a check or a process behind silently:
// one that does not end keeps Stop waiting until ctx ends, and the daemon
// then treats the instance as not stopped (D-078); a process's group
// record stays for the next start. The processes are stopped even when a
// loop did not end.
func (in *instance) Stop(ctx context.Context) error {
	if !in.startedOK {
		return nil
	}
	defer in.launcher.Close()
	defer func() {
		if err := in.units.Close(); err != nil {
			in.log.Warn("supervisor: closing the systemd connection failed", "error", err)
		}
	}()
	in.cancel()
	in.waitLoops(ctx)
	var errs []error
	var runsLeft, procsLeft int
	var stops sync.WaitGroup
	stops.Go(func() { runsLeft = in.stopRuns(ctx) })
	stops.Go(func() { procsLeft = in.stopProcesses(ctx) })
	stops.Wait()
	if runsLeft > 0 {
		errs = append(errs, fmt.Errorf("supervisor: %d job runs did not end", runsLeft))
	}
	if procsLeft > 0 {
		errs = append(errs, fmt.Errorf("supervisor: %d processes did not end", procsLeft))
	}
	loopsEnded := waitGroup(ctx, &in.workers)
	if !loopsEnded {
		errs = append(errs, errors.New("supervisor: service loops did not end in time"))
	}
	// Only the loops start audit writers: while one may still run, a Wait
	// could race its Add at zero, which sync.WaitGroup forbids (review 3e-3
	// R1). Stop fails then anyway.
	if loopsEnded && !waitGroup(ctx, &in.audits) {
		errs = append(errs, errors.New("supervisor: an audit record of a memory stop is still being written"))
	}
	in.mu.Lock()
	in.gen++
	gen := in.gen
	in.mu.Unlock()
	in.save(gen)
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if !waitGroup(ctx, &in.checks) {
		in.log.Error("supervisor checks still running at stop: they ignore their cancellation", "checks", in.running.Load())
		return errors.New("supervisor: checks still running")
	}
	return nil
}

// waitLoops waits until ctx ends for the loops of services and jobs,
// already asked to end, except those in a memory stop: such a loop ends
// with its process, up to stop_timeout later, and would hold back the stop
// of everything else (B-095). It waits for an operator's action first: it
// may be stopping a process, whose stop signal must not be repeated, or
// start a loop. Its context has ended, so it does not wait for a loop.
func (in *instance) waitLoops(ctx context.Context) {
	select {
	case in.ops <- struct{}{}:
		<-in.ops
	case <-ctx.Done():
		return
	}
	var loops []<-chan struct{}
	in.mu.Lock()
	for _, s := range slices.Concat(in.services, slices.Collect(maps.Values(in.retired))) {
		if s.done != nil && !s.memoryStopping { // nil: blocked, never started
			loops = append(loops, s.done)
		}
	}
	loops = append(loops, in.jobLoopsLocked()...)
	in.mu.Unlock()
	for _, done := range loops {
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

// jobLoopsLocked returns what the end of each job's loop closes; the caller
// holds in.mu.
func (in *instance) jobLoopsLocked() []<-chan struct{} {
	var loops []<-chan struct{}
	for _, j := range slices.Concat(in.jobs, slices.Collect(maps.Values(in.retiredJobs))) {
		if j.done != nil { // nil: idle, never started
			loops = append(loops, j.done)
		}
	}
	return loops
}

// waitGroup waits for wg until ctx ends. The goroutine that waits ends
// with wg; when ctx ends first it stays until then.
func waitGroup(ctx context.Context, wg *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// nativeJournal reports whether log output goes to the journal as entries of
// its own, which supervisor logs can then read (D-100).
func (in *instance) nativeJournal() bool { return in.journalSend != nil }

// redactor returns the redaction of process output in use now.
func (in *instance) redactor() masker {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.redact
}

// save writes the state if generation gen is not on disk yet. A failed
// save is logged and shown in status; supervision goes on, and the next
// save retries.
func (in *instance) save(gen uint64) {
	if err := in.write(gen); err != nil {
		in.log.Error("supervisor state not saved; supervision goes on and the next change retries", "error", err)
	}
}

// write writes the state if generation gen is not on disk yet and returns
// the error: a recovery attempt is launched only once it is on disk
// (D-014). Writes are serialised; one that finds a newer write already
// covered gen returns, so a burst of transitions may cost fewer writes.
func (in *instance) write(gen uint64) error {
	in.saveMu.Lock()
	defer in.saveMu.Unlock()
	in.mu.Lock()
	if gen <= in.savedGen {
		in.mu.Unlock()
		return nil
	}
	snap := in.snapshotLocked()
	cur := in.gen
	in.mu.Unlock()
	err := in.store.Save(&snap)
	in.mu.Lock()
	if err == nil {
		in.savedGen, in.lastSave, in.notSaved = cur, in.rt.Clock.Now(), false
	} else {
		in.notSaved = true
	}
	in.mu.Unlock()
	return err
}

// errUncertain: a commit failed and the file it may have replaced could
// not be written back either.
var errUncertain = errors.New("the state file may hold the change")

// commit applies change to s's state only once a file holding it is on
// disk (review 3b-5 C4): it writes a snapshot with change applied to a
// copy while it holds saveMu, so no other save can write the change first,
// and applies it in memory after the save succeeded. On failure nothing
// changed in memory. A save can fail after the file was replaced (the
// sync of its directory, review 3b-5 R2), so the state of memory is then
// written back; if that fails too, the error wraps errUncertain. A change
// that lets a service run (enable, start, reset) goes through commit; one
// that takes away is applied first.
func (in *instance) commit(s *service, change func(*serviceState)) error {
	return in.commitFile(func(snap *fileState) {
		st := snap.Services[s.def.Name]
		change(&st)
		snap.Services[s.def.Name] = st
	}, func() { change(&s.st) })
}

// commitJob is commit for a job.
func (in *instance) commitJob(j *job, change func(*jobState)) error {
	return in.commitFile(func(snap *fileState) {
		st := snap.Jobs[j.def.Name]
		change(&st)
		snap.Jobs[j.def.Name] = st
	}, func() { change(&j.st) })
}

// commitFile saves a change before it applies, as commit says: inFile makes
// it in a snapshot of the file, inMemory in the instance once the file holds
// it. Both run holding in.mu.
func (in *instance) commitFile(inFile func(*fileState), inMemory func()) error {
	in.saveMu.Lock()
	defer in.saveMu.Unlock()
	in.mu.Lock()
	snap := in.snapshotLocked()
	inFile(&snap)
	cur := in.gen
	in.mu.Unlock()
	err := in.store.Save(&snap)
	if err != nil {
		// What the file holds is no longer known: a new generation makes
		// the next save write it whatever was saved before (review 3b-5 R4).
		in.mu.Lock()
		in.gen++
		back, gen := in.snapshotLocked(), in.gen
		in.notSaved = true
		in.mu.Unlock()
		if rerr := in.store.Save(&back); rerr != nil {
			return fmt.Errorf("%w: %w (restoring it: %w)", errUncertain, err, rerr)
		}
		in.mu.Lock()
		in.savedGen, in.lastSave, in.notSaved = max(in.savedGen, gen), in.rt.Clock.Now(), false
		in.mu.Unlock()
		return err
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	inMemory()
	in.gen++ // the file holds cur and the change; what changed since is saved later
	in.savedGen, in.lastSave, in.notSaved = cur, in.rt.Clock.Now(), false
	return nil
}

// snapshotLocked is the state file of now; the caller holds in.mu. The
// slices are copied: the file is written after the lock is released (C6).
func (in *instance) snapshotLocked() fileState {
	snap := fileState{Services: make(map[string]serviceState, len(in.services)), Groups: maps.Clone(in.groups),
		Runs: maps.Clone(in.runRecs)}
	if len(in.jobs) > 0 {
		snap.Jobs = make(map[string]jobState, len(in.jobs))
		for _, j := range in.jobs {
			st := j.st
			if st.LastMissed != nil {
				lm := *st.LastMissed
				st.LastMissed = &lm
			}
			if st.Last != nil {
				last := *st.Last
				st.Last = &last
			}
			snap.Jobs[j.def.Name] = st
		}
	}
	for _, s := range in.services {
		st := s.st
		st.Attempts = slices.Clone(st.Attempts)
		snap.Services[s.def.Name] = st
	}
	return snap
}
