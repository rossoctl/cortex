package contextguru

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/rossoctl/context-guru/credmask"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/cortex/core/pipeline"
)

// prefixedUpstream serves only /anthropic/v1/messages and answers 404 elsewhere, as a gateway
// does that mounts the provider under a base path. hits counts the calls that reached the route.
type prefixedUpstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	n    int
	seen []string
}

func newPrefixedUpstream(t *testing.T) *prefixedUpstream {
	t.Helper()
	u := &prefixedUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.seen = append(u.seen, r.URL.Path)
		if r.URL.Path == "/anthropic/v1/messages" {
			u.n++
		}
		u.mu.Unlock()
		if r.URL.Path != "/anthropic/v1/messages" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *prefixedUpstream) host() string { return stripScheme(u.srv.URL) }

func (u *prefixedUpstream) routeHits() (int, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.n, append([]string(nil), u.seen...)
}

// libraryCall sends what a library component sends: the bare API path, with no prefix.
func libraryCall(t *testing.T, u *prefixedUpstream, d dispatch.Dispatcher, ref dispatch.Ref) {
	t.Helper()
	resp, err := d.Do(context.Background(), dispatch.Request{Ref: ref, Path: "/v1/messages", Body: []byte("{}")})
	if err != nil || resp.Status != http.StatusOK {
		_, seen := u.routeHits()
		t.Fatalf("library call = %d, %v; want 200 (upstream saw %v)", resp.Status, err, seen)
	}
	if n, seen := u.routeHits(); n != 1 {
		t.Fatalf("prefixed route reached %d times, want 1 (upstream saw %v)", n, seen)
	}
}

// Call site 1 (incoming_anthropic.go, credHolds.hold): the incoming model's hold, used by the
// summarizer and other model.source: incoming components, keeps the base path of the request it
// came from (rossoctl/cortex#2409).
func TestIncomingModelHoldKeepsTheUpstreamBasePath(t *testing.T) {
	u := newPrefixedUpstream(t)
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx(u.host(), pipeline.AgentRoleMain)
	pctx.Path = "/anthropic/v1/messages"
	m, ok := p.anthropicIncoming(pctx)
	if !ok {
		t.Fatal("no incoming model")
	}
	libraryCall(t, u, m.D, m.Ref)
}

// Call site 2 (plugin.go, OnFinish -> recordFor's hold): the keep-alive keeper's hold keeps the
// base path of the finished request (rossoctl/cortex#2409).
func TestKeepAliveHoldKeepsTheUpstreamBasePath(t *testing.T) {
	u := newPrefixedUpstream(t)
	p := keepAlivePlugin(t)
	for i := 0; i < 2; i++ { // turn 0 is counted but never tracked, so only turn 1 holds
		pctx := finishedPctx(200, pipeline.AgentRoleMain)
		pctx.Host, pctx.Path = u.host(), "/anthropic/v1/messages"
		invokeReq(p, pctx)
		p.OnFinish(t.Context(), pctx)
	}
	var refs []dispatch.Ref
	p.disp.held.Range(func(r dispatch.Ref, _ heldTarget, _ []credmask.HeldHeader) bool {
		refs = append(refs, r)
		return true
	})
	if len(refs) != 1 {
		t.Fatalf("held refs = %d, want 1", len(refs))
	}
	libraryCall(t, u, p.disp, refs[0])
}
