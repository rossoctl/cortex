package accounting

import (
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

func TestThinkingCounts_RecordAndLookup(t *testing.T) {
	tc := newThinkingCounts(0)
	tc.record([]string{"sig-a"}, 1000)

	if n, ok := tc.Lookup(accountant.OpaqueKey("sig-a")); !ok || n != 1000 {
		t.Errorf("Lookup(sig-a) = %d, %v; want 1000, true", n, ok)
	}
	if _, ok := tc.Lookup(accountant.OpaqueKey("sig-unknown")); ok {
		t.Error("Lookup(sig-unknown) = ok; want not found")
	}
}

// Two blocks split the response's tokens by signature length (accountant.SplitOpaqueTokens), and
// the parts add up to the total.
func TestThinkingCounts_SplitsByLength(t *testing.T) {
	tc := newThinkingCounts(0)
	short, long := "ab", "abcdef" // lengths 2 and 6, so 1:3
	tc.record([]string{short, long}, 100)

	ns, _ := tc.Lookup(accountant.OpaqueKey(short))
	nl, _ := tc.Lookup(accountant.OpaqueKey(long))
	if ns+nl != 100 {
		t.Errorf("parts %d + %d = %d, want 100", ns, nl, ns+nl)
	}
	if nl <= ns {
		t.Errorf("longer signature got %d, shorter got %d; want longer larger", nl, ns)
	}
}

// A response with no tokens records nothing: a signature with no count keeps the fixed price,
// which is the correct fallback (accountant treats a missing figure as 0 tokens, not free).
func TestThinkingCounts_NoTokensRecordsNothing(t *testing.T) {
	tc := newThinkingCounts(0)
	tc.record([]string{"sig"}, 0)
	if tc.len() != 0 {
		t.Errorf("len = %d, want 0 (no tokens, nothing recorded)", tc.len())
	}
}

// The table is bounded: once full, the oldest entry is evicted.
func TestThinkingCounts_Bounded(t *testing.T) {
	tc := newThinkingCounts(2)
	tc.record([]string{"first"}, 10)
	tc.record([]string{"second"}, 20)
	tc.record([]string{"third"}, 30) // evicts "first"

	if _, ok := tc.Lookup(accountant.OpaqueKey("first")); ok {
		t.Error("first survived; want evicted")
	}
	if n, ok := tc.Lookup(accountant.OpaqueKey("third")); !ok || n != 30 {
		t.Errorf("third = %d, %v; want 30, true", n, ok)
	}
	if tc.len() != 2 {
		t.Errorf("len = %d, want 2 (bounded)", tc.len())
	}
}

func TestThinkingCounts_NilSafe(t *testing.T) {
	var tc *thinkingCounts
	if _, ok := tc.Lookup(1); ok {
		t.Error("nil table returned a count")
	}
	tc.record([]string{"x"}, 1) // must not panic
}

// TestHost_ThinkingRoundTrip is the headline of #2280 item 4: a thinking block the client sends
// back, whose signature a PRIOR response reported a token count for, is priced at that count; a
// block never seen keeps the fixed price. It runs the two halves the live path runs:
// recordThinking off a response, then wire.ParseCounted of the next request with the host's
// Lookup.
func TestHost_ThinkingRoundTrip(t *testing.T) {
	h := newHost(t)
	const sig = "ErUBReasonSignatureFromAPriorResponse"

	// A prior response made one thinking block and billed 2048 thinking tokens.
	resp := &pipeline.Context{SessionID: "s1", Path: "/v1/messages"}
	resp.Extensions.Inference = &model.InferenceExtension{
		Model:           "claude-opus-4-8",
		ReasoningTokens: 2048,
		ResponseThinking: &model.InferenceThinking{
			Blocks:  1,
			Opaques: []string{sig},
		},
	}
	h.recordThinking(resp)

	// The next request sends that thinking block back. The host's Lookup must price it at 2048.
	req := []byte(`{"model":"claude-opus-4-8","max_tokens":10,"messages":[` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"earlier","signature":"` + sig + `"}]},` +
		`{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)

	body, _, err := wire.ParseCounted(wire.FormatAnthropic, req, h.thinking.Lookup)
	if err != nil {
		t.Fatalf("ParseCounted: %v", err)
	}
	var counted, tokens int
	for _, p := range body.Pos {
		if p.OpaqueCounted > 0 {
			counted++
			tokens = int(p.OpaqueTokens)
		}
	}
	if counted != 1 || tokens != 2048 {
		t.Fatalf("counted=%d tokens=%d; want 1 position priced at 2048", counted, tokens)
	}

	// Mutation guard: a different signature the host never recorded keeps the fixed price.
	reqUnseen := []byte(`{"model":"claude-opus-4-8","max_tokens":10,"messages":[` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"earlier","signature":"UNSEEN"}]},` +
		`{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	bodyUnseen, _, err := wire.ParseCounted(wire.FormatAnthropic, reqUnseen, h.thinking.Lookup)
	if err != nil {
		t.Fatalf("ParseCounted(unseen): %v", err)
	}
	for _, p := range bodyUnseen.Pos {
		if p.OpaqueCounted > 0 {
			t.Fatal("an unseen signature was priced; it must keep the fixed price")
		}
	}
}

// recordThinking records once per pctx even when Compute (which calls it) runs more than once.
func TestHost_RecordThinkingLatched(t *testing.T) {
	h := newHost(t)
	const sig = "SIG-LATCH"
	pctx := &pipeline.Context{SessionID: "s1", Path: "/v1/messages"}
	pctx.Extensions.Inference = &model.InferenceExtension{
		ReasoningTokens:  500,
		ResponseThinking: &model.InferenceThinking{Blocks: 1, Opaques: []string{sig}},
	}
	h.recordThinking(pctx)
	h.recordThinking(pctx) // the repeated settle must not record twice

	if got := h.thinking.len(); got != 1 {
		t.Fatalf("table holds %d entries, want 1 (latched)", got)
	}
	if n, ok := h.thinking.Lookup(accountant.OpaqueKey(sig)); !ok || n != 500 {
		t.Errorf("Lookup = %d, %v; want 500, true", n, ok)
	}
}
