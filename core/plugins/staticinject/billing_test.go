package staticinject

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The injected key, not the client's placeholder, is what the destination bills, so static-inject
// overrides the billing basis with what the key implies (rossoctl/cortex#2074). A key that
// BillingFrom cannot read is still an API key.
//
// The client's placeholder ("Bearer PLACEHOLDER") itself now classifies as BillingAPI, not
// BillingUnknown: accountant v0.29.0 defaults any credential it cannot place more specifically to
// api. The test still starts from that snapshot to show static-inject's override is a real
// override call (BillingOverride ok == true), not a side effect of the snapshot already matching
// — most visibly in the subscription case, where the override changes the mode from the
// snapshot's api.
func TestOnRequest_OverridesBillingFromTheInjectedKey(t *testing.T) {
	for _, tc := range []struct {
		name, key, header string
		want              accountant.BillingMode
	}{
		{"sk- key in Authorization", "sk-ant-api03-real", "", accountant.BillingAPI},
		{"opaque key in Authorization", "REAL", "", accountant.BillingAPI},
		{"opaque key in x-api-key", "REAL", "x-api-key", accountant.BillingAPI},
		{"subscription token in Authorization", "sk-ant-oat01-real", "", accountant.BillingSubscription},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := map[string]any{"source": "mappings", "mappings": map[string]string{"api.example.com": tc.key}, "key_by": "host"}
			if tc.header != "" {
				cfg["inject_header"] = tc.header
			}
			raw, _ := json.Marshal(cfg)
			p := New()
			if err := p.Configure(raw); err != nil {
				t.Fatalf("Configure: %v", err)
			}
			pctx := &pipeline.Context{Host: "api.example.com", Headers: http.Header{"Authorization": {"Bearer PLACEHOLDER"}}}
			if mode := pctx.BillingSnapshot().Mode; mode != accountant.BillingAPI {
				t.Fatalf("client snapshot = %q, want %q", mode, accountant.BillingAPI)
			}
			if act := p.OnRequest(context.Background(), pctx); act.Type != pipeline.Continue {
				t.Fatalf("action = %v, want Continue (violation: %+v)", act.Type, act.Violation)
			}
			if got, ok := pctx.BillingOverride(); !ok || got != tc.want {
				t.Errorf("BillingOverride = %q, %v; want %q, true", got, ok, tc.want)
			}
		})
	}
}

// A denied request writes no key, so it sets no override.
func TestOnRequest_DenySetsNoBillingOverride(t *testing.T) {
	p := New()
	if err := p.Configure(json.RawMessage(`{"source":"mappings","mappings":{"other.example.com":"REAL"},"key_by":"host"}`)); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	pctx := &pipeline.Context{Host: "api.example.com", Headers: http.Header{"Authorization": {"Bearer PLACEHOLDER"}}}
	p.OnRequest(context.Background(), pctx)
	if got, ok := pctx.BillingOverride(); ok {
		t.Errorf("BillingOverride = %q, true; want none", got)
	}
}
