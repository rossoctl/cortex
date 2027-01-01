package contextguru

import (
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/keepalive"
	cgschema "github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/context-guru/waitcause"
	"github.com/rossoctl/cortex/core/accounting"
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
//
// This used to resolve every field from cache.Resolved() itself, a second copy of
// keepalive.FromConfig's own mapping (cortex#2254). The copy had drifted: a parked policy
// (keepalive/head_ttl_1h/keepalive_one_hour_always all off) came back with every resolved
// default filled in, instead of only the wait plan and the memory guards that FromConfig's doc
// comment says a parked policy keeps; and HeadTTLMinBytes was never zeroed when head_ttl_1h is
// off, where FromConfig's own headTTLMin keeps it at zero so a host that never asked for the
// 1-hour head TTL asks for nothing. FromConfig's doc comment: "Every host that reads the
// document builds its account policy here, so they all resolve the same defaults." This host
// now does too; the wrapper stays named so the many call sites below need no further change.
func cachePolicy(cache cgconfig.CacheConfig) keepalive.Policy {
	return keepalive.FromConfig(cache)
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
// keeper.canSweepAtPing (proxy/keepalive.go).
//
// The generic gate -- kill switch, provider (Anthropic only, because the sweep's question is
// Anthropic only), session and resolved policy -- is keepalive.CanSweepAtPing, shared with the
// proxy (accountant#150 Track B). Only the host-coupled parts stay here: the p.keeper nil guard
// (keep_alive.enabled false: the plugin holds no keeper, so a thread then never keeps anything),
// and keepAliveDisabled() resolving Cortex's own keep-alive kill switch.
//
// The kill-switch gate (SweepAtPingInput.KillSwitchOn) is new here (accountant#150 Track B2), but
// it is not a new off switch: keepalive.Keeper.Start already returns at once when
// keepalive.Disabled(), so Cortex never pinged with CONTEXT_GURU_KEEPALIVE off. The gate only
// stops the sweep from holding conversation copies for pings that never come, which saves memory.
func (p *ContextGuru) canSweepAtPing(session, thread string, provider bschemas.ModelProvider) bool {
	if p.keeper == nil {
		return false
	}
	key := keepalive.Key{Session: session, Thread: thread}
	return keepalive.CanSweepAtPing(keepalive.SweepAtPingInput{
		KillSwitchOn: keepAliveDisabled(),
		OpenAI:       provider == bschemas.OpenAI,
		Session:      session,
		Policy:       p.kaPol,
		ToolSeen:     func() bool { return p.keeper.ToolSeen(key) },
	})
}

// keepAliveDisabled resolves Cortex's keep-alive kill switch. It reads keepalive.Disabled() (the
// CONTEXT_GURU_KEEPALIVE environment variable, "off"/"0"/"false"), the same shared source the
// context-guru proxy uses in proxy/keepalive.go. Before accountant#150 Track B2 the Cortex plugin
// never consulted it; canSweepAtPing now does, so an operator can turn off the ping-time sweep at
// runtime without a reconfigure.
func keepAliveDisabled() bool { return keepalive.Disabled() }

// replayable reports whether pctx's body, path and headers are the bytes that went upstream, and
// whether the library would build a ping in the request's own wire format.
func replayable(pctx *pipeline.Context) bool {
	if _, _, _, translated := pctx.TranslateTarget(); translated {
		return false
	}
	if !pingWireMatches(pctx.Path) {
		return false
	}
	return len(pctx.UpstreamHeaders()) == 0
}

// pingWireMatches reports whether the library reads path as the same wire format this plugin
// does. The library builds a ping's body from the recorded route (cgschema.WireFor), and it reads
// only "/v1/responses" as the Responses API. On another Responses path the ping would carry
// Chat Completions' max_tokens on a Responses body. Codex's chatgpt.com gateway,
// /backend-api/codex/responses, is such a path, and that gateway may also need headers that
// PingHeaders does not copy, such as chatgpt-account-id. A prefixed public path such as
// /openai/v1/responses is another, which was kept alive with that malformed ping before #2449. A
// refused ping marks the held credential dead, so such a request is not kept alive (#1365).
//
// TestRecordForSkipsCodexsChatGPTGateway fails if a library bump makes WireFor read Codex's path,
// so lifting this is a decision. It needs a capture of what that gateway accepts, not only the
// library change.
func pingWireMatches(path string) bool {
	if _, api := dialectFor(path); api == "responses" {
		return cgschema.IsResponses(cgschema.WireFor("", path))
	}
	return true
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
//   - a request on a path the library reads as another wire format than this plugin does is not
//     recorded, for the same reason: its ping would be malformed (pingWireMatches). Codex logged in
//     with ChatGPT is one.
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
	// Set in OnRequest, before stripOwnHeaders. No stash (OnRequest did not reach it) is false: today's behavior.
	compaction := pipeline.GetState[cgCompaction](pctx, cgCompactionStateKey)
	// Cred is the caller's own credential as an opaque per-process id (credID), so a refusal marks
	// that credential dead instead of tripping the route for every caller of the endpoint.
	rec := keepalive.Record{
		Key:        key,
		Compaction: compaction != nil && compaction.on,
		Cred:       credID(pctx.Headers),
		StartedAt:  pctx.StartedAt,
		Body:       pctx.Body,
		Provider:   provider,
		Endpoint:   pctx.Host,
		Route:      pctx.Path,
		Status:     pctx.StatusCode,
		Usage: keepalive.Usage{FreshInput: int64(inf.InputTokens), CacheRead: int64(inf.CacheReadTokens),
			CacheWrite: int64(inf.CacheWriteTokens), CacheWrite1h: int64(inf.CacheWrite1hTokens),
			Output: int64(inf.OutputTokens), StopReason: inf.FinishReason},
		UsageOK:           parsercommon.Kind(inf.PresentKinds)&(parsercommon.KindCacheRead|parsercommon.KindCacheWrite) != 0,
		ToolUseNames:      toolUseNames,
		ToolUseIncomplete: false,
		OpenTasks:         openTasks(provider, pctx.Body, identity),
		Policy:            pol,
		Identity:          identity,
		Header:            pingHeader(pctx),
		Emitter:           em,
		Hold:              hold,
		// ParentThread is this request's own thread.parent, the SAME raw value
		// accounting.ThreadOf(pctx) gives the request's own accountant.Thread (plugin.go's
		// OnRequest already finalized it with SetAccountingThread before OnFinish runs, so this
		// read is the request's final answer, not a second resolution of it). "" when the thread
		// has no parent. The keeper carries it on the entry this request establishes, so a later
		// ping's report names the same thread.parent (context-guru#1915).
		ParentThread: accounting.ThreadOf(pctx).Parent,
		// Project is the raw project this request named, the same lookup
		// core/plugins/inferenceparser's hostFacts uses for the request's own event
		// (apply.ProjectFor on pctx.ClientBody(), never pctx.Body, which the engine may have
		// rewritten): "" when the client named none. Carried on the entry the same way, so a
		// later ping's report names the same project_hash (context-guru#1915).
		Project: apply.ProjectFor(provider, pctx.ClientBody()),
	}
	if touch != nil {
		rec.TouchAlias, rec.TouchAtMs, rec.TouchSeq = touch.alias, touch.atMs, touch.seq
	}
	return rec, true
}

// recordAndStore is recordFor plus the write-through Store assignment (context-guru#1597):
// recordKeepAlive's own two steps, pulled into one function so hostcheck_test.go exercises the
// same write-through recordKeepAlive does, instead of a copy that would miss a regression there
// (cortex#2323, review finding).
func (p *ContextGuru) recordAndStore(pctx *pipeline.Context, sid string, hold func() dispatch.Ref,
	em cgcomponents.Emitter) (keepalive.Record, bool) {
	r, ok := recordFor(pctx, sid, p.kaPol, hold, em)
	if !ok {
		return keepalive.Record{}, false
	}
	r.Store = p.store
	return r, true
}

// touchInputFrom builds the keepalive.TouchInput that Keeper.Touch needs from r, the mapping
// recordFor already computed, plus the pieces Touch owns the step order of (context-guru#1818,
// landed in #1821). Before this, recordKeepAlive called Keeper.Record directly with r.Policy
// already resolved to the account's own cache policy: no time-window downgrade (#858/#1227) and
// no learned campaign ever applied to it, because this plugin called neither
// keepalive.ResolveWithWindows nor a campaign scorer anywhere. Routing through Touch is a real
// behavior change, not only a dedup -- confirmed with the user before landing (issue thread for
// context-guru#1818's Cortex follow-up).
//
// Every hook below maps to a piece this plugin genuinely has, or genuinely does not:
//   - MayHold is always true: keepalive.MayHoldCredentials's own doc says a library host like
//     Cortex never asks the audit-sink question, because its own dispatcher resolves the
//     credential (unlike the standalone proxy, which can run hosted and multi-tenant).
//   - Ended and ManualHoldRequested are always false: this plugin has no client-lifecycle signal
//     and no manual-hold header (the proxy's Ping button) of its own, so Touch's documented
//     fallback for each (not yet ended; did not ask) is exactly today's absence of the feature,
//     unchanged.
//   - Campaign is nil: this plugin has no learned-campaign state (the proxy's predictive.go);
//     nil is Touch's own documented "never scored" fallback.
//   - CauseOf and OneHourTier call k.WaitingFor and k.OneHourTier, the same *keepalive.Keeper
//     methods the proxy's own CauseOf/OneHourTier hooks call (proxy/keepalive.go) -- already
//     public, already host-agnostic, nothing new.
//   - Resolve calls keepalive.Resolve with no Strategies, Campaign or Override: this plugin has
//     no tenant strategy chain, no campaign and no admin override to supply yet. Resolve still
//     corrects the one thing a bare pass-through missed -- an OpenAI account's Idle, which
//     keepalive.Resolve derives from Policy.OpenAIIdle and this plugin's r.Policy never carried
//     through before.
//   - MarkRecording is nil: this plugin has no depart-on-panic discipline of its own (unlike the
//     proxy's recordTouch) that needs to know the hand-off to Record happened.
func touchInputFrom(k *keepalive.Keeper, r keepalive.Record) keepalive.TouchInput {
	cred := r.Cred
	return keepalive.TouchInput{
		Key: r.Key, StartedAt: r.StartedAt, Body: r.Body, Compaction: r.Compaction,
		TouchAlias: r.TouchAlias, TouchAtMs: r.TouchAtMs, TouchSeq: r.TouchSeq,
		Provider: r.Provider, Endpoint: r.Endpoint, Route: r.Route, Status: r.Status,
		Usage: r.Usage, UsageOK: r.UsageOK,
		ToolUseNames: r.ToolUseNames, ToolUseIncomplete: r.ToolUseIncomplete,
		Open:     r.OpenTasks,
		Account:  r.Policy,
		Identity: r.Identity, Client: r.Client, Preset: r.Preset, Header: r.Header,
		Store: r.Store, Emitter: r.Emitter,
		// ParentThread and Project are Record.ParentThread/.Project verbatim (context-guru#1915):
		// this request's own thread.parent and project, carried through Touch the same way every
		// other request fact above is.
		ParentThread: r.ParentThread, Project: r.Project,
		MayHold: true,
		CauseOf: func(o *keepalive.TaskCounts) string {
			return k.WaitingFor(r.Key, r.Identity, r.ToolUseNames, r.ToolUseIncomplete, r.Usage.StopReason, r.UsageOK, o)
		},
		OneHourTier: func() bool {
			return k.OneHourTier(r.Key, r.Body, r.Usage, r.UsageOK, r.Provider)
		},
		Resolve: func(pol keepalive.Policy, ignoreWindows bool) (keepalive.Policy, string) {
			return keepalive.Resolve(pol, keepalive.ResolveInput{
				OpenAI: r.Provider == bschemas.OpenAI, Now: time.Now(), IgnoreWindows: ignoreWindows,
			})
		},
		Cred: func() string { return cred },
		Hold: r.Hold,
	}
}

// recordKeepAlive returns the function OnFinish wires onto lifecycle.Fin.Touch (context-guru#1811):
// the step that hands a finished request to the keep-alive. *recorded is set to true right before
// p.keeper.Touch runs (which ends, on every path, in a call to Keeper.Record), so OnFinish's own
// deferred Depart (on `arrived`) knows Record already departed this request's arrival and must
// not depart it a second time.
//
// It is called at most once per request, either as Fin.Touch (from inside lifecycle.Finish, for a
// request the engine ran on) or directly by finishEngine (for one it did not): either way the
// keep-alive sees the same request it always did, recordFor's own checks (sid, inference, replay,
// thread key) decide whether that request is worth tracking, same as before this call moved onto
// Touch.
func (p *ContextGuru) recordKeepAlive(pctx *pipeline.Context, sid string, recorded *bool) func() {
	return func() {
		if p.keeper == nil || pipeline.GetState[kaShadow](pctx, kaShadowStateKey) != nil {
			return
		}
		hdr := pctx.Headers
		scheme, host, base := pctx.Scheme, pctx.Host, basePathOf(pctx.Path)
		disp := p.disp
		// recordAndStore's own Store assignment carries the thread's 1-hour state
		// (keepalive.Keeper.OneHourFirstStore, oneHourFirstFor above) across a restart: Record's
		// write-through keeps it current (context-guru#1597).
		r, ok := p.recordAndStore(pctx, sid, func() dispatch.Ref { return disp.holdAt(scheme, host, base, hdr) },
			p.pingEmitter(pctx, sid))
		if !ok {
			return
		}
		*recorded = true
		p.keeper.Touch(touchInputFrom(p.keeper, r))
		p.fillKeeperFacts(pctx, r)
		// Updates the open-task tracker with THIS response's own body, strictly after Record:
		// Record's own WaitingFor call already read waits.OpenCounts (keepalive.Options.OpenTasks)
		// for this response, as the state "as of the request before" (#2154). Observing here first
		// would let a response see its own open tasks a turn early.
		if p.waits != nil {
			obs := p.waits.Observe(r.Key.Tenant, r.Key.Session, r.Key.Thread, r.Provider, pctx.Body, waitcause.ForClient(r.Identity))
			p.waits.RecordOutcome(r.Key.Tenant, r.Key.Session, r.Key.Thread, obs.MsgCount, r.Status)
		}
	}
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

// cgCompaction is whether the request is the client's own compaction. OnRequest computes it once, on the body as
// received and before stripOwnHeaders deletes x-context-guru-request-kind. OnFinish reads it back for the
// keep-alive record (keepalive.Record.Compaction, context-guru#1858).
type cgCompaction struct{ on bool }

// cgCompactionStateKey is this plugin's key for cgCompaction (see pipeline.SetState).
const cgCompactionStateKey = "context-guru-client-compaction"
