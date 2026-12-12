package archive

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// threeSegments archives 12 events for s1, 4 in each of three processes, so s1 has three
// segments: seqs 1-4, 5-8 and 9-12. Event n is stamped n minutes after base, except seq 6, stamped
// at base: an event out of time order, as two concurrent requests can land.
func threeSegments(t *testing.T) (*Archive, time.Time) {
	t.Helper()
	root := t.TempDir()
	clk := newClock()
	base := clk.now()
	var a *Archive
	r := &recorder{seq: map[string]uint64{}}
	for p := 0; p < 3; p++ {
		if a != nil {
			a.Close()
			clk.advance(time.Second)
		}
		a = openTest(t, root, clk)
		r.a = a
		for i := 0; i < 4; i++ {
			at := base.Add(time.Duration(r.seq["s1"]+1) * time.Minute)
			if r.seq["s1"]+1 == 6 {
				at = base
			}
			r.record("s1", pipeline.SessionEvent{At: at, Phase: pipeline.SessionResponse, StatusCode: 200})
		}
		settle(a)
	}
	tick(a)
	t.Cleanup(func() { a.Close() })
	return a, base
}

// viaEarlier is what the content export and the label check held before Newest: a walk with
// Earlier that stops at the first event older than since, or when a limit-plus-first event shows.
func viaEarlier(t *testing.T, a *Archive, since time.Time, limit int) (seqs []uint64, more bool) {
	t.Helper()
	if err := a.Earlier("s1", 0, func(e *model.SessionEvent) bool {
		if !since.IsZero() && e.At.Before(since) {
			return false
		}
		if len(seqs) >= limit {
			more = true
			return false
		}
		seqs = append(seqs, e.Seq)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	for i, j := 0, len(seqs)-1; i < j; i, j = i+1, j-1 {
		seqs[i], seqs[j] = seqs[j], seqs[i]
	}
	return seqs, more
}

// Newest holds exactly what the walk with Earlier held, for every limit and every floor: none,
// each event's own time, and between two events.
func TestNewest_HoldsWhatAWalkWithEarlierHeld(t *testing.T) {
	a, base := threeSegments(t)
	defer func(n int) { earlierPage = n }(earlierPage)
	earlierPage = 3 // so the walk with Earlier pages, within segments and across them
	floors := []time.Time{{}}
	for n := 0; n <= 13; n++ {
		at := base.Add(time.Duration(n) * time.Minute)
		floors = append(floors, at, at.Add(30*time.Second))
	}
	for _, since := range floors {
		for limit := 1; limit <= 13; limit++ {
			want, wantMore := viaEarlier(t, a, since, limit)
			evs, more, err := a.Newest(context.Background(), "s1", since, limit)
			if err != nil {
				t.Fatal(err)
			}
			var got []uint64
			for _, e := range evs {
				if e.SessionID != "s1" {
					t.Fatalf("an event reads as session %q, want s1", e.SessionID)
				}
				got = append(got, e.Seq)
			}
			if !equalSeqs(got, want) || more != wantMore {
				t.Errorf("since %v limit %d: %v more=%v, want %v more=%v",
					since.Sub(base), limit, got, more, want, wantMore)
			}
		}
	}
	if evs, more, err := a.Newest(context.Background(), "nope", time.Time{}, 5); err != nil || more || len(evs) != 0 {
		t.Errorf("an unknown session: %v %v %v, want nothing", evs, more, err)
	}
}

// NewestFirst passes exactly what Earlier passed to an fn that stops at the floor, in the same
// order, for every floor and wherever fn says stop. The content-free export walks this way.
func TestNewestFirst_PassesWhatEarlierPassed(t *testing.T) {
	a, base := threeSegments(t)
	defer func(n int) { earlierPage = n }(earlierPage)
	earlierPage = 3
	floors := []time.Time{{}}
	for n := 0; n <= 13; n++ {
		at := base.Add(time.Duration(n) * time.Minute)
		floors = append(floors, at, at.Add(30*time.Second))
	}
	for _, since := range floors {
		for stopAt := uint64(0); stopAt <= 12; stopAt++ {
			var want, got []uint64
			if err := a.Earlier("s1", 0, func(e *model.SessionEvent) bool {
				if !since.IsZero() && e.At.Before(since) {
					return false
				}
				want = append(want, e.Seq)
				return e.Seq != stopAt
			}); err != nil {
				t.Fatal(err)
			}
			if err := a.NewestFirst(context.Background(), "s1", since, func(e *model.SessionEvent) bool {
				if e.SessionID != "s1" {
					t.Fatalf("an event reads as session %q, want s1", e.SessionID)
				}
				got = append(got, e.Seq)
				return e.Seq != stopAt
			}); err != nil {
				t.Fatal(err)
			}
			if !equalSeqs(got, want) {
				t.Errorf("since %v stop at %d: %v, want %v", since.Sub(base), stopAt, got, want)
			}
		}
	}
}

// The reason NewestFirst exists: a walk of a whole session reads each segment once. A walk with
// Earlier reads a segment again for every page of it, so a 10,000-event segment twenty times;
// here, at 2 a page, that shows on 12 events.
func TestNewest_ReadsEachSegmentOnce(t *testing.T) {
	a, base := threeSegments(t)
	defer func(n int) { earlierPage = n }(earlierPage)
	earlierPage = 2
	reads := 0
	defer func(f func(string, func(*model.SessionEvent) bool) (bool, error)) { segmentReader = f }(segmentReader)
	inner := segmentReader
	segmentReader = func(path string, fn func(*model.SessionEvent) bool) (bool, error) {
		reads++
		return inner(path, fn)
	}

	viaEarlier(t, a, time.Time{}, 100)
	if reads <= 3 {
		t.Fatalf("the walk with Earlier read %d segments; the test needs it to read some again", reads)
	}
	reads = 0
	if _, _, err := a.Newest(context.Background(), "s1", time.Time{}, 100); err != nil {
		t.Fatal(err)
	}
	if reads != 3 {
		t.Errorf("Newest of the whole session read %d segments, want 3, each once", reads)
	}
	reads = 0
	if _, _, err := a.Newest(context.Background(), "s1", base.Add(10*time.Minute), 100); err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Errorf("Newest since seq 10 read %d segments, want 1: the newest reaches back past since", reads)
	}
	reads = 0
	if err := a.NewestFirst(context.Background(), "s1", time.Time{}, func(*model.SessionEvent) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if reads != 3 {
		t.Errorf("NewestFirst of the whole session read %d segments, want 3, each once", reads)
	}
}

// A segment already passed to fn can be collected while the next one is decoded: the slice
// NewestFirst reuses must not keep its events. From the review of this change: reslicing it to
// zero length kept all of them.
func TestNewestFirst_LetsAPassedSegmentGo(t *testing.T) {
	a, _ := threeSegments(t)
	defer func(f func(string, func(*model.SessionEvent) bool) (bool, error)) { segmentReader = f }(segmentReader)
	inner := segmentReader
	var freed atomic.Int64
	read, freedAtNext := 0, int64(-1)
	segmentReader = func(path string, fn func(*model.SessionEvent) bool) (bool, error) {
		read++
		this, first := read, true
		return inner(path, func(ev *model.SessionEvent) bool {
			if this == 1 {
				runtime.SetFinalizer(ev, func(*model.SessionEvent) { freed.Add(1) })
			}
			if this == 2 && first {
				first = false
				for deadline := time.Now().Add(2 * time.Second); freed.Load() < 4 && time.Now().Before(deadline); {
					runtime.GC()
					time.Sleep(10 * time.Millisecond)
				}
				freedAtNext = freed.Load()
			}
			return fn(ev)
		})
	}
	if err := a.NewestFirst(context.Background(), "s1", time.Time{}, func(*model.SessionEvent) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if freedAtNext != 4 {
		t.Errorf("%d of the newest segment's 4 events could be collected while the next was read, want 4", freedAtNext)
	}
}

// An archive whose numbering restarted, as one written before seqs were seeded across restarts
// can be: two segments both numbered 1 to 6. NewestFirst passes all 12 events, newest first.
// Earlier, paging by seq, skipped some of the older segment's.
func TestNewestFirst_PassesEveryEventOfARestartedNumbering(t *testing.T) {
	root := t.TempDir()
	clk := newClock()
	base := clk.now()
	var a *Archive
	for p := 0; p < 2; p++ {
		if a != nil {
			a.Close()
			clk.advance(time.Second)
		}
		a = openTest(t, root, clk)
		for i := 1; i <= 6; i++ {
			e := pipeline.SessionEvent{At: base.Add(time.Duration(10*p+i) * time.Minute), Phase: pipeline.SessionResponse,
				StatusCode: 200, Seq: uint64(i), SessionID: "s1"}
			a.Record("s1", &e)
		}
		settle(a)
	}
	tick(a)
	t.Cleanup(func() { a.Close() })
	var got []time.Duration
	if err := a.NewestFirst(context.Background(), "s1", time.Time{}, func(e *model.SessionEvent) bool {
		got = append(got, e.At.Sub(base))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 12 {
		t.Fatalf("passed %d events, want all 12: %v", len(got), got)
	}
	for i := 1; i < len(got); i++ {
		if got[i] >= got[i-1] {
			t.Fatalf("not newest first: %v", got)
		}
	}
}

// A context that has ended stops Newest with its error.
func TestNewest_StopsWhenTheContextEnds(t *testing.T) {
	a, _ := threeSegments(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := a.Newest(ctx, "s1", time.Time{}, 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("Newest after cancel: %v, want context.Canceled", err)
	}
}
