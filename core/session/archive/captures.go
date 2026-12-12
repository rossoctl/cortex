package archive

import (
	"encoding/json"
	"slices"

	"github.com/rossoctl/cortex/core/model"
)

// captureBudget is how many bytes of blocks a Captures holds at once, past the blocks of the one
// capture that needs more. A var so a test can make it small.
var captureBudget = 64 << 20

// recordReader reads a segment's records (readRecordsWith). A var so a test can count the reads.
var recordReader = readRecordsWith

// Captures reads the captures of a set of one session's events, each segment ONCE for all of
// them, where Capture reads it twice for each: an export reads every model call's request and
// response, so a session of n calls in one segment cost 4n reads of that segment, each from its
// start.
//
// THE SAME TWO PASSES AS readCapture, over a segment instead of an event. The first finds the
// capture records of every planned event in the segment; the second keeps the blocks they name,
// and stops when it holds captureBudget bytes of them: the events whose blocks it has read are
// one chunk, and a later chunk is read by a later pass. An export asks for the events in about
// the order they were written, so it reads each chunk once; one that asks in another order reads
// a chunk again, never more often than Capture would.
//
// THE SAME ANSWER AS Capture, for each event: the record of the first event at or past the seq,
// and each block as it was last written before that event. A capture is rebuilt when it is
// asked for, not kept, so a chunk holds blocks, which an export's calls share, and not bodies,
// which repeat them.
//
// A seq not planned, or one whose segment changed since (a lookup whose answer moved when the
// open segment closed), is read by Capture's path, alone. Not safe for concurrent use.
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
	read    bool     // the first pass ran
	targets map[uint64]*capTarget
	rest    []*capTarget   // to read blocks for, in no chunk yet, in file order
	chunks  [][]*capTarget // found so far
	loaded  int            // the chunk whose blocks are held; -1 for none
	blocks  map[string][]blockOcc
}

// capTarget is one planned event whose capture record the first pass found.
type capTarget struct {
	stop  int // the ordinal of the event it was found at, among the segment's events
	rec   *captureRec
	want  map[string]struct{}
	chunk int // -1 until a pass reads its blocks

	done bool // answered without blocks: res and err are the answer
	res  *model.RequestCapture
	err  error

	passErr error // the error of the pass that last read its blocks, when that pass ended first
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
	if !s.read {
		s.firstPass()
	}
	t := s.targets[seq]
	if t == nil {
		return nil, nil // the segment does not hold it, or it carries no capture
	}
	if t.done {
		return t.res, t.err
	}
	if c.cur != s {
		if c.cur != nil {
			c.cur.drop()
		}
		c.cur = s
	}
	for t.chunk < 0 {
		s.discover()
	}
	if s.loaded != t.chunk {
		s.reload(t.chunk)
	}
	if t.passErr != nil {
		return nil, t.passErr
	}
	return t.rec.rebuild(s.blocksFor(t))
}

// firstPass finds the capture record of each planned event of s, as readCapture's first pass
// does for one: at the first event, in file order, numbered at or past it.
func (s *segCaptures) firstPass() {
	s.read = true
	s.targets = map[uint64]*capTarget{}
	raws := map[uint64]json.RawMessage{}
	stops := map[uint64]int{}
	next, ord := 0, 0
	_, err := recordReader(s.path, nil, nil, nil, func(e *model.SessionEvent, f json.RawMessage) bool {
		o := ord
		ord++
		for next < len(s.seqs) && s.seqs[next] <= e.Seq {
			if s.seqs[next] == e.Seq && f != nil {
				raws[e.Seq], stops[e.Seq] = f, o
			}
			next++
		}
		return next < len(s.seqs)
	})
	if err != nil {
		// readCapture's first pass for an event found before the error never met it.
		for _, seq := range s.seqs[next:] {
			s.targets[seq] = &capTarget{chunk: -1, done: true, err: err}
		}
	}
	for _, seq := range s.seqs[:next] {
		raw, ok := raws[seq]
		if !ok {
			continue
		}
		t := &capTarget{stop: stops[seq], chunk: -1}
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
	slices.SortStableFunc(s.rest, func(x, y *capTarget) int { return x.stop - y.stop })
}

// discover reads the blocks of the next chunk of s: the events left, from the first, until the
// blocks read pass captureBudget.
func (s *segCaptures) discover() {
	members := s.pass(s.rest, true)
	k := len(s.chunks)
	for _, t := range members {
		t.chunk = k
	}
	s.chunks = append(s.chunks, members)
	s.rest = s.rest[len(members):]
	s.loaded = k
}

// reload reads the blocks of chunk k of s again.
func (s *segCaptures) reload(k int) {
	s.pass(s.chunks[k], false)
	s.loaded = k
}

// drop lets the blocks s holds go.
func (s *segCaptures) drop() {
	s.blocks, s.loaded = nil, -1
}

// pass reads the blocks cands name, as readCapture's second pass does for one, and returns the
// cands whose blocks it read: each one whose event it reached, and when it ended before the
// last one, every one left. With cut it stops once it holds captureBudget bytes and has reached
// at least one event, returning those it reached. s then holds the blocks of what it returned.
func (s *segCaptures) pass(cands []*capTarget, cut bool) []*capTarget {
	want := map[string]struct{}{}
	for _, t := range cands {
		for h := range t.want {
			want[h] = struct{}{}
		}
	}
	s.blocks = map[string][]blockOcc{}
	held, ord, next, stopped := 0, 0, 0, false
	_, err := recordReader(s.path, nil, nil, func(rec *record) {
		if _, ok := want[rec.H]; !ok {
			return
		}
		v := rec.V
		if rec.X != nil {
			v = string(rec.X)
		}
		s.blocks[rec.H] = append(s.blocks[rec.H], blockOcc{pos: ord, v: v})
		held += len(v)
	}, func(e *model.SessionEvent, _ json.RawMessage) bool {
		o := ord
		ord++
		for next < len(cands) && cands[next].stop == o {
			cands[next].passErr = nil
			next++
		}
		if next == len(cands) || (cut && next > 0 && held > captureBudget) {
			stopped = true
			return false
		}
		return true
	})
	if !stopped {
		// The segment ended first, or its read failed: what is left is rebuilt from what was read,
		// as readCapture's pass that ended there would.
		for _, t := range cands[next:] {
			t.passErr = err
		}
		next = len(cands)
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
