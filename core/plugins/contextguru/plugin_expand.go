// This file is the "marker_mode: full" expand wiring: the pieces plugin.go's OnRequest and
// OnResponse call to advertise context_guru_expand, repair a client's own error answer to an
// unresolved one, and drive the in-band continuation loop that resolves a call and splices the
// answer back into the response this plugin forwards. See plugin.go's markerModeFull field doc
// and OnResponse's doc comment for the gate.
package contextguru

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/cgevents"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/inband"
	"github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/tidwall/gjson"
)

// expandRoundTimeout caps ONE upstream round of the in-band continuation loop (inband.Drive's
// Send callback). It is a ceiling, not the round's actual budget: expandSend derives each
// round's real deadline from the ctx OnResponse received, reserving expandMinRemainingBudget off
// the end of ctx's own deadline when it has one, so a round can never run longer than what is
// actually left on ctx either, however large expandRoundTimeout itself is, and still leaves that
// reserve for the rest of the response pass to run afterward (cortex#2530 re-review item 2, and
// round 3 item 1 for the reservation -- see expandSend and expandMinRemainingBudget).
//
// Equal to defaultModelTimeout (plugin.go), the budget this plugin already gives a single engine
// LLM call (summarize/extract): a non-streaming expand round waits on the model's WHOLE answer --
// the full prefill, then every output token -- before any bytes return, exactly as those calls do,
// so the same class of call gets the same budget rather than a second, smaller one invented for no
// stated reason. The previous fixed 5s was that second, smaller one: a few hundred output tokens
// alone can exceed it, and Drive bails at round 1 the instant it does (a 6s fake-upstream round
// left ResponseBody at the ORIGINAL unresolved tool_use), which in practice degraded most real
// rounds straight back to the unresolved-marker behavior this whole feature exists to fix
// (cortex#2530 item 3).
//
// A var, not a const, only so a test can override it (CONTRIBUTING.md "Tests and time": inject the
// clock/seam rather than sleep out a real multi-second round) to exercise the bail path on a short,
// deterministic deadline instead of a real one.
var expandRoundTimeout = defaultModelTimeout

// expandMinRemainingBudget is the least time OnResponse's own ctx must still have left before
// expandSend will even start another round. ctx is bounded by the response phase's own deadline
// (both proxies hand RunResponse a context.Context from httpx.TeardownContext, ~10s) -- trying a
// round with too little of that left risks OnResponse returning so close to ctx's actual deadline
// that the pipeline's own per-plugin check (pipeline.Pipeline.RunResponse: "if ctx.Err() != nil ...
// Deny(\"pipeline.cancelled\", ...)") finds ctx already expired for the NEXT plugin in the
// (reverse) response chain and rejects the WHOLE response, discarding whatever pctx.ResponseBody
// this loop had already produced -- round 0's original tool_use, or an already-resolved
// intermediate round (cortex#2530 re-review item 2). Bailing here instead, before even trying,
// leaves pctx.ResponseBody as that last-good round and leaves slack on ctx for the rest of the
// response pass to run normally. expandSend also reserves this same budget off the end of the
// round's OWN deadline (cortex#2530 re-review round 3 item 1): bailing before a round starts is
// not enough on its own, since a round that DOES start can otherwise still run for the entire
// remainder of ctx's budget and leave none of it for the response pass afterward.
//
// A var, not a const, for the same reason as expandRoundTimeout: a test can widen it past a short
// test ctx's own tiny budget to force the bail-before-send path deterministically, instead of
// racing a real clock.
//
// Known limitation: the response phase's own ~10s budget (httpx.TeardownTimeout) is still the
// effective ceiling for a WHOLE multi-round turn, not just one round -- this plugin cannot widen
// that budget itself, so a turn needing several rounds can still exhaust it even with the
// per-round reserve above in place.
var expandMinRemainingBudget = time.Second

// markerModeFullFor reports whether pipe can mint a `<<cg:HASH>>` marker at all
// (components.Pipeline.HasOffload): a pipeline with no offloader can never produce one, so
// advertising context_guru_expand, buffering the response and driving the continuation loop
// would all be dead weight.
//
// This does not re-derive each component's own configured marker_mode (config.CapMarkerMode's
// rank table, config.markerModeComponents -- both unexported): full is every offloader's own
// default the instant it is enabled, so a pipeline that can offload at all is treated as running
// full. A config that pins every offloader's marker_mode down to summary or off still gets this
// wiring built; the cost is one unused tool declaration, not a second, private copy of that rank
// table kept in sync here by hand.
func markerModeFullFor(pipe *cgcomponents.Pipeline) bool {
	return pipe.HasOffload()
}

// repairExpandErrors is the bail fallback (Stage 3): it puts back the content a client's own
// error answer to an EARLIER, unresolved context_guru_expand call replaced, before anything else
// in this request reads the body. Gated the same way lifecycle.Prepare gates its own RepairExpand
// step in the bifrost proxy: enforcing only (OnRequest's own caller checks !pctx.Observing() and
// markerModeFull before calling this).
//
// No client implements context_guru_expand -- it is this plugin's own tool -- so a client that
// received an unanswered call (a batched client tool, the round cap, a bypassed turn carrying an
// older marker) answers it with its own "no such tool" error, and that error reaches this plugin
// again on the client's NEXT turn.
//
// Calls inband.RepairExpandErrors, not expand.RepairToolResults directly (context-guru#1784's
// second gap): the raw function only patches the body, it reports nothing. The wrapper also notes
// every restoration on acc (expandAccFor), the same accumulator runExpandLoop's own Sinks write
// to, via the session-keyed "charge once" rule (offload.KeptVerbatim) that keeps a stale error
// repaired on ten later turns from counting as ten expands. sid is OnRequest's own resolved
// session id (sessionID(pctx), read before resolveThread runs) -- cheaper than the bifrost proxy's
// own lazy apply.EnforcedSessionIDFor re-derivation, and already exactly what this plugin uses to
// key everything else about this request's identity.
func (p *ContextGuru) repairExpandErrors(pctx *pipeline.Context, wire string, sid string, body []byte) []byte {
	acc := expandAccFor(pctx)
	out, n := inband.RepairExpandErrors(wire, body, p.store, func([]byte) string { return sid },
		inband.Sinks{NoteExpand: acc.NoteExpand, NoteSweepExpand: acc.NoteSweepExpand})
	if n > 0 {
		slog.Debug("context-guru repaired an expand tool result the client answered itself",
			"count", n)
	}
	return out
}

// cgExpandAccStateKey is this plugin's key for cgevents.ExpandAccumulator (see pipeline.SetState).
const cgExpandAccStateKey = "context-guru-expand-acc"

// expandAccFor returns this request's one shared cgevents.ExpandAccumulator, creating it the
// first time either repairExpandErrors (OnRequest) or runExpandLoop (OnResponse) needs to note an
// expand call -- the same instance both write into, so a repair noted before the response even
// comes back and a round the in-band loop drives both land in the one cg.expand.* group OnFinish's
// fillExpandFacts (events_facts.go) builds. Reading it back never creates one: a request that
// notes nothing leaves events_facts.go's GetState call its own nil, which every
// cgevents.ExpandAccumulator method (and Facts()) already treats as "nothing to report".
func expandAccFor(pctx *pipeline.Context) *cgevents.ExpandAccumulator {
	if acc := pipeline.GetState[cgevents.ExpandAccumulator](pctx, cgExpandAccStateKey); acc != nil {
		return acc
	}
	acc := &cgevents.ExpandAccumulator{}
	pipeline.SetState(pctx, cgExpandAccStateKey, acc)
	return acc
}

// fillExpandFactsForFinish is OnFinish's (plugin.go) own call into fillExpandFacts
// (events_facts.go): it reads this request's accumulator back via GetState, never through
// expandAccFor, so a request that noted nothing (no repair, no in-band loop) does not spuriously
// create one just to build an empty group from it -- fillExpandFacts's own nil acc is already
// "nothing to report".
func fillExpandFactsForFinish(pctx *pipeline.Context) {
	fillExpandFacts(pctx, pipeline.GetState[cgevents.ExpandAccumulator](pctx, cgExpandAccStateKey))
}

// injectExpandTool advertises context_guru_expand on a request this plugin rewrites: sticky,
// appended last, the same seam and gate lifecycle.Prepare's step 6 uses in the bifrost proxy
// (lifecycle.InjectTools). adjudicate.InjectNever keeps the (unrelated) adjudication tool out --
// Cortex wires no handler for it.
func (p *ContextGuru) injectExpandTool(wire string, provider bschemas.ModelProvider, pipe *cgcomponents.Pipeline, body []byte) []byte {
	return lifecycle.InjectTools(wire, provider, pipe, expand.InjectAuto, adjudicate.InjectNever, p.store.Persists(), body)
}

// runExpandLoop is OnResponse's whole body. It is a no-op whenever the expand wiring does not
// apply: no full-marker pipeline, the plugin's own call, a path this plugin does not act on, an
// empty response, or no thread/request-body state (OnRequest returned before reaching the state
// it sets, which is exactly when the checks it shares with OnFinish also return early --
// self_call, not gated, bypassed, observing, or no session identity).
//
// ctx is OnResponse's own ctx, not context.Background(): both proxies bound it to the response
// phase's own deadline (httpx.TeardownContext) before calling RunResponse, so threading it all
// the way into expandSend is what lets a round actually respect that deadline (cortex#2530
// re-review item 2). httpx.TeardownContext deliberately strips the parent's cancellation
// (context.WithoutCancel) so a client that hangs up does not cut the response phase short; this
// ctx's deadline is the only thing a round here ever respects, not a hang-up.
func (p *ContextGuru) runExpandLoop(ctx context.Context, pctx *pipeline.Context) {
	if !p.markerModeFull || p.selfCall(pctx) || !p.actsOn(pctx) || len(pctx.ResponseBody) == 0 {
		return
	}
	th := pipeline.GetState[cgThread](pctx, cgThreadStateKey)
	// pctx.Body, not a snapshot OnRequest took: a resend between OnRequest and OnResponse (tool
	// deferral's Resend, effort-offer's resendEffort, tooldefer.go / effortoffer.go) replaces
	// pctx.Body with the bytes actually forwarded for the call THIS response answers, without
	// OnRequest running again. A snapshot taken at OnRequest time goes stale the moment one of
	// those fires: the follow-up round would resend the body the upstream had just REFUSED, get
	// refused again, and Drive would bail -- exactly the failure this whole feature exists to fix
	// (cortex#2530 item 6). ReadsBody is already declared (Capabilities), so pctx.Body is buffered
	// and safe to read here, in the response phase, like any other plugin's own fields on pctx.
	if th == nil || len(pctx.Body) == 0 {
		return
	}
	provider, api := dialectFor(pctx.Path)
	wire := schema.WireFor(string(provider), api)

	round0 := pctx.ResponseBody
	msg := round0
	// A streamed response still arrives as raw SSE text: Cortex buffers a WritesResponseBody
	// chain's streamed response whole (both proxies' listeners, io.ReadAll), it never parses it
	// first. This used to assume "already buffered" meant "already parsed into the non-streaming
	// response shape Answer reads" -- it does not; buffered only means whole. Reconstruct it with
	// expand.AggregateSSE, exactly as the bifrost proxy's own round loop does for round 0
	// (proxy/proxy.go) before it ever calls inband.Drive. ok=false means the stream could not be
	// reconstructed (unknown dialect, malformed, or simply not SSE in substance despite the
	// header): fail open, the same as that proxy's own bail() -- leave pctx.ResponseBody
	// untouched and never advertise/drive anything for this response (cortex#2530 item 2).
	isSSE := strings.Contains(pctx.ResponseHeaders.Get("Content-Type"), "event-stream")
	if isSSE {
		agg, ok := expand.AggregateSSE(wire, round0)
		if !ok {
			return
		}
		msg = agg
	}

	var rounds [][]byte // every round this loop actually sent, raw, in order (bookExpandRounds)
	// acc collects cg.expand.* for the whole loop (every round), the same two callbacks the
	// context-guru proxy already wires (inband.Sinks.NoteExpand/.NoteSweepExpand). expandAccFor,
	// not a fresh ExpandAccumulator: this request's OnRequest-time repairExpandErrors call may
	// already have noted a restoration on the SAME accumulator, and OnFinish's fillExpandFacts
	// (events_facts.go) reads this one shared instance, not a per-call-site copy.
	acc := expandAccFor(pctx)
	result := inband.Drive(inband.DriveRequest{
		Turn: inband.Turn{
			Wire:     wire,
			Body:     pctx.Body,
			Msg:      msg,
			Store:    p.store,
			Session:  th.session,
			ThreadID: th.id,
			Sinks:    inband.Sinks{NoteExpand: acc.NoteExpand, NoteSweepExpand: acc.NoteSweepExpand},
		},
		Send: p.expandSend(ctx, pctx, provider, &rounds),
		// Aggregate turns each LATER round's raw Send response into the message Answer reads, the
		// same way round 0's Msg was built just above. Raw IS the message when the round was not
		// itself an event stream (the common case: a follow-up round's own body carries whatever
		// "stream" the client's original request asked for, unchanged). DriveResult.Body stays the
		// round's RAW bytes regardless (inband.Drive's own contract) -- this only reshapes what
		// Answer reasons over, so a streaming client still gets SSE-shaped bytes back, matching the
		// bifrost proxy's own Aggregate wiring (proxy.go).
		Aggregate: func(w string, raw []byte) ([]byte, bool) {
			if !isSSE {
				return raw, true
			}
			return expand.AggregateSSE(w, raw)
		},
	})
	if result.Resolved > 0 || result.Capped {
		slog.Info("context-guru expand", "session", th.session, "resolved", result.Resolved,
			"rounds", len(result.Rounds), "capped", result.Capped)
	}
	// Also re-filled, idempotently, by OnFinish's own fillExpandFactsForFinish call (plugin.go):
	// this method returns early above on several paths (markerModeFull off, a self-call, an
	// unreconstructable SSE stream, no thread) that must still not drop an OnRequest-time
	// repairExpandErrors note already sitting on the same acc (context-guru#1784's second gap).
	// Filling it here too, on the path that reaches this far, keeps a direct OnResponse caller
	// (this method's own unit tests) seeing the correct group without having to drive OnFinish too.
	fillExpandFacts(pctx, acc)
	// result.Body is nil only when Drive never ran a round of its own (round 0 held no expand
	// call at all) -- pctx.ResponseBody is already right and is left alone. Otherwise apply it
	// UNCONDITIONALLY, Capped included: this matches inband.Drive's own contract (DriveResult.Body
	// is "the last round's raw response bytes ... the host hands its last response over
	// unchanged") and the bifrost proxy's own usage, which replays the latest round's bytes on
	// every bail, capped or not. A capped round still carries a tool_use the client cannot
	// answer, but that is what the client would have gotten from the proxy too; the bail
	// fallback above (repairExpandErrors) is what keeps that turn from failing on the client's
	// NEXT request, not from reaching the client on this one.
	if result.Body != nil {
		// Round 0's own usage, and every sent round but the last, must be booked HERE: by the time
		// RunResponseFrame runs (after every plugin's OnResponse, forwardproxy/server.go), the
		// SetResponseBody below will have already replaced pctx.ResponseBody with the LAST round's
		// bytes, so inference-parser's own per-response booking will only ever see that round, not
		// round 0 or any round in between (cortex#2530 item 4).
		p.bookExpandRounds(pctx, wire, isSSE, round0, rounds)
		pctx.SetResponseBody(result.Body)
	}
}

// bookExpandRounds reports, as accountant.KindSpend operations, every expand round whose usage
// the listener's own RunResponseFrame pass over the final pctx.ResponseBody will NOT otherwise
// book: round0 (the response as OnResponse received it, before runExpandLoop's caller replaces
// pctx.ResponseBody with the last round's bytes) and every entry of rounds except the LAST one.
// The last round's bytes become pctx.ResponseBody itself, so inference-parser's normal
// RunResponseFrame pass books it exactly once, the same way it books any other response -- booking
// it again here would double-count it (cortex#2530 item 4).
//
// wire picks the usage shape to read (usageForWire, incoming_anthropic.go): this loop, unlike
// anthropicIncoming's own calls, is not restricted to the Anthropic dialect (dialectFor covers
// every dialect this plugin acts on), so it must read Chat Completions' usage shape too, not only
// Anthropic/Responses'. A round with no readable usage at all -- an error body the dispatcher
// still returned as 2xx, or truly no usage block -- reports nothing for that round: there is no
// spend to recover from it here, the same "billed nothing, so report nothing" rule
// meteredDispatcher.Do already applies elsewhere in this package. A round that errored or timed
// out never reaches `rounds` at all (expandSend appends only a round it actually got bytes back
// for), so its spend, if the provider billed anything before the timeout fired, cannot be
// recovered here either -- Drive already treats that round as the end of the loop (a Send error
// is a bail), and nothing downstream of this plugin ever sees that round's response to read usage
// from.
//
// isSSE is the SAME Content-Type-based detection runExpandLoop already used to decide whether to
// run round0 through expand.AggregateSSE: every round of one streamed request comes back as SSE
// text, not plain JSON, because the follow-up body this loop resends still carries whatever
// "stream" the client's original request asked for (cortex#2530 re-review item 1). usageForWire's
// json.Unmarshal always fails on that text, silently booking nothing; isSSE routes every round's
// body through sseUsageForWire instead, which reads usage out of the event stream itself.
func (p *ContextGuru) bookExpandRounds(pctx *pipeline.Context, wire string, isSSE bool, round0 []byte, rounds [][]byte) {
	host, model := pctx.Host, modelFromBody(pctx.Body)
	report := pctx.OpReporter()
	usage := usageForWire
	if isSSE {
		usage = sseUsageForWire
	}
	book := func(body []byte) {
		call, ok := usage(wire, body, host, model)
		if !ok {
			return
		}
		if !report.Report(accountant.Operation{Kind: accountant.KindSpend, Call: &call}) {
			p.lateModelCalls.Add(1)
		}
	}
	book(round0)
	for i, body := range rounds {
		if i == len(rounds)-1 {
			break // this round's bytes become pctx.ResponseBody; RunResponseFrame books it instead
		}
		book(body)
	}
}

// sseUsageForWire is usageForWire's counterpart for a round whose raw bytes are a buffered SSE
// event stream instead of a plain JSON body (cortex#2530 re-review item 1). Chat Completions and
// the Responses API both carry their usage inside what expand.AggregateSSE already reconstructs --
// aggregateChatSSE copies the stream's own trailing "usage" chunk into its output verbatim, and
// aggregateResponsesSSE's output IS the terminal response.completed event's full response object,
// usage included -- so those two dialects are read with usageForWire's own non-streaming parser
// applied to that reconstruction, rather than a second, independent SSE walk. Anthropic's stream
// is the one case AggregateSSE does not carry usage through (aggregateAnthropicSSE drops it; it
// was never asked to keep it, since Answer/ResponseCalls never need it), so anthropicSSEUsage
// below reads it directly off the event stream instead.
func sseUsageForWire(wire string, raw []byte, host, model string) (accountant.ModelCall, bool) {
	if wire == schema.WireAnthropic {
		return anthropicSSEUsage(raw, host, model)
	}
	agg, ok := expand.AggregateSSE(wire, raw)
	if !ok {
		return accountant.ModelCall{}, false
	}
	return usageForWire(wire, agg, host, model)
}

// anthropicSSEUsage reads one Anthropic Messages round's billed usage straight from its buffered
// SSE event stream, with schema.SSEData -- the one data-line splitter this package already relies
// on through expand.AggregateSSE -- rather than a second, independent one. message_start.message
// .usage already carries the round's final input-token figure; each message_delta.usage carries
// the running output-token figure, so the LAST one seen (the one right before message_stop) is
// the round's actual output count. ok is false when no message_start was ever seen, or its usage
// was entirely empty: the same "billed nothing, so report nothing" rule anthropicCall applies to
// a non-streaming body.
func anthropicSSEUsage(raw []byte, host, model string) (accountant.ModelCall, bool) {
	var input, cacheRead, cacheWrite, cacheWrite1h, output int
	msgModel, saw := "", false
	schema.SSEData(raw, func(d []byte) bool {
		ev := gjson.ParseBytes(d)
		switch ev.Get("type").String() {
		case "message_start":
			saw = true
			msg := ev.Get("message")
			msgModel = msg.Get("model").String()
			mu := msg.Get("usage")
			input = int(mu.Get("input_tokens").Int())
			cacheRead = int(mu.Get("cache_read_input_tokens").Int())
			cacheWrite = int(mu.Get("cache_creation_input_tokens").Int())
			cacheWrite1h = int(mu.Get("cache_creation.ephemeral_1h_input_tokens").Int())
			output = int(mu.Get("output_tokens").Int())
		case "message_delta":
			if du := ev.Get("usage"); du.Exists() {
				output = int(du.Get("output_tokens").Int())
			}
		}
		return true
	})
	if !saw || (input == 0 && cacheRead == 0 && cacheWrite == 0 && output == 0) {
		return accountant.ModelCall{}, false
	}
	if msgModel != "" {
		model = msgModel
	}
	return accountant.ModelCall{
		Host:  host,
		Model: model,
		Usage: accountant.CallUsage{
			Usage: accountant.Usage{
				Input:        input,
				CacheRead:    cacheRead,
				CacheWrite:   cacheWrite,
				CacheWrite1h: min(cacheWrite1h, cacheWrite),
			},
			Output: output,
		},
	}, true
}

// expandSend returns inband.DriveRequest.Send for one OnResponse call: it resends a follow-up
// request body on the caller's OWN held credential (p.holds / incoming_anthropic.go -- the same
// hold the Anthropic incoming model and the keep-alive ping use) and returns the raw response
// bytes.
//
// ctx is OnResponse's own ctx (runExpandLoop's parameter, threaded all the way down), not
// context.Background(): both proxies bound it to the response phase's own deadline
// (httpx.TeardownContext, ~10s) before calling RunResponse, and the pipeline re-checks that same
// ctx right before dispatching to the NEXT plugin on the response pass's reverse walk
// (pipeline.Pipeline.RunResponse). Each round's own deadline is expandRoundTimeout, but reserves
// expandMinRemainingBudget off the END of ctx's own deadline when ctx has one, rather than just
// picking ctx's deadline outright the way context.WithTimeout(ctx, expandRoundTimeout) alone
// would: a round can never outrun whatever is actually left on ctx, AND it still leaves enough of
// ctx's own budget for OnResponse to return and the rest of the response pass to run normally
// afterward (cortex#2530 re-review item 2, and round 3 item 1 for the reservation itself). Before
// even starting a round, this also checks expandMinRemainingBudget against ctx's own deadline and
// declines (an ordinary Send error, same as any other failed round) rather than starting a round
// it already knows cannot finish with enough of ctx's budget left afterward for the rest of the
// response pass to run.
//
// rounds collects the raw bytes of every round this closure actually sends a response for, in
// order, for runExpandLoop's own accounting pass (bookExpandRounds). This no longer books usage
// itself through meteredDispatcher as each round is sent: whether a given round is the LAST one --
// the one whose bytes become pctx.ResponseBody, and so are booked once already by the listener's
// own RunResponseFrame pass -- is not known until Drive decides not to send another round, which
// happens only after this closure has already returned. Booking immediately would always book the
// last round a second time (cortex#2530 item 4); the plain, unmetered dispatcher (p.holds.d) sends
// the request here, and runExpandLoop books every round's usage itself once Drive finishes.
//
// Do returning dispatch.ErrNotHeld, or any other error, is an ordinary failed Send: inband.Drive
// already reads that as its own bail (DriveRequest.Send's doc comment), so this never panics and
// never errors the request.
func (p *ContextGuru) expandSend(ctx context.Context, pctx *pipeline.Context, provider bschemas.ModelProvider, rounds *[][]byte) func(body []byte) ([]byte, error) {
	ref := p.holds.hold(pctx)
	d := p.holds.d
	header := nonAuthHeaders(pctx.Headers)
	path := pctx.Path
	return func(body []byte) ([]byte, error) {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < expandMinRemainingBudget {
			return nil, fmt.Errorf("context-guru expand: less than %s left on the response deadline, not starting another round", expandMinRemainingBudget)
		}
		// The round's own deadline reserves expandMinRemainingBudget off the END of ctx's
		// deadline, not just ctx's deadline itself: context.WithTimeout(ctx, expandRoundTimeout)
		// alone would still pick ctx's own (earlier) deadline for the normal ~10s response-phase
		// ctx, letting a round that STARTS with, say, 8s left run the full 8s and leave
		// OnResponse's caller zero slack to return before ctx itself expires (cortex#2530
		// re-review round 3 item 1). expandRoundTimeout is still the ceiling: it wins whenever
		// ctx has no deadline, or one far enough away that reserving the budget off it would
		// otherwise let a round run longer than expandRoundTimeout.
		roundDeadline := time.Now().Add(expandRoundTimeout)
		if ctxDL, ok := ctx.Deadline(); ok {
			if reserved := ctxDL.Add(-expandMinRemainingBudget); reserved.Before(roundDeadline) {
				roundDeadline = reserved
			}
		}
		roundCtx, cancel := context.WithDeadline(ctx, roundDeadline)
		defer cancel()
		resp, err := d.Do(roundCtx, dispatch.Request{
			Purpose:  "contextguru.expand",
			Ref:      ref,
			Provider: provider,
			Method:   http.MethodPost,
			Path:     path,
			Header:   header,
			Body:     body,
		})
		if err != nil {
			return nil, err
		}
		if resp.Status < 200 || resp.Status > 299 {
			return nil, fmt.Errorf("context-guru expand: upstream status %d", resp.Status)
		}
		*rounds = append(*rounds, resp.Body)
		return resp.Body, nil
	}
}

// expandHopByHopHeaders mirrors the hop-by-hop header set core/listener/forwardproxy's
// stripForUpstream removes from the ORIGINAL request before THAT goes upstream (server.go) --
// unexported there, so this is a copy kept in sync by hand, not a shared call. See nonAuthHeaders'
// doc comment for why the follow-up round needs its own copy of this strip at all.
var expandHopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "TE", "Trailer", "Transfer-Encoding", "Upgrade",
}

// nonAuthHeaders is h without the credential headers (authHeaderNames, incoming_anthropic.go), and
// without what stripForUpstream would have removed from the ORIGINAL request before THAT request
// went upstream (core/listener/forwardproxy/server.go, around where ownEncoding is decided) --
// most importantly Accept-Encoding.
//
// h is pctx.Headers: the snapshot the listener took of the client's headers BEFORE it ran
// stripForUpstream on the original request. The follow-up round built here sends straight to the
// dispatcher, bypassing that strip entirely, so a client's own "Accept-Encoding: gzip, deflate,
// br" header reaches the upstream unchanged. Because the header is then explicit rather than
// transport-added, Go's net/http does NOT auto-decompress the response -- that only happens when
// the transport added Accept-Encoding itself -- so the upstream can answer with a gzip body this
// plugin (and the client, once it reaches runExpandLoop's SetResponseBody) cannot parse as JSON
// (cortex#2530 item 1).
//
// dispatch.Request.Header is "non-secret only" by the dispatch package's own contract, which the
// credential strip alone already satisfied; the hop-by-hop and encoding strip here is a second,
// independent concern -- this request must look like a fresh one THIS plugin is making, not a
// replay of whatever hop-by-hop state the client's own connection to Cortex happened to carry.
func nonAuthHeaders(h http.Header) http.Header {
	out := h.Clone()
	if out == nil {
		out = http.Header{}
	}
	for _, name := range authHeaderNames {
		out.Del(name)
	}
	out.Del("Accept-Encoding")
	for _, name := range expandHopByHopHeaders {
		out.Del(name)
	}
	return out
}
