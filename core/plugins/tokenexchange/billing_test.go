package tokenexchange

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/pipeline"
)

// An exchanged token overrides the client's basis only when it is an API key. The usual IdP JWT
// keeps the client's basis (rossoctl/cortex#2074).
// Since accountant v0.29.0, BillingFrom's default for any credential it cannot place more
// specifically is BillingAPI, not BillingUnknown — so the exchanged IdP JWT now overrides the
// basis too (rossoctl/cortex#2590): the credential this plugin hands the destination is what the
// destination bills, and a plain IdP JWT with no ChatGPT or Gemini Code Assist marker is not a
// subscription login.
func TestTokenExchange_OverridesBillingOnlyForAnAPIKey(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2lnbmF0dXJl"
	for _, tc := range []struct {
		name, token string
		want        accountant.BillingMode
		wantOK      bool
	}{
		{"IdP JWT", jwt, accountant.BillingAPI, true},
		{"sk- API key", "sk-exchanged-key", accountant.BillingAPI, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tc.token, "token_type": "Bearer", "expires_in": 300})
			}))
			defer srv.Close()
			p := NewTokenExchange()
			if err := p.Configure([]byte(`{
			  "token_url":"` + srv.URL + `",
			  "default_policy":"exchange",
			  "routes":{"rules":[{"host":"target-svc","target_audience":"target-aud"}]},
			  "identity":{"type":"client-secret","client_id":"agent","client_secret":"secret"}
			}`)); err != nil {
				t.Fatalf("Configure: %v", err)
			}
			pctx := &pipeline.Context{Direction: pipeline.Outbound, Host: "target-svc",
				Headers: http.Header{"Authorization": {"Bearer user-token"}}}
			if act := invokeOnRequest(p, pctx); act.Type != pipeline.Continue {
				t.Fatalf("action = %v, want Continue", act.Type)
			}
			if got := pctx.Headers.Get("Authorization"); got != "Bearer "+tc.token {
				t.Fatalf("Authorization = %q, want the exchanged token", got)
			}
			if got, ok := pctx.BillingOverride(); ok != tc.wantOK || got != tc.want {
				t.Errorf("BillingOverride = %q, %v; want %q, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
