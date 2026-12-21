package accounting

import (
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// TestHost_ThinkingRoundTrip is the headline of #2280 item 4: a thinking block the client sends
// back, whose signature a PRIOR response reported a token count for, is priced at that count; a
// block never seen keeps the fixed price. It runs the two halves the live path runs:
// recordThinking off a response, then wire.ParseCounted of the next request with the host's
// Lookup. The low-level table behavior itself (bounded eviction, nil-safety, split-by-length) is
// accountant/host/thinkcount.Table's own test suite now (accountant#150) — this file keeps only
// the host-wiring equivalence proof.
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

	body, _, err := wire.ParseCounted(wire.FormatAnthropic, req, h.rec.Thinking.Lookup)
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
	bodyUnseen, _, err := wire.ParseCounted(wire.FormatAnthropic, reqUnseen, h.rec.Thinking.Lookup)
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

	if got := h.rec.Thinking.Len(); got != 1 {
		t.Fatalf("table holds %d entries, want 1 (latched)", got)
	}
	if n, ok := h.rec.Thinking.Lookup(accountant.OpaqueKey(sig)); !ok || n != 500 {
		t.Errorf("Lookup = %d, %v; want 500, true", n, ok)
	}
}
