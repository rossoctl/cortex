package accounting

import (
	"net/http"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/pipeline"
)

// TestIssue2074_JWTFromGatewayNowClassifiedAsAPI is the regression test for rossoctl/cortex#2074's
// "wrong shape" case (folded into rossoctl/cortex#2590 and fixed there, in
// rossoctl/accountant#252 / accountant v0.29.0). A JWT-shaped bearer token issued by a gateway or
// Keycloak, not a ChatGPT subscription login, used to be read as BillingSubscription by
// accountant.BillingFrom — it only checked the token's gross shape, never its issuer — so every
// saving on the request dropped out of every dollar total. accountant v0.29.0 changed the
// default: any credential accountant.BillingFrom cannot place more specifically (a gateway JWT, an
// opaque bearer) is now BillingAPI, not BillingSubscription. A real ChatGPT subscription login
// still classifies as BillingSubscription (tested elsewhere via the chatgpt-account-id header or
// chatgpt.com host and path) because this pctx carries neither.
func TestIssue2074_JWTFromGatewayNowClassifiedAsAPI(t *testing.T) {
	// A JWT a Keycloak-fronted gateway issued to the client. Shape only: three base64url
	// segments, same as a ChatGPT login token, but this one authenticates to an internal
	// gateway that pays per token, and the pctx carries no chatgpt-account-id header and no
	// chatgpt.com destination to say otherwise.
	keycloakJWT := "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJrZXljbG9hayIsInN1YiI6ImdhdGV3YXkifQ.c2lnbmF0dXJl"

	h := &Host{}
	pctx := &pipeline.Context{Headers: http.Header{
		"Authorization": []string{"Bearer " + keycloakJWT},
	}}
	h.RequestStart(pctx)

	got := pipeline.GetState[accountant.Billing](pctx, billingKey)
	if got == nil {
		t.Fatal("RequestStart stored no billing mode")
	}
	if got.Mode != accountant.BillingAPI {
		t.Fatalf("mode = %q, want %q (accountant v0.29.0's new default for an unplaced credential)",
			got.Mode, accountant.BillingAPI)
	}
	basis := BasisOf(got.Mode)
	if basis != BasisUSD {
		t.Fatalf("basis = %q, want %q: this request's saving must count in the dollar totals", basis, BasisUSD)
	}
}

// TestIssue2074_RouterSwapNoLongerKeepsClientBasis is the regression test for rossoctl/cortex#2074's
// "swapped credential" case. pctx.BillingSnapshot (read by Host.RequestStart) is captured from the
// CLIENT's credential, before inference-router's setAuth replaces the outbound credential with
// the destination server's own key. Before the fix, RequestEnd/Savings kept pricing the request
// on the client's snapshot — a subscription login — even though the server's own API key is what
// actually pays for the call in dollars. setAuth now calls pctx.SetBillingOverride with what the
// server's own key implies (core/plugins/inferencerouter/api.go); this test drives the same
// mechanism Host.RequestEnd and Host.Savings consult, without importing inferencerouter.
func TestIssue2074_RouterSwapNoLongerKeepsClientBasis(t *testing.T) {
	clientHeaders := http.Header{
		// A Claude Code subscription login.
		"Authorization": []string{"Bearer sk-ant-oat01-abcdef"},
	}
	pctx := &pipeline.Context{Headers: clientHeaders}

	h := &Host{}
	// RequestStart snapshots the billing mode from the client's own credential, as the real
	// outbound Pipeline.Run does before any plugin on the chain runs.
	h.RequestStart(pctx)

	// inference-router's setAuth then swaps in the destination server's own key and, as of the
	// fix, tells the accountant what that key implies.
	pctx.Headers.Set("Authorization", "Bearer sk-ant-api03-server-owned")
	pctx.SetBillingOverride(accountant.BillingFrom(pctx.Headers).Mode)

	override, ok := pctx.BillingOverride()
	if !ok {
		t.Fatal("BillingOverride: ok = false, want true after setAuth")
	}
	if override != accountant.BillingAPI {
		t.Fatalf("BillingOverride = %q, want %q", override, accountant.BillingAPI)
	}

	// RequestStart's own snapshot is untouched: BillingSnapshot still answers for the client's
	// original credential, which other callers (keep-alive pings on this thread, before this
	// request priced) may still need.
	snapshot := pipeline.GetState[accountant.Billing](pctx, billingKey)
	if snapshot == nil || snapshot.Mode != accountant.BillingSubscription {
		t.Fatalf("stored snapshot = %+v, want BillingSubscription (unchanged by the override)", snapshot)
	}

	// What RequestEnd actually bills this request on: the override, not the snapshot.
	basis := BasisOf(override)
	if basis != BasisUSD {
		t.Errorf("basis = %q, want %q: the fix is that the dollar-paying server key decides this", basis, BasisUSD)
	}
}
