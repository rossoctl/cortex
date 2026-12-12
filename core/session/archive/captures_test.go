package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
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

// orders are the orders a test asks for seqs in: as written, newest first, and shuffled.
func orders(seqs []uint64) map[string][]uint64 {
	rev := slices.Clone(seqs)
	slices.Reverse(rev)
	mixed := slices.Clone(seqs)
	rand.New(rand.NewSource(7)).Shuffle(len(mixed), func(i, j int) { mixed[i], mixed[j] = mixed[j], mixed[i] })
	return map[string][]uint64{"in order": seqs, "newest first": rev, "shuffled": mixed}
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
// start. With a budget
// that cuts chunks, it reads more, but never more than Capture, in any order.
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
	defer func(n int) { captureBudget = n }(captureBudget)
	captureBudget = 1
	for name, order := range orders(seqs) {
		*reads = 0
		c := a.Captures("s", seqs)
		for _, seq := range order {
			c.Capture(seq)
		}
		if *reads > old {
			t.Errorf("%s with chunks of one: %d reads, more than Capture's %d", name, *reads, old)
		}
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
