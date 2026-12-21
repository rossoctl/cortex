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

	t.Run("no_record (inf == nil, but Compute IS called)", func(t *testing.T) {
		// Renamed from "never computed" (cortex#2556 round 3 review): this subtest calls
		// h.Compute below, so it takes compute's own no_record release path (p.req != nil, inf
		// == nil) -- a different leak than a request Compute is never called for at all. See
		// TestHost_NeverComputedDoesNotLeakRecorderState for that one.
		h := newHost(t)
		for i := 0; i < n; i++ {
			pctx := request(t, h, fmt.Sprintf("s-norecord-%d", i), "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi")}, 200, coldUsage())
			// End already ran synchronously inside request, off this goroutine, and only read
			// meta.Model (a copy) before it was spawned, so clearing Inference here races
			// nothing End reads.
			pctx.Extensions.Inference = nil
			if _, ok := h.Compute(pctx); ok {
				t.Fatalf("request %d: Compute gave a Result with no inference extension", i)
			}
			if !released(pctx) {
				t.Fatalf("request %d: the pending handle was not released", i)
			}
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d no_record requests, want 0", got, n)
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

// TestHost_NeverComputedDoesNotLeakRecorderState is cortex#2556 round 3's must-fix: a request
// that RequestEnd/end finishes normally for, but that Compute is NEVER CALLED FOR AT ALL, used to
// leak Recorder.open forever. This is different from every case
// TestHost_SkipPathsDoNotLeakRecorderState covers: those all call h.Compute at least once, so
// they reach compute's own release paths. In production, Compute is reached only through
// InferenceParser.accountant (core/plugins/inferenceparser/accounting.go), which returns before
// ever calling Savings -- so before ever calling Compute -- for three real request shapes:
//
//   - a client that cancels before the first byte, or an upstream connect failure, or an
//     upstream timeout before headers: no usage, StatusCode == 0, the response never delivered;
//   - settle refused the usage report (settled.UsageRefused or RejectedImplausibleUsage).
//
// Each subtest below builds a request the same way those tests do (through RequestEnd via the
// request helper, waiting for end's own done channel), then -- the key difference -- never calls
// h.Compute at all, and instead calls h.RequestFinish directly, the same way pipeline.RunFinish
// now does for every request (pipeline.RequestAccountant's own doc comment). The three subtests
// are mechanically identical at this layer (Host has no visibility into *why* nothing called
// Compute), but are named and shaped after the three real production triggers for documentation.
func TestHost_NeverComputedDoesNotLeakRecorderState(t *testing.T) {
	const n = 20

	t.Run("client cancelled before the first byte", func(t *testing.T) {
		h := newHost(t)
		for i := 0; i < n; i++ {
			pctx := request(t, h, fmt.Sprintf("s-cancel-%d", i), "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi")}, 0, pipeline.InferenceExtension{})
			<-pipeline.GetState[pending](pctx, pendingKey).done
			h.RequestFinish(pctx)
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d client-cancelled requests, want 0", got, n)
		}
	})

	t.Run("upstream connect failure", func(t *testing.T) {
		h := newHost(t)
		for i := 0; i < n; i++ {
			pctx := request(t, h, fmt.Sprintf("s-connectfail-%d", i), "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi")}, 0, pipeline.InferenceExtension{})
			<-pipeline.GetState[pending](pctx, pendingKey).done
			h.RequestFinish(pctx)
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d connect-failure requests, want 0", got, n)
		}
	})

	t.Run("settle refused the usage report", func(t *testing.T) {
		h := newHost(t)
		for i := 0; i < n; i++ {
			usage := coldUsage()
			usage.CacheReadTokens = 2_000_000_000 // past the ceiling: the real trigger for settle's own refusal
			pctx := request(t, h, fmt.Sprintf("s-refused-%d", i), "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi")}, 200, usage)
			<-pipeline.GetState[pending](pctx, pendingKey).done
			// InferenceParser.accountant never calls Savings/Compute on a refused usage report,
			// unlike the "implausible usage" subtest above, which calls h.Compute directly and so
			// exercises compute's own usage_implausible release path instead of this one.
			h.RequestFinish(pctx)
		}
		if got := h.rec.OpenRequests(); got != 0 {
			t.Errorf("OpenRequests = %d after %d settle-refused requests, want 0", got, n)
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
