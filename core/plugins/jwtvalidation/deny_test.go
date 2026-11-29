package jwtvalidation

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/jwtvalidation/validation"
)

// requireReject checks a Reject action's rendered status and body code,
// and returns the rendered body message.
func requireReject(t *testing.T, action pipeline.Action, wantStatus int, wantCode string) string {
	t.Helper()
	if action.Type != pipeline.Reject {
		t.Fatalf("action = %v, want Reject", action.Type)
	}
	status, _, body := action.Violation.Render()
	if status != wantStatus {
		t.Errorf("status = %d, want %d", status, wantStatus)
	}
	var got struct{ Error, Message string }
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	if got.Error != wantCode {
		t.Errorf("body error = %q, want %q", got.Error, wantCode)
	}
	return got.Message
}

func lastInbound(t *testing.T, pctx *pipeline.Context) pipeline.Invocation {
	t.Helper()
	if pctx.Extensions.Invocations == nil || len(pctx.Extensions.Invocations.Inbound) == 0 {
		t.Fatalf("no inbound invocation recorded")
	}
	in := pctx.Extensions.Invocations.Inbound
	return in[len(in)-1]
}

func TestOnRequest_AudienceNotLoadedIs503(t *testing.T) {
	p := NewJWTValidation()
	missing := filepath.Join(t.TempDir(), "client-id.txt")
	if err := p.Configure([]byte(`{"issuer":"http://ex","jwks_url":"http://127.0.0.1:1/jwks","audience_file":"` + missing + `"}`)); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	pctx := &pipeline.Context{Headers: http.Header{"Authorization": []string{"Bearer tok"}}, Path: "/api"}
	requireReject(t, invokeOnRequest(p, pctx), http.StatusServiceUnavailable, "upstream.unreachable")
	if got := lastInbound(t, pctx); got.Action != pipeline.ActionDeny {
		t.Errorf("invocation action = %q, want deny", got.Action)
	}
}

func TestOnRequest_PlaceholderMintFailureIs503(t *testing.T) {
	inner := auth.New(auth.Config{
		Verifier: &mockJWTVerifier{claims: &validation.Claims{Subject: "s", Audience: []string{"agent-aud"}}},
		Identity: auth.IdentityConfig{Audiences: []string{"agent-aud"}},
	})
	p := newTestJWTValidation(t, "http://issuer", inner)
	p.cfg.PlaceholderMode = true

	pctx := &pipeline.Context{Headers: http.Header{"Authorization": []string{"Bearer tok"}}, Path: "/api"}
	msg := requireReject(t, invokeOnRequest(p, pctx), http.StatusServiceUnavailable, "upstream.unreachable")
	if msg != "placeholder_mode requires a shared store" {
		t.Errorf("message = %q", msg)
	}
	if got := lastInbound(t, pctx); got.Action != pipeline.ActionDeny || got.Reason != "placeholder_mint_failed" {
		t.Errorf("last invocation = %q/%q, want deny/placeholder_mint_failed", got.Action, got.Reason)
	}
}

func TestConfigure_RejectsABadBypassPattern(t *testing.T) {
	err := NewJWTValidation().Configure([]byte(`{"issuer":"http://ex","audience":"a","bypass_paths":["["]}`))
	if err == nil || !strings.Contains(err.Error(), "bypass") {
		t.Fatalf("err = %v, want an error that names bypass", err)
	}
}

func TestConfigure_RejectsABadPlaceholderTTL(t *testing.T) {
	err := NewJWTValidation().Configure([]byte(`{"issuer":"http://ex","audience":"a","placeholder_ttl":"soon"}`))
	if err == nil || !strings.Contains(err.Error(), "placeholder_ttl") {
		t.Fatalf("err = %v, want an error that names placeholder_ttl", err)
	}
}
