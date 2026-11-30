package supervisor

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// adoptEnded ends the loop of worker while its process runs, lets idle
// pass, ends the process and starts a new loop, which adopts a process
// that has already ended: what a reset or a reload racing the process's
// exit does (B-022).
func adoptEnded(t *testing.T, r *rig, l *fakeLauncher, i int, idle time.Duration) {
	t.Helper()
	s := r.in.byName["worker"]
	if !r.in.endLoop(t.Context(), s) {
		t.Fatal("the loop did not end")
	}
	tick(idle)
	l.proc(i).end(exit1, nil)
	r.in.restartLoop(s, cause{})
	synctest.Wait()
}

// B-022: a process that has ended is never seen as recovered or as
// running: its end comes first, whatever timers are due. The race is a
// random select, so each case runs many times.
func TestAdoptedProcessThatEnded(t *testing.T) {
	const runs = 64
	t.Run("not recovered", func(t *testing.T) {
		for range runs {
			synctest.Test(t, func(t *testing.T) {
				l := &fakeLauncher{}
				in := mustConfigureProcs(t, loopFiles(), l)
				r := start(t, in, "")
				defer r.stop(t)
				synctest.Wait()
				crash(l, 0)
				tick(time.Second) // the retry runs, the incident is open
				r.drain()
				adoptEnded(t, r, l, 1, 2*time.Minute) // past stable_after
				if n := countTypes(r.drain())[EventServiceRecovered]; n != 0 {
					t.Fatalf("%d service_recovered for a process that had ended", n)
				}
				if s := statusOf(t, in, "worker"); s.State != string(HealthFailed) || s.Failures != 2 {
					t.Fatalf("status %+v", s)
				}
			})
		}
	})
	t.Run("not during startup", func(t *testing.T) {
		files := map[string]string{"supervisor/a.yaml": strings.Replace(loopService, "startup_grace: 0s", "startup_grace: 10s", 1)}
		for range runs {
			synctest.Test(t, func(t *testing.T) {
				l := &fakeLauncher{}
				in := mustConfigureProcs(t, files, l)
				r := start(t, in, "")
				defer r.stop(t)
				synctest.Wait()
				adoptEnded(t, r, l, 0, time.Minute) // past startup_grace
				evs := r.drain()
				if len(evs) != 1 || evs[0].Type != EventServiceFailed || evs[0].Attributes["startup"] != false {
					t.Fatalf("events %+v", evs)
				}
				if strings.Contains(r.logs.String(), "during_startup=true") {
					t.Fatal("logged as ended during startup")
				}
			})
		}
	})
}
