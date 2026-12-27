package baker

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gatedWriter blocks every Write until the gate is closed and records what it
// received, failing the test if two writes ever overlap.
type gatedWriter struct {
	t       *testing.T
	gate    chan struct{}
	started chan struct{}
	active  atomic.Int32

	mu     sync.Mutex
	buf    bytes.Buffer
	writes int
}

func newGatedWriter(t *testing.T) *gatedWriter {
	return &gatedWriter{t: t, gate: make(chan struct{}), started: make(chan struct{}, 1024)}
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	if g.active.Add(1) != 1 {
		g.t.Error("concurrent writes to the log destination")
	}
	defer g.active.Add(-1)
	select {
	case g.started <- struct{}{}:
	default:
	}
	<-g.gate

	if !bytes.HasSuffix(p, []byte("\n")) {
		g.t.Errorf("write does not end with a whole line: %q", p)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.writes++
	return g.buf.Write(p)
}

func (g *gatedWriter) snapshot() (string, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.String(), g.writes
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func (b *batchWriter) idle() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.busy
}

func TestBatchWriterUncontendedIsSynchronous(t *testing.T) {
	var out bytes.Buffer
	w := newBatchWriter(&out)
	for i := range 3 {
		_, _ = fmt.Fprintf(w, "line %d\n", i)
		if want := fmt.Sprintf("line %d\n", i); !strings.HasSuffix(out.String(), want) {
			t.Fatalf("line %d was not written before Write returned: %q", i, out.String())
		}
	}
}

func TestBatchWriterBatchesInOrder(t *testing.T) {
	g := newGatedWriter(t)
	w := newBatchWriter(g)

	go func() { _, _ = w.Write([]byte("0\n")) }()
	<-g.started

	want := "0\n"
	for i := 1; i <= 100; i++ { // must not block behind the stuck write
		line := fmt.Sprintf("%d\n", i)
		want += line
		_, _ = w.Write([]byte(line))
	}
	close(g.gate)
	waitFor(t, "the queue to drain", w.idle)

	got, writes := g.snapshot()
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if writes != 2 {
		t.Errorf("writes = %d, want 2 (one direct, one batch)", writes)
	}
}

func TestBatchWriterBackpressure(t *testing.T) {
	g := newGatedWriter(t)
	w := newBatchWriter(g)

	go func() { _, _ = w.Write([]byte("first\n")) }()
	<-g.started
	_, _ = w.Write(append(bytes.Repeat([]byte("x"), maxPendingLog), '\n'))

	blocked := make(chan struct{})
	go func() {
		_, _ = w.Write([]byte("last\n"))
		close(blocked)
	}()
	select {
	case <-blocked:
		t.Fatal("Write returned although the queue is full")
	case <-time.After(50 * time.Millisecond):
	}

	close(g.gate)
	<-blocked
	waitFor(t, "the queue to drain", w.idle)
	if got, _ := g.snapshot(); !strings.HasSuffix(got, "x\nlast\n") {
		t.Fatalf("last line missing or out of order: ...%q", got[len(got)-10:])
	}
}

func TestBatchWriterConcurrent(t *testing.T) {
	g := newGatedWriter(t)
	close(g.gate)
	w := newBatchWriter(g)

	const workers, lines = 32, 500
	var wg sync.WaitGroup
	for id := range workers {
		wg.Go(func() {
			for i := range lines {
				_, _ = fmt.Fprintf(w, "%d %d\n", id, i)
			}
		})
	}
	wg.Wait()
	waitFor(t, "the queue to drain", w.idle)

	got, _ := g.snapshot()
	next := make([]int, workers)
	for line := range strings.Lines(got) {
		var id, i int
		if _, err := fmt.Sscanf(line, "%d %d\n", &id, &i); err != nil {
			t.Fatalf("corrupt line %q: %v", line, err)
		}
		if i != next[id] {
			t.Fatalf("worker %d: got line %d, want %d", id, i, next[id])
		}
		next[id]++
	}
	for id, n := range next {
		if n != lines {
			t.Errorf("worker %d: %d lines logged, want %d", id, n, lines)
		}
	}
}
