package notify

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/jsonshape"
	"github.com/sentinel-watchdog/sentinel-watchdog/pkg/model"
)

// The webhook payload keeps the shape of 1.0 in every 1.x
// (docs/compatibility.md): the body the dispatcher sends, every optional
// member filled, is compared with the frozen sample. A failure means a
// stable surface broke: change the code, not the sample, unless the change
// waits for 2.0.
func TestCompatPayload(t *testing.T) {
	ops := newFakeSender(0)
	ch := testChannel("ops")
	ch.RepeatInterval = config.Duration(10 * time.Minute)
	h := start(t, []config.Channel{ch}, map[string]*fakeSender{"ops": ops}, all("ops"), 8)
	e := model.Event{ID: "2b40ca01bcb2b00de9382e93abbc25a2", Timestamp: h.clock.Now(), Hostname: "web1",
		SentinelVersion: "1.0.0", Module: "supervisor", Source: "web", SourceType: "http",
		Type: "service_failed", Severity: model.SeverityError, State: "failed", PreviousState: "healthy",
		Message: "service web failed", CorrelationID: "2b40ca01bcb2b00de9382e93abbc25a2",
		Metadata:   map[string]string{"site": "eu-1"},
		Attributes: map[string]any{"failure": "timeout", "consecutive_failures": 3}}
	h.events <- e
	wait(t, ops, 1)
	h.events <- e               // held back by repeat_interval
	h.events <- testEvent("db") // delivered: the dispatcher has handled e by then
	wait(t, ops, 1)
	h.clock.Advance(10 * time.Minute)
	h.events <- e // delivered with suppressed_count 1
	wait(t, ops, 1)

	ops.mu.Lock()
	got := ops.bodies[len(ops.bodies)-1]
	ops.mu.Unlock()
	missing, err := jsonshape.MissingFrom("testdata/compat/payload.json", got)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range missing {
		t.Errorf("payload lost %s (docs/compatibility.md); got %s", m, got)
	}
	// Receivers branch on the version: it stays 1 in every 1.x.
	var p struct {
		PayloadVersion int `json:"payload_version"`
	}
	if err := json.Unmarshal(got, &p); err != nil || p.PayloadVersion != 1 {
		t.Errorf("payload_version %d (%v), want 1", p.PayloadVersion, err)
	}
}
