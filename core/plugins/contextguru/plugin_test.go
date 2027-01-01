package contextguru

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/rossoctl/context-guru/cheapmodel"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/lifecycle"
	cgstore "github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/llmclient"
	"github.com/rossoctl/cortex/core/parse/inference"
	"github.com/rossoctl/cortex/core/pipeline"
)

func configured(t *testing.T, cfgJSON string) *ContextGuru {
	t.Helper()
	p := New()
	if err := p.Configure(json.RawMessage(cfgJSON)); err != nil {
		t.Fatalf("configure: %v", err)
	}
	return p
}

func invokeReq(p pipeline.Plugin, pctx *pipeline.Context) pipeline.Action {
	pctx.SetCurrentPlugin(p.Name(), pipeline.InvocationPhaseRequest)
	defer pctx.ClearCurrentPlugin()
	return p.OnRequest(context.Background(), pctx)
}

// chatBody builds a minimal OpenAI chat-completions request with one large tool
// output — the shape context-guru's deterministic offloaders act on.
func chatBody(toolContent string) []byte {
	b, _ := json.Marshal(map[string]any{
		"model": "gpt-4o-mini",
		"messages": []map[string]any{
			{"role": "user", "content": "do the thing"},
			{"role": "tool", "tool_call_id": "c1", "content": toolContent},
		},
	})
	return b
}

func bigToolOutput() string {
	var b strings.Builder
	for i := 0; i < 120; i++ {
		b.WriteString("line ")
		b.WriteString(strings.Repeat("x", 20))
		b.WriteString("\n")
	}
	return b.String()
}

// collapseEngine is a deterministic (no-model) engine that collapses a large
// tool output — enough to prove the plugin mutates the outbound body.
const collapseEngine = `{"engine":{"pipeline":["collapse"],"components":{"collapse":{"max_tokens":10,"head_lines":2,"tail_lines":2}}}}`

func inferencePctx(path string, body []byte) *pipeline.Context {
	return &pipeline.Context{
		Direction: pipeline.Outbound, Method: "POST", Scheme: "http",
		Host: "ollama", Path: path, Headers: http.Header{},
		Body:      body,
		Session:   &pipeline.SessionView{ID: "s1"},
		SessionID: "s1",
	}
}

func TestConfigure_DefaultsBuildXHigh(t *testing.T) {
	p := configured(t, `{}`)
	if p.pipe == nil || p.store == nil {
		t.Fatal("empty config should default to the xhigh preset and build a pipeline + store")
	}
	want := configured(t, `{"engine":{"preset":"xhigh"}}`).pipe.Names()
	if got := p.pipe.Names(); !slices.Equal(got, want) {
		t.Errorf("default pipeline = %v, want the xhigh preset's %v", got, want)
	}
	if balanced := configured(t, `{"engine":{"preset":"balanced"}}`).pipe.Names(); slices.Equal(p.pipe.Names(), balanced) {
		t.Errorf("default pipeline is balanced's %v, want xhigh", balanced)
	}
}

func TestConfigure_RejectsBadEngine(t *testing.T) {
	if err := New().Configure(json.RawMessage(`{"engine":{"preset":"does-not-exist"}}`)); err == nil {
		t.Fatal("expected error for unknown preset")
	}
}

// model and paths are retired top-level keys, same as keep_alive: json.Unmarshal into
// contextGuruConfig silently drops an unknown field, which would otherwise let `model: {...}`
// or `paths: [...]` look respected when neither does anything any more -- cheap_model's rename
// from model, and the hardcoded paths list, were both silent (review finding).
func TestConfigure_WarnsOnRetiredModelAndPathsKeys(t *testing.T) {
	for _, tc := range []struct {
		name, cfg, want string
	}{
		{"model", `{"model":{"base_url":"http://x","model":"m"}}`, "model is retired"},
		{"paths", `{"paths":["/v1/messages"]}`, "paths is retired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(old)

			if err := New().Configure(json.RawMessage(tc.cfg)); err != nil {
				t.Fatalf("configure: %v", err)
			}
			if got := buf.String(); !strings.Contains(got, tc.want) {
				t.Fatalf("log = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// Cortex cannot answer the engine's expand tool (no streamed-frame replacement, spec §4), so a
// compacted body must never carry a reversible marker or the injected expand tool — whatever the
// preset defaults to.
func TestConfigure_NoReversibleMarkersEvenUnderAFullPreset(t *testing.T) {
	p := configured(t, `{"engine": {"preset": "general"}}`)
	pctx := inferencePctx("/v1/chat/completions", chatBody(bigToolOutput()))
	invokeReq(p, pctx)
	if bytes.Contains(pctx.Body, []byte("<<cg:")) {
		t.Fatal("compacted body carries a reversible <<cg:…>> marker")
	}
	if bytes.Contains(pctx.Body, []byte("context_guru_expand")) {
		t.Fatal("compacted body carries the expand tool")
	}
}

func TestDialectFor(t *testing.T) {
	cases := []struct {
		path     string
		provider bschemas.ModelProvider
		api      string
	}{
		{"/v1/messages", bschemas.Anthropic, ""},
		{"/anthropic/v1/messages", bschemas.Anthropic, ""},
		{"/v1/responses", bschemas.OpenAI, "responses"},
		{"/openai/v1/responses", bschemas.OpenAI, "responses"},
		{"/backend-api/codex/responses", bschemas.OpenAI, "responses"}, // Codex logged in with ChatGPT
		{"/v1/chat/completions", bschemas.OpenAI, ""},
	}
	for _, c := range cases {
		p, api := dialectFor(c.path)
		if p != c.provider || api != c.api {
			t.Errorf("dialectFor(%q) = (%s, %q), want (%s, %q)", c.path, p, api, c.provider, c.api)
		}
	}
}

// This plugin reads a path as the Responses API exactly when the inference parser does. Its own
// list once matched only /v1/responses, so it skipped every request of a Codex logged in with
// ChatGPT while the parser read and recorded each one (#1365). Every inference path the parser
// has a protocol for is checked, so a new one cannot drift either.
func TestDialectForAgreesWithTheParserOnResponses(t *testing.T) {
	for _, path := range []string{
		"/v1/responses", "/openai/v1/responses", "/backend-api/codex/responses",
		"/v1/chat/completions", "/v1/completions", "/v1/messages", "/anthropic/v1/messages",
		"/zen/v1/messages", "/inference/chat/completions", "/some/other/path",
	} {
		parser := inference.ProtocolFor(path) == inference.ProtocolResponses
		if _, api := dialectFor(path); (api == "responses") != parser {
			t.Errorf("%s: dialectFor says Responses = %v, the parser says %v", path, api == "responses", parser)
		}
		if parser && !configured(t, `{}`).gated(path) {
			t.Errorf("%s: the parser reads it as the Responses API, and the plugin does not gate it", path)
		}
	}
}

func TestConfigure_DefaultPathsIncludeResponses(t *testing.T) {
	p := configured(t, `{}`)
	for _, want := range []string{"/v1/chat/completions", "/v1/completions", "/v1/messages", "/v1/responses",
		"/backend-api/codex/responses"} {
		if !p.gated(want) {
			t.Errorf("default paths do not gate %s", want)
		}
	}
}

// A Responses body is compacted on the public API's path and on Codex's chatgpt.com gateway.
func TestOnRequest_CompactsAResponsesBody(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		t.Run(path, func(t *testing.T) {
			p := configured(t, collapseEngine)
			// A plugin just configured is inside its cache clock's restart grace: a thread it has not seen
			// reads as all cached, so its first request is not edited (modes.Tracker, rossoctl/cortex#2277).
			// This test is about the Responses dialect, so it runs as a process that started two hours ago, past any cache lifetime.
			p.cache.SetStartedAt(time.Now().Add(-2 * time.Hour).UnixMilli())
			body := []byte(`{"model":"gpt-5.6","input":[` +
				`{"type":"message","role":"user","content":"run it"},` +
				`{"type":"function_call","call_id":"c1","name":"sh","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"c1","output":` + strconv.Quote(bigToolOutput()) + `}]}`)
			// Not inferencePctx's shared "s1": the restart-grace record (rossoctl/cortex#2277 item 1) now
			// persists on disk for the life of the whole test binary, keyed by session, and many unrelated
			// tests ping "s1". A session unique to this test and path keeps it from reading another's record.
			sid := "s-responses-compaction-2277" + path
			pctx := inferencePctx(path, body)
			pctx.Session, pctx.SessionID = &pipeline.SessionView{ID: sid}, sid
			// As inference-parser records a body it read as a Responses request (actsOn).
			pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-5.6"}
			invokeReq(p, pctx)
			if len(pctx.Body) >= len(body) {
				t.Fatalf("Responses body not compacted: %d >= %d bytes", len(pctx.Body), len(body))
			}
			if !json.Valid(pctx.Body) {
				t.Fatal("compacted Responses body is not valid JSON")
			}
		})
	}
}

// A path ending in /responses is a Responses request only once the inference parser has read its
// body as one. CodeRabbit's case on #2449: a JSON body with a top-level tools array, on some other
// such path, which the parser does not record. It reached the engine, whose toolfilter removed
// Bash before the engine checked for input, and the altered body went upstream.
func TestOnRequest_LeavesANonInferenceResponsesPathAlone(t *testing.T) {
	p := configured(t, `{"engine":{"preset":"xhigh","components":{"toolfilter":{"remove":["Bash"]}}}}`)
	p.cache.SetStartedAt(time.Now().Add(-2 * time.Hour).UnixMilli())
	body := []byte(`{"tools":[{"name":"Bash"},{"name":"Read"}],"answers":["yes"]}`)
	pctx := inferencePctx("/survey/responses", body) // no Extensions.Inference: the parser did not read it
	pctx.Session, pctx.SessionID = &pipeline.SessionView{ID: "s-survey-responses"}, "s-survey-responses"
	invokeReq(p, pctx)
	if pctx.BodyMutated() || !bytes.Equal(pctx.Body, body) {
		t.Fatalf("a body the parser did not read as inference was changed:\n%s", pctx.Body)
	}
}

func TestOnRequest_NonInferencePath_PassThrough(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/some/other/path", body)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if pctx.BodyMutated() {
		t.Fatal("non-inference path must not be compacted")
	}
}

// cache.strategy: 1-hour-head's whole effect is apply.Opts.HeadTTL1h/HeadTTLMinBytes relabelling
// an existing head breakpoint's ttl to "1h" — nothing else reads cachePolicy's resolved fields.
// Without wiring them into the OnRequest call (review finding), the strategy resolved a policy
// nothing used, and the tools mark below would still read ttl "5m".
func TestOnRequest_HeadTTL1hStrategyRelabelsAnExistingHeadBreakpoint(t *testing.T) {
	p := configured(t, `{"engine":{"cache":{"strategy":"1-hour-head","head_ttl_min_bytes":1}}}`)
	body, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5",
		"tools": []map[string]any{
			{"name": "Read", "description": "read a file", "input_schema": map[string]any{"type": "object"},
				"cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}},
		},
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	pctx := inferencePctx("/v1/messages", body)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if !pctx.BodyMutated() {
		t.Fatal("expected the tools breakpoint to be relabelled (SetBody)")
	}
	if got := string(pctx.Body); !strings.Contains(got, `"ttl":"1h"`) {
		t.Fatalf("tools cache_control ttl not relabelled to 1h: %s", got)
	}
}

// A body already at ttl "1h" sets Trace.HeadTTL1h too (apply's own doc: "count it as head all
// the same"), with nothing actually rewritten — reportResult's byte comparison must not read
// that as a change (review suggestion: an earlier version called SetBody on identical bytes).
func TestOnRequest_HeadTTL1hStrategyIsANoOpWhenAlreadyRelabelled(t *testing.T) {
	p := configured(t, `{"engine":{"cache":{"strategy":"1-hour-head","head_ttl_min_bytes":1}}}`)
	body, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5",
		"tools": []map[string]any{
			{"name": "Read", "description": "read a file", "input_schema": map[string]any{"type": "object"},
				"cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}},
		},
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	pctx := inferencePctx("/v1/messages", body)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if pctx.BodyMutated() {
		t.Fatal("expected no SetBody: the body was already at ttl 1h")
	}
}

// cache.strategy: 1-hour-always's whole effect is apply.Opts.OneHourFirst asking
// keepalive.Keeper.OneHourFirst, which is exported as of context-guru v0.7.7 (review finding: an
// earlier pass left this unwired on the belief that the decision was unexported, which stopped
// being true once the dependency bumped). Without it wired, the strategy resolves a policy
// nothing asks, and the tools mark below stays unrelabelled.
func TestOnRequest_OneHourAlwaysStrategyRelabelsEveryExistingMark(t *testing.T) {
	p := configured(t, `{"engine":{"cache":{"strategy":"1-hour-always"}}}`)
	if err := p.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(t.Context()) })
	body, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5",
		"tools": []map[string]any{
			{"name": "Read", "description": "read a file", "input_schema": map[string]any{"type": "object"},
				"cache_control": map[string]any{"type": "ephemeral"}},
		},
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	pctx := inferencePctx("/v1/messages", body)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if !pctx.BodyMutated() {
		t.Fatal("expected the tools breakpoint to be relabelled (SetBody)")
	}
	if got := string(pctx.Body); !strings.Contains(got, `"ttl":"1h"`) {
		t.Fatalf("tools cache_control ttl not relabelled to 1h: %s", got)
	}
}

func TestOnRequest_CompactsLargeToolOutput(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/v1/chat/completions", body)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if !pctx.BodyMutated() {
		t.Fatal("large tool output should have been compacted (SetBody)")
	}
	if len(pctx.Body) >= len(body) {
		t.Fatalf("compacted body should be smaller: before=%d after=%d", len(body), len(pctx.Body))
	}
	if !strings.Contains(string(pctx.Body), "lines omitted") {
		t.Fatalf("expected a collapse note in the rewritten body, got: %s", pctx.Body)
	}
}

// TestOnRequest_SentinelHeader_ShortCircuits covers the one safety-critical
// branch: the plugin's own extract:code LLM call carries the sentinel, and if it
// ever transits this forward proxy OnRequest must bail before touching the body —
// otherwise the compaction call recurses into itself. The sentinel is the
// plugin's own per-process secret: outbound headers are the agent's own
// request, and a caller setting the header to a guessable value must NOT skip.
func TestOnRequest_SentinelHeader_ShortCircuits(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/v1/chat/completions", body)
	pctx.Headers.Set(sentinelHeader, p.sentinel)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if pctx.BodyMutated() {
		t.Fatal("sentinel header must short-circuit before any compaction")
	}

	// A forged constant value — the pre-secret wire value — must be compacted
	// like any other request.
	forged := inferencePctx("/v1/chat/completions", body)
	forged.Headers.Set(sentinelHeader, "1")
	if act := invokeReq(p, forged); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if !forged.BodyMutated() {
		t.Fatal("forged sentinel value \"1\" skipped compaction; only the plugin's own secret may")
	}
}

// TestOnRequest_BypassHeader_PassesThroughByteForByte covers cortex#2240: the
// context-guru proxy and the bifrost adapter both honor x-context-guru-bypass
// (apply.Bypassed), but Cortex used to ignore it and always ran the pipeline.
// A caller that sets the header must get its body back unchanged, and the
// header itself must still be stripped before the request goes upstream.
func TestOnRequest_BypassHeader_PassesThroughByteForByte(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/v1/chat/completions", body)
	pctx.Headers.Set(apply.BypassHeader, "true")
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if pctx.BodyMutated() {
		t.Fatal("bypassed request must not be compacted")
	}
	if !bytes.Equal(pctx.Body, body) {
		t.Fatalf("bypassed body changed: got %s, want %s", pctx.Body, body)
	}
	if pctx.Headers.Get(apply.BypassHeader) != "" {
		t.Fatal("x-context-guru-bypass must be stripped before the request goes upstream")
	}
}

// TestOnRequest_BypassHeader_StashesCGEngineFacts is PR #2549's must-fix review finding: OnRequest
// used to return on apply.Bypassed (the branch TestOnRequest_BypassHeader_PassesThroughByteForByte
// drives) before the engine ever ran, so buildCGEngineFacts -- the only place that used to call
// accounting.SetCGEngineFacts -- was never reached. A probe through the real pipeline with
// x-context-guru-bypass: true got accounting.CGEngineFacts(pctx) == nil: the accountant.request
// record carried no cg.* group at all for a bypassed request, which is a real request the engine
// chose not to touch, not a request with nothing to say. The fix stashes a minimal, real
// CGEngineFacts at the bypass return itself (plugin.go, just above pctx.Skip("bypass")): Applied is
// false because the client's own body went upstream unchanged, and FallbackReason is "bypassed" --
// the only two fields with any real signal when the engine never ran (events_facts.go's own comment
// explains why below_threshold/panic/the other declined-flavor are never guessed).
func TestOnRequest_BypassHeader_StashesCGEngineFacts(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/v1/chat/completions", body)
	pctx.Headers.Set(apply.BypassHeader, "true")
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		t.Fatal("accounting.CGEngineFacts not stashed on a bypassed request, want a minimal real CGEngineFacts")
	}
	if cg.Applied {
		t.Error("cg.Applied = true on a bypassed request, want false (the forwarded body is the client's own, untouched)")
	}
	if cg.FallbackReason != "bypassed" {
		t.Errorf("cg.FallbackReason = %q, want %q", cg.FallbackReason, "bypassed")
	}
}

// TestOnRequest_NoSession_Skips verifies that a request with neither session nor
// identity is passed through untouched, so sessionless callers can't share one
// empty engine-store key.
func TestOnRequest_NoSession_Skips(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/v1/chat/completions", body)
	pctx.Session, pctx.SessionID = nil, "" // and Identity is nil → sessionID == ""
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if pctx.BodyMutated() {
		t.Fatal("no session identity must skip compaction (store-key isolation)")
	}
}

// TestOnRequest_StashesCGEngineDurationMS covers time.cg_engine_ms's own source (accountant/events
// §6.4): OnRequest stashes a duration via accounting.SetCGEngineDurationMS only when it actually
// reaches the apply.BodyOpts call, never on an early return (bypass, no session identity) that
// skips the engine entirely -- the cross-boundary stash inferenceparser's timingFacts reads back,
// since that package cannot import context-guru to measure this itself.
func TestOnRequest_StashesCGEngineDurationMS(t *testing.T) {
	t.Run("engine ran", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)
		invokeReq(p, pctx)
		ms, ok := accounting.CGEngineDurationMS(pctx)
		if !ok {
			t.Fatal("CGEngineDurationMS not stashed, want it set after the engine ran")
		}
		if ms < 0 {
			t.Errorf("CGEngineDurationMS = %d, want >= 0", ms)
		}
	})

	t.Run("bypassed: engine never ran", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)
		pctx.Headers.Set(apply.BypassHeader, "true")
		invokeReq(p, pctx)
		if _, ok := accounting.CGEngineDurationMS(pctx); ok {
			t.Error("CGEngineDurationMS stashed on a bypassed request, want absent")
		}
	})

	t.Run("no session identity: engine never ran", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)
		pctx.Session, pctx.SessionID = nil, ""
		invokeReq(p, pctx)
		if _, ok := accounting.CGEngineDurationMS(pctx); ok {
			t.Error("CGEngineDurationMS stashed on a request with no session identity, want absent")
		}
	})
}

// TestOnRequest_StashesHostPhase pins context-guru#1912: OnRequest stashes cache.host_phase
// (accounting.SetHostPhase, read back by core/plugins/inferenceparser's emitRequestEvent) from
// apply.HostCachePhase of the SAME finalRes.Trace buildCGEngineFacts reads cg.* from -- never a
// second cold computation. A first real request on a session has no prior touch to compare
// against, so apply.Trace.ColdCacheKnown is false and the verdict is "unknown"; that is still a
// verdict the engine produced, so it is stashed, not left absent -- only a request the engine
// never reached (bypassed, no session identity) leaves it unset.
func TestOnRequest_StashesHostPhase(t *testing.T) {
	t.Run("engine ran: verdict stashed even when unknown", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)
		invokeReq(p, pctx)
		phase, ok := accounting.HostPhase(pctx)
		if !ok {
			t.Fatal("HostPhase not stashed, want it set after the engine ran")
		}
		if phase != "hot" && phase != "cold" && phase != "unknown" {
			t.Errorf("HostPhase = %q, want hot|cold|unknown", phase)
		}
	})

	t.Run("bypassed: engine never ran", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)
		pctx.Headers.Set(apply.BypassHeader, "true")
		invokeReq(p, pctx)
		if _, ok := accounting.HostPhase(pctx); ok {
			t.Error("HostPhase stashed on a bypassed request, want absent")
		}
	})

	t.Run("no session identity: engine never ran", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)
		pctx.Session, pctx.SessionID = nil, ""
		invokeReq(p, pctx)
		if _, ok := accounting.HostPhase(pctx); ok {
			t.Error("HostPhase stashed on a request with no session identity, want absent")
		}
	})

	// Review finding on PR #2663 (context-guru#1912): finalRes is filled in only inside Account
	// (Pre.Account, run after Apply/Observed/ToolDefer), so a panic lifecycle.Prepare recovers
	// before Account ever runs used to leave finalRes at its zero value, which hostPhaseFor mapped
	// to "unknown" -- even though the engine never ran, or had already produced a real verdict that
	// Account would only have re-derived. The two cases below pin the fix: stash the phase the
	// instant Apply itself returns (plugin.go, inside the Apply hook), not at the bottom of
	// OnRequest from finalRes.
	t.Run("panic inside Apply: engine never returned, no phase stored", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)

		orig := applyBodyOpts
		applyBodyOpts = func(ctx context.Context, _ *cgcomponents.Pipeline, _ cgstore.Store, _ apply.Opts) apply.Result {
			panic("simulated panic inside Apply, before it returns")
		}
		t.Cleanup(func() { applyBodyOpts = orig })

		invokeReq(p, pctx)
		if _, ok := accounting.HostPhase(pctx); ok {
			t.Error("HostPhase stashed despite Apply never returning, want absent")
		}
	})

	t.Run("panic after Apply returns: real verdict kept, not overwritten to unknown", func(t *testing.T) {
		p := configured(t, collapseEngine)
		body := chatBody(bigToolOutput())
		pctx := inferencePctx("/v1/chat/completions", body)

		var stashedRightAfterApply string
		origPrepare := lifecyclePrepare
		lifecyclePrepare = func(pre lifecycle.Pre) *lifecycle.Prepared {
			origObserved := pre.Observed
			// Observed runs after Apply, before Account (Pre's own field order, plugin.go). A panic
			// here simulates "Apply completed and Account never ran" -- the case coderabbit's probe
			// found stored "unknown" over a completed "cold" verdict.
			pre.Observed = func(th thread.Result, tr apply.Trace, added time.Duration) {
				origObserved(th, tr, added)
				phase, ok := accounting.HostPhase(pctx)
				if !ok {
					t.Fatal("HostPhase not stashed by the time Observed runs, want it set right after Apply returns")
				}
				stashedRightAfterApply = phase
				panic("simulated panic in Observed, after Apply already returned a real verdict")
			}
			return origPrepare(pre)
		}
		t.Cleanup(func() { lifecyclePrepare = origPrepare })

		invokeReq(p, pctx)
		phase, ok := accounting.HostPhase(pctx)
		if !ok {
			t.Fatal("HostPhase not stashed after OnRequest returned, want the verdict Apply produced kept")
		}
		if phase != stashedRightAfterApply {
			t.Errorf("HostPhase = %q after the later panic, want %q (Apply's own verdict, unchanged)", phase, stashedRightAfterApply)
		}
	})
}

// TestSessionID_ResolvesContextGuruOrder pins issue #2241: Cortex takes the
// session id in context-guru's documented order. Before the fix, a Pi/OpenCode
// request (id only in x-context-guru-session) and a Codex request (id only in
// the session-id header) resolved to "" and skipped compaction, because sessionID
// read pctx.SessionID and the identity subject only. Now both resolve an id.
func TestSessionID_ResolvesContextGuruOrder(t *testing.T) {
	piHeaders := http.Header{}
	piHeaders.Set(apply.SessionHeader, "pi-sess-1") // x-context-guru-session

	codexHeaders := http.Header{}
	codexHeaders.Set("User-Agent", "codex_cli_rs/1.0.0 (x)")
	codexHeaders.Set("session-id", "codex-sess-1")

	cgSession := http.Header{}
	cgSession.Set(apply.SessionHeader, "explicit-header")

	cases := []struct {
		name    string
		headers http.Header
		pctxSID string
		body    []byte
		want    string
	}{
		{"pi_x-context-guru-session_header", piHeaders, "", chatBody("x"), "pi-sess-1"},
		{"codex_session-id_header", codexHeaders, "", chatBody("x"), "codex-sess-1"},
		// pctx.SessionID (Cortex's A2A contextId / configured id_headers) still wins
		// when no request carries an explicit x-context-guru-session header: the one
		// case that worked before must not regress.
		{"cortex_session_id_preserved", http.Header{}, "cortex-sess", chatBody("x"), "cortex-sess"},
		// An explicit x-context-guru-session header beats pctx.SessionID.
		{"explicit_header_beats_cortex_session_id", cgSession, "cortex-sess", chatBody("x"), "explicit-header"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pctx := &pipeline.Context{Headers: tc.headers, SessionID: tc.pctxSID, Body: tc.body}
			if got := sessionID(pctx); got != tc.want {
				t.Fatalf("sessionID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConfigure_RejectsBadCacheMode(t *testing.T) {
	if err := New().Configure(json.RawMessage(`{"cache_mode":"always"}`)); err == nil {
		t.Fatal("expected error for cache_mode \"always\"")
	}
	for _, mode := range []string{"", "auto", "on", "off"} {
		p := New()
		if err := p.Configure(json.RawMessage(`{"cache_mode":"` + mode + `"}`)); err != nil {
			t.Fatalf("cache_mode %q: unexpected error: %v", mode, err)
		}
		// Plumbing only: apply.Opts.CacheMode's own resolution (resolveCacheAware) is
		// context-guru's behavior, not this plugin's, so this pins that the value reaches
		// p.cfg (and so OnRequest's apply.Opts.CacheMode), not what the engine then does with it.
		if p.cfg.CacheMode != mode {
			t.Fatalf("cache_mode %q: p.cfg.CacheMode = %q", mode, p.cfg.CacheMode)
		}
	}
}

func TestConfigure_RejectsPartialModel(t *testing.T) {
	if err := New().Configure(json.RawMessage(`{"cheap_model":{"base_url":"http://x"}}`)); err == nil {
		t.Fatal("expected error when model.model is unset but base_url is set")
	}
	if err := New().Configure(json.RawMessage(`{"cheap_model":{"model":"gpt-4o-mini"}}`)); err == nil {
		t.Fatal("expected error when model.base_url is unset but model is set")
	}
}

func TestConfigure_RejectsNegativeMaxConcurrent(t *testing.T) {
	cfg := `{"cheap_model":{"base_url":"http://x","model":"m","max_concurrent":-1}}`
	if err := New().Configure(json.RawMessage(cfg)); err == nil {
		t.Fatal("expected error for a negative model.max_concurrent")
	}
}

func TestOnRequest_EmptyBody_PassThrough(t *testing.T) {
	p := configured(t, collapseEngine)
	pctx := inferencePctx("/v1/chat/completions", nil)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if pctx.BodyMutated() {
		t.Fatal("nil body must be a pass-through")
	}
}

func TestOnResponse_PassThrough(t *testing.T) {
	p := configured(t, collapseEngine)
	pctx := inferencePctx("/v1/chat/completions", chatBody(bigToolOutput()))
	if act := p.OnResponse(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("v1 OnResponse must be a pass-through, got %v", act.Type)
	}
}

// The log says what happened to the request, from the plugin's own SetBody result:
// under on_error: observe the body goes upstream as the client sent it, so a line
// saying it was rewritten would send an operator looking for a change that was
// never made.
func TestOnRequest_LogsWhetherItsOwnRewriteApplied(t *testing.T) {
	for _, tc := range []struct {
		policy      pipeline.ErrorPolicy
		want, never string
	}{
		{pipeline.ErrorPolicyEnforce, "context-guru rewrote request body", "would rewrite"},
		{pipeline.ErrorPolicyObserve, "context-guru would rewrite request body", "context-guru rewrote"},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			p, err := pipeline.New([]pipeline.Plugin{configured(t, collapseEngine)}, pipeline.WithPolicies(tc.policy))
			if err != nil {
				t.Fatalf("pipeline.New: %v", err)
			}
			p.Run(context.Background(), inferencePctx("/v1/chat/completions", chatBody(bigToolOutput())))

			out := logs.String()
			if !strings.Contains(out, tc.want) || strings.Contains(out, tc.never) {
				t.Errorf("logs want %q and never %q:\n%s", tc.want, tc.never, out)
			}
		})
	}
}

// A request the engine compacts reports its context operations to the accountant, each still
// carrying the "context-guru.<component>" operator the library itself stamps (so the framework's
// ReportOps does not overwrite it with the plugin's own name). The collapse engine on this fixture
// produces exactly one rewrite op; see TestReportResult_ForwardsOpsUnchanged for the general proof
// that reportResult forwards Trace.Ops unchanged (this test only pins the end-to-end shape).
func TestPlugin_ReportsEngineOps(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/v1/chat/completions", body)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if !pctx.BodyMutated() {
		t.Fatal("expected the engine to compact this body")
	}
	ops := pctx.ReportedOps()
	if len(ops) != 1 {
		t.Fatalf("expected exactly one reported op for this fixture, got %d: %+v", len(ops), ops)
	}
	op := ops[0]
	if !strings.HasPrefix(op.Operator, "context-guru.") {
		t.Errorf("op %+v: want Operator prefixed %q", op, "context-guru.")
	}
	if op.Kind == accountant.KindRewrite && !(op.SizeBefore.Bytes > op.SizeAfter.Bytes) {
		t.Errorf("rewrite op %+v: want SizeBefore.Bytes (%d) > SizeAfter.Bytes (%d)",
			op, op.SizeBefore.Bytes, op.SizeAfter.Bytes)
	}
}

// reportResult must forward the engine's ops to the accountant unchanged — same Kind, ChangeID,
// At, Spans, SizeBefore, SizeAfter — not just "something with the right Operator prefix" per op.
// Built against a hand-built apply.Result rather than a second apply.BodyOpts call: the engine's
// store/session state is already mutated by the first call, so a second call would observe
// different state rather than reproduce the same ops.
func TestReportResult_ForwardsOpsUnchanged(t *testing.T) {
	pctx := inferencePctx("/v1/chat/completions", nil)
	pctx.SetCurrentPlugin("context-guru", pipeline.InvocationPhaseRequest)
	defer pctx.ClearCurrentPlugin()

	wantOps := []accountant.Operation{
		{
			Kind:     accountant.KindRewrite,
			Operator: "context-guru.collapse",
			ChangeID: "context-guru:collapse:aaaaaa",
			At:       accountant.Position{Section: accountant.SectionMessages, Index: 1},
			Spans: []accountant.Span{{
				Section: accountant.SectionMessages, From: 1, To: 1,
				SizeBefore: accountant.Size{Bytes: 500}, SizeAfter: accountant.Size{Bytes: 50},
			}},
			SizeBefore: accountant.Size{Bytes: 500},
			SizeAfter:  accountant.Size{Bytes: 50},
		},
		{
			Kind:       accountant.KindSetting,
			Operator:   "context-guru.offload",
			ChangeID:   "context-guru:offload:bbbbbb",
			At:         accountant.Position{Section: accountant.SectionMessages, Index: 2},
			SizeBefore: accountant.Size{Bytes: 300},
			SizeAfter:  accountant.Size{Bytes: 0},
		},
	}
	res := apply.Result{
		Body:    []byte(`{"ok":true}`),
		Changed: true,
		Trace:   apply.Trace{Ops: append([]accountant.Operation(nil), wantOps...)},
	}

	out, changed, ops := reportResult(pctx, res, nil)
	if !changed || string(out) != `{"ok":true}` {
		t.Fatalf("reportResult = (%q, %v), want (%q, true)", out, changed, `{"ok":true}`)
	}
	applied := pctx.SetBody(out)
	stampDryRun(ops, !applied)
	pctx.ReportOps(ops...)

	gotOps := pctx.ReportedOps()
	if len(gotOps) != 2 {
		t.Fatalf("got %d ops, want 2: %+v", len(gotOps), gotOps)
	}
	if !reflect.DeepEqual(gotOps, wantOps) {
		t.Fatalf("ReportedOps() = %+v, want %+v (forwarded unchanged)", gotOps, wantOps)
	}
	for _, op := range gotOps {
		if op.Kind == accountant.KindRewrite && !(op.SizeBefore.Bytes > op.SizeAfter.Bytes) {
			t.Errorf("rewrite op %+v: want SizeBefore.Bytes > SizeAfter.Bytes", op)
		}
	}
}

// With no Opts.ThreadOf wired (unchanged in this task), the engine resolves no thread, so
// res.Trace.Thread.ID is empty and SetAccountingThread's empty-id no-op leaves AccountingThread
// unset. core/accounting.ThreadOf's own default rule then names the primary agent "main".
func TestPlugin_SetsThread(t *testing.T) {
	p := configured(t, collapseEngine)
	body := chatBody(bigToolOutput())
	pctx := inferencePctx("/v1/chat/completions", body)
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", act.Type)
	}
	if _, _, ok := pctx.AccountingThread(); ok {
		t.Fatal("expected no accounting thread override for the primary agent")
	}
	if got := accounting.ThreadOf(pctx); got.ID != "main" {
		t.Fatalf("accounting.ThreadOf = %+v, want ID \"main\"", got)
	}
}

// cgModel.Complete books nothing itself (one booking path, context-guru#1844). It writes each round
// trip to the call's cheapmodel sink: Fresh is prompt_tokens minus the cached part, CacheRead the
// cached part, Output completion_tokens; the status and the error class on every path. The engine
// reads that record into Report.Calls, and the plugin books the call from there (callbooking.go).
// Off-spec usage never gives a negative Fresh.
func TestCgModel_WritesTheCallToTheSink(t *testing.T) {
	cases := []struct {
		name            string
		status          int
		body            string
		down            bool
		wantIn, wantOut int64
		wantRead        int64
		wantStatus      int
		wantFailure     bool
		wantErrClass    string
	}{
		{name: "usage", status: 200,
			body:   `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":40}}}`,
			wantIn: 60, wantOut: 20, wantRead: 40, wantStatus: 200},
		{name: "no usage block", status: 200, body: `{"choices":[{"message":{"content":"ok"}}]}`, wantStatus: 200},
		{name: "cached above prompt", status: 200,
			body:   `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":30}}}`,
			wantIn: 0, wantOut: 5, wantRead: 10, wantStatus: 200},
		{name: "HTTP 400 prompt too long", status: 400,
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
			wantStatus: 400, wantErrClass: "prompt_too_long"},
		{name: "server unreachable", down: true, wantFailure: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			url := srv.URL
			if tc.down {
				srv.Close()
			} else {
				defer srv.Close()
			}
			pctx := inferencePctx("/v1/chat/completions", nil)
			m := cgModel{
				c:     llmclient.New(llmclient.Options{Endpoint: url, Model: "cheap-model"}),
				model: "cheap-model",
				host:  "cheap-llm.svc",
			}
			ctx, sink := cheapmodel.WithCallSink(context.Background())
			_, _ = m.Complete(ctx, "summarize this")
			if ops := pctx.ReportedOps(); len(ops) != 0 {
				t.Fatalf("Complete reported ops %+v, want none: the engine's record books the call", ops)
			}
			_, in, out := sink.Totals()
			_, read := sink.CacheTotals()
			if in != tc.wantIn || out != tc.wantOut || read != tc.wantRead {
				t.Errorf("sink usage = in %d out %d read %d, want %d/%d/%d", in, out, read, tc.wantIn, tc.wantOut, tc.wantRead)
			}
			r := sink.Result()
			if r.Status != tc.wantStatus {
				t.Errorf("sink status = %d, want %d", r.Status, tc.wantStatus)
			}
			if (r.Failure != "") != tc.wantFailure {
				t.Errorf("sink failure = %q, want failure %v", r.Failure, tc.wantFailure)
			}
			if r.Error.Class != tc.wantErrClass {
				t.Errorf("sink error class = %q, want %q", r.Error.Class, tc.wantErrClass)
			}
			if sink.Start().IsZero() {
				t.Error("sink start is zero: BeginCall did not run")
			}
		})
	}
}

// Under on_error: observe the plugin's writes are shadow (never sent), and the framework stamps
// DryRun on every op a plugin reports while it runs under that policy — ReportOps, not the
// plugin, is responsible for this, but the plugin must still call it so the accountant sees the
// engine's would-be ops.
func TestPlugin_ObserveModeOpsAreDryRun(t *testing.T) {
	pl, err := pipeline.New([]pipeline.Plugin{configured(t, collapseEngine)}, pipeline.WithPolicies(pipeline.ErrorPolicyObserve))
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	pctx := inferencePctx("/v1/chat/completions", chatBody(bigToolOutput()))
	pl.Run(context.Background(), pctx)

	ops := pctx.ReportedOps()
	if len(ops) == 0 {
		t.Fatal("expected ops reported under observe mode too")
	}
	for _, op := range ops {
		if !op.DryRun {
			t.Errorf("op %+v: want DryRun under on_error: observe", op)
		}
	}
}

// usageServer answers every chat call with the same usage, the shape cgModel reports a spend op for.
func usageServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],`+
			`"usage":{"prompt_tokens":100,"completion_tokens":20}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// context-guru's engine calls Complete from several goroutines at once (its extract stage runs
// six), while the request goroutine is still inside OnRequest. Every call's op must land, named
// context-guru and carrying the dry-run state captured when the model was built. Run with -race.
func TestCgModel_ConcurrentCompleteOnOneRequest(t *testing.T) {
	srv := usageServer(t)
	p := configured(t, `{"cheap_model":{"base_url":"`+srv.URL+`","model":"cheap-model"}}`)
	pctx := inferencePctx("/v1/chat/completions", nil)
	pctx.SetCurrentPlugin("context-guru", pipeline.InvocationPhaseRequest)
	m := p.staticModelFor(pctx)
	ctx, sink := cheapmodel.WithCallSink(context.Background())
	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Complete(ctx, "summarize"); err != nil {
				t.Errorf("Complete: %v", err)
			}
		}()
	}
	wg.Wait()
	pctx.ClearCurrentPlugin()
	// Every call reached the sink once, and none was reported as an op (one booking path).
	if calls, _, _ := sink.Totals(); calls != n {
		t.Fatalf("sink calls = %d, want %d", calls, n)
	}
	if ops := pctx.ReportedOps(); len(ops) != 0 {
		t.Fatalf("ops = %d, want 0", len(ops))
	}
}

// TestCgModel_MaxConcurrentBoundsInFlightCalls proves the cap actually bounds concurrency
// (model.max_concurrent, mirroring context-guru-proxy's --cheap-model-concurrent): with the cap
// at 2 and 6 calls fired at once against a server that blocks until released, no more than 2 are
// ever in flight together, and all 6 still complete once released.
func TestCgModel_MaxConcurrentBoundsInFlightCalls(t *testing.T) {
	const maxConc, n = 2, 6
	release := make(chan struct{})
	var inFlight, peak, completed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		// Lower the count here, while the call is still inside Complete and so still holds its
		// slot. Lowering it after Complete returns would race: Complete frees the slot in a
		// deferred receive before it returns, so a waiting call can acquire and count itself
		// before this call is uncounted, and a correct cap would report maxConc+1.
		inFlight.Add(-1)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{"cheap_model":{"base_url":"`+srv.URL+`","model":"cheap-model","max_concurrent":`+
		"2"+`}}`)
	pctx := inferencePctx("/v1/chat/completions", nil)
	pctx.SetCurrentPlugin("context-guru", pipeline.InvocationPhaseRequest)
	model := p.staticModelFor(pctx)
	cm, ok := model.(cgModel)
	if !ok {
		t.Fatalf("staticModelFor returned %T, want cgModel", model)
	}

	// onAcquire fires the instant this call's semaphore slot is taken, in-process, with no
	// network round trip to race against: a broken cap lets every call acquire with no
	// blocking at all, so peak reaches n almost immediately rather than waiting on anything the
	// HTTP server on the other end of Complete could delay. The real call still goes on to that
	// server and blocks on release there, which is what lets this holding pattern exist for the
	// test to observe at all.
	atCap := make(chan struct{})
	var atCapOnce sync.Once
	cm.onAcquire = func() {
		cur := inFlight.Add(1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		if cur >= maxConc {
			atCapOnce.Do(func() { close(atCap) })
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cm.Complete(context.Background(), "summarize"); err != nil {
				t.Errorf("Complete: %v", err)
				return
			}
			completed.Add(1)
		}()
	}
	// Wait for the cap to actually bind before releasing: a genuinely bounded run reaches
	// maxConc and stays there, so this never hangs waiting for a release only a bug would need.
	<-atCap
	close(release)
	wg.Wait()
	pctx.ClearCurrentPlugin()

	if got := peak.Load(); got > maxConc {
		t.Fatalf("peak concurrent calls = %d, want at most %d (max_concurrent)", got, maxConc)
	}
	if got := completed.Load(); got != n {
		t.Fatalf("completed calls = %d, want %d -- every call must still complete once released", got, n)
	}
}

type waitPlugin struct{ onReq func() }

func (w *waitPlugin) Name() string                              { return "waiter" }
func (w *waitPlugin) Capabilities() pipeline.PluginCapabilities { return pipeline.PluginCapabilities{} }
func (w *waitPlugin) OnRequest(context.Context, *pipeline.Context) pipeline.Action {
	w.onReq()
	return pipeline.Action{Type: pipeline.Continue}
}
func (w *waitPlugin) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// modelGrabber builds context-guru's static model inside OnRequest, as OnRequest does, and keeps
// it, so a test can call it after the request.
type modelGrabber struct {
	p     *ContextGuru
	m     cgcomponents.Model
	after func(cgcomponents.Model)
}

func (g *modelGrabber) Name() string { return "context-guru" }
func (g *modelGrabber) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (g *modelGrabber) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	g.m = g.p.staticModelFor(pctx)
	if g.after != nil {
		g.after(g.m)
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (g *modelGrabber) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// modelsForGrabber calls context-guru's modelsFor inside OnRequest, as OnRequest does, and
// keeps the result, so a test can inspect it after the request — in particular under a policy
// (observe) that invokeReq's bypass of pctx.SetCurrentPlugin cannot set, since
// pipeline.Context.Observing reads the policy the pipeline itself stamped on dispatch.
type modelsForGrabber struct {
	p        *ContextGuru
	provider bschemas.ModelProvider
	api      string
	out      cgcomponents.ModelSpec
}

func (g *modelsForGrabber) Name() string { return "context-guru" }
func (g *modelsForGrabber) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (g *modelsForGrabber) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	g.out = g.p.modelsFor(pctx, g.provider, g.api)
	return pipeline.Action{Type: pipeline.Continue}
}
func (g *modelsForGrabber) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// Under on_error: observe, modelsFor must build neither model: a real, billed call on the
// agent's own credential is the opposite of a shadow pass that changes nothing (review
// finding — cgModel.Complete and meteredDispatcher always send the HTTP call regardless of
// dryRun, which only changes how the resulting op is reported). Checked for both dialects:
// Anthropic also takes a credential hold as a side effect of building its incoming model
// (anthropicIncoming), so this doubles as the test that observe takes no hold either.
func TestModelsForBuildsNeitherModelUnderObserve(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider bschemas.ModelProvider
		api      string
		pctx     func(*ContextGuru) *pipeline.Context
	}{
		{"anthropic", bschemas.Anthropic, "", func(*ContextGuru) *pipeline.Context {
			return anthropicPctx("gw", pipeline.AgentRoleMain)
		}},
		{"openai chat completions", bschemas.OpenAI, "", func(*ContextGuru) *pipeline.Context {
			return inferencePctx("/v1/chat/completions", chatBody("hi"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := configured(t, `{`+offline+`}}`)
			grab := &modelsForGrabber{p: p, provider: tc.provider, api: tc.api}
			pl, err := pipeline.New([]pipeline.Plugin{grab}, pipeline.WithPolicies(pipeline.ErrorPolicyObserve))
			if err != nil {
				t.Fatal(err)
			}
			pl.Run(context.Background(), tc.pctx(p))

			if grab.out.Static != nil {
				t.Error("modelsFor built a static model under observe")
			}
			if grab.out.Incoming != nil {
				t.Error("modelsFor built an incoming model under observe")
			}
			if p.holds != nil && p.holds.d.held.Len() != 0 {
				t.Errorf("observe took %d credential hold(s), want 0", p.holds.d.held.Len())
			}
		})
	}
}

func metricValue(ms []pipeline.Metric, name string) float64 {
	for _, m := range ms {
		if m.Name == name {
			return m.Value
		}
	}
	return -1
}
