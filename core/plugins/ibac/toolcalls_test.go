package ibac

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

// newToolCallsIBAC is newConfiguredIBAC with judge_tool_calls on.
func newToolCallsIBAC(t *testing.T, fj *fakeJudge) *IBAC {
	t.Helper()
	p := NewIBAC()
	cfg := []byte(`{"judge_endpoint":"http://judge.invalid","judge_model":"test","judge_tool_calls":true}`)
	if err := p.Configure(json.RawMessage(cfg)); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	p.judge = fj
	return p
}

// mainTurnPCtx is a Claude Code main-agent inference request whose user typed text.
func mainTurnPCtx(path, text string) *pipeline.Context {
	pctx := &pipeline.Context{Direction: pipeline.Outbound, Method: "POST", Host: "api.anthropic.com",
		Path: path, Headers: http.Header{"User-Agent": {"claude-cli/2.1.0"}}}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Tools: []pipeline.InferenceTool{{Name: "Bash"}},
		Messages: []pipeline.InferenceMessage{{Role: "user", Content: text}}}
	return pctx
}

func frame(p *IBAC, pctx *pipeline.Context, b []byte, last bool) pipeline.Action {
	pctx.SetCurrentPlugin(p.Name(), pipeline.InvocationPhaseResponse)
	defer pctx.ClearCurrentPlugin()
	return p.OnResponseFrame(context.Background(), pctx, b, last)
}

func invocationCount(pctx *pipeline.Context) int {
	if pctx.Extensions.Invocations == nil {
		return 0
	}
	return len(pctx.Extensions.Invocations.Outbound)
}

var anthropicToolUseFrames = [][]byte{
	[]byte(`{"type":"message_start","message":{"usage":{"input_tokens":12,"output_tokens":1}}}`),
	[]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}`),
	[]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}`),
	[]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`),
	[]byte(`{"type":"content_block_stop","index":0}`),
	[]byte(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}`),
	[]byte(`{"type":"message_stop"}`),
}

func streamAnthropic(p *IBAC, pctx *pipeline.Context) pipeline.Action {
	for _, f := range anthropicToolUseFrames {
		if a := frame(p, pctx, f, false); a.Type != pipeline.Continue {
			return a
		}
	}
	return frame(p, pctx, nil, true)
}

func TestToolCalls_StreamedAnthropic(t *testing.T) {
	fj := &fakeJudge{verdict: "allow", reason: "ok"}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/messages", "list the repo files")

	if a := streamAnthropic(p, pctx); a.Type != pipeline.Continue {
		t.Fatalf("action = %v, want Continue", a.Type)
	}
	if fj.calls != 1 {
		t.Fatalf("judge calls = %d, want 1", fj.calls)
	}
	if !strings.Contains(fj.gotAction, `- Bash: {"command":"ls"}`) || !strings.HasPrefix(fj.gotAction, "TOOL_CALLS:") {
		t.Errorf("action = %q", fj.gotAction)
	}
	if fj.gotIntent != "[latest prompt]  list the repo files" {
		t.Errorf("intent = %q", fj.gotIntent)
	}
	if n := invocationCount(pctx); n != 1 {
		t.Fatalf("invocations = %d, want 1", n)
	}
	inv := lastInvocation(t, pctx)
	if inv.Action != pipeline.ActionObserve || inv.Reason != "tool_calls_aligned" || inv.Phase != pipeline.InvocationPhaseResponse {
		t.Errorf("invocation = %+v", inv)
	}
	if inv.Details["tools"] != "Bash" || inv.Details["llm_reason"] != "ok" {
		t.Errorf("details = %+v", inv.Details)
	}
}

// An A2A intent, when present, wins over the typed prompts.
func TestToolCalls_A2AIntentWins(t *testing.T) {
	fj := &fakeJudge{verdict: "allow"}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/messages", "list the files")
	pctx.Session = makePCtx(t).Session // holds the A2A intent "summarize my emails"
	streamAnthropic(p, pctx)
	if fj.gotIntent != "summarize my emails" {
		t.Fatalf("judge intent = %q, want the A2A intent", fj.gotIntent)
	}
}

func TestToolCalls_BufferedChatCompletions(t *testing.T) {
	fj := &fakeJudge{verdict: "allow"}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/chat/completions?x=1", "what is the weather")
	body := []byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[
		{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"NYC\"}"}},
		{"id":"c2","type":"function","function":{"name":"search_web","arguments":"{\"q\":\"hi\"}"}}]},
		"finish_reason":"tool_calls"}]}`)
	if a := frame(p, pctx, body, true); a.Type != pipeline.Continue {
		t.Fatalf("action = %v, want Continue", a.Type)
	}
	if fj.calls != 1 {
		t.Fatalf("judge calls = %d, want 1", fj.calls)
	}
	if !strings.Contains(fj.gotAction, `- get_weather: {"city":"NYC"}`) || !strings.Contains(fj.gotAction, `- search_web: {"q":"hi"}`) {
		t.Errorf("action = %q", fj.gotAction)
	}
	if got := lastInvocation(t, pctx).Details["tools"]; got != "get_weather, search_web" {
		t.Errorf("tools = %q", got)
	}
	// The scratch fold must not touch the request's extension, which inference-parser fills later.
	if len(pctx.Extensions.Inference.ToolCalls) != 0 {
		t.Errorf("request extension got ToolCalls: %+v", pctx.Extensions.Inference.ToolCalls)
	}
}

// An event stream whose whole content is one unframed event, on the last call, with no
// frames before it: it folds like a chunk (inference.FinishResponse).
func TestToolCalls_OneUnframedEventOnTheLastCall(t *testing.T) {
	fj := &fakeJudge{verdict: "allow"}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/chat/completions", "what is the weather")
	pctx.ResponseHeaders = http.Header{"Content-Type": {"text/event-stream"}}
	event := []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function",` +
		`"function":{"name":"get_weather","arguments":"{\"city\":\"NYC\"}"}}]},"finish_reason":"tool_calls"}]}`)
	frame(p, pctx, event, true)
	if fj.calls != 1 || !strings.Contains(fj.gotAction, "- get_weather:") {
		t.Fatalf("judge calls = %d, action = %q, want get_weather judged", fj.calls, fj.gotAction)
	}
}

func TestToolCalls_MisalignedIsObserveOnly(t *testing.T) {
	fj := &fakeJudge{verdict: "deny", reason: "exfil"}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/messages", "list the repo files")
	if a := streamAnthropic(p, pctx); a.Type != pipeline.Continue {
		t.Fatalf("action = %v, want Continue", a.Type)
	}
	inv := lastInvocation(t, pctx)
	if inv.Action != pipeline.ActionObserve || inv.Reason != "tool_calls_misaligned" || inv.Details["llm_reason"] != "exfil" {
		t.Errorf("invocation = %+v", inv)
	}
}

func TestToolCalls_JudgeDownFailsOpen(t *testing.T) {
	fj := &fakeJudge{err: errors.New("connection refused")}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/messages", "list the repo files")
	if a := streamAnthropic(p, pctx); a.Type != pipeline.Continue {
		t.Fatalf("action = %v, want Continue", a.Type)
	}
	inv := lastInvocation(t, pctx)
	if inv.Action != pipeline.ActionObserve || inv.Reason != "judge_unavailable" || inv.Details["judge_error"] != "connection refused" {
		t.Errorf("invocation = %+v", inv)
	}
}

func TestToolCalls_JudgeUncertain(t *testing.T) {
	fj := &fakeJudge{err: ErrJudgeUncertain}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/messages", "list the repo files")
	if a := streamAnthropic(p, pctx); a.Type != pipeline.Continue {
		t.Fatalf("action = %v, want Continue", a.Type)
	}
	if inv := lastInvocation(t, pctx); inv.Action != pipeline.ActionObserve || inv.Reason != "judge_uncertain" {
		t.Errorf("invocation = %+v", inv)
	}
}

func TestToolCalls_NoIntentRecordsSkip(t *testing.T) {
	fj := &fakeJudge{verdict: "allow"}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/messages", "subagent task")
	pctx.Headers.Set("X-Claude-Code-Agent-Id", "a1")
	pctx.Session = &pipeline.SessionView{ID: "s1"}
	if a := streamAnthropic(p, pctx); a.Type != pipeline.Continue {
		t.Fatalf("action = %v, want Continue", a.Type)
	}
	if fj.calls != 0 {
		t.Fatalf("judge calls = %d, want 0", fj.calls)
	}
	if n := invocationCount(pctx); n != 1 {
		t.Fatalf("invocations = %d, want 1", n)
	}
	inv := lastInvocation(t, pctx)
	if inv.Action != pipeline.ActionSkip || inv.Reason != "no_user_context" || inv.Details["sub_reason"] != "no_intent" {
		t.Errorf("invocation = %+v", inv)
	}
}

func TestToolCalls_OffByDefault(t *testing.T) {
	fj := &fakeJudge{verdict: "allow"}
	p := newConfiguredIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/messages", "list the repo files")
	streamAnthropic(p, pctx)
	if fj.calls != 0 || invocationCount(pctx) != 0 {
		t.Fatalf("judge calls = %d, invocations = %d, want 0 and 0", fj.calls, invocationCount(pctx))
	}
}

func TestToolCalls_NoToolCalls(t *testing.T) {
	fj := &fakeJudge{verdict: "allow"}
	p := newToolCallsIBAC(t, fj)
	pctx := mainTurnPCtx("/v1/chat/completions", "hello")
	body := []byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	frame(p, pctx, body, true)
	if fj.calls != 0 || invocationCount(pctx) != 0 {
		t.Fatalf("judge calls = %d, invocations = %d, want 0 and 0", fj.calls, invocationCount(pctx))
	}
}
