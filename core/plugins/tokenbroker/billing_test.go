package tokenbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/pipeline"
)

// An API key from the broker is billed per token, so it overrides the client's basis. Any other
// token keeps the client's basis (rossoctl/cortex#2074).
func TestOnRequest_OverridesBillingOnlyForAnAPIKey(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2lnbmF0dXJl"
	for _, tc := range []struct {
		name, token string
		want        accountant.BillingMode
		wantOK      bool
	}{
		{"sk- API key", "sk-vault-key", accountant.BillingAPI, true},
		{"JWT", jwt, "", false},
		{"opaque token", "acquired-token-12345", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := createSuccessBroker(t, tc.token)
			defer srv.Close()
			p := NewTokenBroker()
			if err := p.Configure(json.RawMessage(`{"broker_url":"` + srv.URL + `","default_policy":"broker"}`)); err != nil {
				t.Fatalf("Configure: %v", err)
			}
			pctx := &pipeline.Context{Host: "api.example.com", Headers: http.Header{"Authorization": {"Bearer " + jwt}}}
			if act := p.OnRequest(context.Background(), pctx); act.Type != pipeline.Continue {
				t.Fatalf("action = %v, want Continue", act.Type)
			}
			if got, ok := pctx.BillingOverride(); ok != tc.wantOK || got != tc.want {
				t.Errorf("BillingOverride = %q, %v; want %q, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
