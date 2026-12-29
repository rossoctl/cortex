package accounting

import (
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/session"
)

// sweepOperator is the operator a sweep question's own spend is booked on, as context-guru's
// accrec.SweepOperator names it (accwire.OperatorPrefix + "extract_llm_sweep"). Spelled out here
// rather than imported, because core/accounting must not depend on context-guru (R3, CLAUDE.md).
const sweepOperator = "context-guru.extract_llm_sweep"

// sweepPing is the reduced keep-alive ping of a sweep_question call: testPing's cache read,
// minus the sweep answer's own tokens (600 input tokens, 300 output tokens), as context-guru's
// accrec.KeepAliveEntriesAs would give it.
func sweepPing() accountant.Ping {
	p := testPing()
	p.Usage = accountant.CallUsage{Usage: accountant.Usage{CacheRead: 1800}}
	return p
}

// sweepWhole is the WHOLE call sweepPing was reduced from: the ping's own read, plus the sweep
// answer's 600 input tokens and 300 output tokens.
func sweepWhole() accountant.Ping {
	w := sweepPing()
	w.Usage = accountant.CallUsage{Usage: accountant.Usage{Input: 600, CacheRead: 1800}, Output: 300}
	return w
}

// sweepExtraOp is the sweep answer's own spend, as context-guru's accrec.KeepAliveEntriesAs
// builds it: no ChangeID, operator sweepOperator, the answer's own tokens.
func sweepExtraOp(host string) accountant.Operation {
	return accountant.Operation{
		ID: "sweep-answer", Kind: accountant.KindSpend, Operator: sweepOperator,
		Call: &accountant.ModelCall{Host: host, Model: "claude-sonnet-4-5",
			Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 600}, Output: 300}},
	}
}

// TestPing_SweepSplitBooksBothEntries: a keep-alive that carried a sweep question (PingInfo.Whole
// and .Extra set) books the reduced ping AND the sweep's own spend from one Result, ping first --
// the same split context-guru's own proxy books (context-guru#1844, cortex#2618) -- and the two
// together cost exactly what pricing the whole call as one plain ping would: no double count, no
// gap.
func TestPing_SweepSplitBooksBothEntries(t *testing.T) {
	rec := &fakeRecorder{}
	h := New(Options{Resolver: pingRates(t), CostRecorders: []session.Recorder{rec}})
	t.Cleanup(func() { _ = h.Close() })

	whole, ping, sweep := sweepWhole(), sweepPing(), sweepExtraOp("api.anthropic.com")
	info := okInfo()
	info.Whole, info.Extra = &whole, []accountant.Operation{sweep}

	res, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info)
	if !ok {
		t.Fatal("ping refused")
	}
	if len(res.Ops) != 2 {
		t.Fatalf("Result.Ops = %+v, want 2 (the ping, then the sweep)", res.Ops)
	}
	if res.Ops[0].Operator != accountant.PingOperator {
		t.Errorf("Ops[0].Operator = %q, want %q (the ping)", res.Ops[0].Operator, accountant.PingOperator)
	}
	if res.Ops[1].Operator != sweepOperator {
		t.Errorf("Ops[1].Operator = %q, want %q (the sweep)", res.Ops[1].Operator, sweepOperator)
	}

	_, evs := rec.got()
	if len(evs) != 2 {
		t.Fatalf("recorder got %d events, want 2 (the ping and the sweep)", len(evs))
	}
	var pingCost, sweepCost float64
	var sawPing, sawSweep bool
	for _, e := range evs {
		r, ok := event.Record(e)
		if !ok {
			t.Fatalf("event %+v has no cost record", e)
		}
		switch r.Purpose {
		case PingPurpose:
			sawPing = true
			pingCost = r.CostUSD
			if e.Inference == nil || e.Inference.CacheReadTokens != 1800 || e.Inference.InputTokens != 0 {
				t.Errorf("ping event inference = %+v, want only the reduced read", e.Inference)
			}
		case event.PurposeDetachedSpend:
			sawSweep = true
			if len(r.Spends) != 1 || r.Spends[0].Operator != sweepOperator {
				t.Fatalf("sweep spends = %+v, want one record on %q", r.Spends, sweepOperator)
			}
			sweepCost = r.Spends[0].USD
			if r.Spends[0].Input != 600 || r.Spends[0].Output != 300 {
				t.Errorf("sweep spend tokens = %+v, want the answer's 600 input / 300 output", r.Spends[0])
			}
		default:
			t.Errorf("event Purpose = %q, want %q or %q", r.Purpose, PingPurpose, event.PurposeDetachedSpend)
		}
	}
	if !sawPing || !sawSweep {
		t.Fatalf("saw ping=%v sweep=%v, want both", sawPing, sawSweep)
	}

	// The two parts must cost exactly what pricing the whole call as one plain ping would: no
	// double count, no gap (cortex#2618's own complaint about the unsplit booking).
	h2 := New(Options{Resolver: pingRates(t), CostRecorders: []session.Recorder{&fakeRecorder{}}})
	t.Cleanup(func() { _ = h2.Close() })
	wantRec := &fakeRecorder{}
	h2.AddCostRecorder(wantRec)
	if _, ok := h2.Ping("s2", nil, "api.anthropic.com", whole, okInfo()); !ok {
		t.Fatal("whole-call ping refused")
	}
	_, wantEvs := wantRec.got()
	if len(wantEvs) != 1 {
		t.Fatalf("whole-call recorder got %d events, want 1", len(wantEvs))
	}
	wantRecOut, _ := event.Record(wantEvs[0])
	if got, want := pingCost+sweepCost, wantRecOut.CostUSD; got < want-1e-9 || got > want+1e-9 {
		t.Errorf("ping+sweep = %v, want the whole call's own price %v", got, want)
	}
}

// TestPing_SweepSplitStoresWholeCallFacts: the thread's next request must find the facts of the
// WHOLE call, not of the reduced ping the ledger booked -- context-guru's own accrec.PingSavings
// keeps them the same way (its own doc: "The facts describe the WHOLE call, as before the
// split"). Put the old `pingOps(p, billing)` call back in place of `pingOps(whole, billing)` for
// facts, and this test fails: the stored read would be 1,800, not the whole call's 2,400.
func TestPing_SweepSplitStoresWholeCallFacts(t *testing.T) {
	h := New(Options{Resolver: pingRates(t)})
	t.Cleanup(func() { _ = h.Close() })

	whole, ping, sweep := sweepWhole(), sweepPing(), sweepExtraOp("api.anthropic.com")
	info := okInfo()
	info.Whole, info.Extra = &whole, []accountant.Operation{sweep}
	if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info); !ok {
		t.Fatal("ping refused")
	}

	facts, ok := h.peekPing("s1", "main")
	if !ok {
		t.Fatal("no facts stored")
	}
	wantUsage := whole.Usage.Usage
	if facts.PingUsage != wantUsage {
		t.Errorf("stored PingUsage = %+v, want the whole call's %+v", facts.PingUsage, wantUsage)
	}
}

// TestPing_SweepSplitListenersSeeTheWholeTokensAndNoDoubleCount: a ping listener (session-budget's
// own consumer) must see the WHOLE call's tokens, because that is what the provider actually
// billed against the session's real usage limit, whatever the ledger split -- while its Figures
// stays the reduced ping's own spend, so a listener that sums Figures across both listener kinds
// does not double-count the sweep's dollars.
func TestPing_SweepSplitListenersSeeTheWholeTokensAndNoDoubleCount(t *testing.T) {
	h := New(Options{Resolver: pingRates(t)})
	t.Cleanup(func() { _ = h.Close() })
	h.setThreadBilling("s1", "main", accountant.BillingAPI)

	var pings []PingSpend
	h.AddPingListener(func(s PingSpend) { pings = append(pings, s) })
	var detached []DetachedSpend
	h.AddDetachedSpendListener(func(s DetachedSpend) { detached = append(detached, s) })

	whole, ping, sweep := sweepWhole(), sweepPing(), sweepExtraOp("api.anthropic.com")
	info := okInfo()
	info.Whole, info.Extra = &whole, []accountant.Operation{sweep}
	if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info); !ok {
		t.Fatal("ping refused")
	}

	if len(pings) != 1 {
		t.Fatalf("ping listener called %d times, want 1", len(pings))
	}
	if pings[0].Usage != whole.Usage {
		t.Errorf("ping listener usage = %+v, want the whole call's %+v", pings[0].Usage, whole.Usage)
	}
	if len(detached) != 1 || detached[0].Operator != sweepOperator {
		t.Fatalf("detached-spend listener = %+v, want one call on %q", detached, sweepOperator)
	}
	if got, want := pings[0].Figures.KeepAliveMicros, int64(0); got == want {
		t.Errorf("ping Figures.KeepAliveMicros = %d, want the reduced ping's own spend, not 0", got)
	}
	// The two Figures must not double-count: the ping's own (KeepAliveMicros) plus the sweep's
	// own (PluginSpendMicros, via the detached-spend listener) add up to the whole call's price.
	wantRec := &fakeRecorder{}
	h2 := New(Options{Resolver: pingRates(t), CostRecorders: []session.Recorder{wantRec}})
	t.Cleanup(func() { _ = h2.Close() })
	h2.setThreadBilling("s2", "main", accountant.BillingAPI)
	if _, ok := h2.Ping("s2", nil, "api.anthropic.com", whole, okInfo()); !ok {
		t.Fatal("whole-call ping refused")
	}
	_, wantEvs := wantRec.got()
	wantRecOut, _ := event.Record(wantEvs[0])
	wantMicros := pricing.MicrosOrZero(wantRecOut.CostUSD)
	if got := pings[0].Figures.KeepAliveMicros + detached[0].Figures.PluginSpendMicros; got != wantMicros {
		t.Errorf("ping+sweep micros = %d, want the whole call's %d", got, wantMicros)
	}
}

// TestPing_NoSweepIsUnchanged: a plain ping (PingInfo.Whole and .Extra both unset) behaves
// exactly as before this split existed -- one op, one event, Purpose PingPurpose.
func TestPing_NoSweepIsUnchanged(t *testing.T) {
	rec := &fakeRecorder{}
	h := New(Options{Resolver: pingRates(t), CostRecorders: []session.Recorder{rec}})
	t.Cleanup(func() { _ = h.Close() })

	res, ok := h.Ping("s1", nil, "api.anthropic.com", testPing(), okInfo())
	if !ok {
		t.Fatal("ping refused")
	}
	if len(res.Ops) != 1 || res.Ops[0].Operator != accountant.PingOperator {
		t.Fatalf("Result.Ops = %+v, want one ping op", res.Ops)
	}
	_, evs := rec.got()
	if len(evs) != 1 {
		t.Fatalf("recorder got %d events, want 1", len(evs))
	}
	r, ok := event.Record(evs[0])
	if !ok || r.Purpose != PingPurpose {
		t.Errorf("Purpose = %q (present %v), want %q", r.Purpose, ok, PingPurpose)
	}
}
