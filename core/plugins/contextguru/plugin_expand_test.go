package contextguru

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/tidwall/sjson"
)

// invokeResp runs OnResponse the way the pipeline framework does: with the plugin named as the
// request's current plugin for the response phase, so pctx.OpReporter() stamps the right
// operator and pctx.SetResponseBody applies (SetResponseBody is a no-op during OnFinish only,
// not gated on currentPlugin, but the rest of this plugin's helpers assume it is set).
func invokeResp(p pipeline.Plugin, pctx *pipeline.Context) pipeline.Action {
	pctx.SetCurrentPlugin(p.Name(), pipeline.InvocationPhaseResponse)
	defer pctx.ClearCurrentPlugin()
	return p.OnResponse(context.Background(), pctx)
}

// expandBody is an Anthropic Messages request with tools declared, large enough that xhigh's
// own offloaders leave it alone (so OnRequest's compaction does not also touch the transcript
// this test cares about), but still routed through a real OnRequest pass so the plugin's own
// per-request state (cgThreadStateKey, expandSentBodyStateKey) gets set the way OnResponse
// expects to find it.
func expandBody() []byte {
	b, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-5", "max_tokens": 1024,
		"tools": []map[string]any{{"name": "Read", "description": "read a file",
			"input_schema": map[string]any{"type": "object"}}},
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	return b
}

// anthropicExpandResponse builds a buffered Anthropic Messages response whose one content block
// is a tool_use call to context_guru_expand for hashID.
func anthropicExpandResponse(hashID string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-sonnet-5",
		"content": []map[string]any{{
			"type": "tool_use", "id": "tu1", "name": expand.ToolName, "input": map[string]any{"id": hashID},
		}},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": 5, "output_tokens": 5},
	})
	return b
}

// anthropicExpandResponseRound is anthropicExpandResponse with a round-numbered tool_use id, so
// each round of a looping fake upstream produces byte-distinguishable raw bytes.
func anthropicExpandResponseRound(hashID string, round int) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-sonnet-5",
		"content": []map[string]any{{
			"type": "tool_use", "id": fmt.Sprintf("tu%d", round), "name": expand.ToolName,
			"input": map[string]any{"id": hashID},
		}},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": 5, "output_tokens": 5},
	})
	return b
}

// anthropicTextResponse is a plain, un-bailed answer: no tool call at all.
func anthropicTextResponse(text string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_2", "type": "message", "role": "assistant", "model": "claude-sonnet-5",
		"content":     []map[string]any{{"type": "text", "text": text}},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": 5, "output_tokens": 3},
	})
	return b
}

// expandPctx runs a real OnRequest pass against host (an httptest server standing in for the
// agent's own upstream), so the plugin's per-request expand state is populated exactly as a real
// request leaves it, then overwrites ResponseBody with the response OnResponse must resolve.
func expandPctx(t *testing.T, p *ContextGuru, host string, respBody []byte) *pipeline.Context {
	t.Helper()
	pctx := inferencePctx("/v1/messages", expandBody())
	pctx.Scheme, pctx.Host = "http", host
	pctx.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnRequest action = %v, want Continue", act.Type)
	}
	if pipeline.GetState[cgThread](pctx, cgThreadStateKey) == nil {
		t.Fatal("premise: OnRequest did not resolve a thread for this request")
	}
	if len(pctx.Body) == 0 {
		t.Fatal("premise: OnRequest left pctx.Body empty")
	}
	pctx.ResponseBody = respBody
	return pctx
}

// TestRunExpandLoop_ResolvesAndSplicesAnswer is the full round trip: the model calls
// context_guru_expand for a hash this plugin's own store still holds, OnResponse resends the
// follow-up on the caller's own credential, the fake upstream answers plainly, and that answer
// -- not the original tool_use -- is what the client gets.
func TestRunExpandLoop_ResolvesAndSplicesAnswer(t *testing.T) {
	final := anthropicTextResponse("done, here is the summary")
	var sawOriginal int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if b, _ := json.Marshal(m); strings.Contains(string(b), "THE ORIGINAL CONTENT") {
				atomic.AddInt32(&sawOriginal, 1)
			}
		}
		w.Write(final)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`) // default xhigh preset: has an offloader, so markerModeFull is true
	if !p.markerModeFull {
		t.Fatal("premise: default config is not markerModeFull")
	}
	pctx := expandPctx(t, p, stripScheme(srv.URL), anthropicExpandResponse("HASH1"))
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if string(pctx.ResponseBody) != string(final) {
		t.Fatalf("ResponseBody = %s, want the resolved round's answer %s", pctx.ResponseBody, final)
	}
	if atomic.LoadInt32(&sawOriginal) == 0 {
		t.Fatal("the follow-up request never carried the resolved original content")
	}
}

// TestRunExpandLoop_FillsCGExpandFacts pins fillExpandFacts's own wiring (events_facts.go,
// plugin_expand.go): a resolved expand call must leave cg.Expand (events.CGEngineFacts, read back
// through accounting.CGEngineFacts, the same pointer buildCGEngineFacts stashed in OnRequest)
// with real counts, not nil -- the gap context-guru#1784's reopened report found: before this
// wiring, Cortex's own expand loop passed no inband.Sinks at all, so NoteExpand/NoteSweepExpand
// were nil and cg.expand.* stayed absent on every record, even a resolved one.
func TestRunExpandLoop_FillsCGExpandFacts(t *testing.T) {
	final := anthropicTextResponse("done, here is the summary")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(final)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	pctx := expandPctx(t, p, stripScheme(srv.URL), anthropicExpandResponse("HASH1"))
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	if act := invokeResp(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		t.Fatal("accounting.CGEngineFacts: not ok, want the CGEngineFacts OnRequest stashed")
	}
	if cg.Expand == nil {
		t.Fatal("cg.Expand is nil, want a real ExpandFacts: this request resolved one expand call")
	}
	if cg.Expand.Calls != 1 {
		t.Errorf("cg.Expand.Calls = %d, want 1", cg.Expand.Calls)
	}
	if cg.Expand.Tokens == 0 {
		t.Error("cg.Expand.Tokens = 0, want the restored content's own token count")
	}
}

// repairBody is an Anthropic Messages request whose transcript already carries an UNANSWERED
// context_guru_expand call from an earlier turn: the client answered it itself, with the "no such
// tool" error every client that does not implement our tool sends back. This is what
// repairExpandErrors (OnRequest, plugin_expand.go) must resolve before anything else reads the
// body.
func repairBody(hashID string) []byte {
	b, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-5", "max_tokens": 1024,
		"messages": []map[string]any{
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": []map[string]any{{
				"type": "tool_use", "id": "tu1", "name": expand.ToolName, "input": map[string]any{"id": hashID},
			}}},
			{"role": "user", "content": []map[string]any{{
				"type": "tool_result", "tool_use_id": "tu1", "is_error": true,
				"content": "Error: No such tool available: context_guru_expand",
			}}},
		},
	})
	return b
}

// TestRepairExpandErrors_FillsCGExpandFacts is the regression guard for context-guru#1784's
// second gap: repairExpandErrors used to call expand.RepairToolResults directly and throw away
// its restored count, so a repair -- a batched client tool, the round cap, a bypassed turn
// carrying an older marker, all cases runExpandLoop's own in-band continuation structurally
// cannot reach -- counted nothing toward cg.expand.*, even though the repair itself worked (the
// client got the content back). This drives OnRequest alone (repairExpandErrors' own phase) and
// OnFinish (fillExpandFactsForFinish, plugin.go), never OnResponse, since the repair this test
// is about is entirely an OnRequest-time concern.
func TestRepairExpandErrors_FillsCGExpandFacts(t *testing.T) {
	p := configured(t, `{}`)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	pctx := inferencePctx("/v1/messages", repairBody("HASH1"))
	pctx.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnRequest action = %v, want Continue", act.Type)
	}
	if !strings.Contains(string(pctx.Body), "THE ORIGINAL CONTENT") {
		t.Fatalf("premise: repairExpandErrors did not restore the content into the body: %s", pctx.Body)
	}
	pctx.StatusCode = 200
	pctx.ResponseBody = anthropicTextResponse("done")
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5"}
	p.OnFinish(context.Background(), pctx)

	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		t.Fatal("accounting.CGEngineFacts: not ok, want the CGEngineFacts OnRequest stashed")
	}
	if cg.Expand == nil {
		t.Fatal("cg.Expand is nil, want a real ExpandFacts: repairExpandErrors resolved one call")
	}
	if cg.Expand.Calls != 1 {
		t.Errorf("cg.Expand.Calls = %d, want 1", cg.Expand.Calls)
	}
	if cg.Expand.Tokens == 0 {
		t.Error("cg.Expand.Tokens = 0, want the restored content's own token count")
	}
}

// TestRepairExpandErrors_SurvivesAnEmptyResponse: runExpandLoop (OnResponse) returns before ever
// touching the shared accumulator when the response it receives is empty -- a real case (an
// upstream error with no body) -- and must not be the only place cg.expand.* gets filled, or an
// OnRequest-time repair note would be silently lost on exactly the requests least able to retry.
// OnFinish's own fillExpandFactsForFinish call is the safety net this test pins.
func TestRepairExpandErrors_SurvivesAnEmptyResponse(t *testing.T) {
	p := configured(t, `{}`)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	pctx := inferencePctx("/v1/messages", repairBody("HASH1"))
	pctx.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnRequest action = %v, want Continue", act.Type)
	}
	pctx.ResponseBody = nil // runExpandLoop's own len(pctx.ResponseBody) == 0 guard returns here

	if act := invokeResp(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	pctx.StatusCode = 502
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5"}
	p.OnFinish(context.Background(), pctx)

	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		t.Fatal("accounting.CGEngineFacts: not ok, want the CGEngineFacts OnRequest stashed")
	}
	if cg.Expand == nil || cg.Expand.Calls != 1 {
		t.Fatalf("cg.Expand = %+v, want one call: runExpandLoop's own early return on an empty "+
			"response must not drop the repair OnRequest already noted", cg.Expand)
	}
}

// TestRunExpandLoop_SummaryModeLeavesCGExpandAbsent: with no offloader at all (markerModeFull
// false), runExpandLoop returns before ever building an ExpandAccumulator, so cg.Expand must stay
// nil -- "no expand was possible" (events/cgengine.go's own doc comment on a nil *ExpandFacts),
// not a zero-valued ExpandFacts standing in for it.
func TestRunExpandLoop_SummaryModeLeavesCGExpandAbsent(t *testing.T) {
	p := configured(t, `{"engine":{"pipeline":["toolfilter"]}}`)
	if p.markerModeFull {
		t.Fatal("premise: this pipeline has no offloader")
	}
	pctx := inferencePctx("/v1/messages", expandBody())
	pctx.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnRequest action = %v, want Continue", act.Type)
	}
	pctx.ResponseBody = anthropicExpandResponse("HASH1")

	if act := invokeResp(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		t.Fatal("accounting.CGEngineFacts: not ok, want the CGEngineFacts OnRequest stashed")
	}
	if cg.Expand != nil {
		t.Errorf("cg.Expand = %+v, want nil: markerModeFull is off, runExpandLoop never ran the loop", cg.Expand)
	}
}

// TestRunExpandLoop_AnthropicWireShapeRoundTrips is the Cortex-side wiring check for the
// Anthropic Messages dialect specifically: a tool_use block shaped exactly as Anthropic sends
// it (type/id/name/input, not OpenAI's function-call shape), a follow-up request whose
// tool_result answers that SAME tool_use id with the resolved original (the shape
// expand.Continuation must have produced for the Anthropic wire to accept the round), and a
// final response that is itself a well-formed Anthropic Messages response
// (type: "message", role: "assistant", a content array) by the time SetResponseBody carries it
// back. context-guru's own library already covers Answer/Drive/Continuation directly; this pins
// that Cortex's OnRequest+OnResponse plumbing (the held credential, the stashed sent body, the
// session/thread keys) carries an Anthropic-shaped round through it end to end.
func TestRunExpandLoop_AnthropicWireShapeRoundTrips(t *testing.T) {
	const callID = "toolu_01Anthropic"
	final := anthropicTextResponse("the resolved content says: THE ORIGINAL CONTENT")
	var gotToolResult map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if m.Role != "user" {
				continue
			}
			for _, block := range m.Content {
				if block["type"] == "tool_result" && block["tool_use_id"] == callID {
					gotToolResult = block
				}
			}
		}
		w.Write(final)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	resp := anthropicExpandResponseWithCallID("HASH1", callID)
	pctx := expandPctx(t, p, stripScheme(srv.URL), resp)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	// The round 0 response itself is Anthropic-shaped: role assistant, a tool_use content block.
	var round0 struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"content"`
	}
	if err := json.Unmarshal(resp, &round0); err != nil || round0.Role != "assistant" || len(round0.Content) != 1 ||
		round0.Content[0].Type != "tool_use" || round0.Content[0].Name != expand.ToolName {
		t.Fatalf("premise: round-0 response is not Anthropic-tool_use-shaped: %s", resp)
	}

	if act := invokeResp(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}

	if gotToolResult == nil {
		t.Fatal("the follow-up request carried no tool_result answering the Anthropic tool_use call")
	}
	if !strings.Contains(fmt.Sprintf("%v", gotToolResult["content"]), "THE ORIGINAL CONTENT") {
		t.Fatalf("tool_result content does not carry the resolved original: %+v", gotToolResult)
	}

	// The final response SetResponseBody carried back must itself be a well-formed Anthropic
	// Messages response: type "message", role "assistant", a content array.
	var out struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(pctx.ResponseBody, &out); err != nil {
		t.Fatalf("ResponseBody is not valid JSON: %v (%s)", err, pctx.ResponseBody)
	}
	if out.Type != "message" || out.Role != "assistant" || len(out.Content) != 1 || out.Content[0].Type != "text" {
		t.Fatalf("ResponseBody is not a well-formed Anthropic Messages response: %+v", out)
	}
	if !strings.Contains(out.Content[0].Text, "THE ORIGINAL CONTENT") {
		t.Fatalf("final text does not reflect the resolved content: %q", out.Content[0].Text)
	}
}

// anthropicExpandResponseWithCallID is anthropicExpandResponse with an explicit tool_use id, so
// a test can match the follow-up's tool_result back to it.
func anthropicExpandResponseWithCallID(hashID, callID string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-sonnet-5",
		"content": []map[string]any{{
			"type": "tool_use", "id": callID, "name": expand.ToolName, "input": map[string]any{"id": hashID},
		}},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": 5, "output_tokens": 5},
	})
	return b
}

// TestRunExpandLoop_RoundCapAppliesTheLastRound: the model keeps calling expand forever. Once
// the round cap is spent, OnResponse must still fail OPEN -- never error the request -- but it
// applies the LAST round's raw bytes, matching inband.Drive's own contract (DriveResult.Body)
// and the bifrost proxy's own usage, which replays the latest round unconditionally, capped or
// not. The client ends up with a tool_use it cannot answer either way; repairExpandErrors is
// what keeps that turn from failing on the client's NEXT request, not from reaching this one.
func TestRunExpandLoop_RoundCapAppliesTheLastRound(t *testing.T) {
	var calls int32
	var lastRaw []byte
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		// Each round's answer is distinguishable (an incrementing round number on the expand
		// call), so the test can tell "the original round-0 response" apart from "whatever
		// round Drive last sent" -- they must never be byte-equal here.
		raw := anthropicExpandResponseRound("HASH1", int(n))
		mu.Lock()
		lastRaw = raw
		mu.Unlock()
		w.Write(raw) // never answers plainly
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	original := anthropicExpandResponse("HASH1") // round 0, no round number: distinct from every server reply
	pctx := expandPctx(t, p, stripScheme(srv.URL), original)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	mu.Lock()
	want := lastRaw
	mu.Unlock()
	if want == nil {
		t.Fatal("premise: the fake upstream was never called")
	}
	if string(pctx.ResponseBody) == string(original) {
		t.Fatal("a capped round must not leave ResponseBody as the original, pre-loop response")
	}
	if string(pctx.ResponseBody) != string(want) {
		t.Fatalf("ResponseBody = %s, want the last round's raw bytes %s", pctx.ResponseBody, want)
	}
}

// TestRunExpandLoop_SummaryModeDoesNothing: a config with no offloader at all (markerModeFull
// false) must not advertise the tool, buffer the response, or touch it even if it happens to
// carry a context_guru_expand call -- the plugin's own tool is never declared, so a real model
// would never call it; this pins that the response-side wiring is equally inert.
func TestRunExpandLoop_SummaryModeDoesNothing(t *testing.T) {
	p := configured(t, `{"engine":{"pipeline":["toolfilter"]}}`)
	if p.markerModeFull {
		t.Fatal("premise: this pipeline has no offloader")
	}
	if p.Capabilities().WritesResponseBody {
		t.Fatal("WritesResponseBody must stay false off marker_mode: full")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("no request should ever reach the upstream in summary mode")
		w.Write(anthropicTextResponse("unexpected"))
	}))
	t.Cleanup(srv.Close)

	original := anthropicExpandResponse("HASH1")
	pctx := inferencePctx("/v1/messages", expandBody())
	pctx.Scheme, pctx.Host = "http", stripScheme(srv.URL)
	pctx.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnRequest action = %v, want Continue", act.Type)
	}
	pctx.ResponseBody = original

	if act := invokeResp(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if string(pctx.ResponseBody) != string(original) {
		t.Fatal("summary mode must never touch ResponseBody")
	}
}

// TestRunExpandLoop_StripsClientAcceptEncoding_ResponseStaysPlainJSON is cortex#2530 item 1. The
// follow-up round's headers are built from pctx.Headers -- the snapshot the listener took of the
// client's ORIGINAL request headers BEFORE stripForUpstream ran on THAT request
// (core/listener/forwardproxy/server.go); stripForUpstream never reaches this plugin's own,
// separate follow-up round. Forwarding the client's own Accept-Encoding made Go's transport skip
// its own decompression -- it only auto-decompresses gzip when it added Accept-Encoding itself --
// so a gzip-capable upstream's reply reached runExpandLoop, and then the client, as raw gzip bytes
// mislabeled as plain JSON.
func TestRunExpandLoop_StripsClientAcceptEncoding_ResponseStaysPlainJSON(t *testing.T) {
	final := anthropicTextResponse("done, here is the summary")
	var sawAcceptEncoding string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAcceptEncoding = r.Header.Get("Accept-Encoding")
		if strings.Contains(sawAcceptEncoding, "gzip") {
			// A real upstream negotiating with whatever Accept-Encoding the request actually
			// carries -- exactly what a caller-set header (instead of none, left to the
			// transport) makes possible here.
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write(final)
			_ = gz.Close()
			return
		}
		_, _ = w.Write(final)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	pctx := expandPctx(t, p, stripScheme(srv.URL), anthropicExpandResponse("HASH1"))
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))
	// The pre-strip snapshot a real client's own Accept-Encoding would still be sitting in.
	pctx.Headers.Set("Accept-Encoding", "gzip, deflate, br")

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if sawAcceptEncoding == "" {
		t.Fatal("premise: the follow-up round never reached the fake upstream")
	}
	if bytes.HasPrefix(pctx.ResponseBody, []byte{0x1f, 0x8b}) {
		t.Fatalf("ResponseBody is raw gzip (starts % x), mislabeled as plain JSON", pctx.ResponseBody[:2])
	}
	if !json.Valid(pctx.ResponseBody) {
		t.Fatalf("ResponseBody is not valid JSON: %s", pctx.ResponseBody)
	}
	if string(pctx.ResponseBody) != string(final) {
		t.Fatalf("ResponseBody = %s, want the resolved round's answer %s", pctx.ResponseBody, final)
	}
}

// anthropicExpandSSE is a minimal, well-formed Anthropic Messages event stream whose one content
// block is a tool_use call to context_guru_expand for hashID, reconstructible by
// expand.AggregateSSE exactly as a real streamed response would be.
func anthropicExpandSSE(hashID, callID string) []byte {
	// The arguments as a JSON string (input_json_delta.partial_json carries them escaped, exactly
	// like Anthropic's real stream), built with encoding/json so the escaping is always correct.
	argsJSON, _ := json.Marshal(map[string]string{"id": hashID})
	deltaEvent, _ := json.Marshal(map[string]any{
		"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": string(argsJSON)},
	})
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","role":"assistant"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"` + callID + `","name":"` + expand.ToolName + `","input":{}}}`,
		string(deltaEvent),
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`{"type":"message_stop"}`,
	}
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	return []byte(b.String())
}

// TestRunExpandLoop_StreamingSSEDrivesAFollowUpRound is cortex#2530 item 2. Whenever a
// WritesResponseBody plugin is in the chain (markerModeFull makes context-guru one), both
// proxies buffer a text/event-stream response with a plain io.ReadAll -- they do not parse or
// aggregate it -- so a streaming request's pctx.ResponseBody is still raw SSE text by the time
// OnResponse runs. Before this fix, runExpandLoop handed that raw text to inband.Drive as
// Turn.Msg with no Aggregate function, so ResponseCalls never found the tool_use inside it and
// the loop silently ran zero follow-up requests. This pins that a streaming response's expand
// call is now found and actually drives a follow-up round.
func TestRunExpandLoop_StreamingSSEDrivesAFollowUpRound(t *testing.T) {
	final := anthropicTextResponse("done, here is the summary")
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&requests, 1)
		_, _ = w.Write(final)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	sse := anthropicExpandSSE("HASH1", "tu1")
	pctx := expandPctx(t, p, stripScheme(srv.URL), sse)
	pctx.ResponseHeaders = http.Header{"Content-Type": {"text/event-stream"}}
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if atomic.LoadInt32(&requests) == 0 {
		t.Fatal("the streamed response's expand call never drove a follow-up round")
	}
	if string(pctx.ResponseBody) != string(final) {
		t.Fatalf("ResponseBody = %s, want the resolved round's answer %s", pctx.ResponseBody, final)
	}
}

// TestExpandRoundTimeout_MatchesDefaultModelTimeout pins cortex#2530 item 3's fix: the per-round
// budget is the same one the engine already gives a single LLM call (defaultModelTimeout), not a
// second, shorter one invented for this loop.
func TestExpandRoundTimeout_MatchesDefaultModelTimeout(t *testing.T) {
	if expandRoundTimeout != defaultModelTimeout {
		t.Fatalf("expandRoundTimeout = %v, want defaultModelTimeout (%v)", expandRoundTimeout, defaultModelTimeout)
	}
}

// TestRunExpandLoop_RoundTimeoutIsWiredToExpandRoundTimeout is cortex#2530 item 3's behavioral
// regression test: the per-round deadline passed to the dispatcher is actually expandRoundTimeout,
// not some other hardcoded value the fix missed. It overrides the var to a deliberately tiny
// deadline (CONTRIBUTING.md "Tests and time": inject the seam rather than sleep out a real
// multi-second round) and has the fake upstream block forever, so the ONLY thing that can end the
// round is the per-round context timing out on its own -- no test-added sleep or elapsed-time
// assertion, just the outcome: the round never resolves and ResponseBody stays the ORIGINAL,
// unresolved tool_use, exactly the old 5s-timeout failure mode (the reviewer's own repro: "a 6s
// fake-upstream round leaves ResponseBody equal to the ORIGINAL unresolved tool_use"). If a future
// change stops wiring expandRoundTimeout into the round's context, this hangs until go test's own
// -timeout ends it (CONTRIBUTING.md: "a hang is the failure"), rather than passing by accident.
func TestRunExpandLoop_RoundTimeoutIsWiredToExpandRoundTimeout(t *testing.T) {
	old := expandRoundTimeout
	// timing: deliberately tiny so the round's own context deadline fires almost immediately,
	// against a fake upstream that never answers -- proving expandRoundTimeout is what bounds the
	// round, without waiting out a real round's duration.
	expandRoundTimeout = time.Millisecond
	t.Cleanup(func() { expandRoundTimeout = old })

	blocked := make(chan struct{})
	original := anthropicExpandResponse("HASH1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-blocked // never released before Cleanup: this handler never answers on its own.
	}))
	t.Cleanup(srv.Close)
	// Registered after srv.Close, so it runs FIRST (t.Cleanup is LIFO): the handler unblocks and
	// returns before Close waits for outstanding requests to finish.
	t.Cleanup(func() { close(blocked) })

	p := configured(t, `{}`)
	pctx := expandPctx(t, p, stripScheme(srv.URL), original)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if string(pctx.ResponseBody) != string(original) {
		t.Fatalf("ResponseBody = %s, want the ORIGINAL unresolved tool_use %s -- "+
			"the round should have bailed on expandRoundTimeout instead of resolving", pctx.ResponseBody, original)
	}
}

// TestRunExpandLoop_BooksEveryRoundExactlyOnce is cortex#2530 item 4. It drives a genuine
// two-round loop (round 0 held in pctx.ResponseBody already, round 1 sent and answered with
// another, unrelated expand call, round 2 sent and answered plainly) and asserts on the ops
// runExpandLoop itself reports: round 0 (which the listener's own RunResponseFrame pass can never
// see again, once SetResponseBody below replaces pctx.ResponseBody) and round 1 (an interior
// round, never the request's final body either) are each booked exactly once, with round 0's own
// prefill-heavy usage intact. Round 2 -- whose bytes DO become the final pctx.ResponseBody, and so
// run through inference-parser's own per-response booking in a real request -- must NOT be booked
// here too, or it would be double-counted.
func TestRunExpandLoop_BooksEveryRoundExactlyOnce(t *testing.T) {
	round0 := anthropicExpandResponseWithUsage("HASH1", "tu0", 500, 20) // the heavy, full-prefill call
	round1Reply := anthropicExpandResponseWithUsage("HASH1", "tu1", 60, 10)
	round2Reply := anthropicTextResponseWithUsage("done, here is the summary", 65, 15)

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			_, _ = w.Write(round1Reply)
			return
		}
		_, _ = w.Write(round2Reply)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	pctx := expandPctx(t, p, stripScheme(srv.URL), round0)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("premise: the fake upstream saw %d calls, want 2 (round 1 and round 2)", calls)
	}
	if string(pctx.ResponseBody) != string(round2Reply) {
		t.Fatalf("ResponseBody = %s, want round 2's reply %s", pctx.ResponseBody, round2Reply)
	}

	// Only the KindSpend ops this fix is about: OnRequest's own tool-injection rewrite op (the
	// context_guru_expand tool declaration) is unrelated and expected alongside them.
	var ops []accountant.Operation
	for _, op := range pctx.ReportedOps() {
		if op.Kind == accountant.KindSpend {
			ops = append(ops, op)
		}
	}
	if len(ops) != 2 {
		t.Fatalf("reported KindSpend ops = %d, want exactly 2 (round 0 and round 1): %+v", len(ops), ops)
	}
	for _, op := range ops {
		if op.Call == nil {
			t.Fatalf("op = %+v, want a KindSpend op with a Call", op)
		}
	}
	wantRound0 := accountant.CallUsage{Usage: accountant.Usage{Input: 500}, Output: 20}
	wantRound1 := accountant.CallUsage{Usage: accountant.Usage{Input: 60}, Output: 10}
	badRound2 := accountant.CallUsage{Usage: accountant.Usage{Input: 65}, Output: 15}
	if ops[0].Call.Usage != wantRound0 {
		t.Errorf("ops[0].Call.Usage = %+v, want round 0's %+v", ops[0].Call.Usage, wantRound0)
	}
	if ops[1].Call.Usage != wantRound1 {
		t.Errorf("ops[1].Call.Usage = %+v, want round 1's %+v", ops[1].Call.Usage, wantRound1)
	}
	for _, op := range ops {
		if op.Call.Usage == badRound2 {
			t.Errorf("round 2 (the final ResponseBody) was booked here too -- double-counted: %+v", op.Call.Usage)
		}
	}
}

// anthropicExpandResponseWithUsage is anthropicExpandResponseRound with explicit, distinguishable
// usage, for tests that must tell one round's booked op apart from another's.
func anthropicExpandResponseWithUsage(hashID, callID string, input, output int) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-sonnet-5",
		"content": []map[string]any{{
			"type": "tool_use", "id": callID, "name": expand.ToolName, "input": map[string]any{"id": hashID},
		}},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": input, "output_tokens": output},
	})
	return b
}

// anthropicTextResponseWithUsage is anthropicTextResponse with explicit, distinguishable usage.
func anthropicTextResponseWithUsage(text string, input, output int) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_2", "type": "message", "role": "assistant", "model": "claude-sonnet-5",
		"content":     []map[string]any{{"type": "text", "text": text}},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": input, "output_tokens": output},
	})
	return b
}

// anthropicSSEWithUsage builds a minimal, well-formed Anthropic Messages SSE event stream,
// reconstructible by expand.AggregateSSE exactly as anthropicExpandSSE already is, carrying
// explicit, distinguishable usage split the real Anthropic streaming way: message_start's own
// usage carries the input-token figure, message_delta's usage carries the output-token figure.
// content is the already-JSON-encoded body of the one content_block_start event -- a tool_use
// call to context_guru_expand, or a plain text block -- so one builder covers both shapes this
// package's own anthropicSSEUsage (plugin_expand.go) must read.
func anthropicSSEWithUsage(contentBlock, deltaEvent string, stopReason string, input, output int) []byte {
	events := []string{
		fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-5","usage":{"input_tokens":%d}}}`, input),
		contentBlock,
		deltaEvent,
		`{"type":"content_block_stop","index":0}`,
		fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":%d}}`, stopReason, output),
		`{"type":"message_stop"}`,
	}
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	return []byte(b.String())
}

// anthropicExpandSSEWithUsage is anthropicExpandSSE with explicit, distinguishable usage on the
// message_start/message_delta events, for the streaming counterpart of
// TestRunExpandLoop_BooksEveryRoundExactlyOnce.
func anthropicExpandSSEWithUsage(hashID, callID string, input, output int) []byte {
	argsJSON, _ := json.Marshal(map[string]string{"id": hashID})
	deltaEvent, _ := json.Marshal(map[string]any{
		"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": string(argsJSON)},
	})
	contentBlock := `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"` +
		callID + `","name":"` + expand.ToolName + `","input":{}}}`
	return anthropicSSEWithUsage(contentBlock, string(deltaEvent), "tool_use", input, output)
}

// anthropicTextSSEWithUsage is the plain-text-answer counterpart of anthropicExpandSSEWithUsage:
// no tool_use, a resolved final (or interior) round.
func anthropicTextSSEWithUsage(text string, input, output int) []byte {
	deltaEvent, _ := json.Marshal(map[string]any{
		"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
	contentBlock := `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	return anthropicSSEWithUsage(contentBlock, string(deltaEvent), "end_turn", input, output)
}

// TestRunExpandLoop_BooksEveryRoundExactlyOnce_Streaming is cortex#2530 re-review item 1 (found
// at e2168703a): bookExpandRounds parsed each round's raw bytes as plain JSON (usageForWire ->
// anthropicCall), which always fails on a streamed round's SSE text -- json.Unmarshal never
// succeeds on "event: .../data: ..." text -- so the fix that made it book round 0 plus every
// interior round (item 4 of the FIRST review round) silently booked nothing at all once the
// ORIGINAL request was itself streaming. This is the SSE counterpart of
// TestRunExpandLoop_BooksEveryRoundExactlyOnce: same shape (round 0 + the interior round booked
// here, the final round left to the listener's own RunResponseFrame pass over pctx.ResponseBody,
// which can already read SSE), but every round is SSE-shaped -- the way a truly streaming
// request's follow-up rounds actually come back, since the resent body still carries the
// client's own "stream": true.
func TestRunExpandLoop_BooksEveryRoundExactlyOnce_Streaming(t *testing.T) {
	round0 := anthropicExpandSSEWithUsage("HASH1", "tu0", 500, 20) // the heavy, full-prefill call
	round1Reply := anthropicExpandSSEWithUsage("HASH1", "tu1", 60, 10)
	round2Reply := anthropicTextSSEWithUsage("done, here is the summary", 65, 15)

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			_, _ = w.Write(round1Reply)
			return
		}
		_, _ = w.Write(round2Reply)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	pctx := expandPctx(t, p, stripScheme(srv.URL), round0)
	pctx.ResponseHeaders = http.Header{"Content-Type": {"text/event-stream"}}
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("premise: the fake upstream saw %d calls, want 2 (round 1 and round 2)", calls)
	}
	if string(pctx.ResponseBody) != string(round2Reply) {
		t.Fatalf("ResponseBody = %s, want round 2's raw SSE reply %s", pctx.ResponseBody, round2Reply)
	}

	// Only the KindSpend ops this fix is about: OnRequest's own tool-injection rewrite op (the
	// context_guru_expand tool declaration) is unrelated and expected alongside them.
	var ops []accountant.Operation
	for _, op := range pctx.ReportedOps() {
		if op.Kind == accountant.KindSpend {
			ops = append(ops, op)
		}
	}
	if len(ops) != 2 {
		t.Fatalf("reported KindSpend ops = %d, want exactly 2 (round 0 and round 1): %+v", len(ops), ops)
	}
	for _, op := range ops {
		if op.Call == nil {
			t.Fatalf("op = %+v, want a KindSpend op with a Call", op)
		}
	}
	wantRound0 := accountant.CallUsage{Usage: accountant.Usage{Input: 500}, Output: 20}
	wantRound1 := accountant.CallUsage{Usage: accountant.Usage{Input: 60}, Output: 10}
	badRound2 := accountant.CallUsage{Usage: accountant.Usage{Input: 65}, Output: 15}
	if ops[0].Call.Usage != wantRound0 {
		t.Errorf("ops[0].Call.Usage = %+v, want round 0's %+v", ops[0].Call.Usage, wantRound0)
	}
	if ops[1].Call.Usage != wantRound1 {
		t.Errorf("ops[1].Call.Usage = %+v, want round 1's %+v", ops[1].Call.Usage, wantRound1)
	}
	for _, op := range ops {
		if op.Call.Usage == badRound2 {
			t.Errorf("round 2 (the final ResponseBody) was booked here too -- double-counted: %+v", op.Call.Usage)
		}
	}
}

// TestRunExpandLoop_UsesTheCurrentBodyAfterAResend is cortex#2530 item 6. It reproduces the
// reviewer's probe: run OnRequest, then simulate a resend the way tool deferral's Resend or
// effort-offer's resendEffort does -- pctx.SetBody with a body carrying a distinguishing field,
// WITHOUT OnRequest running again -- then run OnResponse against a tool_use answer. The follow-up
// round's request body must carry the resent body's distinguishing field: before this fix,
// runExpandLoop rebuilt the follow-up from a snapshot OnRequest took BEFORE the resend, so the
// upstream saw the body it had just refused, all over again.
func TestRunExpandLoop_UsesTheCurrentBodyAfterAResend(t *testing.T) {
	final := anthropicTextResponse("done, here is the summary")
	var sawResentField bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if gjsonHas(b, "resent_marker", "RESENT_AFTER_REFUSAL") {
			sawResentField = true
		}
		_, _ = w.Write(final)
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	pctx := expandPctx(t, p, stripScheme(srv.URL), anthropicExpandResponse("HASH1"))
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	// Simulate the resend: pctx.Body is replaced with a body OnRequest never saw, exactly as
	// tool deferral's Resend / effort-offer's resendEffort do between OnRequest and OnResponse.
	resent, err := sjson.SetBytes(append([]byte(nil), pctx.Body...), "resent_marker", "RESENT_AFTER_REFUSAL")
	if err != nil {
		t.Fatalf("sjson.SetBytes: %v", err)
	}
	if !pctx.SetBody(resent) {
		t.Fatal("premise: the simulated resend's SetBody did not apply")
	}

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if !sawResentField {
		t.Fatal("the follow-up round's body did not carry the resent body's distinguishing field -- " +
			"it was built from a stale, pre-resend snapshot")
	}
	if string(pctx.ResponseBody) != string(final) {
		t.Fatalf("ResponseBody = %s, want the resolved round's answer %s", pctx.ResponseBody, final)
	}
}

// gjsonHas reports whether body's string field at key equals want, without pulling gjson into
// this test file's imports just for one field (the handful of other tests here use
// encoding/json's own, less convenient API for the same kind of check).
func gjsonHas(body []byte, key, want string) bool {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return false
	}
	v, _ := m[key].(string)
	return v == want
}

// teardownStub is a bare, non-streaming plugin standing in for a chain member such as
// inference-router or tool-prune (cortex#2530 re-review item 2): it declares no body access (so
// pipeline.New's capability-ordering check never objects to its position) and just records
// whether its own OnResponse ran. Placed ahead of context-guru in request/forward order, it runs
// its own OnResponse AFTER context-guru's on the response pass's reverse walk -- exactly the
// position the review's own probe uses, since RunResponse re-checks ctx.Err() right before
// dispatching to it.
type teardownStub struct {
	ran atomic.Bool
}

func (s *teardownStub) Name() string { return "teardown-stub" }
func (s *teardownStub) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (s *teardownStub) OnRequest(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}
func (s *teardownStub) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	s.ran.Store(true)
	return pipeline.Action{Type: pipeline.Continue}
}

// TestRunExpandLoop_RespectsResponsePhaseDeadline is cortex#2530 re-review item 2 (found at
// e2168703a). Before this fix, each expand round's deadline was context.WithTimeout(context.
// Background(), expandRoundTimeout) -- detached from the ctx OnResponse actually receives, which
// both proxies bind to httpx.TeardownTimeout (10s, via httpx.TeardownContext) before calling
// RunResponse. pipeline.Pipeline.RunResponse re-checks that SAME ctx again, right before
// dispatching to the NEXT plugin on the reverse response pass -- so an expand loop running even
// slightly past ctx's own deadline tripped that check and denied the WHOLE response
// ("pipeline.cancelled"), discarding context-guru's own ResponseBody along with it, on any chain
// with a non-streaming plugin (teardownStub here) ahead of context-guru.
//
// expandMinRemainingBudget is widened here to a value far larger than the test's own ctx budget,
// so the fix's bail-before-send path triggers deterministically -- no wall-clock race against the
// real production default. The fake upstream below blocks on a channel that the test never
// releases (only t.Cleanup does, after the server is told to close, so its handler can return and
// Close stop waiting on it): if a regression ever makes expandSend try the round anyway instead
// of bailing first, this test hangs until go test's own -timeout ends it, rather than quietly
// passing by accident (CONTRIBUTING.md "Tests and time": "a hang is the failure").
func TestRunExpandLoop_RespectsResponsePhaseDeadline(t *testing.T) {
	oldBudget := expandMinRemainingBudget
	// timing: widened far past the test's own ctx deadline below, so the fix's bail-before-send
	// check fires deterministically on expandMinRemainingBudget alone, instead of racing a real
	// clock against the phase ctx's own (comfortably long) deadline.
	expandMinRemainingBudget = time.Hour
	t.Cleanup(func() { expandMinRemainingBudget = oldBudget })

	blocked := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-blocked // never released before Cleanup: a round must never reach this handler.
	}))
	t.Cleanup(srv.Close)
	// Registered after srv.Close, so it runs FIRST (t.Cleanup is LIFO): the handler unblocks and
	// returns before Close waits for outstanding requests to finish.
	t.Cleanup(func() { close(blocked) })

	p := configured(t, `{}`)
	original := anthropicExpandResponse("HASH1")
	pctx := expandPctx(t, p, stripScheme(srv.URL), original)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	stub := &teardownStub{}
	pipe, err := pipeline.New([]pipeline.Plugin{stub, p})
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}

	// timing: comfortably long and not itself the thing under test -- expandMinRemainingBudget
	// above is already widened to force the bail-before-send path deterministically, so a short
	// real deadline here serves no purpose and only risks RunResponse's own ctx.Err() pre-check
	// (before context-guru's OnResponse even runs) occasionally losing that race on a loaded CI
	// runner (a ~2/100 flake with the previous 1ms deadline here).
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	action := pipe.RunResponse(ctx, pctx)
	if action.Type != pipeline.Continue {
		t.Fatalf("RunResponse action = %+v, want Continue (a clean bail with round 0's body, "+
			"not a pipeline-level reject)", action)
	}
	if !stub.ran.Load() {
		t.Fatal("teardownStub.OnResponse never ran -- RunResponse rejected the whole response as cancelled")
	}
	if string(pctx.ResponseBody) != string(original) {
		t.Fatalf("ResponseBody = %s, want the ORIGINAL unresolved tool_use %s -- "+
			"the loop should have bailed on the response phase's own deadline instead of resolving", pctx.ResponseBody, original)
	}
}

// TestRunExpandLoop_RoundDeadlineReservesTeardownBudget is cortex#2530 re-review round 3 item 1,
// found reviewing TestRunExpandLoop_RespectsResponsePhaseDeadline's own fix (e2168703a..069c771).
// That fix only covers a round that has not started yet: if ctx already has less than
// expandMinRemainingBudget left, expandSend declines before sending. It does NOT cover a round
// that DOES start with enough of ctx's budget left to pass that check, but then runs long enough
// to eat the WHOLE remainder anyway -- because the round's own deadline, before this fix, was
// context.WithTimeout(ctx, expandRoundTimeout), which for the normal case (ctx's deadline closer
// than now+expandRoundTimeout) resolves to ctx's own deadline exactly, leaving nothing in reserve
// for OnResponse to return and the pipeline to move on to the next plugin afterward. The same
// "pipeline.cancelled" rejection TestRunExpandLoop_RespectsResponsePhaseDeadline covers for the
// too-little-time-at-start case recurs here too, just from the round itself consuming the budget
// instead of starting without enough of it.
//
// To prove the FIX (reserving expandMinRemainingBudget off the end of ctx's own deadline, not
// just picking ctx's deadline outright) without racing a real clock: the phase ctx below gets a
// comfortably long, uninteresting deadline (time.Minute), and expandMinRemainingBudget is set to
// land the round's OWN adjusted deadline (ctx's deadline minus the reserve) a short, deterministic
// moment later -- short enough that the round, whose fake upstream blocks on a channel the test
// never releases, times out on that adjusted deadline long before ctx's own raw deadline (a
// minute away) could ever explain it. Under the OLD code this combination would NOT have timed
// out quickly: context.WithTimeout(ctx, expandRoundTimeout) would have picked ctx's own ~1-minute
// deadline (since expandRoundTimeout's default, 150s, is longer than that), so this test timing
// out fast is itself the proof the reservation math, not ctx's raw deadline, is what fired.
func TestRunExpandLoop_RoundDeadlineReservesTeardownBudget(t *testing.T) {
	oldBudget := expandMinRemainingBudget
	t.Cleanup(func() { expandMinRemainingBudget = oldBudget })

	blocked := make(chan struct{})
	original := anthropicExpandResponse("HASH1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-blocked // never released before Cleanup: a round must never get an answer here.
	}))
	t.Cleanup(srv.Close)
	// Registered after srv.Close, so it runs FIRST (t.Cleanup is LIFO): the handler unblocks and
	// returns before Close waits for outstanding requests to finish.
	t.Cleanup(func() { close(blocked) })

	p := configured(t, `{}`)
	pctx := expandPctx(t, p, stripScheme(srv.URL), original)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	stub := &teardownStub{}
	pipe, err := pipeline.New([]pipeline.Plugin{stub, p})
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}

	// timing: comfortably long and not itself the thing under test -- expandMinRemainingBudget
	// below is what actually determines the round's adjusted deadline, not this real duration.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// expandMinRemainingBudget is set so the round's adjusted deadline (ctx's deadline minus this
	// budget) lands ~50ms from now: comfortably past the pre-round check (time.Until(ctx's
	// deadline), ~1 minute, must stay >= this budget for the round to start at all) and
	// comfortably short in absolute terms, so this test does not wait out anything close to a
	// real round's duration.
	//
	// timing: deliberately short so the round's own adjusted deadline fires almost immediately,
	// against a fake upstream that never answers -- proving the reservation math is what bounds
	// the round, without waiting out ctx's real ~1-minute deadline.
	expandMinRemainingBudget = time.Minute - 50*time.Millisecond

	action := pipe.RunResponse(ctx, pctx)
	if action.Type != pipeline.Continue {
		t.Fatalf("RunResponse action = %+v, want Continue (a clean bail with round 0's body, "+
			"not a pipeline-level reject)", action)
	}
	if !stub.ran.Load() {
		t.Fatal("teardownStub.OnResponse never ran -- RunResponse rejected the whole response as cancelled")
	}
	if string(pctx.ResponseBody) != string(original) {
		t.Fatalf("ResponseBody = %s, want the ORIGINAL unresolved tool_use %s -- "+
			"the round should have bailed on its own adjusted deadline instead of resolving", pctx.ResponseBody, original)
	}
}

// TestRepairExpandErrors_ReportsTheRepairOps: the repair puts the stashed content back into a
// message the client keeps answering with its error. The accountant reads the client body, so the
// repair needs its own rewrite op (context-guru#1823, #1826). Without it the sum check of this
// request, and of every later turn that still carries the error, fails by the repair's bytes.
func TestRepairExpandErrors_ReportsTheRepairOps(t *testing.T) {
	p := configured(t, `{}`)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	pctx := inferencePctx("/v1/messages", repairBody("HASH1"))
	pctx.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	if act := invokeReq(p, pctx); act.Type != pipeline.Continue {
		t.Fatalf("OnRequest action = %v, want Continue", act.Type)
	}
	if !strings.Contains(string(pctx.Body), "THE ORIGINAL CONTENT") {
		t.Fatalf("premise: the repair did not restore the content into the body: %s", pctx.Body)
	}
	var found bool
	for _, op := range pctx.ReportedOps() {
		if op.Kind == accountant.KindRewrite && op.ChangeID == "cg:"+accwire.OpExpand+":msg-rewritten:2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no message-level expand rewrite op for the repair: %+v", pctx.ReportedOps())
	}
}
