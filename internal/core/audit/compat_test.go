package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The audit format of 1.0 (docs/compatibility.md): testdata/compat/audit
// holds a log written once by the 1.0 writer, with every actor kind and
// every result. Every 1.x verifies it and continues its chain. A failure
// means a stable surface broke: change the code, never the files.

// copyV1 copies the 1.0 log into a private state directory, as sentineld
// keeps it (0700, files 0600).
func copyV1(t *testing.T) string {
	t.Helper()
	return copyFrozen(t, "testdata/compat/audit", "audit.jsonl", "audit_head.json")
}

// copyFrozen copies the named files of a frozen log into a new private
// state directory. The names are literal: they are part of the format
// (operations.md).
func copyFrozen(t *testing.T, src string, names ...string) string {
	t.Helper()
	dir := newDir(t)
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, fileMode); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCompatAuditV1Verifies(t *testing.T) {
	dir := copyV1(t)
	l := openLog(t, dir, 0)
	if i := l.Integrity(); i.State != "ok" || i.Seq != 5 {
		t.Fatalf("1.0 log: %+v", i)
	}
	recs, _, err := l.Tail(context.Background(), 10)
	if err != nil || len(recs) != 5 {
		t.Fatalf("tail: %d records, %v", len(recs), err)
	}
	var kinds []ActorKind
	var results []Result
	for _, r := range recs {
		kinds, results = append(kinds, r.Actor.Kind), append(results, r.Result)
	}
	for _, k := range []ActorKind{ActorSocket, ActorSignal, ActorDaemon} {
		if !slices.Contains(kinds, k) {
			t.Errorf("actor kind %s not read", k)
		}
	}
	for _, r := range []Result{ResultIntent, ResultOK, ResultFailed, ResultDenied} {
		if !slices.Contains(results, r) {
			t.Errorf("result %s not read", r)
		}
	}
	if r := recs[0]; r.Action != "supervisor.restart" || r.Target != "web" || *r.Actor.UID != 1000 ||
		r.Actor.PID != 4242 || r.Detail["tier"] != "operate" || r.CorrelationID == "" {
		t.Errorf("first record %+v", r)
	}

	// The chain continues: the next record follows the 1.0 head, and a
	// restart finds it intact.
	next, err := l.Record(context.Background(), entry("core.reload", ResultIntent))
	if err != nil {
		t.Fatal(err)
	}
	if next.Seq != 6 || next.PrevHash != recs[4].Hash {
		t.Errorf("next record %d after %s, want 6 after %s", next.Seq, next.PrevHash, recs[4].Hash)
	}
	if i := integrityAfterReopen(t, l, dir, 0); i.State != StateOK || i.Seq != 6 {
		t.Errorf("after append and reopen: %+v", i)
	}
}

// Verification stays strict: one changed byte of a 1.0 record breaks the
// chain.
func TestCompatAuditV1Tampered(t *testing.T) {
	dir := copyV1(t)
	path := filepath.Join(dir, activeFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(data, []byte(`"result":"denied"`), []byte(`"result":"ok"    `), 1)
	if bytes.Equal(changed, data) {
		t.Fatal("nothing changed")
	}
	if err := os.WriteFile(path, changed, fileMode); err != nil {
		t.Fatal(err)
	}
	if i := openLog(t, dir, 0).Integrity(); i.State != "broken" || i.Reason != "bad_record" {
		t.Errorf("tampered 1.0 log: %+v", i)
	}
}

// A record holds exactly the 1.0 members: one more, even under a valid
// hash, is refused: an older release is not promised to read a newer
// log (D-108 (2)).
func TestCompatAuditRefusesUnknownMembers(t *testing.T) {
	body := `{"seq":1,"time":"2026-10-12T10:00:00Z","actor":{"kind":"daemon"},"action":"supervisor.stop",` +
		`"result":"ok","prev_hash":"sha256:` + strings.Repeat("0", 64) + `","origin":"x"}`
	sum := sha256.Sum256([]byte(body))
	line := strings.TrimSuffix(body, "}") + hashMember + hashPrefix + hex.EncodeToString(sum[:]) + `"}`
	if _, err := parse([]byte(line)); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("parse: %v", err)
	}
	if _, err := parse([]byte(strings.Replace(line, `,"origin":"x"`, "", 1))); err == nil {
		t.Error("control: a line whose hash no longer matches was accepted")
	}
}

// The values of 1.0 that `sentinelctl status`, `core.audit`, the event
// audit_integrity_broken and the records carry (D-108): readers compare
// them, so each keeps its value in every 1.x.
func TestCompatAuditValues(t *testing.T) {
	values := [][2]string{
		{StateOK, "ok"}, {StateBroken, "broken"},
		{ReasonUnreadable, "unreadable"}, {ReasonBadRecord, "bad_record"}, {ReasonTornTail, "torn_tail"},
		{ReasonGap, "gap"}, {ReasonAnchor, "anchor_missing"}, {ReasonHeadMissing, "head_missing"},
		{ReasonHeadCorrupt, "head_corrupt"}, {ReasonHeadAhead, "head_ahead"},
		{ReasonHeadMismatch, "head_mismatch"}, {ReasonWriteFailed, "write_failed"},
		{string(ActorSocket), "socket"}, {string(ActorSignal), "signal"}, {string(ActorDaemon), "daemon"},
		{string(ResultIntent), "intent"}, {string(ResultOK), "ok"}, {string(ResultFailed), "failed"},
		{string(ResultDenied), "denied"},
	}
	for _, v := range values {
		if got, want := v[0], v[1]; got != want {
			t.Errorf("%q is now %q", want, got)
		}
	}
}

// A rotated 1.0 log (five files, its oldest records dropped, so the head's
// anchor is not the start of the chain) verifies and continues in every
// 1.x.
func TestCompatAuditV1RotatedVerifies(t *testing.T) {
	dir := copyFrozen(t, "testdata/compat/audit-rotated", "audit.jsonl", "audit.jsonl.1", "audit.jsonl.2",
		"audit.jsonl.3", "audit.jsonl.4", "audit_head.json")
	l := openLog(t, dir, 0)
	if i := l.Integrity(); i.State != "ok" || i.Seq != 30 {
		t.Fatalf("rotated 1.0 log: %+v", i)
	}
	recs, _, err := l.Tail(context.Background(), 100)
	if err != nil || len(recs) != 10 || recs[0].Seq != 21 || recs[9].Target != "svc29" {
		t.Fatalf("tail: %d records, %v", len(recs), err)
	}
	if _, err := l.Record(context.Background(), entry("core.reload", ResultIntent)); err != nil {
		t.Fatal(err)
	}
	if i := integrityAfterReopen(t, l, dir, 0); i.State != "ok" || i.Seq != 31 {
		t.Errorf("after append and reopen: %+v", i)
	}
}
