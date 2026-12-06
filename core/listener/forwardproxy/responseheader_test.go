package forwardproxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/plugintesting"
)

// timeoutProxy is a NewServer proxy built with opts, with b on every connection (none
// when b is nil).
func timeoutProxy(t *testing.T, b pipeline.Binding, opts ...Option) string {
	t.Helper()
	p, err := plugintesting.BuildPipeline(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(pipeline.NewHolder(p), nil, nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	if b != nil {
		bindAll(b)(ts.Config)
	}
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.URL
}

// An upstream that sends no headers within the timeout is unreachable: 502, in Cortex's
// shape without a binding and in the binding's shape with one.
func TestResponseHeaderTimeoutUnreachable(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(up.Close)
	t.Cleanup(func() { close(release) }) // runs first: the handler returns, then Close does not wait on it

	t.Run("no binding", func(t *testing.T) {
		resp, _ := viaProxyGet(t, timeoutProxy(t, nil, WithResponseHeaderTimeout(50*time.Millisecond)), up.URL+"/x")
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get(headerEgressError) != codeUpstreamUnreachable {
			t.Errorf("got %d %s=%q, want 502 upstream_unreachable", resp.StatusCode, headerEgressError, resp.Header.Get(headerEgressError))
		}
	})

	t.Run("binding", func(t *testing.T) {
		b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, refusal: func(a pipeline.Action, _ string) pipeline.Action {
			return pipeline.Action{Type: pipeline.Reject, Violation: &pipeline.Violation{
				Code: a.Violation.Code, Status: http.StatusBadGateway, Headers: http.Header{"X-Shape": {"binding"}},
			}}
		}}
		resp, _ := viaProxyGet(t, timeoutProxy(t, b, WithResponseHeaderTimeout(50*time.Millisecond)), up.URL+"/x")
		if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("X-Shape") != "binding" {
			t.Errorf("got %d %v, want 502 with X-Shape: binding", resp.StatusCode, resp.Header)
		}
	})
}

// Without the option the transport has no time-to-headers ceiling.
func TestNoResponseHeaderTimeoutByDefault(t *testing.T) {
	srv, err := NewServer(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := srv.Client.Transport.(*http.Transport).ResponseHeaderTimeout; d != 0 {
		t.Errorf("ResponseHeaderTimeout = %v, want 0", d)
	}
}

// countingListener counts the connections it accepts.
type countingListener struct {
	net.Listener
	n atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

// Under RequireBinding a request with no binding is refused with 403 no_binding and
// dials nothing; a bound request passes.
func TestRequireBindingRefusesUnbound(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	ln := &countingListener{Listener: up.Listener}
	up.Listener = ln
	up.Start()
	t.Cleanup(up.Close)
	require := func(s *Server) { s.RequireBinding = true }

	proxyURL := bindingProxy(t, nil, require)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(proxyURL))}}
	presp, err := c.Get(up.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	assertCortexRefusal(t, presp, http.StatusForbidden, "no_binding")
	_ = presp.Body.Close()

	raw, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	target := up.Listener.Addr().String()
	if _, err := fmt.Fprintf(raw, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatal(err)
	}
	cresp, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	assertCortexRefusal(t, cresp, http.StatusForbidden, "no_binding")
	if n := ln.n.Load(); n != 0 {
		t.Errorf("upstream accepted %d connections, want 0", n)
	}

	bound := bindingProxy(t, &testBinding{c: pipeline.Caller{SessionID: "vm-1"}}, require)
	if resp, _ := viaProxyGet(t, bound, up.URL+"/x"); resp.StatusCode != http.StatusOK {
		t.Errorf("bound: status %d, want 200", resp.StatusCode)
	}
}

// allowFunc is an egressallow.Allower from a func.
type allowFunc func(dest, scheme string) bool

func (f allowFunc) Allows(dest, scheme string) bool { return f(dest, scheme) }

// Server.EgressAllow takes any Allower.
func TestEgressAllowTakesAnAllower(t *testing.T) {
	proxyURL := bindingProxy(t, nil, func(s *Server) {
		s.EgressAllow = allowFunc(func(dest, _ string) bool { return dest == "ok.test:80" })
	})
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(proxyURL))}}
	resp, err := c.Get("http://off.test/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertCortexRefusal(t, resp, http.StatusForbidden, "destination_denied")
	_, _ = io.Copy(io.Discard, resp.Body)
}
