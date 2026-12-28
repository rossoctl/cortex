package contextguru

import (
	"context"
	"encoding/json"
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

// callHarness is the built pipeline (inference-parser and context-guru, a real accounting.Host with
// rates, a real events.Emitter with the production options, the hooks a listener calls), with the
// engine's run report under the test's control (inject) and every detached spend the host books
// (booked).
type callHarness struct {
	pipe   *pipeline.Pipeline
	cg     *ContextGuru
	logger *recordingLogger
	booked chan accounting.DetachedSpend
	// inject, when set, edits the run report of the next request; it gets the engine's ctx.
	inject func(ctx context.Context, run *cgcomponents.RunReport)
}

func newCallHarness(t *testing.T) *callHarness {
	t.Helper()
	h := accounting.New(accounting.Options{Resolver: configuredResolver{}})
	t.Cleanup(func() { _ = h.Close() })
	ch := &callHarness{booked: make(chan accounting.DetachedSpend, 8)}
	t.Cleanup(h.AddDetachedSpendListener(func(d accounting.DetachedSpend) { ch.booked <- d }))
	// The production options: the names keep call.reason, and a keep-alive is an accountant.call.
	emitter, logger := testEventsEmitter(t, eventsexport.EmitterOptions(cgevents.Names())...)
	ch.logger = logger
	pipe, err := plugins.BuildWithDeps([]config.PluginEntry{
		{Name: "inference-parser"},
		{Name: "context-guru", Config: json.RawMessage(`{}`)},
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

// §6.15.2: with 1 inline call, 1 late call booked by the record hook, and 1 keep-alive, each call.id
// appears once among the call events, the inline op's acct.ops[].call.id equals its event's call.id,
// the late call is in no request's acct.ops, and the keep-alive event has no call.id. The late call
// is booked when its record is written (the hook), and not again when a later request takes the record
// (the library marks it Booked).
func TestOneBookingPath_EachCallIDOnce(t *testing.T) {
	ch := newCallHarness(t)
	ch.inject = func(ctx context.Context, run *cgcomponents.RunReport) {
		run.Components = append(run.Components, cgcomponents.Report{Component: "summarize",
			Calls: []cgcomponents.ModelCall{inlineSummary}})
		// The library writes the late call's record and calls the hook, on the call's goroutine.
		cgcomponents.RunCallRecordHook(cgcomponents.CallRecordHookFrom(ctx), "s-once", lateSummary)
	}
	runFinishedAnthropicRequest(t, ch.pipe, "s-once")
	<-ch.booked // the hook's detached spend
	// The next request takes the record: the call is Booked, so nothing is booked or sent again.
	booked := lateSummary
	booked.Booked = true
	ch.withCalls(booked)
	runFinishedAnthropicRequest(t, ch.pipe, "s-once")
	ch.cg.pingEmitter(finishedPctx(200, pipeline.AgentRoleMain), "s-once").(cgcomponents.KeepAliveEmitter).KeepAlivePing(
		cgcomponents.KeepAliveReport{Session: "s-once", Model: "claude-sonnet-5", CacheRead: 48_000, Output: 1,
			Status: 200, TS: time.Now().UnixMilli(), Window: time.Now(), Pings: 1, DurationMs: 100, CostUSD: 0.01, Currency: "USD"})

	ids := map[string]int{}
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
	}
	if keepalives != 1 || len(ids) != 2 {
		t.Fatalf("call events: %d keep-alive, ids %v; want 1 and 2 ids", keepalives, ids)
	}
	for id, n := range ids {
		if n != 1 {
			t.Errorf("call.id %s appears %d times, want 1", id, n)
		}
	}
	var opIDs []string
	for _, r := range ch.events("accountant.request") {
		for _, c := range opCalls(t, r) {
			id, _ := c["id"].(string)
			opIDs = append(opIDs, id)
		}
	}
	if len(opIDs) != 1 || ids[opIDs[0]] != 1 {
		t.Errorf("acct.ops call ids %v, want exactly the inline call's event id", opIDs)
	}
	select {
	case d := <-ch.booked:
		t.Errorf("the late call was booked twice: %+v", d)
	default:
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

// TODO(context-guru#1844): the cold sweep question (extract_llm_sweep asking a cold prefix,
// components/offload/extract_sweep.go) is not in Report.Calls or a deferred record yet, and the
// transport no longer books a cheapmodel.complete call (meteredDispatcher.transportBooked). So its
// cost is booked nowhere until context-guru records it. When it does, this test must show it booked
// once: drive a cold sweep through the built pipeline (callHarness, with extract_llm_sweep on and an
// Anthropic upstream that answers the question), and assert exactly one booking of the
// extract_llm_sweep call: one spend op or one detached spend, and one accountant.call.
func TestOneBookingPath_ColdSweepQuestionBookedOnce(t *testing.T) {
	t.Skip("TODO(context-guru#1844): the cold sweep question is not in Report.Calls yet; enable when context-guru records it")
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
