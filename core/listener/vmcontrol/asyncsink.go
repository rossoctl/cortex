package vmcontrol

import (
	"sync"
	"time"
)

// asyncQueue is the queue length NewAsyncSink uses when size is not positive.
// moca-egress's own default, sized for a journald stall.
const asyncQueue = 4096

// dropReportEvery bounds how often a full queue writes its audit_dropped
// line. moca-egress's interval.
const dropReportEvery = 10 * time.Second

// asyncSink queues events and writes them from one goroutine, so a stalled
// writer (journald on the moca host, a full pipe) can never stall a request,
// an accept loop or Unregister (#2089). It stamps Time at Emit, not at write,
// so a stall does not move an event's clock reading. Events that arrive while
// the queue is full are dropped and counted; the count leaves as an
// audit_dropped event at most once per dropReportEvery, written by the sink's
// own goroutine once the writer moves again.
type asyncSink struct {
	inner AuditSink
	q     chan Event
	done  chan struct{}
	now   func() time.Time

	// mu guards the queue against Close's close(q) — a send on a closed
	// channel panics — and the dropped/lastReport pair below it.
	mu         sync.Mutex
	closed     bool
	dropped    uint64
	lastReport time.Time
}

// NewAsyncSink returns a sink that writes to inner from its own goroutine
// through a queue of size events (4096 when size is not positive). The
// returned value's Close flushes every queued event before it returns; reach
// it through a type assertion, as startVMControl does, since a sink that can
// close is a driver concern, not an AuditSink one (moca's CloseAudit).
func NewAsyncSink(inner AuditSink, size int) AuditSink {
	if size <= 0 {
		size = asyncQueue
	}
	s := &asyncSink{
		inner: inner, q: make(chan Event, size),
		done: make(chan struct{}), now: time.Now,
	}
	go s.run()
	return s
}

func (s *asyncSink) run() {
	defer close(s.done)
	for e := range s.q {
		s.inner.Emit(e)
		s.reportDrops(false)
	}
	// The queue is closed and drained: report what Close itself may have
	// dropped, then let Close return.
	s.reportDrops(true)
}

// Emit queues e, stamping a zero Time now. It never blocks: a full or closed
// queue drops e and, when full, counts it.
func (s *asyncSink) Emit(e Event) {
	if e.Time.IsZero() {
		e.Time = s.now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.q <- e:
	default:
		s.dropped++
	}
}

// Close stops the queue and returns once every queued event has been written.
// Events emitted after Close are dropped without a count: no writer remains
// to report it.
func (s *asyncSink) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.q)
	}
	s.mu.Unlock()
	<-s.done
	return nil
}

// reportDrops writes the audit_dropped line for the events dropped since the
// last one, at most once per dropReportEvery, or unconditionally when final.
// Only the sink's own goroutine calls it, after inner.Emit returned.
func (s *asyncSink) reportDrops(final bool) {
	s.mu.Lock()
	if s.dropped == 0 ||
		(!final && !s.lastReport.IsZero() && s.now().Sub(s.lastReport) < dropReportEvery) {
		s.mu.Unlock()
		return
	}
	n := s.dropped
	now := s.now()
	s.dropped = 0
	s.lastReport = now
	s.mu.Unlock()
	s.inner.Emit(Event{
		Time: now.UTC(), Via: viaName,
		Decision: DecisionAuditDropped, Dropped: n,
	})
}
