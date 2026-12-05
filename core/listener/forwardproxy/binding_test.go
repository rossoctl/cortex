package forwardproxy

import (
	"bufio"
	"context"
	"crypto/tls"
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

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/plugintesting"
	"github.com/rossoctl/cortex/core/session"
)

// testBinding admits every request as c, or refuses it with 403, and counts its calls.
type testBinding struct {
	c      pipeline.Caller
	refuse bool
	admits atomic.Int32
	// refusal, when set, is what Refusal returns; else Refusal returns its input.
	refusal func(pipeline.Action, string) pipeline.Action
	// responses counts Response calls; response, when set, is what Response returns.
	responses atomic.Int32
	response  func(*http.Request, *http.Response) *pipeline.Action
	// intercept, when set, is what Intercept returns; else (nil, true): opaque.
	intercept func(w http.ResponseWriter, r *http.Request, host string, port int, dialAddr string) (pipeline.Tunnel, bool)
	// intercepts counts Intercept calls; sawIntercept records each call's arguments.
	intercepts   atomic.Int32
	sawIntercept []interceptArgs
	// record, when set, is what Record hands its outcome to.
	record func(pipeline.RequestOutcome)
}

type interceptArgs struct {
	host, dialAddr string
	port           int
}

func (b *testBinding) Record(_ *http.Request, o pipeline.RequestOutcome) {
	if b.record != nil {
		b.record(o)
	}
}

func (b *testBinding) Admit(w http.ResponseWriter, _ *http.Request, _ string) (pipeline.Caller, bool) {
	b.admits.Add(1)
	if b.refuse {
		http.Error(w, "refused by the test binding", http.StatusForbidden)
		return pipeline.Caller{}, false
	}
	return b.c, true
}

func (b *testBinding) Refusal(a pipeline.Action, host string) pipeline.Action {
	if b.refusal != nil {
		return b.refusal(a, host)
	}
	return a
}

func (b *testBinding) Response(r *http.Request, resp *http.Response) *pipeline.Action {
	b.responses.Add(1)
	if b.response != nil {
		return b.response(r, resp)
	}
	return nil
}

func (b *testBinding) Intercept(w http.ResponseWriter, r *http.Request, host string, port int, dialAddr string) (pipeline.Tunnel, bool) {
	b.intercepts.Add(1)
	b.sawIntercept = append(b.sawIntercept, interceptArgs{host: host, port: port, dialAddr: dialAddr})
	if b.intercept != nil {
		return b.intercept(w, r, host, port, dialAddr)
	}
	return nil, true
}

// bindAll is an http.Server hook that attaches b to every connection's context, after
// the server's own ConnContext.
func bindAll(b pipeline.Binding) func(*http.Server) {
	return func(hs *http.Server) {
		inner := hs.ConnContext
		hs.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
			if inner != nil {
				ctx = inner(ctx, c)
			}
			return pipeline.WithBinding(ctx, b)
		}
	}
}

// callerProbe records what each request's pipeline run saw of its caller.
type callerProbe struct {
	mu  sync.Mutex
	saw []probeSaw
}

type probeSaw struct {
	method  string
	caller  *pipeline.Caller
	subject string
}

func (*callerProbe) Name() string                              { return "caller-probe" }
func (*callerProbe) Capabilities() pipeline.PluginCapabilities { return pipeline.PluginCapabilities{} }
func (p *callerProbe) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	s := probeSaw{method: pctx.Method, caller: pctx.Caller}
	if pctx.Identity != nil {
		s.subject = pctx.Identity.Subject()
	}
	p.mu.Lock()
	p.saw = append(p.saw, s)
	p.mu.Unlock()
	return pipeline.Action{Type: pipeline.Continue}
}
func (*callerProbe) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

func (p *callerProbe) all() []probeSaw {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.saw)
}

// withProbe runs probe as the proxy's outbound pipeline.
func withProbe(t *testing.T, probe *callerProbe) func(*Server) {
	return func(s *Server) {
		p, err := plugintesting.BuildPipeline([]pipeline.Plugin{probe})
		if err != nil {
			t.Fatal(err)
		}
		s.OutboundPipeline = pipeline.NewHolder(p)
	}
}

// countDials counts the CONNECT dials the proxy makes.
func countDials(t *testing.T) *atomic.Int32 {
	var n atomic.Int32
	inner := dialTCP
	dialTCP = func(network, addr string, timeout time.Duration) (net.Conn, error) {
		n.Add(1)
		return inner(network, addr, timeout)
	}
	t.Cleanup(func() { dialTCP = inner })
	return &n
}

// rawConnect writes a CONNECT to target carrying a guest session header and reads its
// answer.
func rawConnect(t *testing.T, procs *fakeProcs, proxyURL, target string, pid int32) (net.Conn, *http.Response) {
	t.Helper()
	raw, err := net.Dial("tcp", strings.TrimPrefix(proxyURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	procs.own(raw, pid)
	if _, err := fmt.Fprintf(raw, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s: guest\r\n\r\n", target, target, session.ClaudeCodeSessionHeader); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	return raw, resp
}

// guestBridgedGet sends one GET with a guest session header inside a bridged tunnel to
// sc.target, and returns its status.
func guestBridgedGet(t *testing.T, sc *bridgeScene, procs *fakeProcs, path string) int {
	t.Helper()
	raw, _, cresp := connectAs(t, procs, sc.proxyURL, sc.target, 100)
	if cresp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d", cresp.StatusCode)
	}
	tc := tls.Client(raw, &tls.Config{ServerName: "127.0.0.1", RootCAs: sc.trusting})
	defer func() { _ = tc.Close() }()
	req, _ := http.NewRequest(http.MethodGet, "https://"+sc.target+path, nil)
	req.Header.Set(session.ClaudeCodeSessionHeader, "guest")
	if err := req.Write(tc); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// Each entry point admits once, the row goes to the Caller's session, and a guest
// session header changes nothing.
func TestBinding_AdmitsEachRequestOnce(t *testing.T) {
	caller := pipeline.Caller{SessionID: "vm-1"}

	t.Run("plain", func(t *testing.T) {
		procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
		store := session.New(0, 0, 0)
		defer store.Close()
		b := &testBinding{c: caller}
		proxyURL, backendURL, _ := newProcessProxy(t, store, procs, nil, bindAll(b))
		sendAs(t, procs.clientFor(proxyURL, 100), backendURL+"/x", procClaudeUA, session.ClaudeCodeSessionHeader, "guest")
		if n := b.admits.Load(); n != 1 {
			t.Errorf("admits = %d, want 1", n)
		}
		if got := recordedPaths(store, "vm-1"); !slices.Equal(got, []string{"/x"}) {
			t.Errorf("vm-1 paths = %q, want [/x]", got)
		}
		if store.View("guest") != nil {
			t.Error("the guest header made a session")
		}
	})

	t.Run("connect", func(t *testing.T) {
		procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
		store := session.New(0, 0, 0)
		defer store.Close()
		b := &testBinding{c: caller}
		proxyURL, backendURL, _ := newProcessProxy(t, store, procs, nil, bindAll(b))
		raw, resp := rawConnect(t, procs, proxyURL, strings.TrimPrefix(backendURL, "http://"), 100)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT answered %d", resp.StatusCode)
		}
		_ = raw.Close()
		eventually(t, store, func() bool {
			v := store.View("vm-1")
			return v != nil && slices.ContainsFunc(v.Events, func(e pipeline.SessionEvent) bool { return e.Tunnel })
		}, "the tunnel row under vm-1")
		if n := b.admits.Load(); n != 1 {
			t.Errorf("admits = %d, want 1", n)
		}
		if store.View("guest") != nil {
			t.Error("the guest header made a session")
		}
	})

	t.Run("decrypted", func(t *testing.T) {
		procs := newFakeProcs(freshProc(100, 1, exeClaude))
		store := session.New(0, 0, 0)
		defer store.Close()
		b := &testBinding{c: caller}
		sc := newBridgeSceneWith(t, store, procs, []func(*http.Server){bindAll(b)})
		b.intercept = func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return sc.boundTunnel(), true
		}
		if st := guestBridgedGet(t, sc, procs, "/v1/x"); st != http.StatusOK {
			t.Fatalf("bridged GET answered %d", st)
		}
		// One for the CONNECT, one for the request it decrypted.
		if n := b.admits.Load(); n != 2 {
			t.Fatalf("admits = %d, want 2", n) // fatal: the wait below needs the admit
		}
		eventually(t, store, func() bool {
			return slices.Contains(recordedPaths(store, "vm-1"), "/v1/x")
		}, "the decrypted request's row under vm-1")
		if store.View("guest") != nil {
			t.Error("the guest header made a session")
		}
	})
}

// A refusing binding's answer is what the client gets, and nothing goes upstream.
func TestBinding_RefusalReachesNothing(t *testing.T) {
	procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
	store := session.New(0, 0, 0)
	defer store.Close()
	dials := countDials(t)
	b := &testBinding{refuse: true}
	proxyURL, backendURL, hits := newProcessProxy(t, store, procs, nil, bindAll(b))

	resp, err := procs.clientFor(proxyURL, 100).Get(backendURL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || hits.Load() != 0 {
		t.Errorf("plain: status %d, backend hits %d; want 403 and none", resp.StatusCode, hits.Load())
	}

	_, cresp := rawConnect(t, procs, proxyURL, strings.TrimPrefix(backendURL, "http://"), 100)
	if cresp.StatusCode != http.StatusForbidden || dials.Load() != 0 {
		t.Errorf("CONNECT: status %d, dials %d; want 403 and none", cresp.StatusCode, dials.Load())
	}
}

// A Caller with no session is a broken binding: 500 binding_error, nothing upstream.
func TestBinding_EmptySessionIsBindingError(t *testing.T) {
	procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
	store := session.New(0, 0, 0)
	defer store.Close()
	dials := countDials(t)
	proxyURL, backendURL, hits := newProcessProxy(t, store, procs, nil, bindAll(&testBinding{}))

	resp, err := procs.clientFor(proxyURL, 100).Get(backendURL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	assertCortexRefusal(t, resp, http.StatusInternalServerError, "binding_error")
	_ = resp.Body.Close()
	if hits.Load() != 0 {
		t.Errorf("plain: backend hits %d; want none", hits.Load())
	}

	_, cresp := rawConnect(t, procs, proxyURL, strings.TrimPrefix(backendURL, "http://"), 100)
	if cresp.StatusCode != http.StatusInternalServerError || dials.Load() != 0 {
		t.Errorf("CONNECT: status %d, dials %d; want 500 and none", cresp.StatusCode, dials.Load())
	}
}

// A Caller's subject is the pipeline's identity, on a plain and a decrypted request.
func TestBinding_SubjectSetsIdentity(t *testing.T) {
	caller := pipeline.Caller{SessionID: "s", Subject: "alice"}

	t.Run("plain", func(t *testing.T) {
		procs := newFakeProcs(fproc(100, 50, "/bin/claude"))
		store := session.New(0, 0, 0)
		defer store.Close()
		probe := &callerProbe{}
		proxyURL, backendURL, _ := newProcessProxy(t, store, procs, withProbe(t, probe), bindAll(&testBinding{c: caller}))
		sendAs(t, procs.clientFor(proxyURL, 100), backendURL+"/x", procClaudeUA, "", "")
		saw := probe.all()
		if len(saw) != 1 || saw[0].subject != "alice" || saw[0].caller == nil || saw[0].caller.SessionID != "s" {
			t.Errorf("probe saw %+v, want one request as alice on s", saw)
		}
	})

	t.Run("decrypted", func(t *testing.T) {
		procs := newFakeProcs(freshProc(100, 1, exeClaude))
		store := session.New(0, 0, 0)
		defer store.Close()
		probe := &callerProbe{}
		b := &testBinding{c: caller}
		sc := newBridgeSceneWith(t, store, procs, []func(*http.Server){bindAll(b)}, withProbe(t, probe))
		b.intercept = func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return sc.boundTunnel(), true
		}
		if st := guestBridgedGet(t, sc, procs, "/v1/x"); st != http.StatusOK {
			t.Fatalf("bridged GET answered %d", st)
		}
		var got bool
		for _, s := range probe.all() {
			if s.method == http.MethodGet {
				got = s.subject == "alice"
			}
		}
		if !got {
			t.Errorf("probe saw %+v, want the decrypted GET as alice", probe.all())
		}
	})
}

// Every WebSocket turn keeps the handshake's Caller.
func TestBinding_WebSocketTurnsKeepTheHandshakeCaller(t *testing.T) {
	probe := &callerProbe{}
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1", Subject: "alice"}}
	h := newWSHarnessWith(t, config.ResponsesWebSocketsParse, []func(*http.Server){bindAll(b)}, probe)
	b.intercept = h.boundIntercept()
	c := h.dial(t, nil)
	if c.status != http.StatusSwitchingProtocols {
		t.Fatalf("handshake answered %d (%s), want 101", c.status, c.body)
	}
	c.send(responseCreate("hello"))
	c.readUntil("response.completed")
	c.send(responseCreate("again"))
	c.readUntil("response.completed")
	c.close()

	var hs *pipeline.Caller
	var turns []probeSaw
	for _, s := range probe.all() {
		switch s.method {
		case http.MethodGet:
			hs = s.caller
		case http.MethodPost:
			turns = append(turns, s)
		}
	}
	if hs == nil || hs.SessionID != "vm-1" {
		t.Fatalf("handshake caller = %+v, want vm-1", hs)
	}
	if len(turns) != 2 {
		t.Fatalf("probe saw %d turns, want 2", len(turns))
	}
	for i, s := range turns {
		if s.caller != hs || s.subject != "alice" {
			t.Errorf("turn %d: caller %p subject %q, want the handshake's %p and alice", i, s.caller, s.subject, hs)
		}
	}
}

// bindingProxy is a forward proxy over an empty pipeline with b on every connection (none
// when b is nil). configure, when non-nil, runs before it serves.
func bindingProxy(t *testing.T, b pipeline.Binding, configure func(*Server)) (proxyURL string) {
	t.Helper()
	p, err := plugintesting.BuildPipeline(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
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

// viaProxyGet sends a GET for target through proxyURL and returns the response, body read.
func viaProxyGet(t *testing.T, proxyURL, target string) (*http.Response, []byte) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(proxyURL))}}
	resp, err := c.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

// xUpOrigin is an origin that answers every request with X-Up: 1.
func xUpOrigin(t *testing.T) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Up", "1")
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(up.Close)
	return up.URL
}

// editXUp is a Response that removes X-Up and sets X-Edited: yes.
func editXUp(_ *http.Request, resp *http.Response) *pipeline.Action {
	resp.Header.Del("X-Up")
	resp.Header.Set("X-Edited", "yes")
	return nil
}

// The binding's Response sees the answer once, and its header edits reach the client.
func TestBindingResponseRunsOncePerPlainResponse(t *testing.T) {
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, response: editXUp}
	resp, _ := viaProxyGet(t, bindingProxy(t, b, nil), xUpOrigin(t)+"/x")
	if n := b.responses.Load(); n != 1 {
		t.Errorf("responses = %d, want 1", n)
	}
	if resp.Header.Get("X-Edited") != "yes" || resp.Header.Get("X-Up") != "" {
		t.Errorf("client headers = %v, want X-Edited: yes and no X-Up", resp.Header)
	}
}

// Each decrypted request on one bridged tunnel goes through Response once.
func TestBindingResponseRunsOncePerBridgedResponse(t *testing.T) {
	procs := newFakeProcs(freshProc(100, 1, exeClaude))
	store := session.New(0, 0, 0)
	defer store.Close()
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, response: editXUp}
	sc := newBridgeSceneWith(t, store, procs, []func(*http.Server){bindAll(b)})
	b.intercept = func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
		return sc.boundTunnel(), true
	}
	raw, _, cresp := connectAs(t, procs, sc.proxyURL, sc.target, 100)
	if cresp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d", cresp.StatusCode)
	}
	tc := tls.Client(raw, &tls.Config{ServerName: "127.0.0.1", RootCAs: sc.trusting})
	defer func() { _ = tc.Close() }()
	br := bufio.NewReader(tc)
	for i := range 2 {
		req, _ := http.NewRequest(http.MethodGet, "https://"+sc.target+"/v1/x", nil)
		if err := req.Write(tc); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Edited") != "yes" {
			t.Fatalf("request %d: status %d headers %v, want 200 with X-Edited", i, resp.StatusCode, resp.Header)
		}
	}
	if n := b.responses.Load(); n != 2 {
		t.Errorf("responses = %d, want 2", n)
	}
}

// closeBody is a response body that records Close.
type closeBody struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeBody) Close() error { c.closed.Store(true); return nil }

// A refusal from Response is what the client gets, in the binding's shape, and the
// upstream body is closed.
func TestBindingResponseRefusalReachesClient(t *testing.T) {
	body := &closeBody{Reader: strings.NewReader("upstream")}
	b := &testBinding{
		c: pipeline.Caller{SessionID: "vm-1"},
		response: func(*http.Request, *http.Response) *pipeline.Action {
			a := pipeline.DenyStatus(451, "test_refusal", "x")
			return &a
		},
		refusal: func(a pipeline.Action, _ string) pipeline.Action {
			v := *a.Violation
			v.Headers = http.Header{"X-Test-Shape": {"1"}}
			a.Violation = &v
			return a
		},
	}
	proxyURL := bindingProxy(t, b, func(s *Server) {
		s.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: r}, nil
		})}
	})
	resp, _ := viaProxyGet(t, proxyURL, "http://up.test/x")
	if resp.StatusCode != 451 || resp.Header.Get("X-Test-Shape") != "1" {
		t.Errorf("client got %d %v, want 451 with X-Test-Shape: 1", resp.StatusCode, resp.Header)
	}
	if !body.closed.Load() {
		t.Error("the upstream body was not closed")
	}
}

// Without a binding nothing calls Response and the answer is the upstream's.
func TestBindingResponseNotCalledWithoutBinding(t *testing.T) {
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, response: editXUp}
	resp, _ := viaProxyGet(t, bindingProxy(t, nil, nil), xUpOrigin(t)+"/x")
	if n := b.responses.Load(); n != 0 {
		t.Errorf("responses = %d, want 0", n)
	}
	if resp.Header.Get("X-Up") != "1" || resp.Header.Get("X-Edited") != "" {
		t.Errorf("client headers = %v, want the upstream's X-Up and no X-Edited", resp.Header)
	}
}

// The Responses WebSocket path returns before bindingResponse, so the
// binding's Response hook must run on the origin's answer itself: a VM
// binding strips X-Moca-Egress-Error from what the guest sees, 101 included
// (#2384 review).
func TestBinding_ResponsesWebSocketAnswerIsFiltered(t *testing.T) {
	b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, response: func(_ *http.Request, resp *http.Response) *pipeline.Action {
		resp.Header.Del("X-Moca-Egress-Error")
		return nil
	}}
	h := newWSHarnessWith(t, config.ResponsesWebSocketsParse, []func(*http.Server){bindAll(b)})
	b.intercept = h.boundIntercept()
	c := h.dial(t, nil)
	if c.status != http.StatusSwitchingProtocols {
		t.Fatalf("handshake answered %d (%s), want 101", c.status, c.body)
	}
	if got := c.header.Get("X-Moca-Egress-Error"); got != "" {
		t.Errorf("guest's 101 carries X-Moca-Egress-Error %q, want it stripped", got)
	}
	c.close()
}
