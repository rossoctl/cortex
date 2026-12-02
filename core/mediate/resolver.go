// Resolver is the credential capability: (caller, host) → the credential
// that applies to that caller's requests to that host, or none. It is the
// seam #2088 specifies for the shared host, lifted out of the server so
// any host shape can hold it. Implementations fetch from whatever the
// deployment uses — a secret store, an RFC 8693 token endpoint, files —
// and may cache, but correctness never depends on the cache: entries are
// TTL-bounded and a lookup that fails or expires answers "no credential",
// which Mediate turns into a fail-closed refusal when the request
// presented a placeholder.
package mediate

import (
	"context"
	"strings"
	"sync"
)

// HeaderRule is one header a credential applies to. Name is the header
// name; Value is the real secret — it exists only inside the Resolver's
// reply and the Result the host applies, never in a log or an audit row.
type HeaderRule struct {
	Name  string
	Value string
}

// Credential is a resolved credential: the headers it applies (1–4 in
// #2042's contract) and the name it is known by when a caller's grant
// limits credentials (D7). TTL lives in the implementation's cache, not
// here: by the time a Credential is returned it is valid now.
type Credential struct {
	// Name is the credential's name in the grant's egress list. Empty
	// means the credential is not name-limited.
	Name string
	// Headers are applied with Header.Set semantics; the request's own
	// values for those names are replaced, and Authorization is always
	// stripped on a rewrite.
	Headers []HeaderRule
}

// Resolver answers whether a credential applies to a caller's request to
// host. ok=false means no credential — never an error surfaced to the
// caller; fail-closed handling is Mediate's, not the implementation's.
type Resolver interface {
	ResolveCredential(ctx context.Context, c Caller, host string) (cred Credential, ok bool)
}

// MapResolver is an in-memory Resolver keyed by (session, host), built
// from Add calls. It is the test and benchmark vehicle's fake: a real
// deployment resolves from a secret store or a token endpoint. The key
// includes the session so two callers never share an entry — the
// cross-tenant invariant #2087 prescribes for the shared host, enforced
// here by construction.
type MapResolver struct {
	mu    sync.RWMutex
	creds map[credKey]Credential
}

type credKey struct {
	session string
	host    string
}

// NewMapResolver builds an empty MapResolver.
func NewMapResolver() *MapResolver {
	return &MapResolver{creds: make(map[credKey]Credential)}
}

// Add registers cred for one caller's requests to host. The host is
// matched exactly, lowercased, without a port — the same spelling
// Mediate resolves (url.URL.Hostname).
func (m *MapResolver) Add(session, host string, cred Credential) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.creds[credKey{session: session, host: strings.ToLower(strings.TrimSpace(host))}] = cred
}

// ResolveCredential implements Resolver.
func (m *MapResolver) ResolveCredential(_ context.Context, c Caller, host string) (Credential, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cred, ok := m.creds[credKey{session: c.SessionID, host: strings.ToLower(strings.TrimSpace(host))}]
	return cred, ok
}

// Len reports how many (session, host) entries the resolver holds — the
// map breadth a host logged at load time.
func (m *MapResolver) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.creds)
}

// MissResolver answers "no credential" for every lookup. It is the
// benchmark's always-miss mode: every request pays the full resolve path
// and a presented placeholder fails closed, with no cache to warm.
type MissResolver struct{}

// ResolveCredential implements Resolver.
func (MissResolver) ResolveCredential(context.Context, Caller, string) (Credential, bool) {
	return Credential{}, false
}
