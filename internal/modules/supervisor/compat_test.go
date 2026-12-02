package supervisor

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/events"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/jsonshape"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/module"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/executor"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/platform/systemd"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

// The 1.x compatibility tests of the supervisor (docs/compatibility.md,
// D-108).
// Each compares what the real code produces with a frozen 1.0 sample under
// testdata/compat. A failure means a stable surface broke: change the
// code, not the sample, unless the change waits for 2.0.

var compatT0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

// compatServices holds one service of each type and a job, with recovery
// and a memory limit, so that every optional status field can be filled.
const compatServices = "version: 1\nservices:\n" +
	"  - {name: web, url: \"https://web.example.org/health?token=x\"}\n" +
	"  - name: db\n    unit: postgresql.service\n    recovery: {max_attempts: 3, window: 30m, cooldown: 1h}\n" +
	"  - name: worker\n    command: /bin/sh\n    user: worker\n" +
	"    recovery: {max_attempts: 5, window: 10m, cooldown: 10m}\n    limits: {memory: 512MiB}\n" +
	"jobs:\n  - {name: backup, schedule: \"@daily\", command: /bin/sh, user: worker}\n"

// compatInstance is a configured, not started, supervisor whose services
// and job are in the state that shows every optional field.
func compatInstance(t *testing.T) *instance {
	t.Helper()
	in := mustConfigureProcs(t, map[string]string{"supervisor/all.yaml": compatServices}, &fakeLauncher{})
	in.rt = module.Runtime{Clock: clock.NewFake(compatT0)}
	t1 := compatT0.Add(-time.Hour)
	for _, s := range in.services {
		s.st.Health, s.st.Since, s.st.LastCheck, s.st.LastFailure = HealthFailed, t1, t1, FailureCheck
		s.st.ConsecutiveFailures, s.st.IncidentID, s.st.Checks, s.st.Failures = 3, strings.Repeat("ab", 16), 9, 3
		s.prev = HealthHealthy
		s.waitingSince, s.stalled, s.blocked, s.phase = t1, true, phaseBlocked, phaseRestarting
		s.st.Starts, s.st.Restarts, s.st.Attempts, s.st.ExhaustedAt = 4, 3, []time.Time{t1}, t1
		s.nextAttemptAt, s.resumeAt = compatT0.Add(time.Minute), compatT0.Add(time.Hour)
		s.st.Disabled, s.st.Stopped = true, true
		switch s.def.Type {
		case typeSystemd:
			s.unit.last = systemd.UnitState{ID: "postgresql.service", Active: "failed", Sub: "failed"}
			s.undecided, s.st.UnitRestarts = "unit_unsettled", 2
		case typeProcess:
			s.pid, s.startedAt, s.outputLost = 4242, t1, true
			s.memRSS, s.memSampledAt, s.memUnknown = 600<<20, t1, true
			s.st.LastExit = &exitRecord{Code: 1, Signal: "SIGKILL", At: t1}
		}
	}
	in.runRecs = map[string]runRecord{} // made by Start
	for _, j := range in.jobs {
		j.blocked, j.nextRun = blockedRunsFull, compatT0.Add(time.Hour)
		j.st.Through, j.st.Runs, j.st.Succeeded, j.st.Failed, j.st.TimedOut, j.st.Skipped, j.st.Missed = t1, 5, 1, 1, 1, 1, 1
		j.st.LastMissed = &missedRecord{From: t1, To: t1.Add(time.Minute)}
		j.st.Last = &runResult{RunID: strings.Repeat("cd", 16), Scheduled: t1, Started: t1, Ended: t1.Add(time.Second),
			Result: resultFailed, Failure: failureSignal, Code: -1, Signal: "SIGTERM"}
		j.catchUp = true
		in.runRecs[strings.Repeat("ef", 16)] = runRecord{Job: j.def.Name, Phase: runRunning, Scheduled: compatT0, Started: compatT0}
	}
	return in
}

// supervisor.list and supervisor.status keep the shape of 1.0, for every
// type of service and for jobs.
func TestCompatStatus(t *testing.T) {
	in := compatInstance(t)
	list, err := json.Marshal(in.list())
	if err != nil {
		t.Fatal(err)
	}
	compareShape(t, "supervisor.list.json", list)
	st, apiErr := in.status("")
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	status, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	compareShape(t, "supervisor.status.json", status)
}

// supervisor.logs keeps the shape of 1.0: a job's line read back from the
// journal has its time and its run id.
func TestCompatLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const runID = "0123456789abcdef0123456789abcdef"
		services := logsServices + "jobs:\n  - {name: nightly, schedule: \"0 0 * * *\", command: /bin/sh}\n"
		l := &fakeLauncher{journal: journalAnswers(sourceLine(3, "done", runID))}
		r := logsServiceWith(t, services, &fakeUnits{}, l, (&fakeJournal{}).send)
		defer r.r.stop(t)
		synctest.Wait()
		res, apiErr := r.logs(t, `{"name":"nightly","limit":9}`)
		if apiErr != nil {
			t.Fatal(apiErr)
		}
		got, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		compareShape(t, "supervisor.logs.json", got)
	})
}

// Every event type of 1.0 keeps its owner and its severity: an event
// published without a severity gets the 1.0 one.
func TestCompatEventTypes(t *testing.T) {
	reg := events.NewRegistry()
	if err := reg.Register(moduleName, eventSpecs...); err != nil {
		t.Fatal(err)
	}
	bus := events.NewBus(reg, events.Options{})
	defer bus.Close()
	sub := bus.Subscribe(64)
	for _, line := range compatLines(t, "event-types.txt") {
		f := strings.Fields(line)
		if len(f) != 3 {
			t.Fatalf("bad line %q", line)
		}
		mod, typ, severity := f[0], model.EventType(f[1]), model.Severity(f[2])
		e := model.Event{Module: mod, Source: "x", SourceType: model.SourceTypeModule, Type: typ, Message: "m"}
		if _, err := bus.Publish(e); err != nil {
			t.Errorf("%s %s: %v", mod, typ, err)
			continue
		}
		select {
		case got := <-sub.Events():
			if got.Severity != severity {
				t.Errorf("%s: severity %s, want %s", typ, got.Severity, severity)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: not delivered", typ)
		}
	}
}

// The attributes of each 1.0 event variant keep their names and JSON
// kinds, and each its source type (D-108).
func TestCompatEventAttributes(t *testing.T) {
	in := compatInstance(t)
	svc := map[string]*service{}
	for _, s := range in.services {
		svc[s.def.Name] = s
	}
	web, db, worker := svc["web"], svc["db"], svc["worker"]
	id := strings.Repeat("ab", 16)
	exitCode := &executor.Exit{Code: 1}
	exitSignal := &executor.Exit{Code: -1, Signal: "SIGKILL"}
	worker.over = &memoryOver{rss: 600 << 20, incident: id}
	memory := processFailedEvent(worker, id, exitSignal, false)
	worker.over = nil
	started := compatT0.Add(-time.Minute)
	run := func(r runResult) runResult {
		r.RunID, r.Scheduled = id, compatT0.Add(-time.Hour)
		return r
	}
	variants := map[string]model.Event{
		"service_failed http":                failedEvent(web, id),
		"service_failed systemd":             failedEvent(db, id),
		"service_failed process start":       processFailedEvent(worker, id, nil, false),
		"service_failed process exit":        processFailedEvent(worker, id, exitCode, true),
		"service_failed process signal":      processFailedEvent(worker, id, exitSignal, false),
		"service_failed process memory":      memory,
		"service_recovered http":             recoveredEvent(web, id, time.Minute),
		"service_recovered systemd":          recoveredEvent(db, id, time.Minute),
		"service_recovered process":          processRecoveredEvent(worker, id, time.Minute),
		"service_restarted process":          restartedEvent(worker, attempt{n: 1, trigger: triggerFailure, correlation: id}),
		"service_restarted systemd":          restartedEvent(db, attempt{n: 1, trigger: triggerFailure, correlation: id}),
		"service_recovery_exhausted process": exhaustedEvent(worker, id, compatT0),
		"service_recovery_exhausted systemd": exhaustedEvent(db, id, compatT0),
		"service_flapping systemd":           flappingEvent(db, 3),
		"job_succeeded":                      jobEvent("backup", run(runResult{Started: started, Ended: compatT0, Result: resultSucceeded})),
		"job_failed exit":                    jobEvent("backup", run(runResult{Started: started, Ended: compatT0, Result: resultFailed, Failure: failureExitCode, Code: 2})),
		"job_failed signal":                  jobEvent("backup", run(runResult{Started: started, Ended: compatT0, Result: resultFailed, Failure: failureSignal, Code: -1, Signal: "SIGKILL"})),
		"job_failed launch":                  jobEvent("backup", run(runResult{Ended: compatT0, Result: resultFailed, Failure: failureLaunch, Code: -1})),
		"job_failed abandoned":               jobEvent("backup", run(runResult{Started: started, Ended: compatT0, Result: resultFailed, Failure: failureAbandon, Code: -1})),
		"job_timeout":                        jobEvent("backup", run(runResult{Started: started, Ended: compatT0, Result: resultTimedOut, Code: -1, Signal: "SIGKILL"})),
	}
	doc := map[string]any{}
	for name, e := range variants {
		if !strings.HasPrefix(name, string(e.Type)) {
			t.Errorf("variant %q builds a %s event", name, e.Type)
		}
		doc[name] = map[string]any{"source_type": e.SourceType, "attributes": e.Attributes}
	}
	got, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	compareShape(t, "event-attributes.json", got)
	data, err := os.ReadFile("testdata/compat/event-attributes.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]struct {
		SourceType model.SourceType `json:"source_type"`
	}
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	for name, w := range want {
		if e, ok := variants[name]; !ok || e.SourceType != w.SourceType {
			t.Errorf("%s: source_type %q, want %q", name, e.SourceType, w.SourceType)
		}
	}
}

// compareShape fails when got lacks a path or kind of the frozen sample.
func compareShape(t *testing.T, sample string, got []byte) {
	t.Helper()
	missing, err := jsonshape.MissingFrom(filepath.Join("testdata/compat", sample), got)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range missing {
		t.Errorf("%s: lost %s (docs/compatibility.md); got %s", sample, m, got)
	}
}

// compatLines returns the lines of a frozen sample, without comments and
// blank lines.
func compatLines(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata/compat", name))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}
