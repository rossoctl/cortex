package forwardproxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/plugintesting"
	"github.com/rossoctl/cortex/core/session"
)

// A header the client names in Connection is its own hop's (RFC 9110 §7.6.1), so the
// origin must not get it. A header a plugin sets under such a name is the plugin's, and
// is sent: the strip runs before the pipeline, so a client cannot use Connection to
// delete what a plugin injected.
func TestForwardProxy_ConnectionNamedHeadersAreNotForwarded(t *testing.T) {
	var mu sync.Mutex
	var atOrigin http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		atOrigin = r.Header.Clone()
		mu.Unlock()
	}))
	t.Cleanup(origin.Close)

	p, err := plugintesting.BuildPipeline([]pipeline.Plugin{&headerSetter{name: "X-Injected", value: "plugin"}})
	if err != nil {
		t.Fatal(err)
	}
	originAddr := origin.Listener.Addr().String()
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	srv := &Server{
		OutboundPipeline: pipeline.NewHolder(p),
		Sessions:         store,
		Client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, originAddr)
			},
		}},
	}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(proxy.Close)
	pu, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}

	req, err := http.NewRequest(http.MethodGet, "http://api.example.test/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Names are case-insensitive, and the list can span lines.
	req.Header["Connection"] = []string{"X-Trace-Hop", "x-injected"}
	req.Header.Set("X-Trace-Hop", "client")
	req.Header.Set("X-Injected", "client")
	req.Header.Set("X-End-To-End", "client")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if atOrigin == nil {
		t.Fatal("the request never reached the origin")
	}
	if v := atOrigin.Get("X-Trace-Hop"); v != "" {
		t.Errorf("origin got X-Trace-Hop %q; the client named it in Connection", v)
	}
	if v := atOrigin.Get("X-Injected"); v != "plugin" {
		t.Errorf("origin got X-Injected %q, want the plugin's value", v)
	}
	if v := atOrigin.Get("X-End-To-End"); v != "client" {
		t.Errorf("origin got X-End-To-End %q, want the client's: Connection did not name it", v)
	}
}

// The WebSocket handshake carries the client's headers to the origin through its own
// clone of the request, after the same strip. "Connection: Upgrade" still upgrades:
// Upgrade is a standard hop-by-hop header, left for stripForUpstream.
func TestResponsesWebSocket_ConnectionNamedHeadersAreNotForwarded(t *testing.T) {
	h := newWSHarness(t, config.ResponsesWebSocketsParse)
	saw := make(chan http.Header, 1)
	h.origin.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return // the bridge's upstream-verify probe
		}
		saw <- r.Header.Clone()
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + wsAccept(r.Header.Get("Sec-Websocket-Key")) + "\r\n\r\n")
		_ = brw.Flush()
		_, _ = io.Copy(io.Discard, brw) // until the proxy closes us
	})
	c := h.dial(t, http.Header{"Connection": {"Upgrade, X-Trace-Hop"}, "X-Trace-Hop": {"client"}})
	if c.status != http.StatusSwitchingProtocols {
		t.Fatalf("handshake answered %d %q, want 101", c.status, c.body)
	}
	c.close()
	if v := (<-saw).Get("X-Trace-Hop"); v != "" {
		t.Errorf("origin's handshake had X-Trace-Hop %q; the client named it in Connection", v)
	}
}
