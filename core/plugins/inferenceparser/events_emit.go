package inferenceparser

import (
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// emitRequestEvent builds and emits one accountant.request event for pctx (accountant#85,
// docs/events/events.md §8). Called once per request, from the same settle pass that asks for the
// savings figure (accountant method, above), so it is gated the same way: no usage and no decided
// response, or a refused usage report, never reach here.
//
// Only the envelope this PR scoped (Meta, Thread, Ops, Usage, Result, and the Identity/Route/
// Timing/Response/Limits groups) is filled; everything else (StructureIn/Out, Trigger, ToolDecls,
// Cost, Cache, Ops' H fields, CG, Plugins, ConfigJSON, Extra, Client/ClientBP) is left at its zero
// value. HostFacts.CG is always nil: filling the context-guru engine's own fields is a separate,
// already identified follow-up (docs/events/events.md §6.9.1-§6.9.4), and underreports a request
// context-guru actually ran on.
func (p *InferenceParser) emitRequestEvent(pctx *pipeline.Context, inf *model.InferenceExtension) {
	facts, result, computed, ok := p.acct.EventRequestFacts(pctx)
	if !ok {
		return
	}
	req := events.Request{
		Meta:      facts.Meta,
		Thread:    facts.Thread,
		Forwarded: facts.Forwarded,
		ForwardBP: facts.ForwardBP,
		Facts:     facts.Facts,
		Ops:       pctx.ReportedOps(),
		Host: events.HostFacts{
			Route:    routeFacts(pctx, inf),
			Timing:   timingFacts(pctx),
			Response: responseFacts(pctx, inf),
		},
	}
	if computed {
		r := result
		req.Result = &r
	}
	if inf != nil {
		req.Usage = accountant.Usage{
			Input:        inf.InputTokens,
			CacheRead:    inf.CacheReadTokens,
			CacheWrite:   inf.CacheWriteTokens,
			CacheWrite1h: inf.CacheWrite1hTokens,
		}
		// "The response carried no usage at all" (events/request.go's own doc for UsagePresent):
		// every split counter is zero, not just the prompt ones the gate above already checked,
		// so an output-only report (an error status after the model answered, say) still counts.
		req.UsagePresent = inf.InputTokens > 0 || inf.OutputTokens > 0 || inf.CacheReadTokens > 0 ||
			inf.CacheWriteTokens > 0 || inf.CacheWrite1hTokens > 0
	}
	p.events.Request(req)
}

// routeFacts fills the §6.3 fields this call site has cheaply: the model the client asked for
// (before any plugin redirect), the stream/max_tokens/temperature/top_p params the parser already
// read off the request, whether a plugin redirected the request to another host, and that host's
// hash. Provider, Dialect, ClientName/Version, ContextWindow, ThinkingMode/Budget, Retry and
// Temperature's sibling TopP enum fields are not derived here — no cheap, reliable source for them
// exists at this call site — so RouteFacts leaves them at their zero value (absent, §7 E4).
func routeFacts(pctx *pipeline.Context, inf *model.InferenceExtension) events.RouteFacts {
	var rf events.RouteFacts
	if inf == nil {
		return rf
	}
	rf.ModelRequested = inf.RequestedModel
	if rf.ModelRequested == "" {
		rf.ModelRequested = inf.Model
	}
	stream := inf.Stream
	rf.Stream = &stream
	rf.MaxTokens = inf.MaxTokens
	rf.Temperature = inf.Temperature
	rf.TopP = inf.TopP
	if choice, isString := inf.ToolChoice.(string); isString {
		rf.ToolChoice = choice
	}
	host := pctx.Host
	redirected := false
	if _, to, ok := pctx.RedirectTarget(); ok {
		redirected, host = true, to
	}
	rf.Redirected = &redirected
	rf.HostHash = host
	return rf
}

// timingFacts fills the §6.4 fields this call site has: TotalMS and the optional points the
// pipeline already stamps (UpstreamSentAt the forward, ResponseHeadersAt the first response byte,
// FirstTokenAt the first streamed delta), each only when its two endpoints are both known.
// BodyReadMS is always 0: this proxy buffers the whole client body before the pipeline runs (no
// streaming request ingestion), so t0 to the last request byte is the true value, not a
// placeholder. ConnectMS is never set, the same gap Sub-plan B's own doc records (no listener
// captures a dial timestamp). TotalMS and ResponseEndMS are measured at call time (now), which is
// after the response finished, same as the request's own duration elsewhere in this package.
func timingFacts(pctx *pipeline.Context) events.TimingFacts {
	var tf events.TimingFacts
	now := time.Now()
	if !pctx.StartedAt.IsZero() {
		tf.TotalMS = int(now.Sub(pctx.StartedAt).Milliseconds())
	}
	if !pctx.StartedAt.IsZero() && !pctx.UpstreamSentAt.IsZero() {
		ms := int(pctx.UpstreamSentAt.Sub(pctx.StartedAt).Milliseconds())
		tf.PipelineMS = &ms
	}
	if !pctx.UpstreamSentAt.IsZero() {
		if !pctx.ResponseHeadersAt.IsZero() {
			ms := int(pctx.ResponseHeadersAt.Sub(pctx.UpstreamSentAt).Milliseconds())
			tf.TTFBMS = &ms
		}
		if !pctx.FirstTokenAt.IsZero() {
			ms := int(pctx.FirstTokenAt.Sub(pctx.UpstreamSentAt).Milliseconds())
			tf.FirstTokenMS = &ms
		}
		ms := int(now.Sub(pctx.UpstreamSentAt).Milliseconds())
		tf.ResponseEndMS = &ms
	}
	return tf
}

// responseFacts fills the §6.6 fields this call site has: the status sent to the client, the
// model's own finish/stop reason (the Emitter normalizes an unknown value to "other", §7 E1), and
// resp.tool_use_by, built from the response's tool calls by raw name (the Emitter resolves each
// key to its tool key before it encodes, §6.5.2). Bytes, BlkText, BlkThinking, ErrorKind and
// SSEBuffered are not derived here and stay absent.
func responseFacts(pctx *pipeline.Context, inf *model.InferenceExtension) events.ResponseFacts {
	rf := events.ResponseFacts{Status: pctx.StatusCode}
	if inf == nil {
		return rf
	}
	if inf.FinishReason != "" {
		reason := inf.FinishReason
		rf.StopReason = &reason
	}
	if len(inf.ToolCalls) > 0 {
		by := make(map[string]int, len(inf.ToolCalls))
		for _, tc := range inf.ToolCalls {
			if tc.Name == "" {
				continue
			}
			by[tc.Name]++
		}
		if len(by) > 0 {
			rf.ToolUseBy = by
		}
	}
	return rf
}
