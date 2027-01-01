package contextguru

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/credmask"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/cortex/core/pipeline"
)

func finishedPctx(status int, role pipeline.AgentRole) *pipeline.Context {
	p := inferencePctx("/v1/messages", []byte(`{"model":"claude-sonnet-5","messages":[]}`))
	p.StartedAt = time.Unix(1_700_000_000, 0)
	p.StatusCode = status
	p.Headers = http.Header{"Authorization": {"Bearer caller"}, "Anthropic-Version": {"2023-06-01"}}
	p.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5",
		InputTokens: 3, CacheReadTokens: 48_000, OutputTokens: 120,
		PresentKinds: 1 | 2 | 4 | 8, AgentRole: role}
	return p
}

// heldCount is how many Refs the dispatcher holds.
func heldCount(p *ContextGuru) int { return p.disp.held.Len() }

// isHeld reports whether d's table still holds ref.
func isHeld(d *cortexDispatcher, ref dispatch.Ref) bool {
	found := false
	d.held.Range(func(r dispatch.Ref, _ heldTarget, _ []credmask.HeldHeader) bool {
		found = r == ref
		return !found
	})
	return found
}

// keepAliveTestConfig turns keep-alive on with the prefix floor out of the way, through
// engine.cache directly (keep_alive: is retired). keepalive_wait_plan: false keeps these
// fixtures' established flat-ping behavior: they are about keeper plumbing, not wait
// classification, and finishedPctx never calls a tool, which the per-wait plan treats as "no ping
// yet" (#858) -- a deliberate, data-backed engine default (see cache-strategies.md), just not
// what these tests are about.
const keepAliveTestConfig = `{"engine": {"cache": {"keepalive": true, "keepalive_min_prefix_tokens": 1, "keepalive_wait_plan": false}}}`

// keepAlivePlugin is a configured, started plugin with keep-alive on and the prefix floor out of
// the way; Shutdown runs at cleanup.
func keepAlivePlugin(t *testing.T) *ContextGuru {
	t.Helper()
	p := configured(t, keepAliveTestConfig)
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(t.Context()) })
	return p
}

// finishTurns drives n finished main-thread requests through OnRequest and OnFinish.
func finishTurns(t *testing.T, p *ContextGuru, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		pctx := finishedPctx(200, pipeline.AgentRoleMain)
		invokeReq(p, pctx)
		p.OnFinish(t.Context(), pctx)
	}
}

func TestRecordForMapsAFinishedRequest(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	r, ok := recordFor(finishedPctx(200, pipeline.AgentRoleMain), "s1", pol, func() dispatch.Ref { return "" }, logEmitter{})
	if !ok {
		t.Fatal("a finished main-thread request was not recorded")
	}
	if r.Key.Session != "s1" || r.Key.Thread != "" || r.Status != 200 || r.Provider != bschemas.Anthropic {
		t.Fatalf("record = %+v", r)
	}
	if r.Usage.CacheRead != 48_000 || r.Usage.FreshInput != 3 || r.Usage.Output != 120 || !r.UsageOK {
		t.Fatalf("usage = %+v ok=%v", r.Usage, r.UsageOK)
	}
	if r.Route != "/v1/messages" || r.Endpoint != "ollama" || r.Hold == nil {
		t.Fatalf("route/endpoint/hold = %q %q %v", r.Route, r.Endpoint, r.Hold != nil)
	}
	if !r.StartedAt.Equal(time.Unix(1_700_000_000, 0)) || len(r.Body) == 0 || r.Emitter == nil {
		t.Fatalf("startedAt/body/emitter = %v %d %v", r.StartedAt, len(r.Body), r.Emitter)
	}
}

// A request on the public Responses path is kept alive, and one on Codex's chatgpt.com gateway is
// not: the library reads that path as Chat Completions, so its ping would carry max_tokens on a
// Responses body, and that gateway may need headers a ping does not copy (pingWireMatches). This
// fails if a library bump makes the library read Codex's path, so that keeping it alive is a
// decision, made with a capture of what the gateway accepts.
//
// A prefixed public path, /openai/v1/responses, is not kept alive either. It was before #2449,
// with a ping built in the Chat Completions shape for the same reason (#2449 review).
func TestRecordForSkipsCodexsChatGPTGateway(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	for path, want := range map[string]bool{"/v1/responses": true, "/backend-api/codex/responses": false,
		"/openai/v1/responses": false} {
		pctx := finishedPctx(200, pipeline.AgentRoleMain)
		pctx.Path = path
		pctx.Body = []byte(`{"model":"gpt-5.6","input":[{"type":"message","role":"user","content":"hi"}]}`)
		pctx.Extensions.Inference.Model = "gpt-5.6"
		if _, ok := recordFor(pctx, "s1", pol, func() dispatch.Ref { return "" }, logEmitter{}); ok != want {
			t.Errorf("%s: recorded = %v, want %v", path, ok, want)
		}
	}
}

func TestRecordForUsageNotOKWithoutCacheTiers(t *testing.T) {
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Extensions.Inference.PresentKinds = 1 | 8 // input + output only
	r, ok := recordFor(pctx, "s1", cachePolicy(cgconfig.CacheConfig{KeepAlive: true}), nil, logEmitter{})
	if !ok || r.UsageOK {
		t.Fatalf("ok=%v usageOK=%v; want recorded with UsageOK false", ok, r.UsageOK)
	}
}

func TestRecordForSkipsSubagentsAndMissingInputs(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	if _, ok := recordFor(finishedPctx(200, pipeline.AgentRoleSubagent), "s1", pol, nil, logEmitter{}); ok {
		t.Error("a subagent request was recorded under the main thread's key")
	}
	if _, ok := recordFor(finishedPctx(200, pipeline.AgentRoleMain), "", pol, nil, logEmitter{}); ok {
		t.Error("a request with no session was recorded")
	}
	p := finishedPctx(200, pipeline.AgentRoleMain)
	p.Extensions.Inference = nil
	if _, ok := recordFor(p, "s1", pol, nil, logEmitter{}); ok {
		t.Error("a request with no inference parse was recorded")
	}
}

func TestPolicyDefaults(t *testing.T) {
	p := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	// MaxUSDPerPing is an opt-in flat cap (context-guru #1444): 0 (unset) means no flat cap, not
	// DefaultKeepAliveMaxUSDPerPing -- a summary or sweep call that replaces a ping instead follows
	// the value rule (cost below the miss it protects), and an operator who wants a flat cap sets
	// keepalive_max_usd_per_ping explicitly.
	if !p.On() || p.Idle != time.Duration(cgconfig.DefaultKeepAliveIdle)*time.Second ||
		p.MaxPings != cgconfig.DefaultKeepAliveMaxPings ||
		p.MaxUSDPerPing != 0 ||
		p.MinPrefixTokens != cgconfig.DefaultKeepAliveMinPrefix {
		t.Fatalf("policy = %+v", p)
	}
	if cachePolicy(cgconfig.CacheConfig{}).On() {
		t.Fatal("keep-alive on with KeepAlive unset")
	}
	o := cachePolicy(cgconfig.CacheConfig{KeepAlive: true, KeepAliveIdleSeconds: 60,
		KeepAliveMaxPings: 5, KeepAliveMaxUSDPerPing: 0.1, KeepAliveMinPrefixTokens: 1000})
	if o.Idle != time.Minute || o.MaxPings != 5 || o.MaxUSDPerPing != 0.1 || o.MinPrefixTokens != 1000 {
		t.Fatalf("overrides not applied: %+v", o)
	}
}

// cacheConfigFor runs engine YAML through cgconfig.LoadBytes and returns its resolved `cache:`
// block, exercising the real strategy table (config.applyStrategy) rather than a hand-built
// CacheConfig — so these tests fail if context-guru ever renames a strategy's keys.
func cacheConfigFor(t *testing.T, engineYAML string) cgconfig.CacheConfig {
	t.Helper()
	cfg, err := cgconfig.LoadBytes([]byte(engineYAML))
	if err != nil {
		t.Fatalf("LoadBytes: %v", err)
	}
	return cfg.Cache
}

// A strategy named under engine.cache.strategy picks the policy, including whether keep-alive
// runs at all.
func TestPolicyStrategyAuto(t *testing.T) {
	cache := cacheConfigFor(t, "preset: balanced\ncache:\n  strategy: auto\n")
	pol := cachePolicy(cache)
	if !pol.On() {
		t.Fatalf("strategy auto: policy = %+v, want keep-alive on", pol)
	}
	if !pol.WaitPlan {
		t.Fatalf("strategy auto: WaitPlan = false, want the per-wait plan on")
	}
}

// "none" sets no cache key, so it must turn keep-alive off.
func TestPolicyStrategyNone(t *testing.T) {
	cache := cacheConfigFor(t, "preset: balanced\ncache:\n  strategy: none\n")
	pol := cachePolicy(cache)
	if pol.On() {
		t.Fatalf("strategy none: policy = %+v, want keep-alive off", pol)
	}
}

// WaitPlan is on by default for ANY resolved cache policy (config.CacheConfig.WaitPlanOn), not
// just a named strategy -- cachePolicy always goes through Resolved(), and WaitPlanOn()'s own
// default is "on" unless keepalive_wait_plan: false is set explicitly. That explicit opt-out is
// the only way off.
func TestPolicyWaitPlanOffNeedsAnExplicitKey(t *testing.T) {
	on := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	if !on.WaitPlan {
		t.Fatal("WaitPlan off with no keepalive_wait_plan key at all")
	}
	f := false
	off := cachePolicy(cgconfig.CacheConfig{KeepAlive: true, KeepAliveWaitPlan: &f})
	if off.WaitPlan {
		t.Fatal("WaitPlan on with keepalive_wait_plan: false")
	}
}

// recordFor carries the response's stop reason and tool names, which the keeper's WaitPlan
// needs to tell a tool wait from a wait for a person (docs/how-to/cache-strategies.md "Which
// wait is it?").
func TestRecordForCarriesStopReasonAndToolNames(t *testing.T) {
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Extensions.Inference.FinishReason = "tool_use"
	pctx.Extensions.Inference.ToolCalls = []pipeline.InferenceToolCall{{Name: "Bash"}, {Name: "Read"}}
	r, ok := recordFor(pctx, "s1", cachePolicy(cgconfig.CacheConfig{KeepAlive: true}), nil, logEmitter{})
	if !ok {
		t.Fatal("not recorded")
	}
	if r.Usage.StopReason != "tool_use" {
		t.Fatalf("StopReason = %q, want tool_use", r.Usage.StopReason)
	}
	if want := []string{"Bash", "Read"}; !strSliceEqual(r.ToolUseNames, want) {
		t.Fatalf("ToolUseNames = %v, want %v", r.ToolUseNames, want)
	}
	if r.ToolUseIncomplete {
		t.Fatal("ToolUseIncomplete = true; this parser always assembles ToolCalls in full")
	}
}

func strSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Keep-alive is on by default on every install, local or not, through Configure's own
// cache.strategy: auto default (injectDefaultCacheStrategy) -- not through keep_alive:, which is
// retired and so ignored (its two variants here just prove an old document still loads with no
// error, unchanged).
func TestKeepAliveOnByDefault(t *testing.T) {
	for _, local := range []bool{false, true} {
		for _, cfg := range []string{`{}`, `{"keep_alive": {}}`, `{"keep_alive": {"max_pings": 3}}`} {
			p := New()
			p.SetLocalInstall(local)
			if err := p.Configure(json.RawMessage(cfg)); err != nil {
				t.Fatal(err)
			}
			if p.keeper == nil || p.disp == nil || !p.kaPol.On() {
				t.Fatalf("local=%v %s: no keeper built, want keep-alive on by default", local, cfg)
			}
		}
	}
}

// injectDefaultCacheStrategy must reach a non-empty engine too, not just the all-defaults case
// TestKeepAliveOnByDefault pins: p.cfg.Engine decodes from JSON (Configure's json.RawMessage),
// so appending raw YAML text after it used to produce `{"preset":"xhigh"}\ncache:\n  strategy:
// auto\n` -- not one YAML document, since a flow mapping that is the whole first line cannot
// take more top-level keys after it. yaml.Unmarshal read that combined text without error (just
// the first document, silently dropping the appended cache: block), so keep-alive went off for
// every config that named an engine: at all, including the plain preset case (review finding).
func TestKeepAliveOnByDefaultWithANonEmptyEngine(t *testing.T) {
	for _, cfg := range []string{
		`{"engine":{"preset":"xhigh"}}`,
		`{"engine":{"preset":"balanced"}}`,
	} {
		p := configured(t, cfg)
		if p.keeper == nil || p.disp == nil || !p.kaPol.On() {
			t.Fatalf("%s: no keeper built, want keep-alive on by default", cfg)
		}
	}
	// An explicit cache.strategy: auto is the same as none at all -- just proving the "already
	// has a cache: key" branch of injectDefaultCacheStrategy still works, same as before.
	p := configured(t, `{"engine":{"preset":"xhigh","cache":{"strategy":"auto"}}}`)
	if p.keeper == nil || p.disp == nil || !p.kaPol.On() {
		t.Fatal("explicit cache.strategy: auto: no keeper built")
	}
}

// An explicit engine.cache.keepalive: false, with no cache.strategy named, must stay off: the
// operator wrote a cache: key, so injectDefaultCacheStrategy's "no cache: key at all" condition
// is false and it adds no cache.strategy: auto default on top of it (review finding — an earlier
// version of this check could not tell "keepalive: false" apart from "no cache: key", because a
// decoded false and an absent key are byte-identical on the plain bool CacheConfig.KeepAlive
// decodes to, and read only that).
func TestKeepAliveFalseWithNoStrategyStaysOff(t *testing.T) {
	p := configured(t, `{"engine": {"cache": {"keepalive": false}}}`)
	if p.keeper != nil || p.disp != nil {
		t.Fatal("a keeper was built with cache.keepalive: false and no strategy")
	}
	if p.kaPol.KeepAlive {
		t.Error("kaPol.KeepAlive is true with cache.keepalive: false and no strategy")
	}
}

// An engine: key whose children are all commented out (or an engine: with no value) reaches
// Configure as JSON "null", not "{}": yaml.Unmarshal into injectDefaultCacheStrategy's
// map[string]yaml.Node then leaves the map nil with no error, and doc["cache"] = cache would
// panic -- assignment to entry in nil map (review finding, a startup crash, and a crash of a
// running proxy on config reload since plugins/deps.go's Configure call has no recover).
// cgconfig.LoadBytes("null") itself already returns a zero config with no error, so this stays
// a no-op: injectDefaultCacheStrategy must not add a cache: key to a null engine.
// engine: null must not panic (the original finding) and must not diverge from an absent
// engine: either (review finding, a second pass over the first fix): both reach Configure's
// own default-to-balanced path, so both build a keeper under keep-alive's on-by-default rule,
// the same as TestKeepAliveOnByDefault's `{}` case.
func TestConfigure_NullEngineDoesNotPanic(t *testing.T) {
	p := configured(t, `{"engine": null}`)
	if p.keeper == nil || p.disp == nil || !p.kaPol.On() {
		t.Fatal("a null engine must build a keeper, the same as an absent engine")
	}
}

func TestKeepAliveCanBeTurnedOff(t *testing.T) {
	p := configured(t, `{"engine": {"cache": {"strategy": "none"}}}`)
	if p.keeper != nil || p.disp != nil {
		t.Fatal("a keeper was built with cache.strategy: none")
	}
	// The lifecycle hooks are no-ops with keep-alive off.
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	invokeReq(p, pctx)
	p.OnFinish(t.Context(), pctx)
	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestOnFinishHoldsTheCredentialOnlyForATrackedRequest(t *testing.T) {
	p := keepAlivePlugin(t)
	// Turn 0 is counted but never tracked (the engine's first-request gate).
	finishTurns(t, p, 2)
	if n := p.keeper.Stats().Live; n != 1 {
		t.Fatalf("live entries = %d, want 1", n)
	}
	if n := heldCount(p); n != 1 {
		t.Fatalf("held credentials = %d, want 1", n)
	}
	// A denied request on the same session retires nothing new and holds nothing.
	bad := finishedPctx(401, pipeline.AgentRoleMain)
	invokeReq(p, bad) // Arrive clears the tracked entry
	p.OnFinish(t.Context(), bad)
	if n := heldCount(p); n != 0 {
		t.Fatalf("held credentials after a 401 = %d, want 0", n)
	}
}

// TestOnFinishTracksAPiStyleRequest pins issue #2241's keeper-side half: a
// Pi/OpenCode request's id arrives only in the x-context-guru-session header,
// with no pctx.SessionID and no identity. OnFinish must resolve the SAME id
// OnRequest arrived the keeper on, not a fresh one under a header set that
// OnRequest's own deferred stripOwnHeaders has, by OnFinish time, already
// emptied of x-context-guru-session — which would resolve "" and leave the
// arrival open forever (review finding; see resolvedSessionStateKey).
func TestOnFinishTracksAPiStyleRequest(t *testing.T) {
	p := keepAlivePlugin(t)
	piTurn := func() *pipeline.Context {
		pctx := finishedPctx(200, pipeline.AgentRoleMain)
		pctx.SessionID = ""
		pctx.Headers.Set(apply.SessionHeader, "pi-sess-1")
		return pctx
	}
	// Turn 0 is counted but never tracked (the engine's first-request gate; see
	// TestOnFinishHoldsTheCredentialOnlyForATrackedRequest).
	for i := 0; i < 2; i++ {
		pctx := piTurn()
		invokeReq(p, pctx)
		p.OnFinish(t.Context(), pctx)
	}
	if n := p.keeper.Stats().Live; n != 1 {
		t.Fatalf("live entries = %d, want 1", n)
	}
	if n := heldCount(p); n != 1 {
		t.Fatalf("held credentials = %d, want 1", n)
	}
}

func TestSubagentRequestDoesNotClearTheMainThread(t *testing.T) {
	p := keepAlivePlugin(t)
	finishTurns(t, p, 2)
	sub := finishedPctx(200, pipeline.AgentRoleSubagent)
	invokeReq(p, sub)
	p.OnFinish(t.Context(), sub)
	if n := p.keeper.Stats().Live; n != 1 {
		t.Fatalf("live entries after a subagent request = %d, want the main thread's 1", n)
	}
	if n := heldCount(p); n != 1 {
		t.Fatalf("held credentials = %d, want 1", n)
	}
}

func TestSentinelRequestIsNeverRecorded(t *testing.T) {
	p := keepAlivePlugin(t)
	// The dispatcher's pings carry the plugin's own per-process value, which is what OnRequest
	// and OnFinish compare against; a guessed value is ordinary traffic.
	if p.disp.sentinel == "" || p.disp.sentinel != p.sentinel {
		t.Fatalf("dispatcher sentinel %q, want the plugin's %q", p.disp.sentinel, p.sentinel)
	}
	for i := 0; i < 2; i++ {
		pctx := finishedPctx(200, pipeline.AgentRoleMain)
		pctx.Headers.Set(sentinelHeader, p.sentinel)
		invokeReq(p, pctx)
		p.OnFinish(t.Context(), pctx)
	}
	if n := p.keeper.Stats().Live; n != 0 {
		t.Fatalf("a sentinel request was tracked: %d live", n)
	}
}

func TestShutdownReleasesHeldCredentials(t *testing.T) {
	p := configured(t, keepAliveTestConfig)
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	finishTurns(t, p, 2)
	if n := heldCount(p); n != 1 {
		t.Fatalf("held credentials before Shutdown = %d, want 1", n)
	}
	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := heldCount(p); n != 0 {
		t.Fatalf("held credentials after Shutdown = %d, want 0", n)
	}
}

// keep_alive is retired: ConfigSchema must not list it as a live field.
func TestConfigSchemaDoesNotListKeepAlive(t *testing.T) {
	for _, f := range New().ConfigSchema() {
		if f.Name == "keep_alive" {
			t.Fatal("ConfigSchema still lists the retired keep_alive field")
		}
	}
}

// TestASkippedSubagentRequestDoesNotPauseTheMainThread covers a request that looks like ordinary
// traffic when OnRequest runs — Extensions.Inference is still nil, as it would be if this plugin
// runs before inference-parser's own OnRequest in the chain — so isSubagent is false there and
// Arrive opens an arrival on the session's (threadless) key. By OnFinish, inference-parser has
// since run and the request turns out to be a subagent's, which recordFor skips: no Record, and
// before this fix, no Depart either. That leaked arrival pins the main thread's OWN entry
// in-flight (same Key{Session: sid}, no Thread — #423's per-thread keying collapses to one key
// when nothing ever sets Thread), so the keeper's sweep would never ping it again.
func TestASkippedSubagentRequestDoesNotPauseTheMainThread(t *testing.T) {
	p := keepAlivePlugin(t)

	sub := inferencePctx("/v1/messages", []byte(`{"model":"claude-sonnet-5","messages":[]}`))
	sub.StartedAt = time.Unix(1_700_000_000, 0)
	sub.StatusCode = 200
	sub.Headers = http.Header{"Authorization": {"Bearer caller"}, "Anthropic-Version": {"2023-06-01"}}
	invokeReq(p, sub) // Extensions.Inference is nil: isSubagent is false, so Arrive fires here.
	sub.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5",
		InputTokens: 3, CacheReadTokens: 48_000, OutputTokens: 120,
		PresentKinds: 1 | 2 | 4 | 8, AgentRole: pipeline.AgentRoleSubagent}
	p.OnFinish(t.Context(), sub) // recordFor now sees the subagent role and skips.

	// The main thread's own ordinary turns, after the subagent request. Turn 0 is counted but
	// never tracked (the engine's first-request gate); turn 1 establishes the live entry.
	finishTurns(t, p, 2)
	if n := p.keeper.Stats().Live; n != 1 {
		t.Fatalf("live entries after the main thread's turns = %d, want 1", n)
	}

	if n := p.keeper.Sweep(time.Unix(1_700_000_000, 0).Add(281 * time.Second)); n != 1 {
		t.Fatalf("sweep sent %d pings, want 1 — the skipped subagent request's undeparted "+
			"arrival pinned the main thread's entry in-flight", n)
	}
}

// TestARequestWithNoInferenceParseDoesNotPauseTheMainThread is
// TestASkippedSubagentRequestDoesNotPauseTheMainThread's sibling for recordFor's other skip:
// Extensions.Inference stays nil all the way to OnFinish (no parser ever populated it, e.g. a
// gated path that isn't valid inference traffic). Arrive still opens on it in OnRequest, and
// without a Depart on this path too the leaked arrival would pin the main thread's entry the
// same way.
func TestARequestWithNoInferenceParseDoesNotPauseTheMainThread(t *testing.T) {
	p := keepAlivePlugin(t)

	noParse := inferencePctx("/v1/messages", []byte(`{"model":"claude-sonnet-5","messages":[]}`))
	noParse.StartedAt = time.Unix(1_700_000_000, 0)
	noParse.StatusCode = 200
	noParse.Headers = http.Header{"Authorization": {"Bearer caller"}, "Anthropic-Version": {"2023-06-01"}}
	invokeReq(p, noParse)            // Arrive fires: no Extensions.Inference, so isSubagent is false.
	p.OnFinish(t.Context(), noParse) // recordFor skips: still no Extensions.Inference.

	finishTurns(t, p, 2)
	if n := p.keeper.Stats().Live; n != 1 {
		t.Fatalf("live entries after the main thread's turns = %d, want 1", n)
	}

	if n := p.keeper.Sweep(time.Unix(1_700_000_000, 0).Add(281 * time.Second)); n != 1 {
		t.Fatalf("sweep sent %d pings, want 1 — the no-inference-parse request's undeparted "+
			"arrival pinned the main thread's entry in-flight", n)
	}
}

func TestRequestFinishingAfterShutdownHoldsNothing(t *testing.T) {
	p := configured(t, keepAliveTestConfig)
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	finishTurns(t, p, 2)
	if n := heldCount(p); n != 1 {
		t.Fatalf("held credentials before Shutdown = %d, want 1", n)
	}
	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Requests still draining on the old pipeline after a hot-reload. Two of them, because
	// Keeper.Shutdown resets the turn counter and a lone turn 0 is never tracked anyway.
	finishTurns(t, p, 2)
	if n := heldCount(p); n != 0 {
		t.Fatalf("held credentials after a post-Shutdown finish = %d, want 0", n)
	}
	if n := p.keeper.Stats().Live; n != 0 {
		t.Fatalf("live entries after a post-Shutdown finish = %d, want 0", n)
	}
}

// credID is an opaque per-process id for the caller's credential (Record.Cred): distinct keys get
// distinct, non-empty ids; the same key the same id; no auth header "". It never carries the key.
func TestCredIDIsPerCredential(t *testing.T) {
	a1 := credID(http.Header{"Authorization": {"Bearer sk-caller-a"}})
	a2 := credID(http.Header{"Authorization": {"Bearer sk-caller-a"}, "Anthropic-Version": {"2023-06-01"}})
	b := credID(http.Header{"Authorization": {"Bearer sk-caller-b"}})
	x := credID(http.Header{"X-Api-Key": {"sk-caller-a"}})
	if a1 == "" || b == "" || x == "" {
		t.Fatalf("an auth header gave an empty id: a=%q b=%q x=%q", a1, b, x)
	}
	if a1 != a2 {
		t.Errorf("the same key gave two ids (%q, %q): a non-auth header must not count", a1, a2)
	}
	if a1 == b || a1 == x {
		t.Errorf("different credentials share an id: a=%q b=%q x-api-key=%q", a1, b, x)
	}
	if strings.Contains(a1, "sk-caller") || len(a1) != 32 {
		t.Errorf("id %q is not a 16-byte hex digest", a1)
	}
	if got := credID(http.Header{"Anthropic-Version": {"2023-06-01"}}); got != "" {
		t.Errorf("no auth header gave %q, want \"\"", got)
	}
	if got := credID(nil); got != "" {
		t.Errorf("nil headers gave %q, want \"\"", got)
	}
	r, _ := recordFor(finishedPctx(200, pipeline.AgentRoleMain), "s1", cachePolicy(cgconfig.CacheConfig{KeepAlive: true}),
		func() dispatch.Ref { return "" }, logEmitter{})
	if r.Cred != credID(http.Header{"Authorization": {"Bearer caller"}}) {
		t.Errorf("recordFor set Cred %q, want the caller's credential id", r.Cred)
	}
}

// One caller's revoked key must not stop keep-alive for another caller of the same host, path and
// model. Cortex pings with the caller's own credential, so a 401 is that credential's fault: with
// Cred "" the keeper fed it to the route breaker, whose key every caller shares, and three of
// them switched the route off for everyone for an hour.
func TestOneCallersRefusedKeyDoesNotStopAnotherCallersPings(t *testing.T) {
	var mu sync.Mutex
	pingsB := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sk-revoked-a" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		pingsB++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":1,"cache_read_input_tokens":48000,"output_tokens":1}}`))
	}))
	defer srv.Close()
	d := newCortexDispatcher(newPingClient(true))
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	k := keepalive.New(keepalive.Options{Dispatcher: d, Now: func() time.Time { return now },
		Go: func(f func()) { f() }})
	t.Cleanup(k.Shutdown)
	pol := keepalive.Policy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2,
		MaxUSDPerPing: 0.25, MinPrefixTokens: 20000}
	host := stripScheme(srv.URL)
	// hold records two turns of one session (a session's first request is never held), through
	// recordFor, so Cred is computed exactly as OnFinish computes it.
	hold := func(sid, auth string) {
		for i := 0; i < 2; i++ {
			pctx := finishedPctx(200, pipeline.AgentRoleMain)
			pctx.Scheme, pctx.Host = "http", host
			pctx.StartedAt = now
			pctx.Headers = http.Header{"Authorization": {auth}}
			hdr := pctx.Headers
			r, ok := recordFor(pctx, sid, pol, func() dispatch.Ref { return d.hold("http", host, hdr) }, logEmitter{})
			if !ok {
				t.Fatal("setup: recordFor refused a main-thread request")
			}
			k.Record(r)
		}
	}
	for i := 0; i < 3; i++ { // three refusals on caller A's key, each its own session
		hold("a"+strconv.Itoa(i), "Bearer sk-revoked-a")
		now = now.Add(281 * time.Second)
		k.Sweep(now)
	}
	if s := k.Stats(); s.RouteTrips != 0 {
		t.Fatalf("caller A's refused key tripped the shared route (%d trips)", s.RouteTrips)
	}
	hold("b", "Bearer sk-caller-b")
	if _, ok := k.Entry(keepalive.Key{Session: "b"}); !ok {
		t.Fatal("caller B's session was refused after caller A's key was revoked")
	}
	now = now.Add(281 * time.Second)
	k.Sweep(now)
	mu.Lock()
	defer mu.Unlock()
	if pingsB != 1 {
		t.Errorf("caller B got %d pings, want 1", pingsB)
	}
}

// A panic in OnFinish before Record is recovered by the pipeline's dispatchFinish; the request's
// arrival must still be departed, or the thread reads as in flight until a restart and is never
// pinged again. The panic comes from finishDefer, which runs before Record: a resent deferral with
// no Info panics in Flow.Retry. (The engine's own finish steps recover their panics themselves
// since context-guru #1513, and the sent-body stash is bodystash, which never panics on a write.)
func TestAPanicInOnFinishStillDeparts(t *testing.T) {
	p := keepAlivePlugin(t)
	finishTurns(t, p, 1) // turn 0: counted, never held
	a := finishedPctx(200, pipeline.AgentRoleMain)
	invokeReq(p, a)      // request A arrives
	finishTurns(t, p, 1) // request B, overlapping, finishes and holds
	if n := p.keeper.Stats().Live; n != 1 {
		t.Fatalf("setup: %d live entries, want 1", n)
	}
	if p.defer_ == nil {
		p.defer_ = &deferHost{} // non-nil, so finishDefer runs; reset before Shutdown releases it
		t.Cleanup(func() { p.defer_ = nil })
	}
	pipeline.SetState(a, deferStateKey, &deferState{resent: true}) // no di: Flow.Retry panics
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("setup: OnFinish did not panic")
			}
		}()
		p.OnFinish(t.Context(), a)
	}()
	if n := p.keeper.Sweep(time.Unix(1_700_000_000, 0).Add(281 * time.Second)); n != 1 {
		t.Fatalf("sweep sent %d pings, want 1 — A's arrival leaked when OnFinish panicked", n)
	}
}

// OnFinish departs exactly once on the path that reaches Record (Record departs for itself): a
// second Depart would release an OVERLAPPING request's count and let its thread be pinged while
// that request is still open.
func TestARecordedFinishDoesNotReleaseAnOverlappingRequest(t *testing.T) {
	p := keepAlivePlugin(t)
	finishTurns(t, p, 1) // turn 0: counted, never held
	a := finishedPctx(200, pipeline.AgentRoleMain)
	b := finishedPctx(200, pipeline.AgentRoleMain)
	invokeReq(p, a)
	invokeReq(p, b)
	p.OnFinish(t.Context(), a) // A finishes and holds; B is still open
	if n := p.keeper.Stats().Live; n != 1 {
		t.Fatalf("setup: %d live entries, want 1", n)
	}
	if n := p.keeper.Sweep(time.Unix(1_700_000_000, 0).Add(281 * time.Second)); n != 0 {
		t.Fatalf("sweep sent %d pings while B was still open, want 0 — A departed twice", n)
	}
}

// oneHourPctx is a finished main-thread request that asks the 1-hour tier on its only breakpoint
// and was billed at it for everything it wrote.
func oneHourPctx() *pipeline.Context {
	p := finishedPctx(200, pipeline.AgentRoleMain)
	p.Body = []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"s",` +
		`"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[]}`)
	p.Extensions.Inference.CacheWriteTokens = 90_000
	p.Extensions.Inference.CacheWrite1hTokens = 90_000
	return p
}

// The keeper decides a thread's tier from CacheWrite1h; with the field dropped, every thread
// billed at the 1-hour tier ran on the 5-minute schedule.
func TestRecordForCarriesTheOneHourCacheWrite(t *testing.T) {
	pctx := oneHourPctx()
	r, ok := recordFor(pctx, "s1", cachePolicy(cgconfig.CacheConfig{KeepAlive: true}), nil, logEmitter{})
	if !ok {
		t.Fatal("a 1h-billed request was not recorded")
	}
	if r.Usage.CacheWrite != 90_000 || r.Usage.CacheWrite1h != 90_000 {
		t.Fatalf("usage = %+v, want CacheWrite and CacheWrite1h 90000", r.Usage)
	}
	if !keepalive.ResolveTier(r.Body, r.Usage, r.UsageOK, false) {
		t.Fatal("ResolveTier did not put a 1h-asked, 1h-billed thread on the 1-hour tier")
	}
}

// noopAccountant is a pipeline.RequestAccountant that does nothing; just enough to make the
// pipeline keep pctx.ClientBody() (pipeline.WithAccountant's own contract), the same double
// core/plugins/inferenceparser's TestAccountant_EmitsProjectHash uses.
type noopAccountant struct{}

func (noopAccountant) RequestStart(*pipeline.Context)  {}
func (noopAccountant) RequestEnd(*pipeline.Context)    {}
func (noopAccountant) RequestFinish(*pipeline.Context) {}

// pctxWithClientBody runs body through a pipeline built with pipeline.WithAccountant, so
// pctx.ClientBody() holds it: the same setup recordFor's own Project lookup (apply.ProjectFor on
// pctx.ClientBody(), never pctx.Body) needs to see anything.
func pctxWithClientBody(t *testing.T, body []byte) *pipeline.Context {
	t.Helper()
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound, Method: "POST", Scheme: "http",
		Host: "ollama", Path: "/v1/messages", Headers: http.Header{},
		Body: body, Session: &pipeline.SessionView{ID: "s1"}, SessionID: "s1",
		StartedAt: time.Unix(1_700_000_000, 0), StatusCode: 200,
	}
	pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("Run: action = %v, want Continue", act.Type)
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5",
		InputTokens: 3, CacheReadTokens: 48_000, OutputTokens: 120, PresentKinds: 1 | 2 | 4 | 8}
	return pctx
}

// A request whose own thread.parent and project are known reaches the keep-alive entry with the
// SAME raw values, and from there the ping report that entry later produces carries them
// verbatim into the ping event's ParentThreadID and Host.Identity.ProjectHash, so the module
// hashes them to the same id_hash as the request's own (context-guru#1915).
//
// Record/TouchInput is as far as this plugin's own code runs the request's own facts: the
// keepalive library (context-guru's own keepalive.Keeper, tested there) is what carries
// Record.ParentThread/.Project onto the entry and then onto every report kind the keeper ever
// builds for it. pingEvent's own mapping from report to ping event is exercised directly here
// too, closing the loop with no need to drive that library's internal keeper machinery.
func TestRequestsParentThreadAndProjectReachThePingEvent(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-5","messages":[{"role":"user",` +
		`"content":"Primary working directory: /Users/dev/myproj\n\nhi"}]}`)
	pctx := pctxWithClientBody(t, body)
	pctx.SetAccountingThread("p:abc", "root-thread")

	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	r, ok := recordFor(pctx, "s1", pol, func() dispatch.Ref { return "" }, logEmitter{})
	if !ok {
		t.Fatal("the request was not recorded")
	}
	if r.ParentThread != "root-thread" {
		t.Errorf("Record.ParentThread = %q, want root-thread", r.ParentThread)
	}
	if r.Project != "/Users/dev/myproj" {
		t.Errorf("Record.Project = %q, want /Users/dev/myproj", r.Project)
	}

	in := touchInputFrom(testKeeper(t), r)
	if in.ParentThread != r.ParentThread || in.Project != r.Project {
		t.Fatalf("TouchInput = %+v, want the Record's own ParentThread/Project carried through", in)
	}

	// The keeper's entry carries ParentThread/Project on r verbatim onto its later report
	// (keepalive's own kaEntry, exercised in context-guru's own tests); this simulates that one
	// step so the ping-event mapping below is checked against the SAME raw values the request
	// gave Touch above.
	report := cgcomponents.KeepAliveReport{ParentThread: in.ParentThread, Project: in.Project}
	whole := accrec.PingFromReportAs(report, "api.anthropic.com", "root-thread")
	ev := pingEvent(report, whole, "")
	if ev.ParentThreadID != "root-thread" {
		t.Errorf("ping event ParentThreadID = %q, want root-thread", ev.ParentThreadID)
	}
	if ev.Host.Identity.ProjectHash != "/Users/dev/myproj" {
		t.Errorf("ping event Host.Identity.ProjectHash = %q, want /Users/dev/myproj", ev.Host.Identity.ProjectHash)
	}
}

// The credential-retention bound in docs/context-guru-plugin.md: a thread billed at the 1-hour
// tier holds for (MaxPings1h+1) × Idle1h, 118 minutes at the shipped defaults, never more than
// keepalive.MaxHold1h; a 5-minute thread holds for (max_pings+1) × idle_seconds, 12 minutes.
func TestKeepAliveHoldFollowsTheBilledTier(t *testing.T) {
	p := keepAlivePlugin(t)
	// StartedAt now, not finishedPctx's fixed past: the started sweep releases an entry whose hold
	// deadline has passed.
	turn := func(pctx *pipeline.Context) keepalive.EntryView {
		t.Helper()
		pctx.StartedAt = time.Now()
		invokeReq(p, pctx)
		p.OnFinish(t.Context(), pctx)
		e, _ := p.keeper.Entry(keepalive.Key{Session: sessionID(pctx)})
		return e
	}
	// Turn 0 is counted but never tracked (the engine's first-request gate).
	turn(finishedPctx(200, pipeline.AgentRoleMain))
	e := turn(finishedPctx(200, pipeline.AgentRoleMain))
	if e.TTL1h || e.Policy.Idle == 0 {
		t.Fatalf("5-minute thread: entry %+v", e)
	}
	if hold := time.Duration(e.Policy.MaxPings+1) * e.Policy.Idle; hold != 12*time.Minute {
		t.Fatalf("5-minute thread holds for %v, the docs say 12 minutes", hold)
	}

	e = turn(oneHourPctx())
	if !e.TTL1h {
		t.Fatalf("1-hour thread: entry %+v, want TTL1h", e)
	}
	hold := time.Duration(e.Policy.MaxPings+1) * e.Policy.Idle
	if hold != 118*time.Minute || hold > keepalive.MaxHold1h || keepalive.MaxHold1h != 236*time.Minute {
		t.Fatalf("1-hour thread holds for %v (MaxHold1h %v), the docs say 118 and at most 236 minutes",
			hold, keepalive.MaxHold1h)
	}
}

// 12 minutes is the hold with no wait plan (above), or with the wait plan on but no cause to
// classify (every fixture there sets keepalive_wait_plan: false precisely so it cannot catch
// this). With the wait plan on -- the real default -- a thread waiting on its own tool call
// gets up to cache.keepalive_tool_wait_max_pings (8 by default) pings instead of
// cache.keepalive_max_pings (2), so its hold is up to 36 minutes, not 12 (review finding: the
// docs said a flat 12 minutes, and this was the one case no existing test could disprove that).
func TestKeepAliveHoldIsLongerForAToolWaitUnderTheWaitPlan(t *testing.T) {
	p := configured(t, `{"engine": {"cache": {"keepalive": true, "keepalive_min_prefix_tokens": 1}}}`)
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(t.Context()) })

	turn := func(pctx *pipeline.Context) keepalive.EntryView {
		t.Helper()
		pctx.StartedAt = time.Now()
		invokeReq(p, pctx)
		p.OnFinish(t.Context(), pctx)
		e, _ := p.keeper.Entry(keepalive.Key{Session: sessionID(pctx)})
		return e
	}
	toolWaitPctx := func() *pipeline.Context {
		pctx := finishedPctx(200, pipeline.AgentRoleMain)
		pctx.Extensions.Inference.FinishReason = "tool_use"
		pctx.Extensions.Inference.ToolCalls = []pipeline.InferenceToolCall{{Name: "Bash"}}
		return pctx
	}
	// Turn 0 is counted but never tracked (the engine's first-request gate).
	turn(toolWaitPctx())
	e := turn(toolWaitPctx())
	if e.TTL1h || e.Policy.Idle == 0 {
		t.Fatalf("5-minute thread: entry %+v", e)
	}
	if e.Policy.MaxPings != keepalive.DefaultToolWaitMaxPings {
		t.Fatalf("MaxPings = %d, want the wait plan's tool-wait default %d", e.Policy.MaxPings, keepalive.DefaultToolWaitMaxPings)
	}
	if hold := time.Duration(e.Policy.MaxPings+1) * e.Policy.Idle; hold != 36*time.Minute {
		t.Fatalf("tool-wait thread holds for %v, want 36 minutes", hold)
	}
}

// destRouter redirects and, when translate is set, translates every request, as inference-router does.
type destRouter struct{ translate, upstreamHeader bool }

func (destRouter) Name() string { return "router" }
func (destRouter) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesDestination: true, Description: "test"}
}
func (r destRouter) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	u, _ := url.Parse("https://openai.example")
	_ = pctx.Redirect(u)
	if r.translate {
		_ = pctx.Translate("anthropic", "openai", "/v1/chat/completions")
	}
	if r.upstreamHeader {
		_ = pctx.SetUpstreamHeaders(http.Header{"X-Target": {"1"}})
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (destRouter) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// A translated request, or one with router-set upstream headers, is not what pctx holds on the
// wire, so a ping cannot replay it: nothing is held for it.
func TestKeepAliveHoldsNothingForARequestTheRouterRewrote(t *testing.T) {
	for _, r := range []destRouter{{translate: true}, {upstreamHeader: true}} {
		p := keepAlivePlugin(t)
		pipe, err := pipeline.New([]pipeline.Plugin{r})
		if err != nil {
			t.Fatal(err)
		}
		pctx := finishedPctx(200, pipeline.AgentRoleMain)
		pctx.MarkRedirectable()
		pipe.Run(t.Context(), pctx)
		if _, _, _, tr := pctx.TranslateTarget(); tr != r.translate {
			t.Fatalf("%+v: the test router did not translate as asked", r)
		}
		invokeReq(p, pctx)
		p.OnFinish(t.Context(), pctx)
		if _, ok := p.keeper.Entry(keepalive.Key{Session: sessionID(pctx)}); ok || heldCount(p) != 0 {
			t.Fatalf("%+v: the keeper holds an entry (held creds %d) for a rewritten request", r, heldCount(p))
		}
	}
	// A plain redirect is replayable: pctx.Host and pctx.Path are where the bytes went.
	pipe, err := pipeline.New([]pipeline.Plugin{destRouter{}})
	if err != nil {
		t.Fatal(err)
	}
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.MarkRedirectable()
	pipe.Run(t.Context(), pctx)
	r, ok := recordFor(pctx, "s1", cachePolicy(cgconfig.CacheConfig{KeepAlive: true}), nil, logEmitter{})
	if !pctx.Redirected() || !ok || r.Endpoint != "openai.example" {
		t.Fatalf("a redirected, untranslated request: redirected=%v recorded=%v endpoint=%q",
			pctx.Redirected(), ok, r.Endpoint)
	}
}

// cachePolicy must give exactly what keepalive.FromConfig gives, for any input: it used to carry
// its own copy of that mapping, and the copy drifted (cortex#2254). A parked policy came back
// with every resolved default filled in, instead of only the wait plan and the memory guards;
// and HeadTTLMinBytes was never zeroed when head_ttl_1h is off.
func TestCachePolicy_MatchesFromConfig(t *testing.T) {
	cases := []struct {
		name string
		cc   cgconfig.CacheConfig
	}{
		{"parked, defaults otherwise untouched", cgconfig.CacheConfig{}},
		{"keep-alive on", cgconfig.CacheConfig{KeepAlive: true}},
		{"head_ttl_1h on, keep-alive off", cgconfig.CacheConfig{HeadTTL1h: true}},
		{"keepalive_one_hour_always on, keep-alive off", cgconfig.CacheConfig{KeepAliveOneHourAlways: true}},
		{"keep-alive on, tuned", cgconfig.CacheConfig{KeepAlive: true, KeepAliveIdleSeconds: 60,
			KeepAliveMaxPings: 3, HeadTTL1h: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := cachePolicy(c.cc)
			want := keepalive.FromConfig(c.cc)
			if got != want {
				t.Errorf("cachePolicy(%+v) = %+v, want %+v (keepalive.FromConfig)", c.cc, got, want)
			}
		})
	}
}

// A policy with keep-alive, head_ttl_1h and keepalive_one_hour_always all off is parked: it must
// keep only the wait plan and the memory guards, not every resolved idle/ping/prefix default.
func TestCachePolicy_ParkedPolicyKeepsOnlyTheWaitPlan(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{})
	if pol.On() {
		t.Fatalf("a parked CacheConfig must not resolve to an on policy: %+v", pol)
	}
	if pol.Idle != 0 || pol.MaxPings != 0 || pol.MinPrefixTokens != 0 || pol.MaxUSDPerPing != 0 {
		t.Errorf("a parked policy filled in resolved defaults it must not carry: %+v", pol)
	}
}

// HeadTTLMinBytes must be zero when head_ttl_1h is off, so a host that never asked for the
// 1-hour head TTL asks for nothing on every request.
func TestCachePolicy_HeadTTLMinBytesZeroWhenHeadTTL1hOff(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true, HeadTTL1h: false})
	if pol.HeadTTLMinBytes != 0 {
		t.Errorf("HeadTTLMinBytes = %d, want 0 when head_ttl_1h is off", pol.HeadTTLMinBytes)
	}
}
