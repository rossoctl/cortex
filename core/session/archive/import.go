package archive

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session"
)

// ErrLive and ErrExists are the refusals of WriteSession.
var (
	ErrLive   = errors.New("session archive: the session has live events")
	ErrExists = errors.New("session archive: the session is already archived")
)

var errClosed = errors.New("the session archive is closed")

// Lookup returns the archived summary of id from the reader index.
func (a *Archive) Lookup(id string) (session.SessionSummary, bool) {
	e, ok := a.entry(id)
	return e.summary, ok
}

// WriteSession writes events as the whole session id and returns when they are on disk
// (segment closed and fsynced, session.json written, bytes refreshed). It numbers Seq from 1 in
// order and sets SessionID. With replace, it first deletes the archived session in the same
// writer op, so no live event lands between.
//
// The refusals are decided on the writer goroutine, after every event queued before the call:
//   - ErrLive when the archive holds id without the imported mark, or when the store numbered an
//     event for id that the archive does not hold yet (a live event is queued or was dropped).
//   - ErrExists when replace is false and the archive holds id.
//
// A closed archive returns an error.
func (a *Archive) WriteSession(id string, events []model.SessionEvent, replace bool) error {
	if len(events) == 0 {
		return errors.New("session archive: no events to write")
	}
	if a.closed.Load() {
		return errClosed
	}
	var err error
	o := op{kind: opFunc, done: make(chan struct{}), f: func() { err = a.writeSession(id, events, replace) }}
	// The writer stops reading ops at Close, so each wait also watches a.done.
	select {
	case a.ops <- o:
	case <-a.done:
		return errClosed
	}
	select {
	case <-o.done:
		return err
	case <-a.done:
		return errClosed
	}
}

// writeSession is WriteSession on the writer goroutine.
func (a *Archive) writeSession(id string, events []model.SessionEvent, replace bool) error {
	s := a.sessions[id]
	// The check and the reservation are one critical section: a live Record after it numbers
	// after the import (SeqSeeder), never from 1.
	a.mu.Lock()
	old := a.lastSeq[id]
	switch {
	case s != nil && s.meta.Summary.NoRecord(), a.failClosed.Load():
		// The session asked not to be recorded (#1923), or the archive failed closed and no
		// longer knows which sessions asked. A kept opt-out needs no check here: this op is
		// queued after its place, so the writer has applied it. The marker is the user's own
		// choice, so no import adds to it or replaces it, also one whose events were imported
		// first.
		a.mu.Unlock()
		return ErrLive
	case s == nil && old > 0:
		a.mu.Unlock()
		return ErrLive
	case s != nil && (s.meta.Summary.Summary(id).Source == "" || old > s.meta.lastSeq()):
		// old past what is on disk is a live event queued for an imported session: a replace
		// would number its own events into that event's seq.
		a.mu.Unlock()
		return ErrLive
	case s != nil && !replace:
		a.mu.Unlock()
		return ErrExists
	}
	reserved := uint64(len(events))
	a.lastSeq[id] = reserved
	a.mu.Unlock()

	// restore gives the numbering back, unless a live event has taken it since.
	restore := func(err error) error {
		a.mu.Lock()
		if a.lastSeq[id] == reserved {
			if old == 0 {
				delete(a.lastSeq, id)
			} else {
				a.lastSeq[id] = old
			}
		}
		a.mu.Unlock()
		return err
	}
	// deleteSession gets an EMPTY seqs map, so that its forgetSeqs keeps the numbering reserved
	// above.
	del := func() error {
		p := &pendingClear{done: make(chan struct{}), seqs: map[string]uint64{}}
		a.deleteSession(id, p)
		return p.err
	}
	// A replace holds the old copy aside, not deleted, until the new one is written whole: on a full
	// disk the new copy's write fails, and deleting first lost the archived session (the import's
	// source may be gone by then). held is the old copy's state and hold its directory meanwhile.
	var held *sessionState
	var hold string
	// fail erases what part of the session reached disk, puts a held old copy back, then restores.
	fail := func(err error) error {
		dir := filepath.Join(a.data, dirName(id))
		derr := del()
		if derr != nil {
			if _, serr := os.Lstat(dir); errors.Is(serr, fs.ErrNotExist) {
				// Nothing of the new copy reached disk: its directory was never made (a full disk
				// refuses the mkdir too), so the erase had nothing to move. Drop the state the
				// write began for it; there is nothing to erase.
				delete(a.sessions, id)
				a.unpublish(id)
				derr = nil
			}
		}
		if derr != nil {
			// The partial copy stays on disk (on Windows a reader may hold it open), so its seqs
			// stay reserved. The held old copy cannot go back to its place, and in the trash the
			// next Open would delete it: it is kept under a name Open leaves alone, and the log
			// says where.
			if held != nil {
				keep := filepath.Join(a.root, fmt.Sprintf("%s%s-%d", keptPrefix, dirName(id), time.Now().UnixNano()))
				if rerr := os.Rename(hold, keep); rerr != nil {
					slog.Error("session archive: a failed replace could not erase its partial copy, nor keep the old copy aside; the next start deletes it",
						"session", id, "old_copy", hold, "error", rerr)
				} else {
					slog.Error("session archive: a failed replace could not erase its partial copy; the old copy is kept aside",
						"session", id, "old_copy", keep)
				}
			}
			return errors.Join(err, derr)
		}
		if held != nil {
			if rerr := os.Rename(hold, held.dir); rerr != nil {
				old = 0 // the old copy is in the trash now, so its numbering is not restored
				return restore(errors.Join(err, fmt.Errorf("session archive: the old copy could not be put back: %w", rerr)))
			}
			a.sessions[id] = held
			a.publish(held)
			a.refreshBytes()
		}
		return restore(err)
	}
	// Paused is checked first: on a disk already known to be full, refuse without touching anything.
	if a.paused.Load() {
		return restore(errors.New("session archive: paused after a full disk"))
	}
	if s != nil {
		// The ledger holds the old copy's turns. If the write below fails or the process stops, the
		// record keeps the next import from counting them again.
		// shortcut: after a failed replace, the next import also skips a turn that only the new
		// copy has, when its request is inside the old copy's span (a parallel subagent). Keep the
		// request ids of the old copy with the record if that undercount shows up.
		a.forget([]*sessionState{s})
		a.closeWriter(s)
		// Under the trash prefix: a crash before the end leaves a directory the next Open deletes,
		// which loses the old copy as a delete before the write did, and no more.
		hold = filepath.Join(a.root, fmt.Sprintf("%shold-%d", trashPrefix, time.Now().UnixNano()))
		if err := os.Rename(s.dir, hold); err != nil {
			return restore(fmt.Errorf("session archive: could not move the old copy aside: %w", err))
		}
		delete(a.sessions, id)
		a.unpublish(id)
		held = s
	}

	// write counts its failures instead of returning them; a change in the count is this
	// write's failure, since only the writer goroutine (this one) counts.
	errs := a.writeErrors.Load()
	for i := range events {
		e := events[i]
		e.Seq, e.SessionID = uint64(i+1), id
		a.write(id, &e, nil)
		if a.writeErrors.Load() != errs || a.paused.Load() {
			return fail(errors.New("session archive: the write failed; see the log"))
		}
	}
	s = a.sessions[id]
	a.closeWriter(s)
	// Retention and the usage replay judge a segment by LastWrite: for an import that is its
	// newest event, not the import time.
	for i := range s.meta.Segments {
		seg := &s.meta.Segments[i]
		if seg.FirstSeq < 1 || seg.LastSeq > uint64(len(events)) {
			continue
		}
		var t time.Time
		for _, e := range events[seg.FirstSeq-1 : seg.LastSeq] {
			if e.At.After(t) {
				t = e.At
			}
		}
		if !t.IsZero() {
			seg.LastWrite = t
			// A reconcile reads the mtime when session.json does not match the segment file.
			_ = os.Chtimes(filepath.Join(s.dir, seg.File), t, t)
		}
	}
	// The session list sorts by UpdatedAt: an import must sort by its events, not the import time.
	var first, last time.Time
	for i := range events {
		if t := events[i].At; !t.IsZero() {
			if first.IsZero() || t.Before(first) {
				first = t
			}
			if t.After(last) {
				last = t
			}
		}
	}
	if !last.IsZero() {
		s.meta.CreatedAt, s.meta.UpdatedAt = first, last
	}
	a.writeMeta(s)
	if a.writeErrors.Load() != errs {
		return fail(errors.New("session archive: the write failed; see the log"))
	}
	if held != nil {
		// The new copy is whole: the old one goes.
		if err := os.RemoveAll(hold); err != nil {
			slog.Warn("session archive: replaced a session, but its old copy was not fully deleted; the next start deletes it",
				"dir", hold, "error", err)
		}
	}
	a.publish(s)
	a.refreshBytes()
	return nil
}
