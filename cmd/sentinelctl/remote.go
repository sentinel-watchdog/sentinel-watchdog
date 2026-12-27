package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/transport"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/api"
)

// reloadTimeout is how long sentinelctl reload waits by default.
const reloadTimeout = 2 * time.Minute

// remote runs a command of the control socket and prints its result.
func remote(cmd api.Command, args []string, stdout, stderr io.Writer) int {
	name := strings.NewReplacer(".", " ", "_", " ").Replace(strings.TrimPrefix(cmd.Name, "core."))
	flags := flag.NewFlagSet("sentinelctl "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	socket := flags.String("socket", config.DefaultSocket, "control socket of sentineld")
	asJSON := flags.Bool("json", false, "print the result as JSON")
	var limit *int
	switch cmd {
	case api.CoreAudit:
		limit = flags.Int("n", api.DefaultAuditLimit, fmt.Sprintf("number of records, 1 to %d", api.MaxAuditLimit))
	case api.CoreEvents:
		limit = flags.Int("n", api.DefaultEventsLimit, fmt.Sprintf("number of events, 1 to %d", api.MaxEventsLimit))
	case api.SupervisorLogs:
		limit = flags.Int("n", api.DefaultLogLines, fmt.Sprintf("number of lines, 1 to %d", api.MaxLogLines))
	}
	timeout := exchangeTimeout(cmd)
	if cmd == api.CoreReload {
		// The daemon allows twice daemon.shutdown_timeout (30s by default).
		flags.DurationVar(&timeout, "timeout", reloadTimeout, "how long to wait for the reload")
	}
	// Flags may come before or after the operands (supervisor status web -json).
	var operands []string
	for {
		if err := flags.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return exitOK
			}
			return exitUsage
		}
		if flags.NArg() == 0 {
			break
		}
		operands = append(operands, flags.Arg(0))
		args = flags.Args()[1:]
	}
	minOperands, maxOperands := 0, 0
	switch {
	case cmd == api.SupervisorStatus:
		maxOperands = 1 // a service name
	case cmd.TargetsName:
		minOperands, maxOperands = 1, 1 // the service to act on
	}
	if len(operands) > maxOperands {
		fmt.Fprintf(stderr, "sentinelctl %s: unexpected argument %q\n", name, operands[maxOperands])
		return exitUsage
	}
	if len(operands) < minOperands {
		fmt.Fprintf(stderr, "sentinelctl %s: name the service\n", name)
		return exitUsage
	}
	req := api.Request{Version: api.Version, Command: cmd.Name}
	switch {
	case cmd == api.SupervisorLogs:
		// The daemon checks both; a struct of a string and an int always encodes.
		req.Args, _ = json.Marshal(api.SupervisorLogsArgs{Name: operands[0], Limit: limit})
	case limit != nil:
		// The daemon checks the bounds: the CLI is not trusted. Both
		// commands take {"limit": n}; a struct of one int always encodes.
		req.Args, _ = json.Marshal(api.AuditArgs{Limit: limit})
	case cmd.TargetsName:
		req.Args, _ = json.Marshal(api.SupervisorActionArgs{Name: operands[0]}) // the daemon checks the name
	case len(operands) == 1:
		// The daemon checks the name.
		req.Args, _ = json.Marshal(api.SupervisorStatusArgs{Name: operands[0]}) // a struct of one string always encodes
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := transport.Call(ctx, *socket, req)
	if err != nil {
		fmt.Fprintln(stderr, "sentinelctl:", explain(err, *socket))
		if cmd == api.CoreReload && errors.Is(err, os.ErrDeadlineExceeded) {
			fmt.Fprintf(stderr, "sentinelctl: no answer within %s; the reload may still be running (see sentinelctl status)\n", timeout)
		}
		return exitFailure
	}
	if resp.Error != nil {
		if resp.Error.Code == api.CodeInvalidConfig {
			// One problem per line, each made safe for the terminal.
			fmt.Fprintln(stderr, "sentinelctl: the configuration was not reloaded; sentineld keeps the running one:")
			for line := range strings.Lines(resp.Error.Message) {
				fmt.Fprintln(stderr, "  "+printable(strings.TrimRight(line, "\n")))
			}
			return exitFailure
		}
		fmt.Fprintf(stderr, "sentinelctl: %s (%s)\n", printable(resp.Error.Message), printable(string(resp.Error.Code)))
		return exitFailure
	}
	if *asJSON || cmd == api.CoreConfigShow {
		out := resp.Result.Clone()
		if err := out.Indent(); err != nil {
			fmt.Fprintln(stderr, "sentinelctl: invalid result:", err)
			return exitFailure
		}
		fmt.Fprintln(stdout, terminalJSON(out))
		return exitOK
	}
	if err := render(stdout, cmd, resp.Result); err != nil {
		fmt.Fprintln(stderr, "sentinelctl: invalid result:", err)
		return exitFailure
	}
	return exitOK
}

// explain turns a connection error into advice for the operator.
func explain(err error, socket string) string {
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Sprintf("sentineld is not running (nothing listens on %s; use -socket for another path)", socket)
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return fmt.Sprintf("no access to %s: run as root or as a member of the socket's group (daemon.socket_group)", socket)
	case errors.Is(err, io.EOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "sentineld closed the connection without answering (too many clients, or it is stopping)"
	default:
		return err.Error()
	}
}

func render(w io.Writer, cmd api.Command, result jsontext.Value) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	switch cmd {
	case api.CoreStatus:
		var st api.Status
		if err := json.Unmarshal(result, &st); err != nil {
			return err
		}
		fmt.Fprintf(tw, "sentineld %s, up %s (since %s)\n\n", printable(st.Version),
			time.Duration(st.UptimeSeconds)*time.Second, st.StartedAt.Format(time.RFC3339))
		if len(st.ShutdownWaiting) > 0 {
			fmt.Fprintf(tw, "stopping: waits for %s to end\n\n", printable(strings.Join(st.ShutdownWaiting, ", ")))
		}
		modulesTable(tw, st.Modules)
		fmt.Fprintln(tw, "\nCHANNEL\tDELIVERED\tFAILED\tDROPPED\tSUPPRESSED\tSUPPRESSED LOST")
		for _, c := range st.Channels {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\n", printable(c.Name), c.Delivered, c.Failed, c.Dropped, c.Suppressed, c.SuppressedLost)
		}
		fmt.Fprintf(tw, "\nevents dropped: notifications %d, log %d\n", st.NotifyDropped, st.LogDropped)
		fmt.Fprintf(tw, "log records dropped: %d\n", st.LogRecordsDropped)
		for _, dir := range st.IgnoredDirs {
			fmt.Fprintf(tw, "ignored module directory: %s\n", printable(dir))
		}
		auditLine(tw, st.Audit)
		fmt.Fprintf(tw, "configuration: %s\n", printable(st.ConfigDigest))
		if r := st.LastReload; r != nil {
			fmt.Fprintf(tw, "last reload: %s at %s\n", printable(r.Result), r.At.UTC().Format(time.RFC3339))
		}
		if st.NotifyAbandoned > 0 {
			fmt.Fprintf(tw, "notifications abandoned by reloads: %d\n", st.NotifyAbandoned)
		}
	case api.CoreModules:
		var mods []api.ModuleInfo
		if err := json.Unmarshal(result, &mods); err != nil {
			return err
		}
		modulesTable(tw, mods)
	case api.CoreReload:
		var r api.ReloadResult
		if err := json.Unmarshal(result, &r); err != nil {
			return err
		}
		fmt.Fprintf(tw, "configuration reloaded: %s\n", printable(r.Digest))
		for _, l := range []struct {
			what  string
			names []string
		}{{"restarted", r.Restarted}, {"reconfigured", r.Reconfigured}, {"started", r.Started}, {"stopped", r.Stopped}, {"failed", r.Failed}} {
			if len(l.names) > 0 {
				fmt.Fprintf(tw, "%s: %s\n", l.what, printable(strings.Join(l.names, ", ")))
			}
		}
		for _, w := range r.Warnings {
			fmt.Fprintf(tw, "warning: %s\n", printable(w))
		}
	case api.CoreAudit:
		var a api.AuditResult
		if err := json.Unmarshal(result, &a); err != nil {
			return err
		}
		auditLine(tw, a.Audit)
		fmt.Fprintln(tw, "\nSEQ\tTIME\tACTOR\tACTION\tTARGET\tRESULT\tDETAIL")
		for _, r := range a.Records {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Seq, r.Time.UTC().Format(time.RFC3339), actor(r.Actor),
				printable(r.Action), printable(cmp.Or(r.Target, "-")), printable(r.Result), detail(r.Detail))
		}
		if a.Skipped > 0 {
			fmt.Fprintf(tw, "\n%d lines are not valid records\n", a.Skipped)
		}
	case api.CoreEvents:
		var r api.EventsResult
		if err := json.Unmarshal(result, &r); err != nil {
			return err
		}
		if len(r.Events) == 0 {
			fmt.Fprintln(tw, "no events since sentineld started")
		} else {
			fmt.Fprintln(tw, "TIME\tSEVERITY\tMODULE\tTYPE\tSOURCE\tMESSAGE")
			for _, e := range r.Events {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", when(e.Timestamp, "-"), printable(string(e.Severity)),
					printable(e.Module), printable(string(e.Type)), printable(e.Source), printable(e.Message))
			}
		}
		if r.Dropped > 0 {
			fmt.Fprintf(tw, "\n%d events were lost to a full queue since sentineld started; the journal has every one it logged\n", r.Dropped)
		}
	case api.SupervisorList:
		var l api.SupervisorListResult
		if err := json.Unmarshal(result, &l); err != nil {
			return err
		}
		if len(l.Services) == 0 && len(l.Jobs) == 0 {
			fmt.Fprintln(tw, "no services or jobs are supervised")
			break
		}
		if len(l.Services) > 0 {
			fmt.Fprintln(tw, "SERVICE\tTYPE\tSTATE\tSINCE")
			for _, s := range l.Services {
				state := printable(s.State)
				if s.Disabled {
					state += ", disabled"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", printable(s.Name), printable(s.Type), state, when(s.Since, "-"))
			}
		}
		if len(l.Jobs) > 0 {
			if len(l.Services) > 0 {
				fmt.Fprintln(tw)
			}
			fmt.Fprintln(tw, "JOB\tSCHEDULE\tZONE\tPHASE\tNEXT RUN\tLAST")
			for _, j := range l.Jobs {
				last := printable(j.LastResult)
				if last == "" {
					last = "-"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", printable(j.Name), printable(j.Schedule), printable(j.Timezone),
					printable(j.Phase), when(j.NextRun, "-"), last)
			}
		}
	case api.SupervisorStatus:
		var st api.SupervisorStatusResult
		if err := json.Unmarshal(result, &st); err != nil {
			return err
		}
		serviceStatus(tw, st)
	case api.SupervisorStart, api.SupervisorStop, api.SupervisorRestart, api.SupervisorEnable, api.SupervisorDisable,
		api.SupervisorReset:
		var r api.SupervisorActionResult
		if err := json.Unmarshal(result, &r); err != nil {
			return err
		}
		actionResult(tw, r)
	case api.SupervisorLogs:
		var r api.SupervisorLogsResult
		if err := json.Unmarshal(result, &r); err != nil {
			return err
		}
		logLines(tw, r)
	default:
		fmt.Fprintln(tw, string(result))
	}
	return tw.Flush()
}

// exchangeTimeout is how long the CLI waits for cmd: the daemon's bound and a
// little more, so that the daemon's answer arrives first.
func exchangeTimeout(cmd api.Command) time.Duration {
	if cmd.Timeout > 0 {
		return cmd.Timeout + time.Second
	}
	return transport.DefaultTimeout
}

// logLines prints supervisor.logs. A line is whatever a program or a local
// user wrote, so it goes through printable, and a tab cannot reach w's cells.
func logLines(w io.Writer, r api.SupervisorLogsResult) {
	if len(r.Lines) == 0 {
		fmt.Fprintln(w, "no lines")
	}
	for _, l := range r.Lines {
		if l.Time.IsZero() {
			fmt.Fprintln(w, printable(l.Text))
			continue
		}
		if l.RunID != "" {
			fmt.Fprintf(w, "%s %s %s\n", when(l.Time, "-"), printable(l.RunID), printable(l.Text))
			continue
		}
		fmt.Fprintf(w, "%s %s\n", when(l.Time, "-"), printable(l.Text))
	}
	if r.Truncated {
		fmt.Fprintln(w, "\nsome lines may be missing: a bound was reached or the source reported a problem; see sentineld's log")
	}
}

// serviceStatus prints supervisor.status: the module's counters, then one
// block per service.
func serviceStatus(w io.Writer, st api.SupervisorStatusResult) {
	fmt.Fprintf(w, "checks in flight: %d of %d\n", st.ChecksInFlight, st.MaxConcurrentChecks)
	if slices.ContainsFunc(st.Jobs, func(j api.JobStatus) bool { return j.ConcurrencyPolicy == "allow" }) {
		fmt.Fprintf(w, "overlapping job runs: at most %d\n", st.MaxConcurrentRuns)
	}
	if !st.ProcessesArmed {
		fmt.Fprintln(w, "process services and jobs: not started (modules.supervisor.processes is false)")
	}
	if st.StateNotSaved {
		fmt.Fprintln(w, "state file: NOT SAVED: the last save failed; a restart would forget what changed since")
	}
	if st.PendingCleanups > 0 {
		fmt.Fprintf(w, "process groups left by a previous run: %d not cleaned up yet\n", st.PendingCleanups)
	}
	if st.StateRecovered {
		fmt.Fprintln(w, "state file: was corrupt at start: moved aside; process recovery budgets treated as spent for one window")
	}
	if st.OutputDropped > 0 {
		fmt.Fprintf(w, "program output lines dropped: %d (the journal was not taking them)\n", st.OutputDropped)
	}
	for _, s := range st.Services {
		fmt.Fprintf(w, "\n%s (%s): %s\n", printable(s.Name), printable(s.Type), printable(s.State))
		row := func(key, format string, args ...any) { fmt.Fprintf(w, "  %s\t%s\n", key, fmt.Sprintf(format, args...)) }
		if s.Type == "process" {
			processRows(row, s)
			continue
		}
		if s.Type == "systemd" {
			unitRows(row, s)
		} else {
			row("endpoint", "%s", printable(s.Endpoint))
		}
		if s.Disabled != "" {
			row("disabled", "by %s: not checked", printable(s.Disabled))
		}
		if !s.Since.IsZero() {
			row("since", "%s", when(s.Since, ""))
		}
		row("interval, timeout", "%s, %s", printable(s.CheckInterval), printable(s.Timeout))
		if s.LastCheck.IsZero() {
			row("last check", "never")
		} else {
			row("last check", "%s, took %dms, waited %dms for a slot", when(s.LastCheck, ""), s.LastDurationMS, s.LastSlotWaitMS)
		}
		if s.LastFailure != "" {
			row("last failure", "%s", printable(s.LastFailure))
		}
		row("in a row", "%d failures, %d successes", s.ConsecutiveFailures, s.ConsecutiveSuccesses)
		row("checks", "%d, %d failed", s.Checks, s.Failures)
		if s.IncidentID != "" {
			row("incident", "%s", printable(s.IncidentID))
		}
		if !s.WaitingSince.IsZero() {
			row("waiting", "for a check slot since %s (max_concurrent_checks)", when(s.WaitingSince, ""))
		}
		if s.Stalled {
			row("stalled", "a timed-out check has not returned; no new check starts until it does")
		}
		if s.BlockedReason == blockedReload {
			row("blocked", "%s", reloadBlocked)
		}
	}
	for _, j := range st.Jobs {
		jobRows(w, j)
	}
}

// jobBlocked explains why the last launch of a job was refused.
var jobBlocked = map[string]string{
	"audit_unavailable":  "the launch could not be recorded in the audit log; retried while the slot is on time",
	"state_unavailable":  "the run could not be saved in the state file; retried while the slot is on time",
	"records_full":       "the state file holds as many process and run records as it may",
	"runs_full":          "the last slot found settings.max_concurrent_runs runs active",
	"reload_stop_failed": "the job's loop did not end for a reload; the new definition waits for the next one",
	"clock_behind_watermark": "the clock is behind the slots already consumed (it was wrong forward); the job waits for it, " +
		"or is reset at the next reload or start when more than a day ahead",
}

// jobRows prints one job of supervisor.status.
func jobRows(w io.Writer, j api.JobStatus) {
	fmt.Fprintf(w, "\n%s (job): %s\n", printable(j.Name), printable(j.Phase))
	row := func(key, format string, args ...any) { fmt.Fprintf(w, "  %s\t%s\n", key, fmt.Sprintf(format, args...)) }
	row("schedule", "%s in %s, timeout %s", printable(j.Schedule), printable(j.Timezone), printable(j.Timeout))
	row("policies", "concurrency %s, missed runs %s", printable(j.ConcurrencyPolicy), printable(j.MissedRuns))
	row("next run", "%s", when(j.NextRun, "-"))
	if j.CatchUpPending {
		row("catch-up", "pending: it waits, at most until the next regular slot")
	}
	if why, ok := jobBlocked[j.BlockedReason]; ok {
		row("blocked", "%s", why)
	}
	if j.BlockedReason == "clock_behind_watermark" {
		row("watermark", "%s", when(j.Watermark, ""))
	}
	for _, r := range j.ActiveRuns {
		pid := ""
		if r.Pid > 0 {
			pid = fmt.Sprintf(", pid %d", r.Pid)
		}
		row("run", "%s scheduled %s, %s%s", printable(r.RunID), when(r.Scheduled, ""), printable(r.Phase), pid)
	}
	if l := j.Last; l != nil {
		how := printable(l.Result)
		if l.Failure != "" {
			how += " (" + printable(l.Failure) + ")"
		}
		switch {
		case l.Signal != "":
			how += ", signal " + printable(l.Signal)
		case !l.Started.IsZero():
			how += fmt.Sprintf(", exit code %d", l.ExitCode)
		}
		row("last run", "%s, scheduled %s, ended %s", how, when(l.Scheduled, ""), when(l.Ended, ""))
	}
	row("runs", "%d: %d succeeded, %d failed, %d timed out", j.Runs, j.Succeeded, j.Failed, j.TimedOut)
	if j.Skipped > 0 {
		row("skipped", "%d slots while a run or record of the job was not over, or at max_concurrent_runs", j.Skipped)
	}
	if j.Missed > 0 {
		row("missed", "%d catch-ups; the last covered the slots from %s to %s", j.Missed, when(j.LastMissedFrom, ""), when(j.LastMissedTo, ""))
	}
}

// undecidedText explains why a check of a systemd service decided nothing.
var undecidedText = map[string]string{
	"systemd_unavailable": "systemd or its bus could not be read",
	"unit_changing":       "the unit changed while it was read; the next check decides",
	"unit_invalid":        "systemd answered something sentineld does not know (a newer systemd?); see the log",
	"unit_transition":     "the unit is starting, stopping or reloading, within transition_grace",
}

// unitRows prints what a systemd service adds: its unit and the unit's
// last state, the restarts systemd made, and why the last check decided
// nothing.
func unitRows(row func(key, format string, args ...any), s api.ServiceStatus) {
	if s.ActiveState == "" {
		row("unit", "%s: not read yet", printable(s.Unit))
	} else {
		row("unit", "%s: %s (%s)", printable(s.Unit), printable(s.ActiveState), printable(s.SubState))
	}
	if s.UnitRestarts > 0 {
		row("restarted by systemd", "%d times, seen between two checks", s.UnitRestarts)
	}
	if s.Undecided != "" {
		row("undecided", "%s: %s", printable(s.Undecided), undecidedText[s.Undecided])
	}
}

// The BlockedReasons of a service whose running instance did not stop:
// for a reload, whose new definition then waits (D-088), or for an
// operator's command (D-089). Both last until sentineld restarts.
const (
	blockedReload   = "reload_stop_failed"
	reloadBlocked   = blockedReload + ": the running instance did not stop for a reload; restart sentineld to apply the new definition"
	blockedOperator = "operator_stop_failed"
	operatorBlocked = blockedOperator + ": the process did not stop when asked; it runs until sentineld restarts"
)

// launchWaits are the phases of a process service whose launch failed or
// waits: a start that ends in one did not start it (review 3b-5 R3).
var launchWaits = map[string]bool{"start_failed": true, "blocked": true, "exhausted": true, "restarting": true, "exited": true}

// actionResult prints the result of an operator's command.
func actionResult(w io.Writer, r api.SupervisorActionResult) {
	name := printable(r.Name)
	done := map[string]string{"start": "started", "stop": "stopped", "restart": "restarted", "enable": "enabled",
		"disable": "disabled", "reset": "recovery budget renewed"}
	already := map[string]string{"start": "already running", "stop": "already stopped", "enable": "not disabled",
		"disable": "already disabled", "reset": "recovery budget already full"}
	switch {
	case !r.Done:
		fmt.Fprintf(w, "%s: %s in progress (phase %s); see sentinelctl supervisor status %s\n", name, printable(r.Action),
			printable(r.Phase), name)
	case r.Changed && launchWaits[r.Phase]:
		fmt.Fprintf(w, "%s: %s done, but the process is not running (phase %s); see sentinelctl supervisor status %s\n",
			name, printable(r.Action), printable(r.Phase), name)
	case r.Changed:
		fmt.Fprintf(w, "%s: %s\n", name, done[r.Action])
	default:
		fmt.Fprintf(w, "%s: %s, nothing to do\n", name, already[r.Action])
	}
	if r.NotSaved {
		fmt.Fprintln(w, "warning: the state file could not be written: a restart of sentineld would not remember this")
	}
}

// processRows prints the rows of a process service.
func processRows(row func(key, format string, args ...any), s api.ServiceStatus) {
	row("phase", "%s", printable(s.Phase))
	if s.Disabled != "" {
		row("disabled", "by %s: not run", printable(s.Disabled))
	}
	if s.StoppedBy != "" {
		row("stopped", "by %s: held until sentinelctl supervisor start %s", printable(s.StoppedBy), printable(s.Name))
	}
	if s.Pid != 0 {
		row("pid", "%d, up %s", s.Pid, time.Since(s.StartedAt).Truncate(time.Second))
	}
	if !s.Since.IsZero() {
		row("since", "%s", when(s.Since, ""))
	}
	row("starts", "%d, %d failed, %d restarts", s.Starts, s.Failures, s.Restarts)
	if s.MaxAttempts > 0 {
		row("recovery", "%d of %d attempts in the window", s.Attempts, s.MaxAttempts)
	}
	switch s.Phase { // the phase decides which wait is current (review 3b-3 R3)
	case "exhausted":
		if s.ResumeAt.IsZero() { // cooldown 0 (D-013)
			row("exhausted", "since %s, no attempt until sentinelctl supervisor reset %s", when(s.ExhaustedAt, "?"), printable(s.Name))
			break
		}
		row("exhausted", "since %s, next attempt after the cooldown, at %s", when(s.ExhaustedAt, "?"), when(s.ResumeAt, "?"))
	case "blocked":
		switch s.BlockedReason {
		case blockedReload:
			row("blocked", "%s", reloadBlocked)
		case blockedOperator:
			row("blocked", "%s", operatorBlocked)
		default:
			row("blocked", "%s; next try at %s", printable(s.BlockedReason), when(s.NextAttemptAt, "?"))
		}
	case "restarting":
		row("next attempt", "%s", when(s.NextAttemptAt, "?"))
	}
	if e := s.LastExit; e != nil {
		how := fmt.Sprintf("status %d", e.Code)
		if e.Signal != "" {
			how = "signal " + printable(strings.TrimPrefix(e.Signal, "signal "))
		}
		row("last exit", "%s at %s", how, when(e.At, ""))
	}
	if s.LastFailure != "" {
		row("last failure", "%s", printable(s.LastFailure))
	}
	if s.IncidentID != "" {
		row("incident", "%s", printable(s.IncidentID))
	}
	if s.OutputLost {
		row("output", "LOST: the output file failed; the rest of the output was discarded")
	}
	switch {
	case s.MemoryLimit == 0:
	case s.MemoryUnknown:
		row("memory", "UNKNOWN: samples fail; the limit of %s is not checked until one succeeds", mib(s.MemoryLimit))
	case !s.MemorySampledAt.IsZero():
		row("memory", "%s of %s, sampled at %s", mib(s.MemoryRSS), mib(s.MemoryLimit), when(s.MemorySampledAt, ""))
	default:
		row("memory", "limit %s", mib(s.MemoryLimit))
	}
}

// mib formats a size in bytes.
func mib(b uint64) string { return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20)) }

// when formats t in UTC, or none when t is zero.
func when(t time.Time, none string) string {
	if t.IsZero() {
		return none
	}
	return t.UTC().Format(time.RFC3339)
}

// auditLine says whether the audit chain is intact, and what a broken one
// means for the operator.
func auditLine(w io.Writer, a api.AuditStatus) {
	if a.Integrity == "ok" {
		fmt.Fprintf(w, "audit chain: ok, last record %d\n", a.Seq)
		return
	}
	fmt.Fprintf(w, "audit chain: %s (%s at %s): operate and admin requests are refused until the evidence is restored\n",
		strings.ToUpper(printable(a.Integrity)), printable(a.Reason), printable(a.Where))
}

func actor(a api.AuditActor) string {
	out := printable(a.Kind)
	if a.UID != nil {
		out += fmt.Sprintf(" uid %d", *a.UID)
	}
	if a.PID != 0 {
		out += fmt.Sprintf(" pid %d", a.PID)
	}
	return out
}

func detail(d map[string]string) string {
	if len(d) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(d))
	for _, k := range slices.Sorted(maps.Keys(d)) {
		parts = append(parts, printable(k)+"="+printable(d[k]))
	}
	return strings.Join(parts, " ")
}

func modulesTable(w io.Writer, mods []api.ModuleInfo) {
	fmt.Fprintln(w, "MODULE\tAVAILABILITY\tENABLED\tSTATE")
	for _, m := range mods {
		state := m.State
		if state == "" {
			state = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%t\t%s\n", printable(m.Name), printable(m.Availability), m.Enabled, printable(state))
	}
}

// terminalJSON returns indented JSON with every character a terminal could
// interpret written as an escape. JSON holds such characters only inside
// strings (the indentation apart), so the value stays the same.
func terminalJSON(v jsontext.Value) string {
	var b strings.Builder
	for _, r := range string(v) {
		switch {
		case r == '\n' || r == '\t' || unicode.IsGraphic(r):
			b.WriteRune(r)
		case r > 0xffff:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

// printable quotes a string that holds a character a terminal could
// interpret: the daemon is trusted, but text in it may come from outside.
func printable(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return !unicode.IsGraphic(r) }) >= 0 {
		return strconv.Quote(s)
	}
	return s
}
