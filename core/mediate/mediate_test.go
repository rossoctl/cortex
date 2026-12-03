package mediate

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/egressguard"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

func fixedPolicy(t *testing.T) Policy {
	t.Helper()
	guard, err := egressguard.New(nil)
	if err != nil {
		t.Fatalf("egressguard: %v", err)
	}
	return Policy{Guard: guard}
}

func bearer(value string) Credential {
	return Credential{Name: "test-cred", Headers: []HeaderRule{{Name: "Authorization", Value: value}}}
}

func TestMediatePassWithoutCredential(t *testing.T) {
	res := Mediate(context.Background(), "GET", mustURL(t, "https://example.com/path?q=1"), nil,
		Caller{SessionID: "s1"}, fixedPolicy(t), Deps{})
	if res.Action != Pass {
		t.Fatalf("action = %v, want Pass", res.Action)
	}
	if res.Audit.Outcome != "pass" || res.Audit.Host != "example.com" || res.Audit.SessionID != "s1" {
		t.Fatalf("audit = %+v", res.Audit)
	}
	// The query string never reaches the audit row.
	if res.Audit.Path != "/path" {
		t.Fatalf("audit path = %q, want /path", res.Audit.Path)
	}
}

func TestMediateRewriteSwapsPlaceholder(t *testing.T) {
	resolver := NewMapResolver()
	resolver.Add("s1", "api.example.com", bearer("Bearer real"))
	h := http.Header{}
	h.Set("Authorization", "abph_handle123")
	res := Mediate(context.Background(), "POST", mustURL(t, "https://api.example.com/v1"), h,
		Caller{SessionID: "s1"}, fixedPolicy(t), Deps{Resolver: resolver})
	if res.Action != Rewrite {
		t.Fatalf("action = %v, want Rewrite", res.Action)
	}
	if got := res.Set.Get("Authorization"); got != "Bearer real" {
		t.Fatalf("set Authorization = %q", got)
	}
	// The rule sets Authorization, so Strip must not also name it: a host
	// applying Set then Strip would delete the injected credential.
	if len(res.Strip) != 0 {
		t.Fatalf("strip = %v, want none when a rule sets Authorization", res.Strip)
	}
	// Applying the result in the documented order (Set, then Strip)
	// leaves the credential in place.
	applied := h.Clone()
	for name, values := range res.Set {
		applied[name] = values
	}
	for _, name := range res.Strip {
		applied.Del(name)
	}
	if got := applied.Get("Authorization"); got != "Bearer real" {
		t.Fatalf("applied Authorization = %q, want Bearer real", got)
	}
	// The input header is not mutated: the host applies the rewrite.
	if h.Get("Authorization") != "abph_handle123" {
		t.Fatalf("input header mutated to %q", h.Get("Authorization"))
	}
}

func TestMediateRewriteStripsGuestAuthorizationWhenRuleTargetsOtherHeader(t *testing.T) {
	resolver := NewMapResolver()
	resolver.Add("s1", "api.example.com", Credential{Name: "c", Headers: []HeaderRule{
		{Name: "X-Api-Key", Value: "real"},
	}})
	h := http.Header{}
	h.Set("Authorization", "Bearer guest-forged")
	res := Mediate(context.Background(), "GET", mustURL(t, "https://api.example.com/"), h,
		Caller{SessionID: "s1"}, fixedPolicy(t), Deps{Resolver: resolver})
	if res.Action != Rewrite {
		t.Fatalf("action = %v, want Rewrite", res.Action)
	}
	// No rule sets Authorization, so the guest's own is removed.
	if len(res.Strip) != 1 || res.Strip[0] != "Authorization" {
		t.Fatalf("strip = %v, want [Authorization]", res.Strip)
	}
}

func TestMediateNoCrossTenantCredential(t *testing.T) {
	resolver := NewMapResolver()
	resolver.Add("tenant-a", "api.example.com", bearer("Bearer a-secret"))
	res := Mediate(context.Background(), "GET", mustURL(t, "https://api.example.com/"), nil,
		Caller{SessionID: "tenant-b"}, fixedPolicy(t), Deps{Resolver: resolver})
	// Tenant B's request passes through — it must not receive A's secret.
	if res.Action != Pass {
		t.Fatalf("action = %v, want Pass", res.Action)
	}
	if res.Set != nil {
		t.Fatalf("tenant B received headers: %v", res.Set)
	}
	// But B presenting a placeholder fails closed rather than borrowing.
	h := http.Header{}
	h.Set("Authorization", "abph_b")
	res = Mediate(context.Background(), "GET", mustURL(t, "https://api.example.com/"), h,
		Caller{SessionID: "tenant-b"}, fixedPolicy(t), Deps{Resolver: resolver})
	if res.Action != Refuse || res.Code != "unresolved_credential" {
		t.Fatalf("action/code = %v/%q, want Refuse/unresolved_credential", res.Action, res.Code)
	}
}

func TestMediateFailsClosedOnUnresolvedPlaceholder(t *testing.T) {
	// Both forms a client sends: the bare handle and the bearer form.
	for _, authValue := range []string{
		"abph_mine", "Bearer abph_mine", "bearer abph_mine",
		"token abph_mine", "Bearer  abph_mine", "Bearer\tabph_mine",
	} {
		for name, resolver := range map[string]Resolver{
			"miss":   MissResolver{},
			"nil":    nil,
			"others": func() Resolver { r := NewMapResolver(); r.Add("other", "api.example.com", bearer("x")); return r }(),
		} {
			h := http.Header{}
			h.Set("Authorization", authValue)
			res := Mediate(context.Background(), "GET", mustURL(t, "https://api.example.com/"), h,
				Caller{SessionID: "s1"}, fixedPolicy(t), Deps{Resolver: resolver})
			if res.Action != Refuse || res.Code != "unresolved_credential" {
				t.Fatalf("auth %q, %s: action/code = %v/%q, want Refuse/unresolved_credential", authValue, name, res.Action, res.Code)
			}
		}
	}
}

func TestMediateRefusesPlaintextCredential(t *testing.T) {
	resolver := NewMapResolver()
	resolver.Add("s1", "api.example.com", bearer("Bearer real"))
	res := Mediate(context.Background(), "GET", mustURL(t, "http://api.example.com/"), nil,
		Caller{SessionID: "s1"}, fixedPolicy(t), Deps{Resolver: resolver})
	if res.Action != Refuse || res.Code != "plaintext_credential" {
		t.Fatalf("action/code = %v/%q, want Refuse/plaintext_credential", res.Action, res.Code)
	}
}

func TestMediateRefusesUnsafeHeaderValue(t *testing.T) {
	resolver := NewMapResolver()
	resolver.Add("s1", "api.example.com", Credential{Name: "c", Headers: []HeaderRule{
		{Name: "Authorization", Value: "Bearer evil\r\nX-Injected: yes"},
	}})
	res := Mediate(context.Background(), "GET", mustURL(t, "https://api.example.com/"), nil,
		Caller{SessionID: "s1"}, fixedPolicy(t), Deps{Resolver: resolver})
	if res.Action != Refuse || res.Code != "unsafe_value" {
		t.Fatalf("action/code = %v/%q, want Refuse/unsafe_value", res.Action, res.Code)
	}
	if res.Set != nil {
		t.Fatalf("refusal must not carry headers")
	}
}

func TestMediateExpiredCaller(t *testing.T) {
	p := fixedPolicy(t)
	p.Now = func() time.Time { return time.Unix(2000, 0) }
	res := Mediate(context.Background(), "GET", mustURL(t, "https://example.com/"), nil,
		Caller{SessionID: "s1", Expires: time.Unix(1000, 0)}, p, Deps{})
	if res.Action != Refuse || res.Code != "caller_expired" {
		t.Fatalf("action/code = %v/%q, want Refuse/caller_expired", res.Action, res.Code)
	}
}

func TestMediateSessionCap(t *testing.T) {
	limiter := &SessionLimiter{Cap: 2}
	deps := Deps{Limiter: limiter}
	for i := 0; i < 2; i++ {
		res := Mediate(context.Background(), "GET", mustURL(t, "https://example.com/"), nil,
			Caller{SessionID: "s1"}, fixedPolicy(t), deps)
		if res.Action != Pass {
			t.Fatalf("request %d: action = %v, want Pass", i, res.Action)
		}
	}
	res := Mediate(context.Background(), "GET", mustURL(t, "https://example.com/"), nil,
		Caller{SessionID: "s1"}, fixedPolicy(t), deps)
	if res.Action != Refuse || res.Code != "cap_exceeded" {
		t.Fatalf("action/code = %v/%q, want Refuse/cap_exceeded", res.Action, res.Code)
	}
	// Another session is not charged for s1's requests.
	res = Mediate(context.Background(), "GET", mustURL(t, "https://example.com/"), nil,
		Caller{SessionID: "s2"}, fixedPolicy(t), deps)
	if res.Action != Pass {
		t.Fatalf("other session: action = %v, want Pass", res.Action)
	}
}

func TestMediateAllowlist(t *testing.T) {
	allow, err := egressallow.New([]string{"allowed.example.com:443"})
	if err != nil {
		t.Fatalf("egressallow: %v", err)
	}
	p := fixedPolicy(t)
	p.Allow = allow

	res := Mediate(context.Background(), "GET", mustURL(t, "https://allowed.example.com/"), nil,
		Caller{SessionID: "s1"}, p, Deps{})
	if res.Action != Pass {
		t.Fatalf("on-list: action = %v, want Pass", res.Action)
	}
	res = Mediate(context.Background(), "GET", mustURL(t, "https://other.example.com/"), nil,
		Caller{SessionID: "s1"}, p, Deps{})
	if res.Action != Refuse || res.Code != "destination_denied" {
		t.Fatalf("off-list: action/code = %v/%q, want Refuse/destination_denied", res.Action, res.Code)
	}

	// A non-nil matcher from an empty list allows nothing.
	empty, _ := egressallow.New([]string{})
	p.Allow = empty
	res = Mediate(context.Background(), "GET", mustURL(t, "https://allowed.example.com/"), nil,
		Caller{SessionID: "s1"}, p, Deps{})
	if res.Action != Refuse {
		t.Fatalf("empty list: action = %v, want Refuse", res.Action)
	}
}

func TestMediateRefusesPrivateLiterals(t *testing.T) {
	for _, host := range []string{
		"127.0.0.1", "10.0.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1",
		"[::1]", "[fd00:ec2::254]", "[64:ff9b::7f00:1]",
	} {
		res := Mediate(context.Background(), "GET", mustURL(t, "https://"+host+"/"), nil,
			Caller{SessionID: "s1"}, fixedPolicy(t), Deps{})
		if res.Action != Refuse || res.Code != "destination_private" {
			t.Fatalf("host %s: action/code = %v/%q, want Refuse/destination_private", host, res.Action, res.Code)
		}
	}
	// A public literal and a name pass the literal check. A trailing dot
	// must not turn a literal into a name the check skips.
	for _, host := range []string{"93.184.216.34", "example.com"} {
		res := Mediate(context.Background(), "GET", mustURL(t, "https://"+host+"/"), nil,
			Caller{SessionID: "s1"}, fixedPolicy(t), Deps{})
		if res.Action != Pass {
			t.Fatalf("host %s: action = %v, want Pass", host, res.Action)
		}
	}
	res := Mediate(context.Background(), "GET", mustURL(t, "https://127.0.0.1./"), nil,
		Caller{SessionID: "s1"}, fixedPolicy(t), Deps{})
	if res.Action != Refuse || res.Code != "destination_private" {
		t.Fatalf("trailing-dot loopback: action/code = %v/%q, want Refuse/destination_private", res.Action, res.Code)
	}
}

func TestMediateCredentialNameLimit(t *testing.T) {
	resolver := NewMapResolver()
	resolver.Add("s1", "api.example.com", Credential{Name: "model-api", Headers: []HeaderRule{
		{Name: "Authorization", Value: "Bearer real"},
	}})
	cases := []struct {
		creds []string
		want  Action
		code  string
	}{
		{nil, Rewrite, ""},
		{[]string{"model-api"}, Rewrite, ""},
		{[]string{"other-api"}, Refuse, "credential_not_permitted"},
		{[]string{}, Refuse, "credential_not_permitted"},
	}
	for _, tc := range cases {
		res := Mediate(context.Background(), "GET", mustURL(t, "https://api.example.com/"), nil,
			Caller{SessionID: "s1", Credentials: tc.creds}, fixedPolicy(t), Deps{Resolver: resolver})
		if res.Action != tc.want || res.Code != tc.code {
			t.Fatalf("creds %v: action/code = %v/%q, want %v/%q", tc.creds, res.Action, res.Code, tc.want, tc.code)
		}
	}
}

func TestMediateUnnamedCredentialDoc(t *testing.T) {
	// Pins the documented semantics: an unnamed credential is usable only
	// by a caller with no credential list at all (nil). A caller with a
	// list — even an empty one — may not use it, fail closed.
	resolver := NewMapResolver()
	resolver.Add("s1", "api.example.com", Credential{Headers: []HeaderRule{
		{Name: "Authorization", Value: "Bearer unnamed"},
	}})
	cases := []struct {
		creds []string
		want  Action
	}{
		{nil, Rewrite},
		{[]string{"a"}, Refuse},
		{[]string{}, Refuse},
	}
	for _, tc := range cases {
		res := Mediate(context.Background(), "GET", mustURL(t, "https://api.example.com/"), nil,
			Caller{SessionID: "s1", Credentials: tc.creds}, fixedPolicy(t), Deps{Resolver: resolver})
		if res.Action != tc.want {
			t.Fatalf("creds %v: action = %v, want %v", tc.creds, res.Action, tc.want)
		}
	}
}

func TestMapResolverTrailingDotKey(t *testing.T) {
	resolver := NewMapResolver()
	resolver.Add("s1", "api.example.com", bearer("Bearer real"))
	for _, host := range []string{"api.example.com", "api.example.com.", " API.Example.COM "} {
		cred, ok := resolver.ResolveCredential(nil, Caller{SessionID: "s1"}, host)
		if !ok || cred.Headers[0].Value != "Bearer real" {
			t.Fatalf("host %q: cred = %+v ok = %v", host, cred, ok)
		}
	}
}

func TestMediateBadDestination(t *testing.T) {
	res := Mediate(context.Background(), "GET", &url.URL{}, nil,
		Caller{SessionID: "s1"}, fixedPolicy(t), Deps{})
	if res.Action != Refuse || res.Code != "bad_destination" {
		t.Fatalf("action/code = %v/%q, want Refuse/bad_destination", res.Action, res.Code)
	}
}
