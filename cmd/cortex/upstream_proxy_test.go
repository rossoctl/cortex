package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// connectRecorder is a fake parent proxy. It records each CONNECT target and
// refuses it with 403, so the client sees a failure after the parent saw it.
func connectRecorder(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.RequestURI)
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func TestUpstreamParent_BridgeAndProbeUseParent(t *testing.T) {
	g, err := egressguard.New(nil) // refuses the parent's 127.0.0.1: the parent dial must skip it
	if err != nil {
		t.Fatalf("egressguard.New: %v", err)
	}
	for _, tc := range []struct {
		name  string
		guard *egressguard.Guard
	}{{"no guard", nil}, {"guard", g}} {
		t.Run(tc.name, func(t *testing.T) {
			fp, seen := connectRecorder(t)
			cfg := &config.Config{}
			cfg.Listener.UpstreamProxy = fp.URL
			parent, err := upstreamParent(cfg, func(string) string { return "" })
			if err != nil || parent == nil {
				t.Fatalf("upstreamParent = %v, %v; want a parent", parent, err)
			}
			client, err := tlsbridge.NewUpstreamClient(nil, false, bridgeUpstreamOptions(tc.guard, parent, nil, 0)...)
			if err != nil {
				t.Fatalf("NewUpstreamClient: %v", err)
			}
			// The bridged request, then the HEAD probe that verifyUpstream sends.
			for _, m := range []string{http.MethodGet, http.MethodHead} {
				req, _ := http.NewRequest(m, "https://example.test/x", nil)
				if resp, err := client.Do(req); err == nil {
					resp.Body.Close()
					t.Fatalf("%s through a refusing parent succeeded", m)
				}
			}
			want := []string{"CONNECT example.test:443", "CONNECT example.test:443"}
			if got := seen(); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("parent saw %q, want %q", got, want)
			}
		})
	}
}

func TestUpstreamParent_UnsetReadsNoEnv(t *testing.T) {
	calls := 0
	p, err := upstreamParent(&config.Config{}, func(string) string { calls++; return "" })
	if p != nil || err != nil || calls != 0 {
		t.Fatalf("upstreamParent = %v, %v, %d getenv calls; want nil, nil, 0", p, err, calls)
	}
}

// TestLaptop_EnvProxyIgnoredWhenUnset is laptop regression test 1 for the
// bridge client: with no listener.upstream_proxy, the proxy environment
// changes nothing.
func TestLaptop_EnvProxyIgnoredWhenUnset(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("NO_PROXY", "")
	parent, err := upstreamParent(&config.Config{}, func(string) string { return "" })
	if err != nil || parent != nil {
		t.Fatalf("upstreamParent = %v, %v; want nil, nil", parent, err)
	}
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "origin")
	}))
	t.Cleanup(origin.Close)
	client, err := tlsbridge.NewUpstreamClient(nil, false, bridgeUpstreamOptions(nil, parent, nil, 0)...)
	if err != nil {
		t.Fatalf("NewUpstreamClient: %v", err)
	}
	tr := client.Transport.(*http.Transport)
	if tr.Proxy != nil {
		t.Fatal("bridge Transport.Proxy is set with no upstream_proxy, want nil")
	}
	tr.TLSClientConfig.RootCAs.AddCert(origin.Certificate())
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("bridged GET: %v", err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); !strings.Contains(string(b), "origin") {
		t.Fatalf("bridged GET body = %q, want origin", b)
	}
}
