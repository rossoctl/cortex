package contextguru

import (
	"context"
	"encoding/json"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/cortex/core/accounting/eventsexport"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/plugins"
	"go.opentelemetry.io/otel/log"
	"math"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	cgstore "github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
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
// it hands the accountant (lateSpendOps, the exact list finishRunCalls books).

var bookingRates = ratesOf(3e-6, 3.75e-6, 0.3e-6, 15e-6)

// configuredResolver answers every model with bookingRates as a configured rate. fixedResolver says
// ProvNone, which the ledger reads as unpriced ($0), so a proof with it compares 0 with 0.
type configuredResolver struct{}

func (configuredResolver) Resolve(string, string, int) (pricing.Rates, pricing.Provenance) {
	return bookingRates, pricing.ProvConfigured
}
func (configuredResolver) CurrencyFor(string, string) string { return "USD" }

// wireOp is the op the old transport booking reported for a call with this usage.
func wireOp(host, model string, in, cr, cw, cw1h, out int) accountant.ModelCall {
	return accountant.ModelCall{Host: host, Model: model, Usage: accountant.CallUsage{
		Usage: accountant.Usage{Input: in, CacheRead: cr, CacheWrite: cw, CacheWrite1h: cw1h}, Output: out}}
}

func usd(t *testing.T, calls ...accountant.ModelCall) float64 {
	t.Helper()
	r := configuredResolver{}
	var sum float64
	for i := range calls {
		v, _ := accounting.CallUSD(r, &calls[i], calls[i].Host)
		if v == 0 && calls[i].Usage != (accountant.CallUsage{}) {
			t.Fatalf("CallUSD priced a billed call at $0: the proof would compare 0 with 0")
		}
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
	if st := pipeline.GetState[runCalls](pctx, runCallsKey); st != nil {
		late = p.lateSpendOps(pctx, accrec.RunModelCalls(st.run))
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

// callHarness is the built pipeline (inference-parser and context-guru, a real accounting.Host with
// rates, a real events.Emitter with the production options, the hooks a listener calls), with the
// engine's run report under the test's control (inject) and every detached spend the host books
// (booked).
type callHarness struct {
	pipe    *pipeline.Pipeline
	cg      *ContextGuru
	logger  *recordingLogger
	emitter *events.Emitter
	booked  chan accounting.DetachedSpend
	// inject, when set, edits the run report of the next request; it gets the engine's ctx.
	inject func(ctx context.Context, run *cgcomponents.RunReport)
}

func newCallHarness(t *testing.T) *callHarness {
	t.Helper()
	return newCallHarnessWith(t, `{}`)
}

// newCallHarnessWith is newCallHarness with cfg as the context-guru plugin's config.
func newCallHarnessWith(t *testing.T, cfg string) *callHarness {
	t.Helper()
	h := accounting.New(accounting.Options{Resolver: configuredResolver{}})
	t.Cleanup(func() { _ = h.Close() })
	ch := &callHarness{booked: make(chan accounting.DetachedSpend, 8)}
	t.Cleanup(h.AddDetachedSpendListener(func(d accounting.DetachedSpend) { ch.booked <- d }))
	// The production options: the names keep call.reason, a keep-alive is an accountant.call, and
	// cgevents.ThreadKindExtra() declares x.thread_kind (core/plugins/all.ContextGuruEventOptions,
	// context-guru#1916) so a test below can assert on it; EmitterOptions alone does not declare
	// it (only the tag-gated all.ContextGuruEventOptions does, in production).
	opts := append(eventsexport.EmitterOptions(cgevents.Names(), true), cgevents.ThreadKindExtra())
	emitter, logger := testEventsEmitter(t, opts...)
	ch.logger, ch.emitter = logger, emitter
	pipe, err := plugins.BuildWithDeps([]config.PluginEntry{
		{Name: "inference-parser"},
		{Name: "context-guru", Config: json.RawMessage(cfg)},
	}, plugins.Deps{Accounting: h, Events: emitter})
	if err != nil {
		t.Fatalf("BuildWithDeps: %v", err)
	}
	for _, pl := range pipe.Plugins() {
		if g, ok := unwrapConfigured(pl).(*ContextGuru); ok {
			ch.cg = g
		}
	}
	if ch.cg == nil {
		t.Fatal("context-guru not found in the built pipeline")
	}
	ch.cg.SetPricingResolver(configuredResolver{})
	ch.pipe = pipe
	if err := pipe.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { pipe.Stop(context.Background()) })
	orig := applyBodyOpts
	applyBodyOpts = func(ctx context.Context, p *cgcomponents.Pipeline, st cgstore.Store, o apply.Opts) apply.Result {
		res := orig(ctx, p, st, o)
		if f := ch.inject; f != nil {
			ch.inject = nil
			if res.Trace.Run == nil {
				res.Trace.Run = &cgcomponents.RunReport{}
			}
			f(ctx, res.Trace.Run)
		}
		return res
	}
	t.Cleanup(func() { applyBodyOpts = orig })
	return ch
}

// withCalls makes the next request's run report hold calls.
func (ch *callHarness) withCalls(calls ...cgcomponents.ModelCall) {
	ch.inject = func(_ context.Context, run *cgcomponents.RunReport) {
		run.Components = append(run.Components, cgcomponents.Report{Component: "summarize", Calls: calls})
	}
}

// events gives the records of name the emitter got.
func (ch *callHarness) events(name string) []log.Record {
	var out []log.Record
	for _, r := range ch.logger.records {
		if r.EventName() == name {
			out = append(out, r)
		}
	}
	return out
}

func strOf(r log.Record, key string) string {
	v, _ := attrValue(r, key)
	return v.AsString()
}

// opCalls gives the acct.ops[].call maps of a request record.
func opCalls(t *testing.T, r log.Record) []map[string]any {
	t.Helper()
	raw, ok := attrValue(r, "acct.ops")
	if !ok {
		return nil
	}
	var ops []map[string]any
	if err := json.Unmarshal([]byte(raw.AsString()), &ops); err != nil {
		t.Fatalf("acct.ops: %v", err)
	}
	var out []map[string]any
	for _, op := range ops {
		if c, ok := op["call"].(map[string]any); ok {
			out = append(out, c)
		}
	}
	return out
}

var (
	inlineSummary = cgcomponents.ModelCall{Component: "summarize", Model: "claude-sonnet-5", ID: "call:inline-1",
		Reason: cgcomponents.ReasonInline, PromptTokens: 1200, CacheRead: 40_000, CompletionTokens: 300}
	lateSummary = cgcomponents.ModelCall{Component: "cache_aware_summarizer", Model: "claude-sonnet-5", ID: "call:late-1",
		ParentRequestID: "r0", Reason: cgcomponents.ReasonDeferred, PromptTokens: 700, CacheWrite: 20_000, CompletionTokens: 200}
)

// A late call that no hook booked (it reached a later request's Report.Calls) is booked once there:
// one detached spend and one accountant.call. The inline call is a spend op with its facts and its own
// event. A second request books nothing more.
func TestOneBookingPath_ThroughThePipeline(t *testing.T) {
	ch := newCallHarness(t)
	ch.withCalls(inlineSummary, lateSummary, lateSummary) // the same late call twice in one run
	runFinishedAnthropicRequest(t, ch.pipe, "s-calls")
	d := <-ch.booked
	wantUSD := usd(t, wireOp("api.anthropic.com", "claude-sonnet-5", 700, 0, 20_000, 0, 200))
	if got := float64(d.Figures.PluginSpendMicros+d.Figures.PluginSpendUnknownMicros) / 1e6; math.Abs(got-wantUSD) > 1e-6 {
		t.Errorf("detached spend = $%.6f, want $%.6f", got, wantUSD)
	}
	runFinishedAnthropicRequest(t, ch.pipe, "s-calls")

	reasons := map[string]int{}
	for _, r := range ch.events("accountant.call") {
		reasons[strOf(r, "call.reason")]++
	}
	if reasons["inline"] != 1 || reasons["deferred"] != 1 || len(reasons) != 2 {
		t.Errorf("call events by reason = %v, want inline 1, deferred 1", reasons)
	}
	reqs := ch.events("accountant.request")
	if len(reqs) != 2 {
		t.Fatalf("accountant.request events = %d, want 2", len(reqs))
	}
	if calls := opCalls(t, reqs[0]); len(calls) != 1 || calls[0]["id"] == nil {
		t.Errorf("first request acct.ops calls = %v, want the inline call with its id", calls)
	}
	select {
	case d := <-ch.booked:
		t.Errorf("a second detached spend was booked: %+v", d)
	default:
	}
}

// The single send path (§6.15.2): every call.id has exactly one accountant.call, whether the event came
// from the record hook or from the run at request end, and every spend has the event of its call. The
// calls: 1 inline call, 1 late call booked by the hook (it comes back EventSent and SpendBooked on the next run), 1 late
// call that no hook booked (it reaches a run from an earlier record), 1 late call that failed and billed
// nothing, and 1 keep-alive (its event has no call.id).
func TestOneBookingPath_EachCallIDOnce(t *testing.T) {
	ch := newCallHarness(t)
	unhooked := lateSummary
	unhooked.ID = "call:late-unhooked"
	failed := cgcomponents.ModelCall{Component: "cache_aware_summarizer", Model: "claude-sonnet-5", ID: "call:failed",
		Reason: cgcomponents.ReasonDeferred, Status: 529}
	ch.inject = func(ctx context.Context, run *cgcomponents.RunReport) {
		run.Components = append(run.Components, cgcomponents.Report{Component: "summarize",
			Calls: []cgcomponents.ModelCall{inlineSummary, unhooked}})
		// The library writes the late call's record and calls the hook, on the call's goroutine.
		hook, books := cgcomponents.CallRecordHookFrom(ctx)
		// Cortex's hook books both the event and the ledger spend.
		if books != (cgcomponents.CallBooking{Event: true, Spend: true}) {
			t.Errorf("hook books %+v, want both the event and the spend", books)
		}
		cgcomponents.RunCallRecordHook(hook, "s-once", lateSummary)
		cgcomponents.RunCallRecordHook(hook, "s-once", failed)
	}
	runFinishedAnthropicRequest(t, ch.pipe, "s-once")
	// Two detached spends: the hooked late call and the unhooked one (in either order). The failed
	// call billed nothing, so it has no spend.
	<-ch.booked
	<-ch.booked
	// The next request takes the record: both hooked calls are EventSent and SpendBooked, so nothing is booked or sent again.
	again, againFailed := lateSummary, failed
	again.EventSent, again.SpendBooked = true, true
	againFailed.EventSent, againFailed.SpendBooked = true, true
	ch.withCalls(again, againFailed)
	runFinishedAnthropicRequest(t, ch.pipe, "s-once")
	ch.cg.pingEmitter(finishedPctx(200, pipeline.AgentRoleMain), "s-once").(cgcomponents.KeepAliveEmitter).KeepAlivePing(
		cgcomponents.KeepAliveReport{Session: "s-once", Model: "claude-sonnet-5", CacheRead: 48_000, Output: 1,
			Status: 200, TS: time.Now().UnixMilli(), Window: time.Now(), Pings: 1, DurationMs: 100, CostUSD: 0.01, Currency: "USD"})

	ids := map[string]int{}
	outcomes := map[string]int{}
	var keepalives int
	for _, r := range ch.events("accountant.call") {
		if strOf(r, "call.reason") == "keepalive" {
			keepalives++
			if _, ok := attrValue(r, "call.id"); ok {
				t.Error("the keep-alive event has a call.id")
			}
			continue
		}
		ids[strOf(r, "call.id")]++
		outcomes[strOf(r, "call.outcome")]++
	}
	if keepalives != 1 || len(ids) != 4 {
		t.Fatalf("call events: %d keep-alive, ids %v; want 1 and 4 ids", keepalives, ids)
	}
	for id, n := range ids {
		if n != 1 {
			t.Errorf("call.id %s appears %d times, want 1", id, n)
		}
	}
	if outcomes["failed"] != 1 {
		t.Errorf("call outcomes = %v, want 1 failed", outcomes)
	}
	var opIDs []string
	for _, r := range ch.events("accountant.request") {
		for _, c := range opCalls(t, r) {
			id, _ := c["id"].(string)
			opIDs = append(opIDs, id)
		}
	}
	// The inline call's spend op names an event. The two late spends are detached (ledger), and each has
	// its event above (ids holds the two late billed calls).
	if len(opIDs) != 1 || ids[opIDs[0]] != 1 {
		t.Errorf("acct.ops call ids %v, want exactly the inline call's event id", opIDs)
	}
	select {
	case d := <-ch.booked:
		t.Errorf("a late call was booked twice: %+v", d)
	default:
	}
}

// The sweep question is always a late call (context-guru books it through its deferred record). When it
// renewed the cache it is BilledElsewhere: the keeper books its cost on the ping, so it gets no spend and
// (context-guru v0.7.27, accrec #1878/#1844) no call event either -- the ping it replaced already has the
// one event for it. Otherwise (reason substitute or deferred) it gets one late spend and one event with
// its cost. Each case is booked once, through the record hook.
func TestOneBookingPath_SweepQuestionBookedOnce(t *testing.T) {
	sweep := func(id, reason string, billedElsewhere bool) cgcomponents.ModelCall {
		c := cgcomponents.ModelCall{Component: "extract_llm_sweep", Model: "claude-sonnet-5", ID: id,
			Reason: reason, BilledElsewhere: billedElsewhere}
		if !billedElsewhere {
			c.PromptTokens, c.CacheRead, c.CompletionTokens = 50, 48_000, 40
		}
		return c
	}
	cases := []struct {
		name      string
		c         cgcomponents.ModelCall
		wantSpend bool
	}{
		{"renewed the cache (billed on the ping)", sweep("call:sweep-be", cgcomponents.ReasonSubstitute, true), false},
		{"substitute that did not replace the ping", sweep("call:sweep-sub", cgcomponents.ReasonSubstitute, false), true},
		{"deferred", sweep("call:sweep-def", cgcomponents.ReasonDeferred, false), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newCallHarness(t)
			ch.inject = func(ctx context.Context, _ *cgcomponents.RunReport) {
				hook, _ := cgcomponents.CallRecordHookFrom(ctx)
				cgcomponents.RunCallRecordHook(hook, "s-sweep", tc.c)
			}
			runFinishedAnthropicRequest(t, ch.pipe, "s-sweep")
			if tc.wantSpend {
				d := <-ch.booked
				want := usd(t, wireOp("api.anthropic.com", "claude-sonnet-5", 50, 48_000, 0, 0, 40))
				if got := float64(d.Figures.PluginSpendMicros+d.Figures.PluginSpendUnknownMicros) / 1e6; math.Abs(got-want) > 1e-6 {
					t.Errorf("sweep spend = $%.6f, want $%.6f", got, want)
				}
			}
			// The record reaches the next request marked EventSent and SpendBooked: nothing more.
			again := tc.c
			again.EventSent, again.SpendBooked = true, true
			ch.withCalls(again)
			runFinishedAnthropicRequest(t, ch.pipe, "s-sweep")
			evs := ch.events("accountant.call")
			// A BilledElsewhere call gets no event at all (#1878): the ping it replaced already has the
			// one event for it. Every other case gets exactly one, from the first run.
			wantEvents := 1
			if tc.c.BilledElsewhere {
				wantEvents = 0
			}
			if len(evs) != wantEvents {
				t.Fatalf("call events = %d, want %d", len(evs), wantEvents)
			}
			if wantEvents == 1 {
				if _, hasCost := attrValue(evs[0], "call.cost"); hasCost != tc.wantSpend {
					t.Errorf("call.cost present = %v, want %v", hasCost, tc.wantSpend)
				}
			}
			select {
			case d := <-ch.booked:
				t.Errorf("an extra spend was booked: %+v", d)
			default:
			}
		})
	}
}

// reportOps names the rewrite that applied an earlier call's result (accrec.NameAppliedOps): the op gets
// the id cg:applied:<ChangeID>, and the stash maps it to the call, for acct.ops[].applied_call. A dry-run
// rewrite (the write did not reach the wire) names no call.
func TestReportOps_NamesTheAppliedRewrite(t *testing.T) {
	run := &cgcomponents.RunReport{Components: []cgcomponents.Report{{Component: "cache_aware_summarizer",
		AppliedCall: "call:r0:cache_aware_summarizer:x-1",
		Changes:     []cgcomponents.Change{{Idx: 2, Splice: &cgcomponents.Splice{At: 2, Removed: 5, Inserted: 1}}}}}}
	var change string
	for c := range apply.AppliedCallsByChange(*run) {
		change = c
	}
	if change == "" {
		t.Fatal("the run report names no applied change")
	}
	for _, dry := range []bool{false, true} {
		pctx := inferencePctx("/v1/messages", nil)
		pctx.SetCurrentPlugin(pluginName, pipeline.InvocationPhaseRequest)
		reportOps(pctx, run, []accountant.Operation{{Kind: accountant.KindRewrite, ChangeID: change}}, dry)
		pctx.ClearCurrentPlugin()
		ops := pctx.ReportedOps()
		applied := accounting.AppliedCalls(pctx)
		if dry {
			if len(applied) != 0 || ops[0].ID != "" {
				t.Errorf("dry run: op id %q, applied %v; want none", ops[0].ID, applied)
			}
			continue
		}
		if want := accrec.AppliedCallPrefix + change; len(ops) != 1 || ops[0].ID != want {
			t.Fatalf("ops = %+v, want one op with id %s", ops, want)
		}
		if applied[ops[0].ID] != "call:r0:cache_aware_summarizer:x-1" {
			t.Errorf("applied = %v, want the op mapped to the call", applied)
		}
	}
}

// A call with no ID: the op id and the event id are the same (components.CallIDOf), so
// acct.ops[].call.id equals the event's call.id.
func TestOneBookingPath_EmptyIDJoins(t *testing.T) {
	ch := newCallHarness(t)
	c := inlineSummary
	c.ID = ""
	ch.withCalls(c)
	runFinishedAnthropicRequest(t, ch.pipe, "s-noid")
	evs := ch.events("accountant.call")
	if len(evs) != 1 {
		t.Fatalf("call events = %d, want 1", len(evs))
	}
	calls := opCalls(t, ch.events("accountant.request")[0])
	if len(calls) != 1 {
		t.Fatalf("acct.ops calls = %d, want 1", len(calls))
	}
	if got, want := calls[0]["id"], strOf(evs[0], "call.id"); got != want || want == "" {
		t.Errorf("acct.ops[].call.id = %v, call event call.id = %q; want equal", got, want)
	}
}

// The ledger and the event price a call the same: the inline op's figure (what Compute books, CallUSD
// at the op's host) equals acct.ops[].call.cost and the event's call.cost, and the late call's detached
// spend equals its event's call.cost, to the cent.
func TestOneBookingPath_LedgerEqualsCallCost(t *testing.T) {
	ch := newCallHarness(t)
	ch.withCalls(inlineSummary, lateSummary)
	runFinishedAnthropicRequest(t, ch.pipe, "s-cost")
	d := <-ch.booked
	ledgerLate := float64(d.Figures.PluginSpendMicros+d.Figures.PluginSpendUnknownMicros) / 1e6
	ledgerInline := usd(t, wireOp("api.anthropic.com", "claude-sonnet-5", 1200, 40_000, 0, 0, 300))
	cost := map[string]float64{}
	for _, r := range ch.events("accountant.call") {
		v, ok := attrValue(r, "call.cost")
		if !ok {
			t.Fatalf("call event %s has no call.cost", strOf(r, "call.reason"))
		}
		cost[strOf(r, "call.reason")] = v.AsFloat64()
	}
	cents := func(v float64) int64 { return int64(math.Round(v * 100)) }
	if cents(cost["inline"]) != cents(ledgerInline) {
		t.Errorf("inline: call.cost $%.6f, ledger $%.6f", cost["inline"], ledgerInline)
	}
	if cents(cost["deferred"]) != cents(ledgerLate) {
		t.Errorf("late: call.cost $%.6f, ledger $%.6f", cost["deferred"], ledgerLate)
	}
	calls := opCalls(t, ch.events("accountant.request")[0])
	if len(calls) != 1 {
		t.Fatalf("acct.ops calls = %d, want 1", len(calls))
	}
	if c, _ := calls[0]["cost"].(float64); cents(c) != cents(ledgerInline) {
		t.Errorf("acct.ops[].call.cost $%.6f, ledger $%.6f", c, ledgerInline)
	}
	t.Logf("inline: ledger $%.9f, call.cost $%.9f; late: ledger $%.9f, call.cost $%.9f",
		ledgerInline, cost["inline"], ledgerLate, cost["deferred"])
}

// A request whose body the engine does not change still reports its call ops: bookRunCalls runs from
// the Account hook on every request, not only inside reportOps (which runs only when the body changed).
func TestOneBookingPath_UnchangedBodyStillReportsCallOps(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctx.Body = []byte(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}]}`)
	pctx.SessionID = "s1"
	before := append([]byte(nil), pctx.Body...)
	inline, _ := runWithCalls(t, p, pctx, inlineSummary)
	if string(pctx.Body) != string(before) {
		t.Fatalf("the engine changed the body: this test needs a request it leaves alone:\n%s\n%s", before, pctx.Body)
	}
	if len(inline) != 1 {
		t.Fatalf("inline call ops = %d, want 1 on an unchanged body", len(inline))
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
	p.finishRunCalls(pctx) // p.events is nil: no panic, nothing sent
	if st := pipeline.GetState[runCalls](pctx, runCallsKey); st != nil {
		t.Error("the run is still kept after finishRunCalls: a second OnFinish would book it again")
	}
}

// refAttr emits one reference accountant.call through the harness's emitter and gives its attribute key:
// the hashed form of a value, as the emitter writes it. The record is removed again.
func (ch *callHarness) refAttr(t *testing.T, c events.Call, key string) string {
	t.Helper()
	n := len(ch.logger.records)
	ch.emitter.Call(c)
	if len(ch.logger.records) != n+1 {
		t.Fatalf("the reference call was not emitted")
	}
	v := strOf(ch.logger.records[n], key)
	ch.logger.records = ch.logger.records[:n]
	if v == "" {
		t.Fatalf("the reference call has no %s", key)
	}
	return v
}

// A late call carries the engine's thread id (ModelCall.ParentThread). Its accountant.call names the
// thread Cortex's request events name (LateCallIn.ThreadOf = accountingThreadOf): the primary thread ""
// is "main", a header-named agent's "a:<id>" is "<id>", and any other engine thread keeps its id. Both
// send paths are checked: the record hook, and request end for a late call that no hook sent.
func TestOneBookingPath_LateCallThreadIsTheAccountingThread(t *testing.T) {
	ch := newCallHarness(t)
	late := func(id, thread string) cgcomponents.ModelCall {
		c := lateSummary
		c.ID, c.ParentThread = id, thread
		return c
	}
	ch.inject = func(ctx context.Context, run *cgcomponents.RunReport) {
		hook, _ := cgcomponents.CallRecordHookFrom(ctx)
		cgcomponents.RunCallRecordHook(hook, "s-thread", late("call:primary", ""))
		cgcomponents.RunCallRecordHook(hook, "s-thread", late("call:agent", "a:agent7"))
		cgcomponents.RunCallRecordHook(hook, "s-thread", late("call:prefix", "p:abc123"))
		// One that no hook sent: request end sends it.
		run.Components = append(run.Components, cgcomponents.Report{Component: "cache_aware_summarizer",
			Calls: []cgcomponents.ModelCall{late("call:agent-unhooked", "a:agent8")}})
	}
	runFinishedAnthropicRequest(t, ch.pipe, "s-thread")
	for range 4 {
		<-ch.booked
	}
	ref := func(thread string) string {
		return ch.refAttr(t, events.Call{Session: "ref", Thread: accountant.Thread{ID: thread}, ID: "ref"}, "thread.id")
	}
	want := map[string]string{
		"call:primary":        "main",
		"call:agent":          ref("agent7"),
		"call:prefix":         ref("p:abc123"),
		"call:agent-unhooked": ref("agent8"),
	}
	if want["call:agent"] == ref("a:agent7") {
		t.Fatal("the hash of a:agent7 equals the hash of agent7: the test would prove nothing")
	}
	byID := map[string]string{}
	for id := range want {
		byID[ch.refAttr(t, events.Call{Session: "ref", Thread: accountant.Thread{ID: "x"}, ID: id}, "call.id")] = id
	}
	got := map[string]string{}
	for _, r := range ch.events("accountant.call") {
		if id, ok := byID[strOf(r, "call.id")]; ok {
			got[id] = strOf(r, "thread.id")
		}
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: thread.id = %q, want %q", id, got[id], w)
		}
	}
}

// x.thread_kind (context-guru#1916): each of the same 4 calls above carries it too, classified
// from its OWN engine thread id (call.ParentThread), whether the record hook sends the event
// (callRecordHook) or request end does (finishRunCalls) -- the same 2 call sites
// TestOneBookingPath_LateCallThreadIsTheAccountingThread exercises for thread.id.
func TestOneBookingPath_CallEventsCarryThreadKind(t *testing.T) {
	ch := newCallHarness(t)
	late := func(id, thread string) cgcomponents.ModelCall {
		c := lateSummary
		c.ID, c.ParentThread = id, thread
		return c
	}
	ch.inject = func(ctx context.Context, run *cgcomponents.RunReport) {
		hook, _ := cgcomponents.CallRecordHookFrom(ctx)
		cgcomponents.RunCallRecordHook(hook, "s-thread-kind", late("call:primary", ""))
		cgcomponents.RunCallRecordHook(hook, "s-thread-kind", late("call:agent", "a:agent7"))
		cgcomponents.RunCallRecordHook(hook, "s-thread-kind", late("call:prefix", "p:abc123"))
		// One that no hook sent: request end sends it.
		run.Components = append(run.Components, cgcomponents.Report{Component: "cache_aware_summarizer",
			Calls: []cgcomponents.ModelCall{late("call:agent-unhooked", "a:agent8")}})
	}
	runFinishedAnthropicRequest(t, ch.pipe, "s-thread-kind")
	for range 4 {
		<-ch.booked
	}
	want := map[string]string{
		"call:primary":        "main",
		"call:agent":          "agent",
		"call:prefix":         "prefix",
		"call:agent-unhooked": "agent",
	}
	byID := map[string]string{}
	for id := range want {
		byID[ch.refAttr(t, events.Call{Session: "ref", Thread: accountant.Thread{ID: "x"}, ID: id}, "call.id")] = id
	}
	got := map[string]string{}
	for _, r := range ch.events("accountant.call") {
		if id, ok := byID[strOf(r, "call.id")]; ok {
			got[id] = strOf(r, "x.cortex.thread_kind")
		}
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: x.cortex.thread_kind = %q, want %q", id, got[id], w)
		}
	}
}

// A late call the record hook books must land in the ledger on the request's own accounting thread,
// the same thread request end's late calls use -- even when the hook fires after that thread is known
// (the realistic case: a background call that outlives the request). Review finding on PR #2617: the
// hook's LateOps handler was captured eagerly in OnRequest, before reportResult (the Account hook)
// named the thread with pctx.SetAccountingThread -- so a hooked call on a prefix-continuity thread
// ("p:<id>") was booked on "main" in the ledger, while its own accountant.call event, and an unhooked
// late call of the same request, correctly carried "p:<id>". Here the engine's own Trace.Thread is
// stubbed directly (bypassing the real engine, which would not resolve a prefix thread for a single
// fresh session), and the hook is called only after the whole request -- Account included -- has run.
func TestOneBookingPath_HookedLateCallBooksTheAccountingThread(t *testing.T) {
	ch := newCallHarness(t)
	var hook cgcomponents.CallRecordHook
	orig := applyBodyOpts
	applyBodyOpts = func(ctx context.Context, _ *cgcomponents.Pipeline, _ cgstore.Store, o apply.Opts) apply.Result {
		hook, _ = cgcomponents.CallRecordHookFrom(ctx)
		return apply.Result{
			Body:    o.Body,
			Changed: false,
			Trace: apply.Trace{
				Session:        o.Session,
				ThreadResolved: true,
				Thread:         thread.Result{ID: "p:abc123", Source: thread.SourcePrefix},
			},
		}
	}
	t.Cleanup(func() { applyBodyOpts = orig })

	runFinishedAnthropicRequest(t, ch.pipe, "s-late")
	if hook == nil {
		t.Fatal("no call-record hook was registered: the accountant was not wired to this request")
	}

	// The late call finishes after OnFinish ran: by now the request's accounting thread is settled.
	late := lateSummary
	late.ID = "call:hooked-late"
	cgcomponents.RunCallRecordHook(hook, "s-late", late)

	d := <-ch.booked
	if d.Thread != "p:abc123" {
		t.Errorf("hooked late call: DetachedSpend.Thread = %q, want p:abc123 (the request's accounting thread)", d.Thread)
	}
}

// early (callRecordHook's eager LateOps handler) must book on the request's own resolved thread,
// not the default rule, even when the hook fires before Account -- the common case, not only
// Prepare's fail-open panic path: a plain detached call can return, and have its hook fire, while
// Account has not run yet. OnRequest's own resolveThread (plugin.go, before callRecordHook is
// called) already knows the thread by then. CodeRabbit review on PR #2617: before the fix, a hook
// firing this early took early on the default rule ("main" on a prefix-continuity thread), not the
// "p:<id>" its own accountant.call event (which maps call.ParentThread on its own, regardless of
// pctx) correctly named.
//
// This calls callRecordHook directly, with the thread resolveThread would have found already set
// on pctx (reqThreadStateKey) -- exactly OnRequest's own order, without needing the full pipeline
// or a real prefix-continuity session to produce one.
func TestOneBookingPath_EarlyHandlerUsesTheResolvedThread(t *testing.T) {
	h := accounting.New(accounting.Options{Resolver: configuredResolver{}})
	t.Cleanup(func() { _ = h.Close() })
	booked := make(chan accounting.DetachedSpend, 4)
	t.Cleanup(h.AddDetachedSpendListener(func(d accounting.DetachedSpend) { booked <- d }))

	p := configured(t, `{`+offline+`}}`)
	p.SetAccounting(h)
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctx.SessionID = "s-early"
	pctx.StartedAt = time.Unix(1_700_000_000, 0)
	// What resolveThread would already have put on pctx by the time OnRequest calls
	// callRecordHook (plugin.go:828 runs before plugin.go:903).
	pipeline.SetState(pctx, reqThreadStateKey, &reqThread{res: thread.Result{ID: "p:abc123", Source: thread.SourcePrefix}})

	hook, _, _ := p.callRecordHook(pctx)
	if hook == nil {
		t.Fatal("no call-record hook: the accountant was not wired")
	}
	late := lateSummary
	late.ID = "call:early"
	cgcomponents.RunCallRecordHook(hook, "s-early", late)

	d := <-booked
	if d.Thread != "p:abc123" {
		t.Errorf("DetachedSpend.Thread = %q, want p:abc123 (the request's already-resolved thread)", d.Thread)
	}
}

// A late call's hook must not read the live pctx from its own goroutine: pctx is the request
// goroutine's (callRecordHook's own doc comment). Review finding on PR #2617, comment 5084193009: the
// fallback this PR's thread fix added (callRecordHook, when bookPtr is still empty) called
// acct.LateOps(pctx) on the hook's goroutine. LateOps reads pctx.Extensions.Custom
// (GetState[accountant.Billing]) and more; none of it is synchronized against the request goroutine,
// which can still be writing the same pctx -- for instance lifecycle.Prepare's own fail-open panic
// path, where Account (and so bookPtr) never runs, while inferenceparser's OnResponseFrame
// (settleCost, SetState) keeps running on pctx after OnRequest returns.
//
// This reproduces exactly that: Prepare's Apply step panics (so Account never runs and bookPtr stays
// empty), and the late call's hook fires concurrently with RunResponse/RunResponseFrame/RunFinish,
// which write pctx state through inferenceparser. Run with -race: at dacf867b3 this is a Go runtime
// "concurrent map read and map write" (unrecoverable -- RunCallRecordHook's own recover cannot catch
// it), or at least a -race report of GetState racing SetState. After the fix (early is taken once, on
// the request goroutine, before the hook can fire), the hook's goroutine never touches pctx.
func TestOneBookingPath_HookDoesNotReadLivePctxWhenAccountNeverRan(t *testing.T) {
	ch := newCallHarness(t)
	// Events off on this plugin instance only: inferenceparser's own OnFinish still emits through
	// the harness's shared (non-goroutine-safe) recordingLogger, same as always, but the hook no
	// longer does -- so a -race report here can only be the one this test targets, the hook's
	// goroutine reading pctx through LateOps, not that test-only logger's.
	ch.cg.events = nil
	orig := applyBodyOpts
	done := make(chan struct{})
	applyBodyOpts = func(ctx context.Context, _ *cgcomponents.Pipeline, _ cgstore.Store, _ apply.Opts) apply.Result {
		hook, _ := cgcomponents.CallRecordHookFrom(ctx)
		late := lateSummary
		late.ID = "call:race"
		go func() {
			defer close(done)
			cgcomponents.RunCallRecordHook(hook, "s-race", late)
		}()
		// Simulates a later Prepare step panicking (Observed, Arrive, Settled, ToolDefer, Done):
		// lifecycle.Prepare recovers it, sets Prepared.Panic, and never calls Account -- so bookPtr
		// stays empty for the whole life of this request.
		panic("simulated Prepare step panic: Account never runs")
	}
	t.Cleanup(func() { applyBodyOpts = orig })

	runFinishedAnthropicRequest(t, ch.pipe, "s-race")
	<-done
	select {
	case <-ch.booked:
	default:
	}
}

// Call.Host is set on every booking path (callbooking.go): the inline spend op, the hook's detached spend
// and event, and request end's events and detached spend. A static model with its own host makes an empty
// Host visible: the ledger falls back to the request's host, and the events would have no host hash.
func TestOneBookingPath_EveryPathSetsTheCallHost(t *testing.T) {
	ch := newCallHarnessWith(t, `{"cheap_model":{"base_url":"http://cheap-llm.svc","model":"cheap-model"}}`)
	onStatic := func(c cgcomponents.ModelCall, id string) cgcomponents.ModelCall {
		c.Model, c.ID = "cheap-model", id
		return c
	}
	ch.inject = func(ctx context.Context, run *cgcomponents.RunReport) {
		hook, _ := cgcomponents.CallRecordHookFrom(ctx)
		cgcomponents.RunCallRecordHook(hook, "s-host", onStatic(lateSummary, "call:hooked"))
		run.Components = append(run.Components, cgcomponents.Report{Component: "summarize",
			Calls: []cgcomponents.ModelCall{onStatic(inlineSummary, "call:inline"), onStatic(lateSummary, "call:unhooked")}})
	}
	runFinishedAnthropicRequest(t, ch.pipe, "s-host")
	// The ledger: the hook's detached spend and request end's.
	for range 2 {
		if d := <-ch.booked; d.Host != "cheap-llm.svc" {
			t.Errorf("detached spend host = %q, want cheap-llm.svc", d.Host)
		}
	}
	want := ch.refAttr(t, events.Call{Session: "ref", Thread: accountant.Thread{ID: "x"}, ID: "ref",
		Call: accountant.ModelCall{Host: "cheap-llm.svc", Model: "m"}}, "call.route.host_hash")
	// The events: the hook's, and request end's (the inline call and the unhooked late call).
	evs := ch.events("accountant.call")
	if len(evs) != 3 {
		t.Fatalf("call events = %d, want 3", len(evs))
	}
	for _, r := range evs {
		if got := strOf(r, "call.route.host_hash"); got != want {
			t.Errorf("%s call: call.route.host_hash = %q, want the static model's host", strOf(r, "call.reason"), got)
		}
	}
	// The inline spend op on the request event.
	calls := opCalls(t, ch.events("accountant.request")[0])
	if len(calls) != 1 {
		t.Fatalf("acct.ops calls = %d, want 1", len(calls))
	}
	route, _ := calls[0]["route"].(map[string]any)
	if route["host_hash"] != want {
		t.Errorf("acct.ops[].call.route.host_hash = %v, want the static model's host", route["host_hash"])
	}
}

// late_model_calls_dropped counts a billed late call whose detached spend no accountant booked: at
// request end with no accountant, and in the record hook when the accounting host refuses the booking
// (it is closed). A booked call is not counted.
func TestOneBookingPath_UnbookedLateSpendIsCountedAsDropped(t *testing.T) {
	t.Run("request end, no accountant", func(t *testing.T) {
		p := configured(t, `{`+offline+`}}`)
		pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
		pctx.SessionID = "s1"
		runWithCalls(t, p, pctx, lateSummary, inlineSummary)
		p.finishRunCalls(pctx)
		if got := metricValue(p.Metrics(), "late_model_calls_dropped"); got != 1 {
			t.Errorf("late_model_calls_dropped = %v, want 1 (the late call; the inline one is a spend op)", got)
		}
	})
	t.Run("record hook, the host refuses", func(t *testing.T) {
		ch := newCallHarness(t)
		ch.inject = func(ctx context.Context, _ *cgcomponents.RunReport) {
			hook, _ := cgcomponents.CallRecordHookFrom(ctx)
			ch.cg.acct.Close() // the late call ends after the host shut down
			cgcomponents.RunCallRecordHook(hook, "s-drop", lateSummary)
		}
		runFinishedAnthropicRequest(t, ch.pipe, "s-drop")
		if got := metricValue(ch.cg.Metrics(), "late_model_calls_dropped"); got != 1 {
			t.Errorf("late_model_calls_dropped = %v, want 1", got)
		}
	})
	t.Run("booked, not counted", func(t *testing.T) {
		ch := newCallHarness(t)
		ch.withCalls(lateSummary)
		runFinishedAnthropicRequest(t, ch.pipe, "s-ok")
		<-ch.booked
		if got := metricValue(ch.cg.Metrics(), "late_model_calls_dropped"); got != 0 {
			t.Errorf("late_model_calls_dropped = %v, want 0", got)
		}
	})
}

// callUserKey is the parent request's raw person key for a call event's identity.user_hash
// (accrec.LateCallIn.UserKey, context-guru#1908/accountant#260): pctx.Identity.Subject() first,
// the host's own auth identity, else the metadata.user_id fallback (accrec.RawUserKey) read off
// the client's pristine body.
func TestCallUserKey(t *testing.T) {
	newPctx := func(body []byte, identity pipeline.Identity) *pipeline.Context {
		pctx := inferencePctx("/v1/messages", body)
		pctx.Identity = identity
		h := accounting.New(accounting.Options{Resolver: configuredResolver{}})
		t.Cleanup(func() { _ = h.Close() })
		pl, err := pipeline.New(nil, pipeline.WithAccountant(h))
		if err != nil {
			t.Fatalf("pipeline.New: %v", err)
		}
		if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
			t.Fatalf("Run: action = %v, want Continue", act.Type)
		}
		return pctx
	}

	t.Run("absent with no identity and no metadata.user_id", func(t *testing.T) {
		pctx := newPctx([]byte(`{"messages":[{"role":"user","content":"hi"}]}`), nil)
		if got := callUserKey(pctx); got != "" {
			t.Errorf("callUserKey = %q, want empty", got)
		}
	})

	t.Run("present from metadata.user_id device_id fallback", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"device_id\":\"dev-1\",\"account_uuid\":\"\",\"session_id\":\"s\"}"}}`)
		pctx := newPctx(body, nil)
		if got := callUserKey(pctx); got != "d:dev-1" {
			t.Errorf("callUserKey = %q, want d:dev-1", got)
		}
	})

	t.Run("Identity.Subject wins over metadata.user_id", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"device_id\":\"dev-1\",\"account_uuid\":\"\",\"session_id\":\"s\"}"}}`)
		pctx := newPctx(body, pipeline.SubjectIdentity("alice"))
		if got := callUserKey(pctx); got != "alice" {
			t.Errorf("callUserKey = %q, want alice", got)
		}
	})

	// clawgenti review nit on cortex PR#2665: an Identity that answers "" (SubjectIdentity(""), for
	// example an auth plugin that ran but found no subject) must not win over the body fallback --
	// subjectOf already treats an empty Subject() the same as no Identity at all, but this case had
	// no test of its own.
	t.Run("Identity.Subject empty falls back to metadata.user_id", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"device_id\":\"dev-1\",\"account_uuid\":\"\",\"session_id\":\"s\"}"}}`)
		pctx := newPctx(body, pipeline.SubjectIdentity(""))
		if got := callUserKey(pctx); got != "d:dev-1" {
			t.Errorf("callUserKey = %q, want d:dev-1", got)
		}
	})
}
