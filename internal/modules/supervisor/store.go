package supervisor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/state"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/executor"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/systemd"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
)

// stateVersion is the schema of the supervisor's state file. A change of
// it needs a migration (D-015: another version is refused, never
// overwritten). Version 2 (D-086) added the process groups and the
// process counters, with optional fields added by the later 3b
// sub-phases; v0.2.0 is the first release that writes it. Version 3
// (D-093) adds systemd services: their failure codes would make v0.2.0
// treat the file as corrupt and spend every recovery budget, so it must
// refuse the file instead (Codex's phase critique C13, review 3c-1 F5).
// Phase 3c added its later fields to it as optional ones: the restart
// baseline and restart times of systemd services (D-095), and the jobs'
// states and run records (D-097). v0.3.0 is the first release that writes
// schema 3, so no binary reads it without them; a new field of a later
// phase needs a new version.
const stateVersion = 3

// migrations bring older state files to stateVersion. Versions 2 and 3
// only add: version 1 data is valid version 2 data, and version 2 data
// valid version 3 data.
var migrations = map[int]state.Migration{
	1: func(data json.RawMessage) (json.RawMessage, error) { return data, nil },
	2: func(data json.RawMessage) (json.RawMessage, error) { return data, nil },
}

// fileState is the supervisor's state file. It never holds a URL, a
// header, a body, a command, its arguments or its environment
// (ADR-0011): only what keeps events from repeating across restarts, and
// what a later run needs to kill a process group left behind.
type fileState struct {
	Services map[string]serviceState `json:"services"`
	// Groups are the process groups launched and not yet seen to end, by
	// service name. They are kept apart from Services, whose entries
	// follow the configuration: a removed or changed service keeps its
	// record until the group is known to be gone (D-084 (2)).
	Groups map[string]groupRecord `json:"groups,omitempty"`
	// Jobs are the configured jobs' states by name; Runs the runs that are
	// not over, by run id (3c-4a). Runs outlive their job's definition.
	Jobs map[string]jobState  `json:"jobs,omitempty"`
	Runs map[string]runRecord `json:"runs,omitempty"`
}

// groupRecord is executor.Group as stored.
type groupRecord struct {
	Pgid  int    `json:"pgid"`
	Sid   int    `json:"sid"`
	Start uint64 `json:"start"`
	Boot  string `json:"boot"`
}

func recordOf(g executor.Group) groupRecord {
	return groupRecord{Pgid: g.Pgid, Sid: g.Sid, Start: g.Start, Boot: g.Boot}
}

func (r groupRecord) group() executor.Group {
	return executor.Group{Pgid: r.Pgid, Sid: r.Sid, Start: r.Start, Boot: r.Boot}
}

// exitRecord is how a process last ended.
type exitRecord struct {
	Code   int       `json:"code"`
	Signal string    `json:"signal,omitempty"`
	At     time.Time `json:"at"`
}

// serviceState is what is kept of one service.
type serviceState struct {
	// Digest names the definition the state belongs to (digestOf): a
	// changed definition starts again from unknown.
	Digest               string    `json:"digest"`
	Health               Health    `json:"health"`
	Since                time.Time `json:"since,omitzero"`
	ConsecutiveFailures  int       `json:"consecutive_failures"`
	ConsecutiveSuccesses int       `json:"consecutive_successes"`
	LastCheck            time.Time `json:"last_check,omitzero"`
	LastFailure          Failure   `json:"last_failure,omitempty"`
	// IncidentID is the service_failed event's id while the service is
	// failed: its service_recovered carries it as correlation id.
	IncidentID string `json:"incident_id,omitempty"`
	Checks     uint64 `json:"checks"`
	Failures   uint64 `json:"failures"`
	// Process services: how many times the process was started, and how
	// it last ended.
	Starts   uint64      `json:"starts,omitempty"`
	LastExit *exitRecord `json:"last_exit,omitempty"`
	// Recovery of process services (D-014): the attempts in the window
	// and when the budget was spent (budget); how many automatic
	// restarts were launched.
	Attempts    []time.Time `json:"attempts,omitempty"`
	ExhaustedAt time.Time   `json:"exhausted_at,omitzero"`
	Restarts    uint64      `json:"restarts,omitempty"`
	// What operators asked (D-020, D-089): the service is not run or
	// checked (supervisor disable), or its process is held stopped
	// (supervisor stop). They follow the name, not the definition.
	Disabled bool `json:"disabled,omitempty"`
	Stopped  bool `json:"stopped,omitempty"`
	// systemd services (D-095): the restart baseline (unitBase); the
	// restarts by systemd seen so far; those inside the flapping window
	// (at most the threshold, in order) and when service_flapping was
	// last emitted.
	UnitBoot         string      `json:"unit_boot,omitempty"`
	UnitInvocation   string      `json:"unit_invocation,omitempty"`
	UnitNRestarts    uint32      `json:"unit_nrestarts,omitempty"`
	UnitRestarts     uint64      `json:"unit_restarts,omitempty"`
	UnitRestartTimes []time.Time `json:"unit_restart_times,omitempty"`
	FlappingAt       time.Time   `json:"flapping_at,omitzero"`
	// UnitOwnRestart is unitBase.Own.
	UnitOwnRestart string `json:"unit_own_restart,omitempty"`
	// UnitCounter is the unit's restart count as last read (countRestarts).
	UnitCounter unitCounter `json:"unit_counter,omitzero"`
}

// unitCounter is a unit's restart count (NRestarts) as last read, in any
// state: systemd's automatic restarts are its increases (review 3c-2 R4).
// It knows whose count it is: the unit's canonical name (ID; "" before
// the first read: then all of it is zero), the boot it was read in ("":
// unknown), and Own, sentineld's restart already applied to it (the
// invocation that restart replaced). Every read moves it, in every state
// (review 3c-2 R11 to R13).
//
// It is kept apart from unitBase on purpose: unitBase is the health
// baseline, moved only by an active read (a restart seen there is one
// failed check), while the count moves at every read, so that a unit
// caught in auto-restart at each check is still counted (review panel
// S1/G1; lens-overengineering found both justified).
type unitCounter struct {
	Count uint32 `json:"count,omitempty"`
	ID    string `json:"id,omitempty"`
	Boot  string `json:"boot,omitempty"`
	Own   string `json:"own,omitempty"`
}

func (st serviceState) base() unitBase {
	return unitBase{Boot: st.UnitBoot, Invocation: st.UnitInvocation, NRestarts: st.UnitNRestarts, Own: st.UnitOwnRestart}
}

func (st *serviceState) setBase(b unitBase) {
	st.UnitBoot, st.UnitInvocation, st.UnitNRestarts, st.UnitOwnRestart = b.Boot, b.Invocation, b.NRestarts, b.Own
}

func (st serviceState) budget() budget {
	return budget{Attempts: st.Attempts, ExhaustedAt: st.ExhaustedAt}
}

// setBudget stores b, whose slice must be its own: trim and reserve
// return fresh ones, and save clones it (C6).
func (st *serviceState) setBudget(b budget) {
	st.Attempts, st.ExhaustedAt = b.Attempts, b.ExhaustedAt
}

var (
	digestRe   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	incidentRe = regexp.MustCompile(`^[0-9a-f]{32}$`) // model.NewEventID
	// invocationRe is a unit's InvocationID as systemd.UnitState holds it.
	invocationRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	bootRe       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// signalRe is a signal name as the executor reports it.
	signalRe = regexp.MustCompile(`^(SIG[A-Z0-9]{2,8}|signal [1-9][0-9]?)$`)
)

// Bounds of a group record: PID_MAX_LIMIT on 64-bit Linux, and pid 1's
// group is never one sentineld started.
const (
	minPgid = 2
	maxPgid = 4 << 20
)

// Validate checks what a state file from a previous run claims; a file
// that fails it is corrupt and moved aside (state.Load).
func (f *fileState) Validate() error {
	if len(f.Services) > maxServices {
		return fmt.Errorf("more than %d services", maxServices)
	}
	for name, s := range f.Services {
		if !api.ValidName(name) {
			return errors.New("invalid service name")
		}
		switch {
		case !digestRe.MatchString(s.Digest):
			return fmt.Errorf("service %s: invalid digest", name)
		case s.Health != HealthUnknown && s.Health != HealthHealthy && s.Health != HealthFailed:
			return fmt.Errorf("service %s: invalid health", name)
		case !s.LastFailure.known():
			return fmt.Errorf("service %s: invalid failure code", name)
		case s.ConsecutiveFailures < 0 || s.ConsecutiveFailures > maxStreak ||
			s.ConsecutiveSuccesses < 0 || s.ConsecutiveSuccesses > maxStreak:
			return fmt.Errorf("service %s: invalid counters", name)
		case (s.Health == HealthFailed) != incidentRe.MatchString(s.IncidentID) ||
			(s.Health != HealthFailed && s.IncidentID != ""):
			return fmt.Errorf("service %s: an incident belongs to a failed service only", name)
		case s.LastExit != nil && (s.LastExit.Code < -1 || s.LastExit.Code > 255 ||
			(s.LastExit.Signal != "" && !signalRe.MatchString(s.LastExit.Signal))):
			return fmt.Errorf("service %s: invalid last exit", name)
		case !validAttempts(s.Attempts):
			return fmt.Errorf("service %s: invalid recovery attempts", name)
		case !s.ExhaustedAt.IsZero() && s.Health != HealthFailed:
			return fmt.Errorf("service %s: only a failed service is exhausted", name)
		case s.Restarts > s.Starts:
			return fmt.Errorf("service %s: more restarts than starts", name)
		case s.UnitBoot != "" && !bootRe.MatchString(s.UnitBoot),
			s.UnitInvocation != "" && !invocationRe.MatchString(s.UnitInvocation),
			s.UnitBoot != "" && s.UnitInvocation == "",
			s.UnitInvocation == "" && s.UnitNRestarts != 0,
			s.UnitOwnRestart != "" && !invocationRe.MatchString(s.UnitOwnRestart):
			return fmt.Errorf("service %s: invalid restart baseline", name)
		case !validAttempts(s.UnitRestartTimes):
			return fmt.Errorf("service %s: invalid restart times", name)
		case !validCounter(s.UnitCounter):
			return fmt.Errorf("service %s: invalid restart count", name)
		}
	}
	if len(f.Groups) > maxGroups {
		return fmt.Errorf("more than %d process groups", maxGroups)
	}
	for name, g := range f.Groups {
		switch {
		case !api.ValidName(name):
			return errors.New("invalid service name of a process group")
		case !validGroup(g):
			return fmt.Errorf("service %s: invalid process group", name)
		}
	}
	return f.validateJobs()
}

// validAttempts reports whether attempts are a stored budget: at most
// maxMaxAttempts, none zero, in non-decreasing order (equal times are
// valid: a clamped clock and a recovered state produce them).
func validAttempts(attempts []time.Time) bool {
	if len(attempts) > maxMaxAttempts {
		return false
	}
	for i, t := range attempts {
		if t.IsZero() || (i > 0 && t.Before(attempts[i-1])) {
			return false
		}
	}
	return true
}

// validCounter reports whether c is a stored unitCounter: empty, or a
// unit's name with an optional boot and own restart.
func validCounter(c unitCounter) bool {
	if c.ID == "" {
		return c == unitCounter{}
	}
	_, err := systemd.ParseUnitName(c.ID)
	return err == nil && (c.Boot == "" || bootRe.MatchString(c.Boot)) && (c.Own == "" || invocationRe.MatchString(c.Own))
}

// maxGroups bounds the group records: one per configured service, and as
// many of services removed while their group could not be cleaned up.
const maxGroups = 2 * maxServices

// digestOf names what a service's state depends on, by type: a changed
// definition starts again from unknown (D-082). The routes are left out,
// so changing them keeps an open incident (D-080 (3)). Secrets in the
// definition (URL, headers, body, environment) are in the hash, so a
// low-entropy one could be guessed from the state file; that file is
// root-only (0600) and the digest is never shown.
func digestOf(s Service) string {
	switch s.Type {
	case typeProcess:
		return digestProcess(s)
	case typeSystemd:
		return digestUnit(s)
	}
	return digestHTTP(s)
}

// digestUnit covers a systemd service's unit, timeout, transition_grace
// and failure policy; the check interval is left out, as for http.
func digestUnit(s Service) string {
	d := newDigester()
	d.field("systemd-v1")
	d.field(s.Unit.Name.String())
	d.field(int64(s.Timeout))
	d.field(int64(s.Unit.TransitionGrace))
	d.field(s.Policy.Failures)
	d.field(s.Policy.Successes)
	return d.sum()
}

// digester writes each field as a netstring (length:bytes), so that no
// value can be mistaken for a separator.
type digester struct{ h hash.Hash }

func newDigester() digester { return digester{sha256.New()} }

func (d digester) field(v any) {
	str := fmt.Sprint(v)
	fmt.Fprintf(d.h, "%d:%s,", len(str), str)
}

func (d digester) sum() string { return "sha256:" + hex.EncodeToString(d.h.Sum(nil)) }

// digestProcess covers how the process runs: program, arguments, identity
// (as configured and as resolved), directory, environment, output and the
// stop and startup settings.
func digestProcess(s Service) string {
	d := newDigester()
	d.field("process-v1")
	pr := s.Process
	d.field(pr.Command)
	d.field(pr.Script)
	d.field(len(pr.Args))
	for _, a := range pr.Args {
		d.field(a)
	}
	d.field(pr.User)
	d.field(pr.Group)
	if pr.Cred != nil {
		d.field(fmt.Sprintf("%d:%d:%v", pr.Cred.UID, pr.Cred.GID, pr.Cred.Groups))
	} else {
		d.field("-")
	}
	d.field(pr.WorkingDir)
	d.field(len(pr.Env))
	for _, kv := range pr.Env {
		d.field(kv)
	}
	d.field(pr.Output.Kind)
	d.field(pr.Output.File)
	d.field(uint32(pr.Output.Mode))
	d.field(int(pr.StopSignal))
	d.field(int64(pr.StopTimeout))
	d.field(int64(pr.StartupGrace))
	return d.sum()
}

// digestJob covers what a run of j does and when it runs: the program as
// for a process service, the schedule, the zone it is read in, the
// timeout and the policies. Not in it: enabled and the route, as for
// services, and on_shutdown, which changes no run's slot (D-119). A changed
// digest starts the job from now (Q3).
func digestJob(j Job) string {
	d := newDigester()
	d.field("job")
	d.field(digestProcess(Service{Type: typeProcess, Process: j.Program}))
	d.field(j.Expr)
	d.field(j.zoneName())
	d.field(j.Timeout.String())
	d.field(j.Concurrency)
	d.field(j.Missed)
	return d.sum()
}

// digestHTTP covers an http service's target, timeout, failure policy and
// the whole request and what it expects; the check interval is left out.
// Its fields and their order are those of v0.1.0, so an upgrade keeps the
// state of every http service.
func digestHTTP(s Service) string {
	d := newDigester()
	field := d.field
	field("v2")
	field(s.Type)
	field(s.URL.String())
	field(int64(s.Timeout))
	field(s.Policy.Failures)
	field(s.Policy.Successes)
	hs := s.HTTP
	field(hs.Method)
	names := slices.Sorted(maps.Keys(hs.Headers))
	field(len(names))
	for _, name := range names {
		field(name)
		field(hs.Headers[name])
	}
	field(hs.Body)
	field(len(hs.SuccessCodes))
	for _, c := range hs.SuccessCodes {
		field(c)
	}
	field(hs.BodyContains)
	field(hs.FollowRedirects)
	field(hs.Address)
	field(hs.TLS.CAFile)
	field(hs.TLS.ServerName)
	field(hs.TLS.InsecureSkipVerify)
	field(hs.TLSMinVersion)
	return d.sum()
}

// reconcile returns the state each configured service starts from: what
// was kept for its definition, or a fresh unknown state that keeps what
// operators asked of the name (review 3b-5 C5: a changed command does not
// start a service an operator stopped). changed reports whether the file
// should be written again (an entry was reset, added or removed). The
// group records are not touched: they outlive the definitions.
func reconcile(kept *fileState, services []*service) (changed bool) {
	var old map[string]serviceState
	if kept != nil {
		old = kept.Services
	}
	for _, s := range services {
		st, ok := old[s.def.Name]
		if ok && st.Digest == s.digest {
			s.st = st
			continue
		}
		s.st = serviceState{Digest: s.digest, Health: HealthUnknown, Disabled: st.Disabled,
			Stopped: st.Stopped && s.def.Type == typeProcess}
		changed = true
	}
	return changed || len(old) != len(services)
}
