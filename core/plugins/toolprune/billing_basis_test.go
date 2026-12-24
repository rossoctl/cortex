package toolprune

import (
	"context"
	"net/http"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

// TestPricing_SavingCountsAsMoneyByCredential replays the table from the review of #2057: the same
// pruned request with a different client credential each time. A per-token credential counts its
// saving in dollars. A subscription login, an opaque key and no credential do not
// (rossoctl/cortex#2074).
func TestPricing_SavingCountsAsMoneyByCredential(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2lnbmF0dXJl"
	for _, tc := range []struct {
		name  string
		h     http.Header
		money bool
	}{
		{"x-api-key", http.Header{"X-Api-Key": {"sk-ant-api03-test"}}, true},
		{"Bearer sk-", http.Header{"Authorization": {"Bearer sk-proj-test"}}, true},
		{"x-goog-api-key (Gemini)", http.Header{"X-Goog-Api-Key": {"AIzaSy-test"}}, true},
		{"api-key (Azure OpenAI)", http.Header{"Api-Key": {"0123456789abcdef"}}, true},
		{"SigV4 (Bedrock)", http.Header{"Authorization": {"AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261224/us-east-1/bedrock/aws4_request, SignedHeaders=host, Signature=abc"}}, true},
		{"Bearer ya29. (Vertex)", http.Header{"Authorization": {"Bearer ya29.a0-test"}}, true},
		{"Bearer sk-ant-oat (subscription login)", http.Header{"Authorization": {"Bearer sk-ant-oat01-test"}}, false},
		// Known gap: a gateway's or Keycloak's JWT reads as a subscription login.
		{"Bearer JWT", http.Header{"Authorization": {"Bearer " + jwt}}, false},
		{"Bearer opaque key", http.Header{"Authorization": {"Bearer gsk_opaque"}}, false},
		{"no credential", http.Header{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := withRates(t, configured(t, "NotebookEdit"), perModelRates()...)
			pctx := inferenceCtx("/v1/messages", pricedBody, "Read", "NotebookEdit", "Bash")
			pctx.Headers, pctx.SessionID, pctx.Host = tc.h, "s1", "api.anthropic.com"
			pipe, err := pipeline.New([]pipeline.Plugin{p.ToolPrune}, pipeline.WithAccountant(p.acct))
			if err != nil {
				t.Fatalf("pipeline.New: %v", err)
			}
			if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
				t.Fatalf("action = %v, want Continue", act.Type)
			}
			pctx.Extensions.Inference.Model = "claude-opus-5"
			pctx.Extensions.Inference.CacheWriteTokens = 24701
			p.settle(pctx)
			p.OnFinish(context.Background(), pctx)

			var usd float64 // the plugin leaves "$ saved" out while it is 0
			for _, m := range p.Metrics() {
				if m.Name == "$ saved" {
					usd = m.Value
				}
			}
			if tc.money && usd <= 0 {
				t.Errorf("$ saved = %v, want > 0 for a per-token credential", usd)
			}
			if !tc.money && usd != 0 {
				t.Errorf("$ saved = %v, want 0 when the basis is not usd", usd)
			}
		})
	}
}
