package inferenceparser

import (
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// emitRequestEvent builds and emits one accountant.request event for pctx (accountant#85,
// docs/events/events.md §8). Called once per request, from the same settle pass that asks for the
// savings figure (accountant method, above), so it is gated the same way: no usage and no decided
// response, or a refused usage report, never reach here.
//
// The envelope this PR scoped (Meta, Thread, Ops, Usage, Result, and the Identity/Route/Timing/
// Response/Limits groups) is filled, including ThreadTurn, ClientName, Dialect, ConfigJSON, the
// Cost.Output/.Reasoning split this fix adds, and the Plugins list (below); everything else
// (StructureIn/Out, Trigger, ToolDecls, Cache, Ops' H fields, Extra, Client/ClientBP,
// Route.Provider) is left at its zero value. HostFacts.CG comes from accounting.CGEngineFacts,
// which core/plugins/contextguru stashed on pctx during OnRequest/OnFinish (the only package that
// can build it; it alone imports context-guru) -- nil on a request the engine never ran on, same
// as a host with no engine (events/cgengine.go's own doc comment). Route.Provider stays absent: see routeFacts' own doc
// comment for why no cheap, reliable source for it exists here.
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
			Identity: events.IdentityFacts{ThreadTurn: &facts.ThreadTurn},
			Route:    routeFacts(pctx, inf),
			Timing:   timingFacts(pctx),
			Response: responseFacts(pctx, inf),
			Plugins:  pluginFacts(pctx),
		},
	}
	if computed {
		r := result
		req.Result = &r
	}
	if json, ok := accounting.EngineConfigJSON(pctx); ok {
		req.Host.ConfigJSON = json
	}
	if cg, ok := accounting.CGEngineFacts(pctx); ok {
		req.Host.CG = cg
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
		// tokens.output/.reasoning (§6.7 H): only when the provider actually exposed the split
		// (PresentKinds' bit), never a fabricated 0 for a provider that does not report it.
		if inf.PresentKinds&uint8(parsercommon.KindOutput) != 0 {
			v := inf.OutputTokens
			req.Host.Cost.Output = &v
		}
		if inf.PresentKinds&uint8(parsercommon.KindReasoning) != 0 {
			v := inf.ReasoningTokens
			req.Host.Cost.Reasoning = &v
		}
	}
	p.events.Request(req)
}

// routeFacts fills the §6.3 fields this call site has cheaply: the model the client asked for
// (before any plugin redirect), the stream/max_tokens/temperature/top_p params the parser already
// read off the request, whether a plugin redirected the request to another host, and that host's
// hash, the client's name from its User-Agent/headers, and the wire dialect of the request path.
// Provider, ClientVersion, ContextWindow, ThinkingMode/Budget, Retry and Temperature's sibling TopP
// enum fields are not derived here — no cheap, reliable source for them exists at this call site —
// so RouteFacts leaves them at their zero value (absent, §7 E4). Provider in particular is NOT the
// same question as Dialect: a gateway can front several providers over one wire dialect
// (facts.Classify's own doc comment), so the dialect alone never says which provider actually
// answered, and nothing else at this call site names it either.
func routeFacts(pctx *pipeline.Context, inf *model.InferenceExtension) events.RouteFacts {
	var rf events.RouteFacts
	rf.ClientName = clientNameFor(agent.Identify(pctx.Headers).Name)
	if format, ok := wire.FormatOf(pctx.Path); ok {
		rf.Dialect = dialectFor(format)
	}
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

// clientNameFor maps agent.Identify's Client.Name to client.name's own spelling (§6.3): "claude" to
// "claude-code" (the same client, named differently by the two packages), "codex" unchanged (already
// agrees), anything else (an empty name, or a recognized-by-agent-but-not-by-the-schema client such
// as "bob"/"opencode"/"pi") passed through as-is, which the Emitter itself turns into "other" (§7 E1)
// rather than this host guessing a schema value for a client the schema does not name.
func clientNameFor(name string) string {
	if name == agent.ClientClaude {
		return "claude-code"
	}
	return name
}

// dialectFor maps wire.FormatOf's Format to route.dialect's own spelling (§6.3). wire and the event
// schema cover the same three dialects Cortex's own path table recognizes; wire has no fourth,
// "completions", value to map.
func dialectFor(format wire.Format) string {
	switch format {
	case wire.FormatAnthropic:
		return "messages"
	case wire.FormatChat:
		return "chat"
	case wire.FormatResponses:
		return "responses"
	default:
		return ""
	}
}

// timingFacts fills the §6.4 fields this call site has: TotalMS and the optional points the
// pipeline already stamps (UpstreamSentAt the forward, ResponseHeadersAt the first response byte,
// FirstTokenAt the first streamed delta), each only when its two endpoints are both known.
// BodyReadMS is always 0: this proxy buffers the whole client body before the pipeline runs (no
// streaming request ingestion), so t0 to the last request byte is the true value, not a
// placeholder. ConnectMS is never set, the same gap Sub-plan B's own doc records (no listener
// captures a dial timestamp). TotalMS and ResponseEndMS are measured at call time (now), which is
// after the response finished, same as the request's own duration elsewhere in this package.
//
// CGEngineMS (time.cg_engine_ms: "context-guru engine time inside pipeline_ms") is NOT measured
// here: this package cannot import context-guru (the host-concept boundary, this repo's root
// CLAUDE.md), so core/plugins/contextguru's OnRequest measures its own apply.BodyOpts call and
// stashes the duration via core/accounting's SetCGEngineDurationMS, which this reads back by
// accounting.CGEngineDurationMS -- the same cross-boundary stash pattern as EngineConfigJSON and
// CGEngineFacts above. Absent (nil) when the engine's OnRequest never reached that call this
// request (no engine configured, or an early return before it), not a fabricated 0.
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
	if ms, ok := accounting.CGEngineDurationMS(pctx); ok {
		tf.CGEngineMS = &ms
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

// pluginFacts fills the §6.9.4 plugins list: one events.PluginFact per entry of
// pctx.Extensions.Invocations.Inbound (direction "inbound", phase "request") and .Outbound
// (direction "outbound", phase "response"). Name, Action, Reason, Shadow and Late are
// Invocation.Plugin/.Action/.Reason/.Shadow/.Late verbatim -- the Emitter itself does the
// allowlist/enum checks (encodePlugins's own doc comment), so this call site does not
// second-guess a plugin name or reason against buildEventNames' allowlist (cmd/cortex/
// accounting.go); it only has to pass the real value through.
//
// Mutated is NOT Invocation.Shadow's opposite and NOT derived from Action/Reason alone: a
// plugin can Record its own modify (a custom Reason) without ever writing the body, and
// SetBody/SetResponseBody append their OWN separate Invocation -- Action modify, Reason
// "body_rewritten" (pipeline/context.go's SetBody doc comment) -- stamped with whichever
// plugin was current when it wrote. So "this plugin wrote the body" is read off THAT
// sibling record: mutatedWriters below collects every Plugin name with a non-shadow
// modify/"body_rewritten" entry in the same direction, and every entry from that plugin in
// that direction (its own semantic entry, and the body_rewritten entry itself) gets
// Mutated=true. A shadow write (on_error: observe; Shadow=true) does not count: the body
// was never actually written, which is exactly what Shadow already says on its own entry.
//
// DurationMs has no source here -- Invocation carries no timing, so it is left nil (absent,
// §7 E4) for every entry, honestly, rather than a fabricated 0.
func pluginFacts(pctx *pipeline.Context) []events.PluginFact {
	inv := pctx.Extensions.Invocations
	if inv == nil {
		return nil
	}
	out := make([]events.PluginFact, 0, len(inv.Inbound)+len(inv.Outbound))
	out = appendPluginFacts(out, inv.Inbound, "inbound", "request")
	out = appendPluginFacts(out, inv.Outbound, "outbound", "response")
	if len(out) == 0 {
		return nil
	}
	return out
}

// appendPluginFacts appends one events.PluginFact per entry of list (one direction's bucket) to
// out, with direction and phase fixed by the caller (pluginFacts' own doc comment explains why
// they come from which list, not from Invocation.Phase).
func appendPluginFacts(out []events.PluginFact, list []pipeline.Invocation, direction, phase string) []events.PluginFact {
	writers := mutatedWriters(list)
	for _, inv := range list {
		out = append(out, events.PluginFact{
			Name:      inv.Plugin,
			Direction: direction,
			Phase:     phase,
			Action:    string(inv.Action),
			Reason:    inv.Reason,
			Mutated:   writers[inv.Plugin],
			Shadow:    inv.Shadow,
			Late:      inv.Late,
		})
	}
	return out
}

// mutatedWriters is the set of plugin names, within one direction's Invocation list, that have a
// non-shadow modify/"body_rewritten" entry -- the record SetBody/SetResponseBody appends for
// whichever plugin actually wrote the body (pluginFacts' own doc comment).
func mutatedWriters(list []pipeline.Invocation) map[string]bool {
	writers := make(map[string]bool)
	for _, inv := range list {
		if inv.Action == pipeline.ActionModify && inv.Reason == "body_rewritten" && !inv.Shadow {
			writers[inv.Plugin] = true
		}
	}
	return writers
}
