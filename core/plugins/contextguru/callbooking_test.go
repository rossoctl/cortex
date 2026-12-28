package contextguru

import (
	"context"
	"encoding/json"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/plugins"
	"math"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	cgstore "github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The proofs of one booking path (context-guru#1844, Option B): for each kind of model call the engine
// makes, the dollars Cortex books after this change equal the dollars it booked before, or the test
// names why not.
//
// BEFORE, the transport booked each call from the wire usage: meteredDispatcher (Anthropic) and
// cgModel (OpenAI) reported one spend op {Host: request host, Model, the billed tiers}, except a call
// marked BilledElsewhere; the #2585 callback booked a marked call that no ping row booked. An op
// reported before the request's ops were sealed was an inline spend of the request (Compute); one
// reported after was a detached spend (bookDetached). Each was priced by CallUSDCurrency at its host.
//
// AFTER, the engine's record books each call (callbooking.go): CallOps gives the inline spend ops,
// and a late call is a detached spend on the later request that takes its deferred record. The same
// tiers, at the same host and model, priced by the same CallUSDCurrency.
//
// So "before" below is CallUSD of the op the transport would have reported for the same billed usage,
// and "after" is CallUSD of what the plugin now books: the inline ops it reports, and the detached ops
// it hands the accountant (lateSpendOps, the exact list finishLateCalls books).

var bookingRates = ratesOf(3e-6, 3.75e-6, 0.3e-6, 15e-6)

// wireOp is the op the old transport booking reported for a call with this usage.
func wireOp(host, model string, in, cr, cw, cw1h, out int) accountant.ModelCall {
	return accountant.ModelCall{Host: host, Model: model, Usage: accountant.CallUsage{
		Usage: accountant.Usage{Input: in, CacheRead: cr, CacheWrite: cw, CacheWrite1h: cw1h}, Output: out}}
}

func usd(t *testing.T, calls ...accountant.ModelCall) float64 {
	t.Helper()
	r := &fixedResolver{rates: bookingRates}
	var sum float64
	for i := range calls {
		v, _ := accounting.CallUSD(r, &calls[i], calls[i].Host)
		sum += v
	}
	return sum
}

// runWithCalls runs the plugin's OnRequest on pctx with the engine's run report holding calls, as the
// engine reports them, and gives the inline spend ops the plugin reported and the late calls it kept.
func runWithCalls(t *testing.T, p *ContextGuru, pctx *pipeline.Context, calls ...cgcomponents.ModelCall) (inline []accountant.ModelCall, late []accountant.Operation) {
	t.Helper()
	orig := applyBodyOpts
	applyBodyOpts = func(ctx context.Context, pipe *cgcomponents.Pipeline, st cgstore.Store, o apply.Opts) apply.Result {
		res := orig(ctx, pipe, st, o)
		run := res.Trace.Run
		if run == nil {
			run = &cgcomponents.RunReport{}
		}
		run.Components = append(run.Components, cgcomponents.Report{Component: "summarize", Calls: calls})
		res.Trace.Run = run
		return res
	}
	t.Cleanup(func() { applyBodyOpts = orig })
	invokeReq(p, pctx)
	for _, op := range pctx.ReportedOps() {
		if op.Kind == accountant.KindSpend && op.Call != nil {
			inline = append(inline, *op.Call)
		}
	}
	if st := pipeline.GetState[lateCalls](pctx, lateCallsKey); st != nil {
		late = p.lateSpendOps(pctx, st.calls)
	}
	return inline, late
}

func lateCallsOf(ops []accountant.Operation) []accountant.ModelCall {
	var out []accountant.ModelCall
	for _, op := range ops {
		out = append(out, *op.Call)
	}
	return out
}

func sameUSD(t *testing.T, name string, before, after float64) {
	t.Helper()
	if math.Abs(before-after) > 1e-12 {
		t.Errorf("%s: before $%.9f, after $%.9f", name, before, after)
	}
}

func TestOneBookingPath_DollarsBeforeAndAfter(t *testing.T) {
	const host, model = "gw", "claude-sonnet-5"
	call := func(reason string, billedElsewhere bool, in, cr, cw, out int64) cgcomponents.ModelCall {
		return cgcomponents.ModelCall{Component: "summarize", Model: model, ID: "call:" + reason,
			ParentRequestID: "r0", Reason: reason, BilledElsewhere: billedElsewhere,
			PromptTokens: in, CacheRead: cr, CacheWrite: cw, CompletionTokens: out}
	}
	cases := []struct {
		name string
		c    cgcomponents.ModelCall
		// before is what the transport booked; wantInline/wantLate where the plugin books it now.
		before               float64
		wantInline, wantLate int
	}{
		{name: "inline summary", c: call(cgcomponents.ReasonInline, false, 1200, 40_000, 0, 300),
			before: usd(t, wireOp(host, model, 1200, 40_000, 0, 0, 300)), wantInline: 1},
		// Before: it returned before the request settled, so the transport booked it as an inline spend
		// of THIS request. After: the engine records it as late (reason deferred), and the next request
		// of the session books it as a detached spend. Same dollars, booked one request later.
		{name: "background summary that returns before settlement", c: call(cgcomponents.ReasonDeferred, false, 900, 30_000, 2_000, 250),
			before: usd(t, wireOp(host, model, 900, 30_000, 2_000, 0, 250)), wantLate: 1},
		{name: "detached summary", c: call(cgcomponents.ReasonDeferred, false, 700, 0, 20_000, 200),
			before: usd(t, wireOp(host, model, 700, 0, 20_000, 0, 200)), wantLate: 1},
		// The keeper books a committed substitute on the ping it replaced. Before: the transport skipped
		// it (BilledElsewhere). After: no op and no detached row; its call event has no cost.
		{name: "committed substitute", c: call(cgcomponents.ReasonSubstitute, true, 0, 0, 0, 0), before: 0},
		// Before: the #2585 callback booked it on its own (a late op, so a detached spend). After: a late
		// call with reason substitute, not BilledElsewhere, booked as a detached spend.
		{name: "uncommitted substitute", c: call(cgcomponents.ReasonSubstitute, false, 5, 48_000, 0, 120),
			before: usd(t, wireOp(host, model, 5, 48_000, 0, 0, 120)), wantLate: 1},
		// A sweep question that renewed the cache is booked by the keeper on the ping (KeepAliveEntries,
		// the sweep op); its call is BilledElsewhere. Before and after: nothing else books it.
		{name: "sweep question", c: func() cgcomponents.ModelCall {
			c := call(cgcomponents.ReasonSubstitute, true, 0, 0, 0, 0)
			c.Component = "extract_llm_sweep"
			return c
		}(), before: 0},
		// A failed call that billed nothing. Before: cgModel booked a spend of unknown cost ($0, the
		// accountant marks it unpriced); meteredDispatcher booked nothing. After: no op; its call event
		// says it failed. $0 both ways.
		{name: "failed call with zero billing", c: func() cgcomponents.ModelCall {
			c := call(cgcomponents.ReasonDeferred, false, 0, 0, 0, 0)
			c.Status = 400
			return c
		}(), before: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := configured(t, `{`+offline+`}}`)
			pctx := anthropicPctx(host, pipeline.AgentRoleMain)
			pctx.SessionID = "s1"
			pctx.StartedAt = time.Unix(1_700_000_000, 0)
			inline, late := runWithCalls(t, p, pctx, tc.c)
			if len(inline) != tc.wantInline || len(late) != tc.wantLate {
				t.Fatalf("inline ops %d, late ops %d; want %d, %d", len(inline), len(late), tc.wantInline, tc.wantLate)
			}
			sameUSD(t, tc.name, tc.before, usd(t, inline...)+usd(t, lateCallsOf(late)...))
		})
	}
}

// Through the built pipeline (inference-parser and context-guru, a real accounting.Host and a real
// events.Emitter, the hooks a listener calls): a request whose run made one inline summary and took
// one late (detached) summary from the session's record
//
//   - carries the inline call in acct.ops, with its call facts (acct.ops[].call.id);
//   - sends exactly one accountant.call for the late call, and none for the inline one;
//   - books the late call once as a detached spend, at the dollars of its billed tiers.
//
// A second request whose run took no late call sends no call event and books no detached spend.
func TestOneBookingPath_ThroughThePipeline(t *testing.T) {
	r := &fixedResolver{rates: bookingRates}
	h := accounting.New(accounting.Options{Resolver: r})
	t.Cleanup(func() { _ = h.Close() })
	booked := make(chan accounting.DetachedSpend, 4)
	t.Cleanup(h.AddDetachedSpendListener(func(d accounting.DetachedSpend) { booked <- d }))
	// The production names, so call.reason keeps its value (cgevents.CallReasonValues).
	emitter, logger := testEventsEmitter(t, events.WithNames(cgevents.Names()))
	pipe, err := plugins.BuildWithDeps([]config.PluginEntry{
		{Name: "inference-parser"},
		{Name: "context-guru", Config: json.RawMessage(`{}`)},
	}, plugins.Deps{Accounting: h, Events: emitter})
	if err != nil {
		t.Fatalf("BuildWithDeps: %v", err)
	}
	ctx := context.Background()
	if err := pipe.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer pipe.Stop(ctx)

	inline := cgcomponents.ModelCall{Component: "summarize", Model: "claude-sonnet-5", ID: "call:inline-1",
		Reason: cgcomponents.ReasonInline, PromptTokens: 1200, CacheRead: 40_000, CompletionTokens: 300}
	late := cgcomponents.ModelCall{Component: "cache_aware_summarizer", Model: "claude-sonnet-5", ID: "call:late-1",
		ParentRequestID: "r0", Reason: cgcomponents.ReasonDeferred, PromptTokens: 700, CacheWrite: 20_000, CompletionTokens: 200}
	first := true
	orig := applyBodyOpts
	applyBodyOpts = func(ctx context.Context, p *cgcomponents.Pipeline, st cgstore.Store, o apply.Opts) apply.Result {
		res := orig(ctx, p, st, o)
		if first {
			first = false
			run := res.Trace.Run
			if run == nil {
				run = &cgcomponents.RunReport{}
			}
			// The same late call twice in one run: it is still one event and one booking.
			run.Components = append(run.Components, cgcomponents.Report{Component: "summarize",
				Calls: []cgcomponents.ModelCall{inline, late, late}})
			res.Trace.Run = run
		}
		return res
	}
	t.Cleanup(func() { applyBodyOpts = orig })

	runFinishedAnthropicRequest(t, pipe, "s-calls")
	d := <-booked
	wantUSD := usd(t, wireOp("api.anthropic.com", "claude-sonnet-5", 700, 0, 20_000, 0, 200))
	if got := float64(d.Figures.PluginSpendMicros+d.Figures.PluginSpendUnknownMicros) / 1e6; math.Abs(got-wantUSD) > 1e-6 {
		t.Errorf("detached spend = $%.6f, want $%.6f", got, wantUSD)
	}
	runFinishedAnthropicRequest(t, pipe, "s-calls")

	var callEvents, requests int
	var sawCallID bool
	for _, rec := range logger.records {
		switch rec.EventName() {
		case "accountant.call":
			callEvents++
			if v, ok := attrValue(rec, "call.reason"); !ok || v.AsString() != "deferred" {
				t.Errorf("call.reason = %v, want deferred", v)
			}
		case "accountant.request":
			requests++
			if raw, ok := attrValue(rec, "acct.ops"); ok {
				var ops []map[string]any
				_ = json.Unmarshal([]byte(raw.AsString()), &ops)
				for _, op := range ops {
					if c, ok := op["call"].(map[string]any); ok && c["id"] != nil {
						sawCallID = true
					}
				}
			}
		}
	}
	if callEvents != 1 {
		t.Errorf("accountant.call events = %d, want 1 (the late call, once)", callEvents)
	}
	if requests != 2 {
		t.Errorf("accountant.request events = %d, want 2", requests)
	}
	if !sawCallID {
		t.Error("no acct.ops entry has call.id: the inline call's facts did not reach the request event")
	}
	select {
	case d := <-booked:
		t.Errorf("a second detached spend was booked: %+v", d)
	default:
	}
}

// With the events export off, the late call is still booked in the ledger, and no event is sent.
func TestOneBookingPath_LateCallWithEventsOff(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctx.SessionID = "s1"
	late := cgcomponents.ModelCall{Component: "summarize", Model: "claude-sonnet-5", ID: "call:l",
		Reason: cgcomponents.ReasonDeferred, PromptTokens: 10, CompletionTokens: 1}
	_, ops := runWithCalls(t, p, pctx, late)
	if len(ops) != 1 {
		t.Fatalf("late ops = %d, want 1", len(ops))
	}
	p.finishLateCalls(pctx) // p.events is nil: no panic, nothing sent
	if st := pipeline.GetState[lateCalls](pctx, lateCallsKey); st != nil {
		t.Error("the late calls are still kept after finishLateCalls: a second OnFinish would book them again")
	}
}
