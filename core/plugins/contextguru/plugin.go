// Package contextguru is an outbound AuthBridge plugin that compacts an agent's
// LLM request context before it is forwarded upstream, using the embedded
// github.com/rossoctl/context-guru engine. It runs in the pre-LLM hook
// (OnRequest): it hands the outbound request body to apply.BodyWithModel, and if
// the engine rewrote it (dropped/reduced tool outputs, injected cache_control,
// etc.) it replaces the body via pctx.SetBody. OnResponse is a pass-through in
// v1 — model-driven restoration/expand is a later integration.
//
// It is a request-body writer, and request-body writers chain: it may share the
// outbound chain with tool-prune or any other, each seeing the body as the one
// before it left it. It declares RequiresAny: [inference-parser] so a parser
// establishes the request is an inference call before it runs.
//
// LLM-backed engine components (summarize, extract:code) are optional: configure
// a `cheap_model:` block to enable a static cheap model, and the plugin also
// reconstructs the agent's own "incoming" model from the live request so a
// component with model.source: incoming can reuse it. With no model available
// those components degrade to deterministic/no-op.
package contextguru

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/llmclient"
	"github.com/rossoctl/cortex/core/parse/inference"
	"github.com/rossoctl/cortex/core/parse/inference/bifrostprovider"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/plugins/internal/cgfingerprint"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/agent"
	agentall "github.com/rossoctl/context-guru/agent/all"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/bodystash"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/compactionpoint"
	cgcomponents "github.com/rossoctl/context-guru/components"
	_ "github.com/rossoctl/context-guru/components/offload"  // also registers the offload components
	_ "github.com/rossoctl/context-guru/components/reformat" // register reformat components
	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/models"
	"github.com/rossoctl/context-guru/modes"
	"github.com/rossoctl/context-guru/schema"
	cgstore "github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/rossoctl/context-guru/waitcause"
	yaml "gopkg.in/yaml.v3"
)

// sentinelHeader is set on the plugin's own outbound LLM calls (via llmclient) so
// that if such a call ever transits this forward proxy, OnRequest short-circuits
// instead of recursing. Belt-and-suspenders alongside llmclient's standalone
// http.Client, which does not route back through the listener.
const sentinelHeader = "X-Context-Guru-LLM"

// defaultModelTimeout bounds a single engine LLM call (summarize/extract). It is
// generous because summarize compresses a whole trajectory in one call; the
// engine sets its own shorter context deadlines on top.
const defaultModelTimeout = 150 * time.Second

// modelConfig defines the optional static "cheap" model the LLM-backed engine
// components (extract:code, summarize) call. Absent → those components degrade
// to deterministic. The wire is always OpenAI-compatible chat-completions
// (llmclient POSTs base_url + "/v1/chat/completions"); point base_url at any
// OpenAI-compatible endpoint (ollama /v1, a litellm proxy, vLLM, OpenAI, …).
type modelConfig struct {
	BaseURL   string `json:"base_url"`   // e.g. http://cheap-llm.svc:8000  (/v1/chat/completions appended)
	Model     string `json:"model"`      // e.g. gpt-4o-mini
	APIKey    string `json:"api_key"`    // optional bearer
	MaxTokens int    `json:"max_tokens"` // completion cap; 0 → 4096
	TimeoutMs int    `json:"timeout_ms"` // per-call ceiling; 0 → defaultModelTimeout
	// MaxConcurrent bounds concurrent calls to this static model, process-wide, across every
	// request. 0 → defaultModelMaxConcurrent (4) -- the same default as context-guru-proxy's
	// --cheap-model-concurrent flag, which this mirrors (cortex has no equivalent today
	// otherwise: an unbounded number of concurrent summarize/extract calls could fire).
	MaxConcurrent int `json:"max_concurrent"`
}

// defaultModelMaxConcurrent mirrors context-guru-proxy's --cheap-model-concurrent default.
const defaultModelMaxConcurrent = 4

// logEmitter is context-guru's telemetry sink: it logs what the engine did on
// each request so operators can observe the plugin from AuthBridge's own logs
// (per-request summary at INFO, per-component detail at DEBUG). Passed to
// cfg.Build so every pipeline run reports through it.
type logEmitter struct{}

func (logEmitter) Component(r cgcomponents.Report) {
	if r.Skipped {
		return
	}
	slog.Debug("context-guru component",
		"component", r.Component, "kind", r.Kind,
		"tokensBefore", r.TokensBefore, "tokensAfter", r.TokensAfter, "saved", r.Saved(),
		"reverted", r.Reverted, "irreversible", r.Irreversible, "err", r.Err)
}

func (logEmitter) Run(r cgcomponents.RunReport) {
	if r.TokensAfter >= r.TokensBefore {
		return // nothing saved — stay quiet
	}
	fired := make([]string, 0, len(r.Components))
	for _, c := range r.Components {
		if !c.Skipped && !c.Reverted {
			fired = append(fired, c.Component)
		}
	}
	slog.Info("context-guru compacted request",
		"session", r.Session, "tokensBefore", r.TokensBefore, "tokensAfter", r.TokensAfter,
		"tokensSaved", r.Saved(), "pctSaved", pct(r.TokensBefore, r.TokensAfter), "components", fired)
}

// KeepAlivePing logs each ping. It carries no header and no body. pingEmitter adds the
// accountant's record (ping.go); with no accountant host wired this line is the only record.
func (logEmitter) KeepAlivePing(r cgcomponents.KeepAliveReport) {
	slog.Info("context-guru keep-alive ping", "session", r.Session, "model", r.Model,
		"ping", r.Pings, "cacheRead", r.CacheRead, "cacheWrite", r.CacheWrite,
		"output", r.Output, "costUSD", r.CostUSD, "status", r.Status, "ms", r.DurationMs)
}

func pct(before, after int) string {
	if before <= 0 {
		return "0%"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(before-after)/float64(before))
}

// contextGuruConfig is the plugin's config subtree. Plugin-only keys (paths,
// model) sit alongside `engine`, the native context-guru config passed verbatim
// to config.LoadBytes (preset / pipeline / per-component blocks incl. marker_mode
// / store).
type contextGuruConfig struct {
	// CheapModel is the optional static cheap model for LLM-backed components. Named
	// cheap_model, not model: context-guru-proxy's own name for the same concept is
	// CHEAP_MODEL*, and the "cheap" is load-bearing -- it is never the agent's own model
	// (that one is model.source: incoming, reconstructed from the live request, not configured
	// here at all).
	CheapModel *modelConfig    `json:"cheap_model"`
	Engine     json.RawMessage `json:"engine"`
	// ContextWindow says where model windows come from, for the engine's fraction triggers.
	ContextWindow windowsConfig `json:"context_window"`
	// CacheMode overrides whether the engine places prompt-cache breakpoints on the outbound
	// request at all: "auto" (default), "on" or "off". It is apply.Opts.CacheMode, threaded
	// through unchanged -- the SAME field and the SAME three values as context-guru-proxy's
	// CACHE_MODE environment variable, so a value means the same thing in both. "" behaves as
	// "auto", exactly as an unset CacheMode always has. Validated at Configure.
	CacheMode string `json:"cache_mode"`
	// StateDBPath overrides where the session-state database is kept (stateDBFor). "" keeps the
	// default: ~/.cortex on a local install, otherwise os.UserCacheDir(). Set this when the default
	// locations are not writable, for example in a sandboxed or embedded host. Unlike the default,
	// a path set here that cannot be opened is a Configure error, not a silent fallback to memory.
	StateDBPath string `json:"state_db_path"`
}

// inferencePaths are the request paths this plugin acts on. Hardcoded, not configurable:
// nothing in this repo's tests, docs or deploy manifests has ever overridden it, and
// context-guru-proxy has no equivalent knob either -- it hardcodes its own routes
// (/openai, /anthropic, /healthz, /stats, /expand) the same way, because the whole point of
// that binary is to always run the engine on them. See gated.
var inferencePaths = []string{"/v1/chat/completions", "/v1/completions", "/v1/messages", "/v1/responses"}

// validCacheModes are apply.Opts.CacheMode's only legal values ("" counts as "auto" and is not
// listed here, since Configure treats an absent key as unset, not as the literal string).
var validCacheModes = map[string]bool{"auto": true, "on": true, "off": true}

// cgModel adapts an llmclient.Client to context-guru's components.Model interface
// (single prompt in, text out). model is the model the call names; host is the upstream it goes
// to, which the plugin gives the call's spend op and event (hostOf and callHost in callbooking.go,
// from bookRunCalls, callRecordHook and lateSpendOps).
//
// ONE BOOKING PATH (context-guru#1844): Complete books nothing itself. It writes each round trip
// to the call's cheapmodel sink (cheapmodel.BeginCall, Call.End), on the ctx the engine passes in.
// The engine puts that record in Report.Calls (an inline call) or in a deferred record that a
// later request of the session takes (a late call). The plugin books every call from there:
// accrec.CallOps for the inline calls, before Compute, and the late calls at OnFinish
// (callRecordHook, finishRunCalls).
//
// The engine calls Complete concurrently (its extract stage runs six calls at once) and
// sometimes after OnRequest returned (summarize_async, cache_aware_async). So Complete reads
// nothing of pctx.
type cgModel struct {
	c         *llmclient.Client
	maxTokens int
	model     string
	host      string
	// sem bounds concurrent calls to this model, process-wide. A channel, not a pointer: every
	// per-request copy of cgModel (staticModelFor) shares the one built in Configure. nil only on
	// a zero cgModel{} (tests that build one directly without going through Configure); Complete
	// treats a nil sem as unbounded.
	sem chan struct{}
	// onAcquire, for tests only (nil otherwise): called the instant this call's semaphore slot
	// is taken, before the network call. A broken cap lets every call acquire with no blocking
	// at all, in-process -- so a test observing concurrency here, rather than at the HTTP
	// server on the other end of a real round trip, sees the true count with no network-timing
	// race to hide a bound that no longer holds.
	onAcquire func()
}

// pluginName is the plugin's registered name.
const pluginName = "context-guru"

func (m cgModel) Complete(ctx context.Context, prompt string) (string, error) {
	if m.sem != nil {
		select {
		case m.sem <- struct{}{}:
			defer func() { <-m.sem }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if m.onAcquire != nil {
		m.onAcquire()
	}
	call := cheapmodel.BeginCall(ctx, m.model)
	resp, err := m.c.CallRaw(ctx, &llmclient.ChatRequest{
		Temperature: 0,
		MaxTokens:   m.maxTokens,
		Messages:    []llmclient.ChatMessage{{Role: "user", Content: prompt}},
	})
	if err != nil {
		// The status and the error body of an answer, else the transport error. End keeps only
		// their class, never the text.
		status, body, _ := llmclient.ResponseOf(err)
		call.End(cheapmodel.CallOutcome{Status: status, Err: err, ErrorBody: body})
		return "", err
	}
	out := cheapmodel.CallOutcome{Status: http.StatusOK}
	if u := resp.Usage; u != nil {
		// prompt_tokens includes the cached tokens (the OpenAI convention ChatUsage states). A
		// gateway that counts them apart can report more cached tokens than prompt tokens, and
		// Fresh must not go negative.
		cached := min(u.CachedTokens(), u.PromptTokens)
		out.Usage = &cheapmodel.CallUsage{Fresh: u.PromptTokens - cached,
			Output: u.CompletionTokens, CacheRead: cached}
	}
	// With no usage block, the record has no tokens: the engine's call is unpriced.
	call.End(out)
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("contextguru: model returned no choices")
	}
	return resp.Choices[0].Message.Content, nil
}

// hostOf extracts the host component of a base URL for accountant.ModelCall.Host (the
// upstream the call went to). Falls back to the raw string when it does not parse as a
// URL with a host (e.g. just "host:port" with no scheme).
func hostOf(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return baseURL
}

// ContextGuru is the plugin. pipe/store are built once at Configure and shared
// across requests (store is synchronized; the engine holds no mutable pipeline
// state). static is the configured cheap model's template (nil when none); it
// carries no pctx, since it is shared across requests — OnRequest copies it per
// request with staticModelFor so Complete can report its spend op to the right one.
type ContextGuru struct {
	cfg  contextGuruConfig
	pipe *cgcomponents.Pipeline
	// subagentPipe is pipe with cache_aware_summarizer removed (cortex#2289): that component has
	// no thread gate of its own, and the empty subagent stash used to be the only thing keeping
	// it off a Task subagent's thread. A request on an isSubagent(pctx) thread runs this pipe
	// instead, so the sweep still gets its subagent prefix (extract_llm_sweep, unaffected by the
	// removal) while the summarizer stays main-only. Built once in Configure, alongside pipe.
	subagentPipe *cgcomponents.Pipeline
	store        cgstore.Store
	// stateDB is the session-state database Configure opened (stateDBFor), nil when the state
	// is in memory only; statePath is its file. The handle is shared and never closed.
	stateDB   *sql.DB
	statePath string
	// stateDisk is the store's disk copy on stateDB, started in Init (attachStateDB) and closed,
	// which flushes its pending writes, in Shutdown. Nil until Init, and when there is no copy.
	stateDisk atomic.Pointer[cgstore.Disk]
	sentinel  string // unguessable value carried by our own LLM calls
	static    *cgModel
	modelTO   time.Duration
	modelMax  int
	// localInstall is plugins.Deps.LocalInstall (SetLocalInstall), set before Configure. It
	// decides where the session state is kept (attachStateDB) and whether the model calls bypass
	// HTTPS_PROXY (localModelTransport).
	localInstall bool
	// claudeReader reads the user's Claude Code settings on a local install; nil elsewhere.
	claudeReader *compactionpoint.ClaudeReader
	rates        pricing.Resolver
	// acct is the process's accountant host, nil when accounting is off. Keep-alive pings are
	// accounted through it (ping.go).
	acct *accounting.Host
	// events is the process's structural-events Emitter, nil when the events export is off.
	// Keep-alive pings emit through it (Emitter.Ping, sent as accountant.call with reason
	// keepalive), beside acct (ping.go).
	events *events.Emitter

	// holds sends the engine's calls on an Anthropic request's own credential, and stash keeps
	// the last forwarded body the summarizer's prefix ask appends to; see incoming_anthropic.go.
	// Separate from disp, which belongs to the keep-alive. subagentStash is the matching store
	// for Task subagent threads (cortex#2289), kept apart so subagent churn cannot evict the
	// main thread's entry out of stash.
	holds         *credHolds
	stash         *bodystash.Stash
	subagentStash *bodystash.Stash

	// preset is cfg.Preset, the engine preset name Configure resolved (cgconfig.LoadBytes), for
	// cg.preset (accountant/events §6.9.1). Set once in Configure, read per request in
	// buildCGEngineFacts. "" only if Configure never ran (events code treats that the same as any
	// other request with no engine).
	preset string

	// windows resolves a model's context window; see windows.go.
	windows models.Resolver
	// threads is the engine's thread resolver (thread.go's resolveThread), one per plugin instance
	// because it holds each session's threads. Set by Configure.
	threads *thread.Tracker
	// cache is the engine's per-thread cache clock (apply.Opts.Tracker): the cached-prefix boundary
	// and the time of each thread's last request. Without it the engine cannot tell how long a
	// thread was idle, so it reads every request as warm (IdleMs -1, ColdCache false) and the
	// sweep never applies a held answer (rossoctl/cortex#2277, rossoctl/context-guru#1611). One per
	// plugin instance, like threads. Set by Configure, which also gives it a last-seen lookup
	// (lastThreadSeen, below) backed by p.store.
	//
	// Its last-seen lookup only covers a thread under its own session id, never under the
	// content-derived alias a headerless turn of the same conversation can arrive under (unlike
	// the engine's own alias-widened idle/cold reading, apply.go's aliasSeenWrite). On a 1-hour
	// entry whose request body asks for 5 minutes, a request 5 to 60 minutes after a restart can
	// still read as warm with no cached prefix if the lookup has no record under either id, so the
	// engine may rewrite a prefix the provider still holds (opt-in 1-hour strategies only;
	// rossoctl/cortex#2281).
	cache *modes.Tracker
	// now is the engine's clock (apply.Opts.Now). Nil means time.Now. A test sets it to move a thread
	// past its cache lifetime without waiting.
	now func() time.Time

	// Keep-alive, all nil/zero when keep_alive.enabled is false. The keeper decides when to ping; disp
	// only sends and holds the credential.
	keeper *keepalive.Keeper
	disp   *cortexDispatcher
	kaPol  keepalive.Policy
	// waits is the keep-alive's open-task tracker (#2154): one per thread, carried across
	// requests, so a background task or teammate wait that a later, compacted body no longer
	// shows still counts. recordFor's own openTasks reads only the current request's body;
	// waits.OpenCounts (wired as keepalive.Options.OpenTasks) is the thread's running count as of
	// the request before. Nil when keep_alive.enabled is false, same lifetime as keeper.
	waits *waitcause.Tracker
	// stopped is set at the start of Shutdown. After a hot-reload the old pipeline is shut down
	// once its drain window ends, and a long streaming request still on it reaches OnFinish
	// later. keepalive.Keeper.Record has no stopped check of its own, so without this flag that
	// request would hold its credential again on a keeper whose sweep is gone.
	stopped atomic.Bool
	// stopMu closes the window between OnFinish's stopped check and its Record call: OnFinish holds
	// it for reading across both, and Shutdown sets stopped under the write lock. So once Shutdown
	// has set stopped, no OnFinish that passed the check is still on its way to Record, and the
	// keeper's Shutdown sweep releases every hold there will be.
	stopMu sync.RWMutex
	// lateModelCalls counts billed model calls whose spend no accountant booked: a late engine call
	// whose detached spend was refused or had no accountant (callbooking.go bookLate), and a probe or
	// expand round reported after its request was accounted with no late handler. Reported by Metrics
	// as late_model_calls_dropped.
	lateModelCalls atomic.Int64

	// deferOn says the engine's pipeline asks for tool deferral (toolfilter `defer: auto`, which
	// the ultrahigh preset sets). Set by Configure. defer_ is the deferral state, acquired in Init
	// and released in Shutdown; nil when deferral is off or has no file. See tooldefer.go.
	deferOn bool
	defer_  *deferHost

	// markerModeFull says whether this instance's pipeline can mint a `<<cg:HASH>>` marker at all
	// (pipe.HasOffload), set once by Configure (markerModeFullFor, plugin_expand.go). Full
	// marker_mode is every offloader's own default the moment it runs, so this is the gate for the
	// whole expand wiring: advertising context_guru_expand in OnRequest, stashing the sent body,
	// declaring WritesResponseBody, and driving the continuation loop in OnResponse. See
	// plugin_expand.go.
	markerModeFull bool
}

// Metrics implements pipeline.MetricsProvider.
func (p *ContextGuru) Metrics() []pipeline.Metric {
	var diskErrors int64
	if d := p.stateDisk.Load(); d != nil {
		diskErrors = d.Errors()
	}
	return []pipeline.Metric{{
		Name:  "late_model_calls_dropped",
		Value: float64(p.lateModelCalls.Load()),
		Unit:  "count",
		Note:  "model calls that returned after their request was accounted and that no accountant booked; their spend reaches no figure",
	}, {
		Name:  "state_db_errors",
		Value: float64(diskErrors),
		Unit:  "count",
		Note:  "session-state database operations that failed since start; the state they carried stayed in memory only",
	}, {
		Name:  "fingerprint_splice_listed",
		Value: float64(accwire.FingerprintStats.SpliceListed.Load()),
		Unit:  "count",
		Note:  "splices that carried their item hash lists (accountant#200); counts only, for the life of the process",
	}, {
		Name:  "fingerprint_splice_bare",
		Value: float64(accwire.FingerprintStats.SpliceBare.Load()),
		Unit:  "count",
		Note:  "splices that could not carry them; the lists are then off for the whole request",
	}, {
		Name:  "fingerprint_chain_hashed",
		Value: float64(accwire.FingerprintStats.ChainHashed.Load()),
		Unit:  "count",
		Note:  "chains of 2 or more changes on one message that carried a hash on every link",
	}, {
		Name:  "fingerprint_chain_bare",
		Value: float64(accwire.FingerprintStats.ChainBare.Load()),
		Unit:  "count",
		Note:  "chains that did not",
	}}
}

// SetPricingResolver receives Cortex's rate table (plugins.Deps, before Configure). The
// keep-alive dispatcher prices its pre-flight ceiling from it.
func (p *ContextGuru) SetPricingResolver(r pricing.Resolver) { p.rates = r }

// SetAccounting receives the process's accountant host (plugins.Deps, before Configure).
// Keep-alive pings are accounted through it; with none, a ping is only logged.
func (p *ContextGuru) SetAccounting(h *accounting.Host) { p.acct = h }

// SetEvents receives the process's structural-events Emitter (plugins.Deps, before Configure),
// nil when the events export is off. See ping.go: a keep-alive ping emits through it
// (accountant.call with reason keepalive), beside the existing accounting call.
func (p *ContextGuru) SetEvents(e *events.Emitter) {
	if e == nil {
		p.events = nil // not a typed nil: that would read as set, same reason as SetAccounting
		return
	}
	p.events = e
}

// New returns an unconfigured plugin instance.
func New() *ContextGuru { return &ContextGuru{} }

func init() {
	plugins.RegisterPlugin(pluginName, func() pipeline.Plugin { return New() })
}

func (p *ContextGuru) Name() string { return pluginName }

func (p *ContextGuru) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{
		ReadsBody:         true,
		WritesRequestBody: true, // chains with any other request-body writer
		// Only when this instance's pipeline can mint a marker at all (markerModeFull, set once by
		// Configure): a plain summary-mode request must not pay for response buffering it never
		// uses. See plugin_expand.go's OnResponse.
		WritesResponseBody: p.markerModeFull,
		RequiresAny:        []string{"inference-parser"},
		Description:        "Compacts the outbound LLM request context before forwarding (context-guru).",
	}
}

// SetLocalInstall receives whether this is a laptop install (plugins.Deps, before Configure). On a
// local install the plugin keeps its session state at ~/.cortex/context-guru-state.db, and in the
// user cache directory otherwise (attachStateDB); its model calls and keep-alive pings bypass
// HTTPS_PROXY (see localModelTransport), which otherwise points at Cortex itself; and
// context_window.model_info defaults to the LiteLLM map rather than off (buildWindows).
func (p *ContextGuru) SetLocalInstall(local bool) { p.localInstall = local }

func (p *ContextGuru) Configure(raw json.RawMessage) error {
	var decoded contextGuruConfig
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return fmt.Errorf("context-guru config: %w", err)
		}
		warnOnRetiredTopLevelKeys(raw)
	}
	if decoded.CacheMode != "" && !validCacheModes[decoded.CacheMode] {
		return fmt.Errorf("context-guru config: cache_mode %q is not one of: auto, on, off", decoded.CacheMode)
	}
	p.cfg = decoded
	p.threads = thread.New(thread.WithOnEvict(accrec.ForgetEvictedThread(p.events)))
	p.cache = modes.NewTracker(0)
	// Seeds the restart grace from p.store (rossoctl/cortex#2277 item 1): without this, a fresh
	// Tracker after a restart or a config reload knows no thread, so modes.Tracker's #759
	// start-time rule alone decides every thread's first request -- a thread a keep-alive ping
	// kept warm seconds ago reads exactly like one that has sat idle since this process started.
	p.cache.SetLastSeen(p.lastThreadSeen)

	// Engine config: default to the xhigh preset when none is supplied. xhigh includes the
	// model-calling components (cache_aware_summarizer, extract_llm, extract_llm_sweep). They act
	// only where a model client resolves (a model: block, or the request's own model), and each
	// call they make is booked from the engine's own record (callbooking.go).
	//
	// injectDefaultCacheStrategy then fills `cache: {strategy: auto}` ONLY when the operator's
	// own engine: YAML has no cache: key at all -- keep-alive stays on by default on every
	// install, same as before keep_alive: was retired, but through the engine's own strategy
	// table rather than a second copy of it.
	//
	// engine: with no value, or every child commented out, decodes to the JSON literal "null"
	// (len 4), not an empty json.RawMessage -- treated the same as an absent engine: key here,
	// so the two cannot silently diverge (review finding: without this, a null engine turned
	// keep-alive off while an absent one turned it on, the one difference between "I wrote
	// engine: with nothing under it" and "I never wrote engine: at all" an operator could not
	// see and would not expect).
	engine := p.cfg.Engine
	if len(bytes.TrimSpace(engine)) == 0 || bytes.Equal(bytes.TrimSpace(engine), []byte("null")) {
		engine = []byte("preset: xhigh")
	}
	engine = injectDefaultCacheStrategy(engine)
	cfg, err := cgconfig.LoadBytes(engine)
	if err != nil {
		return fmt.Errorf("context-guru engine config: %w", err)
	}
	p.preset = cfg.Preset
	// marker_mode: full needs the expand loop: re-sending upstream with the stashed content when
	// the model calls context_guru_expand. OnResponse now drives that loop (plugin_expand.go), so
	// unlike before this no longer forces every offloader down to summary -- a preset that leaves
	// marker_mode at its own default (full) keeps it.
	pipe, err := cfg.Build(logEmitter{}) // log what the engine does per request/component
	if err != nil {
		return fmt.Errorf("context-guru build pipeline: %w", err)
	}
	p.pipe = pipe
	// Decided once, here, for the life of this instance (Capabilities() reads it, and it must not
	// change per request): see markerModeFullFor and the markerModeFull field doc.
	p.markerModeFull = markerModeFullFor(pipe)
	p.deferOn, _, _ = tooldefer.PipeOn(pipe)
	warnDeferConfig(cfg.Preset, p.deferOn)
	// subagentPipe (cortex#2289): same components, same per-component config, minus
	// cache_aware_summarizer. cfg.Pipeline is already the preset-expanded name list by this
	// point (LoadBytes' applyPreset), so WithComponent's removal is exactly what cfg.Build used
	// above, less one name -- not a second, divergent config.
	subagentCfg := *cfg
	subagentCfg.Pipeline = cgconfig.WithComponent(cfg.Pipeline, "cache_aware_summarizer", false)
	subagentPipe, err := subagentCfg.Build(logEmitter{})
	if err != nil {
		return fmt.Errorf("context-guru build subagent pipeline: %w", err)
	}
	p.subagentPipe = subagentPipe
	// The database is opened here, before the store is built, so the state keys live a day in
	// memory only when a database backs them, as in context-guru's own proxy: a session that
	// returns later is loaded from the database. An explicit store.state_ttl_seconds wins.
	// Opening starts nothing; Init attaches the disk copy.
	p.stateDB, p.statePath = nil, ""
	if cfg.Store.Enabled == nil || *cfg.Store.Enabled {
		p.stateDB, p.statePath, err = stateDBFor(p.localInstall, p.cfg.StateDBPath)
		if err != nil {
			return fmt.Errorf("context-guru config: %w", err)
		}
		if p.stateDB != nil && cfg.Store.StateTTLSeconds == 0 {
			cfg.Store.StateTTLSeconds = int(stateTTLDefault / time.Second)
		}
	}
	p.store = cfg.NewStore()
	p.windows = buildWindows(p.cfg.ContextWindow, p.localInstall)
	p.claudeReader = nil
	if p.localInstall {
		p.claudeReader = newClaudeReader()
	}
	// Per-process random value, not a constant: outbound headers are the
	// agent's own request, and a caller who can set headers must not be able
	// to switch context-guru off by setting them.
	p.sentinel = llmclient.NewSentinelValue()

	// A keeper built here stays unstarted until Init runs. The normal lifecycle is Configure, then
	// Init, on a fresh instance; a Configure after Init does not happen there, and a keeper it
	// built would not sweep until Init is called again.
	if p.keeper != nil {
		// A second Configure on one instance must not orphan the first keeper's holds.
		p.keeper.Shutdown()
		p.disp.Close()
		p.keeper, p.disp, p.kaPol, p.waits = nil, nil, keepalive.Policy{}, nil
	}
	// p.kaPol is stored regardless of pol.KeepAlive: cache.strategy's other effects at the
	// request's own cache breakpoints (HeadTTL1h/HeadTTLMinBytes, OnRequest's apply.Opts) are
	// independent of whether the keep-alive keeper itself is built, and a strategy such as
	// 1-hour-head, which asks for the one but not the other, used to leave p.kaPol at its zero
	// value — resolving a policy nothing read (review finding).
	pol := cachePolicy(cfg.Cache)
	p.kaPol = pol
	if pol.KeepAlive {
		p.disp = newCortexDispatcher(newPingClient(p.localInstall))
		p.disp.sentinel = p.sentinel
		p.disp.rates = func() pricing.Resolver { return p.rates }
		p.waits = waitcause.New()
		p.keeper = keepalive.New(p.keepaliveOptions())
		args := []any{"idle", p.kaPol.Idle, "maxPings", p.kaPol.MaxPings, "maxUSDPerPing", p.kaPol.MaxUSDPerPing,
			"minPrefixTokens", p.kaPol.MinPrefixTokens}
		if p.acct == nil {
			// A WARN, not a refusal: refusing would turn keep-alive off wherever accounting is off.
			slog.Warn("context-guru keep-alive enabled: idle sessions are pinged on the caller's own "+
				"credential, and with no accountant host wired that spend is logged but does not reach "+
				"Cortex's cost ledger", args...)
		} else {
			slog.Info("context-guru keep-alive enabled: idle sessions are pinged on the caller's own "+
				"credential, and that spend is accounted through the accountant host", args...)
		}
	}

	// Model timeouts / caps (shared by static + incoming clients).
	p.modelTO = defaultModelTimeout
	p.modelMax = 4096
	if m := p.cfg.CheapModel; m != nil {
		if m.TimeoutMs > 0 {
			p.modelTO = time.Duration(m.TimeoutMs) * time.Millisecond
		}
		if m.MaxTokens > 0 {
			p.modelMax = m.MaxTokens
		}
		switch {
		case m.BaseURL == "" && m.Model == "":
			// Empty model block → no static model; LLM components degrade to
			// deterministic. (Common when the config is present but the operator
			// hasn't wired an endpoint yet.)
		case m.BaseURL == "" || m.Model == "":
			// Exactly one set is almost always a typo/empty ${VAR} expansion that
			// would silently disable the cheap model. Fail loud instead.
			return fmt.Errorf("context-guru model config: base_url and model must both be set (got base_url=%q model=%q)", m.BaseURL, m.Model)
		case m.MaxConcurrent < 0:
			return fmt.Errorf("context-guru model config: max_concurrent must not be negative (got %d)", m.MaxConcurrent)
		default:
			maxConcurrent := m.MaxConcurrent
			if maxConcurrent == 0 {
				maxConcurrent = defaultModelMaxConcurrent
			}
			p.static = &cgModel{
				c: llmclient.New(llmclient.Options{
					Endpoint:           m.BaseURL,
					Model:              m.Model,
					Bearer:             m.APIKey,
					Timeout:            p.modelTO,
					SentinelHeaderName: sentinelHeader,
					SentinelValue:      p.sentinel,
					HTTPClient:         modelHTTPClient(p.modelTO, p.localInstall),
				}),
				maxTokens: p.modelMax,
				model:     m.Model,
				host:      hostOf(m.BaseURL),
				sem:       make(chan struct{}, maxConcurrent),
			}
		}
	}
	// The incoming-model holds for Anthropic requests (incoming_anthropic.go). Built here, once
	// nothing above can fail, so a failed Configure leaves the old holds in place. A second
	// Configure on one instance releases the first one's holds.
	if p.holds != nil {
		p.holds.releaseAll()
		p.holds.d.Close()
	}
	hd := newCortexDispatcher(newPingClient(p.localInstall))
	hd.sentinel = p.sentinel
	hd.rates = func() pricing.Resolver { return p.rates }
	p.holds, p.stash, p.subagentStash = newCredHolds(hd), newSentStash(), newSubagentSentStash()
	slog.Info("context-guru configured",
		"paths", inferencePaths, "modelConfigured", p.static != nil,
		"engineBytes", len(engine), "stateDB", p.statePath)
	return nil
}

// keepaliveOptions is the keepalive.Options this plugin wires onto keepalive.New, pulled out of
// Configure so hostcheck_test.go can call it directly and run keepalive.Options.Check() against
// the real value, instead of a copy of the field list that can drift from Configure's own
// (cortex#2323).
func (p *ContextGuru) keepaliveOptions() keepalive.Options {
	return keepalive.Options{Dispatcher: p.disp,
		OpenTasks: func(tenant, session, thread string) (int, int) {
			return p.waits.OpenCounts(tenant, session, thread)
		},
	}
}

// warnOnRetiredTopLevelKeys logs one WARN per retired top-level key raw still carries -- naming
// it and where its settings live now -- the same pattern context-guru's own
// decodeWithModelHint uses for a retired key (drop it, never refuse the document, always say
// so). json.Unmarshal into contextGuruConfig silently ignores an unknown field by default, which
// would otherwise let `keep_alive: {enabled: true}`, `model: {...}` or `paths: [...]` look
// respected when none of them does anything any more (review finding for the latter two: hardcoded
// paths and cheap_model's rename from model were both silent).
func warnOnRetiredTopLevelKeys(raw json.RawMessage) {
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) != nil {
		return
	}
	if _, present := keys["keep_alive"]; present {
		slog.Warn("context-guru config: keep_alive is retired and is not applied; " +
			"set engine.cache.strategy (or cache.keepalive_* directly) instead -- see " +
			"docs/context-guru-plugin.md")
	}
	if _, present := keys["model"]; present {
		slog.Warn("context-guru config: model is retired and is not applied; " +
			"set cheap_model instead -- see docs/context-guru-plugin.md")
	}
	if _, present := keys["paths"]; present {
		slog.Warn("context-guru config: paths is retired and is not applied; " +
			"the paths this plugin acts on are hardcoded -- see docs/context-guru-plugin.md")
	}
}

// injectDefaultCacheStrategy adds `cache: {strategy: auto}` to engine's own config, but only
// when the operator wrote no top-level cache: key there at all. This is what keeps keep-alive on
// by default on every install now that keep_alive: (which used to carry that default) is
// retired. It never touches engine bytes that already name a cache: key, however they wrote it
// -- an operator who names a strategy themselves, or hand-tunes cache.keepalive_* directly with
// no strategy named, is left alone either way; only "no cache: key at all" gets this default.
//
// RE-MARSHALS THE WHOLE DOCUMENT rather than appending text, because p.cfg.Engine decodes from
// JSON (Configure's own json.RawMessage field), and `{"preset":"xhigh"}\ncache:\n  strategy:
// auto\n` is not one YAML document: a flow mapping that is the whole first line cannot be
// followed by more top-level block-mapping keys. yaml.Unmarshal into doc below still succeeds on
// that combined text (it reads the first document and stops), which is exactly why this went
// unnoticed -- LoadBytes got no error, just a cache.strategy of "" (review finding: keep-alive
// off for every config that sets engine at all, including the plain preset case).
func injectDefaultCacheStrategy(engine []byte) []byte {
	var doc map[string]yaml.Node
	if err := yaml.Unmarshal(engine, &doc); err != nil {
		return engine // malformed YAML: let cgconfig.LoadBytes produce the real error
	}
	if doc == nil {
		// An engine: key with every child commented out reaches here as the JSON/YAML text
		// "null" (an engine: with no value decodes the same way): yaml.Unmarshal leaves doc nil
		// with no error, and doc["cache"] = cache below would panic -- assignment to entry in
		// nil map (review finding, reproduced). Treat it as an absent engine: cgconfig.LoadBytes
		// already gives a config with no error for "null", so this stays a no-op rather than
		// also setting cache.strategy on an engine that names nothing else.
		return engine
	}
	if _, present := doc["cache"]; present {
		return engine
	}
	var cache yaml.Node
	if err := cache.Encode(map[string]string{"strategy": cgconfig.DefaultStrategy}); err != nil {
		return engine // cgconfig.DefaultStrategy is a constant string; this does not fail in practice
	}
	doc["cache"] = cache
	out, err := yaml.Marshal(doc)
	if err != nil {
		return engine // same: a map of yaml.Node values this package built itself
	}
	return out
}

// Init attaches the store's disk copy and starts its flusher. It runs in Init and not in
// Configure so the flusher is under the pipeline's Start/unwind/Stop contract: a pipeline that a
// failed build or reload drops is never started, and so holds no flusher. Init also starts the
// keep-alive sweep, when the resolved cache policy has it on, and the incoming-model
// credential-hold sweep (held, not a nil/zero holds: Configure always builds one, see
// newCredHolds there). Each releases a hold idle past its own TTL on a timer, not only when a
// later request happens to ask for one. It FAILS OPEN and never returns an error.
func (p *ContextGuru) Init(context.Context) error {
	// Option B (accountant#200): the library reports the hash of each changed item. On unless
	// CG_FINGERPRINTS=off, as in the context-guru proxy; the accountant then keeps its size rules.
	cgfingerprint.Apply()
	if old := p.stateDisk.Swap(attachStateDB(p.store, p.stateDB, p.statePath)); old != nil {
		_ = old.Close()
	}
	// Once per instance, not once per request: threadSeenTable only grows (one row per
	// session-thread ever seen), and nothing else prunes it (review finding on #2295).
	pruneThreadSeen(p.stateDB, p.wallNow().UnixMilli())
	registerLive(p) // an erase now reaches this instance; see liveInstances
	if p.keeper != nil {
		p.keeper.Start()
	}
	if p.holds != nil {
		p.holds.startSweep()
	}
	if p.defer_ == nil {
		p.startDefer()
	}
	return nil
}

// applyBodyOpts is apply.BodyOpts, indirected so hostcheck_test.go can capture the real apply.Opts
// this plugin builds below and run apply.Opts.Check() against it, instead of hand-copying the
// field list into the test (cortex#2323; that copy is exactly how the gaps in #2280 and
// rossoctl/context-guru#1616 went unnoticed).
var applyBodyOpts = apply.BodyOpts

// lifecyclePrepare is lifecycle.Prepare, indirected the same way as applyBodyOpts so
// hostcheck_test.go can capture the real lifecycle.Pre this plugin builds below and run
// lifecycle.Pre.Check() against it (cortex#2323, context-guru#2503's own Pre/Prepare split).
var lifecyclePrepare = lifecycle.Prepare

func (p *ContextGuru) OnRequest(ctx context.Context, pctx *pipeline.Context) pipeline.Action {
	cont := pipeline.Action{Type: pipeline.Continue}
	// The plugin's own LLM calls carry the sentinel; never recurse into them.
	// Equality with the per-process secret, not mere presence: a caller
	// setting the header to any guessed value skips nothing.
	if p.selfCall(pctx) {
		pctx.Skip("self_call")
		return cont
	}
	// Every x-context-guru-* header is context-guru's, not the upstream's: context-guru's host
	// contract (agent/agent.go) is that a host removes them before it forwards a request. Deferred,
	// so this call reads them first (agentall.IsClientCompaction reads x-context-guru-request-kind).
	defer stripOwnHeaders(pctx)
	if !p.actsOn(pctx) {
		return cont
	}
	sid := sessionID(pctx)
	// Kept for OnFinish, which runs after the defer above has already deleted every
	// x-context-guru-* header (x-context-guru-session included) from pctx.Headers.
	// Calling sessionID(pctx) again there would resolve under that stripped header
	// set and, for a request whose id arrived only in that header (Pi), get a
	// DIFFERENT id — or "" with no identity — so OnFinish would depart, record and
	// touch the wrong key, or skip them (review finding).
	pipeline.SetState(pctx, resolvedSessionStateKey, &resolvedSession{id: sid})
	// The client's own compaction, found once on the body as received and with the headers still
	// present. OnFinish reads it for the keep-alive (keepalive.Record.Compaction): by then
	// stripOwnHeaders has deleted x-context-guru-request-kind, so a second check there can be wrong.
	pipeline.SetState(pctx, cgCompactionStateKey, &cgCompaction{on: agentall.IsClientCompaction(pctx.Headers, pctx.Body)})
	// The request's thread, found once, before anything keys by it (resolveThread). Kept here,
	// ahead of lifecycle.Prepare, because other code below (oneHourFirstFor, Pre.MakeThreadOf)
	// needs the thread before Prepare runs (issue #2503's own step-mapping table flags this).
	p.resolveThread(pctx, sid, pctx.Body)
	// UNDER on_error: observe NOTHING IS HELD: a held turn is pinged upstream with the caller's
	// own credential, and that ping is real, billed spend -- the opposite of a shadow run, where
	// nothing the plugin does takes effect. Set immediately, not inside lifecycle.Prepare's
	// Pre.Arrive: Prepare is never called for a bypassed request (see below), but OnFinish's
	// recordKeepAlive still runs for one and must see this marker to stay a no-op under
	// on_error: observe (review finding).
	if p.keeper != nil && pctx.Observing() {
		pipeline.SetState(pctx, kaShadowStateKey, &kaShadow{})
	}
	// x-context-guru-bypass skips the rewrite steps and forwards the request unchanged, the
	// same check the context-guru proxy and the bifrost adapter use (apply.Bypassed). The thread
	// resolution above still runs, so a bypassed request still keeps its restart-grace bookkeeping
	// in balance; only the deferred stripOwnHeaders and this early return skip the rewrite.
	//
	// The keeper's Arrive call used to run here, before this check, so a bypassed request still
	// told the keeper a real request had arrived. For every OTHER early return and for the main
	// path, it now runs inside lifecycle.Prepare's own Pre.Arrive hook, in Prepare's own order --
	// after the pipeline, not before it (issue #2503 behavior change 1) -- and Prepare is never
	// called for those paths (behavior change 2). A bypassed request is different: it still
	// reaches OnFinish's Record, which unconditionally Departs this request's arrival, so skipping
	// Arrive here would depart a CONCURRENT request's arrival on the same thread instead (review
	// finding). So a bypassed request keeps its own direct Arrive call, exactly as before #2503.
	if apply.Bypassed(pctx.Headers) {
		if p.keeper != nil && !pctx.Observing() && !p.stopped.Load() && sid != "" {
			if key, ok := keeperKey(pctx, sid); ok {
				p.keeper.Arrive(key)
				pipeline.SetState(pctx, kaArrivedStateKey, &kaArrived{key: key})
			}
		}
		pctx.Skip("bypass")
		// cg.* (accountant/events §6.9.1): the engine never ran, so this is the minimal real
		// answer -- Applied false (the client's own body went upstream unchanged) and
		// FallbackReason "bypassed" (events/cgengine.go's own gate: fallback_reason is only read
		// when !Applied && Mode == "enforce"). Every other field stays its zero value (TokensBefore
		// 0, Components nil, ...) because the engine genuinely did none of that work, not because
		// it ran and did nothing. Without this, buildCGEngineFacts (the normal path, below) never
		// runs for a bypassed request, so accounting.CGEngineFacts(pctx) stays nil and the
		// accountant.request record carries no cg.* group at all (review finding).
		accounting.SetCGEngineFacts(pctx, &events.CGEngineFacts{
			Mode:           map[bool]string{true: "observe", false: "enforce"}[pctx.Observing()],
			Applied:        false,
			FallbackReason: "bypassed",
			Preset:         p.preset,
		})
		return cont
	}
	// Bail fallback (Stage 3) now runs as lifecycle.Prepare's own RepairExpand step, below (Pre.RepairExpand),
	// in Prepare's own order and gate (enforce: not observing, not bypassed) -- the same gate this used to
	// apply by hand.
	// cortex#2289: a subagent request runs subagentPipe, which lacks cache_aware_summarizer, so
	// the summarizer never sees -- let alone splices -- a subagent's transcript. Everything else
	// in the pipeline, including extract_llm_sweep, is unaffected: same components, same config.
	pipe := p.pipe
	if isSubagent(pctx) {
		pipe = p.subagentPipe
	}
	if pipe == nil || len(pctx.Body) == 0 {
		return cont
	}
	// The engine Store is keyed by session for per-caller isolation. With no
	// session identity every such request would share one empty key and bleed
	// compaction state across unrelated callers, so skip compaction entirely.
	if sid == "" {
		slog.Debug("context-guru skipped request with no session identity", "path", pipeline.SanitizeLogValue(pctx.Path))
		return cont
	}
	provider, api := dialectFor(pctx.Path)
	wire := schema.WireFor(string(provider), api)
	models := p.modelsFor(pctx, provider, api)
	// A late call of this request (a detached or held summary, a sweep question, a keep-alive
	// substitute) is booked when its record is written, through this hook (callbooking.go). A late
	// call keeps this request's ctx, so the library finds the hook when the call ends.
	hook, books, lateBookPtr := p.callRecordHook(pctx)
	ctx = cgcomponents.WithCallRecordHook(ctx, hook, books)
	// Since repair moved into lifecycle.Prepare's own RepairExpand step (above), pctx.Body here is
	// the client's body as received, not the repaired one -- so before, pendingBody, noteLearn and
	// finalRes.Changed all read/compare the unrepaired bytes too. This is more accurate ("the body
	// as this plugin received it"), but is a quiet shift for a request where repair actually fires.
	before := len(pctx.Body)
	window, exact := p.windowFor(ctx, pctx)
	var asker cgcomponents.PrefixAsker
	if cli, ok := models.Incoming.(cheapmodel.Anthropic); ok {
		cli.MaxTokens = cheapmodel.PrefixAskMaxTokens
		asker = prefixAsker{stash: p.stash, subagentStash: p.subagentStash, cli: cli}
		// The body as this plugin received it, kept on THIS request's own pctx, not in a
		// map keyed by session (review finding): Claude Code sends one-shot calls (title,
		// permission monitor) under the same session id as the main turn, so two requests
		// on one session can overlap in flight. A session-keyed map let the later Store
		// win regardless of which request it belonged to, so OnFinish could pair one
		// request's received body with a DIFFERENT, concurrent request's forwarded body —
		// silent context loss once the summarizer spliced the mismatched pair into the
		// conversation. pctx is single-threaded per request (SetState's doc), so keying on
		// it instead makes the pairing exact by construction. SetBody replaces pctx.Body
		// rather than writing into it, so this snapshot is unaffected by what BodyOpts
		// does below. OnFinish reads it back and stashes it beside the body that went
		// upstream — in subagentStash for a Task subagent request (cortex#2289), so the
		// sweep's ping-time question finds a prefix on a subagent thread too.
		pipeline.SetState(pctx, pendingBodyStateKey, &pendingBody{body: pctx.Body})
	}
	// HeadTTL1h/HeadTTLMinBytes are cache.strategy: 1-hour-head's whole effect (cachePolicy):
	// without them here, that strategy resolved a policy nothing read, and OnRequest asked for
	// the plain 5-minute tier regardless (review finding).
	compactionPoint, compactionPointSource, clientPoint := p.compactionPointFor(ctx, pctx, window)
	p.noteLearn(pctx, pctx.Body)
	selfRates, ratesFor := p.requestRatesFor(ctx, pctx)
	// Hand the same window facts to the accountant's RequestEnd hook, which prices this request on
	// a separate pipeline pass with no access to them (cortex#2280 item 3).
	accounting.SetRequestWindow(pctx, requestWindowFor(window, exact, clientPoint))
	// Computed once, here, while pctx.Observing() still reflects this dispatch's real policy;
	// stashed for finishEngine, which runs under OnFinish's no-policy-of-its-own context (see
	// cgMode's doc comment).
	mode := componentsModeFor(pctx)
	pipeline.SetState(pctx, cgModeStateKey, &cgMode{mode: mode})
	// Stashed in core/accounting, not here: inferenceparser's events_emit.go (events_facts.go's
	// EngineConfigJSON caller) cannot import this package without an import cycle through its own
	// test registration (build_test.go). A request this plugin's OnRequest never ran on has no
	// entry, so cg.engine.config_hash stays absent for it (§6.1, §7 E4), not hashed from a config
	// the engine never actually used for the request.
	if len(p.cfg.Engine) > 0 {
		accounting.SetEngineConfigJSON(pctx, string(p.cfg.Engine))
	}

	// From here on, the request-side steps run through lifecycle.Prepare (issue #2503), in
	// Prepare's own order, instead of a hand-copied re-implementation of it. The host-only parts
	// (what Prepare cannot do itself) are the hooks below; everything else -- RepairExpand, the
	// stray-adjudication-call answer (a no-op here: InjectAdjudicate stays adjudicate.InjectNever,
	// so this plugin never advertises that tool and so never has a stray call to answer), the
	// fixed-restore anchor (a no-op here: this pipeline's FixedRestore is off), the expand/
	// adjudication tool injection and the stale keep-alive candidate clear -- is Prepare's own
	// library code, not duplicated here.
	//
	// applyRes, deferPre, finalRes and appliedFlag are filled in by the hooks below and read again
	// after Prepare returns, the same values OnRequest used to compute inline before this change.
	var applyRes apply.Result
	var deferPre []byte
	var finalRes apply.Result
	appliedFlag := true
	client := agent.Identify(pctx.Headers)
	pre := lifecycle.Pre{
		Wire:     wire,
		Provider: provider,
		Mode:     mode,
		// Bypassed is always false here: a bypassed request returns before Prepare is ever built
		// (the apply.Bypassed(pctx.Headers) check above).
		Bypassed: false,
		Pipe:     pipe,
		Store:    p.store,
		Client:   client,
		Orig:     pctx.Body,
		// Cortex wires no handler for the adjudication tool, so this stays off -- the same
		// InjectNever the plugin's own injectExpandTool used to pass by hand.
		InjectAdjudicate: adjudicate.InjectNever,
		// TODO(#2503): EffortCanResend/EffortBodyApplied always decline, so lifecycle.Prepare's own
		// effort-offer step never places a marker. The marker still comes from
		// apply.Opts.EffortHostHandles inside Pre.Apply below, exactly as before this change:
		// switching the PLACEMENT itself to Prepare's own step (effortoffer.Place, after Pre.Account)
		// is a bigger, separately-reviewable behavior change -- it moves the marker from before
		// SetBody to after it -- and is not one of the five behavior changes issue #2503's Proposal
		// asked for. A host must not set both EffortHostHandles and let Prepare's own step place a
		// marker (lifecycle.Prepare's own doc comment), so these hooks stay wired to false rather
		// than left nil (nil means yes).
		EffortCanResend:   func() bool { return false },
		EffortBodyApplied: func() bool { return false },
		MakeThreadOf: func() func(session string) thread.Result {
			return threadOfFor(pctx)
		},
		RepairExpand: func(body []byte) ([]byte, int) {
			return p.repairExpandErrors(pctx, wire, sid, body), 0
		},
		Apply: func(body []byte, threadOf func(session string) thread.Result) ([]byte, time.Duration, apply.Trace) {
			// engineStartedAt brackets the engine call itself (time.cg_engine_ms, accountant/events
			// §6.4: "context-guru engine time inside pipeline_ms") -- apply.BodyOpts only, not the
			// thread/window/rates setup before it or the tool-deferral/reportResult/SetBody work
			// after it.
			engineStartedAt := time.Now()
			// base carries the fields every caller of the pipeline shares (lifecycle.Request.Opts());
			// lifecycle.ModeOpts adds the fields that are this host's own mode/rate/thread/keep-alive
			// choices, the same assembly context-guru's own proxy uses (applyMode), so this plugin no
			// longer hand-copies the field list (context-guru#1818, PR #1821).
			base := lifecycle.Request{
				Provider: provider,
				// The effort guide reads the client (Claude Code, main session): no client, no guide.
				Client:  client,
				Body:    body,
				API:     api,
				Session: sid,
				// The parent request id of each model call the engine makes (ModelCall.ParentRequestID),
				// so call.parent_request_hash joins the call to this request's event.
				RequestID:   pctx.RequestID(),
				Models:      models,
				Window:      window,
				WindowExact: exact,
				CacheMode:   p.cfg.CacheMode,
				// Without these, a component scales against the window instead of where the
				// client's own compaction acts, and extract_llm treats its own-model call as
				// unpriced instead of pricing it from Cortex's own rate table (cortex#2190 item 6;
				// rossoctl/context-guru#1566 part 2 — both now resolved through the library's own
				// entry points).
				CompactionPoint:       compactionPoint,
				CompactionPointSource: compactionPointSource,
				Tracker:               p.cache,
			}.Opts()
			o := lifecycle.ModeOpts(base, false, selfRates, ratesFor, threadOf,
				p.kaPol.HeadTTL1h, p.kaPol.HeadTTLMinBytes, mode, asker,
				// Without this, a component that keeps something for a ping (extract_llm_sweep)
				// always sees "no host hook means no keep-alive" and keeps nothing (#2162).
				// CanSweepAtPing, not the deprecated CanKeepAlive (issue #2190 item 7): provider is
				// closed over here because the callback's own signature carries no provider, and a
				// component must not keep a conversation copy for an OpenAI thread, which the
				// sweep's question never reaches.
				func(session, thread string) bool { return p.canSweepAtPing(session, thread, provider) },
				p.oneHourFirstFor(pctx, sid, provider, pctx.Host))
			o.Now = p.engineNow()
			// The effort marker is placed by apply (effortoffer.Place) and comes back as
			// Trace.Effort. See the TODO on EffortCanResend/EffortBodyApplied above: this stays
			// exactly as it was before issue #2503.
			o.EffortHostHandles = pipe.EffortOffer() && effortHandles(pctx)
			applyRes = applyBodyOpts(ctx, pipe, p.store, o)
			// cache.host_phase (accountant/events §6.8, context-guru#1912): stashed here, the
			// instant applyBodyOpts returns successfully, not at the bottom of OnRequest. A panic
			// recovered anywhere after this point (Observed, Account, or lifecycle.Prepare's own
			// cleanup) must not overwrite this with "unknown": the engine DID run, and this is its
			// real verdict. A panic recovered before this point never reaches this line, so no
			// phase is stored and HostPhase correctly reports !ok (review finding on PR #2663).
			accounting.SetHostPhase(pctx, hostPhaseFor(applyRes))
			added := time.Since(engineStartedAt)
			accounting.SetCGEngineDurationMS(pctx, int(added.Milliseconds()))
			return applyRes.Body, added, applyRes.Trace
		},
		// Observed sets cg.* state once the thread is known, with no guard on tr.Session being
		// non-empty (issue #2503 behavior change 3: cgTouch already had none; cgThread now matches).
		Observed: func(th thread.Result, tr apply.Trace, added time.Duration) {
			pipeline.SetState(pctx, cgThreadStateKey, &cgThread{session: tr.Session, id: th.ID})
			// Issue #2190 item 4: recordFor reads this back to set keepalive.Record's own
			// liveness-clock fields, which tool deferral (deferTools, below) would otherwise leave
			// at their zero values.
			pipeline.SetState(pctx, cgTouchStateKey, &cgTouch{alias: tr.TouchAlias, atMs: tr.TouchAtMs, seq: tr.TouchSeq})
		},
		// Arrive now runs after the pipeline, in lifecycle.Prepare's own order (issue #2503 behavior
		// change 1), and not at all for a request that returns before Prepare is called -- self-call,
		// not gated, or no body/session identity (behavior change 2; a bypassed request is handled
		// separately, above, since it still reaches OnFinish's Record). The kaShadow marker is
		// already set above, before Prepare runs, so observe mode just needs to skip the real Arrive
		// here, not set it again.
		Arrive: func(session, threadID string) {
			if p.keeper == nil || pctx.Observing() {
				return
			}
			if p.stopped.Load() || sid == "" {
				return
			}
			if key, ok := keeperKey(pctx, sid); ok {
				p.keeper.Arrive(key)
				pipeline.SetState(pctx, kaArrivedStateKey, &kaArrived{key: key})
			}
		},
		// Tool deferral runs LAST, on the final tools array, as in the proxy: the names list must
		// see the tools as they go upstream.
		ToolDefer: func(tr *apply.Trace, th thread.Result, body []byte) []byte {
			out, p2 := p.deferTools(pctx, provider, api, sid, body)
			deferPre = p2
			return out
		},
		Account: func(th thread.Result, body []byte, tr apply.Trace, client func() []byte, adjust func(own []byte) []byte) {
			// The engine's own model calls, from its record (callbooking.go): the inline ones are
			// spend ops of this request, reported here, before Compute; the late ones it took are
			// booked at OnFinish.
			p.bookRunCalls(pctx, tr.Run)
			finalRes = apply.Result{Body: body, Changed: !bytes.Equal(body, pctx.Body), Trace: tr}
			out, changed, ops := reportResult(pctx, finalRes, deferPre)
			// pctx's accounting thread is now final (reportResult's SetAccountingThread, above): a
			// late call whose hook fires from here on reads lateBookPtr instead of taking its own
			// LateOps handler, which would still see the default rule (review finding on PR #2617,
			// callbooking.go's doc comment on callRecordHook).
			if lateBookPtr != nil {
				book := p.acct.LateOps(pctx)
				lateBookPtr.Store(&book)
			}
			run, guide := tr.Effort, tr.EffortGuide
			// runExpandLoop (plugin_expand.go) no longer needs a snapshot of `out` taken here: it
			// reads pctx.Body fresh at OnResponse time instead, which is `out` for a request no
			// later plugin resent, and the resent bytes for one a Resender did (tool deferral's
			// Resend, effort-offer's resendEffort) -- exactly the body that was ACTUALLY forwarded
			// for the call OnResponse is answering (cortex#2530 item 6).
			//
			// applied answers one question only: did this write reach the wire? (SetBody's own
			// answer -- true unless a non-observe writer ahead of this plugin already enforced its
			// own bytes, pipeline/plugin-reference.md's shadow-write case). Every branch below
			// (SetBilledBody, effortoffer.Retract, reportOps's DryRun stamp, the log message)
			// depends on exactly that meaning: whether the bytes this plugin wrote are the ones
			// going upstream. cg.applied (accountant/events §6.9.1, "the forwarded body is the
			// compacted one") is a DIFFERENT question -- computed separately, below, as cgApplied --
			// because on a Declined rebuild the write can still land (SetBody true,
			// envChanged/headTTL1h carrying the original unrewritten body plus header fixes) while
			// the compacted body never reaches the wire at all.
			appliedFlag = true
			if changed && len(out) > 0 {
				// SetBody decides whether this write actually applies (true unless a non-observe
				// writer ahead of this plugin already enforced its own bytes —
				// pipeline/plugin-reference.md's shadow-write case). Ops are stamped and reported
				// AFTER this call, never before: reporting first would price a shadow write as a
				// real saving, which can fail the library's client-vs-forwarded sum check and zero
				// the whole request's figure, tool-prune's savings on it included.
				appliedFlag = pctx.SetBody(out)
				if !appliedFlag {
					// The deferral this body carries did not go upstream, so the accountant reads
					// what did. Neither did its effort marker: it is out of the totals again.
					pctx.SetBilledBody(nil)
					if run != nil {
						effortoffer.Retract(run.Result)
					}
				} else {
					// The engine took cg-skills lines out of the listing (they are no saving), and
					// apply added the effort guide block (text Context Guru adds, no saving). The
					// accountant reads the client body with the same changes, so the two bodies tie
					// (apply.AccountantClient, here via Pre.Account's own adjust closure -- the
					// gap-4 resolution this host now uses instead of building the same closure
					// itself from Pre.Orig).
					if tr.CGSkills.Removed > 0 || guide.Present() {
						pctx.SetClientView(adjust)
					}
					// The beta on the request, and the state for the resend and the settle. The
					// accountant prices the body without the marker, as in the proxy. With tool
					// deferral on, its own hook (deferOps) strips the marker first.
					if st := noteEffort(pctx, run, guide.Bytes); st != nil {
						if d := pipeline.GetState[deferState](pctx, deferStateKey); d == nil || d.di == nil {
							pctx.SetBilledBody(effortBilled(run))
						}
					} else if guide.Present() {
						logEffortGuide(guide)
					}
				}
				reportOps(pctx, tr.Run, ops, !appliedFlag)
				// Per-request byte-level view (the engine's token-level view is logged by
				// logEmitter.Run). The framework also emits a body-mutation session event.
				msg := "context-guru rewrote request body"
				if !appliedFlag {
					msg = "context-guru would rewrite request body (on_error: observe, not applied)"
				}
				slog.Info(msg,
					"provider", provider, "path", pipeline.SanitizeLogValue(pctx.Path), "session", sid,
					"bytesBefore", before, "bytesAfter", len(out), "pctSaved", pct(before, len(out)))
			}
		},
	}
	if prep := lifecyclePrepare(pre); prep.Panic != nil {
		// Prepare fails open on a panic in any step, hooks included: it forwards Pre.Orig
		// unchanged, same as this plugin did before #2503. That means no engine step actually ran,
		// so cg.applied must not claim a rewrite that never happened (issue #2503 open question 6).
		slog.Error("context-guru: lifecycle.Prepare recovered a panic; request forwarded fail-open",
			"panic", prep.Panic, "path", pipeline.SanitizeLogValue(pctx.Path))
		appliedFlag = false
	}
	// cg.* (accountant/events §6.9.1-§6.9.3): built here, where finalRes (apply.Result) is in
	// scope, and stashed for inferenceparser's emitRequestEvent, which cannot import context-guru
	// to build it itself. OnFinish's fillKeeperFacts fills in .KA once the response is known.
	accounting.SetCGEngineFacts(pctx, p.buildCGEngineFacts(pctx, finalRes, cgApplied(appliedFlag, pctx.Observing(), finalRes.Trace), compactionPoint, compactionPointSource))
	// cache.host_phase is stashed above, inside Apply, the instant applyBodyOpts returns
	// successfully (context-guru#1912, review finding on PR #2663) -- not here. A panic
	// recovered before Apply ran never reaches that line, so nothing is stashed here either.
	return cont
}

// reportOps stamps the ops (stampDryRun), keeps the splice lists of the request all or nothing, and
// reports them. This plugin builds every splice of a request (the engine's own, and the names list
// of tool deferral), so this list is the one that holds all of them: tool-prune and the accounting
// host add no splice. core/accounting cannot import context-guru (boundary_test.go), so the call is
// made here and not where RequestEnd reads the list. A splice without well-formed lists takes the
// lists off every splice of the request, as the library needs (accwire.SpliceListsAllOrNothing).
//
// acct.ops[].applied_call (accountant/events §6.9): accrec.NameAppliedOps gives each rewrite that put an
// earlier call's result in the body (a summary from a checkpoint) the id cg:applied:<ChangeID>, and maps
// it to that call (accounting.SetAppliedCalls). After the DryRun stamp, so a rewrite that did not reach
// the wire names no call. run is the engine's run report, nil when there is none.
func reportOps(pctx *pipeline.Context, run *cgcomponents.RunReport, ops []accountant.Operation, dryRun bool) {
	// ReportOps stamps DryRun under on_error: observe too. Doing it first means a shadow splice does not count
	// as a splice without lists.
	stampDryRun(ops, dryRun || pctx.Observing())
	ops, applied := accrec.NameAppliedOps(run, ops)
	accounting.SetAppliedCalls(pctx, applied)
	accwire.SpliceListsAllOrNothing(ops)
	pctx.ReportOps(ops...)
}

// stampDryRun sets DryRun on every op whose DryRun is not already true. Called with dryRun=true
// when the caller's SetBody did not apply the rewrite these ops describe, so a shadow write is
// never priced as if it reached the wire.
func stampDryRun(ops []accountant.Operation, dryRun bool) {
	if !dryRun {
		return
	}
	for i := range ops {
		ops[i].DryRun = true
	}
}

// reportResult turns one apply.BodyOpts result into the body to forward, whether it changed, and
// the ops that describe it — WITHOUT reporting them. Split out of OnRequest so the accounting
// side (what would be reported) is testable directly against a hand-built apply.Result, without
// re-running the engine — a second apply.BodyOpts call against the same session/store would
// observe state the first call already mutated, not reproduce it.
//
// Thread: names the request's accounting thread from the engine's own thread split
// (design §5.4/§5.5, Opts.ThreadOf in OnRequest). accountingThread keeps
// core/accounting.ThreadOf's default rule for the primary thread ("main") and for a named agent
// (its subagent id and parent), and names a prefix-continuity thread with the engine's id.
//
// Ops: the engine's Trace.Ops plus the envelope ops (envelopeOps), built only when the engine
// produced a rewrite (changed && non-empty out). The caller must call pctx.SetBody(out) BEFORE
// reporting these — mirroring tool-prune's applied := pctx.SetBody(out); ReportOps(...!applied)
// ordering — and stamp DryRun from whether that write actually applied, not from whether the
// engine merely computed it: reporting here, before SetBody, would price a shadow write (an
// earlier enforced writer's bytes already in effect) as a real saving.
// pre is the body tool deferral read, nil when deferral changed nothing (deferTools).
func reportResult(pctx *pipeline.Context, res apply.Result, pre []byte) (out []byte, changed bool, ops []accountant.Operation) {
	// A request whose agent Cortex names (pctx.Subagent) keeps core/accounting's rule, whatever
	// thread the engine gave it. The two validate an agent id differently: model.SubagentHeader
	// takes any printable value up to 128 bytes, and thread.HeaderAgentID only [A-Za-z0-9_.:@-].
	// For an id only Cortex takes ("agent 7"), the engine resolves a p: thread, and accounting
	// would lose the subagent id it used before threads (review finding).
	if id, parent, ok := accountingThread(res.Trace.Thread); ok && pctx.Subagent() == "" {
		pctx.SetAccountingThread(id, parent)
	}
	// A head-TTL relabel (cache.strategy: 1-hour-head, or a 1-hour-always/-on-wait OneHourFirst
	// relabel) sets Trace.HeadTTL1h. Since context-guru v0.7.8 (#1356) it also sets res.Changed on
	// every return path, and ORing Trace.HeadTTL1h in still covers an older engine. But a body
	// already at ttl "1h" sets both with nothing rewritten (apply's own doc: "count it as head all
	// the same"). The byte comparison keeps that case from calling SetBody on identical bytes.
	out, changed = res.Body, res.Changed || res.Trace.HeadTTL1h
	if res.Trace.HeadTTL1h && bytes.Equal(res.Body, pctx.Body) {
		changed = false
	}
	if changed && len(out) > 0 {
		ops = append(ops, res.Trace.Ops...)
		// The tools and system changes apply makes report no op of their own; they are found
		// by diffing this plugin's input against its output (envelope.go). pctx.Body is still
		// the input here: the caller sets the output after this returns.
		//
		// The input is the client body as the accountant reads it: with the effort guide block that apply
		// added (apply.AccountantClient), which is no operation. The output is read without the effort
		// marker, as the accountant prices it: the operations' positions are those of the body without it
		// (effortoffer.Run.Without). When the marker cannot be found, the billed-body hook says so and the
		// accountant books no figure.
		in, acc, accPre := apply.AccountantClient(pctx.Body, res.Trace), out, pre
		if run := res.Trace.Effort; run != nil {
			if w, ok := run.Without(out); ok {
				acc = w
			}
			if pre != nil {
				if w, ok := run.Without(pre); ok {
					accPre = w
				}
			}
		}
		if pre != nil {
			ops = append(ops, deferOps(pctx, in, accPre, acc)...)
		} else {
			ops = append(ops, accrec.EnvelopeOpsFor(in, acc, nil)...)
		}
	}
	return out, changed, ops
}

// OnResponse drives the in-band expand continuation loop when marker_mode: full is active
// (markerModeFull): a model that called context_guru_expand gets its answer resolved and
// spliced back in, same as the bifrost proxy's own round loop (now inband.Drive there too). A
// summary-mode (or off) config reaches none of this -- see runExpandLoop, plugin_expand.go.
//
// ctx is no longer discarded: both proxies bound it to the response phase's own deadline
// (httpx.TeardownContext) before calling RunResponse, and runExpandLoop needs that real deadline
// to bound its own rounds instead of running detached on context.Background() (cortex#2530
// re-review item 2).
func (p *ContextGuru) OnResponse(ctx context.Context, pctx *pipeline.Context) pipeline.Action {
	p.runExpandLoop(ctx, pctx)
	return pipeline.Action{Type: pipeline.Continue}
}

// selfCall reports whether pctx is one of the plugin's own calls (an engine model call or a
// keep-alive ping), by equality with the per-process sentinel: a caller setting the header to
// any guessed value skips nothing.
func (p *ContextGuru) selfCall(pctx *pipeline.Context) bool {
	return pctx.Headers != nil && p.sentinel != "" && pctx.Headers.Get(sentinelHeader) == p.sentinel
}

// Shutdown stops both sweeps and releases every held credential before returning: on a
// hot-reload this instance is the old one, and its holds must not outlive it. The hold sweep is
// stopped before releaseAll, so the sweep goroutine's own release of an expired hold cannot race
// this one releasing the same hold a second time.
func (p *ContextGuru) Shutdown(context.Context) error {
	p.stopMu.Lock()
	p.stopped.Store(true)
	p.stopMu.Unlock()
	if p.keeper != nil {
		p.keeper.Shutdown()
	}
	if p.disp != nil {
		p.disp.Close()
	}
	if p.holds != nil {
		p.holds.stopSweep()
		p.holds.releaseAll()
		p.holds.d.Close()
	}
	if d := p.stateDisk.Swap(nil); d != nil {
		_ = d.Close()
	}
	// The pointer stays: a request still draining on this instance reads it in OnFinish. Flow.Retry
	// calls Prober.Forget, which persists through the file (Prober.Persist = hist.SaveVerdict) when
	// this was the last user and release just closed it — that write then only logs (hist's own
	// DEBUG), and the forgotten verdict does not survive a restart. The effect is small: the break
	// Retry records is itself in-memory only and does not survive a restart either. Init acquires
	// once, so this releases once.
	p.defer_.release()
	unregisterLive(p) // after the last flush: an erase during it still reached this instance
	return nil
}

// kaArrived marks, on pctx, that THIS request's OnRequest opened a keep-alive arrival — set only
// when the Arrive gate there passed (see OnRequest). Record itself departs on every path, via its
// own deferred Keeper.Depart; what it does not cover is a path that never reaches Record at all.
// OnFinish checks this marker in a deferred call and, when set and Record was not reached, calls
// Depart with the same key Arrive used — otherwise that arrival stays open on its thread's key
// forever (until Forget or a restart), which the keeper's sweep reads as a request still in
// flight and never pings again.
type kaArrived struct{ key keepalive.Key }

// kaArrivedStateKey is this plugin's own key into pctx.Extensions.Custom (see pipeline.SetState) —
// per-request, so it cannot be confused with another request sharing the same session.
const kaArrivedStateKey = "context-guru-keepalive-arrived"

// kaShadow marks a request this plugin saw under on_error: observe: the keeper holds nothing
// for it, so no keep-alive ping is ever sent on the caller's credential in shadow mode.
type kaShadow struct{}

// kaShadowStateKey is this plugin's key for kaShadow.
const kaShadowStateKey = "context-guru-keepalive-shadow"

// resolvedSession holds the session id OnRequest resolved (sessionID(pctx), before
// the deferred stripOwnHeaders runs), for OnFinish to read back instead of resolving
// again under a header set that strip has already emptied of every
// x-context-guru-* header, x-context-guru-session included.
type resolvedSession struct{ id string }

// resolvedSessionStateKey is this plugin's key for resolvedSession.
const resolvedSessionStateKey = "context-guru-session-id"

// cgMode holds the operating mode OnRequest computed (componentsModeFor), for OnFinish to read
// back. OnFinish runs with no policy of its own (dispatchFinish does not set pctx's currentPolicy),
// so pctx.Observing() is always false there: calling componentsModeFor(pctx) again inside
// finishEngine silently always answered sync, even for a request actually dispatched under
// on_error: observe (cortex#2280 item 6, must-fix review).
type cgMode struct{ mode cgcomponents.Mode }

// cgModeStateKey is this plugin's key for cgMode.
const cgModeStateKey = "context-guru-mode"

// OnFinish hands the finished request to the keeper. Here and not in OnResponse: inference-parser
// settles token counts after this plugin's response hook, and by OnFinish they are final and
// pctx.Body still holds the compacted bytes that went upstream. A mapping and one Record call —
// no I/O — so it stays far inside the finish timeout and cannot change the outcome.
func (p *ContextGuru) OnFinish(_ context.Context, pctx *pipeline.Context) {
	// First, before any early return: the calls of this request's run were made and billed whatever
	// happens to this request (callbooking.go).
	p.finishRunCalls(pctx)
	// Not sessionID(pctx): OnRequest's deferred stripOwnHeaders has already deleted
	// every x-context-guru-* header, x-context-guru-session included, by the time
	// OnFinish runs, so a fresh call here can resolve a DIFFERENT id (or "" with no
	// identity) than the one OnRequest arrived, recorded a thread for and touched
	// (review finding). "" when OnRequest returned before reaching its own
	// SetState call — self_call, not gated, or no body — which is exactly when the
	// checks below also return before sid is used.
	sid := ""
	if s := pipeline.GetState[resolvedSession](pctx, resolvedSessionStateKey); s != nil {
		sid = s.id
	}
	arrived := pipeline.GetState[kaArrived](pctx, kaArrivedStateKey)
	// Depart this request's arrival on every path that does not reach Record — the early returns
	// below, and a panic in stashSent, finishEngine or recordFor, which the pipeline's
	// dispatchFinish recovers (without this the arrival would stay open until a restart). Not unconditional:
	// Record departs for itself, and a second Depart would release a CONCURRENT request's count
	// on the same thread. `recorded` is set immediately before Record.
	//
	// That covers a request that finishes after Shutdown (one still draining on the old pipeline
	// after a hot-reload), which must hold nothing: no sweep would ever ping it, and Shutdown's
	// sweep over the live entries does not touch the inflight count. It also covers what
	// recordFor skips — a subagent request that names no agent, and one with no inference parse.
	recorded := false
	defer func() {
		if arrived != nil && !recorded {
			p.keeper.Depart(arrived.key)
		}
	}()
	p.stopMu.RLock()
	defer p.stopMu.RUnlock()
	if p.stopped.Load() {
		return
	}
	if p.selfCall(pctx) || !p.actsOn(pctx) {
		return
	}
	if sid != "" {
		p.stashSent(pctx)
		// recordKeepAlive is wired onto lifecycle.Fin.Touch, inside finishEngine (context-
		// guru#1811): it runs there, not here, so lifecycle.Finish itself hands the request to the
		// keep-alive, in the order it documents (Touch first). `recorded` is set from inside it,
		// immediately before p.keeper.Record, for the deferred Depart above.
		p.finishEngine(pctx, p.recordKeepAlive(pctx, sid, &recorded))
		// Independent of keep-alive: a thread's own real requests must seed the restart grace
		// too, not just pings (rossoctl/cortex#2277 item 1). th is the same session/id pair
		// OnRequest's BodyOpts call keyed this request's Tracker entry under.
		if th := pipeline.GetState[cgThread](pctx, cgThreadStateKey); th != nil {
			p.markThreadSeen(th.session, th.id, p.wallNow())
		}
	}
	p.finishDefer(pctx)
	p.finishEffort(pctx)
	// Unconditional: cg.expand.* must land whether or not runExpandLoop (OnResponse) itself
	// reached its own fillExpandFacts call -- it still makes one, but several of its own early
	// returns (markerModeFull off, an unreconstructable SSE stream, no thread) must not drop a
	// note OnRequest's repairExpandErrors already made on the same accumulator (context-
	// guru#1784). fillExpandFacts (events_facts.go) reads the accumulator back via GetState,
	// never creating one: a request that noted nothing gets a nil acc, which is "nothing to
	// report" (cg.Expand stays nil), not a zero-valued group standing in for it.
	fillExpandFactsForFinish(pctx)
}

func isSubagent(pctx *pipeline.Context) bool {
	inf := pctx.Extensions.Inference
	return inf != nil && inf.AgentRole == pipeline.AgentRoleSubagent
}

// gated reports whether the request path is an inference path the plugin acts on: one ending in
// one of inferencePaths, or any path the inference parser reads as the Responses API
// (isResponsesPath), which is how Codex logged in with ChatGPT is reached.
func (p *ContextGuru) gated(path string) bool {
	if isResponsesPath(path) {
		return true
	}
	for _, s := range inferencePaths {
		if path == s || strings.HasSuffix(path, s) {
			return true
		}
	}
	return false
}

// staticModelFor returns the configured cheap model for one request, carrying pctx so
// cgModel.Complete can report that model call's spend op to the right request. p.static
// is a template shared across requests (built once at Configure) and holds no pctx of
// its own; nil when no static model is configured.
func (p *ContextGuru) staticModelFor(pctx *pipeline.Context) cgcomponents.Model {
	if p.static == nil {
		return nil
	}
	return *p.static
}

// dialectFor maps the request path to the bifrost provider the engine parses the body as, and
// the wire envelope within it: OpenAI's Responses API ("responses") is a different body shape
// (instructions + input) from Chat Completions, which apply.Opts.API selects. The mapping itself
// is bifrostprovider.ProviderFor (cortex#2647): core/plugins/inferenceparser needs the same
// answer, for the same reason (it has no bschemas.ModelProvider of its own either), so it lives
// in its own package rather than in either plugin -- NOT in core/parse/inference itself, because
// that package also reaches cmd/agentop and scripts/readme-demo, which must not gain a bifrost
// dependency (bifrostprovider's own doc comment).
func dialectFor(path string) (bschemas.ModelProvider, string) {
	return bifrostprovider.ProviderFor(path)
}

// actsOn reports whether the plugin acts on pctx: an inference path (gated) and, for the Responses
// API, a body the inference parser read as a Responses request. gated matches a Responses path by
// its ending, which is the parser's rule, and the parser then checks the body for `input`. This
// plugin reads that check (pctx.Extensions.Inference) rather than repeating it. Without it, a JSON
// body on any other path ending in /responses reached the engine, whose toolfilter edits a
// top-level tools array before it checks for input (#2449 review). The parser has run by now: this
// plugin requires it (RequiresAny), and body readers precede every mutator.
func (p *ContextGuru) actsOn(pctx *pipeline.Context) bool {
	if !p.gated(pctx.Path) {
		return false
	}
	return !isResponsesPath(pctx.Path) || pctx.Extensions.Inference != nil
}

// isResponsesPath reports whether path is an OpenAI Responses-API endpoint, by the inference
// parser's own rule (inference.ProtocolFor) rather than a copy of it. The public /v1/responses
// and Codex's chatgpt.com gateway, /backend-api/codex/responses, end the same way and share no
// prefix. This plugin's own list matched only /v1/responses, so it skipped every request of a
// Codex logged in with ChatGPT, which the parser reads and records (#1365). gated and
// dialectFor both ask here, so the two cannot disagree: a path gated without the Responses
// dialect would be read as Chat Completions.
func isResponsesPath(path string) bool {
	return inference.ProtocolFor(path) == inference.ProtocolResponses
}

// oneHourFirstFor is apply.Opts.OneHourFirst, the 1-hour-always/-on-wait strategies' own effect
// (p.kaPol.OneHourAlways/OneHourOnWait; 1-hour-head is HeadTTL1h above, a different strategy).
// nil when there is no keeper: apply.go's own doc says nil never relabels, the same contract
// context-guru-proxy's keepalive.Handler.oneHourFirstFor relies on.
//
// keepalive.Keeper.OneHourFirstStore takes a tenant id this single-process plugin has no
// equivalent of (one process, one deployment, not the proxy's multi-tenant registry), passed "".
// route is pctx.Path, the same value recordFor gives keepalive.Record.Route (keepalive.go), so
// oneHourRoute keys this call's st.off/st.costly lookups the same way the keeper's own
// bookkeeping does.
//
// p.store is the same store OnFinish puts on Record.Store, just before p.keeper.Record(r)
// (recordFor itself does not set it), so a thread's 1-hour state survives a restart:
// OneHourFirstStore reads it back the first time this process sees the thread, and Record's own
// write-through (via Record.Store) keeps it current after that. OneHourFirst (no store) would
// leave every thread cold again after each restart (context-guru#1597).
//
// threadID is the keeper's key for this request (keeperKey: the thread resolveThread found), not
// the library's threadID argument, so this call's Key{Thread:...} keys the same entry as the
// keeper's own Arrive/Depart/Record calls for the same request. The two are equal whenever apply
// resolved the thread, because apply's thread is the same resolveThread result (threadOfFor).
func (p *ContextGuru) oneHourFirstFor(pctx *pipeline.Context, sid string, provider bschemas.ModelProvider, endpoint string) func(session, threadID, model string, toolsDeclared bool) bool {
	if p.keeper == nil || (!p.kaPol.OneHourOnWait && !p.kaPol.OneHourAlways) {
		return nil
	}
	mode := keepalive.OneHourMode{Always: p.kaPol.OneHourAlways, RebuildTokens: int64(p.kaPol.OneHourRebuildTokens)}
	key, _ := keeperKey(pctx, sid)
	threadID := key.Thread
	route := pctx.Path
	return func(session, _ /* the same thread; see threadID above */, model string, toolsDeclared bool) bool {
		return p.keeper.OneHourFirstStore(p.store, "", session, threadID, provider, endpoint, route, model, toolsDeclared, mode)
	}
}

// modelsFor is the engine's model spec for one request: the static model, and the request's own
// model as the incoming one. On Anthropic that is cheapmodel.Anthropic on the caller's held
// credential (incoming_anthropic.go); on OpenAI chat completions it is incomingModel. An absent
// client stays a nil interface, never a typed nil: the engine checks the interface.
// modelsFor builds the static and incoming models for this request, UNLESS the plugin runs
// under on_error: observe, when it builds neither.
//
// Observing's own doc says a shadow pass changes nothing: "nothing it does this pass takes
// effect". The keep-alive keeper already holds this line (OnRequest: "UNDER on_error: observe
// NOTHING IS HELD... that ping is real, billed spend — the opposite of a shadow run"). Before
// this, the engine's own model-calling components (cache_aware_summarizer, extract_llm,
// extract_llm_sweep) did not: cgModel.Complete and meteredDispatcher always send the real HTTP
// call, and dryRun only changes how the resulting op is REPORTED (Projected, left out of every
// total) — the call itself, and its cost on the caller's own credential, already happened.
// Returning an empty ModelSpec here makes every model.source: incoming or
// model: component degrade to deterministic/no-op under observe, the same way the keeper
// degrades to no ping: observe measures what the DETERMINISTIC reducers would do, at the cost
// of not previewing what the model-backed ones would add. It also means anthropicIncoming is
// never called under observe, so no credential hold is taken for a mode that is supposed to
// hold nothing.
func (p *ContextGuru) modelsFor(pctx *pipeline.Context, provider bschemas.ModelProvider, api string) cgcomponents.ModelSpec {
	if pctx.Observing() {
		return cgcomponents.ModelSpec{}
	}
	spec := cgcomponents.ModelSpec{Static: p.staticModelFor(pctx)}
	if provider == bschemas.Anthropic {
		if m, ok := p.anthropicIncoming(pctx); ok {
			spec.Incoming = m
		}
	} else if m := p.incomingModel(pctx, provider, api); m != nil {
		spec.Incoming = m
	}
	return spec
}

// incomingModel reconstructs the agent's own model client from the live request
// (base URL + token-exchanged Authorization + the request's model), so an engine
// component with model.source: incoming reuses it. OpenAI chat-completions dialect
// only (llmclient speaks /v1/chat/completions, not the Responses API's
// instructions+input shape). It returns nil for anthropic (modelsFor uses
// anthropicIncoming there), for api == "responses", or when the pieces aren't
// present. Then the engine falls back to the static model or degrades to
// deterministic.
func (p *ContextGuru) incomingModel(pctx *pipeline.Context, provider bschemas.ModelProvider, api string) cgcomponents.Model {
	if provider != bschemas.OpenAI || api == "responses" || pctx.Host == "" {
		return nil
	}
	model := modelFromBody(pctx.Body)
	if model == "" {
		return nil
	}
	scheme := pctx.Scheme
	if scheme == "" {
		scheme = "http"
	}
	bearer := ""
	if pctx.Headers != nil {
		bearer = strings.TrimPrefix(pctx.Headers.Get("Authorization"), "Bearer ")
	}
	return cgModel{
		c: llmclient.New(llmclient.Options{
			Endpoint:           scheme + "://" + pctx.Host,
			Model:              model,
			Bearer:             bearer,
			Timeout:            p.modelTO,
			SentinelHeaderName: sentinelHeader,
			SentinelValue:      p.sentinel,
			HTTPClient:         modelHTTPClient(p.modelTO, p.localInstall),
		}),
		maxTokens: p.modelMax,
		model:     model,
		host:      pctx.Host,
	}
}

// modelFromBody pulls the top-level "model" field from an OpenAI/Anthropic
// chat-completions request body.
func modelFromBody(body []byte) string {
	var m struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &m)
	return m.Model
}

// sessionID keys per-session engine state to the conversation. It defers to
// context-guru's one documented order via apply.ExplicitSessionFor, so every
// host resolves the same id: (1) the x-context-guru-session header, (2) the
// request body's own ids, (3) the route agent's id — Cortex has no route agent,
// so it passes nil — and (4) the client's own id from its headers (agent.Identify:
// Codex session-id, OpenCode x-opencode-session-id).
//
// Cortex's own session id (pctx.SessionID: the A2A contextId, or a header named
// in session.id_headers) is not in that list. It sits below only an explicit
// x-context-guru-session header, so the one case that worked before — Claude
// Code, whose id arrives in pctx.SessionID — keeps resolving the same id.
//
// It is returned directly, NOT passed to apply.ExplicitSessionFor as the
// x-context-guru-session header value (apply.ExplicitSessionFor's own doc
// comment suggests that for a host with no route agent). ExplicitSessionFor's
// header candidate is filtered by context-guru's own, narrower allow-list
// (session.safeExplicit: ~170 bytes, no separators) before it is preferred over
// a client id (Codex session-id, OpenCode x-opencode-session-id); Cortex's own
// pctx.SessionID is already validated by its own, wider rule
// (core/session/idheader.go: printable, up to 256 bytes) and would silently
// lose to a present client id whenever it fails the narrower one — breaking the
// "pctx.SessionID is above the client id" order this function promises
// (review finding). Returning it directly keeps that promise regardless of
// context-guru's charset.
//
// When context-guru resolves nothing, it falls back to the caller subject for
// multi-tenant store-key isolation. Returns "" when neither is available;
// OnRequest treats that as "skip compaction" rather than sharing one store key
// across unrelated callers.
func sessionID(pctx *pipeline.Context) string {
	h := pctx.Headers
	if h == nil {
		h = http.Header{}
	}
	if h.Get(apply.SessionHeader) == "" && pctx.SessionID != "" {
		return pctx.SessionID
	}
	if sid := apply.ExplicitSessionFor(h, nil, agent.Identify(h), pctx.Body); sid != "" {
		return sid
	}
	if pctx.Identity != nil {
		return pctx.Identity.Subject()
	}
	return ""
}

// ConfigSchema surfaces the operator-facing fields in agentop / /v1/plugins.
func (p *ContextGuru) ConfigSchema() []pipeline.FieldSchema {
	return []pipeline.FieldSchema{
		{Name: "cheap_model", Type: "object", Description: "Optional static cheap model for LLM-backed components (summarize, extract:code); context-guru-proxy's own name for the same concept is CHEAP_MODEL*. Its calls honour HTTPS_PROXY except on a local install, where it points at Cortex itself. max_concurrent bounds concurrent calls to it, process-wide; default 4, the same default as context-guru-proxy's --cheap-model-concurrent flag."},
		{Name: "engine", Type: "object", Description: "Native context-guru config: preset / pipeline / per-component (marker_mode) / store / cache. " +
			"cache.strategy picks a named prompt-cache policy -- none, auto, 1-ping, 2-ping, 1-hour-head, 1-hour-on-wait, 1-hour-always, 30-min-ping -- " +
			"resolved by context-guru itself (config.LookupStrategy), not reimplemented here; see context-guru's docs/how-to/cache-strategies.md. " +
			"Unset: this plugin fills cache.strategy with \"auto\" itself (only when no cache: key is present at all), so keep-alive stays on by default on every install."},
		{Name: "context_window", Type: "object", Description: "Where model context windows come from, for fraction-of-window triggers (cache_aware_summarizer's 0.9): model_info (litellm | off; default litellm on a local install, off elsewhere, and litellm wherever model_info_url is set), model_info_url, windows (model id -> tokens, exact)."},
		{Name: "cache_mode", Type: "string", Description: "Override whether the engine places prompt-cache breakpoints on the outbound request at all: \"auto\" (default), \"on\" or \"off\". The same field and the same three values as context-guru-proxy's CACHE_MODE environment variable."},
	}
}

var (
	_ pipeline.Plugin               = (*ContextGuru)(nil)
	_ pipeline.Configurable         = (*ContextGuru)(nil)
	_ pipeline.SchemaProvider       = (*ContextGuru)(nil)
	_ pricing.ResolverConsumer      = (*ContextGuru)(nil)
	_ plugins.AccountingConsumer    = (*ContextGuru)(nil)
	_ pipeline.Initializer          = (*ContextGuru)(nil)
	_ pipeline.Shutdowner           = (*ContextGuru)(nil)
	_ pipeline.Finisher             = (*ContextGuru)(nil)
	_ cgcomponents.KeepAliveEmitter = logEmitter{}
	_ cgcomponents.KeepAliveEmitter = pingEmitter{}
)

// engineNow is the time BodyOpts reads as now: p.now when a test set it, else zero, which BodyOpts
// reads as time.Now.
func (p *ContextGuru) engineNow() time.Time {
	if p.now == nil {
		return time.Time{}
	}
	return p.now()
}

// wallNow is p.now when a test set it, else the real clock -- unlike engineNow, never zero, because
// markThreadSeen needs an actual timestamp to write, not "let the callee default it."
func (p *ContextGuru) wallNow() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// lastThreadSeen is modes.Tracker's SetLastSeen lookup (wired in Configure). key is exactly
// thread.Key(session, threadID), built the same way markThreadSeen built it when it wrote the
// record: the Tracker itself builds this key (apply.go's turnKey/graceAliasKey) from a session id
// (or, for a headerless turn, the content alias) and the thread id, so no translation happens
// here. have=false for a key markThreadSeen never wrote, or with no state database to read from,
// reads as "really new thread," same as having no lookup at all (modes.Tracker's #759 start-time
// rule then answers instead, inside lastThreadSeen's own fail-open contract).
//
// This reads p.stateDB directly, not p.store: context-guru's own store.Disk refuses any key
// outside its fixed prefix allowlist (store.StatePrefixes), so a key under this plugin's own
// prefix would stay in memory only and never survive a restart or a config reload -- the one
// thing this lookup exists for (review finding on #2295). p.stateDB is the same SQLite file
// context-guru's own session_state table lives in, in a table of this plugin's own that
// context-guru never reads or writes.
func (p *ContextGuru) lastThreadSeen(key string) (atMs int64, known, have bool) {
	if p.stateDB == nil || !ensureThreadSeenTable(p.stateDB) {
		return 0, false, false
	}
	var at int64
	if err := p.stateDB.QueryRow(`SELECT at_ms FROM `+threadSeenTable+` WHERE thread_key = ?`, key).Scan(&at); err != nil {
		return 0, false, false
	}
	return at, true, true
}

// markThreadSeen records that session's threadID thread was active at t -- the fact
// lastThreadSeen reads back after a restart or a config reload. session is the id the Tracker
// itself keyed the thread under for this request or ping: OnFinish passes the session cgThread
// recorded (res.Trace.Session, set in OnRequest from the engine's own apply.Trace), and a
// keep-alive ping passes its own KeepAliveReport.Session, the id its Record was filed under.
//
// The write is monotone (MAX, never a plain overwrite): a slower ping landing after a newer real
// request already wrote a later time must not move the clock backwards. With no state database
// the record cannot survive a restart anyway, so nothing is written; the Tracker's own in-memory
// record already covers this process's own lifetime.
func (p *ContextGuru) markThreadSeen(session, threadID string, t time.Time) {
	if p.stateDB == nil || session == "" || t.IsZero() || !ensureThreadSeenTable(p.stateDB) {
		return
	}
	if _, err := p.stateDB.Exec(`INSERT INTO `+threadSeenTable+`(thread_key, at_ms) VALUES (?, ?)
		ON CONFLICT(thread_key) DO UPDATE SET at_ms = MAX(at_ms, excluded.at_ms)`,
		thread.Key(session, threadID), t.UnixMilli()); err != nil {
		slog.Warn("context-guru: could not record the thread's restart-grace activity", "error", err)
	}
}
