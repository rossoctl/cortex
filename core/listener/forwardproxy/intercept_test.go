package forwardproxy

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
	"slices"
	"strings"
	"sync"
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

// interceptProxyPipeline is interceptProxy over a caller-chosen plugin list,
// so a test can assert on the outcome a request's Finisher saw.
func interceptProxyPipeline(t *testing.T, store *session.Store, b pipeline.Binding, plugins []pipeline.Plugin, configure func(*Server)) (proxyURL string) {
	t.Helper()
	p, err := plugintesting.BuildPipeline(plugins)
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
// handed, and an Outbound that counts and allows. refuse, when set, answers
// the request itself and reports ok false.
type fakeTunnel struct {
	cert     func(string) (*tls.Certificate, error)
	roots    *x509.CertPool
	outbound atomic.Int32
	refuse   func(w http.ResponseWriter, r *http.Request)
	// inject, when set, is what Outbound sets on the request, standing in
	// for a driver's credential headers.
	inject map[string]string
	// note, when set, is what Outbound returns, standing in for a driver's
	// audit note (#2089).
	note any
}

func (f *fakeTunnel) TLS() pipeline.TunnelTLS {
	return pipeline.TunnelTLS{
		Certificate: f.cert,
		NextProtos:  []string{"http/1.1"},
		RootCAs:     f.roots,
		MinVersion:  tls.VersionTLS12,
	}
}

func (f *fakeTunnel) Outbound(w http.ResponseWriter, r *http.Request) (any, bool) {
	f.outbound.Add(1)
	if f.refuse != nil {
		f.refuse(w, r)
		return nil, false
	}
	for name, value := range f.inject {
		r.Header.Set(name, value)
	}
	return f.note, true
}

// interceptOrigin is a TLS origin whose certificate comes from a fresh
// ephemeral CA: roots is the pool that verifies it, accepts counts the TCP
// connections the origin took.
type interceptOrigin struct {
	url     string
	roots   *x509.CertPool
	accepts *atomic.Int32
	hits    atomic.Int32
}

// newInterceptOrigin starts one HTTPS origin whose handler counts the
// requests it served.
func newInterceptOrigin(t *testing.T, h http.HandlerFunc) *interceptOrigin {
	t.Helper()
	src, err := tlsbridge.NewEphemeralSource()
	if err != nil {
		t.Fatalf("NewEphemeralSource: %v", err)
	}
	m := tlsbridge.NewMinter(src, tlsbridge.MinterOpts{})
	ca, _ := src.Issuer()
	leaf, err := m.GetCertificateForHost("127.0.0.1")
	if err != nil {
		t.Fatalf("mint the origin leaf: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o := &interceptOrigin{url: "https://" + ln.Addr().String()}
	o.roots = x509.NewCertPool()
	o.roots.AddCert(ca)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			o.hits.Add(1)
			if h != nil {
				h(w, r)
				return
			}
			_, _ = w.Write([]byte("ok"))
		}),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{*leaf}},
	}
	t.Cleanup(func() { _ = srv.Close() })
	cl := &countingListener{Listener: ln}
	o.accepts = &cl.n
	go func() { _ = srv.ServeTLS(cl, "", "") }()
	return o
}

// guestTLS handshakes the guest leg of an intercepted CONNECT whose 200 was
// already read on raw.
func guestTLS(t *testing.T, raw net.Conn, guestRoots *x509.CertPool, host string) *tls.Conn {
	t.Helper()
	tc := tls.Client(raw, &tls.Config{ServerName: host, RootCAs: guestRoots})
	if err := tc.Handshake(); err != nil {
		t.Fatalf("guest handshake: %v", err)
	}
	return tc
}

// guestGet writes one GET over the guest leg and returns its response.
func guestGet(t *testing.T, tc *tls.Conn, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := req.Write(tc); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), req)
	if err != nil {
		t.Fatalf("read the decrypted answer: %v", err)
	}
	return resp
}

// singleConnListener hands one already-accepted conn to http.Serve.
type singleConnListener struct {
	c    net.Conn
	done bool
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	if l.done {
		return nil, net.ErrClosed
	}
	l.done = true
	return l.c, nil
}
func (l *singleConnListener) Close() error   { return nil }
func (l *singleConnListener) Addr() net.Addr { return l.c.RemoteAddr() }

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

// The guest gets its 200 only after the upstream's TLS handshake verified, and
// the decrypted request is served on that one connection.
func TestIntercept_TunnelVerifiesUpstreamBefore200(t *testing.T) {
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
	release := make(chan struct{})
	var up *tls.Conn
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		// Hold the upstream handshake: while it waits, the guest must not have
		// its 200. No request is sent on this connection — the handshake alone
		// is the verify.
		<-release
		srv := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*upleaf}, NextProtos: []string{"http/1.1"}})
		if err := srv.Handshake(); err != nil {
			_ = c.Close()
			return
		}
		up = srv
		close(handshaked)
		// The decrypted requests ride THIS connection: the origin serves HTTP
		// on it, and no other connection is ever accepted.
		_ = (&http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})}).Serve(&singleConnListener{c: srv})
	}()

	tun, guestRoots := newTunnelFor(t, roots)
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
		return tun, true
	}}
	// The proxy's own client trusts nothing here on purpose: a decrypted request
	// routed through it would fail its verify. The tunnel's one handshaked
	// connection is the only leg that verifies against roots.
	proxyURL := interceptProxy(t, store, b, func(s *Server) {
		s.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
	})

	raw, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := fmt.Fprintf(raw, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr(), ln.Addr()); err != nil {
		t.Fatal(err)
	}
	// No 200 while the upstream handshake is held.
	_ = raw.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := raw.Read(make([]byte, 1)); err == nil {
		t.Fatal("the guest got its 200 before the upstream was verified")
	}
	_ = raw.SetReadDeadline(time.Time{})
	close(release)
	<-handshaked
	if up == nil {
		t.Fatal("the upstream handshake did not complete")
	}
	resp, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatalf("read the 200 after the handshake: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	gresp := guestGet(t, tc, "https://"+ln.Addr().String()+"/x")
	body, _ := io.ReadAll(gresp.Body)
	_ = gresp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("decrypted answer = %q, want ok", body)
	}
	if n := tun.outbound.Load(); n != 1 {
		t.Errorf("Outbound ran %d times, want 1", n)
	}
}

// Every decrypted request of one Tunnel rides that Tunnel's single handshaked
// upstream connection: the proxy's own client is never the sender, and the
// origin takes no second TCP connection. The tunnel's Outbound hook runs once
// per request, after the pipeline, as the step before the send.
func TestIntercept_DecryptedRequestsRideTheTunnelsConnection(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	origin := newInterceptOrigin(t, nil)
	tun, guestRoots := newTunnelFor(t, origin.roots)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	proxyURL := interceptProxy(t, store, b, func(s *Server) {
		s.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
	})
	raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	for _, path := range []string{"/a", "/b"} {
		r := guestGet(t, tc, origin.url+path)
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if string(body) != "ok" {
			t.Errorf("GET %s: answer %q (status %d), want ok", path, body, r.StatusCode)
		}
	}
	if n := origin.accepts.Load(); n != 1 {
		t.Errorf("the origin took %d TCP connections, want 1: the decrypted requests did not ride the tunnel's connection", n)
	}
	if n := tun.outbound.Load(); n != 2 {
		t.Errorf("Outbound ran %d times, want 2", n)
	}
}

// A decrypted request on an intercepted tunnel never hops: the hop's gateway
// would replace the tunnel's own verified connection and skip its rules, so
// the request rides the tunnel even with a Hop configured (#2388 review).
func TestIntercept_HopNeverTakesATunneledRequest(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	origin := newInterceptOrigin(t, nil)
	tun, guestRoots := newTunnelFor(t, origin.roots)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	hop := NewHop("127.0.0.1:1", hopTestToken) // nothing listens there
	hop.ready.Store(true)
	proxyURL := interceptProxy(t, store, b, func(s *Server) { s.Hop = hop })
	raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	r := guestGet(t, tc, origin.url+"/a")
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("decrypted answer = %d %q, want 200 ok: the request went to the hop, not the tunnel", r.StatusCode, body)
	}
	if n := tun.outbound.Load(); n != 1 {
		t.Errorf("Outbound ran %d times, want 1", n)
	}
}

// A decrypted request that meets a 3xx is handed to the guest as-is: the
// tunnel's client never follows the redirect, so the credential headers the
// pipeline injected on the original path are not re-sent on another one.
func TestIntercept_RedirectIsAnsweredNotFollowed(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	var hits atomic.Int64
	origin := newInterceptOrigin(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("followed"))
	})
	tun, guestRoots := newTunnelFor(t, origin.roots)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	proxyURL := interceptProxy(t, store, b, nil)
	raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	r := guestGet(t, tc, origin.url+"/a")
	_, _ = io.ReadAll(r.Body)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusFound {
		t.Fatalf("the guest got status %d, want 302: the tunnel's client followed the redirect", r.StatusCode)
	}
	if loc := r.Header.Get("Location"); loc != "/elsewhere" {
		t.Errorf("Location = %q, want /elsewhere", loc)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("the origin served %d requests, want 1: the redirect was followed inside the tunnel", n)
	}
	if n := tun.outbound.Load(); n != 1 {
		t.Errorf("Outbound ran %d times, want 1", n)
	}
}

// An upstream that drops the connection after a request does not strand the
// tunnel: the next decrypted request dials a fresh connection that verifies
// against the tunnel's roots, and the guest never sees the internal dial
// state (#2388 review).
func TestIntercept_UpstreamDropRedialsVerified(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	origin := newInterceptOrigin(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close") // the origin hangs up each time
		_, _ = w.Write([]byte("ok"))
	})
	tun, guestRoots := newTunnelFor(t, origin.roots)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	proxyURL := interceptProxy(t, store, b, nil)
	raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	for _, path := range []string{"/a", "/b"} {
		r := guestGet(t, tc, origin.url+path)
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatalf("GET %s: answer %d %q, want 200 ok — the dropped upstream stranded the tunnel", path, r.StatusCode, body)
		}
	}
	if n := origin.accepts.Load(); n < 2 {
		t.Errorf("the origin took %d TCP connections, want at least 2: no fresh connection was dialed", n)
	}
}

// Outbound returning ok false is the answer: the guest gets the tunnel's own
// response, the origin serves nothing, and the row records the refusal as a
// delivered answer (the 426 rule), not as a failed exchange (#2388 review).
func TestIntercept_OutboundRefusalAnswersAndSendsNothing(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	origin := newInterceptOrigin(t, nil)
	tun, guestRoots := newTunnelFor(t, origin.roots)
	tun.refuse = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no credential", http.StatusForbidden)
	}
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	fin := &outcomeRecorder{}
	proxyURL := interceptProxyPipeline(t, store, b, []pipeline.Plugin{fin}, func(s *Server) {
		s.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
	})
	raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	r := guestGet(t, tc, origin.url+"/x")
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("decrypted answer = %d %q, want the tunnel's 403", r.StatusCode, body)
	}
	if n := origin.hits.Load(); n != 0 {
		t.Errorf("the origin served %d requests, want none", n)
	}
	if n := tun.outbound.Load(); n != 1 {
		t.Errorf("Outbound ran %d times, want 1", n)
	}
	if got := fin.seen(); got.FinalAction != pipeline.OutcomeAllow || got.StatusCode != http.StatusForbidden {
		t.Errorf("outcome = %v/%d, want allow/403 — a tunnel refusal is a policy answer, not a failed exchange",
			got.FinalAction, got.StatusCode)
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
	outcomes := make(chan pipeline.RequestOutcome, 4)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
		record: func(o pipeline.RequestOutcome) { outcomes <- o },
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
	// The refused CONNECT never opens the tunnel, so no decrypted request can
	// Record: the CONNECT itself must leave its one outcome (#2089).
	// The outcome is recorded before the 502 is written, so it is already
	// queued when the response arrives; a hang ends at go test's -timeout.
	o := <-outcomes
	if o.Status != http.StatusBadGateway || !o.Tunnel || o.Code != pipeline.ErrorKindUpstreamUnverified {
		t.Errorf("Record outcome = %+v, want a 502 tunnel outcome coded %q", o, pipeline.ErrorKindUpstreamUnverified)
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
	outcomes := make(chan pipeline.RequestOutcome, 4)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
		record: func(o pipeline.RequestOutcome) { outcomes <- o },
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
	// The mismatched SNI is the tunnel's one outcome (#2089): no decrypted
	// request follows a refused handshake, so the CONNECT records it itself.
	// The outcome is recorded inside the refused handshake, so it is already
	// queued once Handshake returns; a hang ends at go test's -timeout.
	o := <-outcomes
	if o.Status != http.StatusMisdirectedRequest || !o.Tunnel || o.Code != pipeline.ErrorKindMisdirectedRequest {
		t.Errorf("Record outcome = %+v, want a 421 tunnel outcome coded %q", o, pipeline.ErrorKindMisdirectedRequest)
	}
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
	outcomes := make(chan pipeline.RequestOutcome, 4)
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
		record: func(o pipeline.RequestOutcome) { outcomes <- o },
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
	// The CONNECT's one outcome (#2089): the non-TLS close records it. Arming
	// noRecord before the hijack dropped it (round-2 review); the read blocks
	// until the close's record lands, and go test's -timeout ends a hang.
	o := <-outcomes
	if o.Status != http.StatusOK || !o.Tunnel {
		t.Errorf("Record outcome = %+v, want {Status 200, Tunnel true}", o)
	}
}

// headerSnoop is a plugin that keeps a copy of every request header set it
// saw, standing in for every recorder.
type headerSnoop struct {
	mu  sync.Mutex
	saw []http.Header
}

func (*headerSnoop) Name() string                              { return "header-probe" }
func (*headerSnoop) Capabilities() pipeline.PluginCapabilities { return pipeline.PluginCapabilities{} }

func (p *headerSnoop) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	p.mu.Lock()
	p.saw = append(p.saw, pctx.Headers.Clone())
	p.mu.Unlock()
	return pipeline.Action{Type: pipeline.Continue}
}

func (*headerSnoop) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// A header the tunnel's Outbound sets must never reach a plugin or the session
// store's rows: Outbound runs after the pipeline and every recorder, so the
// injected credential stays between the tunnel and the upstream (review focus
// 3 of plan #2088). The origin does see the header — that is the control that
// pins the injection ran.
func TestIntercept_OutboundHeaderNeverReachesAPluginOrTheRows(t *testing.T) {
	const headerName = "X-Test-Cred"
	const headerValue = "sekrit-cred-value"
	var originSaw atomic.Value
	origin := newInterceptOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		originSaw.Store(r.Header.Get(headerName))
		_, _ = w.Write([]byte("ok"))
	})
	store := session.New(0, 0, 0)
	defer store.Close()
	tun, guestRoots := newTunnelFor(t, origin.roots)
	tun.inject = map[string]string{headerName: headerValue}
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		intercept: func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		},
	}
	probe := &headerSnoop{}
	proxyURL := interceptProxy(t, store, b, func(s *Server) {
		p, err := plugintesting.BuildPipeline([]pipeline.Plugin{probe})
		if err != nil {
			t.Fatal(err)
		}
		s.OutboundPipeline = pipeline.NewHolder(p)
	})

	raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	r := guestGet(t, tc, origin.url+"/x")
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("decrypted answer = %d %q, want 200 ok", r.StatusCode, body)
	}

	// Control: the header reached the origin, so the injection ran.
	if got, _ := originSaw.Load().(string); got != headerValue {
		t.Fatalf("the origin saw %q, want the injected %q: the injection never ran", got, headerValue)
	}
	// The plugin saw the request, but never the header.
	probe.mu.Lock()
	saw := slices.Clone(probe.saw)
	probe.mu.Unlock()
	if len(saw) == 0 {
		t.Fatal("the plugin saw no request; the probe never ran")
	}
	for i, h := range saw {
		if got := h.Get(headerName); got != "" {
			t.Errorf("the plugin's copy of request %d holds %s: %q", i, headerName, got)
		}
	}
	// No recorded row holds the header name or its value.
	for _, e := range store.View("vm-1").Events {
		row, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(row), headerName) || strings.Contains(string(row), headerValue) {
			t.Errorf("a recorded row holds the injected header: %s", row)
		}
	}
}
