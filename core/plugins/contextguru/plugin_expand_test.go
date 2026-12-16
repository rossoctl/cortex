package contextguru

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/cortex/core/pipeline"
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
	if pipeline.GetState[expandSentBody](pctx, expandSentBodyStateKey) == nil {
		t.Fatal("premise: OnRequest did not stash the sent body for the expand loop")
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
