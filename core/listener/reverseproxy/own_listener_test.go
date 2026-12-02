package reverseproxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The reverse proxy never forwards to this process's own listeners: transparent inbound sends a
// client that addressed this pod on one of their ports to 127.0.0.1 on that port. With
// RefuseOwnListeners the dial is
// refused (a 502) and the listener sees nothing; without it, the request gets through. Another
// loopback backend is still reached.
func TestRefuseOwnListeners(t *testing.T) {
	var hits atomic.Int32
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer own.Close()
	ownPort := own.Listener.Addr().(*net.TCPAddr).Port
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer app.Close()
	p, err := pipeline.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	get := func(backend string, refuse bool) int {
		srv, err := NewServer(pipeline.NewHolder(p), nil, backend, nil)
		if err != nil {
			t.Fatal(err)
		}
		if refuse {
			srv.RefuseOwnListeners(egressguard.NewSelf([]int{ownPort}))
		}
		front := httptest.NewServer(srv.Handler())
		defer front.Close()
		resp, err := http.Get(front.URL + "/v1/sessions")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := get(own.URL, false); code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("precondition: without the check the proxy forwards to the own listener; got %d, %d hits", code, hits.Load())
	}
	hits.Store(0)
	if code := get(own.URL, true); code != http.StatusBadGateway || hits.Load() != 0 {
		t.Fatalf("own listener: %d with %d hits, want 502 and none", code, hits.Load())
	}
	if code := get(app.URL, true); code != http.StatusOK {
		t.Fatalf("another loopback backend: %d, want 200", code)
	}
}
