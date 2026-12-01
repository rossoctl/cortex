package archive

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session"
)

const (
	// dataDirName holds one directory per session. Sessions live a level below the root so that
	// clearing all history can be one rename of this directory.
	dataDirName = "data"

	// defaultQueueDepth is how far the writer may fall behind the request path before events are
	// dropped and counted. reserve slots of it are held back for renames, so a burst of events can
	// never be the reason a rename is lost.
	defaultQueueDepth = 4096
	reserve           = 64

	// defaultCaptureBudget bounds the bytes of request captures waiting for the writer. The
	// queue's depth alone does not: 4,096 queued requests of 2 MB would pin 8 GB. Past the
	// budget a capture is dropped and counted, and its event still goes to disk.
	defaultCaptureBudget = 256 << 20

	// defaultIdleClose and defaultMaxOpen bound the heap open writers hold — about 3 MB each.
	// The idle window is long because the cap already bounds the worst case, and every reopened
	// session re-emits its current strings into a new segment (0.16–0.34 MB measured).
	defaultIdleClose = 60 * time.Minute
	defaultMaxOpen   = 16

	// Cadences, from the writer goroutine's tick: segments flush and fsync every tick, so an
	// unclean kill loses at most about a second; session.json is rewritten every metaEvery while
	// dirty; retention runs every pruneEvery.
	defaultTickEvery = time.Second
	metaEvery        = 5 * time.Second
	pruneEvery       = time.Hour

	defaultRetentionDays = 30
	// MaxRetentionDays is the cost ledger's ceiling, for its reason: a retention large enough to
	// wrap time arithmetic must not turn into a cutoff in the future.
	MaxRetentionDays = 3650
	defaultMaxBytes  = 2 << 30
)

// Option configures an Archive.
type Option func(*Archive)

// WithClock replaces the archive's time source, for tests.
func WithClock(now func() time.Time) Option { return func(a *Archive) { a.now = now } }

// WithTicks drives the writer's tick from c in place of its own ticker, for tests: the writer
// ticks once per receive, so on an unbuffered c a send returns once the tick before it has run.
func WithTicks(c <-chan time.Time) Option { return func(a *Archive) { a.ticks = c } }

// WithRetentionDays sets how long a segment is kept after its last write. Zero or negative is
// the default, 30; past MaxRetentionDays it is clamped.
func WithRetentionDays(days int) Option { return func(a *Archive) { a.retainDays = days } }

// WithMaxBytes sets the archive's size bound. Zero or negative is the default, 2 GiB.
func WithMaxBytes(n int64) Option { return func(a *Archive) { a.maxBytes = n } }

// WithQueueDepth sets the request path's queue depth, for tests.
func WithQueueDepth(n int) Option { return func(a *Archive) { a.depth = n } }

// WithCaptureBudget sets how many bytes of request captures may wait for the writer, for tests.
func WithCaptureBudget(n int64) Option { return func(a *Archive) { a.captureBudget = n } }

// WithIdleClose sets how long a session's segment stays open without a write.
func WithIdleClose(d time.Duration) Option { return func(a *Archive) { a.idleClose = d } }

// WithMaxOpenWriters caps how many segments are open at once.
func WithMaxOpenWriters(n int) Option { return func(a *Archive) { a.maxOpen = n } }

// Stats is what the archive reports about itself.
type Stats struct {
	Bytes         int64
	MaxBytes      int64
	RetentionDays int
	// DroppedEvents counts events that never reached disk: a full queue, or a pause after the
	// disk filled. WriteErrors counts failed writes. DroppedRenames counts renames lost to a
	// queue full even past its reserve.
	DroppedEvents  uint64
	WriteErrors    uint64
	DroppedRenames uint64
	// DroppedCaptures counts request captures not archived because the bytes waiting for the
	// writer were over budget. Their events were archived without them.
	DroppedCaptures uint64
	// Paused is true after ENOSPC, until the next retention pass.
	Paused bool
	// FailedClosed is true once more sessions asked not to be recorded, while the queue was
	// full, than the archive keeps track of (#1923). Until a restart it records no event of a
	// conversation.
	FailedClosed bool
}

// Archive is the session archive: a session.Recorder that writes every event the store appends
// to disk, a session.Rekeyer that follows the store's renames, and a session.SeqSeeder that lets
// a re-created session continue its numbering.
//
// NOTHING ON THE REQUEST PATH TOUCHES DISK. Record and Rekeyed run under the store's write lock,
// in front of live proxied traffic: they update a map and make a non-blocking send. One writer
// goroutine owns every file, every segment writer and every session.json, and the state below
// marked "writer goroutine only" is never touched from anywhere else.
type Archive struct {
	root, data string
	now        func() time.Time
	retainDays int
	ledgerDays int // the cost ledger's retention; 0 is no ledger, and no forget records
	maxBytes   int64
	depth      int
	idleClose  time.Duration
	maxOpen    int
	tickEvery  time.Duration
	ticks      <-chan time.Time // when set, the writer's tick source in place of a ticker

	// Test seams: gate holds the writer before each op, and held, when set, is signaled each time
	// the writer waits there; segHook sees each new segment writer.
	gate    chan struct{}
	held    chan struct{}
	segHook func(*segmentWriter)

	ops       chan op
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
	closeErr  error

	// lastSeq is the highest seq recorded per session id, for SeqSeeder. Updated synchronously
	// by Record and Rekeyed, so it is right before the writer has caught up. pending is the most
	// recent clear, for AwaitClear; see clear.go.
	mu      sync.Mutex
	lastSeq map[string]uint64
	// stopped is set by the writer once it has drained for Close: sendLocked and optOutLocked
	// then refuse rather than queue what nothing will read. Under mu.
	stopped bool
	// sent is the position of the last op sendLocked queued, and marks the position of the last
	// queued op that can move or remove an opt-out's mark (a rename, a delete, a clear). optOuts
	// holds, per session id, the positions after which its opt-out applies, for opt-outs that
	// found no room in the queue; see norecord.go. optOutN is len(optOuts), for the writer's fast
	// path. All under mu.
	sent, marks uint64
	optOuts     map[string][]uint64
	optOutN     atomic.Int64
	// failClosed is set when optOuts reached its bound: from then on until a restart, no event
	// of a conversation is recorded (#1923).
	failClosed atomic.Bool
	pending    *pendingClear
	// deletes is the most recent delete per session id, for AwaitDelete; see delete.go. nil
	// until the first.
	deletes map[string]*pendingClear
	// started is where the store's live entry for an id began numbering, from EntryStarted, for
	// ids that held history then. The entry's first queued event carries it to the writer, and
	// its rename tells the writer which segments move.
	started map[string]entryStart

	dropped, writeErrors, droppedRenames, droppedCaptures atomic.Uint64
	// captureBudget bounds captureBytes, the bytes of captures queued for the writer.
	captureBudget int64
	captureBytes  atomic.Int64
	bytes         atomic.Int64
	paused        atomic.Bool

	// forgotten is the forget records, id -> {from, to} in Unix ms; see forgotten.go. The writer
	// goroutine changes it; Forgotten reads it from any goroutine.
	fgMu      sync.RWMutex
	forgotten map[string][2]int64

	// index is what readers see: each session's directory, segment ranges and summary,
	// republished by the writer goroutine whenever they change. Readers decode segment files on
	// their own goroutine against this snapshot, so a page read never stalls the writer — and a
	// segment still being appended reads safely up to its last flushed block.
	idxMu sync.RWMutex
	index map[string]*indexEntry

	// Writer goroutine only. at is the position of the last positioned op the writer took.
	at            uint64
	sessions      map[string]*sessionState
	lastMeta      time.Time
	lastPrune     time.Time
	reportedDrops uint64
	lastDropLog   time.Time
	// reportedCaptureDrops and lastCaptureDropLog are the same, for dropped captures.
	reportedCaptureDrops uint64
	lastCaptureDropLog   time.Time
	// forgetLines counts the lines of forgotten.jsonl, forgetTorn is true when its last line may
	// lack its newline, and lastCompact is the last compactForgotten.
	forgetLines int
	forgetTorn  bool
	lastCompact time.Time
}

// entryStart is where a store entry began numbering; see Archive.started.
type entryStart struct {
	after  uint64
	queued bool
}

// sessionState is one archived session as the writer goroutine holds it.
type sessionState struct {
	dir       string
	meta      *sessionMeta // closed segments in Segments; the open one, if any, is w
	w         *segmentWriter
	lastWrite time.Time
	metaDirty bool
	// startAfter is where the store's current entry began numbering, once its first event
	// arrived, and before is the summary of what the session held then. before is never folded
	// into: the reader index shares it (see indexEntry).
	startAfter uint64
	before     *session.SummaryFold
}

type opKind uint8

const (
	opEvent opKind = iota
	opRename
	opClear
	opDelete
	opFunc
	// opNoRecord marks a session as withheld (#1923), queued with its first flagged event.
	opNoRecord
)

// op is one unit of work for the writer goroutine. Events and renames share one FIFO, so a
// rename applies in order with the events around it.
type op struct {
	kind   opKind
	id, to string
	ev     model.SessionEvent
	cap    *model.RequestCapture // ev's request capture, nil for most events
	after  uint64                // where a store entry began: on its first queued event, and on its rename
	n      uint64                // its position, from sendLocked; 0 for an op sent without one
	clear  *pendingClear
	f      func()
	done   chan struct{}
}

// Open opens the archive rooted at root, creating root/data if needed. It loads every session's
// session.json, reconciles each with its files, prunes to the retention bounds — all before
// returning, so nothing is served against stale state — and starts the writer goroutine.
func Open(root string, opts ...Option) (*Archive, error) {
	a := &Archive{
		root:          root,
		data:          filepath.Join(root, dataDirName),
		now:           time.Now,
		retainDays:    defaultRetentionDays,
		maxBytes:      defaultMaxBytes,
		depth:         defaultQueueDepth,
		captureBudget: defaultCaptureBudget,
		idleClose:     defaultIdleClose,
		maxOpen:       defaultMaxOpen,
		tickEvery:     defaultTickEvery,
		lastSeq:       map[string]uint64{},
		started:       map[string]entryStart{},
		sessions:      map[string]*sessionState{},
		index:         map[string]*indexEntry{},
		forgotten:     map[string][2]int64{},
	}
	for _, o := range opts {
		o(a)
	}
	if a.retainDays <= 0 {
		a.retainDays = defaultRetentionDays
	}
	if a.retainDays > MaxRetentionDays {
		slog.Warn("session archive: retention_days is past the maximum; clamping",
			"requested", a.retainDays, "using", MaxRetentionDays)
		a.retainDays = MaxRetentionDays
	}
	a.ledgerDays = min(max(a.ledgerDays, 0), maxLedgerDays)
	if a.maxBytes <= 0 {
		a.maxBytes = defaultMaxBytes
	}
	if a.depth <= reserve {
		a.depth = reserve + 1
	}
	if a.maxOpen <= 0 {
		a.maxOpen = defaultMaxOpen
	}
	if a.idleClose <= 0 {
		a.idleClose = defaultIdleClose
	}
	if err := os.MkdirAll(a.data, dirMode); err != nil {
		return nil, err
	}
	removeTrash(a.root)
	// Before the prune below, so that what it removes merges into the loaded records.
	a.loadForgotten()

	loadedSessions, skipped, err := loadMetas(a.data)
	if err != nil {
		return nil, err
	}
	for _, l := range loadedSessions {
		a.adopt(l)
	}
	if skipped > 0 {
		slog.Warn("session archive: some sessions could not be read and are not served", "skipped", skipped)
	}
	now := a.now()
	a.prune(now)
	a.compactForgotten(now)
	a.lastPrune, a.lastMeta, a.lastCompact = now, now, now
	a.refreshBytes()

	a.ops = make(chan op, a.depth)
	a.stop = make(chan struct{})
	a.done = make(chan struct{})
	go a.run()
	return a, nil
}

// adopt takes one loaded session into the archive at startup: reconciled with its files, its
// directory named for the id its session.json holds, and its last seq known to the store.
func (a *Archive) adopt(l loaded) {
	changed, err := reconcile(l.dir, l.meta)
	if err != nil {
		slog.Warn("session archive: could not reconcile a session with its files", "dir", l.dir, "error", err)
	}
	// A crash between rewriting session.json for a rename and renaming the directory leaves the
	// file naming the new id under the old directory. Finish the rename.
	if want := filepath.Join(a.data, dirName(l.meta.ID)); l.dir != want {
		if _, err := os.Stat(want); errors.Is(err, os.ErrNotExist) && os.Rename(l.dir, want) == nil {
			l.dir = want
		}
	}
	if prev, dup := a.sessions[l.meta.ID]; dup {
		slog.Warn("session archive: two directories claim one session; keeping the longer history",
			"session", l.meta.ID, "dirs", []string{prev.dir, l.dir})
		if prev.meta.lastSeq() >= l.meta.lastSeq() {
			return
		}
	}
	s := &sessionState{dir: l.dir, meta: l.meta}
	a.sessions[l.meta.ID] = s
	a.lastSeq[l.meta.ID] = l.meta.lastSeq()
	if changed {
		a.writeMeta(s)
	}
	a.publish(s)
}

// Record implements session.Recorder. It never blocks and never touches disk; see Archive.
func (a *Archive) Record(sessionID string, e *model.SessionEvent) {
	a.RecordCapture(sessionID, e, nil)
}

// RecordCapture implements session.CaptureRecorder: Record, with the request's capture c when it
// has one. The capture is queued only while the bytes waiting for the writer stay within budget;
// otherwise it is dropped and counted, and the event is queued without it.
func (a *Archive) RecordCapture(sessionID string, e *model.SessionEvent, c *model.RequestCapture) {
	if a.closed.Load() {
		return
	}
	// A flagged event of a conversation is an opt-out (#1923), never lost: when the queue has no
	// room for it, the opt-out is kept at its place in the queue instead (optOutLocked), and the
	// event itself, withheld anyway, goes. Nothing here waits.
	optOut := e.NoRecord && session.IsConversation(sessionID)
	a.mu.Lock()
	if e.Seq > a.lastSeq[sessionID] {
		a.lastSeq[sessionID] = e.Seq
	}
	// Failed closed, no conversation event is recorded. An opt-out still goes on to the
	// admission below, as Withhold's does, so its mark is written when there is room.
	if a.failClosed.Load() && session.IsConversation(sessionID) && !optOut {
		a.mu.Unlock()
		a.dropped.Add(1)
		return
	}
	// The reserve is for renames, deletes and clears. Every send happens under the store's
	// write lock, so this check and the send below cannot race another producer; the writer
	// only ever makes room.
	if len(a.ops) >= cap(a.ops)-reserve {
		if optOut {
			a.optOutLocked(sessionID)
		} else {
			a.dropped.Add(1)
		}
		a.mu.Unlock()
		return
	}
	o := op{kind: opEvent, id: sessionID, ev: *e}
	// A request that asked not to be recorded queues no bodies: the writer withholds its
	// session anyway (withhold), so the copy would only take capture budget from others.
	if c != nil && !e.NoRecord {
		if n := captureSize(c); a.captureBytes.Load()+n <= a.captureBudget {
			a.captureBytes.Add(n)
			o.cap = c
		} else {
			a.droppedCaptures.Add(1)
		}
	}
	st, starting := a.started[sessionID]
	if starting && !st.queued {
		o.after = st.after
	}
	if a.sendLocked(o) {
		if starting && !st.queued {
			st.queued = true
			a.started[sessionID] = st
		}
		a.mu.Unlock()
		return
	}
	if optOut {
		a.optOutLocked(sessionID)
	} else {
		a.dropped.Add(1)
	}
	a.mu.Unlock()
	a.releaseCapture(o.cap)
}

// sendLocked queues o without blocking and gives it its position in the queue, which is how the
// writer applies a kept opt-out at its place (optOutLocked). It reports whether o was queued: not
// when the queue is full, and not once the writer has stopped for Close. The caller holds a.mu.
// Every producer that holds the store's write lock sends through here, so positions follow the
// queue's order.
func (a *Archive) sendLocked(o op) bool {
	if a.stopped {
		return false
	}
	o.n = a.sent + 1
	select {
	case a.ops <- o:
		a.sent = o.n
		return true
	default:
		return false
	}
}

// captureSize is what a queued capture holds in memory, near enough: its bodies by length. A
// body read with io.ReadAll can hold up to twice that, and headers are not counted, so the
// budget bounds memory within a small factor, not exactly.
func captureSize(c *model.RequestCapture) int64 {
	n := len(c.Original) + len(c.Forwarded) + len(c.Translated)
	if c.Response != nil {
		n += len(c.Response.Body) + len(c.Response.Upstream)
	}
	return int64(n)
}

// releaseCapture gives a queued capture's bytes back to the budget.
func (a *Archive) releaseCapture(c *model.RequestCapture) {
	if c != nil {
		a.captureBytes.Add(-captureSize(c))
	}
}

// EntryStarted implements session.EntryStarter. A memory update: it runs under the store's
// write lock.
func (a *Archive) EntryStarted(sessionID string, after uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if after == 0 {
		delete(a.started, sessionID)
		return
	}
	a.started[sessionID] = entryStart{after: after}
}

// Rekeyed implements session.Rekeyer: the session's history follows its new id. The rename
// goes through the same queue as events, into the reserve the events may not use.
func (a *Archive) Rekeyed(oldID, newID string) {
	if a.closed.Load() {
		return
	}
	a.mu.Lock()
	st := a.started[oldID]
	delete(a.started, oldID)
	delete(a.started, newID)
	if n, ok := a.lastSeq[oldID]; ok {
		delete(a.lastSeq, oldID)
		if st.after > 0 {
			a.lastSeq[oldID] = st.after
		}
		a.lastSeq[newID] = max(a.lastSeq[newID], n)
	}
	ok := a.sendLocked(op{kind: opRename, id: oldID, to: newID, after: st.after})
	if ok {
		a.marks = a.sent // a rename moves a mark: see optOutLocked
	}
	a.mu.Unlock()
	if !ok {
		a.droppedRenames.Add(1)
		// Session ids are attribution keys the operator needs to find the
		// history this rename left behind.
		// codeql[go/clear-text-logging]
		slog.Error("session archive: a rename was lost to a full queue; the session's history stays under its old id",
			"from", oldID, "to", newID)
	}
}

// LastSeq implements session.SeqSeeder. A memory lookup: it runs under the store's write lock.
func (a *Archive) LastSeq(sessionID string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastSeq[sessionID]
}

// Stats reports the archive's size, bounds and losses.
func (a *Archive) Stats() Stats {
	return Stats{
		Bytes:           a.bytes.Load(),
		MaxBytes:        a.maxBytes,
		RetentionDays:   a.retainDays,
		DroppedEvents:   a.dropped.Load(),
		WriteErrors:     a.writeErrors.Load(),
		DroppedRenames:  a.droppedRenames.Load(),
		DroppedCaptures: a.droppedCaptures.Load(),
		Paused:          a.paused.Load(),
		FailedClosed:    a.failClosed.Load(),
	}
}

// Root is the directory the archive was opened at.
func (a *Archive) Root() string { return a.root }

// RetentionDays is the retention in effect, after defaulting and clamping.
func (a *Archive) RetentionDays() int { return a.retainDays }

// Close drains the queue, finishes and fsyncs every open segment, writes every changed
// session.json and stops the writer. An orderly stop loses nothing that was queued.
func (a *Archive) Close() error {
	a.closeOnce.Do(func() {
		a.closed.Store(true)
		close(a.stop)
	})
	<-a.done
	return a.closeErr
}

// inWriter runs f on the writer goroutine and waits for it — how tests read and drive state the
// writer goroutine owns without racing it.
func (a *Archive) inWriter(f func()) {
	done := make(chan struct{})
	a.ops <- op{kind: opFunc, f: f, done: done}
	<-done
}

func (a *Archive) run() {
	defer close(a.done)
	ticks := a.ticks
	if ticks == nil {
		t := time.NewTicker(a.tickEvery)
		defer t.Stop()
		ticks = t.C
	}
	for {
		select {
		case o := <-a.ops:
			a.take(o)
		case _, ok := <-ticks:
			if ok {
				a.applyOptOuts(false)
				a.tick()
			} else {
				ticks = nil
			}
		case <-a.stop:
			a.drain()
			// From here nothing more is queued or kept (sendLocked and optOutLocked check
			// stopped under a.mu), so one more drain takes every op that was, and every kept
			// opt-out is due (#1923). shutdown then writes their marks.
			a.mu.Lock()
			a.stopped = true
			a.mu.Unlock()
			a.drain()
			a.applyOptOuts(true)
			a.closeErr = a.shutdown()
			return
		}
	}
}

// drain takes every op queued now, without waiting for more.
func (a *Archive) drain() {
	for {
		select {
		case o := <-a.ops:
			a.take(o)
		default:
			return
		}
	}
}

func (a *Archive) take(o op) {
	if a.gate != nil {
		select {
		case a.held <- struct{}{}:
		default:
		}
		<-a.gate
	}
	// A kept opt-out applies before the first op queued after it (#1923).
	a.applyOptOuts(false)
	if o.n > 0 {
		a.at = o.n
	}
	switch o.kind {
	case opEvent:
		if o.after > 0 {
			a.begin(o.id, o.after)
		}
		a.write(o.id, &o.ev, o.cap)
		a.releaseCapture(o.cap)
	case opRename:
		a.rename(o.id, o.to, o.after)
	case opClear:
		a.clearAll(o.clear)
	case opDelete:
		if s := a.sessions[o.id]; s != nil {
			a.forget([]*sessionState{s})
		}
		a.deleteSession(o.id, o.clear)
	case opFunc:
		o.f()
		close(o.done)
	case opNoRecord:
		// Also while paused: the mark is one small session.json, and it is what keeps the
		// session out after a restart.
		a.withhold(o.id, a.sessions[o.id], a.now())
	}
}

// begin marks where a new store entry for id began numbering: its events start a segment of
// their own.
func (a *Archive) begin(id string, after uint64) {
	s := a.sessions[id]
	if s == nil {
		return
	}
	a.closeWriter(s)
	if s.meta.lastSeq() > after {
		s.startAfter, s.before = 0, nil
	} else {
		s.startAfter, s.before = after, s.meta.Summary.Clone()
	}
	// Published at once rather than with the event's write: a paused or failing write publishes
	// nothing, and the store's list asks for before from the moment its entry exists.
	a.publish(s)
}

// write appends one event, with its request's capture c when it has one, to its session's open
// segment, opening one if needed.
func (a *Archive) write(id string, e *model.SessionEvent, c *model.RequestCapture) {
	now := a.now()
	s := a.sessions[id]
	// Before the pause check: the marker is one small session.json, and it is the opt-out's only
	// state, so it is written while paused too (#1923).
	if a.withheld(id, s, e) {
		a.withhold(id, s, now)
		return
	}
	if a.paused.Load() {
		a.dropped.Add(1)
		return
	}
	fresh := s == nil
	if fresh {
		s = &sessionState{
			dir:  filepath.Join(a.data, dirName(id)),
			meta: &sessionMeta{ID: id, CreatedAt: now, UpdatedAt: now, Summary: session.NewSummaryFold()},
		}
		a.sessions[id] = s
	}
	if s.w == nil {
		a.makeRoomForWriter()
		w, err := newSegment(s.dir, now)
		if err != nil {
			a.writeFailed(s, err)
			return
		}
		if a.segHook != nil {
			a.segHook(w)
		}
		s.w = w
	}
	if err := s.w.appendCapture(*e, c, now); err != nil {
		a.writeFailed(s, err)
		return
	}
	s.meta.Summary.Add(id, e)
	s.meta.UpdatedAt, s.lastWrite, s.metaDirty = now, now, true
	a.publish(s)
	// Rotate on size, not only on idleness: a session busy all day kept ONE
	// segment growing without limit (idleClose never fires, planPrune never
	// deletes an open segment, and maxBytes could stay exceeded), and because
	// Page and Event decode a segment from its first event, every backward
	// page through a 20k-event segment decompressed most of it (#1566).
	// After the append, so the event that crosses the cap is IN the segment
	// being closed — no event is ever lost or duplicated by a rotation.
	if info := s.w.info(); info.Events >= maxSegmentEvents || info.Bytes >= maxSegmentBytes {
		a.closeWriter(s)
	}
	// A session's session.json exists from its first event, so a crash before the first
	// metaEvery still leaves a directory reconcile can read.
	if fresh {
		a.writeMeta(s)
	}
}

// newSegment opens a session's next segment, making its directory first; a test replaces it to
// fail there, as a full disk fails the mkdir or the create.
var newSegment = createSegment

// maxSegmentEvents and maxSegmentBytes cap one segment's size. Events is the
// binding cap on a chatty session (a 500-event page is the read unit, so
// 10k events bounds a full Earlier sweep to two segments); bytes is the
// backstop for large events.
const (
	maxSegmentEvents = 10_000
	maxSegmentBytes  = 128 << 20
)

// makeRoomForWriter closes the least recently written segment when the cap is reached.
func (a *Archive) makeRoomForWriter() {
	var open []*sessionState
	for _, s := range a.sessions {
		if s.w != nil {
			open = append(open, s)
		}
	}
	if len(open) < a.maxOpen {
		return
	}
	oldest := slices.MinFunc(open, func(x, y *sessionState) int { return x.lastWrite.Compare(y.lastWrite) })
	a.closeWriter(oldest)
}

// closeWriter finishes s's open segment and moves it into the closed list.
func (a *Archive) closeWriter(s *sessionState) {
	if s.w == nil {
		return
	}
	err := s.w.close()
	a.retire(s)
	if err != nil {
		a.writeErrors.Add(1)
		slog.Warn("session archive: closing a segment failed", "session", s.meta.ID, "error", err)
		// A segment's writes are buffered, so its close is often where a full disk shows first.
		a.noteFull(err)
	}
}

// retire moves s's writer, open or broken, into the closed list — or deletes its file when it
// never held an event.
func (a *Archive) retire(s *sessionState) {
	info := s.w.info()
	if info.Events > 0 {
		s.meta.Segments = append(s.meta.Segments, info)
	} else {
		os.Remove(filepath.Join(s.dir, info.File))
	}
	s.w = nil
	s.metaDirty = true
	a.publish(s)
}

// writeFailed counts a failed write, closes the segment it hit, and pauses the archive when the
// disk is full. The session's next event opens a fresh segment.
func (a *Archive) writeFailed(s *sessionState, err error) {
	a.writeErrors.Add(1)
	slog.Warn("session archive: write failed; closing the segment", "session", s.meta.ID, "error", err)
	if s.w != nil {
		s.w.close()
		a.retire(s)
	}
	a.noteFull(err)
}

// noteFull pauses the archive when err is a full disk (diskFull, per platform), until the next
// retention pass. Every write path reports here: an event's append, a segment's close, a
// session.json.
func (a *Archive) noteFull(err error) {
	if diskFull(err) && !a.paused.Swap(true) {
		slog.Warn("session archive: the disk is full; pausing until the next retention pass",
			"effect", "events are not archived until then; live sessions are unaffected")
	}
}

// rename follows the store's rename of oldID to newID: session.json is rewritten with the new id
// first, then the directory moved. A crash between the two leaves a session.json naming the new
// id under the old directory, which adopt finishes at the next start.
func (a *Archive) rename(oldID, newID string, after uint64) {
	s := a.sessions[oldID]
	if s == nil {
		return
	}
	// A withheld session stays withheld under its new id (#1923): the store's entry moves to newID
	// whatever happens to the files here. On the paths that move the fold, renameEntry and the
	// move below keep its mark; where the move is refused, the new id is marked in place. All on
	// the writer, in FIFO order with any later delete or clear of newID.
	marked := s.meta.Summary.NoRecord()
	newDir := filepath.Join(a.data, dirName(newID))
	if _, taken := a.sessions[newID]; taken {
		slog.Warn("session archive: rename target already has history; keeping it under the old id",
			"from", oldID, "to", newID)
		if marked {
			a.withhold(newID, a.sessions[newID], a.now())
		}
		return
	}
	if _, err := os.Stat(newDir); err == nil {
		slog.Warn("session archive: rename target directory exists; keeping history under the old id",
			"from", oldID, "to", newID)
		// newID's next event would build its state on that directory anyway (write), so mark it
		// there now, as for a taken target: unflagged events under newID must not be recorded.
		if marked {
			a.withhold(newID, nil, a.now())
		}
		return
	}
	if after > 0 && a.renameEntry(s, oldID, newID, newDir, after) {
		// The history stayed under oldID, whole or in part. If no part moved, newID has no state
		// yet, and gets the mark as a marker.
		if marked && a.sessions[newID] == nil {
			a.withhold(newID, nil, a.now())
		}
		return
	}
	a.closeWriterBeforeRename(s) // a no-op except on Windows: see rename_windows.go
	s.meta.ID = newID
	// Dirty before the write: a failure is retried, and Close reports a withheld session's (#1923).
	s.metaDirty = true
	a.writeMeta(s)
	if err := os.Rename(s.dir, newDir); err != nil {
		slog.Warn("session archive: could not move a renamed session's directory; it will be moved at the next start",
			"from", oldID, "to", newID, "error", err)
	} else {
		s.dir = newDir
	}
	delete(a.sessions, oldID)
	a.sessions[newID] = s
	a.unpublish(oldID)
	a.publish(s)
}

// renameEntry renames the segments of oldID that a store entry numbering after `after` wrote,
// and leaves the rest under oldID. It reports false when every segment is the entry's, for
// rename to move the directory whole.
func (a *Archive) renameEntry(s *sessionState, oldID, newID, newDir string, after uint64) bool {
	segs := slices.Clone(s.meta.Segments)
	if s.w != nil {
		segs = append(segs, s.w.info())
	}
	isEntry := func(seg SegmentInfo) bool { return seg.Events > 0 && seg.FirstSeq > after }
	entry := 0
	for _, seg := range segs {
		if isEntry(seg) {
			entry++
		}
	}
	startAfter, before := s.startAfter, s.before
	s.startAfter, s.before = 0, nil
	// Both folds below are rebuilt from segments, which do not hold the mark (#1923).
	noRec := s.meta.Summary.NoRecord()
	if entry == len(segs) {
		if startAfter == after {
			a.closeWriter(s)
			s.meta.Summary, _ = foldSegments(s.dir, s.meta.Segments, oldID)
			if noRec {
				s.meta.Summary.MarkNoRecord()
			}
		} else {
			// The fold also holds the history's events, which stay under oldID. The new id must
			// not take the history's hosts as its own.
			s.meta.Summary.ForgetInferenceHosts()
		}
		return false
	}
	if entry == 0 {
		return true
	}
	if startAfter != after {
		slog.Warn("session archive: cannot tell a renamed session's events from earlier ones; keeping them under the old id",
			"from", oldID, "to", newID)
		return true
	}

	a.closeWriter(s)
	var keep, move []SegmentInfo
	for _, seg := range s.meta.Segments {
		if isEntry(seg) {
			move = append(move, seg)
		} else {
			keep = append(keep, seg)
		}
	}
	slices.SortFunc(move, func(x, y SegmentInfo) int { return cmp.Compare(x.FirstSeq, y.FirstSeq) })
	since, createdAt := foldSegments(s.dir, move, oldID)
	if createdAt.IsZero() {
		createdAt = a.now()
	}
	ns := &sessionState{
		dir:       newDir,
		meta:      &sessionMeta{ID: newID, CreatedAt: createdAt, UpdatedAt: latestWrite(move), Summary: since, Segments: move},
		lastWrite: s.lastWrite,
	}
	renewed := s.meta.UpdatedAt // a withheld session's last event, which wrote no segment
	if noRec {
		ns.meta.Summary.MarkNoRecord()
		// The marker lives retainDays after the session's last event (keepMarker), not after its
		// last segment.
		ns.meta.UpdatedAt = later(ns.meta.UpdatedAt, renewed)
	}
	// session.json first: a crash before a segment moves leaves it listed where it is not, which
	// reconcile drops, rather than a directory loadMetas cannot read.
	if err := writeMeta(newDir, ns.meta); err != nil {
		a.writeErrors.Add(1)
		slog.Warn("session archive: could not write a renamed session's session.json; keeping its history under the old id",
			"from", oldID, "to", newID, "error", err)
		os.RemoveAll(newDir)
		return true
	}
	ns.meta.Segments = nil
	for _, seg := range move {
		if err := os.Rename(filepath.Join(s.dir, seg.File), filepath.Join(newDir, seg.File)); err != nil {
			a.writeErrors.Add(1)
			slog.Warn("session archive: could not move a renamed session's segment; it stays under the old id",
				"from", oldID, "to", newID, "file", seg.File, "error", err)
			keep = append(keep, seg)
			ns.metaDirty = true
			continue
		}
		ns.meta.Segments = append(ns.meta.Segments, seg)
	}
	// A CLONE: before was published, and the old id's live fold is Added to from here on.
	s.meta.Segments, s.meta.Summary, s.meta.UpdatedAt = keep, before.Clone(), latestWrite(keep)
	if noRec {
		// before predates the opt-out, so it does not hold the mark; the old id keeps it (#1923),
		// and the renewal time with it.
		s.meta.Summary.MarkNoRecord()
		s.meta.UpdatedAt = later(s.meta.UpdatedAt, renewed)
	}
	a.writeMeta(s)
	if ns.metaDirty {
		a.writeMeta(ns)
	}
	a.sessions[newID] = ns
	a.publish(s)
	a.publish(ns)
	return true
}

// foldSegments reads segs back from dir and folds their events, recorded under id, in seq order.
// It also returns the first event's time.
func foldSegments(dir string, segs []SegmentInfo, id string) (*session.SummaryFold, time.Time) {
	segs = slices.Clone(segs)
	slices.SortFunc(segs, func(x, y SegmentInfo) int { return cmp.Compare(x.FirstSeq, y.FirstSeq) })
	f := session.NewSummaryFold()
	var first time.Time
	for _, seg := range segs {
		if _, err := readSegment(filepath.Join(dir, seg.File), func(e *model.SessionEvent) bool {
			if first.IsZero() {
				first = e.At
			}
			f.Add(id, e)
			return true
		}); err != nil {
			slog.Warn("session archive: could not read a renamed segment back for its summary", "file", seg.File, "error", err)
			// The fold lacks this segment's evidence, so it cannot vouch for a table.
			f.ForgetInferenceHosts()
		}
	}
	return f, first
}

// latestWrite is the last time any of segs was written.
func latestWrite(segs []SegmentInfo) time.Time {
	var t time.Time
	for _, seg := range segs {
		if seg.LastWrite.After(t) {
			t = seg.LastWrite
		}
	}
	return t
}

// tick is the writer goroutine's clock: flush, idle close, session.json cadence, retention.
func (a *Archive) tick() {
	now := a.now()
	for _, s := range a.sessions {
		if s.w == nil {
			continue
		}
		if err := s.w.flush(); err != nil {
			a.writeFailed(s, err)
			continue
		}
		if now.Sub(s.lastWrite) >= a.idleClose {
			a.closeWriter(s)
		}
	}
	if now.Sub(a.lastMeta) >= metaEvery {
		for _, s := range a.sessions {
			if s.metaDirty {
				a.writeMeta(s)
			}
		}
		a.lastMeta = now
	}
	if now.Sub(a.lastPrune) >= pruneEvery {
		a.prune(now)
		a.lastPrune = now
		if a.paused.Swap(false) {
			slog.Info("session archive: resuming after a full disk")
		}
	}
	if now.Sub(a.lastCompact) >= 24*time.Hour {
		a.compactForgotten(now)
		a.lastCompact = now
	}
	if d := a.dropped.Load(); d > a.reportedDrops && now.Sub(a.lastDropLog) >= time.Minute {
		slog.Warn("session archive: events were not archived", "dropped", d-a.reportedDrops, "droppedTotal", d)
		a.reportedDrops, a.lastDropLog = d, now
	}
	if d := a.droppedCaptures.Load(); d > a.reportedCaptureDrops && now.Sub(a.lastCaptureDropLog) >= time.Minute {
		slog.Warn("session archive: request captures were not archived; their events were",
			"dropped", d-a.reportedCaptureDrops, "droppedTotal", d, "reason", "too many bytes waiting for the writer")
		a.reportedCaptureDrops, a.lastCaptureDropLog = d, now
	}
	a.refreshBytes()
}

// prune deletes what retention says to, and every session left with nothing on disk.
func (a *Archive) prune(now time.Time) {
	var refs []segmentRef
	byDir := map[string]*sessionState{}
	for _, s := range a.sessions {
		byDir[s.dir] = s
		for _, seg := range s.meta.Segments {
			refs = append(refs, segmentRef{SessionDir: s.dir, Info: seg})
		}
		if s.w != nil {
			refs = append(refs, segmentRef{SessionDir: s.dir, Info: s.w.info(), Open: true})
		}
	}
	lastBefore := map[*sessionState]uint64{}
	for _, r := range planPrune(refs, now, a.retainDays, a.maxBytes) {
		s := byDir[r.SessionDir]
		if _, seen := lastBefore[s]; !seen {
			lastBefore[s] = s.meta.lastSeq()
		}
		if err := os.Remove(filepath.Join(r.SessionDir, r.Info.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("session archive: could not delete a segment retention expired", "file", r.Info.File, "error", err)
			continue
		}
		s.meta.Segments = slices.DeleteFunc(s.meta.Segments, func(x SegmentInfo) bool { return x.File == r.Info.File })
		s.metaDirty = true
		a.publish(s)
	}
	var gone []*sessionState
	for _, s := range a.sessions {
		if s.w != nil || len(s.meta.Segments) > 0 {
			continue
		}
		if keepMarker(s, now, a.retainDays) {
			a.markerOnly(s) // its history expired: keep the mark, not the history's fold
			continue
		}
		gone = append(gone, s)
	}
	a.forget(gone)
	for _, s := range gone {
		id := s.meta.ID
		if err := os.RemoveAll(s.dir); err != nil {
			slog.Warn("session archive: could not remove an emptied session", "dir", s.dir, "error", err)
			continue
		}
		delete(a.sessions, id)
		a.unpublish(id)
		// Forget the session's numbering only if nothing newer than what was on disk was
		// recorded since: an event still queued for it must keep its seq out of reuse.
		a.mu.Lock()
		if a.lastSeq[id] <= lastBefore[s] {
			delete(a.lastSeq, id)
		}
		a.mu.Unlock()
	}
	for _, s := range a.sessions {
		if s.metaDirty && len(lastBefore) > 0 {
			if _, touched := lastBefore[s]; touched {
				a.writeMeta(s)
			}
		}
	}
	a.refreshBytes()
}

// refreshBytes recomputes the archive's size from every session's segments.
func (a *Archive) refreshBytes() {
	var total int64
	for _, s := range a.sessions {
		for _, seg := range s.meta.Segments {
			total += seg.Bytes
		}
		if s.w != nil {
			total += s.w.info().Bytes
		}
	}
	a.bytes.Store(total)
}

// writeMeta writes s's session.json: the closed segments, the open one as it stands, and the
// summary — one snapshot, as sessionMeta requires.
func (a *Archive) writeMeta(s *sessionState) {
	m := *s.meta
	m.Segments = slices.Clone(s.meta.Segments)
	if s.w != nil {
		m.Segments = append(m.Segments, s.w.info())
	}
	if err := writeMeta(s.dir, &m); err != nil {
		a.writeErrors.Add(1)
		slog.Warn("session archive: could not write session.json", "session", s.meta.ID, "error", err)
		a.noteFull(err)
		return
	}
	s.metaDirty = false
}

// shutdown closes every writer and writes every changed session.json.
func (a *Archive) shutdown() error {
	var errs []error
	for _, s := range a.sessions {
		if s.w == nil {
			continue
		}
		if err := s.w.close(); err != nil {
			errs = append(errs, fmt.Errorf("session %s: %w", s.meta.ID, err))
		}
		a.retire(s)
	}
	for _, s := range a.sessions {
		if s.metaDirty {
			a.writeMeta(s)
			// A withheld session's marker is its opt-out: report one that could not be written,
			// rather than restart without it (#1923). No session id: it comes from a client header.
			if s.metaDirty && s.meta.Summary.NoRecord() {
				errs = append(errs, errors.New("a withheld session's marker could not be written"))
			}
		}
	}
	return errors.Join(errs...)
}

// indexEntry is one session as readers see it. Every field is a fresh copy, never mutated after
// publish, so a reader holding one needs no lock.
type indexEntry struct {
	dir string
	// segments are the closed segments, then — when open is true — the one still being written.
	segments []SegmentInfo
	open     bool
	summary  session.SessionSummary
	// startAfter and before are the writer's sessionState fields of the same names: where the
	// store's current entry for this id began numbering, and the fold of what the session held
	// then. before is SHARED with the writer rather than copied, because it is immutable: begin
	// makes it as a fresh clone, nothing folds into it, and renameEntry clones it before reusing it
	// as a live fold.
	startAfter uint64
	before     *session.SummaryFold
	// hosts and hostsKnown are the summary fold's InferenceHosts table.
	hosts      model.InferenceHosts
	hostsKnown bool
}

// InferenceHosts implements session.HostsKeeper: a copy of the table the writer published for
// id, over every event it wrote. A memory lookup under idxMu, the leaf lock Prior takes under the
// store's lock.
func (a *Archive) InferenceHosts(id string) (model.InferenceHosts, bool) {
	a.idxMu.RLock()
	e := a.index[id]
	a.idxMu.RUnlock()
	if e == nil {
		return nil, true
	}
	return slices.Clone(e.hosts), e.hostsKnown
}

// publish replaces s's entry in the reader index. Writer goroutine only.
func (a *Archive) publish(s *sessionState) {
	e := &indexEntry{dir: s.dir, segments: slices.Clone(s.meta.Segments)}
	if s.w != nil {
		e.segments = append(e.segments, s.w.info())
		e.open = true
	}
	e.summary = s.meta.Summary.Summary(s.meta.ID)
	e.summary.CreatedAt, e.summary.UpdatedAt = s.meta.CreatedAt, s.meta.UpdatedAt
	e.startAfter, e.before = s.startAfter, s.before
	e.hosts, e.hostsKnown = s.meta.Summary.InferenceHosts() // a copy
	a.idxMu.Lock()
	a.index[s.meta.ID] = e
	a.idxMu.Unlock()
}

// unpublish removes id from the reader index. Writer goroutine only.
func (a *Archive) unpublish(id string) {
	a.idxMu.Lock()
	delete(a.index, id)
	a.idxMu.Unlock()
}
