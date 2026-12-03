package inference

import (
	"fmt"
	"testing"

	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/rossoctl/cortex/core/model"
)

// checkSplit surfaces every split field in one error message so a
// mismatched counter is obvious.
func checkSplit(t *testing.T, ext *model.InferenceExtension, want model.InferenceExtension) {
	t.Helper()
	got := fmt.Sprintf("input=%d cache_read=%d cache_write=%d cache_write_1h=%d output=%d reasoning=%d prompt=%d completion=%d total=%d",
		ext.InputTokens, ext.CacheReadTokens, ext.CacheWriteTokens, ext.CacheWrite1hTokens, ext.OutputTokens, ext.ReasoningTokens,
		ext.PromptTokens, ext.CompletionTokens, ext.TotalTokens)
	expected := fmt.Sprintf("input=%d cache_read=%d cache_write=%d cache_write_1h=%d output=%d reasoning=%d prompt=%d completion=%d total=%d",
		want.InputTokens, want.CacheReadTokens, want.CacheWriteTokens, want.CacheWrite1hTokens, want.OutputTokens, want.ReasoningTokens,
		want.PromptTokens, want.CompletionTokens, want.TotalTokens)
	if got != expected {
		t.Errorf("split token counters mismatch\n got: %s\nwant: %s", got, expected)
	}
}

// TestAnthropic_ParsesCacheWrite1h: cache_creation_input_tokens is the TOTAL write
// (5m + 1h); cache_creation.ephemeral_1h_input_tokens is the 1h SUBSET of it, never
// an addition.
func TestAnthropic_ParsesCacheWrite1h(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-sonnet-4-5"}
	body := []byte(`{
		"content": [{"type": "text", "text": "ok"}],
		"stop_reason": "end_turn",
		"usage": {
			"input_tokens": 50,
			"cache_creation_input_tokens": 1000,
			"cache_creation": {
				"ephemeral_5m_input_tokens": 400,
				"ephemeral_1h_input_tokens": 600
			},
			"cache_read_input_tokens": 200,
			"output_tokens": 25
		}
	}`)
	parseAnthropicJSON(body, ext)

	if ext.CacheWriteTokens != 1000 {
		t.Errorf("CacheWriteTokens = %d, want 1000 (the total, not the 5m-only part)", ext.CacheWriteTokens)
	}
	if ext.CacheWrite1hTokens != 600 {
		t.Errorf("CacheWrite1hTokens = %d, want 600", ext.CacheWrite1hTokens)
	}
}

// An off-shape usage.cache_creation must not fail the usage decode. The breakdown is
// optional, and a relay or shim may serialize it differently. A typed field would
// zero every count on these bodies. A breakdown that cannot be read means "no 1h
// writes".
func TestAnthropic_OffShapeCacheCreationKeepsUsage(t *testing.T) {
	cases := []struct {
		raw    string
		want1h int
	}{
		{`null`, 0},
		{`{"ephemeral_1h_input_tokens":60}`, 60},
		{`{"ephemeral_1h_input_tokens":60.0}`, 60},
		// Any JSON number with no fraction counts, not only a decimal literal.
		{`{"ephemeral_1h_input_tokens":6e1}`, 60},
		{`{"ephemeral_1h_input_tokens":60.5}`, 0},
		{`{"ephemeral_1h_input_tokens":-1}`, 0},
		{`{"ephemeral_1h_input_tokens":"60"}`, 0},
		// The inner key match is exact, unlike the outer usage struct's case-insensitive decode.
		{`{"Ephemeral_1h_input_tokens":60}`, 0},
		// A duplicate key: gjson.Get returns the first occurrence, as verified against the
		// actual library rather than assumed.
		{`{"ephemeral_1h_input_tokens":60,"ephemeral_1h_input_tokens":7}`, 60},
		{`0`, 0},
		{`[]`, 0},
		{`"x"`, 0},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			usage := `{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":100,"cache_read_input_tokens":20,"cache_creation":` + c.raw + `}`
			ext := &model.InferenceExtension{Model: "claude-sonnet-4-5"}
			parseAnthropicJSON([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":`+usage+`}`), ext)
			checkSplit(t, ext, model.InferenceExtension{
				InputTokens: 10, CacheReadTokens: 20, CacheWriteTokens: 100, CacheWrite1hTokens: c.want1h,
				OutputTokens: 5, PromptTokens: 130, CompletionTokens: 5, TotalTokens: 135,
			})

			sse := &model.InferenceExtension{Model: "claude-sonnet-4-5"}
			parseAnthropicSSE([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":"+usage+"}}\n"+
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n"), sse)
			if sse.InputTokens != 10 || sse.CacheWriteTokens != 100 || sse.CacheReadTokens != 20 || sse.CacheWrite1hTokens != c.want1h {
				t.Errorf("SSE: input=%d cache_write=%d cache_read=%d cache_write_1h=%d, want 10/100/20/%d",
					sse.InputTokens, sse.CacheWriteTokens, sse.CacheReadTokens, sse.CacheWrite1hTokens, c.want1h)
			}
		})
	}
}

// Non-streaming Anthropic response with both cache_read and cache_write.
func TestSplitTokens_AnthropicJSON(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte(`{
		"content": [{"type": "text", "text": "ok"}],
		"stop_reason": "end_turn",
		"usage": {
			"input_tokens": 50,
			"cache_creation_input_tokens": 100,
			"cache_read_input_tokens": 200,
			"output_tokens": 25
		}
	}`)
	parseAnthropicJSON(body, ext)

	checkSplit(t, ext, model.InferenceExtension{
		InputTokens:      50,
		CacheReadTokens:  200,
		CacheWriteTokens: 100,
		OutputTokens:     25,
		ReasoningTokens:  0,
		PromptTokens:     350, // 50 + 200 + 100
		CompletionTokens: 25,
		TotalTokens:      375,
	})
}

// Non-beta SSE: prompt counts on message_start, output on message_delta.
func TestSplitTokens_AnthropicSSE_NonBeta(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":40,\"cache_creation_input_tokens\":10,\"cache_read_input_tokens\":30,\"output_tokens\":0}}}\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":12}}\n")
	parseAnthropicSSE(body, ext)

	checkSplit(t, ext, model.InferenceExtension{
		InputTokens:      40,
		CacheReadTokens:  30,
		CacheWriteTokens: 10,
		OutputTokens:     12,
		ReasoningTokens:  0,
		PromptTokens:     80,
		CompletionTokens: 12,
		TotalTokens:      92,
	})
}

// ?beta=true SSE: message_start carries only input_tokens; cache counts
// arrive on message_delta. Exercises mergeAnthropicUsageMaxSeen.
func TestSplitTokens_AnthropicSSE_Beta(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9,\"output_tokens\":0}}}\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":9,\"cache_creation_input_tokens\":1234,\"cache_read_input_tokens\":32529,\"output_tokens\":399}}\n")
	parseAnthropicSSE(body, ext)

	checkSplit(t, ext, model.InferenceExtension{
		InputTokens:      9,
		CacheReadTokens:  32529,
		CacheWriteTokens: 1234,
		OutputTokens:     399,
		ReasoningTokens:  0,
		PromptTokens:     33772,
		CompletionTokens: 399,
		TotalTokens:      34171,
	})
}

// A LiteLLM gateway streaming an Anthropic-shaped response has been seen to put the
// TOTAL prompt in message_start (input_tokens only, no cache fields) and the true split
// in message_delta (a smaller input_tokens, plus cache_read/cache_creation). Taking the
// field-by-field max() across the two events double-counted the cache read on top of
// the already-inclusive total (cortex#2253). The fix takes the whole input-side tier
// set from the last event that reports input_tokens at all.
func TestSplitTokens_AnthropicSSE_LiteLLMGatewayTotalThenSplit(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7373,\"output_tokens\":0}}}\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":717,\"cache_read_input_tokens\":6656,\"output_tokens\":12}}\n")
	parseAnthropicSSE(body, ext)

	checkSplit(t, ext, model.InferenceExtension{
		InputTokens:      717,
		CacheReadTokens:  6656,
		CacheWriteTokens: 0,
		OutputTokens:     12,
		PromptTokens:     7373,
		CompletionTokens: 12,
		TotalTokens:      7385,
	})
}

// A message_delta usage block that omits input_tokens entirely (not a reported zero)
// must not clear an earlier event's input-side tiers via
// mergeAnthropicUsageMaxSeen's replacement rule.
func TestSplitTokens_AnthropicSSE_DeltaOmitsInputTokens(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":100,\"cache_read_input_tokens\":20,\"output_tokens\":0}}}\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n")
	parseAnthropicSSE(body, ext)

	checkSplit(t, ext, model.InferenceExtension{
		InputTokens:      10,
		CacheReadTokens:  20,
		CacheWriteTokens: 100,
		OutputTokens:     5,
		PromptTokens:     130,
		CompletionTokens: 5,
		TotalTokens:      135,
	})
}

// OpenAI JSON: inclusive-prompt normalization (Input = prompt - cached)
// and reasoning pulled from completion_tokens_details.
func TestSplitTokens_OpenAIJSON(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o"}
	body := []byte(`{
		"choices": [{"message": {"role": "assistant", "content": "hi"}, "finish_reason": "stop"}],
		"usage": {
			"prompt_tokens": 1500,
			"completion_tokens": 400,
			"total_tokens": 1900,
			"prompt_tokens_details": {"cached_tokens": 200},
			"completion_tokens_details": {"reasoning_tokens": 50}
		}
	}`)
	parseInferenceJSON(body, ext)

	checkSplit(t, ext, model.InferenceExtension{
		InputTokens:      1300,
		CacheReadTokens:  200,
		CacheWriteTokens: 0,
		OutputTokens:     400,
		ReasoningTokens:  50,
		PromptTokens:     1500,
		CompletionTokens: 400,
		TotalTokens:      1900,
	})
}

// Gateway reports only total_tokens (prompt/completion zero): the wire
// total must be preserved rather than recomputed as 0 from the sub-fields.
func TestSplitTokens_OpenAIJSON_PreservesReportedTotal(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":950}
	}`), ext)

	if ext.TotalTokens != 950 {
		t.Errorf("TotalTokens = %d, want 950 (reported total preserved)", ext.TotalTokens)
	}
}

// prompt_tokens/completion_tokens keys absent (not zero): both bits
// must stay cleared. Contrast with PreservesReportedTotal, where the
// keys are present with value 0 and the bits stay set.
func TestPresentKinds_OpenAI_TotalOnly(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{"total_tokens":950}
	}`), ext)

	if ext.PresentKinds&uint8(parsercommon.KindInput) != 0 {
		t.Errorf("KindInput set, want cleared (prompt_tokens absent from wire)")
	}
	if ext.PresentKinds&uint8(parsercommon.KindOutput) != 0 {
		t.Errorf("KindOutput set, want cleared (completion_tokens absent from wire)")
	}
	if ext.TotalTokens != 950 {
		t.Errorf("TotalTokens = %d, want 950", ext.TotalTokens)
	}
}

// Malformed OpenAI response where cached_tokens > prompt_tokens must
// clamp InputTokens to 0, not go negative.
func TestSplitTokens_OpenAIJSON_ClampNegativeInput(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o"}
	body := []byte(`{
		"choices": [{"message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
		"usage": {
			"prompt_tokens": 100,
			"completion_tokens": 20,
			"total_tokens": 120,
			"prompt_tokens_details": {"cached_tokens": 250}
		}
	}`)
	parseInferenceJSON(body, ext)

	if ext.InputTokens != 0 {
		t.Errorf("InputTokens = %d, want 0 (clamped)", ext.InputTokens)
	}
	if ext.CacheReadTokens != 250 {
		t.Errorf("CacheReadTokens = %d, want 250", ext.CacheReadTokens)
	}
}

// TestSplitTokens_OpenAISSE covers the OpenAI streaming shape with
// stream_options.include_usage — the usage block arrives on the final
// chunk and must map onto the neutral shape via the same normalization
// as the JSON path.
func TestSplitTokens_OpenAISSE(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o", Stream: true}
	body := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":150,\"total_tokens\":950,\"prompt_tokens_details\":{\"cached_tokens\":600},\"completion_tokens_details\":{\"reasoning_tokens\":25}}}\n" +
		"data: [DONE]\n")
	parseInferenceSSE(body, ext)

	checkSplit(t, ext, model.InferenceExtension{
		InputTokens:      200,
		CacheReadTokens:  600,
		CacheWriteTokens: 0,
		OutputTokens:     150,
		ReasoningTokens:  25,
		PromptTokens:     800,
		CompletionTokens: 150,
		TotalTokens:      950,
	})
}

// OpenAI response without the optional _details blocks: only Input
// and Output are on the wire, so no cache-read or reasoning bit is set.
func TestPresentKinds_OpenAI_NoDetailsBlocks(t *testing.T) {
	ext := &model.InferenceExtension{Model: "llama3.1"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}
	}`), ext)

	want := uint8(parsercommon.KindInput | parsercommon.KindOutput)
	if ext.PresentKinds != want {
		t.Errorf("PresentKinds = %b, want %b (Input|Output only)", ext.PresentKinds, want)
	}
}

// _details blocks present but zero: bits set ("reported zero"), not
// absent — the distinction from the previous test.
func TestPresentKinds_OpenAI_WithDetailsBlocks(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{
			"prompt_tokens":12,"completion_tokens":3,"total_tokens":15,
			"prompt_tokens_details":{"cached_tokens":0},
			"completion_tokens_details":{"reasoning_tokens":0}
		}
	}`), ext)

	want := uint8(parsercommon.KindInput | parsercommon.KindOutput | parsercommon.KindCacheRead | parsercommon.KindReasoning)
	if ext.PresentKinds != want {
		t.Errorf("PresentKinds = %b, want %b (all four)", ext.PresentKinds, want)
	}
}

// No usage block on the wire: PresentKinds must stay 0 so the
// log renders -1 (not exposed) rather than 0 (reported zero).
func TestPresentKinds_OpenAI_NoUsageBlock(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]
	}`), ext)

	if ext.PresentKinds != 0 {
		t.Errorf("PresentKinds = %b, want 0", ext.PresentKinds)
	}
}

// Anthropic response: Input/CacheRead/CacheWrite/Output always
// present (Messages API emits all four); Reasoning never present.
func TestPresentKinds_Anthropic(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-haiku-4-5"}
	parseAnthropicJSON([]byte(`{
		"content":[{"type":"text","text":"ok"}],
		"stop_reason":"end_turn",
		"usage":{
			"input_tokens":8,"output_tokens":2,
			"cache_creation_input_tokens":0,"cache_read_input_tokens":0
		}
	}`), ext)

	want := uint8(parsercommon.KindInput | parsercommon.KindCacheRead | parsercommon.KindCacheWrite | parsercommon.KindOutput)
	if ext.PresentKinds != want {
		t.Errorf("PresentKinds = %b, want %b (four kinds, reasoning absent)", ext.PresentKinds, want)
	}
}

// Anthropic non-streaming response WITHOUT the cache_* fields on the wire:
// only Input and Output bits should be set.
func TestPresentKinds_Anthropic_NoCacheFields(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-haiku-4-5"}
	parseAnthropicJSON([]byte(`{
		"content":[{"type":"text","text":"ok"}],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":8,"output_tokens":2}
	}`), ext)

	want := uint8(parsercommon.KindInput | parsercommon.KindOutput)
	if ext.PresentKinds != want {
		t.Errorf("PresentKinds = %b, want %b (Input|Output only)", ext.PresentKinds, want)
	}
}

// Anthropic ?beta=true SSE interrupted after message_start: no cache fields
// ever land on the wire, so their bits must stay cleared.
func TestPresentKinds_AnthropicSSE_Beta_MessageStartOnly(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9,\"output_tokens\":0}}}\n")
	parseAnthropicSSE(body, ext)

	want := uint8(parsercommon.KindInput | parsercommon.KindOutput)
	if ext.PresentKinds != want {
		t.Errorf("PresentKinds = %b, want %b (no cache fields observed)", ext.PresentKinds, want)
	}
}

// OpenAI streaming: usage is cumulative, so state.usage is replaced on
// each usage-bearing chunk. A later chunk that omits _details must
// therefore drop CacheRead — this pins that behavior against a future
// refactor that turns usage merging back into a merge.
func TestFoldOpenAIFrame_UsageIsCumulative(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o", Stream: true}
	body := []byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":100,\"total_tokens\":900,\"prompt_tokens_details\":{\"cached_tokens\":600}}}\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":150,\"total_tokens\":950}}\n" +
		"data: [DONE]\n")
	parseInferenceSSE(body, ext)

	if ext.CacheReadTokens != 0 {
		t.Errorf("CacheReadTokens = %d, want 0 (later cumulative chunk without _details)", ext.CacheReadTokens)
	}
	if ext.OutputTokens != 150 {
		t.Errorf("OutputTokens = %d, want 150 (last chunk wins)", ext.OutputTokens)
	}
}

// checkCacheSplit compares the three input-side counters a Chat usage block gives.
func checkCacheSplit(t *testing.T, ext *model.InferenceExtension, input, read, write int) {
	t.Helper()
	if ext.InputTokens != input || ext.CacheReadTokens != read || ext.CacheWriteTokens != write {
		t.Errorf("input=%d cache_read=%d cache_write=%d, want %d %d %d",
			ext.InputTokens, ext.CacheReadTokens, ext.CacheWriteTokens, input, read, write)
	}
}

// LiteLLM's cache_creation_input_tokens is a cache write, and prompt_tokens includes it.
func TestChatUsage_CacheWrite(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-5-5"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":600,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":200},"cache_creation_input_tokens":100}
	}`), ext)
	checkCacheSplit(t, ext, 300, 200, 100)
	if ext.PresentKinds&uint8(parsercommon.KindCacheWrite) == 0 {
		t.Errorf("KindCacheWrite cleared, want set")
	}
}

// With no cached_tokens, LiteLLM's cache_read_input_tokens is the cache read.
func TestChatUsage_LiteLLMCacheRead(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-5-5"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":600,"completion_tokens":5,"cache_read_input_tokens":200,"cache_creation_input_tokens":100}
	}`), ext)
	checkCacheSplit(t, ext, 300, 200, 100)
	if ext.PresentKinds&uint8(parsercommon.KindCacheRead) == 0 {
		t.Errorf("KindCacheRead cleared, want set")
	}
}

// When both read fields are on the wire, cached_tokens wins.
func TestChatUsage_BothReadFields(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-5-5"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":600,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":200},"cache_read_input_tokens":150,"cache_creation_input_tokens":100}
	}`), ext)
	checkCacheSplit(t, ext, 300, 200, 100)
}

// A body with only cached_tokens parses as it did before the LiteLLM fields.
func TestChatUsage_OnlyCachedTokensUnchanged(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-4o"}
	parseInferenceJSON([]byte(`{
		"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":600,"completion_tokens":5,"total_tokens":605,"prompt_tokens_details":{"cached_tokens":200}}
	}`), ext)
	checkSplit(t, ext, model.InferenceExtension{
		InputTokens: 400, CacheReadTokens: 200, OutputTokens: 5,
		PromptTokens: 600, CompletionTokens: 5, TotalTokens: 605,
	})
	want := uint8(parsercommon.KindInput | parsercommon.KindOutput | parsercommon.KindCacheRead)
	if ext.PresentKinds != want {
		t.Errorf("PresentKinds = %b, want %b (no KindCacheWrite)", ext.PresentKinds, want)
	}
}

// The cache write reads the same way on a streamed usage chunk with "choices":[].
func TestChatUsage_CacheWriteSSE(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-5-5", Stream: true}
	parseInferenceSSE([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n"+
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n"+
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":600,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":200},\"cache_creation_input_tokens\":100}}\n"+
		"data: [DONE]\n"), ext)
	checkCacheSplit(t, ext, 300, 200, 100)
	if ext.PresentKinds&uint8(parsercommon.KindCacheWrite) == 0 {
		t.Errorf("KindCacheWrite cleared, want set")
	}
}

// A whole-number float or exponent literal (12.0, 1.2e1) for one of LiteLLM's
// Anthropic-named cache fields is still a valid integer value, just written another
// way — accountant/host/usage.Parse's lenientInt (accountant#185/#187) accepts it
// leniently, by VALUE, the same way this package's own cacheWrite1h always has for
// Anthropic's ephemeral_1h_input_tokens (see TestAnthropic_OffShapeCacheCreationKeepsUsage,
// whose 60.0/6e1 cases both count). Before accountant/host/usage.Parse took over this
// dialect's read of these same two fields (see hostTiers), this dialect's own former
// lenientCount decoded them through encoding/json's literal-syntax rule instead of a
// value check, which rejects ANY non-bare-integer literal — including a whole-number
// float — as a decode error, same as it would a genuinely wrong type. That was an
// inconsistency with this package's own Anthropic-dialect rule, not a deliberate
// stricter check of this field in particular; reading it the lenientInt way removes the
// inconsistency rather than reproducing it. Pinned here rather than left to be
// rediscovered as a regression in TestChatUsage_WrongTypeCacheCountKeepsReply below,
// which covers only the values that stay rejected.
func TestChatUsage_WholeNumberFloatCacheCountIsAccepted(t *testing.T) {
	for _, field := range []string{"cache_creation_input_tokens", "cache_read_input_tokens"} {
		for _, lit := range []string{"12.0", "1.2e1"} {
			usage := `{"prompt_tokens":100,"completion_tokens":2,"` + field + `":` + lit + `}`
			ext := &model.InferenceExtension{}
			parseInferenceJSON([]byte(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":`+usage+`}`), ext)
			var wantBit parsercommon.Kind
			if field == "cache_creation_input_tokens" {
				wantBit = parsercommon.KindCacheWrite
				if ext.CacheWriteTokens != 12 {
					t.Errorf("%s=%s: CacheWriteTokens = %d, want 12", field, lit, ext.CacheWriteTokens)
				}
			} else {
				wantBit = parsercommon.KindCacheRead
				if ext.CacheReadTokens != 12 {
					t.Errorf("%s=%s: CacheReadTokens = %d, want 12", field, lit, ext.CacheReadTokens)
				}
			}
			if ext.PresentKinds&uint8(wantBit) == 0 {
				t.Errorf("%s=%s: PresentKinds = %b, want bit %b set", field, lit, ext.PresentKinds, wantBit)
			}
		}
	}
}

// A wrong-typed LiteLLM cache count drops only that count: the reply and the other usage
// still read. -1 is new to this list: accountant/host/usage.Parse's lenientInt rejects a
// negative count outright (accountant#187), which this dialect's own former lenientCount
// did not — a plain Go int has no sign guard, so a negative LiteLLM value used to pass
// straight through and could inflate FreshInput above the prompt total it's a subset of
// (the same wrong-direction error lenientInt's "not there at all" rule also exists to
// prevent for a too-large value). A deliberate, stricter-than-the-old-code fix, not a
// regression to paper over.
func TestChatUsage_WrongTypeCacheCountKeepsReply(t *testing.T) {
	for _, field := range []string{"cache_creation_input_tokens", "cache_read_input_tokens"} {
		for _, bad := range []string{`null`, `"12"`, `{}`, `[]`, `true`, `12.5`, `-1`} {
			usage := `{"prompt_tokens":100,"completion_tokens":2,"` + field + `":` + bad + `}`
			check := func(path string, ext *model.InferenceExtension) {
				t.Helper()
				if ext.Completion != "hi" || ext.FinishReason != "stop" || ext.PromptTokens != 100 ||
					ext.InputTokens != 100 || ext.OutputTokens != 2 || ext.CacheReadTokens != 0 || ext.CacheWriteTokens != 0 {
					t.Errorf("%s %s=%s: completion=%q finish=%q prompt=%d input=%d output=%d read=%d write=%d",
						path, field, bad, ext.Completion, ext.FinishReason, ext.PromptTokens,
						ext.InputTokens, ext.OutputTokens, ext.CacheReadTokens, ext.CacheWriteTokens)
				}
				if ext.PresentKinds&uint8(parsercommon.KindCacheRead|parsercommon.KindCacheWrite) != 0 {
					t.Errorf("%s %s=%s: PresentKinds = %b, want no cache kinds", path, field, bad, ext.PresentKinds)
				}
			}

			ext := &model.InferenceExtension{}
			parseInferenceJSON([]byte(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":`+usage+`}`), ext)
			check("json", ext)

			frame := `{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}],"usage":` + usage + `}`
			ext = &model.InferenceExtension{Stream: true}
			parseInferenceSSE([]byte("data: "+frame+"\ndata: [DONE]\n"), ext)
			check("sse", ext)

			ext = &model.InferenceExtension{Stream: true}
			state := &inferenceStreamState{}
			foldOpenAIFrame([]byte(frame), state, ext)
			if state.completion.String() != "hi" || ext.FinishReason != "stop" || !state.hasUsage || state.usage.Input != 100 {
				t.Errorf("frame %s=%s: completion=%q finish=%q hasUsage=%v input=%d",
					field, bad, state.completion.String(), ext.FinishReason, state.hasUsage, state.usage.Input)
			}
		}
	}
}

// A frame whose 1h count exceeds its own total loses the 1h count, so a later
// frame's larger total cannot make the bogus count look valid after the merge.
// A frame whose 1h count fits keeps it through the same later frame.
func TestAnthropic_StreamDropsA1hCountAboveItsOwnFrameTotal(t *testing.T) {
	for _, c := range []struct {
		name           string
		total1, n1h    int
		total2, want1h int
	}{
		{"oversized in its frame", 100, 200, 300, 0},
		{"fits in its frame", 100, 60, 300, 60},
	} {
		t.Run(c.name, func(t *testing.T) {
			ext := &model.InferenceExtension{Model: "claude-sonnet-4-5"}
			parseAnthropicSSE([]byte(fmt.Sprintf(
				"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":%d,\"cache_creation\":{\"ephemeral_1h_input_tokens\":%d}}}}\n"+
					"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5,\"cache_creation_input_tokens\":%d}}\n",
				c.total1, c.n1h, c.total2)), ext)
			if ext.CacheWriteTokens != c.total2 || ext.CacheWrite1hTokens != c.want1h {
				t.Errorf("cache_write=%d cache_write_1h=%d, want %d/%d",
					ext.CacheWriteTokens, ext.CacheWrite1hTokens, c.total2, c.want1h)
			}
		})
	}
}

// Responses' input_tokens_details present with only cached_tokens on the wire (no
// cache_write_tokens key at all, not even a reported zero) now leaves KindCacheWrite
// clear — accountant/host/usage.Parse checks each sub-field's own .Exists(), not just
// whether the details object is there at all. The dialect's own previous rule set both
// bits whenever input_tokens_details was non-nil, because cache_write_tokens is a plain,
// non-pointer int inside that struct and so always decoded to 0 whether the key was on
// the wire or not — this is a stricter, more precise read, not a regression; see hostTiers
// and responsesUsage.toNeutral's doc comment.
func TestResponsesUsage_CacheWriteDetailsMissingKeyStaysAbsent(t *testing.T) {
	ext := &model.InferenceExtension{Model: "gpt-5"}
	parseResponsesJSON([]byte(`{
		"status": "completed",
		"usage": {
			"input_tokens": 100, "output_tokens": 5,
			"input_tokens_details": {"cached_tokens": 40}
		}
	}`), ext)

	if ext.CacheReadTokens != 40 {
		t.Errorf("CacheReadTokens = %d, want 40", ext.CacheReadTokens)
	}
	if ext.CacheWriteTokens != 0 {
		t.Errorf("CacheWriteTokens = %d, want 0", ext.CacheWriteTokens)
	}
	if ext.PresentKinds&uint8(parsercommon.KindCacheRead) == 0 {
		t.Errorf("PresentKinds = %b, want KindCacheRead set", ext.PresentKinds)
	}
	if ext.PresentKinds&uint8(parsercommon.KindCacheWrite) != 0 {
		t.Errorf("PresentKinds = %b, want KindCacheWrite cleared (cache_write_tokens never on the wire)", ext.PresentKinds)
	}
	// InputTokens still only drops the one sub-field actually read off the wire.
	if ext.InputTokens != 60 {
		t.Errorf("InputTokens = %d, want 60 (100 - 40 cache_read, no cache_write to subtract)", ext.InputTokens)
	}
}

// A single Anthropic stream event carrying only the deferred cache split (no
// input_tokens, no output_tokens — the ?beta=true path's message_start can look exactly
// like this) no longer asserts KindInput/KindOutput for THAT event under
// accountant/host/usage.Parse, which only sets a Present bit for a field this specific
// event's JSON actually carried. The dialect's own previous toNeutral always asserted both
// unconditionally (Input/OutputTokens were plain, non-pointer ints, on the documented
// claim "the Messages API always emits both") — accurate for a complete reply, but not
// for one isolated event missing them, the exact shape this synthetic single-event stream
// is built to isolate. mergeAnthropicUsageMaxSeen's union across a REAL multi-event stream
// still ends up with both bits set once a later event reports them (see
// TestPresentKinds_AnthropicSSE_Beta_MessageStartOnly, which this test is not: that one's
// single event already carries output_tokens:0). This test's single event has neither key
// at all, a shape no existing test isolated.
func TestPresentKinds_Anthropic_EventWithNeitherInputNorOutputKeyStaysUnasserted(t *testing.T) {
	ext := &model.InferenceExtension{Model: "claude-opus-4-8"}
	body := []byte("data: {\"type\":\"message_delta\",\"usage\":{\"cache_creation_input_tokens\":100,\"cache_read_input_tokens\":20}}\n")
	parseAnthropicSSE(body, ext)

	if ext.PresentKinds&uint8(parsercommon.KindInput) != 0 {
		t.Errorf("PresentKinds = %b, want KindInput cleared (input_tokens never on this event's wire)", ext.PresentKinds)
	}
	if ext.PresentKinds&uint8(parsercommon.KindOutput) != 0 {
		t.Errorf("PresentKinds = %b, want KindOutput cleared (output_tokens never on this event's wire)", ext.PresentKinds)
	}
	if ext.CacheWriteTokens != 100 || ext.CacheReadTokens != 20 {
		t.Errorf("cache_write=%d cache_read=%d, want 100/20", ext.CacheWriteTokens, ext.CacheReadTokens)
	}
}
