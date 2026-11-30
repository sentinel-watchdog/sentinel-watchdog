package logging

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Limits of the queue in front of the log destination: about a minute of
// a busy daemon's records, and a bound on the memory they hold.
const (
	queueRecords = 4096
	queueBytes   = 4 << 20
)

// limits bound the queue of an Async; tests use smaller ones.
type limits struct {
	records int // records waiting to be written
	bytes   int // their total size
}

// Async is a log destination that never blocks the code that logs (B-004):
// records wait in a bounded queue and one goroutine, the owner, writes them
// out. A record that does not fit, or whose write fails or is short, is
// dropped and counted; after the next write that succeeds, the owner
// writes one record saying how many were lost. The queue exists because a
// destination that stops reading (a full stderr pipe, a stalled journald)
// would otherwise stop every goroutine that logs, shutdown included.
//
// The audit log never goes through it: only its mirror in the log can be
// dropped, never audit.jsonl.
type Async struct {
	out    io.Writer
	notice func(dropped uint64) []byte // the drop record, in the log's format
	queue  chan []byte                 // closed by Close, under mu; drained by run
	max    int64
	size   atomic.Int64 // bytes waiting in queue

	dropped    atomic.Uint64 // every record lost, for status
	unreported atomic.Uint64 // lost since the last drop record

	mu     sync.RWMutex // Write holds it to send, Close to close queue
	closed bool
	done   chan struct{} // closed when the owner has written everything

	torn bool // the last write left part of a line; the owner's alone
}

// NewAsync returns a logger as New does, whose records go to the output
// through an Async. The format is chosen on the output itself, before the
// queue wraps it: auto needs the real stderr to recognise journald. The
// owner goroutine runs until Close; one stuck in a write that never
// returns is abandoned when the process exits.
func NewAsync(opts Options) (*slog.Logger, *Async, error) {
	r, err := opts.resolve()
	if err != nil {
		return nil, nil, err
	}
	a := newAsync(r, limits{records: queueRecords, bytes: queueBytes})
	return slog.New(handler(r.format, a, r.level)), a, nil
}

func newAsync(r resolved, l limits) *Async {
	a := &Async{out: r.out, queue: make(chan []byte, l.records), max: int64(l.bytes), done: make(chan struct{})}
	a.notice = func(n uint64) []byte {
		var buf bytes.Buffer
		slog.New(handler(r.format, &buf, slog.LevelWarn)).Warn(
			"log records dropped: the log destination did not keep up", "count", n)
		return buf.Bytes()
	}
	go a.run()
	return a
}

// Write queues a copy of p, one record, without waiting. A record that
// does not fit is counted, not reported: a handler's error would be
// ignored by the logger anyway.
func (a *Async) Write(p []byte) (int, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed || len(a.queue) == cap(a.queue) { // full: no copy for a record refused
		a.drop()
		return len(p), nil
	}
	n := int64(len(p))
	if a.size.Add(n) > a.max {
		a.size.Add(-n)
		a.drop()
		return len(p), nil
	}
	select { // another writer may have filled the queue since the check
	case a.queue <- bytes.Clone(p):
	default:
		a.size.Add(-n)
		a.drop()
	}
	return len(p), nil
}

// Dropped returns how many records were lost since the start.
func (a *Async) Dropped() uint64 { return a.dropped.Load() }

// Close stops taking records and waits until those queued are written, at
// most until ctx ends: then it returns ctx's error, and the owner is left
// to the process's exit. Records written after Close are dropped.
func (a *Async) Close(ctx context.Context) error {
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		close(a.queue)
	}
	a.mu.Unlock()
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		select { // both may be ready: a drained queue is a success
		case <-a.done:
			return nil
		default:
			return fmt.Errorf("log: records still queued: %w", ctx.Err())
		}
	}
}

func (a *Async) drop() {
	a.dropped.Add(1)
	a.unreported.Add(1)
}

// run is the owner: it writes the queued records in order until Close.
func (a *Async) run() {
	defer close(a.done)
	for b := range a.queue {
		a.size.Add(-int64(len(b)))
		if !a.write(b) {
			a.drop()
			continue
		}
		a.report()
	}
	a.report() // drops after the last record, if the destination still reads
}

// report writes the drop record for the records lost since the last one.
// It is not counted when its own write fails: the next report includes
// what it would have said.
func (a *Async) report() {
	if n := a.unreported.Swap(0); n > 0 && !a.write(a.notice(n)) {
		a.unreported.Add(n)
	}
}

// write writes one record; false when it is lost (an error or a short
// write). A write that left part of a record is ended with a newline
// before the next one, which would otherwise be glued to it and lost too
// (review 3e-3 R4).
func (a *Async) write(b []byte) bool {
	if a.torn {
		if n, err := a.out.Write([]byte{'\n'}); err != nil || n != 1 {
			return false
		}
		a.torn = false
	}
	n, err := a.out.Write(b)
	if n > 0 && n < len(b) {
		a.torn = true
	}
	return err == nil && n == len(b)
}
