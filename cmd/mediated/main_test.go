package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/mediate"
)

func testHandler(t *testing.T, allow []string, resolver mediate.Resolver, cap int) http.Handler {
	t.Helper()
	var m *egressallow.Matcher
	if len(allow) > 0 {
		var err error
		m, err = egressallow.New(allow)
		if err != nil {
			t.Fatalf("egressallow: %v", err)
		}
	}
	guard, err := egressguard.New(nil)
	if err != nil {
		t.Fatalf("egressguard: %v", err)
	}
	policy := mediate.Policy{Allow: m, Guard: guard}
	deps := mediate.Deps{Resolver: resolver, Limiter: &mediate.SessionLimiter{Cap: cap}}
	return newHandler(policy, deps, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func postMediate(t *testing.T, h http.Handler, body string) (int, mediateResponse) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/mediate", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	var out mediateResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", resp.Body.String(), err)
	}
	return resp.Code, out
}

func TestMediateEndpointRewrites(t *testing.T) {
	resolver := mediate.NewMapResolver()
	resolver.Add("s1", "api.example.com", mediate.Credential{
		Name:    "vehicle",
		Headers: []mediate.HeaderRule{{Name: "Authorization", Value: "Bearer real"}},
	})
	h := testHandler(t, nil, resolver, 0)

	body, _ := json.Marshal(mediateRequest{
		Method:  "POST",
		URL:     "https://api.example.com/v1/chat",
		Headers: map[string]string{"Authorization": "abph_handle"},
		Caller:  mediateCaller{SessionID: "s1"},
	})
	_, out := postMediate(t, h, string(body))
	if out.Action != "rewrite" {
		t.Fatalf("action = %q, want rewrite (body: %+v)", out.Action, out)
	}
	if out.Set["Authorization"] != "Bearer real" {
		t.Fatalf("set = %v", out.Set)
	}
	if len(out.Strip) != 0 {
		t.Fatalf("strip = %v, want none when the rule sets Authorization", out.Strip)
	}
	if out.Audit.SessionID != "s1" || out.Audit.Outcome != "rewrite" {
		t.Fatalf("audit = %+v", out.Audit)
	}
}

func TestMediateEndpointRefuses(t *testing.T) {
	h := testHandler(t, nil, mediate.MissResolver{}, 0)
	body, _ := json.Marshal(mediateRequest{
		Method:  "GET",
		URL:     "https://api.example.com/",
		Headers: map[string]string{"Authorization": "abph_handle"},
		Caller:  mediateCaller{SessionID: "s1"},
	})
	_, out := postMediate(t, h, string(body))
	if out.Action != "refuse" || out.Code != "unresolved_credential" {
		t.Fatalf("action/code = %q/%q, want refuse/unresolved_credential", out.Action, out.Code)
	}
}

func TestMediateEndpointCap(t *testing.T) {
	resolver := mediate.NewMapResolver()
	h := testHandler(t, nil, resolver, 1)
	body, _ := json.Marshal(mediateRequest{
		Method: "GET",
		URL:    "https://example.com/",
		Caller: mediateCaller{SessionID: "s1"},
	})
	if _, out := postMediate(t, h, string(body)); out.Action != "pass" {
		t.Fatalf("first: action = %q, want pass", out.Action)
	}
	if _, out := postMediate(t, h, string(body)); out.Action != "refuse" || out.Code != "cap_exceeded" {
		t.Fatalf("second: action/code = %q/%q, want refuse/cap_exceeded", out.Action, out.Code)
	}
}

func TestMediateEndpointRejectsRelativeURL(t *testing.T) {
	h := testHandler(t, nil, mediate.MissResolver{}, 0)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/mediate",
		strings.NewReader(`{"method":"GET","url":"/relative","caller":{"session":"s1"}}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.Code)
	}
}

func TestHealthz(t *testing.T) {
	h := testHandler(t, nil, mediate.MissResolver{}, 0)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Code)
	}
}

func TestSharedCallersResolverServesEveryCaller(t *testing.T) {
	m := mediate.NewMapResolver()
	m.Add(sharedSession, "api.example.com", mediate.Credential{
		Headers: []mediate.HeaderRule{{Name: "Authorization", Value: "Bearer shared"}},
	})
	r := sharedCallersResolver{m}
	for _, session := range []string{"a", "b", "c"} {
		cred, ok := r.ResolveCredential(nil, mediate.Caller{SessionID: session}, "api.example.com")
		if !ok || len(cred.Headers) != 1 || cred.Headers[0].Value != "Bearer shared" {
			t.Fatalf("session %s: cred = %+v ok = %v", session, cred, ok)
		}
	}
}

// TestPerClientCredentialsIsolateTenants pins the per-client mode's core
// property: a session's placeholder resolves to that session's secret,
// and another session's placeholder in the same slot fails closed rather
// than borrowing a neighbor's credential.
func TestPerClientCredentialsIsolateTenants(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "creds.json")
	creds := map[string]map[string]string{
		"sbx-000001": {"api.example.com": "Bearer s-000001"},
		"sbx-000002": {"api.example.com": "Bearer s-000002"},
	}
	b, err := json.Marshal(creds)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}

	resolver, err := loadCredentialsFile(file)
	if err != nil {
		t.Fatalf("loadCredentialsFile: %v", err)
	}
	if resolver.Len() != 2 {
		t.Fatalf("len = %d, want 2", resolver.Len())
	}

	// Each session resolves to its own secret.
	for _, session := range []string{"sbx-000001", "sbx-000002"} {
		cred, ok := resolver.ResolveCredential(nil, mediate.Caller{SessionID: session}, "api.example.com")
		if !ok {
			t.Fatalf("%s: no credential", session)
		}
		want := "Bearer s-" + session[len(session)-6:]
		if got := cred.Headers[0].Value; got != want {
			t.Fatalf("%s: credential = %q, want %q", session, got, want)
		}
	}

	// An unknown session presenting a placeholder fails closed — in
	// both forms a client sends it.
	h := testHandler(t, nil, resolver, 0)
	for _, authValue := range []string{"abph_sbx-000003", "Bearer abph_sbx-000003"} {
		req := mediateRequest{
			Method:  "GET",
			URL:     "https://api.example.com/",
			Headers: map[string]string{"Authorization": authValue},
			Caller:  mediateCaller{SessionID: "sbx-000003"},
		}
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		_, out := postMediate(t, h, string(body))
		if out.Action != "refuse" || out.Code != "unresolved_credential" {
			t.Fatalf("auth %q: action/code = %q/%q, want refuse/unresolved_credential", authValue, out.Action, out.Code)
		}
	}
}

// TestMediateEndpointRequiresJSONContentType pins the cross-origin guard.
func TestMediateEndpointRequiresJSONContentType(t *testing.T) {
	h := testHandler(t, nil, mediate.MissResolver{}, 0)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/mediate",
		strings.NewReader(`{"method":"GET","url":"https://example.com/","caller":{"session":"s1"}}`))
	req.Header.Set("Content-Type", "text/plain")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", resp.Code)
	}
}

// TestValidateModes pins the wrong-mode refusals: no seeded credential
// may be silently dropped by a contradictory --resolver-mode.
func TestValidateModes(t *testing.T) {
	ok := []struct {
		file  string
		creds []string
		mode  string
	}{
		{"", nil, "map"},
		{"", nil, "miss"},
		{"creds.json", nil, "map"},
		{"", []string{"h=v"}, "map"},
	}
	for _, tc := range ok {
		if err := validateModes(tc.file, tc.creds, tc.mode); err != nil {
			t.Fatalf("validateModes(%q, %v, %q) = %v, want nil", tc.file, tc.creds, tc.mode, err)
		}
	}
	bad := []struct {
		file  string
		creds []string
		mode  string
	}{
		{"creds.json", nil, "miss"},
		{"creds.json", []string{"h=v"}, "map"},
		{"", []string{"h=v"}, "miss"},
	}
	for _, tc := range bad {
		if err := validateModes(tc.file, tc.creds, tc.mode); err == nil {
			t.Fatalf("validateModes(%q, %v, %q) accepted, want refusal", tc.file, tc.creds, tc.mode)
		}
	}
}

// TestRequireLoopback pins the vehicle's loopback-only rule.
func TestRequireLoopback(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:47701", "localhost:47701", "[::1]:47701", "127.0.0.1.:47701"} {
		if err := requireLoopback(addr); err != nil {
			t.Fatalf("addr %q: %v", addr, err)
		}
	}
	for _, addr := range []string{"0.0.0.0:47701", "192.168.1.4:47701", "example.com:47701", ":47701"} {
		if err := requireLoopback(addr); err == nil {
			t.Fatalf("addr %q accepted, want refusal", addr)
		}
	}
}

// TestParseRequestURL pins the URL sanity check the endpoint leans on.
func TestParseRequestURL(t *testing.T) {
	if _, err := parseRequestURL(""); err == nil {
		t.Fatal("empty url accepted")
	}
	if _, err := parseRequestURL("/relative"); err == nil {
		t.Fatal("relative url accepted")
	}
	u, err := parseRequestURL("https://example.com/path")
	if err != nil || u.Host != "example.com" {
		t.Fatalf("u = %v err = %v", u, err)
	}
}
