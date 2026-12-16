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
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/adjudicate"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/inband"
	"github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/cortex/core/pipeline"
)

// expandRoundTimeout bounds ONE upstream round of the in-band continuation loop (inband.Drive's
// Send callback), independent of the request's own ambient deadline: the client is already
// waiting on the response OnResponse is trying to answer, so a slow upstream round here must not
// hang that response indefinitely. A few seconds, not defaultModelTimeout's 150s -- this is a
// follow-up on the SAME turn, not a whole-trajectory summarize/extract call.
const expandRoundTimeout = 5 * time.Second

// expandSentBody is OnRequest's snapshot of the EXACT bytes this plugin sent upstream for this
// request -- after its own tool injection, deferral and every other request-side mutation --
// kept on the request's own pctx (pipeline.SetState), the same per-request pattern
// pendingBodyStateKey uses (incoming_anthropic.go) and for the same reason: two requests can
// share one session id and overlap in flight, so a session-keyed map could pair this response
// with a DIFFERENT request's sent body. OnResponse needs this exact body for inband.Turn.Body --
// the request that produced the round it is answering -- not the body the client originally sent.
type expandSentBody struct{ body []byte }

// expandSentBodyStateKey is this plugin's pipeline.SetState key for expandSentBody.
const expandSentBodyStateKey = "context-guru-expand-sent-body"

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
// again on the client's NEXT turn. expand.RepairToolResults is the one place every one of those
// cases passes through.
func (p *ContextGuru) repairExpandErrors(wire string, body []byte) []byte {
	out, restored := expand.RepairToolResults(wire, body, func(hashID string) (string, bool) {
		return expand.Resolve(p.store, hashID)
	})
	if len(restored) > 0 {
		slog.Debug("context-guru repaired an expand tool result the client answered itself",
			"count", len(restored))
	}
	return out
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
// empty response, or no thread/sent-body state (OnRequest returned before reaching the state it
// sets, which is exactly when the checks it shares with OnFinish also return early -- self_call,
// not gated, bypassed, observing, or no session identity).
func (p *ContextGuru) runExpandLoop(pctx *pipeline.Context) {
	if !p.markerModeFull || p.selfCall(pctx) || !p.actsOn(pctx) || len(pctx.ResponseBody) == 0 {
		return
	}
	th := pipeline.GetState[cgThread](pctx, cgThreadStateKey)
	sent := pipeline.GetState[expandSentBody](pctx, expandSentBodyStateKey)
	if th == nil || sent == nil || len(sent.body) == 0 {
		return
	}
	provider, api := dialectFor(pctx.Path)
	wire := schema.WireFor(string(provider), api)
	result := inband.Drive(inband.DriveRequest{
		Turn: inband.Turn{
			Wire:     wire,
			Body:     sent.body,
			Msg:      pctx.ResponseBody, // Cortex's response is already buffered, never raw SSE
			Store:    p.store,
			Session:  th.session,
			ThreadID: th.id,
		},
		Send: p.expandSend(pctx, provider, modelFromBody(pctx.Body)),
		// Aggregate stays nil: there is nothing to reconstruct (see Msg above).
	})
	if result.Resolved > 0 || result.Capped {
		slog.Info("context-guru expand", "session", th.session, "resolved", result.Resolved,
			"rounds", len(result.Rounds), "capped", result.Capped)
	}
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
		pctx.SetResponseBody(result.Body)
	}
}

// expandSend returns inband.DriveRequest.Send for one OnResponse call: it resends a follow-up
// request body on the caller's OWN held credential (p.holds / incoming_anthropic.go -- the same
// hold the Anthropic incoming model and the keep-alive ping use) and returns the raw response
// bytes. Each round gets its own short deadline (expandRoundTimeout), detached from ctx: the
// caller (runExpandLoop) runs synchronously inside OnResponse, so there is no request context left
// to inherit a useful deadline from by the time this runs.
//
// Do returning dispatch.ErrNotHeld, or any other error, is an ordinary failed Send:
// inband.Drive already reads that as its own bail (DriveRequest.Send's doc comment), so this
// never panics and never errors the request.
//
// Each round is real, billed upstream spend on the caller's credential, so it is reported the
// same way the Anthropic incoming model's own calls are (meteredDispatcher, incoming_anthropic.go):
// from the round's own usage block, to this request's accountant.
func (p *ContextGuru) expandSend(pctx *pipeline.Context, provider bschemas.ModelProvider, model string) func(body []byte) ([]byte, error) {
	ref := p.holds.hold(pctx)
	d := meteredDispatcher{
		cortexDispatcher: p.holds.d,
		host:             pctx.Host,
		model:            model,
		report:           pctx.OpReporter(),
		lateDropped:      &p.lateModelCalls,
	}
	header := nonAuthHeaders(pctx.Headers)
	path := pctx.Path
	return func(body []byte) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), expandRoundTimeout)
		defer cancel()
		resp, err := d.Do(ctx, dispatch.Request{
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
		return resp.Body, nil
	}
}

// nonAuthHeaders is h without the credential headers (authHeaderNames, incoming_anthropic.go):
// the held Ref already carries the credential, and dispatch.Request.Header is "non-secret only"
// by the dispatch package's own contract (dispatch.Request's doc comment).
func nonAuthHeaders(h http.Header) http.Header {
	out := h.Clone()
	if out == nil {
		out = http.Header{}
	}
	for _, name := range authHeaderNames {
		out.Del(name)
	}
	return out
}
