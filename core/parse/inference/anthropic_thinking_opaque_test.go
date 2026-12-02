package inference

import (
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/model"
)

// The response parser must keep each thinking block's opaque string on
// ResponseThinking.Opaques, so the accounting host can record its token count and the accountant
// can price the block at that count when the client sends it back (#2280 item 4). A "thinking"
// block's opaque is its signature; a "redacted_thinking" block's is its data. The JSON string is
// kept as decoded, the same form accountant.OpaqueKey reads from a later request.

func TestAnthropicJSON_KeepsThinkingOpaques(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte(`{
		"content": [
			{"type":"thinking","thinking":"let me think","signature":"SIG-ONE"},
			{"type":"redacted_thinking","data":"REDACTED-DATA"},
			{"type":"text","text":"ok"}
		],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":5,"output_tokens":9,"output_tokens_details":{"thinking_tokens":7}}
	}`)
	parseAnthropicJSON(body, ext)

	if ext.ResponseThinking == nil {
		t.Fatal("ResponseThinking is nil, want two blocks")
	}
	want := []string{"SIG-ONE", "REDACTED-DATA"}
	got := ext.ResponseThinking.Opaques
	if len(got) != len(want) {
		t.Fatalf("Opaques = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Opaques[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// ReasoningTokens is already filled from thinking_tokens (step 2, already worked).
	if ext.ReasoningTokens != 7 {
		t.Errorf("ReasoningTokens = %d, want 7", ext.ReasoningTokens)
	}
}

// A response with no thinking block keeps no opaque, and ResponseThinking stays nil.
func TestAnthropicJSON_NoThinkingNoOpaques(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	parseAnthropicJSON([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`), ext)
	if ext.ResponseThinking != nil {
		t.Fatalf("ResponseThinking = %+v, want nil", ext.ResponseThinking)
	}
}

// Streaming: a thinking block's signature arrives as signature_delta fragments keyed by the
// block's content index; the parser must concatenate them in order into one opaque string. A
// redacted_thinking block's data arrives whole on content_block_start.
func TestAnthropicSSE_KeepsThinkingOpaques(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte("" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"reason\"}}\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"SIG-\"}}\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"PART2\"}}\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\"REDACTED\"}}\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":12,\"output_tokens_details\":{\"thinking_tokens\":4}}}\n")
	parseAnthropicSSE(body, ext)

	if ext.ResponseThinking == nil {
		t.Fatal("ResponseThinking is nil, want two blocks")
	}
	want := []string{"SIG-PART2", "REDACTED"}
	got := ext.ResponseThinking.Opaques
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("Opaques = %v, want %v", got, want)
	}
}
