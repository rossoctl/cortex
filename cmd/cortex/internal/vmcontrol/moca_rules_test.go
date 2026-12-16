package vmcontrol

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/listener/skiphost"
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

// newSkipStack is newVMStackWithLimits with every 127.0.0.1 destination
// skip-listed, so a CONNECT to a local origin takes the SkipHosts path.
func newSkipStack(t *testing.T) (*Registry, *captureSink) {
	t.Helper()
	reg, sink := newVMStackWithLimits(t, Limits{})
	skip, err := skiphost.New([]string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("skiphost.New: %v", err)
	}
	reg.fp.SkipHosts = skip
	return reg, sink
}

// TestSkipHostsConnectAuditsTunnel: a skip-listed CONNECT records no timeline
// rows, but it still owes its one audit event. The tunnel's close is the only
// place that can write it (#2089 review: with the rows suppressed, the wrapper's
// old fallback line gone, this was the one CONNECT shape with no audit at all).
func TestSkipHostsConnectAuditsTunnel(t *testing.T) {
	reg, sink := newSkipStack(t)
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	up := silentOrigin(t)

	c := guest(t, addr)
	resp := guestConnect(t, c, up)
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		_ = c.Close()
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
	_ = c.Close() // ends the tunnel; that close is what records the outcome

	e := sink.awaitEvent("vm-a", "tunnel")
	if e.Status != http.StatusOK {
		t.Errorf("audit status = %d, want 200", e.Status)
	}
	if e.Host != "127.0.0.1" {
		t.Errorf("audit host = %q, want 127.0.0.1", e.Host)
	}
	if n := len(sink.forVM("vm-a")); n != 1 {
		t.Errorf("vm-a has %d events, want 1", n)
	}
}

// TestSkipHostsConnectDialFailureAudits: a skip-listed CONNECT whose dial
// fails takes the same skipped close, so it leaves its one 502 event too.
func TestSkipHostsConnectDialFailureAudits(t *testing.T) {
	reg, sink := newSkipStack(t)
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")

	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	resp := guestConnect(t, c, "127.0.0.1:1") // nothing listens on port 1
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT answered %d, want 502", resp.StatusCode)
	}
	e := sink.awaitEvent("vm-a", "upstream_unreachable")
	if e.Status != http.StatusBadGateway {
		t.Errorf("audit status = %d, want 502", e.Status)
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

// fakeIdleTimer is a connection's idle timer that the test fires. It counts its resets and keeps
// the duration it started with and the last one it was reset to.
type fakeIdleTimer struct {
	fire    func()
	resets  atomic.Int64
	started time.Duration
	last    atomic.Int64
}

func (f *fakeIdleTimer) Reset(d time.Duration) bool {
	f.last.Store(int64(d))
	f.resets.Add(1)
	return true
}
func (f *fakeIdleTimer) Stop() bool { return true }

// assertIdleLimit fails unless f started with want and was last reset to it.
func (f *fakeIdleTimer) assertIdleLimit(t *testing.T, want time.Duration) {
	t.Helper()
	if last := time.Duration(f.last.Load()); f.started != want || last != want {
		t.Errorf("idle timer started at %v and was reset to %v, want the configured %v", f.started, last, want)
	}
}

// fakeIdleTimers gives reg's VM connections fake idle timers, each sent on the channel as its
// connection is accepted. Call it before the VM registers.
func fakeIdleTimers(reg *Registry) <-chan *fakeIdleTimer {
	timers := make(chan *fakeIdleTimer, 8)
	reg.afterFunc = func(d time.Duration, f func()) idleTimer {
		ft := &fakeIdleTimer{fire: f, started: d}
		ft.last.Store(int64(d))
		timers <- ft
		return ft
	}
	return timers
}

// TestIdleOpaqueTunnelCloses: an opaque tunnel whose idle timer fires is closed by the proxy.
func TestIdleOpaqueTunnelCloses(t *testing.T) {
	reg, _ := newVMStackWithLimits(t, Limits{IdleTimeout: time.Hour})
	timers := fakeIdleTimers(reg)
	addr := registerTCPVM(t, reg, "vm-a", "sid-a")
	up := silentOrigin(t)

	c := guest(t, addr)
	defer func() { _ = c.Close() }()
	resp := guestConnect(t, c, up)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	timer := <-timers
	timer.assertIdleLimit(t, time.Hour)
	timer.fire()
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle tunnel read succeeded; the proxy did not close it")
	}
}

// TestActiveTunnelStaysOpen: each byte a tunnel moves, in either direction, resets its idle
// timer, so a tunnel in use is never idle.
func TestActiveTunnelStaysOpen(t *testing.T) {
	// tunnel opens a tunnel to an origin that serve runs, and returns the guest conn and its timer.
	tunnel := func(t *testing.T, serve func(net.Conn)) (net.Conn, *fakeIdleTimer) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			if c, err := ln.Accept(); err == nil {
				defer c.Close()
				serve(c)
			}
		}()
		reg, _ := newVMStackWithLimits(t, Limits{IdleTimeout: time.Hour})
		timers := fakeIdleTimers(reg)
		c := guest(t, registerTCPVM(t, reg, "vm-a", "sid-a"))
		t.Cleanup(func() { _ = c.Close() })
		resp := guestConnect(t, c, ln.Addr().String())
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
		}
		return c, <-timers
	}

	t.Run("download", func(t *testing.T) {
		send := make(chan struct{})
		c, timer := tunnel(t, func(c net.Conn) {
			for range send {
				_, _ = c.Write([]byte{1})
			}
		})
		defer close(send)
		for i := range 3 {
			before := timer.resets.Load()
			send <- struct{}{}
			if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
				t.Fatalf("read byte %d: %v", i, err)
			}
			// The proxy's Write to the guest resets the timer before the byte reaches it.
			if timer.resets.Load() == before {
				t.Fatalf("downloaded byte %d left the idle timer as it was", i)
			}
			timer.assertIdleLimit(t, time.Hour)
		}
	})

	t.Run("upload", func(t *testing.T) {
		got := make(chan struct{})
		c, timer := tunnel(t, func(c net.Conn) {
			for {
				if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
					return
				}
				got <- struct{}{}
			}
		})
		send := func(i int) {
			if _, err := c.Write([]byte{byte(i)}); err != nil {
				t.Fatalf("write byte %d: %v", i, err)
			}
			<-got
		}
		for i := range 3 {
			before := timer.resets.Load()
			send(2 * i)
			send(2*i + 1)
			// The proxy's Read that returned the second byte began after the first arrived, so
			// after before was read, and it reset the timer.
			if timer.resets.Load() == before {
				t.Fatalf("uploaded bytes %d and %d left the idle timer as it was", 2*i, 2*i+1)
			}
			timer.assertIdleLimit(t, time.Hour)
		}
	})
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

// --- vmBinding.Record (#2089 T4) ---

// recordBinding is a vmBinding with only what Record reads.
func recordBinding(sink AuditSink) *vmBinding {
	return &vmBinding{vmID: "vm-r", sid: "sid-r", sink: sink}
}

func recordRequest(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Host = "UP.Test.:1"
	return r
}

// The decision is picked in order: the outcome's code, the tunnel note's
// revoked flag, the note's credential, an opaque tunnel, else forward.
func TestRecordDecisionSelection(t *testing.T) {
	cases := []struct {
		name string
		r    *http.Request
		o    pipeline.RequestOutcome
		want string
	}{
		{
			name: "code wins",
			r:    recordRequest(http.MethodGet, "http://up.test/x"),
			o:    pipeline.RequestOutcome{Status: 403, Code: "destination_denied"},
			want: "destination_denied",
		},
		{
			name: "revoked note",
			r:    recordRequest(http.MethodGet, "http://up.test/x"),
			o:    pipeline.RequestOutcome{Status: 401, Note: outboundNote{revoked: true, credential: "c", sub: "s"}},
			want: DecisionCredentialRevoked,
		},
		{
			name: "outbound refusal code",
			r:    recordRequest(http.MethodGet, "http://up.test/x"),
			o:    pipeline.RequestOutcome{Status: 503, Note: outboundNote{code: CodeCredentialUnavailable}},
			want: CodeCredentialUnavailable,
		},
		{
			name: "injected note",
			r:    recordRequest(http.MethodGet, "http://up.test/x"),
			o:    pipeline.RequestOutcome{Status: 200, Note: outboundNote{credential: "c", sub: "s"}},
			want: DecisionCredentialInjected,
		},
		{
			name: "opaque tunnel",
			r:    recordRequest(http.MethodConnect, "http://up.test:443"),
			o:    pipeline.RequestOutcome{Status: 200, Tunnel: true, DialAddr: "up.test:443"},
			want: DecisionTunnel,
		},
		{
			name: "plain forward",
			r:    recordRequest(http.MethodGet, "http://up.test/x"),
			o:    pipeline.RequestOutcome{Status: 200},
			want: DecisionForward,
		},
	}
	for _, tc := range cases {
		sink := &captureSink{}
		recordBinding(sink).Record(tc.r, tc.o)
		events := sink.forVM("vm-r")
		if len(events) != 1 {
			t.Errorf("%s: %d events, want 1", tc.name, len(events))
			continue
		}
		if events[0].Decision != tc.want {
			t.Errorf("%s: decision = %q, want %q", tc.name, events[0].Decision, tc.want)
		}
	}
}

// sub rides only credential_injected, and upstream_unreachable with a
// not-revoked credential in the note; the credential name rides both injected
// and revoked lines, never a value.
func TestRecordSubAndCredential(t *testing.T) {
	cases := []struct {
		name       string
		o          pipeline.RequestOutcome
		wantSub    string
		wantCredOK bool
	}{
		{
			name:       "injected",
			o:          pipeline.RequestOutcome{Note: outboundNote{credential: "c", sub: "s"}},
			wantSub:    "s",
			wantCredOK: true,
		},
		{
			name:       "revoked",
			o:          pipeline.RequestOutcome{Note: outboundNote{revoked: true, credential: "c", sub: "s"}},
			wantSub:    "",
			wantCredOK: true,
		},
		{
			name:       "upstream unreachable, not revoked",
			o:          pipeline.RequestOutcome{Code: CodeUpstreamUnreachable, Note: outboundNote{credential: "c", sub: "s"}},
			wantSub:    "s",
			wantCredOK: true,
		},
		{
			name:       "upstream unreachable, revoked",
			o:          pipeline.RequestOutcome{Code: CodeUpstreamUnreachable, Note: outboundNote{revoked: true, credential: "c", sub: "s"}},
			wantSub:    "",
			wantCredOK: true,
		},
		{
			name:       "another code with a note",
			o:          pipeline.RequestOutcome{Code: "destination_denied", Note: outboundNote{credential: "c", sub: "s"}},
			wantSub:    "",
			wantCredOK: true,
		},
	}
	for _, tc := range cases {
		sink := &captureSink{}
		recordBinding(sink).Record(recordRequest(http.MethodGet, "http://up.test/x"), tc.o)
		events := sink.forVM("vm-r")
		if len(events) != 1 {
			t.Errorf("%s: %d events, want 1", tc.name, len(events))
			continue
		}
		e := events[0]
		if e.Sub != tc.wantSub {
			t.Errorf("%s: sub = %q, want %q", tc.name, e.Sub, tc.wantSub)
		}
		if tc.wantCredOK && e.Credential != "c" {
			t.Errorf("%s: credential = %q, want c", tc.name, e.Credential)
		}
		if !tc.wantCredOK && e.Credential != "" {
			t.Errorf("%s: credential = %q, want empty", tc.name, e.Credential)
		}
	}
}

// The line carries the redacted path (never on a CONNECT), the normalized
// host, the dial address and both byte counts.
func TestRecordPathHostAndCounts(t *testing.T) {
	sink := &captureSink{}
	r := recordRequest(http.MethodGet, "http://up.test/x?a=1#f")
	recordBinding(sink).Record(r, pipeline.RequestOutcome{
		Status: 200, DialAddr: "127.0.0.1:9443", BytesUp: 3, BytesDown: 5,
	})
	e := sink.forVM("vm-r")[0]
	if e.Path != "/x" {
		t.Errorf("path = %q, want /x (no query)", e.Path)
	}
	if e.Host != "up.test" {
		t.Errorf("host = %q, want up.test", e.Host)
	}
	if e.DialAddr != "127.0.0.1:9443" {
		t.Errorf("dial_addr = %q, want 127.0.0.1:9443", e.DialAddr)
	}
	if e.BytesUp != 3 || e.BytesDown != 5 {
		t.Errorf("bytes = %d/%d, want 3/5", e.BytesUp, e.BytesDown)
	}
	if e.Status != 200 || e.Method != http.MethodGet {
		t.Errorf("status/method = %d/%s, want 200/GET", e.Status, e.Method)
	}

	sink2 := &captureSink{}
	recordBinding(sink2).Record(recordRequest(http.MethodConnect, "http://up.test:443"),
		pipeline.RequestOutcome{Status: 200, Tunnel: true, DialAddr: "up.test:443"})
	if e := sink2.forVM("vm-r")[0]; e.Path != "" {
		t.Errorf("CONNECT path = %q, want empty", e.Path)
	}
}

// Record drops the outcome of an aborted binding (the wrapper writes the one
// aborted line). A CONNECT that opened a Tunnel never reaches Record at all —
// the core marks its tunnelLog noRecord — so only its decrypted requests
// (Intercepted: true) leave events.
func TestRecordDrops(t *testing.T) {
	sink := &captureSink{}
	b := recordBinding(sink)
	b.aborted = true
	b.Record(recordRequest(http.MethodGet, "http://up.test/x"), pipeline.RequestOutcome{Status: 200})
	if n := len(sink.forVM("vm-r")); n != 0 {
		t.Errorf("aborted binding: %d events, want 0", n)
	}

	// A decrypted request on an intercepted tunnel records.
	sink2 := &captureSink{}
	recordBinding(sink2).Record(recordRequest(http.MethodGet, "http://up.test/x"),
		pipeline.RequestOutcome{Status: 200, Intercepted: true, DialAddr: "up.test:443"})
	if n := len(sink2.forVM("vm-r")); n != 1 {
		t.Errorf("decrypted request: %d events, want 1", n)
	}

	// An intercepted CONNECT the binding answered keeps its outcome.
	sink3 := &captureSink{}
	b3 := recordBinding(sink3)
	b3.Record(recordRequest(http.MethodConnect, "http://up.test:443"), pipeline.RequestOutcome{Status: 503, Intercepted: true, Code: CodeCredentialUnavailable})
	events := sink3.forVM("vm-r")
	if len(events) != 1 || events[0].Decision != CodeCredentialUnavailable {
		t.Errorf("refused intercept: %+v, want one %s line", events, CodeCredentialUnavailable)
	}
}

// An Intercept refusal the binding answered itself keeps its code on the
// CONNECT's own line: the answer never met the core's refusal writer.
func TestRecordInterceptRefusalCode(t *testing.T) {
	itls, _ := testInterceptTLS(t)
	cache := fakeCredCache(time.Now, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return nil, 0, fmt.Errorf("control plane down")
	})
	sink := &captureSink{}
	b := &vmBinding{vmID: "vm-r", sid: "sid-r", sink: sink, creds: cache, itls: itls}
	r := connectRequest("api.test", 443)
	if _, ok := b.Intercept(httptest.NewRecorder(), r, "api.test", 443, "api.test:443"); ok {
		t.Fatal("Intercept allowed a lookup error")
	}
	b.Record(r, pipeline.RequestOutcome{Status: 503, Tunnel: true})
	events := sink.forVM("vm-r")
	if len(events) != 1 {
		t.Fatalf("%d events, want 1", len(events))
	}
	if events[0].Decision != CodeCredentialUnavailable {
		t.Errorf("decision = %q, want %q", events[0].Decision, CodeCredentialUnavailable)
	}
}

// Exactly moca's JSON keys: the host agent drops a line with an unknown field.
func TestRecordEventJSONKeys(t *testing.T) {
	var buf syncBuffer
	b := recordBinding(NewJSONSink(&buf))
	b.Record(recordRequest(http.MethodGet, "https://api.test/api/x"), pipeline.RequestOutcome{
		Status: 200, DialAddr: "127.0.0.1:443",
		Note: outboundNote{credential: "c", sub: "s"},
	})
	var got map[string]any
	if err := json.Unmarshal(buf.bytes(), &got); err != nil {
		t.Fatalf("not one JSON line: %v (%q)", err, buf.bytes())
	}
	want := map[string]bool{
		"time": true, "via": true, "vm_id": true, "sid": true, "sub": true,
		"host": true, "dial_addr": true, "method": true, "path": true,
		"status": true, "bytes_up": true, "bytes_down": true,
		"credential": true, "decision": true,
	}
	if len(got) != len(want) {
		t.Errorf("key set = %v, want exactly %d keys", got, len(want))
	}
	for key := range want {
		if _, ok := got[key]; !ok {
			t.Errorf("audit line missing %q: %v", key, got)
		}
	}
	for key := range got {
		if !want[key] {
			t.Errorf("audit line carries unknown key %q", key)
		}
	}
}

// Through the real core path: a decrypted request whose tunnel injected a
// credential leaves one credential_injected line naming the credential and its
// subject — and the CONNECT itself leaves none.
func TestInterceptedRequestAuditsCredentialInjected(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
		return []Credential{{
			Name: "ci", Port: port, PathPrefix: "/api",
			Headers: []Header{{"Authorization", "Bearer x"}},
			Subject: "user-1",
		}}, 30 * time.Second, nil
	})

	reg, sink := newVMStackWithLimits(t, Limits{})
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
		t.Fatalf("guest handshake: %v", err)
	}
	fmt.Fprintf(tc, "GET /api/x HTTP/1.1\r\nHost: %s\r\nAuthorization: placeholder\r\n\r\n", authority)
	gresp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("read the decrypted answer: %v", err)
	}
	if gresp.StatusCode != http.StatusOK {
		t.Fatalf("decrypted answer = %d, want 200", gresp.StatusCode)
	}
	_ = gresp.Body.Close()

	e := sink.awaitEvent("vm-a", DecisionCredentialInjected)
	if e.Method != http.MethodGet || e.Status != http.StatusOK {
		t.Errorf("method/status = %s/%d, want GET/200", e.Method, e.Status)
	}
	if e.Credential != "ci" || e.Sub != "user-1" {
		t.Errorf("credential/sub = %q/%q, want ci/user-1", e.Credential, e.Sub)
	}
	if e.Path != "/api/x" {
		t.Errorf("path = %q, want /api/x", e.Path)
	}
	if e.DialAddr == "" {
		t.Error("dial_addr empty on an injected request")
	}
	for _, ev := range sink.forVM("vm-a") {
		if ev.Method == http.MethodConnect {
			t.Errorf("the CONNECT left its own line: %+v", ev)
		}
	}
}
