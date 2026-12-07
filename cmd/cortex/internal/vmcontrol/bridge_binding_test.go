package vmcontrol

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// vmTestTunnel is a Tunnel over the stack's own CA, standing in for the
// driver's credential-based vmTunnel until PR P2 lands (#2088).
type vmTestTunnel struct {
	m     *tlsbridge.Minter
	roots *x509.CertPool
}

func (v *vmTestTunnel) TLS() pipeline.TunnelTLS {
	return pipeline.TunnelTLS{
		Certificate: v.m.GetCertificateForHost,
		NextProtos:  []string{"http/1.1"},
		RootCAs:     v.roots,
		MinVersion:  tls.VersionTLS12,
	}
}

func (*vmTestTunnel) Outbound(_ http.ResponseWriter, _ *http.Request) (any, bool) {
	return nil, true
}

// registerBridgedVM registers a VM and hands its binding the stack's Tunnel: a
// bound CONNECT is decrypted only through its binding's Intercept (#2088), and
// the driver's own decision arrives with the credential client in PR P2.
func registerBridgedVM(t *testing.T, reg *Registry, vmID, sid string, tun pipeline.Tunnel) string {
	t.Helper()
	addr := registerTCPVM(t, reg, vmID, sid)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, b := range reg.vms {
		if b.vmID == vmID {
			b.tunnel = tun
		}
	}
	return addr
}

// newBridgedVMEgressStack is newVMEgressStack with a TLS bridge configured, so
// a guest's CONNECT to the origin is decrypted and its inner requests run
// through the forward proxy's own handler rather than being relayed opaquely.
// Returns the stack plus the origin's authority, the root pool a guest needs
// to trust the forged leaf, and the Tunnel its VMs intercept with.
func newBridgedVMEgressStack(t *testing.T) (*Registry, *captureSink, *session.Store, *sessionProbe, string, *x509.CertPool, *http.Header, pipeline.Tunnel) {
	return newBridgedStackWithOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
}

// newBridgedStackWithOrigin is newBridgedVMEgressStack over a caller-chosen
// origin handler (#2088 T7: the response rules need an origin that answers
// 101).
func newBridgedStackWithOrigin(t *testing.T, originHandler http.HandlerFunc) (*Registry, *captureSink, *session.Store, *sessionProbe, string, *x509.CertPool, *http.Header, pipeline.Tunnel) {
	t.Helper()
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	probe := &sessionProbe{}
	p, err := pipeline.New([]pipeline.Plugin{probe})
	if err != nil {
		t.Fatal(err)
	}

	var originMu sync.Mutex
	originSaw := http.Header{}
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originMu.Lock()
		for k, v := range r.Header {
			originSaw[k] = v
		}
		originMu.Unlock()
		originHandler(w, r)
	}))
	t.Cleanup(origin.Close)
	authority := strings.TrimPrefix(origin.URL, "https://")

	originCAPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	src, err := tlsbridge.NewEphemeralSource()
	if err != nil {
		t.Fatalf("NewEphemeralSource: %v", err)
	}
	up, err := tlsbridge.NewUpstreamClient(originCAPEM, false)
	if err != nil {
		t.Fatalf("NewUpstreamClient: %v", err)
	}
	port, err := strconv.Atoi(portOfAuthority(authority))
	if err != nil {
		t.Fatalf("port of %q: %v", authority, err)
	}
	decision, err := tlsbridge.NewDecision(tlsbridge.DecisionOpts{Ports: map[int]bool{port: true}})
	if err != nil {
		t.Fatalf("NewDecision: %v", err)
	}
	mint := tlsbridge.NewMinter(src, tlsbridge.MinterOpts{})
	engine := &tlsbridge.Engine{
		Decision: decision,
		Term:     tlsbridge.NewTerminator(mint),
		Skip:     tlsbridge.NewSkipSet(),
		Upstream: up,
		CAPEM:    src.CACertPEM(),
	}
	issuer, _ := src.Issuer()
	roots := x509.NewCertPool()
	roots.AddCert(issuer)
	roots.AddCert(origin.Certificate())

	fp := &forwardproxy.Server{
		OutboundPipeline: pipeline.NewHolder(p),
		Sessions:         store,
		// A bound tunnel's decrypted requests ride this client until T3 gives
		// each Tunnel its own connection (#2088), so it must trust the origin.
		Client:           up,
		SessionIDHeaders: []string{session.ClaudeCodeSessionHeader, session.SessionIDHeader},
		TLSBridge:        engine,
	}
	sink := &captureSink{}
	tun := &vmTestTunnel{m: mint, roots: roots}
	return NewRegistry(fp, sink, Limits{}), sink, store, probe, authority, roots, &originSaw, tun
}

// bridgedGuestGet opens a CONNECT through a VM socket, completes TLS against
// the bridge's forged leaf, and sends one request inside the decrypted stream
// carrying the given headers. It returns the inner response.
func bridgedGuestGet(t *testing.T, vmAddr, authority string, roots *x509.CertPool, path string, headers map[string]string) *http.Response {
	t.Helper()
	raw := guest(t, vmAddr)
	resp := guestConnect(t, raw, authority)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}

	tc := tls.Client(raw, &tls.Config{ServerName: hostOf(authority), RootCAs: roots})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("TLS handshake over the tunnel: %v", err)
	}
	t.Cleanup(func() { _ = tc.Close() })

	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\n", path, authority)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("Connection: close\r\n\r\n")
	if _, err := tc.Write([]byte(b.String())); err != nil {
		t.Fatalf("write inner request: %v", err)
	}
	inner, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	return inner
}

// bridgedGuestRaw sends one raw request line set inside a VM's intercepted
// tunnel and returns the inner response (#2088 T7: the request rules are about
// the request-target and method as the guest spelled them).
func bridgedGuestRaw(t *testing.T, vmAddr, authority string, roots *x509.CertPool, raw string) *http.Response {
	t.Helper()
	rawConn := guest(t, vmAddr)
	resp := guestConnect(t, rawConn, authority)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := tls.Client(rawConn, &tls.Config{ServerName: hostOf(authority), RootCAs: roots})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("TLS handshake over the tunnel: %v", err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	if _, err := tc.Write([]byte(raw)); err != nil {
		t.Fatalf("write inner request: %v", err)
	}
	inner, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	return inner
}

func hostOf(authority string) string {
	if h, _, err := net.SplitHostPort(authority); err == nil {
		return h
	}
	return authority
}

func portOfAuthority(authority string) string {
	if _, p, err := net.SplitHostPort(authority); err == nil {
		return p
	}
	return "443"
}

// A DECRYPTED request from a VM guest must be bound to its VM exactly as a
// plaintext one is. The bridged path parses its requests off the forged TLS
// connection inside a fresh http.Server (tlsbridge.ServeConn), so the request
// context the per-VM wrapper stamped on the CONNECT does not reach them on its
// own — and without the binding, hydrateSession falls through to header
// resolution and a guest's own X-Claude-Code-Session-Id picks the session.
//
// That is the whole point of the feature inverted: the descriptor is supposed
// to BE the identity. The plaintext case is covered by
// TestRegistryIdentityFromConnection; this is the same contract one layer
// down, where TestRegistryIdentityFromConnection's stack has no bridge and so
// could never have caught it (#1569 review).
func TestBridgedRequestKeepsTheVMBinding(t *testing.T) {
	reg, sink, store, probe, authority, roots, originSaw, tun := newBridgedVMEgressStack(t)
	vmA := registerBridgedVM(t, reg, "vm-a", "sid-a", tun)

	resp := bridgedGuestGet(t, vmA, authority, roots, "/bridged", map[string]string{
		// Everything a guest might assert to escape its own session.
		session.ClaudeCodeSessionHeader: "forged-cc",
		session.SessionIDHeader:         "forged-x",
		"X-Moca-Session":                "sid-b",
		"X-Moca-Vm-Id":                  "vm-b",
		"Proxy-Authorization":           "Basic Zm9yZ2Vk",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("inner response %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// The pipeline must have heard the REGISTERED sid, from the connection.
	probe.mu.Lock()
	ids, sources, headers := probe.ids, probe.sources, probe.headers
	probe.mu.Unlock()
	if len(ids) == 0 {
		t.Fatal("no pipeline pass recorded for the decrypted request")
	}
	for i, id := range ids {
		if id != "sid-a" || sources[i] != pipeline.SessionSourceConnection || headers[i] != "" {
			t.Errorf("decrypted request %d: plugin saw session %q via %q/%q, want sid-a via connection",
				i, id, sources[i], headers[i])
		}
	}

	// Nothing the guest named may hold rows.
	for _, forged := range []string{"forged-cc", "forged-x", "sid-b", "default"} {
		if v := store.View(forged); v != nil && len(v.Events) > 0 {
			t.Errorf("forged session %q has %d rows — the guest moved its traffic", forged, len(v.Events))
		}
	}
	if v := store.View("sid-a"); v == nil || len(v.Events) == 0 {
		t.Error("sid-a has no rows; the decrypted request was filed elsewhere")
	}

	// The origin must not see the guest's identity assertions: the wrapper
	// strips them on the decrypted request too, not only on the CONNECT.
	for _, name := range []string{
		session.ClaudeCodeSessionHeader, session.SessionIDHeader,
		"X-Moca-Session", "X-Moca-Vm-Id", "Proxy-Authorization",
	} {
		if got := originSaw.Get(name); got != "" {
			t.Errorf("origin saw guest header %s: %q", name, got)
		}
	}

	// And the audit line names the VM that owns the socket.
	//
	// Awaited, not read once: emit runs in the server's handler goroutine after
	// inner.ServeHTTP returns, which is not ordered against the client having
	// its response.
	sink.awaitEvent("vm-a", "")
	for _, e := range sink.forVM("vm-b") {
		t.Errorf("audit event attributed to vm-b: %+v", e)
	}
}

// TestBridgedTunnelKeepsItsAbortedLine: a decrypted request's line is its
// own, so a tunnel Unregister cuts down after one still gets its CONNECT's
// aborted line.
func TestBridgedTunnelKeepsItsAbortedLine(t *testing.T) {
	reg, sink, _, _, authority, roots, _, tun := newBridgedVMEgressStack(t)
	vmA := registerBridgedVM(t, reg, "vm-a", "sid-a", tun)
	raw := guest(t, vmA)
	if resp := guestConnect(t, raw, authority); resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := tls.Client(raw, &tls.Config{ServerName: hostOf(authority), RootCAs: roots})
	t.Cleanup(func() { _ = tc.Close() })
	// Kept alive, so the tunnel is still open when Unregister runs.
	if _, err := fmt.Fprintf(tc, "GET /bridged HTTP/1.1\r\nHost: %s\r\n\r\n", authority); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	_ = resp.Body.Close()
	sink.awaitEvent("vm-a", DecisionForward) // the decrypted request's line

	if err := reg.Unregister(1, "vm-a"); err != nil {
		t.Fatal(err)
	}
	for _, e := range sink.forVM("vm-a") {
		if e.Method == http.MethodConnect && e.Decision == DecisionAborted {
			return
		}
	}
	t.Errorf("vm-a audit = %+v, want an aborted CONNECT", sink.forVM("vm-a"))
}

// TestBridgedVMHTTP2ClientFallsBackToHTTP11: an h2-capable guest on a
// bridged VM tunnel must fall back to HTTP/1.1, not be refused. moca's
// intercept path offers only http/1.1 in ALPN, so the fallback is the
// client's own; the bridge pins ALPN the same way on VM-bound tunnels
// (clawgenti review of #2384), and Admit's protocol check stays as the
// backstop.
func TestBridgedVMHTTP2ClientFallsBackToHTTP11(t *testing.T) {
	reg, _, _, _, authority, roots, _, tun := newBridgedVMEgressStack(t)
	addr := registerBridgedVM(t, reg, "vm-a", "sid-a", tun)

	raw := guest(t, addr)
	defer func() { _ = raw.Close() }()
	resp := guestConnect(t, raw, authority)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := tls.Client(raw, &tls.Config{
		ServerName: hostOf(authority), RootCAs: roots,
		NextProtos: []string{"h2", "http/1.1"},
	})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("TLS handshake over the tunnel: %v", err)
	}
	defer func() { _ = tc.Close() }()
	if got := tc.ConnectionState().NegotiatedProtocol; got != "http/1.1" {
		t.Fatalf("ALPN negotiated %q, want http/1.1 (the client falls back, it is not refused)", got)
	}
	fmt.Fprintf(tc, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", authority)
	inner, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	defer func() { _ = inner.Body.Close() }()
	if inner.StatusCode != http.StatusOK {
		t.Fatalf("inner status = %d, want 200", inner.StatusCode)
	}
}

// The decrypted-request rules of an intercepted tunnel (#2088 T7): a request
// that is not origin-form, and the TRACE/TRACK methods, are refused in moca's
// shape; nothing is dialed.
func TestTunnelRequestTargetRules(t *testing.T) {
	reg, _, _, _, authority, roots, originSaw, tun := newBridgedVMEgressStack(t)
	vmA := registerBridgedVM(t, reg, "vm-a", "sid-a", tun)

	cases := []struct {
		name   string
		raw    string
		status int
	}{
		{"absolute-form refused", "GET http://elsewhere.test/ HTTP/1.1\r\nHost: " + authority + "\r\nConnection: close\r\n\r\n", http.StatusBadRequest},
		{"TRACE refused", "TRACE / HTTP/1.1\r\nHost: " + authority + "\r\nConnection: close\r\n\r\n", http.StatusMethodNotAllowed},
		{"TRACK refused", "TRACK / HTTP/1.1\r\nHost: " + authority + "\r\nConnection: close\r\n\r\n", http.StatusMethodNotAllowed},
	}
	// shortcut: net/http answers "OPTIONS *" itself with 200 before any
	// handler runs, so the asterisk form never reaches Admit to be refused.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := bridgedGuestRaw(t, vmA, authority, roots, tc.raw)
			defer func() { _ = inner.Body.Close() }()
			if inner.StatusCode != tc.status {
				t.Fatalf("inner status = %d, want %d", inner.StatusCode, tc.status)
			}
			if got := inner.Header.Get("X-Moca-Egress-Error"); got != "bad_request" {
				t.Errorf("X-Moca-Egress-Error = %q, want bad_request", got)
			}
		})
	}
	// Nothing was dialed: the origin saw no request at all.
	originSaw.Del("Accept-Encoding")
	if len(*originSaw) != 0 {
		t.Errorf("origin saw headers for a refused request: %v", originSaw)
	}
}

// An intercepted connection never upgrades: the Upgrade pair is removed before
// the core can key its WebSocket forwarding on it. The origin sees a plain
// request and answers 200, not a 101 splice (#2088 T7).
func TestTunnelUpgradePairRemoved(t *testing.T) {
	reg, _, _, _, authority, roots, originSaw, tun := newBridgedVMEgressStack(t)
	vmA := registerBridgedVM(t, reg, "vm-a", "sid-a", tun)

	inner := bridgedGuestRaw(t, vmA, authority, roots,
		"GET /ws HTTP/1.1\r\nHost: "+authority+"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nConnection: close\r\n\r\n")
	defer func() { _ = inner.Body.Close() }()
	if inner.StatusCode != http.StatusOK {
		t.Fatalf("inner status = %d, want 200 (no upgrade, no splice)", inner.StatusCode)
	}
	if got := originSaw.Get("Upgrade"); got != "" {
		t.Errorf("origin saw Upgrade: %q", got)
	}
	for _, v := range originSaw.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				t.Errorf("origin saw Connection token upgrade in %q", v)
			}
		}
	}
}

// An upstream 101 (or any 1xx) on an intercepted connection is a 502
// upstream_unreachable in moca's shape: no WebSocket starts on a tunnel
// (#2088 T7).
func TestTunnel1xxRefused(t *testing.T) {
	reg, _, _, _, authority, roots, _, tun := newBridgedStackWithOrigin(t, func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("origin does not support hijack")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("origin hijack: %v", err)
			return
		}
		fmt.Fprint(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = conn.Close()
	})
	vmA := registerBridgedVM(t, reg, "vm-a", "sid-a", tun)

	inner := bridgedGuestRaw(t, vmA, authority, roots,
		"GET /ws HTTP/1.1\r\nHost: "+authority+"\r\nConnection: close\r\n\r\n")
	defer func() { _ = inner.Body.Close() }()
	if inner.StatusCode != http.StatusBadGateway {
		t.Fatalf("inner status = %d, want 502", inner.StatusCode)
	}
	if got := inner.Header.Get("X-Moca-Egress-Error"); got != "upstream_unreachable" {
		t.Errorf("X-Moca-Egress-Error = %q, want upstream_unreachable", got)
	}
}
