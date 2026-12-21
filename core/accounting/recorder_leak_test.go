package accounting

import (
	"fmt"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/accounting/facts"
	"github.com/rossoctl/cortex/core/pipeline"
)

// TestHost_SkipPathsDoNotLeakRecorderState is cortex#2556 round 2's must-fix: with
// Recorder.TrackRequests on (New always sets it), accountant/host/record.Recorder.End keeps each
// ended request's state (forwarded body, breakpoints, facts, sibling ref) until Price or Drop
// removes it. Several of compute's release paths used to call h.release and return without ever
// reaching h.priceSafe (so without ever reaching Price): no_record (p.req == nil || inf == nil,
// skip.ReasonNoRecord), usage_implausible, and the computeWait timeout, whose End can finish and
// publish state AFTER compute has already given up. Each used to leave its entry in Recorder.open
// forever -- a reviewer probe of 50 requests per case found OpenRequests()=50 for the never-computed
// and implausible-usage cases. release now calls h.rec.Drop on every path it covers, and end's own
// finishMu-guarded tail drops the state itself when it finishes after a timeout already gave up.
//
// This runs n requests per case and checks h.rec.OpenRequests() returns to 0, the same shape as
// the reviewer's own probe, against this package's own Recorder, not a reviewer-only harness.
func TestHost_SkipPathsDoNotLeakRecorderState(t *testing.T) {
	const n = 20

	t.Run("never computed (no inference extension)", func(t *testing.T) {
		h := newHost(t)
		for i := 0; i < n; i++ {
			pctx := request(t, h, fmt.Sprintf("s-norecord-%d", i), "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi")}, 200, coldUsage())
			// A client that cancelled before the first byte, or an upstream connect failure: the
			// inference parser's own gate never built Extensions.Inference, even though the record
			// itself ended normally (p.req is set). End already ran synchronously inside request,
			// off this goroutine, and only read meta.Model (a copy) before it was spawned, so
			// clearing Inference here races nothing End reads.
			pctx.Extensions.Inference = nil
			if _, ok := h.Compute(pctx); ok {
				t.Fatalf("request %d: Compute gave a Result with no inference extension", i)
			}
			if !released(pctx) {
				t.Fatalf("request %d: the pending handle was not released", i)
			}
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d never-computed requests, want 0", got, n)
		}
	})

	t.Run("implausible usage", func(t *testing.T) {
		h := newHost(t)
		for i := 0; i < n; i++ {
			usage := coldUsage()
			usage.CacheReadTokens = 2_000_000_000 // past the ceiling: pricing.PlausibleUsage refuses it
			pctx := request(t, h, fmt.Sprintf("s-implausible-%d", i), "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi")}, 200, usage)
			if _, ok := h.Compute(pctx); ok {
				t.Fatalf("request %d: Compute priced implausible counts", i)
			}
			if !released(pctx) {
				t.Fatalf("request %d: the pending handle was not released", i)
			}
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d implausible-usage requests, want 0", got, n)
		}
	})

	t.Run("server-held history", func(t *testing.T) {
		// end returns before it ever calls h.rec.BeginErr for this path, so no entry is ever opened
		// -- unlike the other three cases, this one was never actually tracked by the reviewer's
		// probe (it reported 0 already). Kept here so all four paths the review named are covered by
		// one test, not just the two that actually leaked.
		h := newHost(t)
		body := []byte(`{"model":"gpt-5","previous_response_id":"resp_1","input":[{"role":"user","content":"hi"}]}`)
		for i := 0; i < n; i++ {
			pctx := request(t, h, fmt.Sprintf("s-serverheld-%d", i), "/v1/responses", body, &operator{}, 200, coldUsage())
			if _, ok := h.Compute(pctx); ok {
				t.Fatalf("request %d: Compute gave a Result for a body whose history the provider holds", i)
			}
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d server-held requests, want 0", got, n)
		}
	})

	t.Run("timeout, End finishing after Compute already gave up", func(t *testing.T) {
		h := newHost(t)
		h.computeWait = time.Nanosecond
		for i := 0; i < n; i++ {
			gate := make(chan struct{})
			h.beforeEnd = func() { <-gate }
			pctx := request(t, h, fmt.Sprintf("s-timeout-%d", i), "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi")}, 200, coldUsage())
			if _, ok := h.Compute(pctx); ok {
				t.Fatalf("request %d: Compute gave a Result while the record was not ended", i)
			}
			if !released(pctx) {
				t.Fatalf("request %d: the pending handle was not released on a timeout", i)
			}
			// Let End run now, strictly after Compute already gave up: this is the exact race
			// end's own finishMu-guarded tail (not release) must close.
			close(gate)
			<-pipeline.GetState[pending](pctx, pendingKey).done
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d timed-out requests, want 0", got, n)
		}
	})
}

// TestHost_PanicBetweenBeginAndEndDropsClientHash is cortex#2556 round 1's minor finding: a panic
// between h.rec.BeginErr and h.rec.End (here, a plugin's ReadSetsTTL callback) used to leave req's
// client-hash entry open in Recorder.Clients forever -- accountant/host/record.Recorder.Drop's own
// doc comment names exactly this case ("a panic between Begin and End makes the host send the
// original body, and End is the only other place that removes the entry"). end's deferred recover
// now declares req before BeginErr and calls h.rec.Drop(req) on recovery.
func TestHost_PanicBetweenBeginAndEndDropsClientHash(t *testing.T) {
	h := newHost(t)
	token := h.SetReadSetsTTL(func(facts.Provider, string, string, string, bool) bool {
		panic("plugin bug")
	})
	defer h.ClearReadSetsTTL(token)
	const n = 20
	for i := 0; i < n; i++ {
		pctx := request(t, h, fmt.Sprintf("s-panic-%d", i), "/v1/messages", clientBody("hi"), &operator{}, 200, coldUsage())
		if _, ok := h.Compute(pctx); ok {
			t.Fatalf("request %d: Compute gave a Result after the record panicked", i)
		}
	}
	entries := 0
	h.rec.Clients.Range(func(any, any) bool { entries++; return true })
	if entries != 0 {
		t.Errorf("Recorder.Clients has %d entries after %d panics between BeginErr and End, want 0", entries, n)
	}
}

// TestHost_5mWriteDoesNotLowerTheRememberedTier pins a real behaviour gap in
// accountant/host/record (v0.22.0 through at least v0.24.1), filed as rossoctl/accountant#234:
// BilledTTL returns before it ever calls Tiers.Set when f.TTL <= BaseTTL (the 5-minute lifetime),
// so a 5-minute-ask write never teaches the tier store its own tier. The deleted host-side
// billedOneHour did this for every exact-lifetime write, 1h or not.
//
// Sequence: a 1h-ask write bills 1h (the tier store learns "1h"). A 5m-ask write bills 5m. A later
// 1h-ask, read-only turn on the same thread should then read the tier as 5m -- the bill of the
// last actual WRITE -- and count llm.cache.ttl_downgrades. On base (pre-cortex#2245) this held;
// here it does not, because BilledTTL never recorded the 5m write's own tier.
//
// cortex#2556 accepts this divergence for now (accountant#234 tracks fixing it upstream) rather
// than reintroducing host-side tier tracking cortex#2245 removed. This test pins the CURRENT
// (gap-affected) behaviour, so a library fix that changes it is a deliberate, visible update to
// this test, not a silent regression.
func TestHost_5mWriteDoesNotLowerTheRememberedTier(t *testing.T) {
	now := pingT0
	h, count := ttlHost(t, &now)

	// Turn 1: a 1h-ask write, billed 1h (CacheWrite1h == CacheWrite: all of it billed at the 1h
	// rate) -- asked and billed agree, so no downgrade.
	mustCompute(t, h, pruned1h(t, h, usage1h()))

	// Turn 2: a 5m-ask write (plain cache_control, no ttl:1h), billed 5m -- asked and billed agree
	// too, so no downgrade either way. The bug is what this turn does NOT do: teach the tier store
	// that the thread's last write was 5m.
	mustCompute(t, h, request(t, h, "s1", "/v1/messages", clientBody("hi"),
		&operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, coldUsage()))

	// Turn 3: a 1h-ask, read-only turn (no cache write of its own) on the same thread. It keeps
	// "the thread's last billed tier" -- which should be turn 2's 5m, so this is a downgrade. The
	// library instead still reads turn 1's "1h" entry, since turn 2 never updated it.
	mustCompute(t, h, pruned1h(t, h, pipeline.InferenceExtension{InputTokens: 3, CacheReadTokens: 1800}))

	if got := count("llm.cache.ttl_downgrades", nil); got != 0 {
		t.Errorf("llm.cache.ttl_downgrades = %v, want 0 (accountant#234: BilledTTL does not yet "+
			"learn a 5m write's own tier; base, and a library fix for #234, both want 1 here -- "+
			"update this test, not silently inherit the new count, when #234 is fixed)", got)
	}
}
