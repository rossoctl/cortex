package archive

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session"
)

// PageInfo is what a page says about the archived session as a whole.
type PageInfo struct {
	// TotalEvents is how many events the archive holds for the session.
	TotalEvents int
	// OldestSeq is the first seq of its oldest retained segment.
	OldestSeq uint64
}

// entry is a reader's snapshot of one session from the index.
func (a *Archive) entry(id string) (indexEntry, bool) {
	a.idxMu.RLock()
	defer a.idxMu.RUnlock()
	e, ok := a.index[id]
	if !ok {
		return indexEntry{}, false
	}
	return *e, true
}

// Page calls fn, newest first, for the archived events of id numbered below before — every
// event when before is 0 — until limit events or fn returns false. ok is false when the archive
// holds nothing under id.
//
// RUNS ON THE CALLER'S GOROUTINE against the index snapshot, never on the writer's: decoding a
// segment takes a fraction of a second, and the writer must not queue behind it. The open
// segment reads up to its last flush, at most a tick behind; anything newer is still in memory
// for a resident session.
//
// Memory is bounded by limit: each segment is scanned forward keeping only its newest qualifying
// events, so a page never holds a whole segment of events.
func (a *Archive) Page(id string, before uint64, limit int, fn func(*model.SessionEvent) bool) (PageInfo, bool, error) {
	e, ok := a.entry(id)
	if !ok || len(e.segments) == 0 {
		return PageInfo{}, false, nil
	}
	info := PageInfo{TotalEvents: e.summary.EventCount, OldestSeq: e.segments[0].FirstSeq}
	remaining := limit
	for i := len(e.segments) - 1; i >= 0 && remaining > 0; i-- {
		seg := e.segments[i]
		if before > 0 && seg.FirstSeq >= before {
			continue
		}
		newest := newLastN(remaining)
		_, err := segmentReader(filepath.Join(e.dir, seg.File), func(ev *model.SessionEvent) bool {
			if before > 0 && ev.Seq >= before {
				return false // a segment's seqs only rise: nothing after this qualifies
			}
			newest.push(ev)
			return true
		})
		if errors.Is(err, fs.ErrNotExist) {
			continue // pruned or renamed since the snapshot; the rest of the page still stands
		}
		if err != nil {
			return info, true, err
		}
		evs := newest.items()
		for j := len(evs) - 1; j >= 0; j-- {
			evs[j].SessionID = id
			if !fn(evs[j]) {
				return info, true, nil
			}
			remaining--
		}
	}
	return info, true, nil
}

// Event returns the archived event of id numbered seq. ok is false when the archive does not hold
// it — never a neighbour in its place.
func (a *Archive) Event(id string, seq uint64) (*model.SessionEvent, bool, error) {
	path, ok := a.segmentOf(id, seq)
	if !ok {
		return nil, false, nil
	}
	var found *model.SessionEvent
	_, err := readSegment(path, func(ev *model.SessionEvent) bool {
		if ev.Seq == seq {
			found = ev
		}
		return ev.Seq < seq
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || found == nil {
		return nil, false, err
	}
	found.SessionID = id
	return found, true, nil
}

// Capture returns the request the archived event of id numbered seq captured, rebuilt byte for
// byte and checked against its hash. ok is false when the archive does not hold the event or the
// event has no capture: it is not a request, or it was written before lossless capture. err is
// set when the capture is there but cannot be rebuilt exactly.
func (a *Archive) Capture(id string, seq uint64) (*model.RequestCapture, bool, error) {
	path, ok := a.segmentOf(id, seq)
	if !ok {
		return nil, false, nil
	}
	c, err := readCapture(path, seq)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || c == nil {
		return nil, false, err
	}
	return c, true, nil
}

// segmentOf is the path of the segment of id whose range holds seq, newest first.
func (a *Archive) segmentOf(id string, seq uint64) (string, bool) {
	e, ok := a.entry(id)
	if !ok {
		return "", false
	}
	for i := len(e.segments) - 1; i >= 0; i-- {
		seg := e.segments[i]
		open := e.open && i == len(e.segments)-1
		if seq < seg.FirstSeq || (!open && seq > seg.LastSeq) {
			continue
		}
		return filepath.Join(e.dir, seg.File), true
	}
	return "", false
}

// Summaries returns every archived session's summary, most recently updated first: the same
// figures ListSessions reports for a resident session, from the archive's fold. Resident and
// the live-only fields are left for the caller.
func (a *Archive) Summaries() []session.SessionSummary {
	a.idxMu.RLock()
	out := make([]session.SessionSummary, 0, len(a.index))
	for _, e := range a.index {
		out = append(out, e.summary)
	}
	a.idxMu.RUnlock()
	slices.SortFunc(out, func(x, y session.SessionSummary) int {
		return cmp.Compare(y.UpdatedAt.UnixNano(), x.UpdatedAt.UnixNano())
	})
	return out
}

// Prior implements session.PriorKeeper: the fold of what id held before the store entry
// numbering after `after` began. ok only when the writer has marked that entry's start, because
// exactly then is before the history up to `after` and nothing of the entry's: begin runs in queue
// order, after every earlier event and before any of the entry's. Until the writer takes the
// entry's first event, and wherever it could mark none, the answer is false, and the store shows
// the entry's own figures — an undercount, never a double count.
//
// A memory lookup under idxMu, safe under the store's read lock because idxMu is a LEAF lock: it
// may be taken while the store's read lock is held, as here, but nothing is ever acquired while
// idxMu is held, so no lock cycle can pass through it.
func (a *Archive) Prior(sessionID string, after uint64) (session.Prior, bool) {
	a.idxMu.RLock()
	e := a.index[sessionID]
	a.idxMu.RUnlock()
	if e == nil || e.before == nil || e.startAfter != after {
		return session.Prior{}, false
	}
	return session.Prior{Fold: e.before, CreatedAt: e.summary.CreatedAt}, true
}

// lastN keeps the newest n events pushed into it.
type lastN struct {
	buf  []*model.SessionEvent
	next int
	full bool
}

func newLastN(n int) *lastN { return &lastN{buf: make([]*model.SessionEvent, n)} }

func (l *lastN) push(e *model.SessionEvent) {
	if len(l.buf) == 0 {
		return
	}
	l.buf[l.next] = e
	l.next = (l.next + 1) % len(l.buf)
	if l.next == 0 {
		l.full = true
	}
}

// items returns what it holds, oldest first.
func (l *lastN) items() []*model.SessionEvent {
	if !l.full {
		return slices.Clone(l.buf[:l.next])
	}
	return append(slices.Clone(l.buf[l.next:]), l.buf[:l.next]...)
}

var _ session.History = (*Archive)(nil)

// earlierPage is how many events Earlier asks Page for at a time, which bounds the events one
// read holds.
var earlierPage = 500

// Earlier implements session.History: Page after Page, each below the oldest event the last
// one returned, until fn returns false or the session's oldest archived event.
func (a *Archive) Earlier(id string, before uint64, fn func(*model.SessionEvent) bool) error {
	for {
		n, last, stopped := 0, uint64(0), false
		_, ok, err := a.Page(id, before, earlierPage, func(e *model.SessionEvent) bool {
			n, last = n+1, e.Seq
			stopped = !fn(e)
			return !stopped
		})
		// last <= 1: nothing is numbered below it, and a before of 0 would start over.
		if err != nil || !ok || stopped || n < earlierPage || last <= 1 {
			return err
		}
		before = last
	}
}

// segmentReader is readSegment for Page and NewestFirst, a variable so a test can count the
// reads.
var segmentReader = readSegment

// NewestFirst calls fn for id's archived events, newest first, until fn returns false or the
// first event older than since (no floor when since is zero), which it does not pass. That is
// what Earlier(id, 0, fn) passes to an fn that stops at that event, so it is for a walk that
// would otherwise call Earlier with since in fn.
//
// ONE READ OF EACH SEGMENT. Earlier reads a segment from its start for each page, so a walk
// of a whole session reads a full segment twenty times (10,000 events, 500 a page), about ten
// segments' worth of decoding. An export of a few hundred MB of archive took minutes for it.
// NewestFirst reads the segments newest first, each once, and stops at the first that reaches
// back past since.
//
// IT HOLDS ONE SEGMENT'S EVENTS AT A TIME, the ones after its newest event older than since,
// where Page holds a page: a segment's events can only be passed newest first once all of them
// are read. A segment is at most 10,000 events (maxSegmentEvents), and their large strings are
// the segment's own, which its read decodes whole either way. The slice that holds them is
// reused, so its slots are cleared before each reuse: a slot left set would keep a segment
// already passed, and its strings, alive while the next is decoded.
//
// EACH SEQ IS PASSED AT MOST ONCE, and never as an event that Capture and Event would not
// resolve it to. Those find a seq in the newest segment whose range holds it, and there at its
// first record. So a seq that a newer segment holds is not passed again from an older one, and
// a seq written twice in one segment is passed as its first record. For the seqs the archive
// writes, unique and rising, that passes every event, as Earlier did. A session whose
// numbering restarted (an archive written before seqs were seeded across restarts, or a
// rename refused because its target had history) holds a seq twice, and only one of the two
// is passed. A caller that keys captures, responses or turns by seq then gets each event's own,
// or none when the lookup resolves the seq into a newer segment's range that lacks it: never
// another event's. Earlier passed such repeats in some pages and not in others.
//
// It runs on the caller's goroutine. When ctx has ended, before or during the walk or in an fn,
// it passes nothing more and returns ctx's error.
func (a *Archive) NewestFirst(ctx context.Context, id string, since time.Time, fn func(*model.SessionEvent) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e, ok := a.entry(id)
	if !ok {
		return nil
	}
	var kept []*model.SessionEvent
	newer := map[uint64]struct{}{} // the seqs the segments read so far hold
	seen := map[uint64]struct{}{}  // the seqs of the segment being read, so far
	for i := len(e.segments) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		clear(kept)
		kept = kept[:0]
		clear(seen)
		floor := false
		_, err := segmentReader(filepath.Join(e.dir, e.segments[i].File), func(ev *model.SessionEvent) bool {
			if ctx.Err() != nil {
				return false
			}
			_, again := seen[ev.Seq]
			seen[ev.Seq] = struct{}{}
			if !since.IsZero() && ev.At.Before(since) {
				// Only what follows it is passed. Cleared as below; only the used slots, since
				// every slot past them is already clear.
				clear(kept)
				kept, floor = kept[:0], true
				return true
			}
			if !again { // a seq's later record in a segment is one no lookup returns
				kept = append(kept, ev)
			}
			return true
		})
		if errors.Is(err, fs.ErrNotExist) {
			continue // pruned or renamed since the snapshot, as in Page
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for j := len(kept) - 1; j >= 0; j-- {
			ev := kept[j]
			if _, held := newer[ev.Seq]; held {
				continue // a newer segment's event has this seq, and lookups find that one
			}
			if err := ctx.Err(); err != nil {
				return err // ended by an earlier fn
			}
			ev.SessionID = id
			if !fn(ev) {
				return ctx.Err()
			}
		}
		if floor {
			break
		}
		for s := range seen {
			newer[s] = struct{}{}
		}
	}
	return ctx.Err()
}

// Newest returns id's newest archived events, oldest first: what NewestFirst passes, at most
// limit of them. more reports that the limit, not since or the session's start, ended it: an
// event that counts was left out.
func (a *Archive) Newest(ctx context.Context, id string, since time.Time, limit int) (events []model.SessionEvent, more bool, err error) {
	err = a.NewestFirst(ctx, id, since, func(e *model.SessionEvent) bool {
		if len(events) >= limit {
			more = true
			return false
		}
		events = append(events, *e)
		return true
	})
	if err != nil {
		return nil, false, err
	}
	slices.Reverse(events)
	return events, more, nil
}
