package contextguru

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/bodystash"
	"github.com/rossoctl/context-guru/cheapmodel"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/llmclient"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/tidwall/gjson"
)

// The incoming model for an Anthropic Messages request, and the prefix asker the summarizer
// needs on that dialect. llmclient speaks only OpenAI Chat Completions, so without this every
// model.source: incoming component (cache_aware_summarizer and extract_llm among them) has no
// model on Claude Code's traffic and does nothing. This is the engine proxy's arrangement
// (proxy/proxy.go incomingModel, proxy/prefixask.go), rebuilt on Cortex's dispatcher:
//
//   - cheapmodel.Anthropic is the client: the request's own endpoint, credential and model.
//   - The credential is HELD, not borrowed for one request. cache_aware_summarizer's call is
//     detached: the turn that crosses the threshold commissions it in a goroutine with a 300 s
//     budget and forwards unchanged, so a hold released when the request returns would be gone
//     before the call is sent. One hold per credential, reused, released incomingHoldTTL after
//     its last use (the engine proxy's IncomingRefTTL), and all of them at Shutdown.
//   - On Anthropic the summarizer asks through a components.PrefixAsker: one question appended
//     to the previous turn's FORWARDED body, so the provider's prompt cache serves the whole
//     transcript. The plugin keeps that body in a bodystash.Stash.
//   - Each call is reported to the request it was made for as a KindSpend op, as cgModel does
//     for the OpenAI path (meteredDispatcher) — except a call the keeper already books on a ping
//     row, which neither reports (rossoctl/cortex#2199).

// incomingHoldTTL is how long a caller's credential stays held after the last request that used
// it. Matches the engine proxy's IncomingRefTTL.
const incomingHoldTTL = 2 * time.Hour

// holdSweepInterval is how often credHolds checks every held credential for incomingHoldTTL,
// independent of traffic. Without this, a hold already past its TTL was only ever noticed
// (and released) by `hold`, so it is in `hold`'s request path: on a quiet installation with no
// later Anthropic request, a masked credential stayed held — and the session's forwarded-body
// stash beside it — for as long as the process ran (review finding). The sweep bounds that to
// one interval past the TTL, whether or not any request arrives.
const holdSweepInterval = 10 * time.Minute

// credHolds drives the periodic sweep of the dispatcher's incoming-model holds. The dedup-by-
// credential and the idle-TTL expiry themselves live in the dispatcher's table (the generic
// dispatchhost.HeldTable, accountant#150 Track B); this type owns only the sweep
// goroutine's lifecycle, so a hold idle past incomingHoldTTL is released on a timer even with no
// later request. One per plugin instance.
type credHolds struct {
	d *cortexDispatcher

	sweepStop chan struct{}
	sweepDone chan struct{}
}

func newCredHolds(d *cortexDispatcher) *credHolds {
	return &credHolds{d: d}
}

// startSweep releases every hold idle past incomingHoldTTL, once now and then every
// holdSweepInterval, until stopSweep runs. Starting it twice on one credHolds (without an
// intervening stopSweep) panics on the closed channel, the same guard releaseAll-after-Shutdown
// would need; callers hold one credHolds per plugin instance and call this at most once, from
// Init.
func (h *credHolds) startSweep() {
	h.sweepStop = make(chan struct{})
	h.sweepDone = make(chan struct{})
	h.d.held.Sweep(time.Now())
	go func() {
		defer close(h.sweepDone)
		t := time.NewTicker(holdSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				h.d.held.Sweep(time.Now())
			case <-h.sweepStop:
				return
			}
		}
	}()
}

// stopSweep stops the sweep goroutine and waits for it to exit, so a Shutdown that calls
// releaseAll right after never races the sweep's own release of the same holds. A credHolds
// that never had startSweep called (no Init ran, as in a test built directly with
// newCredHolds) has a nil sweepStop, so this is a no-op rather than a nil-channel block.
func (h *credHolds) stopSweep() {
	if h.sweepStop == nil {
		return
	}
	close(h.sweepStop)
	<-h.sweepDone
}

// hold returns the Ref for this request's endpoint and credential, deduped: a session holds one
// copy of its key however many requests it makes. The dedup and the idle-TTL expiry are the
// dispatcher's table (dispatchhost.HeldTable); the TTL refreshes on this hold AND on
// every Do that uses the ref, so a long detached call does not lose its credential mid-flight
// (accountant#150 Track B2, a drift fix Cortex gains with the shared holder).
func (h *credHolds) hold(pctx *pipeline.Context) dispatch.Ref {
	return h.d.incoming(pctx.Scheme, pctx.Host, basePathOf(pctx.Path), pctx.Headers)
}

// releaseAll releases every incoming-model hold at Shutdown: on a hot-reload this instance is the
// old one, which must hold no caller credential.
func (h *credHolds) releaseAll() {
	h.d.held.ReleaseIncoming()
}

// anthropicIncoming returns the agent's own model for an Anthropic request. ok is false when the
// request carries no credential or names no model.
func (p *ContextGuru) anthropicIncoming(pctx *pipeline.Context) (cheapmodel.Anthropic, bool) {
	if p.holds == nil || pctx.Host == "" || !hasCredential(pctx) {
		return cheapmodel.Anthropic{}, false
	}
	model := modelFromBody(pctx.Body)
	if model == "" {
		return cheapmodel.Anthropic{}, false
	}
	ref := p.holds.hold(pctx)
	d := meteredDispatcher{
		cortexDispatcher: p.holds.d,
		host:             pctx.Host,
		model:            model,
		report:           pctx.OpReporter(),
		lateDropped:      &p.lateModelCalls,
	}
	return cheapmodel.Anthropic{D: d, Ref: ref, Model: model}, true
}

func hasCredential(pctx *pipeline.Context) bool {
	if pctx.Headers == nil {
		return false
	}
	for _, name := range authHeaderNames {
		if pctx.Headers.Get(name) != "" {
			return true
		}
	}
	return false
}

// meteredDispatcher reports each call it sends as a KindSpend op on the request it was made for,
// from the usage block of the Anthropic response, as cgModel.Complete does from llmclient's. Like
// cgModel, it captures pctx, dryRun and the late-drop counter on the request goroutine. A call
// that returns after the request was accounted is booked by the accountant as a detached spend
// (pipeline.LateOpsAccountant); one that it cannot book is counted in lateDropped.
//
// A call made with a components.BilledElsewhere ctx (rossoctl/cortex#2199) is not booked here:
// when it replaces a ping (a committed summary substitute, a sweep question that renewed the
// cache), the keeper books it on that ping row, and booking it here too would count it twice. A
// marked call that does NOT replace the ping is booked by nobody here — ContextGuru.OnRequest
// (plugin.go) registers billedElsewhereCallback on ctx before this, precisely for that case
// (rossoctl/context-guru#1590).
type meteredDispatcher struct {
	*cortexDispatcher
	host, model string
	report      pipeline.OpReporter
	lateDropped *atomic.Int64
}

func (m meteredDispatcher) Do(ctx context.Context, req dispatch.Request) (dispatch.Response, error) {
	resp, err := m.cortexDispatcher.Do(ctx, req)
	if err != nil || resp.Status < 200 || resp.Status > 299 {
		return resp, err
	}
	if cgcomponents.BilledElsewhere(ctx) {
		return resp, err
	}
	if call, ok := anthropicCall(resp.Body, m.host, m.model); ok {
		accepted := m.report.Report(accountant.Operation{
			Kind: accountant.KindSpend,
			Call: &call,
		})
		if !accepted && m.lateDropped != nil {
			m.lateDropped.Add(1)
		}
	}
	return resp, err
}

// billedElsewhereCallback returns a components.BilledElsewhereCallback (rossoctl/cortex#2199)
// that books usage report, lateDropped, host and model would have booked it with, had the call
// not been marked components.WithBilledElsewhere in the first place. ContextGuru.OnRequest
// registers it on ctx, with this request's own incoming host and model, before the engine runs —
// meteredDispatcher.Do and cgModel.Complete both skip booking a marked call on the assumption
// that the keeper's own ping row covers it instead; the library calls this back when that
// assumption turns out wrong (a summary substitute or sweep question that did not end up
// replacing the ping, or a panic that skipped the usual booking), so the call is still booked
// once, here, rather than nowhere (rossoctl/context-guru#1590).
func billedElsewhereCallback(report pipeline.OpReporter, lateDropped *atomic.Int64,
	host, model string) cgcomponents.BilledElsewhereCallback {
	return func(_ context.Context, usage cgcomponents.PrefixUsage) {
		accepted := report.Report(accountant.Operation{
			Kind: accountant.KindSpend,
			Call: &accountant.ModelCall{
				Host:  host,
				Model: model,
				Usage: accountant.CallUsage{
					Usage: accountant.Usage{
						Input:        usage.Fresh,
						CacheRead:    usage.CacheRead,
						CacheWrite:   usage.CacheWrite,
						CacheWrite1h: usage.CacheWrite1h,
					},
					Output: usage.Output,
				},
			},
		})
		if !accepted && lateDropped != nil {
			lateDropped.Add(1)
		}
	}
}

// anthropicCall reads the billed usage of one Anthropic Messages response. ok is false when the
// body has no usage, so nothing is reported for a call that billed nothing.
func anthropicCall(body []byte, host, model string) (accountant.ModelCall, bool) {
	var r struct {
		Model string `json:"model"`
		Usage struct {
			Input         int `json:"input_tokens"`
			CacheRead     int `json:"cache_read_input_tokens"`
			CacheWrite    int `json:"cache_creation_input_tokens"`
			Output        int `json:"output_tokens"`
			CacheCreation struct {
				Ephemeral1h int `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &r) != nil {
		return accountant.ModelCall{}, false
	}
	u := r.Usage
	if u.Input == 0 && u.CacheRead == 0 && u.CacheWrite == 0 && u.Output == 0 {
		return accountant.ModelCall{}, false
	}
	if r.Model != "" {
		model = r.Model
	}
	return accountant.ModelCall{
		Host:  host,
		Model: model,
		Usage: accountant.CallUsage{
			Usage: accountant.Usage{
				Input:        u.Input,
				CacheRead:    u.CacheRead,
				CacheWrite:   u.CacheWrite,
				CacheWrite1h: min(u.CacheCreation.Ephemeral1h, u.CacheWrite),
			},
			Output: u.Output,
		},
	}, true
}

// chatCall reads the billed usage of one Chat-Completions-shaped response
// (prompt_tokens/completion_tokens) -- the dialect anthropicCall cannot read, since its own usage
// block uses Anthropic's and the Responses API's shared field names (input_tokens/output_tokens)
// instead. llmclient.ChatUsage is the one definition of that shape already in this package
// (cgModel.Complete unmarshals a Chat Completions usage block into it); reused here rather than a
// second, by-hand copy of its fields, for the expand loop's own round accounting (plugin_expand.go,
// cortex#2530 item 4). ok is false when the body has no usage, so nothing is reported for a call
// that billed nothing.
func chatCall(body []byte, host, model string) (accountant.ModelCall, bool) {
	var r struct {
		Model string              `json:"model"`
		Usage llmclient.ChatUsage `json:"usage"`
	}
	if json.Unmarshal(body, &r) != nil {
		return accountant.ModelCall{}, false
	}
	u := r.Usage
	if u.PromptTokens == 0 && u.CompletionTokens == 0 {
		return accountant.ModelCall{}, false
	}
	if r.Model != "" {
		model = r.Model
	}
	cached := min(u.CachedTokens(), u.PromptTokens)
	return accountant.ModelCall{
		Host:  host,
		Model: model,
		Usage: accountant.CallUsage{
			Usage:  accountant.Usage{Input: u.PromptTokens - cached, CacheRead: cached},
			Output: u.CompletionTokens,
		},
	}, true
}

// usageForWire reads one response body's billed usage under the dialect wire names (schema.WireFor):
// chatCall for Chat Completions (wire "openai"), anthropicCall for Anthropic and the Responses API
// alike, since both of those use the same input_tokens/output_tokens field names. Used by the
// expand loop's own round accounting (plugin_expand.go's bookExpandRounds, cortex#2530 item 4),
// which -- unlike anthropicIncoming's own calls, always Anthropic -- can run on any dialect
// dialectFor names.
func usageForWire(wire string, body []byte, host, model string) (accountant.ModelCall, bool) {
	if wire == schema.WireOpenAI {
		return chatCall(body, host, model)
	}
	return anthropicCall(body, host, model)
}

// Stash bounds. The engine proxy stashes no body over 1.5 MB, which is about 375k tokens of
// Claude Code traffic: below the 900k at which the summarizer fires on a 1M window, so there the
// ask would never find a prefix. These are sized for that window. Only main-agent bodies are
// stashed here, one entry per session; see subagentStash below for Task subagents.
const (
	maxStashSessions = 16
	maxStashBody     = 8 << 20
	maxStashBytes    = 96 << 20
)

// Subagent stash bounds (cortex#2289). A SECOND, smaller store, so a burst of short-lived
// subagent threads can never evict the main thread's entry out of the store above. Measured on
// the context-guru proxy: 114 of 122 subagent threads stayed under 100k tokens (about 0.4 MB),
// and the largest reached 322k, so maxSubagentStashBody keeps the same per-body cap as the main
// store rather than a tighter one.
const (
	maxSubagentStashSessions = 8
	maxSubagentStashBody     = 8 << 20
	maxSubagentStashBytes    = 32 << 20
)

// newSentStash is the main-agent store, context-guru's bodystash.Stash with this plugin's own
// bounds (bodystash.NewBounded keeps a host's own calibrated numbers unchanged).
func newSentStash() *bodystash.Stash {
	return bodystash.NewBounded(maxStashSessions, maxStashBody, maxStashBytes)
}

// newSubagentSentStash is the second, smaller store for Task subagent threads (cortex#2289).
func newSubagentSentStash() *bodystash.Stash {
	return bodystash.NewBounded(maxSubagentStashSessions, maxSubagentStashBody, maxSubagentStashBytes)
}

// pendingBody is OnRequest's snapshot of the body this plugin received, kept on the REQUEST's
// own pctx (pipeline.SetState) rather than in a map keyed by session. A session-keyed map let
// two requests sharing one session id (Claude Code's one-shot calls, the main turn) overlap in
// flight and clobber each other's entry, pairing one request's received body with a different
// request's forwarded body (review finding). pctx is single-threaded per request, so keying on
// it makes the pairing exact by construction. See the comment where OnRequest sets this.
type pendingBody struct {
	body []byte
}

// pendingBodyStateKey is this plugin's pipeline.SetState key for pendingBody.
const pendingBodyStateKey = "context-guru-pending-body"

// stashSent stores a finished main-agent request's two bodies for the next turn's prefix ask.
// Only a 200 is a valid prefix: a rejected send populated no prompt cache. pctx.Body in OnFinish
// is the body that went upstream. A shadow run (on_error: observe) sent the client's body, which
// is still pctx.Body, so the stash matches what upstream cached in that case too.
//
// KEYED BY THREAD: thread.Key(session, thread), the engine session key and the thread this
// request's OnRequest used (cgThread). With Opts.ThreadOf set, the engine asks with that key
// (cache_aware_summarizer, extract_sweep), and context-guru-proxy stashes under it too. A
// session-keyed stash was right only on the primary thread: after a rewind the main conversation
// moves to a p: thread, and every prefix ask there found nothing, so its summary never came.
// thread.Key gives the session itself for the primary thread, so that key is unchanged.
//
// A tool-less request on a NON-PRIMARY thread is not stashed (review finding): a session's side
// calls (a title, a permission check) are always such threads, and the stash holds only
// maxStashSessions entries. The primary thread is stashed regardless of tools, as main did before
// this PR: an Anthropic client that declares no tools at all (a plain chat app through Cortex)
// still gets its prefix ask stashed, and so still gets a summary.
//
// Nothing is stashed for a redirected request (review finding): inference-router runs after
// context-guru (agentop server add appends it last), so the incoming-model hold this plugin took
// in OnRequest is always on the host and credential the CLIENT named — captured before any
// redirect — while pctx.Body by OnFinish can be inference-router's own rewrite of what actually
// went out (a different host, possibly a translated model name). A prefix ask on the next turn
// would then send that routed body, under the routed model's shape, to the client's ORIGINAL
// host, which may not recognise it. Whether the incoming model should instead follow the
// redirect is a product question (does context-guru's own side-channel traffic mean to honor a
// routing rule meant for the agent's main traffic, or always reach the agent's real endpoint?)
// this fix does not answer; it only removes the concrete risk of sending a mismatched body.
// pctx.Redirected stays false under on_error: observe and after a refused redirect, so neither
// case is affected.
//
// A SUBAGENT'S REQUEST IS STASHED TOO (cortex#2289), in subagentStash rather than stash: the
// sweep's ping-time question reads whichever store holds the thread's key (prefixAsker, below),
// and a second, smaller store keeps subagent churn from evicting the main thread's entry out of
// the one above.
func (p *ContextGuru) stashSent(pctx *pipeline.Context) {
	pre := pipeline.GetState[pendingBody](pctx, pendingBodyStateKey)
	if pre == nil || p.stash == nil || pctx.StatusCode != 200 || pctx.Redirected() {
		return
	}
	th := pipeline.GetState[cgThread](pctx, cgThreadStateKey)
	if th == nil || (th.id != thread.Primary && !gjson.GetBytes(pre.body, "tools.0").Exists()) {
		return
	}
	provider, _ := dialectFor(pctx.Path)
	store := p.stash
	if isSubagent(pctx) {
		store = p.subagentStash
	}
	store.Put(thread.Key(th.session, th.id), provider, pre.body, pctx.Body)
}

// prefixAsker is the components.PrefixAsker the engine receives on an Anthropic request.
// stash holds main-agent bodies, subagentStash holds Task subagent bodies (cortex#2289): a
// thread key lives in exactly one of the two, by construction (stashSent, above), so looking it
// up in both and using whichever has it is enough to pick the matching store.
type prefixAsker struct {
	stash, subagentStash *bodystash.Stash
	cli                  cheapmodel.Anthropic
}

// Also implements components.PrefixCoveredAsker (AskCovered, below): usePrefixAsk makes this
// the engine's only path on Anthropic, where the call runs detached, so the check-then-ask race
// PrefixCoveredAsker exists to close is live here, not theoretical.
var _ cgcomponents.PrefixCoveredAsker = prefixAsker{}

// storeFor is whichever of the two stores holds session's entry, nil if neither does.
func (p prefixAsker) storeFor(session string) *bodystash.Stash {
	if p.stash != nil && p.stash.Has(session) {
		return p.stash
	}
	if p.subagentStash != nil && p.subagentStash.Has(session) {
		return p.subagentStash
	}
	return nil
}

func (p prefixAsker) Ask(ctx context.Context, session, ask string) (string, cgcomponents.PrefixUsage, error) {
	store := p.storeFor(session)
	if store == nil {
		return "", cgcomponents.PrefixUsage{}, cgcomponents.ErrNoPrefix
	}
	body := store.Get(session)
	if len(body) == 0 {
		return "", cgcomponents.PrefixUsage{}, cgcomponents.ErrNoPrefix
	}
	reply, u, err := p.cli.CompletePrefixed(ctx, body, ask)
	return reply, cgcomponents.PrefixUsage(u), err
}

func (p prefixAsker) CoversSpan(session string, count int, hash string) bool {
	store := p.storeFor(session)
	if store == nil {
		return true
	}
	return store.CoversSpan(session, count, hash)
}

// AskCovered implements components.PrefixCoveredAsker: the engine's only path on Anthropic
// (usePrefixAsk), where the call runs detached, so a plain CoversSpan-then-Ask would read the
// stash twice and could ask over a body a concurrent put already replaced (the race
// PrefixCoveredAsker's doc describes). SnapshotRead checks and reads under one lock instead.
func (p prefixAsker) AskCovered(ctx context.Context, session string, count int, hash, ask string) (string, cgcomponents.PrefixUsage, error) {
	store := p.storeFor(session)
	if store == nil {
		return "", cgcomponents.PrefixUsage{}, cgcomponents.ErrNoPrefix
	}
	body, _, err := store.SnapshotRead(session, count, hash)
	if err != nil {
		return "", cgcomponents.PrefixUsage{}, err
	}
	reply, u, err := p.cli.CompletePrefixed(ctx, body, ask)
	return reply, cgcomponents.PrefixUsage(u), err
}
