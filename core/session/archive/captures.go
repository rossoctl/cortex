package archive

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/rossoctl/cortex/core/model"
)

// captureBudget is how many bytes of blocks a Captures holds at once, past the blocks of the one
// capture that needs more, and how many bytes of capture records, past the one record that
// passes it. A var so a test can make it small.
var captureBudget = 64 << 20

// errPassEnded marks a cand a block pass ended before, at the segment's end or a short read.
var errPassEnded = errors.New("archive: the block pass ended before this event")

// recordReader reads a segment's records (readRecordsWith). A var so a test can count the reads.
var recordReader = readRecordsWith

// Captures reads the captures of a set of one session's events, each segment twice for all of
// them (more when its records or blocks pass the budget), where Capture reads it twice for
// each: an export reads every model call's request and response, so a session of n calls in
// one segment cost 4n reads of that segment, each from its start.
//
// THE SAME TWO PASSES AS readCapture, over a segment instead of an event. The first finds the
// capture records of the planned events from the one asked for on, and stops when it holds
// captureBudget bytes of them: those events are the window. The second keeps the blocks the
// window's records name, and stops when it holds captureBudget bytes of them: the events whose
// blocks it has read are one chunk, and a later chunk is read by a later pass. An event outside
// the window starts a new one, from it. An export asks for the events in about the order they
// were written, so it reads each window and chunk once. In any order, an event costs no more
// reads than Capture's two: a first pass and a block pass when it starts a window, one block
// pass at most when it starts a chunk, none when its chunk is held. Except after a block pass
// that ended early: each event it did not reach is then read alone, by Capture's two reads.
//
// THE SAME ANSWER AS Capture, for each event: the record of the first event at or past the seq,
// and each block as it was last written before that event. A capture is rebuilt when it is
// asked for, not kept, so a chunk holds blocks, which an export's calls share, and not bodies,
// which repeat them.
//
// WHAT IT HOLDS: one window of one segment at a time. Of its blocks, captureBudget bytes, one
// block and one capture's at most; of its capture records, captureBudget bytes and one record,
// each let go as its capture is handed out. Moving to another segment lets the last one's go.
//
// A seq not planned, or one whose segment changed since (a lookup whose answer moved when the
// open segment closed), is read by Capture's path, alone. So is one already handed out, or one
// a block pass ended before, by an error or a short read (a failed read may not fail again,
// and a chunk holds only events a pass reached). A seq the first pass just ended
// before (the end of the segment, or an error) is answered as Capture's first pass would answer
// it then; asked again, it starts a new window, so a segment that grew meanwhile is read again.
// What the window found is kept while it is held, as Capture would find it again in an
// append-only segment: a segment pruned meanwhile still answers from it, and so does one
// deleted and written again at the same path (the same session and opening second) while
// the window is held; an export of that session then reads a walk already gone too. Not safe
// for concurrent use.
type Captures struct {
	a    *Archive
	id   string
	segs map[string]*segCaptures // by path
	cur  *segCaptures            // the one whose blocks are held
}

// segCaptures is the planned events of one segment and what the passes over it found.
type segCaptures struct {
	path    string
	seqs    []uint64 // planned, ascending
	read    bool     // a window is held: seqs[lo:hi], the ones its first pass reached
	lo, hi  int
	err     error // the error the window's first pass ended with, if one did
	peak    int   // the most bytes of blocks a pass held, for a test
	recPeak int   // the most bytes of capture records a window held, for a test
	targets map[uint64]*capTarget
	rest    []*capTarget   // to read blocks for, in no chunk yet, in file order
	chunks  [][]*capTarget // found so far
	loaded  int            // the chunk whose blocks are held; -1 for none
	blocks  map[string][]blockOcc
}

// capTarget is one planned event whose capture record the first pass found.
type capTarget struct {
	seq   uint64
	stop  int // the place, among the events the last pass read, of the one it was reached at
	rec   *captureRec
	want  map[string]struct{}
	chunk int // -1 until a pass reads its blocks

	done bool // answered without blocks: res and err are the answer
	res  *model.RequestCapture
	err  error

	answered bool // handed out once, and let go (answer)

	passErr error // the last block pass to look for it ended first: its error, or errPassEnded
}

// blockOcc is a block as written at one place: after pos of the segment's events.
type blockOcc struct {
	pos int
	v   string
}

// Captures plans the reads of the captures of id's events numbered seqs.
func (a *Archive) Captures(id string, seqs []uint64) *Captures {
	c := &Captures{a: a, id: id, segs: map[string]*segCaptures{}}
	for _, seq := range seqs {
		path, ok := a.segmentOf(id, seq)
		if !ok {
			continue
		}
		s := c.segs[path]
		if s == nil {
			s = &segCaptures{path: path, loaded: -1}
			c.segs[path] = s
		}
		s.seqs = append(s.seqs, seq)
	}
	for _, s := range c.segs {
		slices.Sort(s.seqs)
		s.seqs = slices.Compact(s.seqs)
	}
	return c
}

// Capture is Archive.Capture of the event numbered seq.
func (c *Captures) Capture(seq uint64) (*model.RequestCapture, bool, error) {
	path, ok := c.a.segmentOf(c.id, seq)
	if !ok {
		return nil, false, nil
	}
	s := c.segs[path]
	if s == nil {
		return captureResult(readCapture(path, seq))
	}
	if _, planned := slices.BinarySearch(s.seqs, seq); !planned {
		return captureResult(readCapture(path, seq))
	}
	return captureResult(c.read(s, seq))
}

// read is readCapture of seq, a planned event of s.
func (c *Captures) read(s *segCaptures, seq uint64) (*model.RequestCapture, error) {
	if c.cur != s {
		if c.cur != nil {
			c.cur.drop()
		}
		c.cur = s
	}
	j, _ := slices.BinarySearch(s.seqs, seq)
	if !s.read || j < s.lo || j >= s.hi {
		s.drop()
		s.firstPass(j)
		if j >= s.hi {
			// The pass just made ended before an event at or past seq, at the segment's end or an
			// error: what readCapture's first pass, which this one was for seq, answers.
			return nil, s.err
		}
	}
	t := s.targets[seq]
	if t == nil {
		return nil, nil // the segment does not hold it, or it carries no capture
	}
	if t.answered {
		// Its record was let go once answered: an export asks for each event once.
		return readCapture(s.path, seq)
	}
	defer t.answer()
	if t.done {
		return t.res, t.err
	}
	if t.chunk < 0 && t.passErr == nil {
		s.discover(t)
	}
	if t.chunk < 0 {
		// A block pass ended before reaching it: read it alone, as Capture would, each time.
		return readCapture(s.path, seq)
	}
	if s.loaded != t.chunk {
		s.reload(t.chunk)
	}
	if t.passErr != nil {
		// The block pass failed before reaching it: read it alone, as Capture would, each time.
		return readCapture(s.path, seq)
	}
	return t.rec.rebuild(s.blocksFor(t))
}

// answer lets go of what t holds once its capture has been handed out: its record and the names
// of its blocks, a few strings for each block of a request, which over a segment's thousands of
// calls add up past the blocks themselves (from the review of #2491).
func (t *capTarget) answer() {
	t.answered = true
	t.rec, t.want, t.res, t.err = nil, nil, nil, nil
}

// firstPass makes the window of s that starts at seqs[i]: it finds the capture record of each
// planned event from there on, as readCapture's first pass does for one (at the first event, in
// file order, numbered at or past it), until the records it holds pass captureBudget bytes. A
// record is decoded as it is met, so the pass holds no raw record past its event. An error ends
// the pass as the end of the segment does: readCapture's first pass for a seq reached before it
// never met it, and one not reached is answered with it.
func (s *segCaptures) firstPass(i int) {
	s.read, s.lo = true, i
	s.targets = map[uint64]*capTarget{}
	next, held := i, 0
	_, s.err = recordReader(s.path, nil, nil, nil, func(e *model.SessionEvent, f json.RawMessage) bool {
		for next < len(s.seqs) && s.seqs[next] <= e.Seq {
			if s.seqs[next] == e.Seq && f != nil {
				s.plan(e.Seq, f)
				held += len(f)
				s.recPeak = max(s.recPeak, held)
			}
			next++
		}
		return next < len(s.seqs) && held <= captureBudget
	})
	s.hi = next
	// s.rest is in seq order, the order a pass reaches the events in.
}

// plan decodes the capture record raw of the planned event numbered seq.
func (s *segCaptures) plan(seq uint64, raw json.RawMessage) {
	t := &capTarget{seq: seq, chunk: -1}
	s.targets[seq] = t
	rec, want, err := captureRecOf(raw)
	switch {
	case err != nil:
		t.done, t.err = true, err
	case len(want) == 0:
		t.done = true
		t.res, t.err = rec.rebuild(map[string]string{})
	default:
		t.rec, t.want = rec, want
		s.rest = append(s.rest, t)
	}
}

// discover reads the blocks of a new chunk of s that starts at t: the events left from t on, until
// the blocks read pass captureBudget. t is in it unless the pass ended before t, as a pass that
// stops has reached its first cand, so an event costs one pass at most, where Capture reads its
// segment twice for each. A t the pass ended before is read alone (read).
func (s *segCaptures) discover(t *capTarget) {
	i := slices.Index(s.rest, t)
	members := slices.Clone(s.pass(s.rest[i:], true))
	k := len(s.chunks)
	for _, m := range members {
		m.chunk = k
	}
	s.chunks = append(s.chunks, members)
	// The pass's members, and the ones it ended before, which are read alone from now on.
	s.rest = slices.DeleteFunc(s.rest, func(t *capTarget) bool { return t.chunk >= 0 || t.passErr != nil })
	s.loaded = k
}

// reload reads the blocks of chunk k of s again.
func (s *segCaptures) reload(k int) {
	s.pass(s.chunks[k], false)
	s.loaded = k
}

// drop lets go of the window s holds: its records and its blocks, so a Captures holds one window
// of one segment at a time (from the review of #2491: every segment's records stayed until the
// Captures was dropped). An event of s asked for after that starts a new window.
func (s *segCaptures) drop() {
	s.read, s.lo, s.hi, s.err = false, 0, 0, nil
	s.targets, s.rest, s.chunks = nil, nil, nil
	s.blocks, s.loaded = nil, -1
}

// pass reads the blocks cands (in seq order) name, as readCapture's second pass does for one, and
// returns the cands it reached. When it ended at the segment's end or a failed read, it sets the
// passErr of each cand it did not reach (only the first, when only its blocks were kept). A cand
// is reached, as readCapture's second pass stops, at the first event
// numbered at or past its seq: by seq and not by place, since this pass decodes the lines that
// look like blocks and the first pass skipped them, so the two can see different events.
//
// With cut it stops once it holds captureBudget bytes and has reached a cand, returning those it
// reached, and keeps no block past that. Past the budget before reaching any, it keeps only the
// first cand's blocks from then on, and returns only that cand: it holds the budget, one block
// and one capture's blocks at most. Of a block written more than once, it keeps the copies a
// reached cand may use and the newest, not each. s then holds the blocks of what it returned.
func (s *segCaptures) pass(cands []*capTarget, cut bool) []*capTarget {
	want := map[string]struct{}{}
	for _, t := range cands {
		for h := range t.want {
			want[h] = struct{}{}
		}
	}
	s.blocks = map[string][]blockOcc{}
	held, ord, next, stopped := 0, 0, 0, false
	lastReached := -1 // the place of the last event a cand was reached at
	only := false     // past the budget before any cand: only the first cand's blocks are kept
	full := false     // past the budget after a cand: no more blocks are kept, and no more cands reached
	_, err := recordReader(s.path, nil, nil, func(rec *record) {
		if _, ok := want[rec.H]; !ok || full {
			return
		}
		if _, ok := cands[0].want[rec.H]; only && !ok {
			return
		}
		v := rec.V
		if rec.X != nil {
			v = string(rec.X)
		}
		occ := s.blocks[rec.H]
		if n := len(occ); n > 0 && occ[n-1].pos > lastReached {
			// No cand was reached since that copy was written, so none will use it: this one
			// replaces it.
			held -= len(occ[n-1].v)
			occ = occ[:n-1]
		}
		s.blocks[rec.H] = append(occ, blockOcc{pos: ord, v: v})
		held += len(v)
		if cut && next == 0 && !only && held > captureBudget {
			only, held = true, 0
			for h, occ := range s.blocks {
				if _, ok := cands[0].want[h]; !ok {
					delete(s.blocks, h)
					continue
				}
				for _, o := range occ {
					held += len(o.v)
				}
			}
		}
		// Past the budget with cands reached, whose blocks all came before them: the blocks from
		// here are later cands', which a later pass reads.
		full = cut && next > 0 && held > captureBudget
		s.peak = max(s.peak, held)
	}, func(e *model.SessionEvent, _ json.RawMessage) bool {
		if full {
			stopped = true
			return false
		}
		o := ord
		ord++
		for next < len(cands) && cands[next].seq <= e.Seq && !(only && next > 0) {
			cands[next].stop, cands[next].passErr = o, nil
			next, lastReached = next+1, o
		}
		if next == len(cands) || (cut && next > 0 && (only || held > captureBudget)) {
			stopped = true
			return false
		}
		return true
	})
	if !stopped {
		// The segment ended first, or its read failed. readRecordsWith reports most read errors as
		// a torn tail, with no error, and a read that failed once may not fail again. So a cand
		// not reached is in no chunk, and is read alone with Capture's path, each time it is asked
		// for (from the review of #2491). When only the first cand's blocks were kept, the others
		// were not looked for, and a later pass reads them.
		last := len(cands)
		if only {
			last = max(next, 1)
		}
		for _, t := range cands[next:last] {
			t.passErr = err
			if t.passErr == nil {
				t.passErr = errPassEnded
			}
		}
	}
	members := cands[:next]
	keep := map[string]struct{}{}
	for _, t := range members {
		for h := range t.want {
			keep[h] = struct{}{}
		}
	}
	for h := range s.blocks {
		if _, ok := keep[h]; !ok {
			delete(s.blocks, h)
		}
	}
	return members
}

// blocksFor is the blocks t's capture is rebuilt from: each as last written before t's event.
func (s *segCaptures) blocksFor(t *capTarget) map[string]string {
	m := make(map[string]string, len(t.want))
	for h := range t.want {
		occ := s.blocks[h]
		for i := len(occ) - 1; i >= 0; i-- {
			if occ[i].pos <= t.stop {
				m[h] = occ[i].v
				break
			}
		}
	}
	return m
}
