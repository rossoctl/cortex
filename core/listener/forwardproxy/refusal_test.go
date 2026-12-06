package forwardproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/plugintesting"
	"github.com/rossoctl/cortex/core/session"
)

// refusingPlugin refuses each request (or, with response, each response) with its action.
// It lets a CONNECT through unless connect is set, so a bridged request reaches it. With
// mcp it marks the request as an MCP call first, so the MCP rewrite applies.
type refusingPlugin struct {
	connect, mcp, response bool
	action                 pipeline.Action
}

func (refusingPlugin) Name() string { return "refuser" }
func (refusingPlugin) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{Description: "test"}
}
func (p refusingPlugin) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	if p.response || (pctx.Method == http.MethodConnect && !p.connect) {
		return pipeline.Action{Type: pipeline.Continue}
	}
	if p.mcp {
		pctx.Extensions.MCP = &pipeline.MCPExtension{Method: "tools/call", RPCID: float64(7)}
	}
	return p.refusal()
}
func (p refusingPlugin) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	if !p.response {
		return pipeline.Action{Type: pipeline.Continue}
	}
	return p.refusal()
}
func (p refusingPlugin) refusal() pipeline.Action {
	if p.action.Violation != nil {
		return p.action
	}
	return pipeline.DenyStatus(http.StatusForbidden, "test.denied", "denied by the test")
}

// markerBinding admits every request as vm-1 and answers every refusal with status 499
// and the header X-Test-Refusal: "<code> <host>".
func markerBinding() *testBinding {
	return &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, refusal: func(a pipeline.Action, host string) pipeline.Action {
		h := http.Header{}
		h.Set("X-Test-Refusal", a.Violation.Code+" "+host)
		return pipeline.Action{Type: pipeline.Reject, Violation: &pipeline.Violation{Status: 499, Code: a.Violation.Code, Headers: h}}
	}}
}

// assertMarker checks that resp is markerBinding's answer for code and host.
func assertMarker(t *testing.T, resp *http.Response, code, host string) {
	t.Helper()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 499 {
		t.Errorf("status = %d, want the binding's 499", resp.StatusCode)
	}
	if got, want := resp.Header.Get("X-Test-Refusal"), code+" "+host; got != want {
		t.Errorf("X-Test-Refusal = %q, want %q", got, want)
	}
	if got := resp.Header.Values(headerEgressError); len(got) != 0 {
		t.Errorf("%s = %q on a bound request, want none", headerEgressError, got)
	}
}

// wantEgressHeader is the contract for X-Cortex-Egress-Error, written out here
// and not read from egressCodes, so that a code removed from that map fails.
var wantEgressHeader = map[string]bool{
	"destination_denied":   true,
	"destination_private":  true,
	"no_binding":           true,
	"upstream_unverified":  true,
	"upstream_unreachable": true,
}

// assertCortexRefusal checks Cortex's own refusal shape: status, a JSON body whose error
// is code, X-Cortex-Egress-Error exactly once for an egress code, and no X-Moca- header.
func assertCortexRefusal(t *testing.T, resp *http.Response, status int, code string) {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		t.Errorf("status = %d, want %d", resp.StatusCode, status)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var got struct{ Error, Message string }
	if err := json.Unmarshal(body, &got); err != nil || got.Error != code || got.Message == "" {
		t.Errorf("body = %q, want {\"error\":%q,\"message\":...}", body, code)
	}
	var want []string
	if wantEgressHeader[code] {
		want = []string{code}
	}
	if got := resp.Header.Values(headerEgressError); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s = %q, want %q", headerEgressError, got, want)
	}
	for k := range resp.Header {
		if strings.HasPrefix(k, "X-Moca-") {
			t.Errorf("header %s is set, want no X-Moca- header", k)
		}
	}
}

// refusalProxy serves a forward proxy over plugins, with b bound to every connection when
// b is non-nil. guard arms the egress guard with no permits; configure edits the Server
// before it serves.
func refusalProxy(t *testing.T, b pipeline.Binding, guard bool, configure func(*Server), plugins ...pipeline.Plugin) *httptest.Server {
	t.Helper()
	p, err := plugintesting.BuildPipeline(plugins)
	if err != nil {
		t.Fatal(err)
	}
	var opts []Option
	if guard {
		g, err := egressguard.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		opts = append(opts, WithEgressGuard(g))
	}
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	srv, err := NewServer(pipeline.NewHolder(p), store, nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if configure != nil {
		configure(srv)
	}
	return serveBound(t, srv, b)
}

// serveBound serves srv, with b bound to every connection when b is non-nil.
func serveBound(t *testing.T, srv *Server, b pipeline.Binding) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(srv.Handler())
	if b != nil {
		bindAll(b)(ts.Config)
	}
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// offListAllow arms an egress allow list that names only on.test:443.
func offListAllow(t *testing.T) func(*Server) {
	t.Helper()
	allow, err := egressallow.New([]string{"on.test:443"})
	if err != nil {
		t.Fatal(err)
	}
	return func(s *Server) { s.EgressAllow = allow }
}

// connectVia sends a CONNECT for target through proxy and returns the answer.
func connectVia(t *testing.T, proxy *httptest.Server, target string) *http.Response {
	t.Helper()
	_, _, resp := sendConnect(t, strings.TrimPrefix(proxy.URL, "http://"), target)
	return resp
}

// refusalGet sends a GET for rawURL through proxy and returns the answer.
func refusalGet(t *testing.T, proxy *httptest.Server, rawURL string) *http.Response {
	t.Helper()
	resp, err := proxyClient(proxy, nil).Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// loopbackOrigin is an origin on loopback, as host:port.
func loopbackOrigin(t *testing.T) string {
	t.Helper()
	o := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(o.Close)
	return strings.TrimPrefix(o.URL, "http://")
}

// Without a binding, every egress refusal is Cortex's JSON shape with
// X-Cortex-Egress-Error, and nothing of moca's.
func TestRefusal_UnboundEgressCodes(t *testing.T) {
	t.Run("destination_denied CONNECT", func(t *testing.T) {
		proxy := refusalProxy(t, nil, false, offListAllow(t))
		assertCortexRefusal(t, connectVia(t, proxy, "off.test:443"), http.StatusForbidden, "destination_denied")
	})
	t.Run("destination_denied plain", func(t *testing.T) {
		proxy := refusalProxy(t, nil, false, offListAllow(t))
		assertCortexRefusal(t, refusalGet(t, proxy, "http://off.test:443/x"), http.StatusForbidden, "destination_denied")
	})
	t.Run("destination_private CONNECT", func(t *testing.T) {
		proxy := refusalProxy(t, nil, true, nil)
		assertCortexRefusal(t, connectVia(t, proxy, loopbackOrigin(t)), http.StatusForbidden, pipeline.ErrorKindDestinationPrivate)
	})
	t.Run("destination_private plain", func(t *testing.T) {
		proxy := refusalProxy(t, nil, true, nil)
		assertCortexRefusal(t, refusalGet(t, proxy, "http://"+loopbackOrigin(t)+"/x"), http.StatusForbidden, pipeline.ErrorKindDestinationPrivate)
	})
	t.Run("upstream_unverified", func(t *testing.T) {
		sc := newFailClosedScene(t, false, nil)
		_, _, resp := sendConnect(t, sc.proxyAddr, sc.target)
		assertCortexRefusal(t, resp, http.StatusBadGateway, pipeline.ErrorKindUpstreamUnverified)
	})
	t.Run("upstream_unreachable", func(t *testing.T) {
		proxy := refusalProxy(t, nil, false, nil)
		assertCortexRefusal(t, refusalGet(t, proxy, "http://"+closedAddr(t)+"/x"), http.StatusBadGateway, codeUpstreamUnreachable)
	})
}

// Without a binding, a plugin's refusal of an MCP call is still the JSON-RPC 200 frame.
func TestRefusal_UnboundMCPRejectIsJSONRPCFrame(t *testing.T) {
	proxy := refusalProxy(t, nil, false, nil, refusingPlugin{mcp: true})
	resp := refusalGet(t, proxy, "http://"+closedAddr(t)+"/mcp")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"jsonrpc":"2.0"`) || !strings.Contains(string(body), `"id":7`) {
		t.Errorf("MCP reject = %d %q, want the JSON-RPC 200 frame for id 7", resp.StatusCode, body)
	}
}

// With a binding, every refusal that a test can reach is the binding's answer, given the
// code and the destination host.
func TestRefusal_BoundSitesUseTheBinding(t *testing.T) {
	t.Run("egress allow CONNECT", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, offListAllow(t))
		assertMarker(t, connectVia(t, proxy, "off.test:443"), "destination_denied", "off.test")
	})
	t.Run("egress allow plain", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, offListAllow(t))
		assertMarker(t, refusalGet(t, proxy, "http://off.test:443/x"), "destination_denied", "off.test")
	})
	t.Run("egress allow redirect", func(t *testing.T) {
		origin := loopbackOrigin(t)
		allow, err := egressallow.New([]string{origin})
		if err != nil {
			t.Fatal(err)
		}
		proxy := refusalProxy(t, markerBinding(), false, func(s *Server) { s.EgressAllow = allow },
			&redirectPlugin{target: "http://off.test:9443"})
		assertMarker(t, refusalGet(t, proxy, "http://"+origin+"/x"), "destination_denied", "off.test")
	})
	t.Run("destination_private CONNECT", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), true, nil)
		assertMarker(t, connectVia(t, proxy, loopbackOrigin(t)), pipeline.ErrorKindDestinationPrivate, "127.0.0.1")
	})
	t.Run("destination_private plain", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), true, nil)
		assertMarker(t, refusalGet(t, proxy, "http://"+loopbackOrigin(t)+"/x"), pipeline.ErrorKindDestinationPrivate, "127.0.0.1")
	})
	t.Run("bound unverified origin is opaque, not refused", func(t *testing.T) {
		// fail_closed is the bridge's own rule, and a bound CONNECT never
		// consults it (#2088): the binding asked for an opaque tunnel, so the
		// guest gets its 200 and the agent's own TLS reaches the origin.
		origin := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		t.Cleanup(origin.Close)
		target := strings.TrimPrefix(origin.URL, "https://")
		store := session.New(5*time.Minute, 100, 0)
		t.Cleanup(store.Close)
		proxy := serveBound(t, connectServer(t, store, failClosedEngine(t, portOf(target), nil, nil)), markerBinding())
		resp := connectVia(t, proxy, target)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status = %d, want 200: the binding's opaque choice must win over fail_closed", resp.StatusCode)
		}
		if got := resp.Header.Values("X-Test-Refusal"); len(got) != 0 {
			t.Errorf("X-Test-Refusal = %q, want none: nothing was refused", got)
		}
	})
	t.Run("upstream_unreachable plain", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, nil)
		assertMarker(t, refusalGet(t, proxy, "http://"+closedAddr(t)+"/x"), codeUpstreamUnreachable, "127.0.0.1")
	})
	t.Run("upstream_unreachable CONNECT", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, nil)
		assertMarker(t, connectVia(t, proxy, closedAddr(t)), codeUpstreamUnreachable, "127.0.0.1")
	})
	t.Run("request body 413", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, nil, bodyReadingPlugin{})
		body := bytes.Repeat([]byte("x"), maxRequestBodySize+1)
		resp, err := proxyClient(proxy, nil).Post("http://"+loopbackOrigin(t)+"/x", "text/plain", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		assertMarker(t, resp, "request_too_large", "127.0.0.1")
	})
	t.Run("plugin reject plain", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, nil, refusingPlugin{})
		assertMarker(t, refusalGet(t, proxy, "http://"+loopbackOrigin(t)+"/x"), "test.denied", "127.0.0.1")
	})
	t.Run("plugin reject MCP", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, nil, refusingPlugin{mcp: true})
		assertMarker(t, refusalGet(t, proxy, "http://"+loopbackOrigin(t)+"/mcp"), "test.denied", "127.0.0.1")
	})
	t.Run("plugin reject CONNECT", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, nil, refusingPlugin{connect: true})
		assertMarker(t, connectVia(t, proxy, loopbackOrigin(t)), "test.denied", "127.0.0.1")
	})
	t.Run("response reject", func(t *testing.T) {
		proxy := refusalProxy(t, markerBinding(), false, nil, refusingPlugin{response: true})
		assertMarker(t, refusalGet(t, proxy, "http://"+loopbackOrigin(t)+"/x"), "test.denied", "127.0.0.1")
	})
	t.Run("plugin reject bridged", func(t *testing.T) {
		assertMarker(t, boundBridgedGet(t, "", refusingPlugin{}), "test.denied", "127.0.0.1")
	})
	t.Run("misdirected bridged", func(t *testing.T) {
		assertMarker(t, boundBridgedGet(t, "evil.test"), pipeline.ErrorKindMisdirectedRequest, "127.0.0.1")
	})
}

// boundBridgedGet sends one GET inside a bridged tunnel bound to markerBinding, with the
// Host header host when it is not empty, and returns the answer.
func boundBridgedGet(t *testing.T, host string, plugins ...pipeline.Plugin) *http.Response {
	t.Helper()
	procs := newFakeProcs(freshProc(100, 1, exeClaude))
	store := session.New(0, 0, 0)
	t.Cleanup(store.Close)
	b := markerBinding()
	sc := newBridgeSceneWith(t, store, procs, []func(*http.Server){bindAll(b)}, func(s *Server) {
		p, err := plugintesting.BuildPipeline(plugins)
		if err != nil {
			t.Fatal(err)
		}
		s.OutboundPipeline = pipeline.NewHolder(p)
	})
	// A bound CONNECT is decrypted only through its binding's Tunnel (#2088).
	b.intercept = func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
		return sc.boundTunnel(), true
	}
	raw, _, cresp := connectAs(t, procs, sc.proxyURL, sc.target, 100)
	if cresp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d", cresp.StatusCode)
	}
	tc := tls.Client(raw, &tls.Config{ServerName: "127.0.0.1", RootCAs: sc.trusting})
	t.Cleanup(func() { _ = tc.Close() })
	req, _ := http.NewRequest(http.MethodGet, "https://"+sc.target+"/x", nil)
	if host != "" {
		req.Host = host
	}
	if err := req.Write(tc); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// A binding that keeps Cortex's shape passes a plugin's own headers to the client.
func TestRefusal_BindingKeepsPluginHeaders(t *testing.T) {
	a := pipeline.DenyStatus(http.StatusTooManyRequests, "test.limited", "slow down")
	a.Violation.Headers = http.Header{"Www-Authenticate": {`Bearer realm="x"`}, "Retry-After": {"30"}}
	proxy := refusalProxy(t, &testBinding{c: pipeline.Caller{SessionID: "vm-1"}}, false, nil, refusingPlugin{action: a})
	resp := refusalGet(t, proxy, "http://"+loopbackOrigin(t)+"/x")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("WWW-Authenticate") != `Bearer realm="x"` || resp.Header.Get("Retry-After") != "30" {
		t.Errorf("answer = %d %v, want 429 with the plugin's WWW-Authenticate and Retry-After", resp.StatusCode, resp.Header)
	}
}

// refuse fills an empty code with "denied" and does not change the caller's Violation.
func TestRefuse_EmptyCodeAndNoMutation(t *testing.T) {
	a := pipeline.DenyStatus(http.StatusForbidden, "", "no")
	rec := httptest.NewRecorder()
	refuse(rec, httptest.NewRequest(http.MethodGet, "http://example.test/x", nil), a, nil)
	resp := rec.Result()
	assertCortexRefusal(t, resp, http.StatusForbidden, "denied")
	if a.Violation.Code != "" {
		t.Errorf("caller's Violation.Code = %q, want it unchanged", a.Violation.Code)
	}

	var got string
	b := &testBinding{refusal: func(a pipeline.Action, host string) pipeline.Action {
		got = a.Violation.Code + " " + host
		return a
	}}
	r := httptest.NewRequest(http.MethodGet, "http://example.test/x", nil)
	r = r.WithContext(pipeline.WithBinding(r.Context(), b))
	refuse(httptest.NewRecorder(), r, a, nil)
	if got != "denied example.test" || a.Violation.Code != "" {
		t.Errorf("binding saw %q, caller code %q; want \"denied example.test\" and unchanged", got, a.Violation.Code)
	}
}

// refuse reports the status the writer wrote, not the action's own: a
// binding's Refusal may change the answer, and pctx.StatusCode must record
// what the client saw (#2384 review).
func TestRefuseReportsTheWrittenStatus(t *testing.T) {
	b := &testBinding{refusal: func(a pipeline.Action, _ string) pipeline.Action {
		a.Violation.Status = http.StatusForbidden
		return a
	}}
	r, _ := http.NewRequest(http.MethodGet, "http://x/", nil)
	r = r.WithContext(pipeline.WithBinding(r.Context(), b))
	w := httptest.NewRecorder()
	got := refuse(w, r, pipeline.DenyStatus(http.StatusUnavailableForLegalReasons, "legal", "blocked"), nil)
	if got != http.StatusForbidden {
		t.Errorf("refuse = %d, want 403", got)
	}
	if w.Code != http.StatusForbidden {
		t.Errorf("written = %d, want 403", w.Code)
	}
}
