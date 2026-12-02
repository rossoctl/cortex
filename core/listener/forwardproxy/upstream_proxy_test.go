package forwardproxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/upstreamproxy"
)

// testParent is a fake parent HTTP proxy. It records each request line it
// gets. It answers a CONNECT with connectStatus and then echoes the tunnel,
// and an absolute-form request with the body "via-parent".
type testParent struct {
	srv           *httptest.Server
	connectStatus int
	mu            sync.Mutex
	seen          []string
}

func newTestParent(t *testing.T, connectStatus int) *testParent {
	t.Helper()
	p := &testParent{connectStatus: connectStatus}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.seen = append(p.seen, r.Method+" "+r.RequestURI)
		p.mu.Unlock()
		if r.Method != http.MethodConnect {
			_, _ = io.WriteString(w, "via-parent")
			return
		}
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\n\r\n", p.connectStatus, http.StatusText(p.connectStatus))
		if p.connectStatus != http.StatusOK {
			return
		}
		_, _ = io.Copy(c, rw)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *testParent) addr() string { return strings.TrimPrefix(p.srv.URL, "http://") }

func (p *testParent) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

func (p *testParent) parent(t *testing.T, noProxy string) *upstreamproxy.Parent {
	t.Helper()
	up, err := upstreamproxy.New(p.srv.URL, func(k string) string {
		if k == "NO_PROXY" {
			return noProxy
		}
		return ""
	})
	if err != nil {
		t.Fatalf("upstreamproxy.New: %v", err)
	}
	return up
}

// parentProxy builds a forward proxy with the given options and returns it
// with its session store.
func parentProxy(t *testing.T, opts ...Option) (*httptest.Server, *session.Store, *Server) {
	t.Helper()
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	srv, err := NewServer(outboundPipelineFromAuth(t, auth.New(auth.Config{})), store, nil, opts...)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(proxy.Close)
	return proxy, store, srv
}

// getVia sends a plain GET for target through the forward proxy.
func getVia(t *testing.T, proxy *httptest.Server, target string) (int, string) {
	t.Helper()
	pu, _ := url.Parse(proxy.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	resp, err := c.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// echoThrough writes ping into an open tunnel and wants it back.
func echoThrough(t *testing.T, conn net.Conn, br *bufio.Reader) {
	t.Helper()
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("tunnel echo = %q, %v; want ping", buf, err)
	}
}

// originServer is a direct origin on loopback that answers "origin".
func originServer(t *testing.T) *httptest.Server {
	t.Helper()
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "origin")
	}))
	t.Cleanup(o.Close)
	return o
}

func TestUpstreamProxy_PlainRequestGoesThroughParent(t *testing.T) {
	fp := newTestParent(t, http.StatusOK)
	proxy, _, _ := parentProxy(t, WithUpstreamProxy(fp.parent(t, "")))

	status, body := getVia(t, proxy, "http://example.test/x?q=1")
	if status != http.StatusOK || body != "via-parent" {
		t.Fatalf("GET = %d %q, want 200 via-parent", status, body)
	}
	if got := fp.requests(); len(got) != 1 || got[0] != "GET http://example.test/x?q=1" {
		t.Fatalf("parent saw %q, want one absolute-form GET", got)
	}
}

func TestUpstreamProxy_ConnectTunnelsThroughParent(t *testing.T) {
	fp := newTestParent(t, http.StatusOK)
	proxy, _, _ := parentProxy(t, WithUpstreamProxy(fp.parent(t, "")))

	line, br, conn := connectRaw(t, proxy, "example.test:443")
	defer conn.Close()
	if !strings.Contains(line, "200") {
		t.Fatalf("CONNECT = %q, want 200", line)
	}
	echoThrough(t, conn, br)
	if got := fp.requests(); len(got) != 1 || got[0] != "CONNECT example.test:443" {
		t.Fatalf("parent saw %q, want CONNECT example.test:443", got)
	}
}

func TestUpstreamProxy_RefusedConnectIs502(t *testing.T) {
	fp := newTestParent(t, http.StatusForbidden)
	proxy, store, _ := parentProxy(t, WithUpstreamProxy(fp.parent(t, "")))

	line, _, conn := connectRaw(t, proxy, "example.test:443")
	conn.Close()
	if !strings.Contains(line, "502") {
		t.Fatalf("CONNECT = %q, want 502", line)
	}
	v := store.View(session.DefaultSessionID)
	if v == nil || len(v.Events) != 2 {
		t.Fatalf("want a tunnel open and close row, got %+v", v)
	}
	cl := v.Events[1]
	if cl.StatusCode != http.StatusBadGateway || cl.Error == nil || cl.Error.Kind != "dial_failed" ||
		!strings.Contains(cl.Error.Message, "upstream proxy "+fp.addr()) || !strings.Contains(cl.Error.Message, "403") {
		t.Fatalf("close row = %d %+v, want 502 dial_failed naming the parent and its 403", cl.StatusCode, cl.Error)
	}
}

func TestUpstreamProxy_LoopbackAndNoProxyDirect(t *testing.T) {
	fp := newTestParent(t, http.StatusOK)
	proxy, _, _ := parentProxy(t, WithUpstreamProxy(fp.parent(t, "direct.test")))
	origin := originServer(t)

	if status, body := getVia(t, proxy, origin.URL+"/"); status != http.StatusOK || body != "origin" {
		t.Fatalf("loopback GET = %d %q, want 200 origin", status, body)
	}
	line, _, conn := connectRaw(t, proxy, strings.TrimPrefix(origin.URL, "http://"))
	conn.Close()
	if !strings.Contains(line, "200") {
		t.Fatalf("loopback CONNECT = %q, want 200", line)
	}

	// A NO_PROXY name: the CONNECT dials it directly (dialTCP), never the parent.
	echo := echoListener(t)
	var mu sync.Mutex
	var dialed []string
	inner := dialTCP
	dialTCP = func(network, addr string, d time.Duration) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		return inner(network, echo, d)
	}
	t.Cleanup(func() { dialTCP = inner })
	line, br, conn := connectRaw(t, proxy, "direct.test:443")
	defer conn.Close()
	if !strings.Contains(line, "200") {
		t.Fatalf("NO_PROXY CONNECT = %q, want 200", line)
	}
	echoThrough(t, conn, br)
	mu.Lock()
	if len(dialed) != 1 || dialed[0] != "direct.test:443" {
		t.Errorf("direct dials = %q, want [direct.test:443]", dialed)
	}
	mu.Unlock()
	if got := fp.requests(); len(got) != 0 {
		t.Fatalf("parent saw %q, want nothing", got)
	}
}

func TestUpstreamProxy_GuardDoesNotJudgeParent(t *testing.T) {
	g, err := egressguard.New(nil)
	if err != nil {
		t.Fatalf("egressguard.New: %v", err)
	}
	fp := newTestParent(t, http.StatusOK) // on 127.0.0.1, which the guard refuses
	proxy, _, _ := parentProxy(t, WithEgressGuard(g), WithUpstreamProxy(fp.parent(t, "10.0.0.0/8")))

	line, br, conn := connectRaw(t, proxy, "example.test:443")
	defer conn.Close()
	if !strings.Contains(line, "200") {
		t.Fatalf("CONNECT through parent = %q, want 200", line)
	}
	echoThrough(t, conn, br)
	if status, body := getVia(t, proxy, "http://example.test/"); status != http.StatusOK || body != "via-parent" {
		t.Fatalf("GET through parent = %d %q, want 200 via-parent", status, body)
	}

	// A direct (NO_PROXY) target in a private range keeps the guard.
	line, _, conn2 := connectRaw(t, proxy, "10.1.2.3:443")
	conn2.Close()
	if !strings.Contains(line, "403") {
		t.Fatalf("direct private CONNECT = %q, want 403", line)
	}
}

// TestLaptop_EnvProxyIgnoredWhenUnset is laptop regression test 1: with no
// listener.upstream_proxy, the proxy environment changes nothing.
func TestLaptop_EnvProxyIgnoredWhenUnset(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("NO_PROXY", "")
	proxy, _, srv := parentProxy(t)
	if tr := srv.Client.Transport.(*http.Transport); tr.Proxy != nil {
		t.Fatal("Transport.Proxy is set with no upstream_proxy, want nil")
	}
	if srv.UpstreamProxy != nil {
		t.Fatal("UpstreamProxy is set with no option, want nil")
	}
	origin := originServer(t)
	if status, body := getVia(t, proxy, origin.URL+"/"); status != http.StatusOK || body != "origin" {
		t.Fatalf("GET = %d %q, want 200 origin", status, body)
	}
	line, _, conn := connectRaw(t, proxy, strings.TrimPrefix(origin.URL, "http://"))
	conn.Close()
	if !strings.Contains(line, "200") {
		t.Fatalf("CONNECT = %q, want 200", line)
	}
}

// echoListener is a TCP echo server on loopback. It returns its address.
func echoListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}
