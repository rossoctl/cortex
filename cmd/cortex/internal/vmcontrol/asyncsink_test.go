package vmcontrol

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/pipeline"
)

// blockingSink is an inner sink whose writer stalls until release is closed,
// then records every event it was handed. arrived is signalled when Emit
// starts, so a test can prove the writer goroutine is stalled inside it;
// recorded is closed and replaced on each event that lands.
type blockingSink struct {
	release  chan struct{}
	arrived  chan struct{}
	recorded chan struct{}
	mu       sync.Mutex
	events   []Event
}

func (s *blockingSink) Emit(e Event) {
	select {
	case s.arrived <- struct{}{}:
	default:
	}
	<-s.release
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
	if s.recorded != nil {
		close(s.recorded)
	}
	s.recorded = make(chan struct{})
}

func (s *blockingSink) snapshot() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Event(nil), s.events...)
}

// waitEvents blocks until inner holds at least n events, then returns them.
//
// The count and the channel to wait on are read under ONE lock. Read apart, an event landing
// between them was lost: Emit closed the channel the count was taken against and made a new
// one, waitEvents then waited on the new one, and when that was the last event nothing ever
// closed it. The test hung until go test's 10-minute timeout (#2481).
func waitEvents(t *testing.T, inner *blockingSink, n int) []Event {
	t.Helper()
	for {
		inner.mu.Lock()
		if len(inner.events) >= n {
			evs := append([]Event(nil), inner.events...)
			inner.mu.Unlock()
			return evs
		}
		if inner.recorded == nil {
			inner.recorded = make(chan struct{})
		}
		next := inner.recorded
		inner.mu.Unlock()
		<-next
	}
}

// newAsyncStack is newVMEgressStack with the registry's sink wrapped in an
// asynchronous one over a stalled inner writer.
func newAsyncStack(t *testing.T, size int) (*Registry, *asyncSink, *blockingSink) {
	t.Helper()
	inner := &blockingSink{release: make(chan struct{}), arrived: make(chan struct{}, 1)}
	async := NewAsyncSink(inner, size).(*asyncSink)
	p, err := pipeline.New([]pipeline.Plugin{&sessionProbe{}})
	if err != nil {
		t.Fatal(err)
	}
	fp := &forwardproxy.Server{OutboundPipeline: pipeline.NewHolder(p), Client: http.DefaultClient}
	return NewRegistry(fp, async, Limits{}), async, inner
}

// blocked_writer_never_stalls_the_proxy: with the inner writer stalled,
// Emit returns at once, Unregister of a VM with live connections completes,
// each live connection still gets its aborted event, and the events lost to
// the full queue are counted by an audit_dropped line once the writer moves
// again (issue #2089, B7).
func TestAsyncSinkNeverStallsTheProxy(t *testing.T) {
	reg, async, inner := newAsyncStack(t, 8)
	vmA := registerTCPVM(t, reg, "vm-a", "sid-a")
	origin := echoTCPOrigin(t)

	// A live tunnel on vm-a, established and proven.
	tunnelA := guest(t, vmA)
	if resp := guestConnect(t, tunnelA, origin); resp.StatusCode != http.StatusOK {
		t.Fatalf("vm-a CONNECT status %d", resp.StatusCode)
	}
	if _, err := tunnelA.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	ping := make([]byte, 4)
	if _, err := io.ReadFull(tunnelA, ping); err != nil {
		t.Fatalf("vm-a tunnel echo: %v", err)
	}

	// A slow in-flight GET on vm-a, provably inside the proxy.
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)
	slowA := guest(t, vmA)
	go func() {
		guestRequest(slowA, backend.URL+"/slow")
		resp, err := http.ReadResponse(bufio.NewReader(slowA), nil)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-arrived

	// Prove the sink's writer goroutine is stalled inside the inner writer
	// with an empty queue, so the drop count below is exact: with the queue
	// holding two aborted events, 6 of the 100 extra events fit and 94 drop.
	async.Emit(Event{VMID: "vm-seed"})
	<-inner.arrived

	// Unregister completes although the inner writer is stalled. A real
	// block ends the test at go test's own timeout.
	unregistered := make(chan error, 1)
	go func() { unregistered <- reg.Unregister(1, "vm-a") }()
	if err := <-unregistered; err != nil {
		t.Fatal(err)
	}
	close(release)

	// Events past the queue's 8 slots are dropped, not blocking Emit.
	emitted := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			async.Emit(Event{VMID: "vm-a", Decision: DecisionForward, Status: 200})
		}
		close(emitted)
	}()
	<-emitted

	close(inner.release)
	// The seed event, 2 aborted events and the audit_dropped line.
	evs := waitEvents(t, inner, 4)
	var aborted, droppedEvents int
	var droppedCount uint64
	for _, e := range evs {
		switch e.Decision {
		case DecisionAborted:
			aborted++
		case DecisionAuditDropped:
			droppedEvents++
			droppedCount += e.Dropped
		}
	}
	if aborted != 2 {
		t.Errorf("aborted events = %d, want 2 (one per live connection): %+v", aborted, evs)
	}
	if droppedEvents != 1 || droppedCount != 94 {
		t.Errorf("audit_dropped = %d events counting %d, want 1 counting 94", droppedEvents, droppedCount)
	}
	_ = async.Close()
}

// time_is_stamped_at_emit: the event carries the clock reading from when it
// was emitted, not when the stalled writer finally wrote it.
func TestAsyncSinkStampsTimeAtEmit(t *testing.T) {
	inner := &blockingSink{release: make(chan struct{}), arrived: make(chan struct{}, 1)}
	s := NewAsyncSink(inner, 4).(*asyncSink)
	t1 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	current := t1
	s.now = func() time.Time { return current }

	s.Emit(Event{VMID: "vm-a"})
	current = t1.Add(time.Hour)
	close(inner.release)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	evs := inner.snapshot()
	if len(evs) != 1 || !evs[0].Time.Equal(t1) {
		t.Errorf("event = %+v, want one stamped %s", evs, t1)
	}
}

// close_flushes: every event queued before Close returns is written by the
// time Close returns.
func TestAsyncSinkCloseFlushes(t *testing.T) {
	inner := &blockingSink{release: make(chan struct{}), arrived: make(chan struct{}, 1)}
	s := NewAsyncSink(inner, 0).(*asyncSink) // 0 means the default queue size
	close(inner.release)
	for i := 0; i < 100; i++ {
		s.Emit(Event{VMID: "vm-a", Status: i})
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	evs := inner.snapshot()
	if len(evs) != 100 {
		t.Fatalf("Close flushed %d events, want 100", len(evs))
	}
	for i, e := range evs {
		if e.Status != i {
			t.Fatalf("event %d = %+v, want status %d (order not preserved)", i, e, i)
		}
	}
	// A second Close is a no-op, and Emit after Close drops rather than panic.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.Emit(Event{VMID: "vm-a"})
	if got := len(inner.snapshot()); got != 100 {
		t.Errorf("events after close = %d, want 100", got)
	}
}
