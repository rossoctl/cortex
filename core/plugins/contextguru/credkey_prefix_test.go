package contextguru

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Two base paths on one gateway: the same host and credential, a different prefix. The holds must
// stay apart, and each library call must reach its own prefix (rossoctl/cortex#2409).
func TestHoldsStayApartForBasePathsOnOneGateway(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path != "/anthropic/v1/messages" && r.URL.Path != "/other/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	p := configured(t, `{`+offline+`}}`)
	mk := func(path string) cheapModelRef {
		pctx := anthropicPctx(stripScheme(srv.URL), pipeline.AgentRoleMain)
		pctx.Path = path
		m, ok := p.anthropicIncoming(pctx)
		if !ok {
			t.Fatalf("no incoming model for %s", path)
		}
		return cheapModelRef{d: m.D, ref: m.Ref}
	}
	a, b := mk("/anthropic/v1/messages"), mk("/other/v1/messages")
	if a.ref == b.ref {
		t.Fatalf("both prefixes share one hold %v", a.ref)
	}
	for _, c := range []cheapModelRef{a, b} {
		resp, err := c.d.Do(context.Background(), dispatch.Request{Ref: c.ref, Path: "/v1/messages", Body: []byte("{}")})
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("library call = %d, %v; want 200", resp.Status, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["/anthropic/v1/messages"] != 1 || seen["/other/v1/messages"] != 1 || len(seen) != 2 {
		t.Fatalf("upstream saw %v, want one call on each prefix", seen)
	}
}

type cheapModelRef struct {
	d   dispatch.Dispatcher
	ref dispatch.Ref
}
