package contextguru

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

// TestRunExpandLoop_RoundCapLeavesResponseUntouched: the model keeps calling expand forever.
// Once the round cap is spent, OnResponse must fail OPEN -- the client keeps the turn's
// original, resolvable marker and its still-unanswered tool_use (which the bail fallback,
// repairExpandErrors, answers on the client's next turn) -- never an error on this request.
func TestRunExpandLoop_RoundCapLeavesResponseUntouched(t *testing.T) {
	loop := anthropicExpandResponse("HASH1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(loop) // never answers plainly
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{}`)
	original := anthropicExpandResponse("HASH1")
	pctx := expandPctx(t, p, stripScheme(srv.URL), original)
	p.store.Put("HASH1", []byte("THE ORIGINAL CONTENT"))

	act := invokeResp(p, pctx)
	if act.Type != pipeline.Continue {
		t.Fatalf("OnResponse action = %v, want Continue", act.Type)
	}
	if string(pctx.ResponseBody) != string(original) {
		t.Fatal("a round-cap bail must leave ResponseBody exactly as OnRequest's caller received it")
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
