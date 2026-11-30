package logging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// gatedWriter is a log destination that stops reading: each Write waits
// until open is closed. fail, when set, decides the result of each write
// by its number (from 1): an error, or a short count.
type gatedWriter struct {
	open chan struct{}
	mu   sync.Mutex
	n    int
	buf  strings.Builder
	fail func(n int) (short bool, err error)
}

func newGated() *gatedWriter { return &gatedWriter{open: make(chan struct{})} }

func (w *gatedWriter) Write(p []byte) (int, error) {
	<-w.open
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n++
	if w.fail != nil {
		short, err := w.fail(w.n)
		if err != nil {
			return 0, err
		}
		if short {
			return len(p) - 1, nil
		}
	}
	return w.buf.Write(p)
}

func (w *gatedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func mustAsync(t *testing.T, opts Options, l limits) (*Async, func(string, ...any)) {
	t.Helper()
	r, err := opts.resolve()
	if err != nil {
		t.Fatal(err)
	}
	q := newAsync(r, l)
	return q, slog.New(handler(r.format, q, r.level)).Info
}

func mustClose(t *testing.T, q *Async) {
	t.Helper()
	if err := q.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// B-004: a destination that stops reading never blocks a writer. The
// records the queue cannot hold are dropped and counted; once the
// destination reads again, one record in the log's format says how many.
func TestAsyncDropsWhatTheQueueCannotHold(t *testing.T) {
	tests := []struct {
		name   string
		limits limits
		msg    string
	}{
		{"records", limits{records: 2, bytes: 1 << 20}, "r"},
		{"bytes", limits{records: 100, bytes: 300}, strings.Repeat("b", 100)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newGated()
				q, info := mustAsync(t, Options{Format: FormatText, Output: w}, tt.limits)
				info("first") // taken by the owner, which waits on the destination
				synctest.Wait()
				for i := range 10 {
					info(tt.msg, "i", i) // must not block
				}
				if q.Dropped() == 0 {
					t.Fatal("nothing dropped by a full queue")
				}
				dropped := q.Dropped()
				close(w.open)
				mustClose(t, q)
				out := w.String()
				if want := fmt.Sprintf("count=%d", dropped); !strings.Contains(out, "log records dropped") || !strings.Contains(out, want) {
					t.Fatalf("no drop record with %s in\n%s", want, out)
				}
				if got := strings.Count(out, "\n"); uint64(got) != 11-dropped+1 {
					t.Errorf("%d lines, want %d written and the drop record:\n%s", got, 11-dropped, out)
				}
			})
		})
	}
}

// Failed and short writes are lost records too (R8): they count, and the
// first write that succeeds after them is followed by the drop record.
func TestAsyncCountsFailedWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newGated()
		close(w.open)
		w.fail = func(n int) (bool, error) {
			switch n {
			case 1:
				return false, syscall.EPIPE
			case 2:
				return true, nil
			}
			return false, nil
		}
		q, info := mustAsync(t, Options{Format: FormatJSON, Output: w}, limits{records: queueRecords, bytes: queueBytes})
		for i := range 3 {
			info("x", "i", i)
			synctest.Wait()
		}
		mustClose(t, q)
		if q.Dropped() != 2 {
			t.Errorf("dropped %d, want 2", q.Dropped())
		}
		lines := strings.Split(strings.TrimSpace(w.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("lines %q", lines)
		}
		var notice struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
			Count int    `json:"count"`
		}
		if err := json.Unmarshal([]byte(lines[1]), &notice); err != nil || notice.Level != "WARN" ||
			!strings.Contains(notice.Msg, "log records dropped") || notice.Count != 2 {
			t.Errorf("drop record %q: %+v %v", lines[1], notice, err)
		}
	})
}

// R3, R7: Close waits for the destination only until ctx ends, and a
// record written after Close is counted, never a panic.
func TestAsyncCloseOnAStuckDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newGated()
		q, info := mustAsync(t, Options{Format: FormatText, Output: w}, limits{records: queueRecords, bytes: queueBytes})
		info("stuck")
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := q.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close: %v", err)
		}
		info("late")
		if q.Dropped() != 1 {
			t.Errorf("dropped %d, want 1 (the record after Close)", q.Dropped())
		}
		close(w.open) // the owner ends: the bubble must be empty at its end
		synctest.Wait()
	})
}

// R9, GP-2: auto picks the journal format on the real stderr before the
// queue wraps it, and the drop record uses that format. The stream is a
// pipe nobody reads until it is full and records are dropped.
func TestAsyncAutoFormatOnTheRealStream(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fi, err := w.Stat()
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	stream := fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	q, info := mustAsync(t, Options{Format: FormatAuto, Output: w, Getenv: func(string) string { return stream }},
		limits{records: 4, bytes: queueBytes})
	big := strings.Repeat("x", 1024)
	for i := 0; q.Dropped() == 0; i++ {
		if i == 1_000_000 {
			t.Fatal("nothing dropped by a pipe nobody reads")
		}
		info(big)
	}
	read := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r) // ends when w is closed
		read <- string(data)
	}()
	info("after") // the destination reads again: the drop record follows
	mustClose(t, q)
	_ = w.Close()
	data := <-read
	if !strings.HasPrefix(data, "<6>") || !strings.Contains(data, "\n<4>level=WARN msg=\"log records dropped") {
		t.Errorf("no journal-format drop record in the last lines: %q", data[max(len(data)-300, 0):])
	}
}

func TestAsyncUnknownFormat(t *testing.T) {
	if _, _, err := NewAsync(Options{Format: "xml", Output: newGated()}); err == nil {
		t.Error("expected error")
	}
}

// Review 3e-3 R4: a write that leaves part of a record (a short write)
// does not glue the next record to it: the owner ends the torn line
// first, so every later record is a line of its own.
func TestAsyncTornWriteDoesNotCorruptTheNext(t *testing.T) {
	var buf strings.Builder
	w := writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "lost") {
			buf.Write(p[:len(p)/2])
			return len(p) / 2, nil
		}
		return buf.Write(p)
	})
	log, q, err := NewAsync(Options{Format: FormatJSON, Output: w})
	if err != nil {
		t.Fatal(err)
	}
	log.Info("lost")
	log.Info("kept")
	mustClose(t, q)
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines %q", lines)
	}
	for _, line := range lines[1:] {
		if !json.Valid([]byte(line)) {
			t.Errorf("record glued to a torn line: %q", line)
		}
	}
	if !strings.Contains(lines[1], `"kept"`) || q.Dropped() != 1 {
		t.Errorf("lines %q, dropped %d", lines, q.Dropped())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Review 3e-3 R7, R10: a record refused by a full queue costs no copy, and
// a record after Close leaves the byte count alone.
func TestAsyncRefusedRecordsCostNothing(t *testing.T) {
	w := newGated()
	defer close(w.open)
	q := newAsync(resolved{out: w, format: FormatText, level: slog.LevelInfo}, limits{records: 1, bytes: 1 << 20})
	rec := []byte("level=INFO msg=flood\n")
	_, _ = q.Write(rec) // taken by the owner, which waits
	for q.size.Load() != 0 {
		time.Sleep(time.Millisecond)
	}
	_, _ = q.Write(rec) // fills the queue
	if allocs := testing.AllocsPerRun(100, func() { _, _ = q.Write(rec) }); allocs != 0 {
		t.Errorf("%.0f allocations per refused record", allocs)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_ = q.Close(ctx) // the owner is stuck: an error, expected
	before := q.size.Load()
	_, _ = q.Write(rec)
	if after := q.size.Load(); after != before {
		t.Errorf("size %d after a write after Close, was %d", after, before)
	}
}

// Review 3e-3 T3: Close beside writers that keep logging never panics, and
// every record is either written or counted, exactly (drop records apart).
// The overlap depends on scheduling: this is for the race detector;
// TestAsyncWritesWhileCloseWaits is the deterministic case.
func TestAsyncCloseBesideWriters(t *testing.T) {
	var records atomicCounter
	log, q, err := NewAsync(Options{Format: FormatText, Output: writerFunc(func(p []byte) (int, error) {
		records.add(strings.Count(string(p), "msg=x"))
		return len(p), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	const writers, each = 8, 500
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range each {
				log.Info("x")
			}
		})
	}
	for deadline := time.Now().Add(5 * time.Second); records.get() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) { // the writers are at work when Close runs, usually
			t.Fatal("nothing written in 5s")
		}
	}
	mustClose(t, q)
	wg.Wait()
	if got := uint64(records.get()) + q.Dropped(); got != writers*each {
		t.Errorf("written %d + dropped %d, want %d", records.get(), q.Dropped(), writers*each)
	}
}

type atomicCounter struct {
	mu sync.Mutex
	n  int
}

func (c *atomicCounter) add(n int) { c.mu.Lock(); c.n += n; c.mu.Unlock() }
func (c *atomicCounter) get() int  { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

// Review 3e-3 T5: the byte bound counts what waits, not what was ever
// queued: more than Bytes in total passes a destination that reads.
func TestAsyncByteBoundIsReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out strings.Builder
		q := newAsync(resolved{out: writerFunc(out.Write), format: FormatText, level: slog.LevelInfo}, limits{records: 100, bytes: 100})
		rec := []byte(strings.Repeat("y", 60) + "\n")
		for range 10 {
			_, _ = q.Write(rec)
			synctest.Wait()
		}
		mustClose(t, q)
		if q.Dropped() != 0 || strings.Count(out.String(), "\n") != 10 {
			t.Errorf("dropped %d, written %q", q.Dropped(), out.String())
		}
	})
}

// Review 3e-3 T5: a drop record that cannot be written is not lost: the
// next one counts its records too.
func TestAsyncFailedDropRecordCarriesOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newGated()
		close(w.open)
		w.fail = func(n int) (bool, error) {
			if n == 1 || n == 3 { // a record, then the drop record after the next one
				return false, syscall.EPIPE
			}
			return false, nil
		}
		log, q, err := NewAsync(Options{Format: FormatText, Output: w})
		if err != nil {
			t.Fatal(err)
		}
		log.Info("a") // lost: 1 dropped
		synctest.Wait()
		log.Info("b") // written; its drop record fails
		synctest.Wait()
		log.Info("c") // written; the drop record still says 1
		synctest.Wait()
		mustClose(t, q)
		if out := w.String(); !strings.Contains(out, "msg=c") || !strings.Contains(out, "count=1") {
			t.Errorf("output %q", out)
		}
	})
}

// Re-review 3e-3 R4: Close after the queue has drained reports success,
// whatever its ctx.
func TestAsyncCloseWhenDrained(t *testing.T) {
	_, q, err := NewAsync(Options{Format: FormatText, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	mustClose(t, q)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 100 {
		if err := q.Close(ctx); err != nil {
			t.Fatalf("Close after the drain: %v", err)
		}
	}
}

// Re-review 3e-3 R3: records written while Close waits for the drain are
// dropped and counted, never sent on the closed queue; those queued
// before are written.
func TestAsyncWritesWhileCloseWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newGated()
		q, info := mustAsync(t, Options{Format: FormatText, Output: w}, limits{records: queueRecords, bytes: queueBytes})
		info("a") // the owner waits on the destination with it
		synctest.Wait()
		info("b") // queued
		closed := make(chan error, 1)
		go func() { closed <- q.Close(t.Context()) }()
		synctest.Wait() // Close has closed the queue and waits for the drain
		for range 5 {
			info("late")
		}
		close(w.open)
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		out := w.String()
		if !strings.Contains(out, "msg=a") || !strings.Contains(out, "msg=b") || strings.Contains(out, "msg=late") || q.Dropped() != 5 {
			t.Errorf("dropped %d, output %q", q.Dropped(), out)
		}
	})
}
