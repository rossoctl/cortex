package forwardproxy

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/plugintesting"
	"github.com/rossoctl/cortex/core/session"
)

// boundHopProxy is hopProxy with b attached to every connection.
func boundHopProxy(t *testing.T, gatewayAddr string, b pipeline.Binding) *httptest.Server {
	t.Helper()
	p, err := plugintesting.BuildPipeline(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	hop := NewHop(gatewayAddr, hopTestToken)
	hop.ready.Store(true)
	srv := &Server{
		OutboundPipeline: pipeline.NewHolder(p),
		Sessions:         store,
		Client:           &http.Client{Transport: &http.Transport{Proxy: nil}},
		Hop:              hop,
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Config.ConnContext = srv.ConnContext
	bindAll(b)(ts.Config)
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// A hopped request's refusal names the client's destination, not the gateway.
func TestHop_RefusalNamesDestination(t *testing.T) {
	dropping := newFakeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	})
	for name, addr := range map[string]string{
		"upstream_unreachable": gatewayAddr(dropping),
		"gateway_unavailable":  closedAddr(t),
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var hosts []string
			b := &testBinding{c: pipeline.Caller{SessionID: "vm-1"}, refusal: func(a pipeline.Action, host string) pipeline.Action {
				mu.Lock()
				hosts = append(hosts, host)
				mu.Unlock()
				return a
			}}
			proxy := boundHopProxy(t, addr, b)
			req, _ := http.NewRequest(http.MethodGet, "http://api.example.com/p", nil)
			doVia(t, hopClient(proxy), req)
			mu.Lock()
			defer mu.Unlock()
			if len(hosts) != 1 || hosts[0] != "api.example.com" {
				t.Fatalf("Refusal hosts = %q, want [api.example.com]", hosts)
			}
		})
	}
}
