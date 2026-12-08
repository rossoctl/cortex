package contentexport

import (
	"runtime"
	"time"
)

// workGrowth times small and large in turn, five rounds, and returns the least thread CPU work per
// call of each and large's over small's, as content's growth does (#2176): the work of the test's
// own thread, held while it measures, so the time a loaded machine keeps it waiting for a CPU
// does not count. A call too quick for the clock is repeated, as many times as make a sample last
// 20 ms or 4 steps of the clock, whichever is longer. The ratio is normalized to nominal times the
// input, bl over bs bytes, as content's growth is: an input cut to whole pieces is judged on what
// it really grew by.
func workGrowth(small, large func(), bs, bl int, nominal float64) (ws, wl int64, ratio float64) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	least := max(20*time.Millisecond, 4*clockStep())
	ns, ws := workCalls(small, least)
	nl, wl := workCalls(large, least)
	for range 4 {
		ws = min(ws, workPerCall(small, ns))
		wl = min(wl, workPerCall(large, nl))
	}
	return ws, wl, float64(wl) / float64(max(ws, 1)) * nominal * float64(max(bs, 1)) / float64(max(bl, 1))
}

// workCalls is how many calls of f last least on the wall clock, doubled from 1, and the work per
// call of that last sample.
func workCalls(f func(), least time.Duration) (int, int64) {
	for n := 1; ; n *= 2 {
		start := time.Now()
		w := workPerCall(f, n)
		if time.Since(start) >= least || n >= 1<<20 { // timing: sets the sample's size only
			return n, w
		}
	}
}

// workPerCall runs f n times and returns the thread's work per call.
func workPerCall(f func(), n int) int64 {
	w0 := threadWork()
	for range n {
		f()
	}
	return (threadWork() - w0) / int64(n)
}

// clockStep is the longest of three steps of time.Now: Windows' clock moves in steps of up to
// 15.6 ms.
func clockStep() time.Duration {
	var step time.Duration
	for range 3 {
		t0 := time.Now()
		t1 := time.Now()
		for t1.Equal(t0) {
			t1 = time.Now()
		}
		step = max(step, t1.Sub(t0))
	}
	return step
}

// wallWork is the wall clock in nanoseconds, where no thread CPU clock can be read.
func wallWork() int64 { return time.Now().UnixNano() }
