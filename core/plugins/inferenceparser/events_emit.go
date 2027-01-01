package inferenceparser

import (
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/settle"
	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/parse/inference/bifrostprovider"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/internal/threadkind"
)

// emitRequestEvent builds and emits one accountant.request event for pctx (accountant#85,
// docs/events/events.md §8). Called once per request, from the same settle pass that asks for the
// savings figure (accountant method, above), so it is gated the same way: no usage and no decided
// response, or a refused usage report, never reach here. settled is the same settle.Settled that
// pass already computed (core/cost/settle), read here only for cost.refused -- see the Cost.Refused
// assignment below.
//
// The envelope this PR scoped (Meta, Thread, Ops, Usage, Result, and the Identity/Route/Timing/
// Response/Limits groups) is filled, including ThreadTurn, ClientName, Dialect, ConfigJSON, the
// Cost.Output/.Reasoning split this fix adds, the Plugins list (below), ToolDecls/ToolDeclsKnown
// (toolDeclFacts, below), and StructureIn.Shape/StructureOut.Shape (the §6.5 message-shape counts,
// filled from messageShapeFacts in events_shape.go: StructureIn from pctx.ClientBody(), the body
// the client sent before any plugin; StructureOut from pctx.Body, the body that went upstream --
// RequestEnd reads the same field as "sent" when it built facts.Forwarded, and no outbound plugin
// touches the request body again after). Client/ClientBP (body.in's A-sourced counts) are filled
// the same way, from clientBodyFacts in events_shape.go, on the same pctx.ClientBody() bytes --
// RequestFacts (core/accounting/events_facts.go) does not carry them (its own doc comment: the
// accounting host's RequestEnd parses them locally and never stores them past that call), so this
// call site parses them itself, same as context-guru's own proxy does on a dropped record
// (accrec.FallbackBody) when it has no stored copy either.
//
// Trigger (events_shape.go's triggerInput, classified by p.triggers, a *eventfacts.TriggerState
// the plugin keeps for the process's whole lifetime) is filled below. Extra is still left at its
// zero value (context-guru#1833): it needs this host's own definition of the §6.12 booked_*
// splits (accounting.Extras uses different concepts -- UnattributedBreakUSD, InteractionUSD --
// not context-guru's preset/keepalive/defer/manual split), so it is its own follow-up rather than
// a guess here. Ops' H fields are still absent. Cache.HostPhase (cache.host_phase, §6.8,
// context-guru#1912) is now sent, from accounting.HostPhase below; Cache.HostMissReason and
// acct.estimate_held are still absent. HostFacts.CG
// comes from accounting.CGEngineFacts, which core/plugins/contextguru stashed on pctx during
// OnRequest/OnFinish (the only package that can build it; it alone imports context-guru) -- nil on
// a request the engine never ran on, same as a host with no engine (events/cgengine.go's own doc
// comment). Route.Provider is filled from the post-redirect upstream host: see routeHostFields' own
// doc comment and providerForHost for the match list, and for why it stays absent rather than
// "gateway" or "other" on a host the match list does not know.
func (p *InferenceParser) emitRequestEvent(pctx *pipeline.Context, inf *model.InferenceExtension, settled settle.Settled) {
	facts, result, computed, ok := p.acct.EventRequestFacts(pctx)
	if !ok {
		return
	}
	host := hostFacts(pctx, inf, time.Now(), p.local)
	host.Identity.ThreadTurn = &facts.ThreadTurn
	host.Plugins = pluginFacts(pctx)
	meta := facts.Meta
	if inf != nil && inf.Effort != "" {
		meta.Params = withEffort(meta.Params, inf.Effort)
	}
	host.StructureIn = events.StructureFacts{
		Shape: messageShapeFacts(pctx.ClientBody(), host.Route.Dialect),
	}
	clientBody, clientBP := clientBodyFacts(pctx.ClientBody())
	req := events.Request{
		Meta:      meta,
		Thread:    facts.Thread,
		Client:    clientBody,
		ClientBP:  clientBP,
		Forwarded: facts.Forwarded,
		ForwardBP: facts.ForwardBP,
		Facts:     facts.Facts,
		Ops:       pctx.ReportedOps(),
		Host:      host,
		// x.thread_kind (context-guru#1916): pctx is live and synchronous here, so threadkind.Of
		// reads it directly -- unlike the keep-alive and late-call call sites, which must capture
		// it eagerly (core/plugins/contextguru's ping.go and callbooking.go).
		Extra: threadkind.Extra(pctx),
	}
	if wire, ok := schemaWireForDialect(host.Route.Dialect); ok {
		triggerKey := facts.Meta.Session + "\x00" + facts.Thread.ID
		cl := agent.Identify(pctx.Headers)
		in := triggerInput(wire, pctx.ClientBody(), clientBody, pctx.ThreadInherits(), facts.Meta.Compaction != "", cl)
		req.Host.Trigger = p.triggers.Classify(triggerKey, in)
		if inf != nil {
			p.triggers.RecordStopReason(triggerKey, inf.FinishReason)
		}
	}
	// body.out does not apply when the request did not go upstream (§6.5); pctx.Body empty is
	// this call site's signal for that, the same one facts.Forwarded's own zero value implies.
	if len(pctx.Body) > 0 {
		req.Host.StructureOut = events.StructureFacts{
			Shape: messageShapeFacts(pctx.Body, host.Route.Dialect),
		}
	}
	if computed {
		r := result
		req.Result = &r
	}
	req.Host.ToolDecls, req.Host.ToolDeclsKnown = toolDeclFacts(pctx, inf)
	if json, ok := accounting.EngineConfigJSON(pctx); ok {
		req.Host.ConfigJSON = json
	}
	if cg, ok := accounting.CGEngineFacts(pctx); ok {
		req.Host.CG = cg
	}
	// cache.host_phase (§6.8 H field, context-guru#1912): context-guru's own cold verdict on this
	// request's apply.Trace, stashed by the contextguru plugin's OnRequest (accounting.SetHostPhase)
	// as apply.HostCachePhase(trace.ColdCache, trace.ColdCacheKnown) -- hot, cold or unknown. Left
	// absent, not "unknown", when the engine never ran on this request (ok false): a bypassed
	// request, one with no session identity, or one accounting.CGEngineFacts above also found nil.
	if phase, ok := accounting.HostPhase(pctx); ok {
		req.Host.Cache.HostPhase = phase
	}
	// acct.ops[].applied_call (§6.9), from the context-guru plugin's stash (accounting.AppliedCalls).
	req.Host.Ops.AppliedCalls = accounting.AppliedCalls(pctx)
	// acct.ops[].call (§6.9): the facts of each inline model call, keyed by its spend op's id
	// (accrec.CallOps, from the context-guru plugin's stash).
	req.Host.Ops.Calls = accounting.CallFacts(pctx)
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
	req.Host.Cost.Refused = costRefused(settled)
	// cost.amount/.estimated/.source/.provenance/.currency (§6.7): only on an API key
	// (facts.Meta.Billing.Mode api, route.billing_mode's own source, A), and only when
	// accounting.Host.RequestCostUSD found a rate to price the request with at all -- a model
	// this deployment never priced gets no figure, not a confident zero. Source is always
	// "modelled": RequestCostUSD prices from this host's own rate table (accountant.RequestCost),
	// never a dollar figure read off the provider's response -- this call site has no such figure
	// for the primary inference call (core/cost/event.Event's gateway-header figure is a different
	// producer, for litellm-budget-track's own record, not this one).
	if facts.Meta.Billing.Mode == accountant.BillingAPI && p.acct != nil {
		if fig, ok := p.acct.RequestCostUSD(pctx); ok {
			amount := fig.USD
			estimated := fig.Estimated
			req.Host.Cost.Amount = &amount
			req.Host.Cost.Estimated = &estimated
			req.Host.Cost.Source = "modelled"
			req.Host.Cost.Provenance = fig.Provenance
			req.Host.Cost.Currency = fig.Currency
		}
	}
	p.events.Request(req)
}

// withEffort gives the event's own copy of params, with "effort" set to effort: a clone, never a
// write into params itself. params is facts.Meta.Params, the SAME map Compute's own RequestMeta
// (p.meta, core/accounting/host.go) carries -- req.Meta is a struct copy of facts.Meta, but Params
// is a map, a reference type, so without this clone a write through req.Meta.Params would mutate
// the accountant's own state out from under it. effort is never "" here: the caller only calls this
// when inf.Effort is non-empty.
func withEffort(params map[string]string, effort string) map[string]string {
	out := make(map[string]string, len(params)+1)
	for k, v := range params {
		out[k] = v
	}
	out["effort"] = effort
	return out
}

// costRefused is cost.refused (§6.7): the host refused a cost figure, named by Cortex's own
// settle.Settled -- RejectedReason (event.RejectedImplausible, event.RejectedImplausibleUsage) for
// a figure declined outright, or Incomplete for one kept but disclosed as not exact (settle.go's own
// doc on both). Empty when settled refused nothing, which is the ordinary case and also what a
// settle pass that never ran (a non-inference request) reports, since settle.Settled is then the
// zero value.
func costRefused(settled settle.Settled) string {
	switch settled.RejectedReason {
	case event.RejectedImplausible:
		return "cost_implausible"
	case event.RejectedImplausibleUsage:
		return "usage_implausible"
	}
	if settled.Incomplete {
		return "incomplete"
	}
	return ""
}

// hostFacts fills the identity, route, timing and response groups of the event. The accountant's
// shared builder (events.BuildHostFacts, cortex-wiring.md W6.9) sets the fields every host has:
// the client name, the model the client asked for, the §6.4 durations, resp.status,
// resp.error_kind and resp.stop_reason. Then this host adds what the builder does not set: the
// route fields of routeHostFields, the context-guru engine time, resp.bytes, resp.tool_use_by and
// resp.error.*. now is the end point: the response has ended when OnFinish runs.
//
// Route.Provider is filled by routeHostFields, from the post-redirect upstream host; see its own
// doc comment. ClientVersion (from agent.Identify) and the identity fields user_hash and
// provider_request_hash (userHashFor, providerRequestHashFor) are filled here. Project (hashed
// into project_hash) is filled from apply.ProjectFor, the same lookup context-guru's own proxy
// runs on a request's pristine body (cortex#2647): the bifrost provider comes from
// bifrostprovider.ProviderFor(pctx.Path), the body from pctx.ClientBody() -- never pctx.Body,
// which the context-guru engine may have rewritten (it can replace the environment block that
// carries the working directory, e.g. on compaction) -- so the project key always comes from
// what the client actually sent. Identity's tenant stays absent, as before: no host-side source
// for it exists yet.
//
// local is p.local (plugins.Deps.LocalInstall, SetLocalInstall), passed through to
// accrec.TZOffsetMin for time.tz_offset_min: the offset of pctx.StartedAt's own zone, reported
// only when this process is a laptop install started from ~/.cortex (context-guru#1911).
// portableMode and builtinStart (cmd/cortex/main.go) never set LocalInstall true, so this stays
// nil for them -- either can run in a container whose clock is UTC, and a wrong 0 is worse than
// an absent value.
func hostFacts(pctx *pipeline.Context, inf *model.InferenceExtension, now time.Time, local bool) events.HostFacts {
	cl := agent.Identify(pctx.Headers)
	provider, _ := bifrostprovider.ProviderFor(pctx.Path)
	route := events.RouteInput{
		ClientName:    clientNameFor(cl.Name),
		ClientVersion: cl.Version,
		Project:       apply.ProjectFor(provider, pctx.ClientBody()),
	}
	resp := events.ResponseInput{Status: pctx.StatusCode, Failure: failureOf(pctx)}
	if inf != nil {
		route.ModelRequested = inf.RequestedModel
		if route.ModelRequested == "" {
			route.ModelRequested = inf.Model
		}
		resp.StopReason = inf.FinishReason
	}
	host := events.BuildHostFacts(route, resp, timingPoints(pctx, now))
	host.Identity.UserHash = userHashFor(pctx, cl)
	host.Identity.ProviderRequestHash = providerRequestHashFor(pctx)
	routeHostFields(&host.Route, pctx, inf)
	if ms, ok := accounting.CGEngineDurationMS(pctx); ok {
		host.Timing.CGEngineMS = &ms
	}
	host.Timing.TZOffsetMin = accrec.TZOffsetMin(pctx.StartedAt, local)
	responseHostFields(&host.Response, pctx, inf, resp.Failure)
	return host
}

// userHashFor is user_hash (§6.2, H), filled in the order docs/events/events.md §5 gives:
//
//  1. The host's own auth identity: pctx.Identity.Subject(), the subject the auth plugin
//     established for this request.
//  2. Else the metadata.user_id rule: accrec.RawUserKey(cl, pctx.ClientBody()) -- the account id
//     the client stated, else its device id, else the older flat form's account part
//     (session.UserKey's own rule, context-guru#1908 owner decision). This reads the client's
//     PRISTINE body, pctx.ClientBody(), never pctx.Body, which the context-guru engine may have
//     rewritten (it can replace the environment block that carries the working directory, e.g. on
//     compaction) -- the same ClientBody() rule hostFacts' own doc comment gives for Project.
//
// §5's item 5, a credential's stable id, has no source at this call site and is not attempted.
// "" (absent, §7 E4) when neither of the two sources above names a person: no auth plugin ran (or
// it answered "") and the body named no account, device or legacy id either. The module hashes
// the value (IdentityFacts.UserHash's own doc comment); this call site never does.
func userHashFor(pctx *pipeline.Context, cl agent.Client) string {
	if pctx == nil {
		return ""
	}
	if pctx.Identity != nil {
		if sub := pctx.Identity.Subject(); sub != "" {
			return sub
		}
	}
	return accrec.RawUserKey(cl, pctx.ClientBody())
}

// providerRequestHashFor is provider_request_hash (§6.2, H): the provider's own request-id
// response header, checked in order -- "request-id" (Anthropic), "x-request-id" (OpenAI),
// "x-amzn-requestid" (Bedrock) -- the first one present wins. "" (absent) when the request never
// got a response (pctx.ResponseHeaders nil or empty) or the response carried none of the three.
// This is the PROVIDER's response header, never the client's own X-Request-Id REQUEST header --
// those name two different requests. The module hashes the value
// (IdentityFacts.ProviderRequestHash's own doc comment); this call site never does.
func providerRequestHashFor(pctx *pipeline.Context) string {
	if pctx == nil {
		return ""
	}
	for _, h := range []string{"request-id", "x-request-id", "x-amzn-requestid"} {
		if v := pctx.ResponseHeaders.Get(h); v != "" {
			return v
		}
	}
	return ""
}

// routeHostFields adds the §6.3 fields that this call site has cheaply and the shared builder does
// not set: the stream/max_tokens/temperature/top_p/tool_choice params the parser already read off
// the request, whether a plugin redirected the request to another host, that host's hash, the wire
// dialect of the request path, Provider (below), and model.context_window/.context_window_exact
// (below). ThinkingMode/Budget and Retry are not derived here — no cheap, reliable source for them
// exists at this call site — so they stay at their zero value (absent, §7 E4).
//
// Provider is NOT the same question as Dialect: a gateway can front several providers over one wire
// dialect (facts.Classify's own doc comment), so the dialect alone never says which provider
// actually answered, and the wire dialect never names it either. Provider is instead read off the
// post-redirect upstream host (providerForHost, below) — the same host rf.HostHash hashes — matched
// against the small set of known provider hostnames. A host this call site does not recognize (a
// private gateway, a lookalike domain, anything else) leaves Provider absent rather than a guessed
// "gateway" or "other": a host name alone cannot tell a gateway from an unknown provider.
func routeHostFields(rf *events.RouteFacts, pctx *pipeline.Context, inf *model.InferenceExtension) {
	if format, ok := wire.FormatOf(pctx.Path); ok {
		rf.Dialect = dialectFor(format)
	}
	// model.context_window/.context_window_exact come from the context-guru plugin's own window
	// stash (accounting.SetRequestWindow, core/plugins/contextguru/plugin.go), read back here by
	// accounting.RequestWindowOf, and filled by cgevents.SetContextWindow (context-guru/cgevents).
	// That helper takes the same "window > 0" gate this call site used to apply itself:
	// both fields stay absent when no context-guru hook ran on this request (ok false), or when it
	// ran but the window itself is unknown (ModelWindow 0, the resolver's own "no exact or inexact
	// answer" case) — never a fabricated 0.
	if w, ok := accounting.RequestWindowOf(pctx); ok {
		cgevents.SetContextWindow(rf, w.ModelWindow, w.Exact)
	}
	if inf == nil {
		return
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
	rf.Provider = providerForHost(host)
}

// bedrockHostPattern matches an AWS Bedrock runtime regional endpoint, with or without the FIPS
// variant: "bedrock-runtime.<region>.amazonaws.com" or "bedrock-runtime-fips.<region>.amazonaws.com".
var bedrockHostPattern = regexp.MustCompile(`^bedrock-runtime(-fips)?\.[a-z0-9-]+\.amazonaws\.com$`)

// vertexRegionHostPattern matches a Vertex AI regional endpoint, "<region>-aiplatform.googleapis.com".
// The unqualified "aiplatform.googleapis.com" is matched separately, in providerForHost.
var vertexRegionHostPattern = regexp.MustCompile(`^[a-z0-9-]+-aiplatform\.googleapis\.com$`)

// providerForHost maps an upstream host to route.provider's enum (anthropic | openai | bedrock |
// vertex | gateway | other, events/identity.go's routeProviders) -- except this call site never
// produces "gateway" or "other": a host name alone cannot tell a private gateway from a provider the
// match list does not know, so any host that is not one of the four provider hosts below leaves the
// result "", which routeHostFields leaves as events.RouteFacts.Provider's zero value (absent, §7 E4).
//
// host is matched exactly after lower-casing and stripping a port, so a lookalike domain such as
// "api.anthropic.com.evil.example" or "evilapi.openai.com" does not match: the regional patterns are
// anchored start-to-end, and the two fixed hosts are compared whole, not as a substring or suffix.
func providerForHost(host string) string {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	switch host {
	case "api.anthropic.com":
		return "anthropic"
	case "api.openai.com":
		return "openai"
	case "aiplatform.googleapis.com":
		return "vertex"
	}
	switch {
	case bedrockHostPattern.MatchString(host):
		return "bedrock"
	case vertexRegionHostPattern.MatchString(host):
		return "vertex"
	}
	return ""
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

// timingPoints gives the shared builder the §6.4 points the pipeline already stamps: StartedAt is
// t0, UpstreamSentAt the forward, ResponseHeadersAt the first response byte, FirstTokenAt the first
// streamed delta, and now the end. Each duration is absent when one of its two points is zero.
//
// LastRequestByte is StartedAt: this proxy buffers the whole client body before the pipeline runs
// (no streaming request ingestion), so body_read_ms is 0 and pipeline_ms is t0 to the forward
// (cortex-wiring.md W6.9, step 2). Connect is never set, the same gap Sub-plan B's own doc records
// (no listener captures a dial timestamp), so connect_ms stays absent.
//
// time.cg_engine_ms is not a point: this package cannot import context-guru (the host-concept
// boundary, this repo's root CLAUDE.md), so core/plugins/contextguru's OnRequest measures its own
// apply.BodyOpts call and stashes the duration via core/accounting's SetCGEngineDurationMS, and
// hostFacts reads it back by accounting.CGEngineDurationMS -- the same cross-boundary stash pattern
// as EngineConfigJSON and CGEngineFacts. Absent (nil) when the engine's OnRequest never reached
// that call this request (no engine configured, or an early return before it), not a fabricated 0.
func timingPoints(pctx *pipeline.Context, now time.Time) events.TimingPoints {
	return events.TimingPoints{
		Start:           pctx.StartedAt,
		LastRequestByte: pctx.StartedAt,
		Forward:         pctx.UpstreamSentAt,
		FirstByte:       pctx.ResponseHeadersAt,
		FirstToken:      pctx.FirstTokenAt,
		End:             now,
	}
}

// responseHostFields adds the §6.6 fields that the shared builder does not set:
//
//   - resp.bytes is pctx.ResponseBytes -- every response-body byte the listener counted on the wire
//     (pipeline.Context's own doc on the field, and core/listener/reverseproxy/server.go's
//     bodycount.Wrap, which every listener runs unconditionally on a forwarded response's body).
//     Only set when pctx.UpstreamSentAt is non-zero, i.e. the request was actually forwarded
//     upstream: §6.6's own doc says Bytes "does not apply when the request was not forwarded", and
//     a denied or pre-upstream-error request leaves ResponseBytes at its zero value with nothing
//     counted, which is not the same as a genuine zero-byte response.
//   - resp.tool_use_by is built from the response's tool calls by raw name (the Emitter resolves
//     each key to its tool key before it encodes, §6.5.2).
//   - resp.error.* (§6.6.2) is the class of an upstream error body: providerErrorFacts over
//     pctx.ResponseBody, the same buffered body pipeline.DeriveError reads its error type from. Only
//     for a status the upstream sent (forwarded, and failure is FailureNone), so a body Cortex
//     wrote is never read as the provider's. The classifier reads 4xx only.
//
// BlkText, BlkThinking and SSEBuffered are still not derived here and stay absent.
func responseHostFields(rf *events.ResponseFacts, pctx *pipeline.Context, inf *model.InferenceExtension, failure events.Failure) {
	if !pctx.UpstreamSentAt.IsZero() {
		b := int(pctx.ResponseBytes)
		rf.Bytes = &b
		if failure == events.FailureNone {
			rf.Error = providerErrorFacts(pctx.StatusCode, pctx.ResponseBody)
		}
	}
	if inf == nil || len(inf.ToolCalls) == 0 {
		return
	}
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

// pluginFacts fills the §6.9.4 plugins list: one events.PluginFact per entry of
// pctx.Extensions.Invocations.Inbound (direction "inbound") and .Outbound (direction
// "outbound"). Direction comes from which bucket the entry is in -- that part tracks
// pctx.Direction, which Pipeline.appendInvocation used to decide the bucket in the first
// place (Inbound/Outbound are disjoint per listener pass, model.Invocations' own doc
// comment). Phase does NOT track the bucket: Invocation.Phase is stamped independently, by
// whichever dispatch (OnRequest vs OnResponse) was running when the entry was recorded
// (pipeline/context.go's setCurrent), and a single bucket can hold entries from both
// dispatches -- the forward proxy's own Direction is always Outbound, so its request-phase
// and response-phase invocations both land in the Outbound list. So phase is read off each
// entry's own Invocation.Phase, never fixed by which list it came from. Name, Action,
// Reason, Shadow and Late are Invocation.Plugin/.Action/.Reason/.Shadow/.Late verbatim --
// the Emitter itself does the allowlist/enum checks (encodePlugins's own doc comment), so
// this call site does not second-guess a plugin name or reason against buildEventNames'
// allowlist (cmd/cortex/accounting.go); it only has to pass the real value through.
//
// Mutated is NOT Invocation.Shadow's opposite and NOT derived from Action/Reason alone: a
// plugin can Record its own modify (a custom Reason) without ever writing the body, and
// SetBody/SetResponseBody append their OWN separate Invocation -- Action modify, Reason
// "body_rewritten" (pipeline/context.go's SetBody doc comment) -- stamped with whichever
// plugin was current when it wrote. So "this plugin wrote the body" is read off THAT
// sibling record: mutatedWriters below collects every (Plugin, Phase) pair with a
// non-shadow modify/"body_rewritten" entry in the same direction, and every entry from that
// plugin in that SAME phase in that direction (its own semantic entry, and the
// body_rewritten entry itself) gets Mutated=true -- keyed on phase too, so a plugin's
// request-phase rewrite does not bleed into marking its response-phase entries mutated, or
// the reverse. A shadow write (on_error: observe; Shadow=true) does not count: the body was
// never actually written, which is exactly what Shadow already says on its own entry.
//
// DurationMs has no source here -- Invocation carries no timing, so it is left nil (absent,
// §7 E4) for every entry, honestly, rather than a fabricated 0.
func pluginFacts(pctx *pipeline.Context) []events.PluginFact {
	inv := pctx.Extensions.Invocations
	if inv == nil {
		return nil
	}
	out := make([]events.PluginFact, 0, len(inv.Inbound)+len(inv.Outbound))
	out = appendPluginFacts(out, inv.Inbound, "inbound")
	out = appendPluginFacts(out, inv.Outbound, "outbound")
	if len(out) == 0 {
		return nil
	}
	return out
}

// appendPluginFacts appends one events.PluginFact per entry of list (one direction's bucket) to
// out. direction is fixed by the caller, from which bucket list is (pluginFacts' own doc comment).
// phase is read from each entry's own inv.Phase, not fixed by the caller: see pluginFacts' doc
// comment for why the two are independent.
func appendPluginFacts(out []events.PluginFact, list []pipeline.Invocation, direction string) []events.PluginFact {
	writers := mutatedWriters(list)
	for _, inv := range list {
		out = append(out, events.PluginFact{
			Name:      inv.Plugin,
			Direction: direction,
			Phase:     string(inv.Phase),
			Action:    string(inv.Action),
			Reason:    inv.Reason,
			Mutated:   writers[mutatedKey{inv.Plugin, inv.Phase}],
			Shadow:    inv.Shadow,
			Late:      inv.Late,
		})
	}
	return out
}

// mutatedKey identifies a plugin within one phase, for mutatedWriters below: a plugin's
// request-phase body_rewritten record must not mark its response-phase entries Mutated, or the
// reverse (pluginFacts' own doc comment).
type mutatedKey struct {
	plugin string
	phase  pipeline.InvocationPhase
}

// mutatedWriters is the set of (plugin, phase) pairs, within one direction's Invocation list,
// that have a non-shadow modify/"body_rewritten" entry -- the record SetBody/SetResponseBody
// appends for whichever plugin actually wrote the body, in whichever phase it wrote it in
// (pluginFacts' own doc comment).
func mutatedWriters(list []pipeline.Invocation) map[mutatedKey]bool {
	writers := make(map[mutatedKey]bool)
	for _, inv := range list {
		if inv.Action == pipeline.ActionModify && inv.Reason == "body_rewritten" && !inv.Shadow {
			writers[mutatedKey{inv.Plugin, inv.Phase}] = true
		}
	}
	return writers
}
