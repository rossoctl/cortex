package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// sseOf is a streamed response whose text is from body, so responses differ call to call.
func sseOf(i int, body []byte) []byte {
	return fmt.Appendf(nil, "event: message_start\ndata: {\"n\":%d}\n\n%s\nevent: message_stop\n\n",
		i, strings.Repeat(fmt.Sprintf("data: {\"len\":%d}\n\n", len(body)), 20))
}

// capturedSession archives a session "s" over three processes, so three segments, with what an
// export reads: requests of a growing conversation, whose blocks the segment shares between
// them, some forwarded rewritten, each followed by its streamed response; a translated request
// with its upstream reply; the edge bodies; an event with no capture; and, in the newest
// segment, numbering that goes back, as a refused rename leaves it, each repeat with a body of
// its own. closed closes the newest segment too. It returns the archive and every seq written.
func capturedSession(t *testing.T, closed bool) (*Archive, []uint64) {
	t.Helper()
	root := t.TempDir()
	clk := newClock()
	var a *Archive
	var seqs []uint64
	seq := uint64(0)
	put := func(c *pipeline.RequestCapture, phase model.SessionPhase) {
		seq++
		seqs = append(seqs, seq)
		a.write("s", &pipeline.SessionEvent{Seq: seq, SessionID: "s", At: clk.now(), Phase: phase}, c)
	}
	call := func(i int, body []byte) {
		put(captureOf(i, body), pipeline.SessionRequest)
		put(&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200,
			Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: sseOf(i, body)}}, pipeline.SessionResponse)
	}
	for p := 0; p < 3; p++ {
		if a != nil {
			a.Close()
			clk.advance(1)
		}
		a = openTest(t, root, clk)
		a.inWriter(func() {
			switch p {
			case 0:
				for i, b := range synthBodies(21, 6, 8<<10) {
					call(i, b)
				}
				put(nil, pipeline.SessionResponse)
			case 1:
				long := strings.Repeat("y", 600)
				put(&pipeline.RequestCapture{Original: []byte(`{"model":"m","system":"` + long + `"}`),
					Translated: []byte(`{"model":"m","messages":[{"role":"system","content":"` + long + `"}]}`)}, pipeline.SessionRequest)
				put(&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte("event: message_stop\n\n"),
					Upstream: []byte("data: \xff[DONE]\n\n"), UpstreamTruncated: true}}, pipeline.SessionResponse)
				for i, b := range edgeBodies() {
					call(i, b)
				}
			case 2:
				bodies := synthBodies(22, 8, 8<<10)
				for i, b := range bodies[:5] {
					call(i, b)
				}
				back := seq - 4
				seq = back
				for i, b := range bodies[5:] {
					call(10+i, b)
				}
			}
			a.tick()
		})
	}
	if closed {
		a.Close()
		clk.advance(1)
		a = openTest(t, root, clk)
	}
	t.Cleanup(func() { a.Close() })
	slices.Sort(seqs)
	seqs = slices.Compact(seqs)
	return a, append(seqs, seq+5) // and a seq the archive does not hold
}

// sameCapture fails t unless got is want: the same capture, ok and error.
func sameCapture(t *testing.T, what string, got, want *model.RequestCapture, gotOK, wantOK bool, gotErr, wantErr error) {
	t.Helper()
	if gotOK != wantOK || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got ok %v err %v (%v), want ok %v err %v (%v)", what, gotOK, gotErr, got != nil, wantOK, wantErr, want != nil)
	}
}

// orders are the orders a test asks for seqs in: as written, newest first, shuffled, all of them
// twice, each twice in a row, and from both ends inward, which goes back and forth between the
// oldest segment and the newest on every ask.
func orders(seqs []uint64) map[string][]uint64 {
	rev := slices.Clone(seqs)
	slices.Reverse(rev)
	mixed := slices.Clone(seqs)
	rand.New(rand.NewSource(7)).Shuffle(len(mixed), func(i, j int) { mixed[i], mixed[j] = mixed[j], mixed[i] })
	var doubled, inward []uint64
	for _, s := range seqs {
		doubled = append(doubled, s, s)
	}
	for i, j := 0, len(seqs)-1; i <= j; i, j = i+1, j-1 {
		inward = append(inward, seqs[i])
		if i != j {
			inward = append(inward, seqs[j])
		}
	}
	return map[string][]uint64{"in order": seqs, "newest first": rev, "shuffled": mixed,
		"all twice": slices.Concat(seqs, seqs), "each twice": doubled, "back and forth": inward}
}

// THE POINT: Captures answers each event as Capture does, byte for byte, whatever the order it is
// asked in and however small its budget makes its chunks: with the open segment and closed, and
// where numbering goes back inside a segment.
func TestCaptures_AnswersAsCaptureDoes(t *testing.T) {
	for _, closed := range []bool{false, true} {
		a, seqs := capturedSession(t, closed)
		for _, budget := range []int{captureBudget, 32 << 10, 1} {
			for name, order := range orders(seqs) {
				func() {
					defer func(n int) { captureBudget = n }(captureBudget)
					captureBudget = budget
					c := a.Captures("s", seqs)
					for _, seq := range order {
						got, gotOK, gotErr := c.Capture(seq)
						want, wantOK, wantErr := a.Capture("s", seq)
						sameCapture(t, fmt.Sprintf("closed %v, budget %d, %s, seq %d", closed, budget, name, seq),
							got, want, gotOK, wantOK, gotErr, wantErr)
					}
				}()
			}
		}
		// A seq not planned is read as Capture reads it, alone.
		c := a.Captures("s", seqs[:1])
		for _, seq := range seqs {
			got, gotOK, gotErr := c.Capture(seq)
			want, wantOK, wantErr := a.Capture("s", seq)
			sameCapture(t, fmt.Sprintf("closed %v, unplanned seq %d", closed, seq), got, want, gotOK, wantOK, gotErr, wantErr)
		}
	}
	a, seqs := capturedSession(t, true)
	held := 0
	for _, seq := range seqs {
		if _, ok, _ := a.Capture("s", seq); ok {
			held++
		}
	}
	if held < len(seqs)-4 {
		t.Fatalf("the fixture holds %d captures of %d seqs: it no longer tests much", held, len(seqs))
	}
}

// The segments a test crafts line by line, beside those the writer writes: what Capture does with
// them is what Captures must do too.
func TestCaptures_AnswersAsCaptureDoesOnCraftedSegments(t *testing.T) {
	v1 := strings.Repeat("a block long enough to be cut out of the body ", 2)
	v2 := strings.Repeat("another block, written under the same hash later ", 2)
	h := hashOf(v1)
	event := func(seq int, body string) string {
		f := fmt.Sprintf(`{"o":{"s":%q,"p":["{\"x\":",%q,"}"]}}`, sha(body), h)
		return fmt.Sprintf(`{"k":"e","e":{"seq":%d,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"},"f":%s}`, seq, f)
	}
	block := func(v string) string { return fmt.Sprintf(`{"k":"b","h":%q,"v":%q}`, h, `"`+v+`"`) }
	body1, body2 := `{"x":"`+v1+`"}`, `{"x":"`+v2+`"}`
	for _, c := range []struct {
		name  string
		lines []string
	}{
		{"a block after its event", []string{event(1, body1), block(v1)}},
		{"one hash written twice, each before its own event", []string{block(v1), event(1, body1), block(v2), event(2, body2)}},
		{"a damaged block line, which only the block pass reads", []string{block(v1), event(1, body1), `{"k":"b",damaged}`, block(v1), event(2, body1)}},
		{"torn after a block", []string{block(v1), event(1, body1), block(v1)}},
		{"numbering that goes back", []string{block(v1), event(3, body1), block(v2), event(1, body2), event(2, body2)}},
		{"a capture record with no body", []string{`{"k":"e","e":{"seq":1,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"},"f":{}}`}},
		// From the hostile review: a line that begins as a block and decodes as an event (JSON's
		// last key wins) is skipped by the first pass and read by the block pass, so the two see
		// different events. Placed after it, seq 2's blocks were missed when the block pass
		// counted events by place.
		{"an event that looks like a block", []string{`{"k":"b","k":"e","e":{"seq":1,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"}}`,
			block(v1), event(2, body1), block(v2), event(3, body2)}},
	} {
		path := zstdFile(t, 1<<20, c.lines...)
		seqs := []uint64{1, 2, 3, 4}
		for _, budget := range []int{captureBudget, 1} {
			for name, order := range orders(seqs) {
				func() {
					defer func(n int) { captureBudget = n }(captureBudget)
					captureBudget = budget
					cs := &Captures{segs: map[string]*segCaptures{path: {path: path, seqs: seqs, loaded: -1}}}
					for _, seq := range order {
						got, gotErr := cs.read(cs.segs[path], seq)
						want, wantErr := readCapture(path, seq)
						sameCapture(t, fmt.Sprintf("%s, budget %d, %s, seq %d", c.name, budget, name, seq),
							got, want, true, true, gotErr, wantErr)
					}
				}()
			}
		}
	}
}

// sha is the hex SHA-256 of s, as a capture record names a body by.
func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// countReads makes recordReader count its reads until the test ends.
func countReads(t *testing.T) *int {
	t.Helper()
	n := new(int)
	inner := recordReader
	t.Cleanup(func() { recordReader = inner })
	recordReader = func(path string, want map[string]struct{}, blocks map[string]string, onBlock func(*record),
		fn func(*model.SessionEvent, json.RawMessage) bool) (bool, error) {
		*n++
		return inner(path, want, blocks, onBlock, fn)
	}
	return n
}

// Captures reads each segment twice for all its events, where Capture reads it twice for each
// event with a capture: a session of n calls in one segment cost 4n reads of it, each from its
// start. With a budget that cuts windows and chunks it reads more, but never more than Capture
// for the same asks, in any order: re-asks, back and forth between segments, and a seq the open
// segment does not hold yet. From the review of #2491: a seq not reached, then another
// segment, then back, read once more than Capture.
func TestCaptures_ReadsEachSegmentOnceForAllItsEvents(t *testing.T) {
	a, seqs := capturedSession(t, true)
	reads := countReads(t)
	for _, seq := range seqs {
		a.Capture("s", seq)
	}
	old := *reads
	*reads = 0
	c := a.Captures("s", seqs)
	for _, seq := range seqs {
		c.Capture(seq)
	}
	if *reads != 6 {
		t.Errorf("Captures read %d segments for %d seqs, want 6: each of the 3 segments, once per pass", *reads, len(seqs))
	}
	if old < len(seqs) {
		t.Fatalf("Capture read %d segments for %d seqs: the test needs it to read them again and again", old, len(seqs))
	}
	for _, closed := range []bool{true, false} {
		a, seqs := capturedSession(t, closed)
		absent := seqs[len(seqs)-1]
		asks := orders(seqs)
		asks["absent, another segment, back"] = []uint64{absent, seqs[0], seqs[len(seqs)-2]}
		for _, budget := range []int{captureBudget, 4 << 10, 1} {
			for name, order := range asks {
				func() {
					defer func(n int) { captureBudget = n }(captureBudget)
					captureBudget = budget
					*reads = 0
					for _, seq := range order {
						a.Capture("s", seq)
					}
					want := *reads
					*reads = 0
					c := a.Captures("s", seqs)
					for _, seq := range order {
						c.Capture(seq)
					}
					if *reads > want {
						t.Errorf("closed %v, budget %d, %s: %d reads, more than Capture's %d", closed, budget, name, *reads, want)
					}
				}()
			}
		}
	}
}

// Over a long segment, a window holds at most captureBudget bytes of capture records and one
// record more, and a pass at most the budget, one block and one capture's blocks, while every
// answer stays Capture's. From the review of #2491: a segment's records were all held at once,
// a few strings for each block of each request, so they grew with calls times context, past
// the budget.
func TestCaptures_HoldsTheBudgetOverALongSegment(t *testing.T) {
	block := func(i int) string {
		return fmt.Sprintf("message %d of a long conversation %s", i, strings.Repeat("w", 40))
	}
	var lines []string
	var seqs []uint64
	largestRec, largestCapture, records := 0, 0, 0
	for call := range 120 {
		// Call n's request holds every message so far: its record names call+1 blocks, as an
		// agent's context grows, and only the newest block is new.
		lines = append(lines, fmt.Sprintf(`{"k":"b","h":%q,"v":%q}`, hashOf(block(call)), `"`+block(call)+`"`))
		p := []string{"["}
		body := "["
		size := 0
		for i := 0; i <= call; i++ {
			if i > 0 {
				p = append(p, ",")
				body += ","
			}
			p = append(p, hashOf(block(i)))
			body += `"` + block(i) + `"`
			size += len(block(i)) + 2
		}
		p = append(p, "]")
		body += "]"
		pj, _ := json.Marshal(p)
		f := fmt.Sprintf(`{"o":{"s":%q,"p":%s}}`, sha(body), pj)
		lines = append(lines, fmt.Sprintf(`{"k":"e","e":{"seq":%d,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"},"f":%s}`, call+1, f))
		seqs = append(seqs, uint64(call+1))
		largestRec, largestCapture = max(largestRec, len(f)), max(largestCapture, size)
		records += len(f)
	}
	path := zstdFile(t, 1<<20, lines...)
	all := orders(seqs)
	for _, budget := range []int{4 << 10, 32 << 10} {
		for _, name := range []string{"in order", "shuffled", "back and forth"} {
			order := all[name]
			func() {
				defer func(n int) { captureBudget = n }(captureBudget)
				captureBudget = budget
				cs := &Captures{segs: map[string]*segCaptures{path: {path: path, seqs: seqs, loaded: -1}}}
				s := cs.segs[path]
				for _, seq := range order {
					got, gotErr := cs.read(s, seq)
					want, wantErr := readCapture(path, seq)
					sameCapture(t, fmt.Sprintf("budget %d, %s, seq %d", budget, name, seq), got, want, true, true, gotErr, wantErr)
				}
				if s.recPeak > budget+largestRec {
					t.Errorf("budget %d, %s: a window held %d bytes of records, past the budget and one record (%d)",
						budget, name, s.recPeak, budget+largestRec)
				}
				if s.peak > budget+2*largestCapture {
					t.Errorf("budget %d, %s: a pass held %d bytes of blocks, past the budget, a block and a capture (%d)",
						budget, name, s.peak, budget+2*largestCapture)
				}
			}()
		}
	}
	if records < 4*(32<<10) {
		t.Fatalf("the records are %d bytes: too few to need several windows at both budgets", records)
	}
}

// appendFrame appends lines to the segment at path as a further zstd frame, as an open segment
// grows after a flush.
func appendFrame(t *testing.T, path string, lines ...string) {
	t.Helper()
	more := zstdFile(t, 1<<20, lines...)
	b, err := os.ReadFile(more)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
}

// A pass holds at most the budget and one capture's blocks, whatever the segment repeats: a block
// written again before any event uses it replaces its copy, and past the budget before the first
// event only that event's blocks are kept. From the hostile review: a small file of one block
// repeated (zstd makes repeats nearly free on disk) held every copy, and a pass held every
// block before its first event, so a crafted file chose how much a read allocated.
func TestCaptures_HoldsTheBudgetAndOneCapture(t *testing.T) {
	v1 := strings.Repeat("a block long enough to be cut out of the body ", 2)
	h1 := hashOf(v1)
	other := func(i int) string { return fmt.Sprintf("block %d of a later request %s", i, strings.Repeat("z", 40)) }
	rec := func(seq int, body string, hs ...string) string {
		p := []string{`{"x":`}
		for i, h := range hs {
			if i > 0 {
				p = append(p, `,"y":`)
			}
			p = append(p, h)
		}
		p = append(p, "}")
		pj, _ := json.Marshal(p)
		return fmt.Sprintf(`{"k":"e","e":{"seq":%d,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"},"f":{"o":{"s":%q,"p":%s}}}`,
			seq, sha(body), pj)
	}
	blockOf := func(h, v string) string { return fmt.Sprintf(`{"k":"b","h":%q,"v":%q}`, h, `"`+v+`"`) }
	// The blocks of 50 later requests, one each, together far more than any one capture's:
	// before the first request's event, or after it (from the second review: once a request was
	// reached, the blocks between two events were all held).
	var repeated, others, laterEvents []string
	for range 1000 {
		repeated = append(repeated, blockOf(h1, v1))
	}
	seqs := []uint64{1}
	for i := range 50 {
		others = append(others, blockOf(hashOf(other(i)), other(i)))
		laterEvents = append(laterEvents, rec(2+i, `{"x":"`+other(i)+`"}`, hashOf(other(i))))
		seqs = append(seqs, uint64(2+i))
	}
	first := rec(1, `{"x":"`+v1+`"}`, h1)
	largest := max(len(v1), len(other(49))) + 2
	for _, c := range []struct {
		name  string
		lines [][]string
	}{
		{"before the first event", [][]string{repeated, others, {first}, laterEvents}},
		{"after the first event", [][]string{repeated, {first}, others, laterEvents}},
	} {
		path := zstdFile(t, 1<<20, slices.Concat(c.lines...)...)
		for _, budget := range []int{1, largest, 4 * largest} {
			func() {
				defer func(n int) { captureBudget = n }(captureBudget)
				captureBudget = budget
				cs := &Captures{segs: map[string]*segCaptures{path: {path: path, seqs: seqs, loaded: -1}}}
				s := cs.segs[path]
				for _, seq := range seqs {
					got, gotErr := cs.read(s, seq)
					want, wantErr := readCapture(path, seq)
					sameCapture(t, fmt.Sprintf("%s, budget %d, seq %d", c.name, budget, seq), got, want, true, true, gotErr, wantErr)
					if got == nil {
						t.Fatalf("%s, seq %d: no capture; the fixture no longer tests much", c.name, seq)
					}
				}
				// The budget, the block that passed it, and one capture's blocks.
				if s.peak > budget+2*largest {
					t.Errorf("%s: a pass held %d bytes of blocks with budget %d; a block and a capture's blocks are %d each at most",
						c.name, s.peak, budget, largest)
				}
			}()
		}
	}
}

// A block pass that fails is not kept as the answer: each seq it did not reach is read alone, as
// Capture reads it, each time, so a failure that does not recur is not served again. From the
// second review: one failed open answered every seq left in the segment with its error.
func TestCaptures_ReadsAgainAfterABlockPassFails(t *testing.T) {
	v1 := strings.Repeat("a block long enough to be cut out of the body ", 2)
	h := hashOf(v1)
	body := `{"x":"` + v1 + `"}`
	event := func(seq int) string {
		return fmt.Sprintf(`{"k":"e","e":{"seq":%d,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"},"f":{"o":{"s":%q,"p":["{\"x\":",%q,"}"]}}}`,
			seq, sha(body), h)
	}
	path := zstdFile(t, 1<<20, fmt.Sprintf(`{"k":"b","h":%q,"v":%q}`, h, `"`+v1+`"`), event(1), event(2), event(3))
	inner := recordReader
	defer func() { recordReader = inner }()
	calls := 0
	recordReader = func(p string, want map[string]struct{}, blocks map[string]string, onBlock func(*record),
		fn func(*model.SessionEvent, json.RawMessage) bool) (bool, error) {
		if calls++; calls == 2 {
			return false, errors.New("a read that fails once")
		}
		return inner(p, want, blocks, onBlock, fn)
	}
	seqs := []uint64{1, 2, 3}
	cs := &Captures{segs: map[string]*segCaptures{path: {path: path, seqs: seqs, loaded: -1}}}
	for _, seq := range seqs {
		got, gotErr := cs.read(cs.segs[path], seq)
		want, wantErr := readCapture(path, seq)
		sameCapture(t, fmt.Sprintf("seq %d", seq), got, want, true, true, gotErr, wantErr)
	}
	if calls < 2 {
		t.Fatalf("%d reads: the failure was never met", calls)
	}
}

// A block pass that ends early with no error (readRecordsWith reports most read errors as a torn
// tail) puts in no chunk an event it did not reach: that one is read alone, as Capture reads it.
// From the review of #2491: it was rebuilt without the blocks past the cut, and answered with a
// hash mismatch, which an export marks missing; and a reload of its chunk kept blocks unbudgeted.
func TestCaptures_ReadsAloneWhatAShortBlockPassMissed(t *testing.T) {
	ev := func(seq int, v string) (string, string) {
		h := hashOf(v)
		body := `{"x":"` + v + `"}`
		return fmt.Sprintf(`{"k":"b","h":%q,"v":%q}`, h, `"`+v+`"`),
			fmt.Sprintf(`{"k":"e","e":{"seq":%d,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"},"f":{"o":{"s":%q,"p":["{\"x\":",%q,"}"]}}}`,
				seq, sha(body), h)
	}
	b1, e1 := ev(1, strings.Repeat("the first call's block, cut out of its body ", 2))
	b2, e2 := ev(2, strings.Repeat("the second call's block, cut out of its body ", 2))
	path := zstdFile(t, 1<<20, b1, e1, b2, e2)
	inner := recordReader
	defer func() { recordReader = inner }()
	calls, cut := 0, 0
	recordReader = func(p string, want map[string]struct{}, blocks map[string]string, onBlock func(*record),
		fn func(*model.SessionEvent, json.RawMessage) bool) (bool, error) {
		if calls++; calls != 2 || onBlock == nil {
			return inner(p, want, blocks, onBlock, fn)
		}
		// The first block pass: a read that fails after the first event, reported as a torn tail.
		cut++
		seen := false
		inner(p, want, blocks, func(rec *record) {
			if !seen {
				onBlock(rec)
			}
		}, func(e *model.SessionEvent, c json.RawMessage) bool {
			if seen {
				return false
			}
			seen = true
			return fn(e, c)
		})
		return true, nil
	}
	seqs := []uint64{1, 2}
	cs := &Captures{segs: map[string]*segCaptures{path: {path: path, seqs: seqs, loaded: -1}}}
	s := cs.segs[path]
	for _, seq := range seqs {
		got, gotErr := cs.read(s, seq)
		want, wantErr := readCapture(path, seq)
		sameCapture(t, fmt.Sprintf("seq %d", seq), got, want, true, true, gotErr, wantErr)
		if wantErr != nil || want == nil {
			t.Fatalf("seq %d: readCapture gave %v, %v: the fixture is wrong", seq, want != nil, wantErr)
		}
	}
	if cut != 1 {
		t.Fatalf("%d short block passes, want 1", cut)
	}
	for k, chunk := range s.chunks {
		for _, m := range chunk {
			if m.seq == 2 {
				t.Errorf("chunk %d holds seq 2, which its pass did not reach", k)
			}
		}
	}
}

// A seq the first pass did not reach is read as Capture reads it, each time: the open segment may
// hold it by then. From the hostile review: it was answered "none" for the life of the Captures.
func TestCaptures_ReadsASeqWrittenAfterTheFirstPass(t *testing.T) {
	v1 := strings.Repeat("a block long enough to be cut out of the body ", 2)
	h := hashOf(v1)
	body := `{"x":"` + v1 + `"}`
	event := func(seq int) string {
		return fmt.Sprintf(`{"k":"e","e":{"seq":%d,"at":"2026-10-01T00:00:00Z","direction":"outbound","phase":"request"},"f":{"o":{"s":%q,"p":["{\"x\":",%q,"}"]}}}`,
			seq, sha(body), h)
	}
	block := fmt.Sprintf(`{"k":"b","h":%q,"v":%q}`, h, `"`+v1+`"`)
	path := zstdFile(t, 1<<20, block, event(1))
	seqs := []uint64{1, 2}
	cs := &Captures{segs: map[string]*segCaptures{path: {path: path, seqs: seqs, loaded: -1}}}
	s := cs.segs[path]
	if got, err := cs.read(s, 1); got == nil || err != nil {
		t.Fatalf("seq 1: got %v, err %v", got != nil, err)
	}
	if got, err := cs.read(s, 2); got != nil || err != nil {
		t.Fatalf("seq 2 before it is written: got %v, err %v", got != nil, err)
	}
	appendFrame(t, path, block, event(2))
	got, gotErr := cs.read(s, 2)
	want, wantErr := readCapture(path, 2)
	sameCapture(t, "seq 2 once written", got, want, true, true, gotErr, wantErr)
	if want == nil {
		t.Fatal("readCapture finds no seq 2: the fixture no longer tests much")
	}
}

// A Captures lets go of a capture record once it hands the capture out, and of a segment's
// records once it moves to another segment, so what it holds besides blocks is one segment's
// records not yet asked for. Asked again, an event is read alone and answers as Capture does.
// From the review of #2491: every planned record of the session stayed until the Captures went.
func TestCaptures_LetsGoOfWhatItHandedOut(t *testing.T) {
	a, seqs := capturedSession(t, true)
	c := a.Captures("s", seqs)
	for _, seq := range seqs {
		got, gotOK, gotErr := c.Capture(seq)
		want, wantOK, wantErr := a.Capture("s", seq)
		sameCapture(t, fmt.Sprintf("seq %d", seq), got, want, gotOK, wantOK, gotErr, wantErr)
		for path, s := range c.segs {
			if s != c.cur && (s.targets != nil || s.rest != nil || s.chunks != nil) {
				t.Errorf("after seq %d, segment %s, not the one read, still holds its records", seq, path)
			}
			for tseq, tg := range s.targets {
				if tseq <= seq && (tg.rec != nil || tg.want != nil || tg.res != nil) {
					t.Errorf("after seq %d, seq %d still holds its record, handed out already", seq, tseq)
				}
			}
		}
	}
	for _, seq := range seqs {
		got, gotOK, gotErr := c.Capture(seq)
		want, wantOK, wantErr := a.Capture("s", seq)
		sameCapture(t, fmt.Sprintf("seq %d asked again", seq), got, want, gotOK, wantOK, gotErr, wantErr)
	}
}

// A Captures holds the blocks of one segment's chunk at a time: asked for another segment's
// event, it lets the last one's go.
func TestCaptures_HoldsOneSegmentsBlocks(t *testing.T) {
	a, seqs := capturedSession(t, true)
	c := a.Captures("s", seqs)
	for _, seq := range seqs {
		c.Capture(seq)
		held := 0
		for _, s := range c.segs {
			if s.blocks != nil {
				held++
			}
		}
		if held > 1 {
			t.Fatalf("after seq %d, %d segments' blocks are held, want at most 1", seq, held)
		}
	}
}
