package vmcontrol

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// newVMStackWithLimits is newVMEgressStack with caller-chosen Limits.
func newVMStackWithLimits(t *testing.T, limits Limits) (*Registry, *captureSink) {
	t.Helper()
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	p, err := pipeline.New([]pipeline.Plugin{&sessionProbe{}})
	if err != nil {
		t.Fatal(err)
	}
	fp := &forwardproxy.Server{
		OutboundPipeline: pipeline.NewHolder(p),
		Sessions:         store,
		Client:           http.DefaultClient,
	}
	sink := &captureSink{}
	return NewRegistry(fp, sink, limits), sink
}

// denyAll refuses every destination, for the off-list refusal paths.
type denyAll struct{}

func (denyAll) Allows(string, string) bool { return false }

// TestHTTP10RefusedBadRequest: a VM connection speaks HTTP/1.1 only. The
// refusal is in moca's shape, its line is the request's one terminal line,
// and the request was charged against the cap first — so a session at its
// cap refuses even a malformed request as request_cap.
func TestHTTP10RefusedBadRequest(t *testing.T) {
	reg, sink := newVMStackWithLimits(t, Limits{MaxRequestsPerSession: 1})
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")

	c := guest(t, addr)
	fmt.Fprint(c, "GET http://up.test/ HTTP/1.0\r\nHost: up.test\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Moca-Egress-Error"); got != "bad_request" {
		t.Errorf("X-Moca-Egress-Error = %q, want bad_request", got)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "bad_request: up.test\n" {
		t.Errorf("body = %q, want %q", body, "bad_request: up.test\n")
	}

	e := sink.awaitEvent("vm-a", "bad_request")
	if e.Status != http.StatusBadRequest {
		t.Errorf("audit status = %d, want 400", e.Status)
	}
	if n := len(sink.forVM("vm-a")); n != 1 {
		t.Errorf("vm-a has %d events, want 1", n)
	}

	// The HTTP/1.0 request was charged: the session's one request is spent.
	c2 := guest(t, addr)
	defer func() { _ = c2.Close() }()
	fmt.Fprint(c2, "GET http://up.test/ HTTP/1.1\r\nHost: up.test\r\n\r\n")
	resp2, err := http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil {
		t.Fatalf("read second response: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429 (the 1.0 request was charged)", resp2.StatusCode)
	}
}

// TestGuestProxyAndConnectionHeadersStripped: the guest's Proxy-* headers and
// the headers its Connection header names do not reach the upstream.
func TestGuestProxyAndConnectionHeadersStripped(t *testing.T) {
	var originSaw http.Header
	done := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originSaw = r.Header.Clone()
		close(done)
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()
	host := strings.TrimPrefix(origin.URL, "http://")

	reg, _ := newVMStackWithLimits(t, Limits{})
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: %s\r\nProxy-Foo: 1\r\nConnection: keep-alive , X-Drop\r\nX-Drop: 1\r\nX-Keep: 1\r\n\r\n", host, host)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// The origin handler closed done before it answered; reading the response
	// is already past it.
	<-done
	if got := originSaw.Get("Proxy-Foo"); got != "" {
		t.Errorf("origin saw Proxy-Foo: %q", got)
	}
	if got := originSaw.Get("X-Drop"); got != "" {
		t.Errorf("origin saw X-Drop: %q", got)
	}
	if got := originSaw.Get("X-Keep"); got != "1" {
		t.Errorf("origin saw X-Keep = %q, want 1", got)
	}
}

// TestUpstreamMocaAndProxyHeadersStripped: the upstream cannot forge the
// proxy's own refusal header or speak hop-by-hop headers to the guest.
func TestUpstreamMocaAndProxyHeadersStripped(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Moca-Egress-Error", "forged")
		w.Header().Set("Proxy-Status", "x")
		w.Header().Set("Connection", "X-Up-Drop")
		w.Header().Set("X-Up-Drop", "1")
		w.Header().Set("X-Up-Keep", "1")
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()
	host := strings.TrimPrefix(origin.URL, "http://")

	reg, sink := newVMStackWithLimits(t, Limits{})
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	fmt.Fprintf(c, "GET http://%s/ HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	for _, name := range []string{"X-Moca-Egress-Error", "Proxy-Status", "X-Up-Drop"} {
		if got := resp.Header.Get(name); got != "" {
			t.Errorf("guest saw %s: %q", name, got)
		}
	}
	if got := resp.Header.Get("X-Up-Keep"); got != "1" {
		t.Errorf("guest saw X-Up-Keep = %q, want 1", got)
	}
	e := sink.awaitEvent("vm-a", "")
	if e.Decision != DecisionForward {
		t.Errorf("audit decision = %q, want forward (not the forged code)", e.Decision)
	}
}

// TestAuditHostWithoutPort: the audit line's host carries no port, is lower
// case and has no trailing dot.
func TestAuditHostWithoutPort(t *testing.T) {
	reg, sink := newVMStackWithLimits(t, Limits{})
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")

	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	fmt.Fprint(c, "GET http://UP.Test.:1/ HTTP/1.1\r\nHost: UP.Test.:1\r\n\r\n")
	if resp, err := http.ReadResponse(bufio.NewReader(c), nil); err == nil {
		_ = resp.Body.Close()
	}
	e := sink.awaitEvent("vm-a", "")
	if e.Host != "up.test" {
		t.Errorf("plain host = %q, want up.test", e.Host)
	}

	c2 := guest(t, addr)
	defer func() { _ = c2.Close() }()
	resp := guestConnect(t, c2, "UP.Test.:443")
	_ = resp.Body.Close()
	e2 := awaitConnectEvent(sink, "vm-a")
	if e2.Host != "up.test" {
		t.Errorf("CONNECT host = %q, want up.test", e2.Host)
	}
}

// awaitConnectEvent blocks until vm has a CONNECT audit event. The decision
// cannot be matched on: a refused CONNECT carries its refusal code.
func awaitConnectEvent(s *captureSink, vm string) Event {
	for {
		s.mu.Lock()
		for _, e := range s.events {
			if e.VMID == vm && e.Method == http.MethodConnect {
				s.mu.Unlock()
				return e
			}
		}
		if s.emitted == nil {
			s.emitted = make(chan struct{})
		}
		next := s.emitted
		s.mu.Unlock()
		<-next
	}
}

// TestOffListConnectAuditsDestinationDenied: an off-list CONNECT is one
// destination_denied line naming the host, status 403.
func TestOffListConnectAuditsDestinationDenied(t *testing.T) {
	reg, sink := newVMStackWithLimits(t, Limits{})
	reg.fp.EgressAllow = denyAll{}
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")

	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	resp := guestConnect(t, c, "nope.test:443")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	e := sink.awaitEvent("vm-a", "destination_denied")
	if e.Host != "nope.test" {
		t.Errorf("host = %q, want nope.test", e.Host)
	}
	if e.Status != http.StatusForbidden {
		t.Errorf("status = %d, want 403", e.Status)
	}
	if n := len(sink.forVM("vm-a")); n != 1 {
		t.Errorf("vm-a has %d events, want 1", n)
	}
}

// silentOrigin accepts and never writes, the far end of a tunnel nobody
// speaks on.
func silentOrigin(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { // held until the test closes the listener
				<-t.Context().Done()
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

// TestIdleOpaqueTunnelCloses: an idle opaque tunnel is closed by the proxy at
// the idle limit. Awaited on the read, not on a sleep.
func TestIdleOpaqueTunnelCloses(t *testing.T) {
	// timing: the idle limit itself is under test; the close is awaited on the read
	reg, _ := newVMStackWithLimits(t, Limits{IdleTimeout: 100 * time.Millisecond})
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	up := silentOrigin(t)

	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	resp := guestConnect(t, c, up)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle tunnel read succeeded; the proxy did not close it")
	}
}

// TestActiveTunnelStaysOpen: a tunnel that moves one byte every 50 ms stays
// open past the 100 ms idle limit.
func TestActiveTunnelStaysOpen(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				tick := time.NewTicker(50 * time.Millisecond) // timing: one byte per 50 ms is the input under test
				defer tick.Stop()
				for i := 0; i < 30; i++ { // keeps ticking past the 10 bytes read
					<-tick.C
					if _, err := c.Write([]byte{byte(i)}); err != nil {
						return
					}
				}
			}()
		}
	}()

	reg, _ := newVMStackWithLimits(t, Limits{IdleTimeout: 100 * time.Millisecond}) // timing: the tunnel must outlive this limit
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")

	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	resp := guestConnect(t, c, ln.Addr().String())
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadFull(c, make([]byte, 10)); err != nil {
		t.Fatalf("read 10 tunnel bytes: %v", err)
	}
	// Past the idle limit and still open: byte 10 arrived after 500 ms.
	_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); err != nil {
		t.Fatalf("tunnel closed while active: %v", err)
	}
}

// TestIdleTimeoutDefault: a zero IdleTimeout takes moca's 300 s, and the
// per-VM http.Server runs the same value.
func TestIdleTimeoutDefault(t *testing.T) {
	reg, _ := newVMStackWithLimits(t, Limits{})
	if got := reg.Limits().IdleTimeout; got != 300*time.Second {
		t.Fatalf("Limits().IdleTimeout = %v, want 300s", got)
	}
	registerTCPVM(t, reg, "vm-a", "sid-a")
	b := reg.vms[vmKey{ConnKey(1), "vm-a"}]
	if b == nil {
		t.Fatal("vm-a not registered")
	}
	if got := b.srv.IdleTimeout; got != 300*time.Second {
		t.Fatalf("http.Server.IdleTimeout = %v, want 300s", got)
	}
}

// TestStripMocaHeadersKeepsWebSocketPair: the WebSocket upgrade pair is the
// one Connection-named header that must survive the strip — the forward proxy
// keys its upgrade forwarding on it (UpgradesToWebSocket), so deleting it
// turns a handshake into a plain request and the origin's 101 into a 502
// (#2384 review). Any other Connection-named header still goes, on requests
// and on answers.
func TestStripMocaHeadersKeepsWebSocketPair(t *testing.T) {
	h := http.Header{}
	h.Set("Connection", "keep-alive, Upgrade, X-Drop")
	h.Set("Upgrade", "websocket")
	h.Set("X-Drop", "1")
	h.Set("X-Keep", "1")
	stripMocaHeaders(h)
	if got := h.Get("Upgrade"); got != "websocket" {
		t.Errorf("Upgrade = %q, want websocket", got)
	}
	if got := h.Get("X-Drop"); got != "" {
		t.Errorf("X-Drop = %q, want stripped", got)
	}
	if got := h.Get("X-Keep"); got != "1" {
		t.Errorf("X-Keep = %q, want 1", got)
	}

	// The 101 answer keeps its pair too: relayUpgradedWebSocket checks it
	// after Response ran.
	resp := http.Header{}
	resp.Set("Connection", "Upgrade")
	resp.Set("Upgrade", "websocket")
	stripMocaHeaders(resp)
	if got := resp.Get("Upgrade"); got != "websocket" {
		t.Errorf("answer Upgrade = %q, want websocket", got)
	}

	// A non-websocket upgrade names no pair worth keeping: the header goes
	// like any other Connection-named one, and the forward proxy's strip
	// drops it upstream.
	other := http.Header{}
	other.Set("Connection", "Upgrade")
	other.Set("Upgrade", "h2c")
	stripMocaHeaders(other)
	if got := other.Get("Upgrade"); got != "" {
		t.Errorf("h2c Upgrade = %q, want stripped", got)
	}
}

// TestAdmitRefusesHTTP2: a bridged VM connection negotiates h2 with
// Terminate, and those decrypted requests reach Admit too. moca-egress speaks
// HTTP/1.1 only, so they are refused 400 bad_request like HTTP/1.0 is.
func TestAdmitRefusesHTTP2(t *testing.T) {
	reg, _ := newVMStackWithLimits(t, Limits{MaxRequestsPerSession: 100})
	registerTCPVM(t, reg, "vm-a", "sid-a")
	reg.mu.Lock()
	b := reg.vms[vmKey{ConnKey(1), "vm-a"}]
	reg.mu.Unlock()
	if b == nil {
		t.Fatal("no binding registered")
	}
	r := &http.Request{Method: http.MethodGet, ProtoMajor: 2, ProtoMinor: 0, Header: http.Header{}}
	w := httptest.NewRecorder()
	if _, ok := b.Admit(w, r, "example.com"); ok {
		t.Error("Admit(h2) = true, want refused")
	}
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
	if got := w.Header().Get("X-Moca-Egress-Error"); got != CodeBadRequest {
		t.Errorf("X-Moca-Egress-Error = %q, want %q", got, CodeBadRequest)
	}
	// The audit line is ServeHTTP's to emit; the HTTP/1.0 test above pins it.
}

// The decrypted-request rules (origin-form, TRACE/TRACK) are moca's rules for
// its own intercepted tunnels. A request another feature decrypted — r.TLS
// set, no intercepted tunnel on the context — is not the driver's to police
// and must pass Admit (#2388 review).
func TestAdmitDecryptedRulesNeedAnInterceptedTunnel(t *testing.T) {
	reg, _ := newVMStackWithLimits(t, Limits{MaxRequestsPerSession: 100})
	registerTCPVM(t, reg, "vm-a", "sid-a")
	reg.mu.Lock()
	b := reg.vms[vmKey{ConnKey(1), "vm-a"}]
	reg.mu.Unlock()
	if b == nil {
		t.Fatal("no binding registered")
	}
	for _, method := range []string{http.MethodGet, http.MethodTrace, "TRACK"} {
		r := httptest.NewRequest(method, "http://elsewhere.test/x", nil)
		r.RequestURI = "http://elsewhere.test/x" // absolute form, as sent
		r.TLS = &tls.ConnectionState{}           // decrypted, but not by this driver
		if _, ok := b.Admit(httptest.NewRecorder(), r, "elsewhere.test"); !ok {
			t.Errorf("Admit(%s, decrypted but not on a tunnel) = false, want true", method)
		}
	}
}

// A plain (non-TLS, non-CONNECT) request to a port that holds a credential is
// refused 403 plaintext_credential and nothing is dialed; a lookup error
// refuses 503 credential_unavailable and nothing is dialed — an unknown
// credential state is never a tunnel (moca I5, #2088 T7).
func TestPlainRequestWithCredentialRefused(t *testing.T) {
	reg, sink := newVMStackWithLimits(t, Limits{})
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	reg.mu.Lock()
	b := reg.vms[vmKey{ConnKey(1), "vm-a"}]
	reg.mu.Unlock()
	if b == nil {
		t.Fatal("vm-a not registered")
	}

	// A credential scoped to the plain port (80): the plain request is refused
	// before any dial, so an unresolvable host proves it.
	b.creds = fakeCredCache(time.Now, func(_ context.Context, _, _ string) ([]Credential, time.Duration, error) {
		return []Credential{cred(80, "", Header{"Authorization", "Bearer x"})}, 30 * time.Second, nil
	})
	c := guest(t, addr)
	fmt.Fprint(c, "GET http://no-such-host.test/x HTTP/1.1\r\nHost: no-such-host.test\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Moca-Egress-Error"); got != "plaintext_credential" {
		t.Errorf("X-Moca-Egress-Error = %q, want plaintext_credential", got)
	}
	e := sink.awaitEvent("vm-a", "plaintext_credential")
	if e.Status != http.StatusForbidden {
		t.Errorf("audit status = %d, want 403", e.Status)
	}

	// A lookup error refuses 503 credential_unavailable and nothing is
	// dialed, so an unresolvable host proves it.
	b.creds = fakeCredCache(time.Now, func(_ context.Context, _, _ string) ([]Credential, time.Duration, error) {
		return nil, 0, fmt.Errorf("control plane down")
	})
	c2 := guest(t, addr)
	defer func() { _ = c2.Close() }()
	fmt.Fprint(c2, "GET http://no-such-host.test/y HTTP/1.1\r\nHost: no-such-host.test\r\n\r\n")
	resp2, err := http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil {
		t.Fatalf("read second response: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("lookup-error status = %d, want 503", resp2.StatusCode)
	}
	if got := resp2.Header.Get("X-Moca-Egress-Error"); got != "credential_unavailable" {
		t.Errorf("X-Moca-Egress-Error = %q, want credential_unavailable", got)
	}
}
