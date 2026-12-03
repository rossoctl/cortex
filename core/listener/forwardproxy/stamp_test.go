package forwardproxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/attribution"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// Tests for #2214 part D: with listener.stamp_attribution, the forward proxy tells a
// recorder behind it which session, process, agent and parent sent each request.

// headerOrigin keeps the headers of every request it gets.
type headerOrigin struct {
	mu   sync.Mutex
	seen []http.Header
}

func newHeaderOrigin(t *testing.T) (*headerOrigin, string) {
	t.Helper()
	o := &headerOrigin{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.seen = append(o.seen, r.Header.Clone())
		o.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)
	return o, ts.URL
}

func (o *headerOrigin) only(t *testing.T) http.Header {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.seen) != 1 {
		t.Fatalf("origin got %d requests, want 1", len(o.seen))
	}
	return o.seen[0]
}

// cortexHeaders is every X-Cortex-* header in h.
func cortexHeaders(h http.Header) []string {
	var out []string
	for k := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Cortex-") {
			out = append(out, k)
		}
	}
	return out
}

func TestStamp_SetsFourHeaders(t *testing.T) {
	store, procs, _, proxyURL, _ := parentScene(t, func(s *Server) { s.StampAttribution = true })
	origin, originURL := newHeaderOrigin(t)
	sendAs(t, procs.clientFor(proxyURL, 400), originURL+"/v1/messages", procClaudeUA, session.ClaudeCodeSessionHeader, "c1")

	rows := rowsOf(t, store, "c1")
	if rows[0].Proc == "" {
		t.Fatal("the child's row has no proc; the scene does not attribute a process")
	}
	h := origin.only(t)
	want := map[string]string{
		attribution.HeaderSession: "c1",
		attribution.HeaderProc:    rows[0].Proc,
		attribution.HeaderAgent:   "claude-code",
		attribution.HeaderChain:   "s1",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("origin saw %s = %q, want %q", k, got, v)
		}
	}
}

func TestStamp_OmitsEmptyAndDefault(t *testing.T) {
	for _, sid := range []string{"", session.DefaultSessionID} {
		h := http.Header{}
		stampAttribution(h, &pipeline.Context{OutboundSessionID: sid})
		if got := cortexHeaders(h); len(got) != 0 {
			t.Errorf("session %q: stamped %v, want no header", sid, got)
		}
	}
	h := http.Header{}
	stampAttribution(h, &pipeline.Context{OutboundSessionID: "s1"})
	if got := cortexHeaders(h); len(got) != 1 || h.Get(attribution.HeaderSession) != "s1" {
		t.Errorf("session only: stamped %v, want only %s: s1", h, attribution.HeaderSession)
	}
}

func TestStamp_ResendCarriesStamp(t *testing.T) {
	upstream := &modelServer{served: "glm-5-3"}
	backend := httptest.NewServer(upstream)
	defer backend.Close()
	p, err := pipeline.New([]pipeline.Plugin{&substituter{target: backend.URL, sub: "glm-5-3", resend: true}})
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	srv := &Server{OutboundPipeline: pipeline.NewHolder(p), Sessions: store, Client: http.DefaultClient,
		SessionIDHeaders: []string{session.ClaudeCodeSessionHeader}, StampAttribution: true}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(proxy.Close)

	req, _ := http.NewRequest(http.MethodPost, "http://agent-provider.example/v1/chat/completions",
		strings.NewReader(`{"model":"exo-free","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(session.ClaudeCodeSessionHeader, "s1")
	doVia(t, &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(proxy.URL))}}, req)

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.headers) != 2 {
		t.Fatalf("upstream got %d requests, want the refused one and the resend", len(upstream.headers))
	}
	for i, h := range upstream.headers {
		if got := h.Get(attribution.HeaderSession); got != "s1" {
			t.Errorf("request %d: %s = %q, want s1", i, attribution.HeaderSession, got)
		}
	}
}

func TestStamp_HopNotStamped(t *testing.T) {
	gw := newFakeGateway(t, nil)
	proxy, _ := hopProxy(t, gatewayAddr(gw), false, func(s *Server) { s.StampAttribution = true })
	req, _ := http.NewRequest(http.MethodGet, "http://api.example.com/p", nil)
	req.Header.Set(session.ClaudeCodeSessionHeader, "s1")
	doVia(t, hopClient(proxy), req)
	h := gw.only(t).header
	if got := h.Get(attribution.HeaderSession); got != "" {
		t.Errorf("hop request carries %s = %q, want none", attribution.HeaderSession, got)
	}
	if h.Get(attribution.HeaderAttribution) == "" {
		t.Errorf("hop request has no %s", attribution.HeaderAttribution)
	}
}

// Laptop regression test 2: with the field unset, no X-Cortex-* header goes upstream, and
// the client's own copies are removed.
func TestLaptop_NoStampWhenUnset(t *testing.T) {
	origin, originURL := newHeaderOrigin(t)
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	srv, err := NewServer(pipeline.NewHolder(mustEmptyPipeline(t)), store, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.SessionIDHeaders = []string{session.ClaudeCodeSessionHeader}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(proxy.Close)

	req, _ := http.NewRequest(http.MethodGet, originURL+"/p", nil)
	req.Header.Set(session.ClaudeCodeSessionHeader, "s1")
	for _, k := range []string{attribution.HeaderSession, attribution.HeaderProc, attribution.HeaderAgent, attribution.HeaderChain} {
		req.Header.Set(k, "forged")
	}
	doVia(t, &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(proxy.URL))}}, req)
	if got := cortexHeaders(origin.only(t)); len(got) != 0 {
		t.Errorf("origin saw %v, want no X-Cortex-* header", got)
	}
}

func TestWithStampAttribution(t *testing.T) {
	srv, err := NewServer(pipeline.NewHolder(mustEmptyPipeline(t)), nil, nil, WithStampAttribution(true))
	if err != nil {
		t.Fatal(err)
	}
	if !srv.StampAttribution {
		t.Error("WithStampAttribution(true) did not set StampAttribution")
	}
}

func mustEmptyPipeline(t *testing.T) *pipeline.Pipeline {
	t.Helper()
	p, err := pipeline.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
