package forwardproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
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
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || strings.TrimSpace(string(body)) != "binding_error" || hits.Load() != 0 {
		t.Errorf("plain: %d %q, backend hits %d; want 500 binding_error and none", resp.StatusCode, body, hits.Load())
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
		sc := newBridgeSceneWith(t, store, procs, []func(*http.Server){bindAll(&testBinding{c: caller})}, withProbe(t, probe))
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
