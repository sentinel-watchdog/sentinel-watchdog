// Package module defines what a Sentinel module is and keeps the registry
// of the modules built into a binary (ADR-0015).
//
// A module is a feature area enabled by the central configuration file
// (supervisor, firewall, ...). It lives in internal/modules/<name>, never
// imports another module, and is wired by internal/daemon through an
// explicit Registry: there is no init() self-registration.
//
// The contract grows with the phases that need it: a module receives its
// runtime services at Start (Phase 2c) and adds control-socket commands
// (Commander, Handler; Phase 3a) and may take a new configuration in place
// (Reconfigurer; Phase 3b) and may ask a shutdown to wait (ShutdownWaiter;
// Phase 3e); status is added when it has a consumer
// (R-022).
package module

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/audit"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/events"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/state"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

// Module is a feature area of the agent.
type Module interface {
	// Name is the module's configuration key, directory name and CLI
	// namespace, such as "supervisor".
	Name() string
	// Configure validates the module's configuration and returns a module
	// ready to start. It must not start goroutines or change the system:
	// `sentinelctl validate` and configuration reloads call it too.
	//
	// Problems should be returned as a *config.ValidationError so that
	// every finding is reported with its file and line.
	Configure(cfg config.ModuleConfig) (Configured, error)
}

// Configured is a validated module, ready to run.
//
// The daemon recovers panics in Start and Stop and bounds how long they
// may take. It cannot recover panics in goroutines the module starts, nor
// stop them: a module cancels, joins and recovers its own goroutines.
type Configured interface {
	// Start launches the module's work and returns once it is running.
	// ctx is cancelled when the daemon gives up waiting for Start; the
	// module's work must stop when Stop is called, not when ctx ends.
	Start(ctx context.Context, rt Runtime) error
	// Stop ends the module's work; ctx bounds how long it may take.
	Stop(ctx context.Context) error
}

// Runtime holds the services the daemon gives a module at Start. Every
// service is bound to the module: it cannot publish events or open state
// in another module's name.
type Runtime struct {
	Logger *slog.Logger
	Clock  clock.Clock
	// Events registers the module's event types and publishes its events.
	Events *events.Emitter
	// State opens the module's state file; schemaVersion is the version
	// this build of the module writes (state.Dir.Store).
	State func(schemaVersion int) (*state.Store, error)
	// Secrets are the secret values of the configuration the module was
	// configured from (Config.Secrets), to mask in text that comes from
	// outside the module, such as the output of a program it runs, with
	// redact.Text.
	Secrets []string
	// Audit records the module's own privileged actions, such as a
	// process the supervisor starts by itself, before and after they
	// happen (ADR-0011). The daemon sets the actor and keeps the action in
	// the module's namespace.
	Audit Auditor
	// Fault reports a failure of the module that is not the error of a
	// call, such as a corrupt state file it recovered from: the daemon
	// logs it and publishes daemon_error with the operation and the
	// failure, two fixed codes of lower-case letters and '_' (at most 32
	// bytes each), never error text.
	Fault func(op, failure string)
}

// AuditEntry is an action a module records about itself: the daemon adds
// the actor (sentineld) and the module's name, and refuses an action
// outside the module's namespace ("<module>.<verb>").
type AuditEntry struct {
	Action string
	// Target names what the action applies to, such as a service.
	Target        string
	Result        audit.Result
	CorrelationID string
	// Detail holds a few short fixed values: never secrets or error text.
	Detail map[string]string
}

// Auditor records a module's actions in the audit log. The variation it
// isolates is the daemon's audit log versus the recorders of the module
// tests. An error means the entry is not in the log: an intent that fails
// must stop its action.
type Auditor interface {
	Record(ctx context.Context, e AuditEntry) error
}

// Reconfigurer is implemented by a running instance that can take the
// configuration of another instance of the same module in place, so that
// a reload keeps the work that did not change (D-088). The variation it
// isolates: a module that keeps part of its work across a reload (the
// supervisor's unchanged processes) versus one the daemon stops and starts
// again.
//
// The daemon calls Reconfigure only between a successful Start and Stop,
// never beside Start, Stop or another Reconfigure; it may run beside
// Handle. next was returned by the same module's Configure and is never
// started: the daemon drops it once Reconfigure returns. rt is the
// runtime for next's configuration (its Secrets). The new configuration
// and its notification channels are already published. ctx ends before the
// daemon gives up on the call: a module that waits for part of its work
// returns then, with an error saying what it could not apply.
//
// nil: the instance now runs next's configuration. ErrRestart, returned
// before any change: the daemon stops the instance and starts next.
// Another error: the instance still runs, with part of the change
// applied and its status saying what; the daemon reports the reload as
// partial, does not stop the instance, and calls Reconfigure again at the
// next reload. A Reconfigure that panics or does not return is treated as
// a Stop that failed (D-078 (3)).
type Reconfigurer interface {
	Reconfigure(ctx context.Context, next Configured, rt Runtime) error
}

// ShutdownWaiter is implemented by a running instance that may have work a
// shutdown of sentineld must let end by itself (D-119). The variation it
// isolates: the supervisor's jobs with on_shutdown: wait versus modules
// that stop as soon as they are asked to.
//
// The daemon calls WaitForShutdown at most once, before Stop and outside
// its budget: whatever it waits for bounds itself. The module begins
// nothing new of the kind it waits for and goes on with the rest of its
// work. It calls waiting with the names of what it waits for, from its own
// goroutine, each time they change and never with none; it returns when
// nothing is left, or as soon as ctx ends (an operator ended the wait).
// With nothing to wait for it returns at once and changes nothing. Handle
// and Reconfigure may run beside it, and so may Stop, when a reload in
// progress stops the module: a reload does not wait.
type ShutdownWaiter interface {
	WaitForShutdown(ctx context.Context, waiting func(names []string))
}

// ErrRestart is returned by Reconfigure, before it changes anything, when
// the new configuration cannot be applied in place.
var ErrRestart = errors.New("the module must be restarted to apply this configuration")

// Router is implemented by a configured module whose events are routed to
// notification channels. The routes belong to the items the module
// configures (D-004, D-072), so only the module can tell where an event
// goes; the daemon asks it for each event. A module without a Router has
// its events logged only. NotificationChannels is called concurrently with
// the module's work and must not block.
type Router interface {
	NotificationChannels(e model.Event) []string
}

// Warner is implemented by a configured module whose configuration is valid
// but risky, such as TLS verification turned off (D-019). Configure can
// return warnings only this way, or in a *config.ValidationError when it
// also fails. The registry reports them with the loader's warnings.
//
// Problems and warnings name keys and lines, never the configured values:
// the registry masks the configuration's known secrets as a safety net
// only, and like Config.RedactText it leaves values shorter than four
// bytes alone, which would otherwise shred unrelated words (D-080).
type Warner interface {
	Warnings() []config.Problem
}

// Commander is implemented by a module that adds commands to the control
// socket, such as supervisor.status. The commands are declared by the
// unconfigured module, so they and their tiers are fixed for the life of
// the socket and never depend on the configuration (D-080). Each name is
// "<module>.<command>"; the registry checks names and tiers at Register.
type Commander interface {
	Commands() []api.Command
}

// Handler is implemented by the configured module of a Commander: it runs
// one of the declared commands. The daemon calls it only between a
// successful Start and Stop, and Stop waits for the calls in flight, so a
// module never handles a command while it starts or stops. Calls may be
// concurrent with each other and with the module's work. ctx ends with the
// client's exchange. args is a JSON object or empty.
//
// The result is encoded as JSON for the client. Results and error messages
// reach every peer of the command's tier: like events, they never carry
// secrets (D-080 shows URLs as scheme, host and port only).
type Handler interface {
	Handle(ctx context.Context, command string, args jsontext.Value) (any, *api.Error)
}

// Factory creates a fresh, unconfigured module.
type Factory func() Module
