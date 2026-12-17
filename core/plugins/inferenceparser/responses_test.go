package inferenceparser

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

func TestInferenceParser_ResponsesAPI_Request(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path: "/backend-api/codex/responses",
		Body: []byte(`{
			"model": "gpt-6-luna",
			"stream": true,
			"tool_choice": "auto",
			"input": [
				{
					"type": "additional_tools",
					"id": "at_1",
					"role": "developer",
					"tools": [
						{
							"type": "namespace",
							"name": "functions",
							"description": "",
							"tools": [
								{"type": "custom", "name": "exec", "description": "run code"},
								{"type": "function", "name": "wait", "description": "wait for output",
									"parameters": {"type": "object", "properties": {}}}
							]
						}
					]
				},
				{
					"type": "message",
					"id": "msg_1",
					"role": "developer",
					"content": [{"type": "input_text", "text": "You are Codex."}]
				},
				{
					"type": "message",
					"id": "msg_2",
					"role": "user",
					"content": [{"type": "input_text", "text": "reply with just the word hello"}]
				}
			]
		}`),
	}

	if action := p.OnRequest(context.Background(), pctx); action.Type != pipeline.Continue {
		t.Fatalf("expected Continue, got %v", action.Type)
	}
	ext := pctx.Extensions.Inference
	if ext == nil {
		t.Fatal("Extensions.Inference is nil — /backend-api/codex/responses not parsed")
	}
	if ext.Model != "gpt-6-luna" {
		t.Errorf("Model = %q, want gpt-6-luna", ext.Model)
	}
	if !ext.IsAction {
		t.Error("IsAction should be true for an inference request")
	}
	// Only "message" items become Messages — the "additional_tools" item is a
	// tool manifest, not a conversation turn.
	if len(ext.Messages) != 2 || ext.Messages[0].Role != "developer" || ext.Messages[1].Role != "user" {
		t.Fatalf("Messages = %+v, want [developer, user]", ext.Messages)
	}
	if ext.Messages[1].Content != "reply with just the word hello" {
		t.Errorf("user content = %q", ext.Messages[1].Content)
	}
	// "exec" has no parameters object (a custom code-exec tool) and is still
	// surfaced; "wait" carries a real schema.
	if len(ext.Tools) != 2 || ext.Tools[0].Name != "exec" || ext.Tools[1].Name != "wait" {
		t.Fatalf("Tools = %+v, want [exec, wait]", ext.Tools)
	}
	if ext.Tools[0].Parameters != "" {
		t.Errorf("exec Parameters = %q, want empty (no schema on the wire)", ext.Tools[0].Parameters)
	}
	if ext.Tools[1].Parameters == "" {
		t.Error("wait Parameters is empty, want its object schema")
	}
}

// Codex 0.177 sends no additional_tools item: its manifest is the request's top-level
// `tools` array, with flat "function" entries, "namespace" groups of them, and a
// nameless hosted "web_search". Trimmed from a captured Codex 0.177.4 request, plus a
// "custom" entry, which the public API documents.
func TestInferenceParser_ResponsesAPI_TopLevelTools(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path: "/v1/responses",
		Body: []byte(`{
			"model": "gpt-6.1-sol",
			"stream": true,
			"tool_choice": "auto",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]}
			],
			"tools": [
				{"type": "function", "name": "exec_command", "description": "Runs a command.", "strict": false,
					"parameters": {"type": "object", "properties": {"cmd": {"type": "string"}}, "required": ["cmd"]}},
				{"type": "namespace", "name": "goals", "description": "Goal tools.", "tools": [
					{"type": "function", "name": "create_goal", "description": "Creates a goal.", "strict": false,
						"parameters": {"type": "object", "properties": {}}},
					{"type": "function", "name": "get_goal", "description": "Gets the goal.", "strict": false,
						"parameters": {"type": "object", "properties": {}}}
				]},
				{"type": "custom", "name": "apply_patch", "description": "Applies a patch."},
				{"type": "web_search", "external_web_access": false}
			]
		}`),
	}

	p.OnRequest(context.Background(), pctx)
	ext := pctx.Extensions.Inference
	if ext == nil {
		t.Fatal("Extensions.Inference is nil — the request was not parsed")
	}
	want := []string{"exec_command", "create_goal", "get_goal", "apply_patch"}
	if got := toolNames(ext.Tools); !slices.Equal(got, want) {
		t.Fatalf("Tools = %v, want %v", got, want)
	}
	if ext.Tools[0].Description != "Runs a command." || ext.Tools[0].Parameters == "" {
		t.Errorf("exec_command = %+v, want its description and object schema", ext.Tools[0])
	}
	if ext.Tools[3].Parameters != "" {
		t.Errorf("apply_patch Parameters = %q, want empty (a custom tool has no schema)", ext.Tools[3].Parameters)
	}
}

// Each top-level `tools` entry is decoded on its own: one the parser cannot read is
// skipped, and the request and the other entries still parse.
func TestInferenceParser_ResponsesAPI_TopLevelToolsTolerateBadEntries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools string
		want  []string
	}{
		{"non-string name", `[{"type": "function", "name": 5}, {"type": "function", "name": "ok"}]`, []string{"ok"}},
		{"entry not an object", `["exec", {"type": "function", "name": "ok"}]`, []string{"ok"}},
		{"namespace tools not an array", `[{"type": "namespace", "name": "ns", "tools": 5}, {"type": "function", "name": "ok"}]`, []string{"ok"}},
		{"bad entry in a namespace", `[{"type": "namespace", "name": "ns", "tools": [{"name": 5}, {"name": "ok"}]}]`, []string{"ok"}},
		{"nameless entry in a namespace", `[{"type": "namespace", "name": "ns", "tools": [{"type": "function"}, {"name": "ok"}]}]`, []string{"ok"}},
		{"tools not an array", `{"type": "function", "name": "x"}`, nil},
		{"tools null", `null`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewInferenceParser()
			pctx := &pipeline.Context{
				Path: "/v1/responses",
				Body: []byte(`{"model": "m", "input": "hi", "tools": ` + tc.tools + `}`),
			}
			p.OnRequest(context.Background(), pctx)
			ext := pctx.Extensions.Inference
			if ext == nil {
				t.Fatal("Extensions.Inference is nil — one tools entry dropped the whole request")
			}
			if got := toolNames(ext.Tools); !slices.Equal(got, tc.want) {
				t.Errorf("Tools = %v, want %v", got, tc.want)
			}
		})
	}
}

// A request may carry an additional_tools item and a top-level `tools` array both. The
// item's tools come first, and a top-level tool of the same name is not listed again.
func TestInferenceParser_ResponsesAPI_TopLevelToolsAfterAdditionalTools(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path: "/backend-api/codex/responses",
		Body: []byte(`{
			"model": "m",
			"input": [
				{"type": "additional_tools", "tools": [{"type": "namespace", "name": "functions", "tools": [
					{"type": "function", "name": "shell", "description": "from the item"}
				]}]}
			],
			"tools": [
				{"type": "function", "name": "shell", "description": "from the top level"},
				{"type": "function", "name": "get_weather"}
			]
		}`),
	}
	p.OnRequest(context.Background(), pctx)
	ext := pctx.Extensions.Inference
	if ext == nil {
		t.Fatal("Extensions.Inference is nil")
	}
	if got, want := toolNames(ext.Tools), []string{"shell", "get_weather"}; !slices.Equal(got, want) {
		t.Fatalf("Tools = %v, want %v", got, want)
	}
	if ext.Tools[0].Description != "from the item" {
		t.Errorf("shell Description = %q, want the additional_tools item's", ext.Tools[0].Description)
	}
}

func toolNames(tools []model.InferenceTool) []string {
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

// A request whose path ends in "/responses" but whose body carries no input array is not
// an inference request — the same backstop core/parse/inference.parseOpenAIRequest and parseAnthropicRequest
// have for their own loose suffix match.
func TestInferenceParser_ResponsesAPI_NonInferenceBodyIgnored(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path: "/v1/responses",
		Body: []byte(`{"id": "resp_1", "status": "completed"}`),
	}
	p.OnRequest(context.Background(), pctx)
	if pctx.Extensions.Inference != nil {
		t.Errorf("Extensions.Inference = %+v, want nil for a body with no input array", pctx.Extensions.Inference)
	}
}

// Codex's real request arrives zstd-compressed. A corrupt or absent decompression step
// would leave json.Unmarshal failing on compressed bytes, so this pins decode-before-parse
// rather than relying on core/parse/inference's nil-on-bad-JSON fallback to mask it.
func TestInferenceParser_ResponsesAPI_ZstdCompressedRequest(t *testing.T) {
	plain := []byte(`{"model":"gpt-6-luna","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	compressed := enc.EncodeAll(plain, nil)
	if err := enc.Close(); err != nil {
		t.Fatalf("enc.Close: %v", err)
	}

	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path:    "/backend-api/codex/responses",
		Headers: http.Header{"Content-Encoding": []string{"zstd"}},
		Body:    compressed,
	}
	p.OnRequest(context.Background(), pctx)
	ext := pctx.Extensions.Inference
	if ext == nil {
		t.Fatal("Extensions.Inference is nil — zstd-compressed body was not decompressed before parsing")
	}
	if ext.Model != "gpt-6-luna" || len(ext.Messages) != 1 || ext.Messages[0].Content != "hi" {
		t.Errorf("ext = %+v, want model gpt-6-luna / one message \"hi\"", ext)
	}
}

// The real event sequence confirmed on live Codex traffic, sanitized to the "hello" fixture
// used throughout this capture. Usage figures match the real response.completed event:
// input_tokens=12862 (of which cached_tokens=11008), output_tokens=5, total_tokens=12867.
func TestInferenceParser_ResponsesAPI_StreamFoldsEvents(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/backend-api/codex/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", Stream: true, IsAction: true}

	frames := [][]byte{
		[]byte(`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`),
		[]byte(`{"type":"response.in_progress","response":{"id":"resp_1","status":"in_progress"}}`),
		[]byte(`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message"}}`),
		[]byte(`{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0}`),
		[]byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hello"}`),
		[]byte(`{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"hello"}`),
		[]byte(`{"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0}`),
		[]byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message"}}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{` +
			`"input_tokens":12862,"input_tokens_details":{"cached_tokens":11008,"cache_write_tokens":0},` +
			`"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":12867}}}`),
	}
	for _, f := range frames {
		if action := p.OnResponseFrame(context.Background(), pctx, f, false); action.Type != pipeline.Continue {
			t.Fatalf("frame action = %v, want Continue", action.Type)
		}
	}
	p.OnResponseFrame(context.Background(), pctx, nil, true)

	ext := pctx.Extensions.Inference
	if ext.Completion != "hello" {
		t.Errorf("Completion = %q, want hello", ext.Completion)
	}
	if ext.FinishReason != "completed" {
		t.Errorf("FinishReason = %q, want completed (the terminal event's own status)", ext.FinishReason)
	}
	// Input is reported MINUS the cached+cache-write subsets: 12862 - 11008 - 0 = 1854.
	if ext.InputTokens != 1854 {
		t.Errorf("InputTokens = %d, want 1854 (12862 - 11008 cached)", ext.InputTokens)
	}
	if ext.CacheReadTokens != 11008 {
		t.Errorf("CacheReadTokens = %d, want 11008", ext.CacheReadTokens)
	}
	if ext.CacheWriteTokens != 0 {
		t.Errorf("CacheWriteTokens = %d, want 0", ext.CacheWriteTokens)
	}
	if ext.OutputTokens != 5 {
		t.Errorf("OutputTokens = %d, want 5", ext.OutputTokens)
	}
	if ext.TotalTokens != 12867 {
		t.Errorf("TotalTokens = %d, want 12867 (the provider's own reported total)", ext.TotalTokens)
	}
}

// Codex's response arrives as real SSE wire bytes delivered whole on the terminal call
// (the buffered-fallback shape, same as any other listener-buffered SSE body) but under
// Content-Type: application/json rather than text/event-stream — the mislabeling
// confirmed on live traffic. settle.IsEventStream(pctx) reads that (wrong) header and
// says no; inference.CarriesSSEFraming(frame) reads the actual bytes and says yes. This pins that
// the fallback engages: parsing must not silently fail just because the header lied.
func TestInferenceParser_ResponsesAPI_BufferedFallback_MislabeledContentType(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/backend-api/codex/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", Stream: true, IsAction: true}
	// The listener clones the real (wrong) response header onto pctx before dispatch.
	pctx.ResponseHeaders = http.Header{"Content-Type": []string{"application/json"}}

	var body bytes.Buffer
	for _, line := range []string{
		`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n",
		`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"status":"completed",` +
			`"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}` + "\n\n",
	} {
		body.WriteString(line)
	}

	p.OnResponseFrame(context.Background(), pctx, body.Bytes(), true)

	ext := pctx.Extensions.Inference
	if ext.Completion != "hello" {
		t.Errorf("Completion = %q, want hello — inference.CarriesSSEFraming fallback did not engage", ext.Completion)
	}
	if ext.TotalTokens != 11 {
		t.Errorf("TotalTokens = %d, want 11", ext.TotalTokens)
	}
}

// A non-streaming (stream:false) Responses API reply, delivered as one plain JSON object
// — not SSE at all. Modeled from the published schema; not exercised by live Codex traffic
// (which always sends stream:true), so this only pins the shape this parser expects.
func TestInferenceParser_ResponsesAPI_NonStreamingResponse(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/v1/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", IsAction: true}

	body := []byte(`{
		"status": "completed",
		"output": [{"content": [{"type": "output_text", "text": "hello"}]}],
		"usage": {"input_tokens": 10, "output_tokens": 1, "total_tokens": 11}
	}`)
	p.OnResponseFrame(context.Background(), pctx, body, true)

	ext := pctx.Extensions.Inference
	if ext.Completion != "hello" {
		t.Errorf("Completion = %q, want hello", ext.Completion)
	}
	if ext.FinishReason != "completed" {
		t.Errorf("FinishReason = %q, want completed", ext.FinishReason)
	}
	if ext.TotalTokens != 11 {
		t.Errorf("TotalTokens = %d, want 11", ext.TotalTokens)
	}
}

// Codex always sends `input` as an array, but the published schema also allows a bare
// string as a shorthand for one user message — the common one-shot usage shown in
// OpenAI's own docs. Pins that this shorthand still produces telemetry instead of
// silently returning nil.
func TestInferenceParser_ResponsesAPI_StringInput(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path: "/v1/responses",
		Body: []byte(`{"model": "gpt-6-luna", "input": "Tell me a joke"}`),
	}
	p.OnRequest(context.Background(), pctx)
	ext := pctx.Extensions.Inference
	if ext == nil {
		t.Fatal("Extensions.Inference is nil — a string-valued input must still parse")
	}
	if len(ext.Messages) != 1 || ext.Messages[0].Role != "user" || ext.Messages[0].Content != "Tell me a joke" {
		t.Errorf("Messages = %+v, want one user message \"Tell me a joke\"", ext.Messages)
	}
}

// zstd.NewReader defaults to a 64 GiB decoded-size limit — far beyond the 32 MiB wire-size
// cap the listener already enforces for the compressed body. Pins that a payload
// decompressing past parsercommon.MaxDecodedRequestSize is rejected (treated as unreadable, same as any
// other body this parser can't use) rather than allowed to grow unbounded.
func TestInferenceParser_ResponsesAPI_ZstdDecodeSizeCapped(t *testing.T) {
	// A single repeated byte compresses to a tiny fraction of its decoded size, which is
	// exactly the "small wire body, huge decoded body" shape the cap defends against.
	huge := bytes.Repeat([]byte("a"), parsercommon.MaxDecodedRequestSize+1)
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	compressed := enc.EncodeAll(huge, nil)
	if err := enc.Close(); err != nil {
		t.Fatalf("enc.Close: %v", err)
	}
	t.Logf("huge body: %d bytes decoded, %d bytes compressed", len(huge), len(compressed))

	out := parsercommon.DecodeRequestBody(http.Header{"Content-Encoding": []string{"zstd"}}, compressed)
	if len(out) == len(huge) {
		t.Fatal("decompression succeeded past parsercommon.MaxDecodedRequestSize — the cap did not apply")
	}
	// Rejected decompression falls back to the original (still-compressed) bytes per
	// parsercommon.DecodeRequestBody's documented contract.
	if !bytes.Equal(out, compressed) {
		t.Error("expected the original compressed bytes back when the decoded size cap is exceeded")
	}
}

// response.incomplete and response.failed are documented terminal events, distinct from
// response.completed, that this parser must also fold usage/status from — a request that
// hits a token limit or fails outright must not silently report zero usage just because
// our one live sample happened to end cleanly.
func TestInferenceParser_ResponsesAPI_IncompleteEventFoldsUsage(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/backend-api/codex/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", Stream: true, IsAction: true}

	frames := [][]byte{
		[]byte(`{"type":"response.output_text.delta","delta":"partial"}`),
		[]byte(`{"type":"response.incomplete","response":{"status":"incomplete",` +
			`"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}`),
	}
	for _, f := range frames {
		p.OnResponseFrame(context.Background(), pctx, f, false)
	}
	p.OnResponseFrame(context.Background(), pctx, nil, true)

	ext := pctx.Extensions.Inference
	if ext.Completion != "partial" {
		t.Errorf("Completion = %q, want partial", ext.Completion)
	}
	if ext.FinishReason != "incomplete" {
		t.Errorf("FinishReason = %q, want incomplete", ext.FinishReason)
	}
	if ext.TotalTokens != 11 {
		t.Errorf("TotalTokens = %d, want 11 — usage on response.incomplete must still be folded", ext.TotalTokens)
	}
}

// Confirmed on a live Codex turn that ran its `exec` tool: the completed call_id, name,
// and input arrive whole on a single response.output_item.done event for an item of type
// "custom_tool_call" — no incremental assembly needed, unlike Anthropic's tool_use blocks,
// which split id/name and arguments across separate events.
func TestInferenceParser_ResponsesAPI_StreamFoldsCustomToolCall(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/backend-api/codex/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", Stream: true, IsAction: true}

	frames := [][]byte{
		[]byte(`{"type":"response.output_text.delta","delta":"I'll inspect the directory."}`),
		[]byte(`{"type":"response.output_item.done","item":{"type":"custom_tool_call",` +
			`"call_id":"call_700a03208f0f45d595453da88151178d","name":"exec",` +
			`"input":"const r = await tools.exec_command({cmd:\"ls\"});\ntext(r.output);\n",` +
			`"status":"completed"}}`),
		[]byte(`{"type":"response.completed","response":{"status":"completed",` +
			`"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}`),
	}
	for _, f := range frames {
		p.OnResponseFrame(context.Background(), pctx, f, false)
	}
	p.OnResponseFrame(context.Background(), pctx, nil, true)

	ext := pctx.Extensions.Inference
	if ext.Completion != "I'll inspect the directory." {
		t.Errorf("Completion = %q", ext.Completion)
	}
	if len(ext.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %+v, want exactly 1", ext.ToolCalls)
	}
	tc := ext.ToolCalls[0]
	if tc.ID != "call_700a03208f0f45d595453da88151178d" || tc.Name != "exec" {
		t.Errorf("ToolCalls[0] = %+v, want id=call_700a03208f0f45d595453da88151178d name=exec", tc)
	}
	if !strings.Contains(tc.Arguments, "exec_command") {
		t.Errorf("Arguments = %q, want it to contain the exec_command call", tc.Arguments)
	}
}

// function_call is NOT confirmed on live traffic — Codex's one real tool call used the
// custom_tool_call shape instead (see the test above). This pins our handling of the
// documented function_call shape so a regression here is caught even without a live
// sample to catch it; see responsesOutputItem's doc comment for the caveat.
func TestInferenceParser_ResponsesAPI_StreamFoldsFunctionCall(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/v1/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", Stream: true, IsAction: true}

	frames := [][]byte{
		[]byte(`{"type":"response.output_item.done","item":{"type":"function_call",` +
			`"call_id":"call_abc","name":"get_weather","arguments":"{\"city\":\"NYC\"}"}}`),
		[]byte(`{"type":"response.completed","response":{"status":"completed"}}`),
	}
	for _, f := range frames {
		p.OnResponseFrame(context.Background(), pctx, f, false)
	}
	p.OnResponseFrame(context.Background(), pctx, nil, true)

	ext := pctx.Extensions.Inference
	if len(ext.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %+v, want exactly 1", ext.ToolCalls)
	}
	if ext.ToolCalls[0].Name != "get_weather" || ext.ToolCalls[0].Arguments != `{"city":"NYC"}` {
		t.Errorf("ToolCalls[0] = %+v, want name=get_weather arguments={\"city\":\"NYC\"}", ext.ToolCalls[0])
	}
}

// The non-streaming path reads output_item entries whole too, same as the streaming
// path's response.output_item.done — this pins that core/parse/inference.parseResponsesJSON extracts both the
// text and the tool call from the same output array.
func TestInferenceParser_ResponsesAPI_NonStreamingToolCall(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/v1/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", IsAction: true}

	body := []byte(`{
		"status": "completed",
		"output": [
			{"type": "message", "content": [{"type": "output_text", "text": "checking"}]},
			{"type": "custom_tool_call", "call_id": "call_1", "name": "exec", "input": "ls"}
		],
		"usage": {"input_tokens": 10, "output_tokens": 1, "total_tokens": 11}
	}`)
	p.OnResponseFrame(context.Background(), pctx, body, true)

	ext := pctx.Extensions.Inference
	if ext.Completion != "checking" {
		t.Errorf("Completion = %q, want checking", ext.Completion)
	}
	if len(ext.ToolCalls) != 1 || ext.ToolCalls[0].Name != "exec" || ext.ToolCalls[0].Arguments != "ls" {
		t.Errorf("ToolCalls = %+v, want one call: exec(ls)", ext.ToolCalls)
	}
}

// TestInferenceParser_ResponsesRequest_ToolResults pins what a Codex turn looks like
// after tools ran: the function_call/function_call_output round-trip, sent back as input
// items on the next request. Each function_call_output becomes one ToolResults entry,
// keyed by its call_id; the conversation text (Messages) is untouched, same as the
// Anthropic dialect keeps tool output out of Content.
func TestInferenceParser_ResponsesRequest_ToolResults(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path: "/backend-api/codex/responses",
		Body: []byte(`{
			"model": "gpt-6-luna",
			"stream": true,
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "list the files"}]},
				{"type": "function_call", "call_id": "call_1", "name": "shell", "arguments": "{\"command\":[\"ls\"]}"},
				{"type": "function_call_output", "call_id": "call_1", "output": "file_a\nfile_b"},
				{"type": "function_call_output", "call_id": "call_2", "output": ""},
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "thanks"}]}
			]
		}`),
	}
	p.OnRequest(context.Background(), pctx)

	ext := pctx.Extensions.Inference
	if ext == nil {
		t.Fatal("Extensions.Inference is nil")
	}
	want := []pipeline.InferenceToolResult{
		{ToolUseID: "call_1", Content: "file_a\nfile_b"},
		{ToolUseID: "call_2", Content: ""},
	}
	if len(ext.ToolResults) != len(want) {
		t.Fatalf("ToolResults = %+v, want %+v", ext.ToolResults, want)
	}
	for i := range want {
		if ext.ToolResults[i] != want[i] {
			t.Errorf("ToolResults[%d] = %+v, want %+v", i, ext.ToolResults[i], want[i])
		}
	}
	// The conversation keeps only its messages: the call and its output are not text
	// turns, and tool output must not reach Messages any more than it does on the
	// Anthropic dialect.
	if len(ext.Messages) != 2 {
		t.Fatalf("Messages = %+v, want the two user messages only", ext.Messages)
	}
	if ext.Messages[0].Content != "list the files" || ext.Messages[1].Content != "thanks" {
		t.Errorf("Messages = %+v, want conversation text unchanged", ext.Messages)
	}
}

// Codex declares its tools as custom (freeform) tools, so its tool results arrive as
// custom_tool_call_output items, with the output as a list of input_text parts. They
// are read the same way as function_call_output. The body is trimmed from a captured
// Codex 0.167 request.
func TestInferenceParser_ResponsesRequest_CustomToolResults(t *testing.T) {
	p := NewInferenceParser()
	pctx := &pipeline.Context{
		Path: "/backend-api/codex/responses",
		Body: []byte(`{"model":"gpt-5","input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"print a.txt"}]},
			{"type":"custom_tool_call","call_id":"call_x","name":"exec","input":"const r = await tools.exec_command({cmd:\"cat a.txt\"});\ntext(r.output);\n"},
			{"type":"custom_tool_call_output","call_id":"call_x","output":[
				{"type":"input_text","text":"Script completed\nOutput:\n"},
				{"type":"input_text","text":"hello\n"}]}
		]}`),
	}
	p.OnRequest(context.Background(), pctx)

	ext := pctx.Extensions.Inference
	if ext == nil {
		t.Fatal("Extensions.Inference is nil")
	}
	want := pipeline.InferenceToolResult{ToolUseID: "call_x", Content: "Script completed\nOutput:\n\nhello\n"}
	if len(ext.ToolResults) != 1 || ext.ToolResults[0] != want {
		t.Fatalf("ToolResults = %+v, want [%+v]", ext.ToolResults, want)
	}
	if len(ext.Messages) != 1 || ext.Messages[0].Content != "print a.txt" {
		t.Errorf("Messages = %+v, want the user message only", ext.Messages)
	}
}

// runResponsesFrames feeds frames through OnResponseFrame as a live listener would and
// returns the extension once the stream has ended.
func runResponsesFrames(t *testing.T, frames ...string) (*pipeline.Context, *pipeline.InferenceExtension) {
	t.Helper()
	p := NewInferenceParser()
	pctx := &pipeline.Context{Path: "/v1/responses"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-6-luna", Stream: true, IsAction: true}
	for _, f := range frames {
		p.OnResponseFrame(context.Background(), pctx, []byte(f), false)
	}
	p.OnResponseFrame(context.Background(), pctx, nil, true)
	return pctx, pctx.Extensions.Inference
}

// A tool call announced on response.output_item.added whose output_item.done never
// arrives — a turn cancelled in that window — is kept, as the Anthropic dialect keeps a
// tool_use block cut mid-arguments. A call that does complete is still one call.
func TestInferenceParser_ResponsesAPI_StreamToolCallShapes(t *testing.T) {
	const added = `{"type":"response.output_item.added","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_1","name":"exec","input":""}}`
	for _, tc := range []struct {
		name     string
		frames   []string
		wantArgs string
	}{
		{"added then done, once", []string{
			added,
			`{"type":"response.output_item.done","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_1","name":"exec","input":"const r = await","status":"incomplete"}}`,
			`{"type":"response.incomplete","response":{"status":"incomplete"}}`,
		}, "const r = await"},
		{"added only, stream cut", []string{added}, ""},
		{"done only, no added", []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_1","name":"exec","input":"const r = await"}}`,
		}, "const r = await"},
		{"added repeated after deltas, stream cut", []string{
			added,
			`{"type":"response.custom_tool_call_input.delta","item_id":"ctc_1","output_index":0,"delta":"const r = await"}`,
			added,
		}, "const r = await"},
		{"added twice, no ids, same call_id", []string{
			`{"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":""}}`,
			`{"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":""}}`,
		}, ""},
		{"no id or index on either event", []string{
			`{"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":""}}`,
			`{"type":"response.output_item.done","item":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":"const r = await"}}`,
		}, "const r = await"},
		{"id only on done", []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":""}}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_1","name":"exec","input":"const r = await"}}`,
		}, "const r = await"},
		{"added then input deltas, stream cut", []string{
			added,
			`{"type":"response.custom_tool_call_input.delta","item_id":"ctc_1","output_index":0,"delta":"const r = "}`,
			`{"type":"response.custom_tool_call_input.delta","item_id":"ctc_1","output_index":0,"delta":"await"}`,
		}, "const r = await"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pctx, ext := runResponsesFrames(t, tc.frames...)
			if len(ext.ToolCalls) != 1 {
				t.Fatalf("ToolCalls = %+v, want exactly 1", ext.ToolCalls)
			}
			got := ext.ToolCalls[0]
			if got.ID != "call_1" || got.Name != "exec" || got.Arguments != tc.wantArgs {
				t.Errorf("ToolCalls[0] = %+v, want call_1 exec %q", got, tc.wantArgs)
			}
			inv := pctx.Extensions.Invocations.Inbound
			if rec := inv[len(inv)-1]; rec.Action != pipeline.ActionObserve {
				t.Errorf("action = %s/%s, want observe: a captured tool call is a response body", rec.Action, rec.Reason)
			}
		})
	}
}

// Parallel calls are told apart by item id, so one completing does not overwrite another
// still open, and a done restates its own call rather than adding a second.
func TestInferenceParser_ResponsesAPI_StreamParallelToolCalls(t *testing.T) {
	_, ext := runResponsesFrames(t,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"get_weather","arguments":""}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_b","type":"function_call","call_id":"call_b","name":"get_time","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_b","output_index":1,"delta":"{\"tz\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"{\"city\":\"NYC\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_a","type":"function_call","call_id":"call_a","name":"get_weather","arguments":"{\"city\":\"NYC\"}"}}`,
	)
	if len(ext.ToolCalls) != 2 {
		t.Fatalf("ToolCalls = %+v, want 2", ext.ToolCalls)
	}
	if a := ext.ToolCalls[0]; a.ID != "call_a" || a.Arguments != `{"city":"NYC"}` {
		t.Errorf("ToolCalls[0] = %+v, want call_a with its whole arguments, once", a)
	}
	if b := ext.ToolCalls[1]; b.ID != "call_b" || b.Arguments != `{"tz":` {
		t.Errorf("ToolCalls[1] = %+v, want call_b as the stream left it", b)
	}
}
