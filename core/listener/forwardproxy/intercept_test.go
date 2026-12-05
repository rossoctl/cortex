package forwardproxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/plugintesting"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// interceptProxy is bindingProxy over the caller's own store, so a test can
// assert on the rows a bound CONNECT records.
func interceptProxy(t *testing.T, store *session.Store, b pipeline.Binding, configure func(*Server)) (proxyURL string) {
	t.Helper()
	p, err := plugintesting.BuildPipeline(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		OutboundPipeline: pipeline.NewHolder(p),
		Sessions:         store,
		Client:           &http.Client{Transport: &http.Transport{Proxy: nil}},
	}
	if configure != nil {
		configure(srv)
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	if b != nil {
		bindAll(b)(ts.Config)
	}
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.URL
}

// fakeTunnel is a test Tunnel: a leaf from its own ephemeral CA, roots it is
// handed, and an Outbound that counts and allows.
type fakeTunnel struct {
	cert     func(string) (*tls.Certificate, error)
	roots    *x509.CertPool
	outbound atomic.Int32
}

func (f *fakeTunnel) TLS() pipeline.TunnelTLS {
	return pipeline.TunnelTLS{
		Certificate: f.cert,
		NextProtos:  []string{"http/1.1"},
		RootCAs:     f.roots,
		MinVersion:  tls.VersionTLS12,
	}
}

func (f *fakeTunnel) Outbound(_ http.ResponseWriter, _ *http.Request) (any, bool) {
	f.outbound.Add(1)
	return nil, true
}

// newTunnelFor mints a Tunnel whose guest leaf comes from a fresh ephemeral
// CA, and returns that CA's pool so a guest can trust it.
func newTunnelFor(t *testing.T, roots *x509.CertPool) (*fakeTunnel, *x509.CertPool) {
	t.Helper()
	src, err := tlsbridge.NewEphemeralSource()
	if err != nil {
		t.Fatalf("NewEphemeralSource: %v", err)
	}
	m := tlsbridge.NewMinter(src, tlsbridge.MinterOpts{})
	ca, _ := src.Issuer()
	guestRoots := x509.NewCertPool()
	guestRoots.AddCert(ca)
	return &fakeTunnel{cert: m.GetCertificateForHost, roots: roots}, guestRoots
}

// interceptConnect writes a CONNECT to target through proxyURL and reads its
// answer. The caller owns the returned conn.
func interceptConnect(t *testing.T, proxyURL, target string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	raw, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := fmt.Fprintf(raw, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(raw)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	return raw, br, resp
}

// readFailsFast reports whether a read on c fails for a reason other than the
// deadline: a closed connection, not one that is still open and tunnelled.
func readFailsFast(t *testing.T, c net.Conn) error {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	_, err := c.Read(buf)
	if err == nil {
		t.Fatal("a read on a connection that should be closed returned a byte")
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("the connection is still open — the failure fell back to an opaque tunnel: %v", err)
	}
	return err
}

// A bound CONNECT the binding leaves opaque stays opaque even for a host the
// bridge would intercept: no peek, no verdict, no bridge attempt (review focus
// 1). The guest completes a handshake with the origin's own certificate.
func TestIntercept_NilTunnelStaysOpaque(t *testing.T) {
	procs := newFakeProcs(freshProc(100, 1, exeClaude))
	store := session.New(0, 0, 0)
	defer store.Close()
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}}
	sc := newBridgeSceneWith(t, store, procs, []func(*http.Server){bindAll(b)})

	bridged, err := sc.handshake(t, procs, 100, sc.refusing)
	if err != nil {
		t.Fatalf("the guest could not complete a handshake to the origin through the opaque tunnel: %v", err)
	}
	if bridged {
		t.Fatal("the bridge read a CONNECT the binding left opaque")
	}
	if n := b.intercepts.Load(); n != 1 {
		t.Errorf("intercepts = %d, want 1", n)
	}
	if got := sc.server.bridgeAttempts.Load(); got != 0 {
		t.Errorf("bridge attempts = %d, want 0: the bridge was consulted for a bound CONNECT", got)
	}
	eventually(t, store, func() bool {
		return slices.Contains(tunnelReasons(store, "vm-1"), pipeline.TunnelBindingOpaque)
	}, "a binding-opaque tunnel row under vm-1")
}

// Intercept's arguments are the checked host, port and dial address.
func TestIntercept_GetsTheCheckedAddress(t *testing.T) {
	procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
	store := session.New(0, 0, 0)
	defer store.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}}
	proxyURL, backendURL, _ := newProcessProxy(t, store, procs, nil, bindAll(b))
	target := strings.TrimPrefix(backendURL, "http://")
	raw, resp := rawConnect(t, procs, proxyURL, target, 100)
	defer func() { _ = raw.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	if n := b.intercepts.Load(); n != 1 {
		t.Fatalf("intercepts = %d, want 1", n)
	}
	got := b.sawIntercept[0]
	if got.host != hostOnly(target) || got.port != portOf(target) || got.dialAddr != target {
		t.Errorf("Intercept got (%q, %d, %q), want (%q, %s, %q)", got.host, got.port, got.dialAddr, hostOnly(target), port, target)
	}
}

// A binding that answers the CONNECT itself is the answer, and nothing is
// dialed: no dial, no connection to the upstream.
func TestIntercept_RefusalAnswersAndDialsNothing(t *testing.T) {
	procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
	store := session.New(0, 0, 0)
	defer store.Close()
	dials := countDials(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepts atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			_ = c.Close()
		}
	}()
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(w http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			http.Error(w, "no credential", http.StatusForbidden)
			return nil, false
		},
	}
	proxyURL, _, _ := newProcessProxy(t, store, procs, nil, bindAll(b))
	raw, resp := rawConnect(t, procs, proxyURL, ln.Addr().String(), 100)
	defer func() { _ = raw.Close() }()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("CONNECT answered %d, want the binding's 403", resp.StatusCode)
	}
	if dials.Load() != 0 || accepts.Load() != 0 {
		t.Errorf("dials = %d, upstream connections = %d; want none and none", dials.Load(), accepts.Load())
	}
	eventually(t, store, func() bool {
		return slices.Contains(tunnelReasons(store, "vm-1"), pipeline.TunnelInterceptRefused)
	}, "an intercept-refused tunnel row under vm-1")
}

// A binding that returns false without writing its own answer is broken, but
// the client must still get the 403 the rows record — not net/http's implicit
// 200.
func TestIntercept_UnwrittenRefusalGetsA403(t *testing.T) {
	procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
	store := session.New(0, 0, 0)
	defer store.Close()
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(http.ResponseWriter, *http.Request, string, int, string) (pipeline.Tunnel, bool) {
			return nil, false
		},
	}
	proxyURL, _, _ := newProcessProxy(t, store, procs, nil, bindAll(b))
	raw, resp := rawConnect(t, procs, proxyURL, "example.test:443", 100)
	defer func() { _ = raw.Close() }()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("CONNECT answered %d, want 403: an unwritten refusal must not become an implicit 200", resp.StatusCode)
	}
	eventually(t, store, func() bool {
		return slices.Contains(tunnelReasons(store, "vm-1"), pipeline.TunnelInterceptRefused)
	}, "an intercept-refused tunnel row under vm-1")
}

// A binding that wrote a body but no WriteHeader has already committed
// net/http's implicit 200: the client keeps that answer, and the rows record
// the 200, not a 403 written after body bytes.
func TestIntercept_BodyOnlyRefusalKeepsTheWrittenAnswer(t *testing.T) {
	procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
	store := session.New(0, 0, 0)
	defer store.Close()
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(w http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			_, _ = w.Write([]byte("no"))
			return nil, false
		},
	}
	proxyURL, _, _ := newProcessProxy(t, store, procs, nil, bindAll(b))
	raw, resp := rawConnect(t, procs, proxyURL, "example.test:443", 100)
	defer func() { _ = raw.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want the implicit 200 the binding's body committed", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "no" {
		t.Fatalf("body = %q, want the binding's own %q", body, "no")
	}
	eventually(t, store, func() bool {
		return slices.Contains(tunnelReasons(store, "vm-1"), pipeline.TunnelInterceptRefused)
	}, "an intercept-refused tunnel row under vm-1")
}

// The intercepted tunnel serves the guest end to end: the upstream verifies,
// the guest handshakes against the minted leaf, and the decrypted request is
// answered. That the 200 comes only after the verify is pinned event-based by
// TestIntercept_UnverifiedUpstreamAnswers502: an unverifiable upstream is
// answered 502, never a 200 first.
func TestIntercept_TunnelServesTheDecryptedRequest(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	src, err := tlsbridge.NewEphemeralSource()
	if err != nil {
		t.Fatalf("NewEphemeralSource: %v", err)
	}
	m := tlsbridge.NewMinter(src, tlsbridge.MinterOpts{})
	ca, _ := src.Issuer()
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	upleaf, err := m.GetCertificateForHost("127.0.0.1")
	if err != nil {
		t.Fatalf("mint the upstream leaf: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	handshaked := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		// The verify leg: a TLS handshake, no request. No request ever arrives
		// on this connection — the handshake alone is the verify.
		srv := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*upleaf}, NextProtos: []string{"http/1.1"}})
		if err := srv.Handshake(); err != nil {
			_ = c.Close()
			return
		}
		close(handshaked)
		_ = srv.Close()
	}()

	tun, guestRoots := newTunnelFor(t, roots)
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
		return tun, true
	}}
	// Until T3, a decrypted request still rides the proxy's own client, so that
	// client must trust the origin.
	proxyURL := interceptProxy(t, store, b, func(s *Server) {
		s.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	})

	raw, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := fmt.Fprintf(raw, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr(), ln.Addr()); err != nil {
		t.Fatal(err)
	}
	<-handshaked
	// The decrypted request arrives on the proxy's own client until T3, so the
	// origin serves it over a fresh TLS connection.
	hs := &http.Server{
		Handler:   http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{*upleaf}},
	}
	t.Cleanup(func() { _ = hs.Close() })
	go func() { _ = hs.ServeTLS(ln, "", "") }()
	resp, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatalf("read the 200 after the handshake: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := tls.Client(raw, &tls.Config{ServerName: "127.0.0.1", RootCAs: guestRoots})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("guest handshake: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+"/x", nil)
	if err := req.Write(tc); err != nil {
		t.Fatal(err)
	}
	gresp, err := http.ReadResponse(bufio.NewReader(tc), req)
	if err != nil {
		t.Fatalf("read the decrypted answer: %v", err)
	}
	body, _ := io.ReadAll(gresp.Body)
	_ = gresp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("decrypted answer = %q, want ok", body)
	}
}

// An upstream the tunnel's roots cannot verify is answered 502
// upstream_unverified before the 200, with fail_closed off (review focus 2).
func TestIntercept_UnverifiedUpstreamAnswers502(t *testing.T) {
	procs := newFakeProcs(freshProc(100, 1, exeClaude))
	store := session.New(0, 0, 0)
	defer store.Close()
	// Roots that trust nothing the origin presents.
	tun, _ := newTunnelFor(t, x509.NewCertPool())
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	sc := newBridgeSceneWith(t, store, procs, []func(*http.Server){bindAll(b)})
	if sc.engine.FailClosed {
		t.Fatal("the scene's bridge is fail-closed; this test needs it off")
	}

	raw, _, resp := connectAs(t, procs, sc.proxyURL, sc.target, 100)
	defer func() { _ = raw.Close() }()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT answered %d, want 502", resp.StatusCode)
	}
	// The binding shapes the refusal itself (Refusal), so the answer carries the
	// code in its body rather than the no-binding egress header.
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), pipeline.ErrorKindUpstreamUnverified) {
		t.Errorf("refusal body = %q, want the code %q", body, pipeline.ErrorKindUpstreamUnverified)
	}
	eventually(t, store, func() bool {
		return slices.Contains(tunnelReasons(store, "vm-1"), pipeline.TunnelOriginUnverified)
	}, "an origin-unverified tunnel row under vm-1")
}

// A guest SNI that names another host ends the connection; there is no opaque
// tunnel to fall back on.
func TestIntercept_SNIMismatchEndsConnection(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(origin.Close)
	// Roots that trust the origin, so the upstream leg succeeds.
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	tun, guestRoots := newTunnelFor(t, roots)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	proxyURL := interceptProxy(t, store, b, nil)
	target := strings.TrimPrefix(origin.URL, "https://")

	raw, _, resp := interceptConnect(t, proxyURL, target)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := tls.Client(raw, &tls.Config{ServerName: "other.test", RootCAs: guestRoots})
	if err := tc.Handshake(); err == nil {
		t.Fatal("a handshake with an SNI for another host succeeded")
	}
	readFailsFast(t, raw)
	eventually(t, store, func() bool {
		return slices.Contains(tunnelReasons(store, "vm-1"), pipeline.TunnelSNIMismatch)
	}, "an sni-mismatch tunnel row under vm-1")
}

// A first byte that is not a TLS ClientHello ends the connection; the upstream
// sees no request and there is no opaque tunnel.
func TestIntercept_NonTLSFirstByteEndsConnection(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	var hits atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("OK"))
	}))
	t.Cleanup(origin.Close)
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	tun, _ := newTunnelFor(t, roots)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	proxyURL := interceptProxy(t, store, b, nil)
	target := strings.TrimPrefix(origin.URL, "https://")

	raw, _, resp := interceptConnect(t, proxyURL, target)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	if _, err := raw.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	readFailsFast(t, raw)
	eventually(t, store, func() bool {
		return slices.Contains(tunnelReasons(store, "vm-1"), pipeline.TunnelRefusedNonTLS)
	}, "a refused-non-tls tunnel row under vm-1")
	if n := hits.Load(); n != 0 {
		t.Errorf("the origin served %d requests, want none", n)
	}
}
