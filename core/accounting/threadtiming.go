package accounting

import (
	"sort"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
)

// threadTimingCap and threadTimingTrimTo bound Host.threadTiming the same way threadBillingCap and
// threadBillingTrimTo bound Host.threadBilling (and accountant.Trackers bounds its own threads):
// a third, independent map keyed by (session, thread), trimmed oldest-first once it crosses the cap,
// so it does not grow for the life of the process. Shared constants rather than new numbers, because
// the three maps hold one entry per thread each and are bounded as one choice.
const (
	threadTimingCap    = threadBillingCap
	threadTimingTrimTo = threadBillingTrimTo
)

// ThreadTiming is one request's §6.4 timing, remembered per thread so the NEXT request on the same
// thread can report the idle gaps that separate it from this one.
//
//   - T0 is the request's t0: when the listener constructed its pctx (pipeline.Context.StartedAt).
//     It is the §6.4 record Timestamp (`at`) of the request.
//   - End is when the host finished pricing the response, which it uses as the request's response
//     end. It is close to, but not exactly, time.total_ms's "last byte sent to the client": pricing
//     runs at end of stream, a moment before the last relayed byte leaves. Treat it as the response
//     end for the gap, not as an authoritative total.
//
// The §6.4 gap fields (gap_prev_start_ms, gap_prev_end_ms) are NOT sent on the wire: the accountant
// events `requests` view computes them downstream from each request's own `at` and time.total_ms
// (docs/events/events.md §6.4). So this memory is not needed to emit a correct event. It is the
// host-side seam the plan's Sub-plan B asks for, so a Sub-plan C emit site (or a host that wants the
// gap before the row is stored) can read "the previous request of this thread" without a second
// store; see Host.LastThreadTiming and PreviousThreadTiming.
type ThreadTiming struct {
	T0  time.Time
	End time.Time
}

// recordThreadTiming stores cur as thread's most recent request timing and returns the value it
// replaced: prev is the PREVIOUS request's timing of the same (session, thread), and had is false
// when this is the thread's first request, the first after a restart (the map is process-local and
// not in the snapshot), or the first after a trim. The get and the set are one locked step, so two
// concurrent requests of one thread cannot both read the same "previous".
//
// It trims the map when the insert crosses threadTimingCap, the same amortized oldest-first trim
// Host.setThreadBilling uses. Runs under h.mu, like every other per-thread map on the Host.
func (h *Host) recordThreadTiming(session, thread string, cur ThreadTiming) (prev ThreadTiming, had bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.threadTiming == nil {
		h.threadTiming = map[threadBillingKey]ThreadTiming{}
	}
	key := threadBillingKey{session: session, thread: thread}
	prev, had = h.threadTiming[key]
	h.threadTiming[key] = cur
	h.trimThreadTimingLocked()
	return prev, had
}

// LastThreadTiming returns the timing of the thread's most recently RECORDED request, and false
// when the host has none (no request yet, after a restart, or after a trim). Called OUTSIDE a
// request's own recordThreadTiming it answers "the previous request"; called after it would answer
// "this request", so a per-request reader should prefer PreviousThreadTiming, which freezes the
// previous value on the request's pctx at the moment this request records. This accessor is for a
// reader with no pctx of the request (a keep-alive ping on the thread, a test).
func (h *Host) LastThreadTiming(session, thread string) (ThreadTiming, bool) {
	if h == nil {
		return ThreadTiming{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.threadTiming[threadBillingKey{session: session, thread: thread}]
	return t, ok
}

// trimThreadTimingLocked drops the (session, thread) pairs recorded longest ago, down to
// threadTimingTrimTo, once threadTiming holds more than threadTimingCap. It is trimThreadBillingLocked
// for this map, oldest by End (the request's response end, which is also when the entry was last
// written). Callers hold h.mu.
func (h *Host) trimThreadTimingLocked() {
	if len(h.threadTiming) <= threadTimingCap {
		return
	}
	type aged struct {
		key threadBillingKey
		at  time.Time
	}
	all := make([]aged, 0, len(h.threadTiming))
	for k, t := range h.threadTiming {
		all = append(all, aged{k, t.End})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, a := range all[:len(all)-threadTimingTrimTo] {
		delete(h.threadTiming, a.key)
	}
}

// recordRequestTiming records this request's (T0, End) as its thread's newest timing, and parks the
// timing it replaced (the thread's PREVIOUS request) on p for PreviousThreadTiming to read. Called
// once per pctx, by compute (host.go), under p.computeMu -- not via pipeline state, which is not
// safe for two callers at once and, on this path, has one: every concurrent caller of Compute reads
// pendingKey off pctx before it can reach that lock (cortex#2527 review finding). A request with no
// session has no thread to key on, so it records nothing — the same gate RequestEnd uses.
//
// Called from compute, which runs on the response pass once the stream has finished, so End is the
// response's end. It is the response-complete point in the host that already runs per thread; the
// host-level emit site Sub-plan C adds can record non-inference requests too, which never reach
// Compute.
func (h *Host) recordRequestTiming(p *pending, pctx *pipeline.Context) {
	if h == nil || pctx == nil || pctx.SessionID == "" {
		return
	}
	thread := ThreadOf(pctx)
	prev, had := h.recordThreadTiming(pctx.SessionID, thread.ID, ThreadTiming{T0: pctx.StartedAt, End: h.now()})
	p.prevTiming, p.prevTimingHad = prev, had
}

// PreviousThreadTiming returns the timing of the request BEFORE pctx's on the same thread, frozen on
// the request's pending handle when the host recorded this request (Compute). ok is false when
// there was no previous request (the thread's first, the first after a restart, or after a trim)
// or when the host never recorded this request (no session, not an inference request, or
// accounting off).
//
// This is the seam the plan's Sub-plan B leaves for Sub-plan C: a §6.4 emit site reads the previous
// request's t0 and response end here, with no second per-thread store of its own. It reads the
// latched answer off the pending handle, under the same lock Compute sets it with, like
// RequestRatioOf (host.go); call it after Compute. It is package-level rather than a Host method
// because the emit site holds the pctx, not the Host.
func PreviousThreadTiming(pctx *pipeline.Context) (ThreadTiming, bool) {
	if pctx == nil {
		return ThreadTiming{}, false
	}
	p := pipeline.GetState[pending](pctx, pendingKey)
	if p == nil {
		return ThreadTiming{}, false
	}
	p.computeMu.Lock()
	defer p.computeMu.Unlock()
	if !p.prevTimingHad {
		return ThreadTiming{}, false
	}
	return p.prevTiming, true
}
