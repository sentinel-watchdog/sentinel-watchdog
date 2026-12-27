package executor

import (
	"context"
	"syscall"
	"testing"
	"time"
)

// Audit 1.0 F-96981bbb48: each program leads a session of its own. Linux
// lets a process join a group of its own session only, so no supervised
// program can enter, and keep alive, the group of another one.
func TestEachProgramHasItsOwnSession(t *testing.T) {
	e := newExecutor(t)
	var groups []Group
	for range 2 {
		p, err := e.Start(context.Background(), helper(t, "sleep", nil))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = p.Stop(context.Background(), syscall.SIGKILL, time.Second) }()
		groups = append(groups, p.Group())
	}
	for _, g := range groups {
		if g.Sid != g.Pgid {
			t.Errorf("group %+v: the program does not lead its session", g)
		}
	}
	if groups[0].Sid == groups[1].Sid {
		t.Errorf("two programs share session %d", groups[0].Sid)
	}
}
