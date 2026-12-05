package vmcontrol

import (
	"bufio"
	"container/list"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/skiphost"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// fakeCredCache is a CredCache over a test lookup, with a clock the test
// advances to age entries out (#2088 T6).
func fakeCredCache(now func() time.Time, lookup func(ctx context.Context, session, host string) ([]Credential, time.Duration, error)) *CredCache {
	return &CredCache{
		lookup: lookup, timeout: time.Hour, now: now,
		entries: map[credKey]*list.Element{}, flights: map[credKey]*credFlight{},
	}
}

// testInterceptTLS is the driver's TLS pieces over a fresh ephemeral CA, plus
// the root pool a guest needs to trust the minted leaf.
func testInterceptTLS(t *testing.T) (*interceptTLS, *x509.CertPool) {
	t.Helper()
	src, err := tlsbridge.NewEphemeralSource()
	if err != nil {
		t.Fatalf("NewEphemeralSource: %v", err)
	}
	ca, _ := src.Issuer()
	guestRoots := x509.NewCertPool()
	guestRoots.AddCert(ca)
	return &interceptTLS{
		minter:  tlsbridge.NewMinter(src, tlsbridge.MinterOpts{ClampNotAfter: true, RefuseInvalidIssuer: true}),
		rootCAs: x509.NewCertPool(),
	}, guestRoots
}

// unitBinding is a vmBinding with only what Intercept reads.
func unitBinding(sid string, cache *CredCache, itls *interceptTLS) *vmBinding {
	return &vmBinding{sid: sid, creds: cache, itls: itls}
}

func connectRequest(host string, port int) *http.Request {
	r := httptest.NewRequest(http.MethodConnect, fmt.Sprintf("http://%s:%d", host, port), nil)
	r.Host = fmt.Sprintf("%s:%d", host, port)
	return r
}

func cred(port int, prefix string, headers ...Header) Credential {
	return Credential{
		Name: "c", Port: port, PathPrefix: prefix, Headers: headers,
		ExpiresAt: time.Now().Add(time.Hour),
	}
}

// A lookup error answers 503 credential_unavailable in moca's shape and dials
// nothing; a port with no credential stays an opaque tunnel; a port with one
// returns a vmTunnel; a CA that is not valid now answers 503 leaf_unavailable.
func TestInterceptDecisions(t *testing.T) {
	itls, _ := testInterceptTLS(t)
	r := connectRequest("api.test", 443)

	t.Run("lookup error", func(t *testing.T) {
		cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
			return nil, 0, fmt.Errorf("control plane down")
		})
		w := httptest.NewRecorder()
		tun, ok := unitBinding("sid-a", cache, itls).Intercept(w, r, "api.test", 443, "api.test:443")
		if ok || tun != nil {
			t.Fatalf("Intercept = (%v, %v), want refused", tun, ok)
		}
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", w.Code)
		}
		if got := w.Header().Get("X-Moca-Egress-Error"); got != CodeCredentialUnavailable {
			t.Errorf("X-Moca-Egress-Error = %q, want %q", got, CodeCredentialUnavailable)
		}
	})

	t.Run("no credential for the port", func(t *testing.T) {
		cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
			return []Credential{cred(8443, "", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
		})
		w := httptest.NewRecorder()
		tun, ok := unitBinding("sid-a", cache, itls).Intercept(w, r, "api.test", 443, "api.test:443")
		if !ok || tun != nil {
			t.Fatalf("Intercept = (%v, %v), want an opaque tunnel", tun, ok)
		}
	})

	t.Run("credential for the port", func(t *testing.T) {
		cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
			return []Credential{cred(443, "", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
		})
		w := httptest.NewRecorder()
		tun, ok := unitBinding("sid-a", cache, itls).Intercept(w, r, "api.test", 443, "api.test:443")
		if !ok || tun == nil {
			t.Fatalf("Intercept = (%v, %v), want a tunnel", tun, ok)
		}
		got := tun.TLS()
		if got.Certificate == nil || got.MinVersion != tls.VersionTLS12 {
			t.Errorf("TLS() = %+v, want a certificate fn and TLS 1.2", got)
		}
		if strings.Join(got.NextProtos, ",") != "http/1.1" {
			t.Errorf("NextProtos = %v, want [http/1.1]", got.NextProtos)
		}
	})

	t.Run("expired CA", func(t *testing.T) {
		cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
			return []Credential{cred(443, "", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
		})
		w := httptest.NewRecorder()
		tun, ok := unitBinding("sid-a", cache, expiredInterceptTLS(t)).Intercept(w, r, "api.test", 443, "api.test:443")
		if ok || tun != nil {
			t.Fatalf("Intercept = (%v, %v), want refused", tun, ok)
		}
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", w.Code)
		}
		if got := w.Header().Get("X-Moca-Egress-Error"); got != CodeLeafUnavailable {
			t.Errorf("X-Moca-Egress-Error = %q, want %q", got, CodeLeafUnavailable)
		}
	})
}

// expiredCASource signs with a CA whose validity ended an hour ago.
type expiredCASource struct {
	cert *x509.Certificate
	key  crypto.Signer
}

func (s *expiredCASource) Issuer() (*x509.Certificate, crypto.Signer) { return s.cert, s.key }
func (s *expiredCASource) CACertPEM() []byte                          { return nil }

func expiredInterceptTLS(t *testing.T) *interceptTLS {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "expired"},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &interceptTLS{
		minter:  tlsbridge.NewMinter(&expiredCASource{cert: cert, key: key}, tlsbridge.MinterOpts{RefuseInvalidIssuer: true}),
		rootCAs: x509.NewCertPool(),
	}
}

// outboundRequest is one decrypted request for path, with the guest's
// placeholder Authorization.
func outboundRequest(path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "https://api.test"+path, nil)
	r.Header.Set("Authorization", "placeholder")
	return r
}

func newTunnelForTest(cache *CredCache, port int) *vmTunnel {
	return &vmTunnel{sid: "sid-a", host: "api.test", port: port, cache: cache, injected: map[string]injectedCred{}}
}

// Outbound sets every listed header, deletes the guest's Authorization first,
// and picks the longest pathPrefix on a / boundary.
func TestOutboundInjectsCredential(t *testing.T) {
	cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{
			cred(443, "/api", Header{"Authorization", "Bearer short"}, Header{"X-Cred", "short"}),
			cred(443, "/api/v2", Header{"Authorization", "Bearer long"}, Header{"X-Cred", "long"}),
		}, 30 * time.Second, nil
	})
	tun := newTunnelForTest(cache, 443)

	r := outboundRequest("/api/v2/x")
	if _, ok := tun.Outbound(httptest.NewRecorder(), r); !ok {
		t.Fatal("Outbound refused a matching request")
	}
	if got := r.Header.Get("Authorization"); got != "Bearer long" {
		t.Errorf("Authorization = %q, want Bearer long (longest prefix, placeholder overwritten)", got)
	}
	if got := r.Header.Get("X-Cred"); got != "long" {
		t.Errorf("X-Cred = %q, want long (every listed header set)", got)
	}

	r2 := outboundRequest("/api/x")
	if _, ok := tun.Outbound(httptest.NewRecorder(), r2); !ok {
		t.Fatal("Outbound refused a matching request")
	}
	if got := r2.Header.Get("Authorization"); got != "Bearer short" {
		t.Errorf("Authorization = %q, want Bearer short", got)
	}
}

// A path no credential matches passes through unchanged, and a credential for
// another port does not inject on this port's connection.
func TestOutboundPassesThroughWithoutAMatch(t *testing.T) {
	cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{cred(8443, "", Header{"Authorization", "Bearer other-port"})}, 30 * time.Second, nil
	})
	// The 8443 credential is not for this connection's port; a /api one is,
	// and the request's path does not match it.
	r := outboundRequest("/other")
	tun := newTunnelForTest(cache, 443)
	if _, ok := tun.Outbound(httptest.NewRecorder(), r); !ok {
		t.Fatal("Outbound refused an unmatched request")
	}
	if got := r.Header.Get("Authorization"); got != "placeholder" {
		t.Errorf("Authorization = %q, want the guest's placeholder (no match, no injection)", got)
	}
}

// A raw path with a confusion character under a scoped prefix is refused 400
// bad_request; nothing is sent.
func TestOutboundRefusesPathConfusion(t *testing.T) {
	for _, path := range []string{"/api/%2e%2e/x", "/api/../x", "/api//x", "/api/a;b", "/api/a\\b", "/api/a#b"} {
		cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
			return []Credential{cred(443, "/api", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
		})
		tun := newTunnelForTest(cache, 443)
		w := httptest.NewRecorder()
		r := outboundRequest(path)
		if _, ok := tun.Outbound(w, r); ok {
			t.Errorf("%s: Outbound allowed it", path)
			continue
		}
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, w.Code)
		}
		if got := w.Header().Get("X-Moca-Egress-Error"); got != CodeBadRequest {
			t.Errorf("%s: X-Moca-Egress-Error = %q, want bad_request", path, got)
		}
	}
}

// A prefix that injected earlier on the connection and has no credential now
// is 401 credential_revoked with Connection: close, with no fall back.
func TestOutboundRevokedMidConnection(t *testing.T) {
	cur := time.Now()
	have := []Credential{cred(443, "/api", Header{"Authorization", "Bearer x"})}
	cache := fakeCredCache(func() time.Time { return cur }, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return have, 5 * time.Second, nil
	})
	tun := newTunnelForTest(cache, 443)

	r1 := outboundRequest("/api/x")
	if _, ok := tun.Outbound(httptest.NewRecorder(), r1); !ok {
		t.Fatal("the first request was refused")
	}
	if got := r1.Header.Get("Authorization"); got != "Bearer x" {
		t.Fatalf("first Authorization = %q, want the credential", got)
	}

	// The cached entry ages out (TTL 5 s), and the next lookup has no
	// credential for the prefix that injected.
	cur = cur.Add(6 * time.Second)
	have = nil
	r2 := outboundRequest("/api/x")
	w := httptest.NewRecorder()
	if _, ok := tun.Outbound(w, r2); ok {
		t.Fatal("the second request was allowed after revocation")
	}
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if got := w.Header().Get("X-Moca-Egress-Error"); got != CodeCredentialRevoked {
		t.Errorf("X-Moca-Egress-Error = %q, want %q", got, CodeCredentialRevoked)
	}
	if got := w.Header().Get("Connection"); got != "close" {
		t.Errorf("Connection = %q, want close", got)
	}
}

// A lookup error at Outbound time answers 503 credential_unavailable.
func TestOutboundLookupError(t *testing.T) {
	cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return nil, 0, fmt.Errorf("control plane down")
	})
	w := httptest.NewRecorder()
	if _, ok := newTunnelForTest(cache, 443).Outbound(w, outboundRequest("/api/x")); ok {
		t.Fatal("Outbound allowed a request whose lookup failed")
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
	if got := w.Header().Get("X-Moca-Egress-Error"); got != CodeCredentialUnavailable {
		t.Errorf("X-Moca-Egress-Error = %q, want %q", got, CodeCredentialUnavailable)
	}
}

// armIntercept hands vm's binding the credential cache and TLS pieces, the
// way SetCredentials does for the real driver.
func armIntercept(reg *Registry, vm string, cache *CredCache, itls *interceptTLS) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, b := range reg.vms {
		if b.vmID == vm {
			b.creds, b.itls = cache, itls
		}
	}
}

// Through the real core path: a session with a credential for the port gets
// its CONNECT intercepted — the upstream is verified before the 200, the
// guest completes a handshake against the driver's minted leaf, and the
// decrypted request is answered. The injection itself is Outbound's, pinned
// by the unit tests above until P1's serveOutbound hook calls it.
func TestVMTunnelInterceptsTheConnect(t *testing.T) {
	var served atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(origin.Close)
	authority := strings.TrimPrefix(origin.URL, "https://")
	_, portStr, _ := net.SplitHostPort(authority)
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	itls, guestRoots := testInterceptTLS(t)
	roots, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(origin.Certificate())
	itls.rootCAs = roots

	cache := fakeCredCache(time.Now, func(_ context.Context, _, _ string) ([]Credential, time.Duration, error) {
		return []Credential{cred(port, "/api", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
	})

	reg, _ := newVMStackWithLimits(t, Limits{})
	// Until P1's per-tunnel upstream client lands, a decrypted request rides
	// the proxy's own client, so that client must trust the origin.
	reg.fp.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	armIntercept(reg, "vm-a", cache, itls)

	c := guest(t, addr)
	resp := guestConnect(t, c, authority)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
	tc := tls.Client(c, &tls.Config{ServerName: "127.0.0.1", RootCAs: guestRoots, NextProtos: []string{"http/1.1"}})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("guest handshake against the minted leaf: %v", err)
	}
	fmt.Fprintf(tc, "GET /api/x HTTP/1.1\r\nHost: %s\r\nAuthorization: placeholder\r\n\r\n", authority)
	gresp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("read the decrypted answer: %v", err)
	}
	_ = gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK {
		t.Fatalf("decrypted answer = %d, want 200", gresp.StatusCode)
	}
	if served.Load() != 1 {
		t.Errorf("the origin served %d requests, want 1", served.Load())
	}
}

// The lookup is keyed by the binding's session, so two VMs of one host get
// their own answers.
func TestInterceptLooksUpBySession(t *testing.T) {
	itls, _ := testInterceptTLS(t)
	var saw []string
	cache := fakeCredCache(time.Now, func(_ context.Context, session, _ string) ([]Credential, time.Duration, error) {
		saw = append(saw, session)
		return []Credential{cred(443, "", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
	})
	for _, sid := range []string{"sid-a", "sid-b"} {
		if _, ok := unitBinding(sid, cache, itls).Intercept(httptest.NewRecorder(), connectRequest("api.test", 443), "api.test", 443, "api.test:443"); !ok {
			t.Fatalf("%s: Intercept refused", sid)
		}
	}
	if len(saw) != 2 || saw[0] != "sid-a" || saw[1] != "sid-b" {
		t.Errorf("lookups = %v, want [sid-a sid-b]", saw)
	}
}

// A skip-listed CONNECT the binding intercepts, whose guest then announces a
// mismatched SNI, leaves exactly one audit event: the 421 the handshake
// refusal records. The skipped close must not add a 200 beside it. Unregister
// waits for the wrapper to finish, so the count it returns with is final
// (round-3 review).
func TestSkipHostsSNIMismatchAuditsOneEvent(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(origin.Close)
	authority := strings.TrimPrefix(origin.URL, "https://")
	_, portStr, _ := net.SplitHostPort(authority)
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	itls, guestRoots := testInterceptTLS(t)
	roots, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(origin.Certificate())
	itls.rootCAs = roots

	cache := fakeCredCache(time.Now, func(_ context.Context, _, _ string) ([]Credential, time.Duration, error) {
		return []Credential{cred(port, "/api", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
	})

	reg, sink := newVMStackWithLimits(t, Limits{})
	reg.fp.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	skip, err := skiphost.New([]string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("skiphost.New: %v", err)
	}
	reg.fp.SkipHosts = skip
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	armIntercept(reg, "vm-a", cache, itls)

	c := guest(t, addr)
	resp := guestConnect(t, c, authority)
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		_ = c.Close()
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
	tc := tls.Client(c, &tls.Config{ServerName: "other.test", RootCAs: guestRoots, NextProtos: []string{"http/1.1"}})
	if err := tc.Handshake(); err == nil {
		t.Fatal("a handshake with an SNI for another host succeeded")
	}

	e := sink.awaitEvent("vm-a", "misdirected_request")
	if e.Status != http.StatusMisdirectedRequest {
		t.Errorf("audit status = %d, want 421", e.Status)
	}
	if err := reg.Unregister(ConnKey(1), "vm-a"); err != nil {
		t.Fatalf("unregister: %v", err)
	}
	if n := len(sink.forVM("vm-a")); n != 1 {
		t.Errorf("vm-a has %d events, want 1", n)
	}
}
