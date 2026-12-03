// Package mediate is the egress rewrite-and-decide core as an embeddable
// function (#2288): given a request, a caller, a policy and two state
// capabilities, it returns the rewritten request (placeholder credential
// swapped for the real one), a refusal, or a pass — plus an audit event.
//
// Mediate is not a server. It owns no goroutines, performs no network I/O
// and no filesystem access, and keeps no state between calls. Everything
// stateful sits behind the two capabilities in Deps — a Resolver
// ((caller, host) → credentials, TTL-bounded, fail closed) and a Limiter
// (per-session caps) — so a deployment chooses where state lives: in
// process (the sidecar and the shared host-egress role), in an external
// store, or carried by the caller's grant. Deployment shapes — #2042's
// shared host process, the pod sidecar, a serving function — are hosts
// that call Mediate and apply the Result.
//
// The split with the data plane is deliberate: CONNECT tunneling, TLS
// bridging, transparent interception and process attribution are
// connections, not requests, and stay with the host. Name-based SSRF
// checks need DNS and stay with the host's dial path too; Mediate refuses
// private and metadata *literal* destinations (via core/listener/egressguard)
// and leaves names to the dial guard that can resolve them.
//
// Refusal codes reuse the forward proxy's contract spellings
// (destination_denied, destination_private, plaintext_credential) so the
// moca conformance vocabulary needs no translation table.
//
// Secrecy: Result.Set holds real credential values. A host applies them to
// the request and never logs them; AuditEvent carries metadata only. This
// mirrors the pipeline's rule that credential injection runs last, so
// nothing downstream of it sees the secret.
package mediate

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/placeholder"
	"github.com/rossoctl/cortex/core/plugins/staticinject"
)

// Caller is who sent a request. Its shape follows #2087's planned
// pipeline.Caller (itself following Praxis's AuthenticatedIdentity), so
// the eventual seam is a field copy, not a rewrite. The zero value is a
// caller with no session, no subject, no credential limit and no expiry —
// valid only where the host itself is the trust boundary.
type Caller struct {
	// SessionID identifies the caller's session. Never empty for a bound
	// request; the Limiter and the Resolver key on it.
	SessionID string
	// Subject is the user, when the identity source knows one.
	Subject string
	// Claims holds verified claims about the caller (for example the
	// tenant). Read-only as far as Mediate is concerned.
	Claims map[string]string
	// Credentials names the credentials this caller may use. nil means no
	// limit from the identity source (D7's proposal filters by the grant's
	// egress names; a non-nil list is enforced here).
	Credentials []string
	// Expires is when the caller's grant stops being valid. The zero value
	// means no expiry.
	Expires time.Time
	// Grant is the caller's opaque proof, verified by whoever built the
	// Caller. Mediate never reads it.
	Grant []byte
}

// expired reports whether the caller's grant has expired. A zero Expires
// never expires.
func (c Caller) expired(now time.Time) bool {
	return !c.Expires.IsZero() && now.After(c.Expires)
}

// Policy is the process-wide egress policy a Mediate call runs under.
type Policy struct {
	// Allow is the deny-by-default destination allowlist. nil means the
	// feature is off and every destination is allowed (the laptop shape);
	// a non-nil Matcher built from an empty list allows nothing — the
	// shared-host shape (#1483). Matching is exact host:port; see
	// egressallow for why no globs.
	Allow *egressallow.Matcher

	// Guard refuses private, loopback, link-local and metadata literal
	// destinations (the SSRF check, #1484). nil disables the literal
	// check; hosts that resolve names must run their own dial guard.
	Guard *egressguard.Guard

	// Now overrides the clock for tests. nil uses time.Now.
	Now func() time.Time
}

// Action is what the host should do with the request.
type Action int

const (
	// Pass forwards the request unchanged.
	Pass Action = iota
	// Rewrite forwards the request after applying Result.Set and removing
	// Result.Strip. Pass and Rewrite are both "allow" outcomes.
	Rewrite
	// Refuse answers the request with Result.Status, Code and Reason, and
	// forwards nothing.
	Refuse
)

// Result is Mediate's whole output. Set holds real credential values when
// Action is Rewrite — never log it.
type Result struct {
	Action Action
	// Status, Code and Reason describe a refusal (Action == Refuse).
	Status int
	Code   string
	Reason string
	// Set is the headers the host must set (Header.Set semantics: the
	// rule's value replaces whatever the request carried).
	Set http.Header
	// Strip is the header names the host must remove before forwarding.
	Strip []string
	// Audit is the terminal outcome of this call: metadata only, no
	// secrets, no query string.
	Audit AuditEvent
}

// AuditEvent is the one-line record of a Mediate call, shaped for the
// host's audit sink (#2089's Binding.Record contract).
type AuditEvent struct {
	Method    string
	Host      string
	Path      string
	SessionID string
	Subject   string
	// Outcome is "pass", "rewrite" or "refused"; Code is empty unless
	// the call was refused.
	Outcome string
	Code    string
}

// Deps carries the two state capabilities. Both may be nil: a nil Resolver
// resolves nothing (a presented placeholder then fails closed), and a nil
// Limiter caps nothing.
type Deps struct {
	Resolver Resolver
	Limiter  Limiter
}

// Mediate decides and rewrites one outbound request. It never mutates its
// inputs: the rewritten headers come back in Result.Set and Result.Strip
// for the host to apply. The URL must be absolute (a host forwarding a
// proxy-form request parses it first); the header is the request's own.
//
// The order of checks mirrors the forward proxy's outbound path: caller
// validity, caps, destination policy (allowlist, then the SSRF literal
// check), then credential resolution and rewrite. Every refusal fails
// closed — nothing is forwarded on an unresolved, expired or unsafe
// credential.
func Mediate(ctx context.Context, method string, u *url.URL, h http.Header, c Caller, p Policy, d Deps) Result {
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	audit := AuditEvent{Method: method, Host: "", SessionID: c.SessionID, Subject: c.Subject}
	if u != nil {
		audit.Host = u.Hostname()
		audit.Path = u.Path
	}

	refuse := func(status int, code, reason string) Result {
		audit.Outcome = "refused"
		audit.Code = code
		return Result{Action: Refuse, Status: status, Code: code, Reason: reason, Audit: audit}
	}

	// Caller first: an expired grant answers nothing.
	if c.expired(now()) {
		return refuse(http.StatusForbidden, "caller_expired", "the caller's grant has expired")
	}

	// Caps before destination work: a capped session spends no lookups.
	if d.Limiter != nil && !d.Limiter.Allow(c) {
		return refuse(http.StatusTooManyRequests, "cap_exceeded", "the caller's session cap is exhausted")
	}

	if u == nil || u.Host == "" {
		return refuse(http.StatusBadRequest, "bad_destination", "the request names no destination host")
	}

	// Allowlist: nil is the feature off (Allows itself answers true), and
	// a non-nil Matcher is deny-by-default (#1483).
	if !p.Allow.Allows(u.Host, u.Scheme) {
		return refuse(http.StatusForbidden, "destination_denied", "the destination is not on the egress allowlist")
	}

	// SSRF literal check: refuse private and metadata IP literals. Names
	// are the dialing host's to check — Mediate does no DNS.
	if p.Guard != nil {
		if literal, ok := literalAddr(u.Hostname()); ok {
			if _, err := p.Guard.CheckAddr(ctx, "tcp", net.JoinHostPort(literal.String(), "443")); err != nil {
				return refuse(http.StatusForbidden, "destination_private", "the destination address is refused")
			}
		}
	}

	// Credential resolution and rewrite. A placeholder counts in any
	// spelling a client presents it — the bare handle, the bearer form,
	// GitHub's "token" scheme, any extra whitespace — so the check looks
	// at every whitespace-separated field of the header, and a miss on
	// any of them fails closed, never forwarding the handle upstream.
	// Only Authorization is inspected; a handle in another header is the
	// host's business.
	hasPlaceholder := false
	for _, field := range strings.Fields(h.Get("Authorization")) {
		if placeholder.IsPlaceholder(field) {
			hasPlaceholder = true
			break
		}
	}
	cred, ok := resolveCredential(ctx, d.Resolver, c, u.Hostname())
	if !ok {
		if hasPlaceholder {
			// The workload presented a handle we cannot resolve: fail
			// closed, never forward the placeholder (static-inject's
			// unresolved-key rule).
			return refuse(http.StatusUnauthorized, "unresolved_credential", "no credential available for the caller and destination")
		}
		// No credential applies and none was promised: pass unchanged.
		audit.Outcome = "pass"
		return Result{Action: Pass, Audit: audit}
	}

	// A credential applies. It never goes over plain HTTP (#1481).
	if u.Scheme != "https" {
		return refuse(http.StatusForbidden, "plaintext_credential", "a credential may not be sent over plain HTTP")
	}

	// D7: the caller's grant may limit which credentials it may use.
	// nil is no limit (#2087's contract); an empty non-nil list is an
	// explicit grant of nothing.
	if c.Credentials != nil && !nameAllowed(c.Credentials, cred.Name) {
		return refuse(http.StatusForbidden, "credential_not_permitted", "the caller's grant does not include this credential")
	}

	// Header safety before any rewrite: an unsafe value is refused, not
	// truncated (#2088's rule; static-inject's unsafe-value).
	set := make(http.Header, len(cred.Headers))
	for _, rule := range cred.Headers {
		if !staticinject.SafeHeaderValue(rule.Value) {
			return refuse(http.StatusUnauthorized, "unsafe_value", "the resolved credential value is unsafe to set as a header")
		}
		set.Set(rule.Name, rule.Value)
	}

	// Rewrite: the rules' headers are overwritten, and the guest's own
	// Authorization is removed — a model-influenced workload must not
	// smuggle a credential of its choosing (#2042's injection rule).
	// The removal only names Authorization when no rule sets it: a Set
	// and a Strip naming the same header would make the apply order
	// matter (strip-after-set deletes the injected credential), and the
	// contract says it must not. staticinject applies the same rule.
	audit.Outcome = "rewrite"
	res := Result{Action: Rewrite, Set: set, Audit: audit}
	if _, ok := set["Authorization"]; !ok {
		res.Strip = []string{"Authorization"}
	}
	return res
}

// literalAddr reports whether host is an IP literal, returning its
// unmapped value. Bracketed IPv6 forms are accepted, and a trailing dot
// is dropped first — without that, "127.0.0.1." is not an address to
// netip and the SSRF check would skip the loopback it names.
func literalAddr(host string) (netip.Addr, bool) {
	h := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), ".")
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// nameAllowed reports whether name is in the allow list. The list is
// expected to be small (the grant's egress names); a linear scan reads
// clearer than a map built per call.
func nameAllowed(list []string, name string) bool {
	if name == "" {
		// An unnamed credential cannot prove it is in the grant's list,
		// so a caller that has a list may not use it (fail closed). Only
		// a caller with no list at all (nil, no limit from the identity
		// source) may use an unnamed credential.
		return false
	}
	for _, n := range list {
		if n == name {
			return true
		}
	}
	return false
}

// resolveCredential runs the Resolver seam with the fail-closed rules that
// live in the core rather than in each implementation: a nil Resolver
// answers "no credential".
func resolveCredential(ctx context.Context, r Resolver, c Caller, host string) (Credential, bool) {
	if r == nil {
		return Credential{}, false
	}
	return r.ResolveCredential(ctx, c, host)
}
