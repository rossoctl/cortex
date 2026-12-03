package tokenexchange

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/memstore"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/placeholder"
)

// requireReject checks a Reject action's rendered status and body code.
func requireReject(t *testing.T, action pipeline.Action, wantStatus int, wantCode string) {
	t.Helper()
	if action.Type != pipeline.Reject {
		t.Fatalf("action = %v, want Reject", action.Type)
	}
	status, _, body := action.Violation.Render()
	if status != wantStatus {
		t.Errorf("status = %d, want %d", status, wantStatus)
	}
	var got struct{ Error string }
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	if got.Error != wantCode {
		t.Errorf("body error = %q, want %q", got.Error, wantCode)
	}
}

func lastOutbound(t *testing.T, pctx *pipeline.Context) pipeline.Invocation {
	t.Helper()
	if pctx.Extensions.Invocations == nil || len(pctx.Extensions.Invocations.Outbound) == 0 {
		t.Fatalf("no outbound invocation recorded")
	}
	out := pctx.Extensions.Invocations.Outbound
	return out[len(out)-1]
}

func outboundCtx(t *testing.T, host, bearer string) *pipeline.Context {
	t.Helper()
	store := memstore.New()
	t.Cleanup(store.Close) // New starts a janitor goroutine.
	return &pipeline.Context{
		Direction: pipeline.Outbound,
		Host:      host,
		Headers:   http.Header{"Authorization": []string{"Bearer " + bearer}},
		Shared:    store,
	}
}

func TestOnRequest_NotConfiguredIs503(t *testing.T) {
	requireReject(t, invokeOnRequest(NewTokenExchange(), outboundCtx(t, "h", "tok")),
		http.StatusServiceUnavailable, "upstream.unreachable")
}

func TestOnRequest_UnresolvedPlaceholderIs401(t *testing.T) {
	srv := exchangeStub(t)
	defer srv.Close()
	p := resolveTestPlugin(t, srv.URL)

	pctx := outboundCtx(t, "target-svc", placeholder.Prefix+"x")
	requireReject(t, invokeOnRequest(p, pctx), http.StatusUnauthorized, "auth.unauthorized")
	if got := lastOutbound(t, pctx); got.Action != pipeline.ActionDeny || got.Reason != "placeholder_unresolved" {
		t.Errorf("invocation = %q/%q, want deny/placeholder_unresolved", got.Action, got.Reason)
	}
}

func TestOnRequest_SecondExchangeIsACacheHit(t *testing.T) {
	srv := exchangeStub(t)
	defer srv.Close()
	p := resolveTestPlugin(t, srv.URL)

	if a := invokeOnRequest(p, outboundCtx(t, "target-svc", "user-token")); a.Type != pipeline.Continue {
		t.Fatalf("first request: action = %v, want Continue", a.Type)
	}
	pctx := outboundCtx(t, "target-svc", "user-token")
	if a := invokeOnRequest(p, pctx); a.Type != pipeline.Continue {
		t.Fatalf("second request: action = %v, want Continue", a.Type)
	}
	got := lastOutbound(t, pctx)
	if got.Reason != "cache_hit" || got.Details["cache_hit"] != "true" {
		t.Errorf("reason = %q, cache_hit = %q; want cache_hit/true", got.Reason, got.Details["cache_hit"])
	}
}

func TestOnRequest_PassthroughRouteRecordsRoutePassthrough(t *testing.T) {
	p := NewTokenExchange()
	raw := []byte(`{
	  "token_url":"http://unused.local",
	  "default_policy":"exchange",
	  "routes":{"rules":[{"host":"open-svc","action":"passthrough"}]},
	  "identity":{"type":"client-secret","client_id":"agent","client_secret":"secret"}
	}`)
	if err := p.Configure(raw); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	pctx := outboundCtx(t, "open-svc", "user-token")
	if a := invokeOnRequest(p, pctx); a.Type != pipeline.Continue {
		t.Fatalf("action = %v, want Continue", a.Type)
	}
	if got := lastOutbound(t, pctx); got.Reason != "route_passthrough" {
		t.Errorf("reason = %q, want route_passthrough", got.Reason)
	}
	if h := pctx.Headers.Get("Authorization"); h != "Bearer user-token" {
		t.Errorf("Authorization = %q, want unchanged", h)
	}
}

func TestConfigure_RejectsABadRoute(t *testing.T) {
	// An empty host pattern is one that routing.NewRouter refuses.
	err := NewTokenExchange().Configure([]byte(`{
	  "token_url":"http://unused.local",
	  "routes":{"rules":[{"host":" ","target_audience":"a"}]},
	  "identity":{"type":"client-secret","client_id":"agent","client_secret":"secret"}
	}`))
	if err == nil || !strings.HasPrefix(err.Error(), "token-exchange routes:") {
		t.Fatalf("err = %v, want prefix \"token-exchange routes:\"", err)
	}
}
