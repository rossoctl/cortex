package accounting

import (
	"fmt"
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
func sweepPing() accountant.Ping { return sweepPingN(1800) }

// sweepPingN is sweepPing with its own cache read set to n, for a case that crosses a
// long-context threshold.
func sweepPingN(n int) accountant.Ping {
	p := testPing()
	p.Usage = accountant.CallUsage{Usage: accountant.Usage{CacheRead: n}}
	return p
}

// sweepWhole is the WHOLE call sweepPing was reduced from: the ping's own read, plus the sweep
// answer's 600 input tokens and 300 output tokens.
func sweepWhole() accountant.Ping { return sweepWholeN(1800) }

// sweepWholeN is sweepWhole with its own cache read set to n (sweepPingN's own).
func sweepWholeN(n int) accountant.Ping {
	w := sweepPingN(n)
	w.Usage = accountant.CallUsage{Usage: accountant.Usage{Input: 600, CacheRead: n}, Output: 300}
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

// bundledRates is the process rate table (pricing.Bundled()): real models, real thresholds. Used
// where a test needs a long-context threshold to cross, which pingRates has none of.
func bundledRates(t *testing.T) pricing.Resolver {
	t.Helper()
	tab, err := pricing.NewTable(pricing.Bundled())
	if err != nil {
		t.Fatal(err)
	}
	return pricing.NewRegistry(tab)
}

// TestPing_SweepSplitPricesBothPartsAtTheWholeCallsPromptSize: above a long-context threshold,
// pricing the reduced ping and the sweep separately at their OWN (smaller) prompt sizes
// under-bills the call -- claude-sonnet-4-5 doubles every rate above 200,000 prompt tokens
// (pricing.Bundled()), and a 199,700-token read plus a 600-token sweep answer each sit under that
// line on their own, though their sum (200,300) is over it. PingInfo.Whole/.Extra's own doc says
// the split must cost what one plain ping over the whole call would -- which is only true if both
// parts are priced at the WHOLE call's prompt size (cortex#2618 review). Mutation-check: feed
// Host.Ping's wholePromptTokens as 0 (the old behavior, each part priced at its own size) and the
// N=199,700 and N=250,000 cases fail; N=1,800 still passes because it never nears the threshold.
func TestPing_SweepSplitPricesBothPartsAtTheWholeCallsPromptSize(t *testing.T) {
	for _, n := range []int{1800, 199_700, 250_000} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			rec := &fakeRecorder{}
			h := New(Options{Resolver: bundledRates(t), CostRecorders: []session.Recorder{rec}})
			t.Cleanup(func() { _ = h.Close() })
			h.setThreadBilling("s1", "main", accountant.BillingAPI)
			var pings []PingSpend
			h.AddPingListener(func(s PingSpend) { pings = append(pings, s) })
			var detached []DetachedSpend
			h.AddDetachedSpendListener(func(s DetachedSpend) { detached = append(detached, s) })

			whole, ping, sweep := sweepWholeN(n), sweepPingN(n), sweepExtraOp("api.anthropic.com")
			info := okInfo()
			info.Whole, info.Extra = &whole, []accountant.Operation{sweep}
			if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info); !ok {
				t.Fatal("ping refused")
			}

			_, evs := rec.got()
			if len(evs) != 2 {
				t.Fatalf("recorder got %d events, want 2", len(evs))
			}
			var splitUSD float64
			for _, e := range evs {
				r, ok := event.Record(e)
				if !ok {
					t.Fatalf("event %+v has no cost record", e)
				}
				if r.Purpose == PingPurpose {
					splitUSD += r.CostUSD
				} else {
					for _, sp := range r.Spends {
						splitUSD += sp.USD
					}
				}
			}

			// The same call, booked as one plain ping with no split, at the same rates.
			wantRec := &fakeRecorder{}
			h2 := New(Options{Resolver: bundledRates(t), CostRecorders: []session.Recorder{wantRec}})
			t.Cleanup(func() { _ = h2.Close() })
			h2.setThreadBilling("s2", "main", accountant.BillingAPI)
			if _, ok := h2.Ping("s2", nil, "api.anthropic.com", whole, okInfo()); !ok {
				t.Fatal("whole-call ping refused")
			}
			_, wantEvs := wantRec.got()
			if len(wantEvs) != 1 {
				t.Fatalf("whole-call recorder got %d events, want 1", len(wantEvs))
			}
			wantRecOut, _ := event.Record(wantEvs[0])
			if got, want := splitUSD, wantRecOut.CostUSD; got < want-1e-9 || got > want+1e-9 {
				t.Errorf("split USD = %v, want the whole call's own price %v (under-booked by %v)", got, want, want-got)
			}

			// The listener figures must add up the same way.
			if len(pings) != 1 || len(detached) != 1 {
				t.Fatalf("pings=%d detached=%d, want 1 and 1", len(pings), len(detached))
			}
			wantMicros := pricing.MicrosOrZero(wantRecOut.CostUSD)
			if got := pings[0].Figures.KeepAliveMicros + detached[0].Figures.PluginSpendMicros; got != wantMicros {
				t.Errorf("ping+sweep micros = %d, want the whole call's %d", got, wantMicros)
			}
		})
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

// TestPing_SweepSplitKeepaliveMetricMatchesLedger: when a ping carries a sweep question,
// llm.keepalive.cost_usd must equal the reduced ping ALONE -- the ledger's own keepAliveMicros --
// never the whole call (a PR #2622 review finding: the metric still got whole.Usage, so it booked
// the sweep's answer into llm.keepalive.cost_usd while the ledger kept it apart). The sweep's own
// part must still reach a Tier 1 counter somewhere, so the two pushed figures together still add
// up to the whole call: llm.plugin.cost_usd is where it goes, labelled operator=the sweep's own
// operator string -- llm.inference.* stays the agent's own calls only, and must get nothing from
// a ping (PR #2629).
//
// Uses the #2622 numbers (whole call CacheRead 199,700 + Input 600 + Output 300,
// pricing.Bundled(), BillingAPI) and N=1,800 as a second case that never nears the long-context
// threshold. Mutation-check: give observePing whole.Usage/whole.Output in place of
// p.Usage.Usage/p.Usage.Output (ping.go's old call) and this test fails both assertions below.
func TestPing_SweepSplitKeepaliveMetricMatchesLedger(t *testing.T) {
	for _, n := range []int{1800, 199_700} {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			mp, rd := manual(t)
			rates := bundledRates(t)
			rec := &fakeRecorder{}
			h := New(Options{Resolver: rates, Sink: NewSink(mp, rates), CostRecorders: []session.Recorder{rec}})
			t.Cleanup(func() { _ = h.Close() })
			h.setThreadBilling("s1", "main", accountant.BillingAPI)

			whole, ping, sweep := sweepWholeN(n), sweepPingN(n), sweepExtraOp("api.anthropic.com")
			info := okInfo()
			info.Whole, info.Extra = &whole, []accountant.Operation{sweep}
			if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info); !ok {
				t.Fatal("ping refused")
			}
			h.observing.Wait()

			// The ledger's own keepAliveMicros, straight from the ping event this split books
			// (PingPurpose).
			_, evs := rec.got()
			var ledgerPingUSD float64
			var sawPing bool
			for _, e := range evs {
				r, ok := event.Record(e)
				if !ok {
					t.Fatalf("event %+v has no cost record", e)
				}
				if r.Purpose == PingPurpose {
					sawPing, ledgerPingUSD = true, r.CostUSD
				}
			}
			if !sawPing {
				t.Fatal("no ping event recorded")
			}

			keepaliveUSD := sum(t, rd, "llm.keepalive.cost_usd", nil)
			if !micro(keepaliveUSD, ledgerPingUSD) {
				t.Errorf("llm.keepalive.cost_usd = %v, want the ledger's own ping cost %v", keepaliveUSD, ledgerPingUSD)
			}

			// llm.inference.* is the agent's own calls only: a ping, split or not, must add
			// nothing to it.
			if got := sum(t, rd, "llm.inference.cost_usd", nil); got != 0 {
				t.Errorf("llm.inference.cost_usd = %v, want 0 (a ping is not the agent's own call)", got)
			}

			// The sweep's own part, under its own operator label.
			pluginUSD := sum(t, rd, "llm.plugin.cost_usd", map[string]string{"operator": sweepOperator})
			if pluginUSD <= 0 {
				t.Errorf("llm.plugin.cost_usd{operator=%q} = %v, want > 0", sweepOperator, pluginUSD)
			}

			// The whole call, priced as one plain ping with no split, at the same rates --
			// what the two pushed Tier 1 figures (keep-alive + sweep, in llm.plugin.*) must add
			// up to.
			wantRec := &fakeRecorder{}
			h2 := New(Options{Resolver: rates, CostRecorders: []session.Recorder{wantRec}})
			t.Cleanup(func() { _ = h2.Close() })
			h2.setThreadBilling("s2", "main", accountant.BillingAPI)
			if _, ok := h2.Ping("s2", nil, "api.anthropic.com", whole, okInfo()); !ok {
				t.Fatal("whole-call ping refused")
			}
			_, wantEvs := wantRec.got()
			wantRecOut, _ := event.Record(wantEvs[0])

			if got, want := keepaliveUSD+pluginUSD, wantRecOut.CostUSD; !micro(got, want) {
				t.Errorf("keepalive + plugin = %v, want the whole call's own price %v", got, want)
			}
		})
	}
}

// TestPing_NoSweepKeepaliveMetricIsUnchanged: a plain ping with no sweep (PingInfo.Whole and
// .Extra both unset) must still push exactly what it did before this split existed: the whole
// call (which, with no split, IS the reduced ping) into llm.keepalive.cost_usd, and nothing into
// llm.inference.cost_usd or llm.plugin.cost_usd -- there is no context operator's call to label.
func TestPing_NoSweepKeepaliveMetricIsUnchanged(t *testing.T) {
	mp, rd := manual(t)
	rates := pingRates(t)
	h := New(Options{Resolver: rates, Sink: NewSink(mp, rates)})
	t.Cleanup(func() { _ = h.Close() })
	h.setThreadBilling("s1", "main", accountant.BillingAPI)

	if _, ok := h.Ping("s1", nil, "api.anthropic.com", testPing(), okInfo()); !ok {
		t.Fatal("ping refused")
	}
	h.observing.Wait()

	if got := sum(t, rd, "llm.inference.cost_usd", nil); got != 0 {
		t.Errorf("llm.inference.cost_usd = %v, want 0 (no sweep)", got)
	}
	if got := sum(t, rd, "llm.plugin.cost_usd", nil); got != 0 {
		t.Errorf("llm.plugin.cost_usd = %v, want 0 (no sweep, no operator call to report)", got)
	}
	if got := sum(t, rd, "llm.plugin.tokens", nil); got != 0 {
		t.Errorf("llm.plugin.tokens = %v, want 0 (no sweep)", got)
	}
	if got := sum(t, rd, "llm.keepalive.cost_usd", nil); got <= 0 {
		t.Errorf("llm.keepalive.cost_usd = %v, want > 0 (the whole ping, as before the split)", got)
	}
}

// TestPing_SweepRefusedPushesNoPluginMetric: a sweep answer with unknown usage (the provider
// answered with an error, as TestLateOps_RefusedPushesNoPluginMetric checks for a detached call)
// is refused by ComputeStandalone. recordPingExtras's own observePluginSpend call must skip it,
// the same gate bookDetached applies, so llm.plugin.* stays at 0 for the refused part.
func TestPing_SweepRefusedPushesNoPluginMetric(t *testing.T) {
	mp, rd := manual(t)
	rates := pingRates(t)
	h := New(Options{Resolver: rates, Sink: NewSink(mp, rates)})
	t.Cleanup(func() { _ = h.Close() })
	h.setThreadBilling("s1", "main", accountant.BillingAPI)

	// A negative Output is implausible (engine check 8: badCall), so this op is refused -- but its
	// Input is real and nonzero, so a mutated gate that let a refused op through would still show
	// up here, unlike an op with literally no usage at all.
	sweep := accountant.Operation{ID: "sweep-answer", Kind: accountant.KindSpend, Operator: sweepOperator,
		Call: &accountant.ModelCall{Host: "api.anthropic.com", Model: "claude-sonnet-4-5",
			Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 600}, Output: -1}}}
	whole, ping := sweepWhole(), sweepPing()
	info := okInfo()
	info.Whole, info.Extra = &whole, []accountant.Operation{sweep}
	if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info); !ok {
		t.Fatal("ping refused")
	}
	h.observing.Wait()

	if got := sum(t, rd, "llm.plugin.cost_usd", map[string]string{"operator": sweepOperator}); got != 0 {
		t.Errorf("llm.plugin.cost_usd{operator=%q} = %v, want 0 (refused, unpriced)", sweepOperator, got)
	}
	if got := sum(t, rd, "llm.plugin.tokens", map[string]string{"operator": sweepOperator}); got != 0 {
		t.Errorf("llm.plugin.tokens{operator=%q} = %v, want 0 (refused, unpriced)", sweepOperator, got)
	}
}

// TestPing_SweepDryRunPushesNoPluginMetric: a dry-run sweep answer is computed but never sent
// (R12), so it counts in no ledger total; recordPingExtras's observePluginSpend call must skip it
// too, the same gate as bookDetached's (TestLateOps_DryRunPushesNoPluginMetric).
func TestPing_SweepDryRunPushesNoPluginMetric(t *testing.T) {
	mp, rd := manual(t)
	rates := pingRates(t)
	h := New(Options{Resolver: rates, Sink: NewSink(mp, rates)})
	t.Cleanup(func() { _ = h.Close() })
	h.setThreadBilling("s1", "main", accountant.BillingAPI)

	sweep := sweepExtraOp("api.anthropic.com")
	sweep.DryRun = true
	whole, ping := sweepWhole(), sweepPing()
	info := okInfo()
	info.Whole, info.Extra = &whole, []accountant.Operation{sweep}
	if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info); !ok {
		t.Fatal("ping refused")
	}
	h.observing.Wait()

	if got := sum(t, rd, "llm.plugin.cost_usd", map[string]string{"operator": sweepOperator}); got != 0 {
		t.Errorf("llm.plugin.cost_usd{operator=%q} = %v, want 0 (dry run)", sweepOperator, got)
	}
	if got := sum(t, rd, "llm.plugin.tokens", map[string]string{"operator": sweepOperator}); got != 0 {
		t.Errorf("llm.plugin.tokens{operator=%q} = %v, want 0 (dry run)", sweepOperator, got)
	}
}

// TestPing_SweepSubscriptionModePushesTokensNotDollars: on a subscription thread, the sweep's own
// dollar counter must stay at 0 (observePluginSpend's billedAPI gate), but its token counter still
// moves -- the same gate TestLateOps_SubscriptionModePushesTokensNotDollars checks for a detached
// call.
func TestPing_SweepSubscriptionModePushesTokensNotDollars(t *testing.T) {
	mp, rd := manual(t)
	rates := pingRates(t)
	h := New(Options{Resolver: rates, Sink: NewSink(mp, rates)})
	t.Cleanup(func() { _ = h.Close() })
	h.setThreadBilling("s1", "main", accountant.BillingSubscription)

	whole, ping, sweep := sweepWhole(), sweepPing(), sweepExtraOp("api.anthropic.com")
	info := okInfo()
	info.Whole, info.Extra = &whole, []accountant.Operation{sweep}
	if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, info); !ok {
		t.Fatal("ping refused")
	}
	h.observing.Wait()

	if got := sum(t, rd, "llm.plugin.cost_usd", map[string]string{"operator": sweepOperator}); got != 0 {
		t.Errorf("llm.plugin.cost_usd{operator=%q} = %v, want 0 (subscription mode, not API billing)", sweepOperator, got)
	}
	if got := sum(t, rd, "llm.plugin.tokens", map[string]string{"operator": sweepOperator}); got != 900 {
		t.Errorf("llm.plugin.tokens{operator=%q} = %v, want 900 (600 input + 300 output, regardless of billing mode)", sweepOperator, got)
	}
}
