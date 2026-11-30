package contextguru

import (
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	cgcomponents "github.com/rossoctl/context-guru/components"
	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/context-guru/waitcause"
	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/rossoctl/cortex/core/pipeline"
)

// cachePolicy resolves the keep-alive Policy from cache, the engine's own `cache:` block --
// parsed by cgconfig.LoadBytes from `engine:` in Configure, which has already run
// config.applyStrategy against the raw YAML, so cache.strategy's keys (if the operator named
// one) are already filled in by the time this runs.
//
// There used to be a second, plugin-level `keep_alive:` override here, predating
// `engine: cache:` support. It is gone: every one of its knobs (idle_seconds, max_pings,
// max_usd_per_ping, min_prefix_tokens) is a cache.keepalive_* key on config.CacheConfig already
// -- keeping both was keeping two copies of the same decision. An operator who still sends a
// `keep_alive:` block gets a WARN naming the deprecated key (Configure) and nothing else: the
// key is accepted and ignored, not refused, so an old document keeps loading.
//
// Configure defaults cache.strategy to "auto" itself when the operator's engine: YAML has no
// cache: key at all (see injectDefaultCacheStrategy), which is what keeps keep-alive "on by
// default on every install" true without this function carrying its own default.
func cachePolicy(cache cgconfig.CacheConfig) keepalive.Policy {
	resolved := cache.Resolved()
	return keepalive.Policy{
		KeepAlive:            resolved.KeepAlive,
		Idle:                 time.Duration(resolved.KeepAliveIdleSeconds) * time.Second,
		OpenAIIdle:           time.Duration(resolved.KeepAliveOpenAIIdleSeconds) * time.Second,
		MaxPings:             resolved.KeepAliveMaxPings,
		Idle1h:               time.Duration(resolved.KeepAliveIdleSeconds1h) * time.Second,
		MaxPings1h:           resolved.KeepAliveMaxPings1h,
		MaxUSDPerPing:        resolved.KeepAliveMaxUSDPerPing,
		MaxBodyBytes:         resolved.KeepAliveMaxBodyBytes,
		MinPrefixTokens:      resolved.KeepAliveMinPrefixTokens,
		HeadTTL1h:            resolved.HeadTTL1h,
		HeadTTLMinBytes:      resolved.HeadTTLMinBytes,
		WaitPlan:             resolved.WaitPlanOn(),
		OneHourOnWait:        resolved.KeepAliveOneHourOnWait,
		OneHourRebuildTokens: resolved.KeepAliveOneHourRebuildTokens,
		OneHourAlways:        resolved.KeepAliveOneHourAlways,
		ToolWaitMaxPings:     resolved.KeepAliveToolWaitMaxPings,
		ToolWaitMinPrefix:    resolved.KeepAliveToolWaitMinPrefixTokens,
		BackgroundExtraPings: resolved.KeepAliveBackgroundExtraPings,
		HumanExtraPings:      resolved.KeepAliveHumanExtraPings,
	}
}

// agentThreadPrefix marks a keeper thread that one named agent owns. It is the core's own form —
// context-guru's thread resolver names a header thread "a:<agent id>", and keepalive.IsSubagentThread
// tests for this prefix to give such a thread its subagent floors and ping plans. The core exports
// the test but not a constructor, so the prefix is spelled here; TestRecordForKeysAnAgentByItsOwnThread
// fails if the two ever disagree.
const agentThreadPrefix = "a:"

// keeperKey is the keeper entry a request belongs to: one per thread, not per session (engine
// #423), because each thread of a session has its own provider cache entry. The thread is the one
// OnRequest resolved (resolveThread), the same thread the engine and the accountant use: a named
// agent's "a:<agent id>", a prefix-continuity thread "p:<hash>", or the main thread "". So a
// session's one-shot call no longer replaces the main thread's entry with a turn that called no
// tool, which the keeper never pings (#858).
//
// A request with no resolved thread (one OnRequest did not see, or one with no session) falls back
// to the header rule, and so does one the resolver could not place (thread.SourceSession: no
// usable message list, so prefix continuity had nothing to match). The header rule: a named agent
// (pctx.Subagent) is its own thread, and every other request is the main thread. ok is false
// there for a request marked as a subagent's that names no agent: no key tells it apart from the
// session's other subagents, so it has no entry of its own.
func keeperKey(pctx *pipeline.Context, sid string) (keepalive.Key, bool) {
	if res, ok := requestThread(pctx); ok && res.Source != thread.SourceSession {
		return keepalive.Key{Session: sid, Thread: res.ID}, true
	}
	if agent := pctx.Subagent(); agent != "" {
		return keepalive.Key{Session: sid, Thread: agentThreadPrefix + agent}, true
	}
	if isSubagent(pctx) {
		return keepalive.Key{}, false
	}
	return keepalive.Key{Session: sid}, true
}

// canSweepAtPing is apply.Opts.CanSweepAtPing (#2162, renamed from CanKeepAlive by issue #2190
// item 7): it tells a component whether the sweep can ask its question at a keep-alive ping of
// this thread, so a component that prepares something for a ping (extract_llm_sweep) keeps
// nothing for a thread that will never get one. It mirrors the context-guru proxy's
// keeper.canSweepAtPing (proxy/keepalive.go): false for OpenAI, because the sweep's question is
// Anthropic only -- without this check a component kept conversation copies an OpenAI thread
// never used -- otherwise resolve the thread's policy and ask the library's own rule, with the
// keeper's record of whether the thread has seen a tool call yet (ToolSeen, #858). p.keeper is
// nil when keep_alive.enabled is false, so a thread then never keeps anything either.
func (p *ContextGuru) canSweepAtPing(session, thread string, provider bschemas.ModelProvider) bool {
	if p.keeper == nil || session == "" || provider == bschemas.OpenAI {
		return false
	}
	key := keepalive.Key{Session: session, Thread: thread}
	return keepalive.CanKeepAlive(p.kaPol, func() bool { return p.keeper.ToolSeen(key) })
}

// replayable reports whether pctx's body, path and headers are the bytes that went upstream.
func replayable(pctx *pipeline.Context) bool {
	if _, _, _, translated := pctx.TranslateTarget(); translated {
		return false
	}
	return len(pctx.UpstreamHeaders()) == 0
}

// recordFor maps a finished request to what the keeper needs. Mapping only: whether the request
// is worth tracking is the keeper's call. The filters here are about identity and replay, not
// policy:
//   - a request with no thread of its own (keeperKey) is not recorded, because recording it would
//     replace the main thread's entry.
//   - a request that a router translated, or gave upstream headers to, is not recorded. The
//     listener converts the body, rewrites the path and sets those headers on the wire only, so
//     pctx.Body, pctx.Path and pctx.Headers are not what went upstream. A ping built from them
//     would send the client's protocol to the target's host with the target's credential, and
//     its refusal would mark that credential dead.
//
// em reports each ping the entry produces; OnFinish passes a pingEmitter, which also records its cost.
func recordFor(pctx *pipeline.Context, sid string, pol keepalive.Policy, hold func() dispatch.Ref,
	em cgcomponents.Emitter) (keepalive.Record, bool) {
	inf := pctx.Extensions.Inference
	if sid == "" || inf == nil || !replayable(pctx) {
		return keepalive.Record{}, false
	}
	key, ok := keeperKey(pctx, sid)
	if !ok {
		return keepalive.Record{}, false
	}
	provider, _ := dialectFor(pctx.Path)
	// toolUseNames is every tool the response called, in call order — read only so the keeper's
	// WaitPlan (Policy.WaitPlan) can classify what the thread is about to wait on: its own tool
	// result (own_tool), a terminal tool (done), or neither (human/background/teammate/unknown).
	// ToolUseIncomplete is always false here: that flag exists for a host that assembles
	// ToolCalls from a spliced sniff window of its own streaming buffer, which does not describe
	// this parser — inferenceparser fully assembles ToolCalls (streaming or not) before this
	// plugin's OnFinish runs.
	var toolUseNames []string
	for _, tc := range inf.ToolCalls {
		toolUseNames = append(toolUseNames, tc.Name)
	}
	identity := agent.Identify(pctx.Headers)
	// touch is this request's apply.Trace liveness-clock fields (cgTouch, set in OnRequest). Tool
	// deferral changes the transcript head, so the keeper's own Body-derived alias would be wrong
	// without them (issue #2190 item 4). A request the engine did not run on (no cgTouch, e.g. a
	// subagent request OnRequest skipped) leaves every field at zero, same as before this change.
	touch := pipeline.GetState[cgTouch](pctx, cgTouchStateKey)
	// Cred is the caller's own credential as an opaque per-process id (credID), so a refusal marks
	// that credential dead instead of tripping the route for every caller of the endpoint.
	rec := keepalive.Record{
		Key:             key,
		Cred:            credID(pctx.Headers),
		StartedAt:       pctx.StartedAt,
		Body:            pctx.Body,
		Provider:        provider,
		Endpoint:        pctx.Host,
		Route:           pctx.Path,
		Status:          pctx.StatusCode,
		PrefixRewritten: prefixRewritten(pctx),
		Usage: keepalive.Usage{FreshInput: int64(inf.InputTokens), CacheRead: int64(inf.CacheReadTokens),
			CacheWrite: int64(inf.CacheWriteTokens), CacheWrite1h: int64(inf.CacheWrite1hTokens),
			Output: int64(inf.OutputTokens), StopReason: inf.FinishReason},
		UsageOK:           parsercommon.Kind(inf.PresentKinds)&(parsercommon.KindCacheRead|parsercommon.KindCacheWrite) != 0,
		ToolUseNames:      toolUseNames,
		ToolUseIncomplete: false,
		OpenTasks:         openTasks(provider, pctx.Body, identity),
		Policy:            pol,
		Identity:          identity,
		Header:            pctx.Headers,
		Emitter:           em,
		Hold:              hold,
	}
	if touch != nil {
		rec.TouchAlias, rec.TouchAtMs, rec.TouchSeq = touch.alias, touch.atMs, touch.seq
	}
	return rec, true
}

// openTasks reads the open background-task and teammate-wait counts of the request's own body
// (Claude Code's own markers in the transcript), so a thread that is about to wait on a
// background task or a teammate is not classified as an unknown wait (WaitingFor's fallback),
// which the keeper then treats like a wait for a person: it starts the 1-hour probe on a wait
// that returns in seconds, and prices it at the person floor instead of the tool-wait floor.
//
// waitcause.ScanBody fails open (nil) on its own work bound, on server-held history or on a
// panic. nil here means "no result from this body": the keeper falls back to its tracker's
// counts, as before this field existed.
func openTasks(provider bschemas.ModelProvider, body []byte, identity agent.Client) *keepalive.TaskCounts {
	s := waitcause.ScanBody(nil, provider, body, waitcause.ForClient(identity))
	if s == nil {
		return nil
	}
	return &keepalive.TaskCounts{Background: s.OpenBackground, Teammate: s.OpenTeammate}
}

// prefixRewritten reports whether this request's prefix is not the one the thread sent before: the
// client's own compaction, or a fork or rewind that continues another thread's history. Either way a
// cold return here proves nothing about the 1-hour grant (keepalive.Record.PrefixRewritten), so the
// 1-hour probe (resolveOneHourProbe) must not count it as a failure.
//
// The compaction CALL itself is the request that resolves the probe (resolveOneHourProbe runs on
// the first Record of the probe's key and releases it unconditionally), not the post-compaction
// request AfterCompaction marks: requestIsCompactionCall covers that call too, or the probe is
// resolved cold one request early and the post-compaction return proves nothing.
func prefixRewritten(pctx *pipeline.Context) bool {
	if requestIsCompactionCall(pctx) {
		return true
	}
	res, ok := requestThread(pctx)
	if !ok {
		return false
	}
	_, inherits := res.InheritsFrom()
	return res.AfterCompaction || inherits
}
