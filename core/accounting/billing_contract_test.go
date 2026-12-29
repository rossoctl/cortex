package accounting

import (
	"net/http"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/pipeline"
)

// billingContractCase is one row of billingContractCases.
type billingContractCase struct {
	name     string
	h        http.Header
	want     accountant.BillingMode
	wantRule string
}

// billingContractCases mirrors accountant's own TestBillingFrom table
// (internal/engine/billing_test.go, as of accountant v0.29.0) —
// same header cases, same expected modes and matched rule names, run with no host or path — so a
// rule change in BillingFrom/BillingClassifier that this repo's RequestStart has not caught up
// with fails here instead of surfacing as a silent mode mismatch (design §5.7: "a contract test
// ... expects the same mode as the accountant test table"). Every pctx in this table leaves Host
// and Path empty, so the host-and-path rules (ChatGPT, Gemini Code Assist) never match here; see
// TestSnapshot_ClassifiesOnHostAndPath for those.
func billingContractCases() []billingContractCase {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2lnbmF0dXJl"
	return []billingContractCase{
		{"x-api-key present (Anthropic API key) -> api",
			http.Header{"X-Api-Key": []string{"sk-ant-api03-abcdef"}}, accountant.BillingAPI, "api-key-header"},
		{"x-api-key present with any value -> api",
			http.Header{"X-Api-Key": []string{"anything-at-all"}}, accountant.BillingAPI, "api-key-header"},
		{"Authorization Bearer Anthropic API key -> api",
			http.Header{"Authorization": []string{"Bearer sk-ant-api03-abcdef"}}, accountant.BillingAPI, "bearer-api-key"},
		{"Authorization Bearer Anthropic OAuth token (subscription login) -> subscription",
			http.Header{"Authorization": []string{"Bearer sk-ant-oat01-abcdef"}}, accountant.BillingSubscription, "anthropic-oauth"},
		{"Authorization Bearer OpenAI project key -> api",
			http.Header{"Authorization": []string{"Bearer sk-proj-abcdef"}}, accountant.BillingAPI, "bearer-api-key"},
		{"Authorization Bearer OpenAI key -> api",
			http.Header{"Authorization": []string{"Bearer sk-abcdef123456"}}, accountant.BillingAPI, "bearer-api-key"},
		{"Authorization Bearer JWT (gateway JWT, no chatgpt marker) -> api by default",
			http.Header{"Authorization": []string{"Bearer " + jwt}}, accountant.BillingAPI, "default-credential"},
		{"Authorization Basic -> unknown",
			http.Header{"Authorization": []string{"Basic dXNlcjpwYXNz"}}, accountant.BillingUnknown, "basic-auth"},
		{"no credential -> unknown",
			http.Header{}, accountant.BillingUnknown, "no-credential"},
		{"header names are case-insensitive (x-api-key)",
			http.Header{"X-API-KEY": []string{"sk-ant-api03-abcdef"}}, accountant.BillingAPI, "api-key-header"},
		{"header names are case-insensitive (authorization)",
			http.Header{"authorization": []string{"Bearer sk-ant-oat01-abcdef"}}, accountant.BillingSubscription, "anthropic-oauth"},
		{"Authorization with two spaces between scheme and token -> api",
			http.Header{"Authorization": []string{"Bearer  sk-ant-api03-abcdef"}}, accountant.BillingAPI, "bearer-api-key"},
		{"Authorization with a tab between scheme and token -> subscription",
			http.Header{"Authorization": []string{"Bearer\tsk-ant-oat01-abcdef"}}, accountant.BillingSubscription, "anthropic-oauth"},
		{"Authorization with leading and trailing whitespace -> api",
			http.Header{"Authorization": []string{"  Bearer sk-ant-api03-abcdef  "}}, accountant.BillingAPI, "bearer-api-key"},
		{`Authorization scheme is lowercase "bearer" -> subscription`,
			http.Header{"Authorization": []string{"bearer sk-ant-oat01-abcdef"}}, accountant.BillingSubscription, "anthropic-oauth"},
		{"empty x-api-key value is treated as absent, falls through to Authorization",
			http.Header{
				"X-Api-Key":     []string{""},
				"Authorization": []string{"Bearer sk-ant-oat01-abcdef"},
			}, accountant.BillingSubscription, "anthropic-oauth"},
		{"x-api-key wins over a present Authorization header",
			http.Header{
				"X-Api-Key":     []string{"sk-ant-api03-abcdef"},
				"Authorization": []string{"Bearer sk-ant-oat01-abcdef"},
			}, accountant.BillingAPI, "api-key-header"},
		{"x-goog-api-key present (Gemini) -> api",
			http.Header{"X-Goog-Api-Key": []string{"AIzaSyabcdef"}}, accountant.BillingAPI, "api-key-header"},
		{"api-key present (Azure OpenAI) -> api",
			http.Header{"Api-Key": []string{"0123456789abcdef"}}, accountant.BillingAPI, "api-key-header"},
		{"x-goog-api-key wins over a subscription-shaped Authorization header",
			http.Header{
				"x-goog-api-key": []string{"AIzaSyabcdef"},
				"Authorization":  []string{"Bearer " + jwt},
			}, accountant.BillingAPI, "api-key-header"},
		{"empty api-key value is treated as absent, falls through to Authorization",
			http.Header{
				"Api-Key":       []string{""},
				"Authorization": []string{"Bearer " + jwt},
			}, accountant.BillingAPI, "default-credential"},
		{"Authorization AWS SigV4 (Bedrock) -> api",
			http.Header{"Authorization": []string{"AWS4-HMAC-SHA256 " +
				"Credential=AKIDEXAMPLE/20261224/us-east-1/bedrock/aws4_request, " +
				"SignedHeaders=host;x-amz-date, Signature=abcdef"}}, accountant.BillingAPI, "sigv4"},
		{`Authorization scheme is lowercase "aws4-hmac-sha256" -> api`,
			http.Header{"Authorization": []string{"aws4-hmac-sha256 Credential=AKIDEXAMPLE/x, Signature=abc"}}, accountant.BillingAPI, "sigv4"},
		{"Authorization Bearer Gemini API key (OpenAI-compatible endpoint) -> api",
			http.Header{"Authorization": []string{"Bearer AIzaSyabcdef"}}, accountant.BillingAPI, "bearer-api-key"},
		{"Authorization Bearer Google OAuth access token (Vertex) -> api",
			http.Header{"Authorization": []string{"Bearer ya29.a0AfH6SMabcdef"}}, accountant.BillingAPI, "bearer-api-key"},
		{"Authorization Bearer opaque key (no host/path given) -> api by default",
			http.Header{"Authorization": []string{"Bearer gsk_abcdef123456"}}, accountant.BillingAPI, "default-credential"},
		{"ChatGPT login header (chatgpt-account-id) -> subscription",
			http.Header{"Chatgpt-Account-Id": []string{"acct_123"}, "Authorization": []string{"Bearer " + jwt}},
			accountant.BillingSubscription, "chatgpt-codex"},
		{"Bearer with no token carries no credential -> unknown",
			http.Header{"Authorization": []string{"Bearer"}}, accountant.BillingUnknown, "no-credential"},
	}
}

// TestBillingContract feeds billingContractCases through Host.RequestStart — the code path a
// real request takes, not accountant.BillingFrom directly — and checks the stored mode and
// matched rule match what accountant's own table expects.
func TestBillingContract(t *testing.T) {
	h := &Host{}
	for _, c := range billingContractCases() {
		t.Run(c.name, func(t *testing.T) {
			pctx := &pipeline.Context{Headers: c.h}
			h.RequestStart(pctx)
			got := pipeline.GetState[accountant.Billing](pctx, billingKey)
			if got == nil {
				t.Fatal("RequestStart stored no billing mode")
			}
			if got.Mode != c.want {
				t.Errorf("mode = %q, want %q", got.Mode, c.want)
			}
			if got.Rule != c.wantRule {
				t.Errorf("rule = %q, want %q", got.Rule, c.wantRule)
			}
		})
	}
}
